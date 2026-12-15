package callbacks

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6455 Sec-WebSocket-Accept requires SHA-1 by specification.
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/local"
)

const (
	wsGUID            = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxWSMessageBytes = 1024 * 1024
	wsOpContinuation  = 0x0
	wsOpText          = 0x1
	wsOpBinary        = 0x2
	wsOpClose         = 0x8
	wsOpPing          = 0x9
	wsOpPong          = 0xa
)

var (
	errWSProtocol    = errors.New("endpoint does not speak WebSocket")
	errWSUnavailable = errors.New("unix socket unavailable")
)

type unixWSConn struct {
	conn       net.Conn
	br         *bufio.Reader
	bw         *bufio.Writer
	stopCancel func() bool
	closeOnce  sync.Once
	closeErr   error
}

func validateUnixSocketPath(socketPath string) (string, error) {
	trimmed := strings.TrimSpace(socketPath)
	if trimmed == "" || strings.ContainsRune(trimmed, 0) {
		return "", errors.New("valid unix socket path required")
	}
	for i := range len(trimmed) {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", errors.New("invalid unix socket path")
		}
	}
	if !filepath.IsAbs(trimmed) || filepath.Clean(trimmed) != trimmed {
		return "", errors.New("unix socket path must be absolute and clean")
	}
	if err := local.CheckNoSymlinks(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func inspectUnixSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: socket does not exist", errWSUnavailable)
		}
		return fmt.Errorf("%w: cannot inspect socket", errWSUnavailable)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: path is not a unix socket", errWSProtocol)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(st.Uid) != int64(os.Getuid()) {
		return fmt.Errorf("%w: socket is not owned by current user", errWSUnavailable)
	}
	return nil
}

func dialUnixWebSocket(ctx context.Context, socketPath string) (*unixWSConn, error) {
	clean, err := validateUnixSocketPath(socketPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	if err := inspectUnixSocket(clean); err != nil {
		return nil, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", clean)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Abort blocked socket reads/writes promptly on context cancellation across the
	// entire lifetime of the connection without overwriting deadlines later.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	ws := &unixWSConn{
		conn:       conn,
		br:         bufio.NewReaderSize(conn, 16*1024),
		bw:         bufio.NewWriterSize(conn, 16*1024),
		stopCancel: stopCancel,
	}
	if err := ws.handshake(ctx); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return ws, nil
}

func classifyUpgradeReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w: %w", errWSUnavailable, ctx.Err())
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	return fmt.Errorf("%w: invalid HTTP upgrade response: %w", errWSProtocol, err)
}

func (c *unixWSConn) handshake(ctx context.Context) error {
	var rawKey [16]byte
	if _, err := rand.Read(rawKey[:]); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(rawKey[:])
	reqText := "GET / HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := c.bw.WriteString(reqText); err != nil {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	if err := c.bw.Flush(); err != nil {
		return fmt.Errorf("%w: %w", errWSUnavailable, err)
	}
	resp, err := http.ReadResponse(c.br, &http.Request{Method: http.MethodGet})
	if err != nil {
		return classifyUpgradeReadError(ctx, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return fmt.Errorf("%w: HTTP %d", errWSProtocol, resp.StatusCode)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		return fmt.Errorf("%w: missing Upgrade websocket header", errWSProtocol)
	}
	if !headerContainsToken(resp.Header.Get("Connection"), "upgrade") {
		return fmt.Errorf("%w: missing Connection Upgrade header", errWSProtocol)
	}
	// #nosec G401 -- SHA-1 is mandated by RFC 6455 section 4.2.2 for Sec-WebSocket-Accept.
	sum := sha1.Sum([]byte(key + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	if resp.Header.Get("Sec-WebSocket-Accept") != wantAccept {
		return fmt.Errorf("%w: invalid Sec-WebSocket-Accept", errWSProtocol)
	}
	return nil
}

func headerContainsToken(header, token string) bool {
	for part := range strings.SplitSeq(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

func (c *unixWSConn) Close() error {
	c.closeOnce.Do(func() {
		if c.stopCancel != nil {
			c.stopCancel()
		}
		_ = c.writeFrame(wsOpClose, nil)
		c.closeErr = c.conn.Close()
	})
	return c.closeErr
}

func (c *unixWSConn) WriteText(payload []byte) error {
	return c.writeFrame(wsOpText, payload)
}

func (c *unixWSConn) writeFrame(opcode byte, payload []byte) error {
	if len(payload) > maxWSMessageBytes {
		return errors.New("websocket payload exceeds size limit")
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	payloadLen := len(payload)
	n := 2
	switch {
	case payloadLen <= 125:
		hdr[1] = 0x80 | byte(payloadLen&0x7f) // #nosec G115 -- Bounded <= 125.
	case payloadLen <= 65535:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(payloadLen&0xffff)) // #nosec G115 -- Bounded <= 65535.
		n = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(payloadLen))
		n = 10
	}
	copy(hdr[n:n+4], mask[:])
	n += 4
	if _, err := c.bw.Write(hdr[:n]); err != nil {
		return err
	}
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if len(masked) > 0 {
		if _, err := c.bw.Write(masked); err != nil {
			return err
		}
	}
	return c.bw.Flush()
}

func (c *unixWSConn) ReadText() ([]byte, error) {
	var msg []byte
	readingFrag := false
	for {
		fin, op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch op {
		case wsOpPing:
			if err := c.writeFrame(wsOpPong, payload); err != nil {
				return nil, err
			}
			continue
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, io.EOF
		case wsOpText:
			if readingFrag {
				return nil, fmt.Errorf("%w: unexpected text frame during fragmentation", errWSProtocol)
			}
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
			readingFrag = true
		case wsOpContinuation:
			if !readingFrag {
				return nil, fmt.Errorf("%w: unexpected continuation frame", errWSProtocol)
			}
			if len(msg)+len(payload) > maxWSMessageBytes {
				return nil, fmt.Errorf("%w: message exceeds limit", errWSProtocol)
			}
			msg = append(msg, payload...)
			if fin {
				return msg, nil
			}
		case wsOpBinary:
			return nil, fmt.Errorf("%w: unexpected binary frame", errWSProtocol)
		default:
			return nil, fmt.Errorf("%w: unsupported opcode %d", errWSProtocol, op)
		}
	}
}

func (c *unixWSConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	if hdr[0]&0x70 != 0 {
		return false, 0, nil, fmt.Errorf("%w: unsupported reserved bits", errWSProtocol)
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length, err := c.readPayloadLength(hdr[1] & 0x7f)
	if err != nil {
		return false, 0, nil, err
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}

func (c *unixWSConn) readPayloadLength(small byte) (int, error) {
	switch small {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, err
		}
		return int(binary.BigEndian.Uint16(ext[:])), nil
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return 0, err
		}
		v := binary.BigEndian.Uint64(ext[:])
		if v > maxWSMessageBytes {
			return 0, fmt.Errorf("%w: frame exceeds limit", errWSProtocol)
		}
		return int(v), nil
	default:
		return int(small), nil
	}
}
