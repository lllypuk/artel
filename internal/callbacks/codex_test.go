package callbacks

import (
	"bufio"
	"crypto/sha1" // #nosec G505 -- Test RFC 6455 WebSocket server requires SHA-1 by spec.
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type fakeCodexBehavior struct {
	nonWS                bool
	rejectInit           bool
	unsupportedRead      bool
	unsupportedResume    bool
	unsupportedTurnStart bool
	dropAfterTurnStart   bool
	wrongThreadID        bool
	missingThread        bool
	threadStatus         string // default "idle"; use "OMIT" to omit status field
	resumeStatus         string // defaults to threadStatus; use "OMIT" to omit status
	resumeWrongThread    bool
	resumeEmptyResult    bool
	turnStartErrCode     int
	turnStartErrMsg      string
	turnStartRawResult   json.RawMessage
	sendNotifyBeforeResp bool
}

type fakeCodexServer struct {
	socketPath string
	ln         net.Listener

	mu           sync.Mutex
	behavior     fakeCodexBehavior
	threadID     string
	methods      []string
	resumeParams []map[string]any
	turnParams   []map[string]any
	turnCount    int
}

func startFakeCodexServer(t *testing.T, threadID string, behavior fakeCodexBehavior) *fakeCodexServer {
	t.Helper()
	dir := t.TempDir()
	sock := filepath.Join(dir, "codex.sock")
	srv := &fakeCodexServer{
		socketPath: sock,
		threadID:   threadID,
		behavior:   behavior,
	}
	srv.start(t)
	t.Cleanup(func() { srv.stop() })
	return srv
}

func (s *fakeCodexServer) start(t *testing.T) {
	t.Helper()
	_ = os.Remove(s.socketPath)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "unix", s.socketPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	s.mu.Lock()
	s.ln = ln
	s.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleConn(conn)
		}
	}()
}

func (s *fakeCodexServer) stop() {
	s.mu.Lock()
	ln := s.ln
	s.ln = nil
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	_ = os.Remove(s.socketPath)
}

func (s *fakeCodexServer) setBehavior(b fakeCodexBehavior) {
	s.mu.Lock()
	s.behavior = b
	s.mu.Unlock()
}

func (s *fakeCodexServer) snapshot() (methods []string, turnCount int, resumeParams, turnParams []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	methods = append([]string(nil), s.methods...)
	turnCount = s.turnCount
	resumeParams = append([]map[string]any(nil), s.resumeParams...)
	turnParams = append([]map[string]any(nil), s.turnParams...)
	return
}

func (s *fakeCodexServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	s.mu.Lock()
	nonWS := s.behavior.nonWS
	s.mu.Unlock()
	if nonWS {
		_, _ = conn.Write([]byte("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	// #nosec G401 -- RFC 6455 Sec-WebSocket-Accept handshake.
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := conn.Write([]byte(resp)); err != nil {
		return
	}
	for {
		op, payload, err := readServerWSFrame(br)
		if err != nil || op == wsOpClose {
			return
		}
		if op == wsOpPing {
			_ = writeServerWSFrame(conn, wsOpPong, payload)
			continue
		}
		if op != wsOpText {
			continue
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(payload, &rpc) != nil {
			return
		}
		s.mu.Lock()
		s.methods = append(s.methods, rpc.Method)
		beh := s.behavior
		threadID := s.threadID
		s.mu.Unlock()
		if len(rpc.ID) == 0 {
			continue
		}
		if beh.sendNotifyBeforeResp {
			_ = writeServerWSFrame(conn, wsOpText, []byte(`{"jsonrpc":"2.0","method":"thread/status/changed","params":{}}`))
		}
		if !s.replyRPC(conn, rpc.ID, rpc.Method, rpc.Params, beh, threadID) {
			return
		}
	}
}

func threadResultObj(id, status string) map[string]any {
	obj := map[string]any{"id": id}
	if status == "" {
		status = "idle"
	}
	if status != "OMIT" {
		obj["status"] = map[string]any{"type": status}
	}
	return map[string]any{"thread": obj}
}

func (s *fakeCodexServer) replyRPC(conn net.Conn, id json.RawMessage, method string, params map[string]any, beh fakeCodexBehavior, threadID string) bool {
	writeResult := func(result any) bool {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		return writeServerWSFrame(conn, wsOpText, raw) == nil
	}
	writeErr := func(code int, msg string) bool {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
		return writeServerWSFrame(conn, wsOpText, raw) == nil
	}
	switch method {
	case "initialize":
		if beh.rejectInit {
			return writeErr(jsonRPCMethodNotFound, "Method not found")
		}
		return writeResult(map[string]any{"userAgent": "codex-fake/0.177.4"})
	case "thread/read":
		return replyFakeThreadRead(writeResult, writeErr, beh, threadID)
	case "thread/resume":
		s.mu.Lock()
		s.resumeParams = append(s.resumeParams, params)
		s.mu.Unlock()
		return replyFakeThreadResume(writeResult, writeErr, beh, threadID)
	case "turn/start":
		s.mu.Lock()
		s.turnParams = append(s.turnParams, params)
		s.turnCount++
		n := s.turnCount
		s.mu.Unlock()
		return replyFakeTurnStart(writeResult, writeErr, beh, n)
	default:
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
}

func replyFakeThreadRead(writeResult func(any) bool, writeErr func(int, string) bool, beh fakeCodexBehavior, threadID string) bool {
	if beh.unsupportedRead {
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
	if beh.missingThread {
		return writeErr(-32004, "thread not found")
	}
	gotThread := threadID
	if beh.wrongThreadID {
		gotThread = uuid.NewV4().String()
	}
	return writeResult(threadResultObj(gotThread, beh.threadStatus))
}

func replyFakeThreadResume(writeResult func(any) bool, writeErr func(int, string) bool, beh fakeCodexBehavior, threadID string) bool {
	if beh.unsupportedResume {
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
	if beh.resumeEmptyResult {
		return writeResult(map[string]any{})
	}
	gotThread := threadID
	if beh.resumeWrongThread {
		gotThread = uuid.NewV4().String()
	}
	st := beh.resumeStatus
	if st == "" {
		st = beh.threadStatus
	}
	return writeResult(threadResultObj(gotThread, st))
}

func replyFakeTurnStart(writeResult func(any) bool, writeErr func(int, string) bool, beh fakeCodexBehavior, n int) bool {
	if beh.unsupportedTurnStart {
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
	if beh.turnStartErrCode != 0 {
		return writeErr(beh.turnStartErrCode, beh.turnStartErrMsg)
	}
	if beh.dropAfterTurnStart {
		return false
	}
	if len(beh.turnStartRawResult) > 0 {
		return writeResult(beh.turnStartRawResult)
	}
	return writeResult(map[string]any{
		"turn": map[string]any{"id": "turn-" + time.Now().Format("150405") + "-" + strconv.Itoa(n)},
	})
}

func readServerWSFrame(br *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		v := binary.BigEndian.Uint64(ext[:])
		if v > maxWSMessageBytes {
			return 0, nil, io.ErrShortBuffer
		}
		length = int(v)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func writeServerWSFrame(conn net.Conn, op byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (op & 0x0f)
	payloadLen := len(payload)
	n := 2
	switch {
	case payloadLen <= 125:
		hdr[1] = byte(payloadLen & 0x7f) // #nosec G115 -- Bounded <= 125.
	case payloadLen <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(payloadLen&0xffff)) // #nosec G115 -- Bounded <= 65535.
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(payloadLen))
		n = 10
	}
	if _, err := conn.Write(hdr[:n]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := conn.Write(payload)
		return err
	}
	return nil
}

func TestFormatCallbackPayloadStrictValidation(t *testing.T) {
	cb := domain.RequestCallback{
		ID:        uuid.NewV4().String(),
		RequestID: uuid.NewV4().String(),
		EventID:   uuid.NewV4().String(),
		Kind:      domain.CallbackKindDecisionRequested,
	}
	payload, err := FormatCallbackPayload(cb)
	if err != nil {
		t.Fatalf("FormatCallbackPayload: %v", err)
	}
	if !IsFixedCallbackPayload(payload) {
		t.Fatalf("expected valid payload: %q", payload)
	}
	if !strings.Contains(payload, "dispatching") || !strings.Contains(payload, "ack") {
		t.Fatalf("expected payload to instruct waiting for accepted and acking before reply: %q", payload)
	}
	if IsFixedCallbackPayload(payload + "\nsecret=leaked") {
		t.Fatal("expected appended text to be rejected")
	}
	if IsFixedCallbackPayload(strings.ReplaceAll(payload, cb.Kind, "other_kind")) {
		t.Fatal("expected invalid kind to be rejected")
	}
}

func TestCodexAdapterCheckScenarios(t *testing.T) {
	threadID := uuid.NewV4().String()
	srv := startFakeCodexServer(t, threadID, fakeCodexBehavior{
		threadStatus:         "idle",
		sendNotifyBeforeResp: true,
	})
	adapter := CodexAppServerAdapter{Socket: srv.socketPath, Timeout: 5 * time.Second}

	if rep := adapter.Check(t.Context(), threadID); !rep.Supported || rep.TargetState != "idle" {
		t.Fatalf("expected supported idle check, got %+v", rep)
	}

	// Missing or unrecognized status must fail Check (cannot reliably detect active turns).
	for _, st := range []string{"OMIT", "mystery_state"} {
		srv.setBehavior(fakeCodexBehavior{threadStatus: st})
		if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureUnsupportedClient {
			t.Fatalf("status=%q: expected unsupported_client, got %+v", st, rep)
		}
	}

	srv.setBehavior(fakeCodexBehavior{threadStatus: "closed"})
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureSessionClosed {
		t.Fatalf("expected session_closed on closed thread, got %+v", rep)
	}

	srv.setBehavior(fakeCodexBehavior{nonWS: true})
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureUnsupportedClient {
		t.Fatalf("expected unsupported_client on non-WS, got %+v", rep)
	}

	srv.setBehavior(fakeCodexBehavior{unsupportedRead: true})
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureUnsupportedClient {
		t.Fatalf("expected unsupported_client on missing thread/read, got %+v", rep)
	}

	srv.setBehavior(fakeCodexBehavior{missingThread: true})
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureSessionUnavailable {
		t.Fatalf("expected session_unavailable on missing thread, got %+v", rep)
	}

	srv.stop()
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureClientUnavailable {
		t.Fatalf("expected client_unavailable on stopped server, got %+v", rep)
	}
}

func makeTestPayload(t *testing.T) string {
	t.Helper()
	payload, err := FormatCallbackPayload(domain.RequestCallback{
		ID:        uuid.NewV4().String(),
		RequestID: uuid.NewV4().String(),
		EventID:   uuid.NewV4().String(),
		Kind:      domain.CallbackKindDecisionRequested,
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestCodexAdapterPreStartValidationRefusesUnsafeTurnLaunch(t *testing.T) {
	threadID := uuid.NewV4().String()
	payload := makeTestPayload(t)
	srv := startFakeCodexServer(t, threadID, fakeCodexBehavior{threadStatus: "active"})
	adapter := CodexAppServerAdapter{Socket: srv.socketPath, Timeout: 5 * time.Second}

	// Active turn on thread/read -> session_busy, 0 resume, 0 turn/start.
	res := adapter.Dispatch(t.Context(), threadID, payload)
	if res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureSessionBusy {
		t.Fatalf("expected session_busy while active, got %+v", res)
	}
	_, turns, resumes, _ := srv.snapshot()
	if turns != 0 || len(resumes) != 0 {
		t.Fatalf("active turn must not call resume/turn/start: turns=%d resumes=%d", turns, len(resumes))
	}

	// Missing/unknown status on thread/read -> unsupported_client, 0 turn/start.
	srv.setBehavior(fakeCodexBehavior{threadStatus: "OMIT"})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnsupportedClient {
		t.Fatalf("missing read status must fail unsupported_client, got %+v", res)
	}

	// thread/read says idle, but thread/resume observes active -> session_busy, 0 turn/start!
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", resumeStatus: "active"})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureSessionBusy {
		t.Fatalf("resume becoming active must return session_busy without turn/start, got %+v", res)
	}

	// thread/resume returns mismatched thread ID -> session_unavailable, 0 turn/start!
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", resumeWrongThread: true})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureSessionUnavailable {
		t.Fatalf("resume wrong thread must return session_unavailable without turn/start, got %+v", res)
	}

	// thread/resume returns empty {} or omitted status -> unsupported_client, 0 turn/start!
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", resumeEmptyResult: true})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnsupportedClient {
		t.Fatalf("empty resume result must return unsupported_client without turn/start, got %+v", res)
	}
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", resumeStatus: "OMIT"})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnsupportedClient {
		t.Fatalf("omitted resume status must return unsupported_client without turn/start, got %+v", res)
	}

	_, turns, _, _ = srv.snapshot()
	if turns != 0 {
		t.Fatalf("expected 0 turn/start calls across all unsafe pre-start cases, got %d", turns)
	}
}

func TestCodexAdapterPostStartAmbiguityAndReceiptValidation(t *testing.T) {
	threadID := uuid.NewV4().String()
	payload := makeTestPayload(t)
	srv := startFakeCodexServer(t, threadID, fakeCodexBehavior{
		threadStatus:         "idle",
		sendNotifyBeforeResp: true,
	})
	adapter := CodexAppServerAdapter{Socket: srv.socketPath, Timeout: 5 * time.Second}

	// Valid positive turn launch receipt -> accepted with client_ref and zero permission overrides.
	res := adapter.Dispatch(t.Context(), threadID, payload)
	if res.Outcome != domain.CallbackAttemptAccepted || res.ClientRef == "" {
		t.Fatalf("expected accepted with client_ref, got %+v", res)
	}
	_, turns, resumes, turnParams := srv.snapshot()
	if turns != 1 || len(resumes) != 1 || len(turnParams) != 1 {
		t.Fatalf("unexpected call counts: turns=%d resumes=%d", turns, len(resumes))
	}
	if len(resumes[0]) != 2 || resumes[0]["threadId"] != threadID || resumes[0]["excludeTurns"] != true {
		t.Fatalf("unexpected thread/resume params: %+v", resumes[0])
	}
	if len(turnParams[0]) != 2 || turnParams[0]["threadId"] != threadID {
		t.Fatalf("unexpected turn/start params: %+v", turnParams[0])
	}

	// Post-turn/start RPC error containing "closed" MUST resolve to unknown (NEVER retryable_failure)!
	srv.setBehavior(fakeCodexBehavior{
		threadStatus:     "idle",
		turnStartErrCode: -32603,
		turnStartErrMsg:  "connection closed after submitting turn",
	})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnknown || res.UnknownReason != domain.CallbackUnknownAmbiguousResponse {
		t.Fatalf("ambiguous RPC error after turn/start must be unknown/ambiguous_response, got %+v", res)
	}

	// Confirmed -32601 on turn/start is diagnosed separately as unsupported_client.
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", unsupportedTurnStart: true})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnsupportedClient || res.FailureReason != domain.CallbackFailureUnsupportedClient {
		t.Fatalf("-32601 on turn/start must be unsupported_client, got %+v", res)
	}

	// Missing/null/empty/failed turn/start results MUST resolve to unknown (NEVER false accepted)!
	for _, raw := range []string{
		`null`,
		`{}`,
		`{"ok":true}`,
		`{"turn":{}}`,
		`{"turn":{"id":"t1","status":"failed"}}`,
		`{"turn":{"id":"t1","threadId":"` + uuid.NewV4().String() + `"}}`,
	} {
		srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", turnStartRawResult: json.RawMessage(raw)})
		if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnknown || res.UnknownReason != domain.CallbackUnknownAmbiguousResponse {
			t.Fatalf("result %s must be unknown/ambiguous_response (never accepted), got %+v", raw, res)
		}
	}

	// Socket drop after turn/start -> unknown/transport_disconnected.
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", dropAfterTurnStart: true})
	if res = adapter.Dispatch(t.Context(), threadID, payload); res.Outcome != domain.CallbackAttemptUnknown || res.UnknownReason != domain.CallbackUnknownTransportDisconnected {
		t.Fatalf("expected unknown/transport_disconnected after drop, got %+v", res)
	}
}
