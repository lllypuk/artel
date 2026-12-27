package tui

import (
	"bytes"
	"errors"
	"io"
	"os"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	enterAltScreen      = "\x1b[?1049h\x1b[?25l\x1b[?2004h\x1b[2J\x1b[H"
	leaveAltScreen      = "\x1b[0m\x1b[?2004l\x1b[?25h\x1b[?1049l"
	escDisambigTimeout  = 35 * time.Millisecond
	pastePrefixTTL      = 2 * time.Second
	maxBracketedPasteSz = 16 * 1024
)

var (
	bracketedPasteStart = []byte("\x1b[200~")
	bracketedPasteEnd   = []byte("\x1b[201~")
)

// Screen abstracts terminal size, frame output, and restoration for testing.
type Screen interface {
	Size() (width, height int)
	WriteFrame(frame string) error
	Restore() error
}

// Terminal manages raw Linux TTY mode, alternate screen buffer, and safe restoration.
type Terminal struct {
	inFd   int
	outFd  int
	out    io.Writer
	orig   unix.Termios
	mu     sync.Mutex
	active bool
}

// OpenTerminal validates that in and out are TTYs, saves termios state, enters
// raw mode and the alternate screen buffer, and hides the cursor.
func OpenTerminal(in, out *os.File) (*Terminal, error) {
	if in == nil || out == nil {
		return nil, errors.New("интерактивный терминал (TTY) недоступен")
	}
	inFd := int(in.Fd())
	outFd := int(out.Fd())
	orig, err := unix.IoctlGetTermios(inFd, unix.TCGETS)
	if err != nil {
		return nil, errors.New("arteltui требует интерактивный терминал (TTY)")
	}
	if _, err := unix.IoctlGetTermios(outFd, unix.TCGETS); err != nil {
		return nil, errors.New("arteltui требует вывод в интерактивный терминал (TTY)")
	}

	raw := *orig
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0

	if err := unix.IoctlSetTermios(inFd, unix.TCSETS, &raw); err != nil {
		return nil, errors.New("не удалось переключить терминал в интерактивный режим")
	}
	if _, err := io.WriteString(out, enterAltScreen); err != nil {
		_ = unix.IoctlSetTermios(inFd, unix.TCSETS, orig)
		return nil, errors.New("не удалось инициализировать экран терминала")
	}
	return &Terminal{
		inFd:   inFd,
		outFd:  outFd,
		out:    out,
		orig:   *orig,
		active: true,
	}, nil
}

// Size queries the current terminal dimensions, falling back to 80x24 if unavailable.
func (t *Terminal) Size() (width, height int) {
	ws, err := unix.IoctlGetWinsize(t.outFd, unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 || ws.Row == 0 {
		return 80, 24
	}
	return int(ws.Col), int(ws.Row)
}

// WriteFrame writes one rendered ANSI screen frame to stdout.
func (t *Terminal) WriteFrame(frame string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return nil
	}
	_, err := io.WriteString(t.out, frame)
	return err
}

// Restore leaves the alternate screen, restores cursor visibility, and restores
// the saved termios attributes. Safe to call multiple times.
func (t *Terminal) Restore() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return nil
	}
	t.active = false
	_, writeErr := io.WriteString(t.out, leaveAltScreen)
	orig := t.orig
	termErr := unix.IoctlSetTermios(t.inFd, unix.TCSETS, &orig)
	if termErr != nil {
		return termErr
	}
	return writeErr
}

// StartKeyReader starts decoding terminal byte sequences from r into Key events.
// Closing r terminates the reader and closes the returned channel.
func StartKeyReader(r io.Reader) <-chan Key {
	rawCh := make(chan []byte, 16)
	go func() {
		defer close(rawCh)
		buf := make([]byte, 64)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				rawCh <- chunk
			}
			if err != nil {
				return
			}
		}
	}()

	keyCh := make(chan Key, 32)
	go decodeKeyStream(rawCh, keyCh)
	return keyCh
}

type keyStreamDecoder struct {
	rawCh           <-chan []byte
	keyCh           chan<- Key
	pending         []byte
	pastePrefix     int
	pasteFromCSI    bool
	pastePrefixTime time.Time
}

func decodeKeyStream(rawCh <-chan []byte, keyCh chan<- Key) {
	(&keyStreamDecoder{rawCh: rawCh, keyCh: keyCh}).run()
}

func (d *keyStreamDecoder) run() {
	defer close(d.keyCh)
	for {
		if len(d.pending) == 0 {
			chunk, ok := <-d.rawCh
			if !ok {
				return
			}
			d.pending = append(d.pending, chunk...)
		}
		if d.pastePrefix > 0 && time.Since(d.pastePrefixTime) > pastePrefixTTL {
			d.resetPastePrefix()
		}
		if handled, done := d.stepPaste(); handled {
			if done {
				return
			}
			continue
		}
		if d.stepKey() {
			return
		}
	}
}

func (d *keyStreamDecoder) resetPastePrefix() {
	d.pastePrefix = 0
	d.pasteFromCSI = false
}

func (d *keyStreamDecoder) stepPaste() (handled, done bool) {
	if d.pastePrefix > 0 {
		if handled, done := d.stepContinuedPaste(); handled {
			return true, done
		}
	}
	if bytes.HasPrefix(d.pending, bracketedPasteStart) {
		return true, d.consumePaste(d.pending[len(bracketedPasteStart):])
	}
	if len(d.pending) < len(bracketedPasteStart) && bytes.HasPrefix(bracketedPasteStart, d.pending) {
		chunk, ok, timedOut := readChunkWithTimeout(d.rawCh, escDisambigTimeout)
		if !timedOut {
			if ok {
				d.pending = append(d.pending, chunk...)
				return true, false
			}
			d.flushTimedOutFreshPrefix()
			return true, true
		}
		d.flushTimedOutFreshPrefix()
		return true, false
	}
	return false, false
}

func (d *keyStreamDecoder) stepContinuedPaste() (handled, done bool) {
	tail := bracketedPasteStart[d.pastePrefix:]
	if bytes.HasPrefix(d.pending, tail) {
		d.resetPastePrefix()
		return true, d.consumePaste(d.pending[len(tail):])
	}
	if len(d.pending) < len(tail) && bytes.HasPrefix(tail, d.pending) {
		chunk, ok, timedOut := readChunkWithTimeout(d.rawCh, escDisambigTimeout)
		if !timedOut {
			if ok {
				d.pending = append(d.pending, chunk...)
				return true, false
			}
			d.flushContinuedPrefix(true)
			return true, true
		}
		d.flushContinuedPrefix(false)
		return true, false
	}
	d.resetPastePrefix()
	return false, false
}

func (d *keyStreamDecoder) flushTimedOutFreshPrefix() {
	n := len(d.pending)
	d.pending = nil
	switch n {
	case 1:
		d.keyCh <- Key{Code: KeyEsc}
		d.pastePrefix = 1
		d.pasteFromCSI = false
		d.pastePrefixTime = time.Now()
	case 2:
		d.keyCh <- Key{Code: KeyEsc}
		d.keyCh <- Key{Code: KeyRune, Rune: '['}
		d.pastePrefix = 2
		d.pasteFromCSI = false
		d.pastePrefixTime = time.Now()
	default:
		// Incomplete CSI paste opener (\x1b[2, \x1b[20, \x1b[200): remember
		// prefix without leaking parameter digits as ordinary keys.
		d.pastePrefix = n
		d.pasteFromCSI = true
		d.pastePrefixTime = time.Now()
	}
}

func (d *keyStreamDecoder) flushContinuedPrefix(eof bool) {
	if !d.pasteFromCSI {
		for _, c := range d.pending {
			d.keyCh <- Key{Code: KeyRune, Rune: rune(c)}
		}
	}
	if eof {
		d.resetPastePrefix()
	} else {
		d.pastePrefix += len(d.pending)
		d.pastePrefixTime = time.Now()
	}
	d.pending = nil
}

func (d *keyStreamDecoder) consumePaste(afterStart []byte) (done bool) {
	rest, pasted, closed := consumeBracketedPaste(afterStart, d.rawCh)
	if pasted != "" {
		d.keyCh <- Key{Code: KeyPaste, Text: pasted}
	}
	d.pending = rest
	return closed
}

func (d *keyStreamDecoder) stepKey() (done bool) {
	k, consumed := parseOneKey(d.pending)
	if consumed == 0 {
		chunk, ok, timedOut := readChunkWithTimeout(d.rawCh, escDisambigTimeout)
		if !timedOut {
			if !ok {
				if len(d.pending) == 1 && d.pending[0] == 0x1b {
					d.keyCh <- Key{Code: KeyEsc}
				}
				return true
			}
			d.pending = append(d.pending, chunk...)
			return false
		}
		if d.pending[0] == 0x1b {
			if len(d.pending) >= 2 && (d.pending[1] == '[' || d.pending[1] == 'O') {
				// Timed-out incomplete non-paste CSI/SS3 sequence (e.g. "\x1b[5" or "\x1bO"):
				// drop it rather than leaking its parameter digits as ordinary keys.
				d.pending = nil
				return false
			}
			d.keyCh <- Key{Code: KeyEsc}
			d.pastePrefix = 1
			d.pasteFromCSI = false
			d.pastePrefixTime = time.Now()
		}
		d.pending = d.pending[1:]
		return false
	}
	d.pending = d.pending[consumed:]
	if k.Code != KeyNone {
		d.keyCh <- k
	}
	return false
}

func readChunkWithTimeout(rawCh <-chan []byte, wait time.Duration) (chunk []byte, ok, timedOut bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case chunk, ok = <-rawCh:
		return chunk, ok, false
	case <-timer.C:
		return nil, false, true
	}
}

func parseOneKey(b []byte) (Key, int) {
	if len(b) == 0 {
		return Key{}, 0
	}
	switch b[0] {
	case 0x03:
		return Key{Code: KeyCtrlC}, 1
	case 0x09:
		return Key{Code: KeyTab}, 1
	case 0x0d, 0x0a:
		return Key{Code: KeyEnter}, 1
	case 0x7f, 0x08:
		return Key{Code: KeyBackspace}, 1
	case 0x1b:
		return parseEscapeKey(b)
	default:
		if b[0] < 0x20 {
			return Key{Code: KeyNone}, 1
		}
		if !utf8.FullRune(b) {
			return Key{}, 0
		}
		r, size := utf8.DecodeRune(b)
		if r == utf8.RuneError && size == 1 {
			return Key{Code: KeyNone}, 1
		}
		return Key{Code: KeyRune, Rune: r}, size
	}
}

func parseEscapeKey(b []byte) (Key, int) {
	if len(b) < 2 {
		return Key{}, 0
	}
	if b[1] == '[' {
		return parseCSIKey(b)
	}
	if b[1] == 'O' {
		if len(b) < 3 {
			return Key{}, 0
		}
		if b[2] < 0x20 || b[2] > 0x7e {
			return Key{Code: KeyNone}, 2
		}
		switch b[2] {
		case 'A':
			return Key{Code: KeyUp}, 3
		case 'B':
			return Key{Code: KeyDown}, 3
		case 'C':
			return Key{Code: KeyRight}, 3
		case 'D':
			return Key{Code: KeyLeft}, 3
		case 'H':
			return Key{Code: KeyHome}, 3
		case 'F':
			return Key{Code: KeyEnd}, 3
		default:
			return Key{Code: KeyNone}, 3
		}
	}
	// Bare Esc followed by another key.
	return Key{Code: KeyEsc}, 1
}

func parseCSIKey(b []byte) (Key, int) {
	// ECMA-48 CSI: parameter/intermediate bytes are 0x20..0x3f, final byte is 0x40..0x7e.
	// Any control/non-CSI byte (notably a fresh 0x1b ESC) aborts the incomplete sequence
	// before that byte so a following escape or bracketed-paste opener is never consumed.
	limit := min(len(b), 64)
	for i := 2; i < limit; i++ {
		c := b[i]
		if c >= 0x40 && c <= 0x7e {
			return mapCSISequence(string(b[2 : i+1])), i + 1
		}
		if c < 0x20 || c > 0x7e {
			return Key{Code: KeyNone}, i
		}
	}
	if len(b) >= 64 {
		return Key{Code: KeyNone}, 64
	}
	return Key{}, 0
}

func mapCSISequence(seq string) Key {
	switch seq {
	case "A":
		return Key{Code: KeyUp}
	case "B":
		return Key{Code: KeyDown}
	case "C":
		return Key{Code: KeyRight}
	case "D":
		return Key{Code: KeyLeft}
	case "H", "1~", "7~":
		return Key{Code: KeyHome}
	case "F", "4~", "8~":
		return Key{Code: KeyEnd}
	case "5~":
		return Key{Code: KeyPageUp}
	case "6~":
		return Key{Code: KeyPageDown}
	default:
		return Key{Code: KeyNone}
	}
}

// consumeBracketedPaste keeps paste framing active until the closing marker
// \x1b[201~ arrives or rawCh closes (EOF), bounding retained text at
// maxBracketedPasteSz so a paused paste can never leak newlines as KeyEnter.
func consumeBracketedPaste(pending []byte, rawCh <-chan []byte) (rest []byte, text string, closed bool) {
	var out []byte
	for {
		if idx := bytes.Index(pending, bracketedPasteEnd); idx >= 0 {
			out = appendPasteCapped(out, pending[:idx])
			return pending[idx+len(bracketedPasteEnd):], string(out), false
		}
		// Keep a small tail in pending in case bracketedPasteEnd straddles read chunks.
		keep := len(bracketedPasteEnd) - 1
		if len(pending) > keep {
			out = appendPasteCapped(out, pending[:len(pending)-keep])
			pending = pending[len(pending)-keep:]
		}
		chunk, ok := <-rawCh
		if !ok {
			out = appendPasteCapped(out, pending)
			return nil, string(out), true
		}
		pending = append(pending, chunk...)
	}
}

func appendPasteCapped(dst, src []byte) []byte {
	if len(dst) >= maxBracketedPasteSz {
		return dst
	}
	rem := maxBracketedPasteSz - len(dst)
	if len(src) > rem {
		src = src[:rem]
	}
	return append(dst, src...)
}
