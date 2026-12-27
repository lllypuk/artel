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
	maxBracketedPasteSz = 16 * 1024
)

var (
	bracketedPasteStart = []byte("\x1b[200~")
	bracketedPasteTail  = []byte("[200~")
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

func decodeKeyStream(rawCh <-chan []byte, keyCh chan<- Key) {
	defer close(keyCh)
	var pending []byte
	afterTimedOutEsc := false
	for {
		if len(pending) == 0 {
			chunk, ok := <-rawCh
			if !ok {
				return
			}
			pending = append(pending, chunk...)
		}
		if next, handled, done := tryBracketedPasteStream(&afterTimedOutEsc, pending, rawCh, keyCh); handled {
			pending = next
			if done {
				return
			}
			continue
		}
		if pending[0] == 0x1b && len(pending) == 1 {
			timer := time.NewTimer(escDisambigTimeout)
			select {
			case chunk, ok := <-rawCh:
				timer.Stop()
				if ok {
					pending = append(pending, chunk...)
				} else {
					keyCh <- Key{Code: KeyEsc}
					return
				}
			case <-timer.C:
				pending = pending[1:]
				afterTimedOutEsc = true
				keyCh <- Key{Code: KeyEsc}
				continue
			}
			continue
		}
		k, consumed := parseOneKey(pending)
		if consumed == 0 {
			// Incomplete UTF-8 or escape sequence; wait briefly for more bytes.
			timer := time.NewTimer(escDisambigTimeout)
			select {
			case chunk, ok := <-rawCh:
				timer.Stop()
				if !ok {
					if pending[0] == 0x1b {
						keyCh <- Key{Code: KeyEsc}
					}
					return
				}
				pending = append(pending, chunk...)
			case <-timer.C:
				if pending[0] == 0x1b {
					afterTimedOutEsc = true
					keyCh <- Key{Code: KeyEsc}
				}
				pending = pending[1:]
			}
			continue
		}
		pending = pending[consumed:]
		if k.Code != KeyNone {
			keyCh <- k
		}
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
	// Wait until final byte in 0x40..0x7e or bounded length.
	for i := 2; i < len(b) && i < 16; i++ {
		c := b[i]
		if c >= 0x40 && c <= 0x7e {
			seq := string(b[2 : i+1])
			return mapCSISequence(seq), i + 1
		}
	}
	if len(b) >= 16 {
		return Key{Code: KeyNone}, len(b)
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

func tryBracketedPasteStream(afterTimedOutEsc *bool, pending []byte, rawCh <-chan []byte, keyCh chan<- Key) (next []byte, handled, done bool) {
	if *afterTimedOutEsc {
		return tryDelayedPasteAfterEsc(afterTimedOutEsc, pending, rawCh, keyCh)
	}
	if bytes.HasPrefix(pending, bracketedPasteStart) {
		rest, pasted, closed := consumeBracketedPaste(pending[len(bracketedPasteStart):], rawCh)
		if pasted != "" {
			keyCh <- Key{Code: KeyPaste, Text: pasted}
		}
		return rest, true, closed
	}
	// Keep an incomplete bracketed-paste opener (\x1b[, \x1b[2, \x1b[20, \x1b[200)
	// buffered until completion, definitive mismatch, or EOF so a pause longer
	// than escDisambigTimeout never splits it into Esc + ordinary keys.
	if len(pending) >= 2 && len(pending) < len(bracketedPasteStart) && bytes.HasPrefix(bracketedPasteStart, pending) {
		chunk, ok := <-rawCh
		if !ok {
			return nil, true, true
		}
		return append(pending, chunk...), true, false
	}
	return pending, false, false
}

// tryDelayedPasteAfterEsc recognizes the remainder of a bracketed-paste opener
// ([200~) arriving after a standalone Esc timed out at escDisambigTimeout,
// consuming the entire payload as KeyPaste instead of reparsing it as keys.
func tryDelayedPasteAfterEsc(afterTimedOutEsc *bool, pending []byte, rawCh <-chan []byte, keyCh chan<- Key) (next []byte, handled, done bool) {
	if bytes.HasPrefix(pending, bracketedPasteTail) {
		*afterTimedOutEsc = false
		rest, pasted, closed := consumeBracketedPaste(pending[len(bracketedPasteTail):], rawCh)
		if pasted != "" {
			keyCh <- Key{Code: KeyPaste, Text: pasted}
		}
		return rest, true, closed
	}
	if len(pending) > 0 && len(pending) < len(bracketedPasteTail) && bytes.HasPrefix(bracketedPasteTail, pending) {
		if len(pending) == 1 {
			timer := time.NewTimer(escDisambigTimeout)
			select {
			case chunk, ok := <-rawCh:
				timer.Stop()
				if !ok {
					*afterTimedOutEsc = false
					return pending, false, false
				}
				return append(pending, chunk...), true, false
			case <-timer.C:
				*afterTimedOutEsc = false
				return pending, false, false
			}
		}
		chunk, ok := <-rawCh
		if !ok {
			*afterTimedOutEsc = false
			return pending, false, false
		}
		return append(pending, chunk...), true, false
	}
	*afterTimedOutEsc = false
	return pending, false, false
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
