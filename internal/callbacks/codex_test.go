package callbacks

import (
	"bufio"
	"context"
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
	nonWS                  bool
	closeDuringUpgrade     bool
	rejectInit             bool
	overloadInit           bool
	overloadInitMsg        string
	overloadRead           bool
	overloadResume         bool
	unsupportedRead        bool
	unsupportedResume      bool
	unsupportedTurnStart   bool
	dropAfterTurnStart     bool
	hangOnRead             bool
	onTurnStart            func()
	sendServerReqBefore    bool
	readBothResultAndError bool
	turnBothResultAndError bool
	onResumeReplied        func()
	wrongThreadID          bool
	missingThread          bool
	invalidRead            string
	invalidResume          string
	threadStatus           string // default "idle"; use "OMIT" to omit status field
	resumeStatus           string // defaults to threadStatus; use "OMIT" to omit status
	resumeWrongThread      bool
	resumeEmptyResult      bool
	turnStartErrCode       int
	turnStartErrMsg        string
	turnStartRawResult     json.RawMessage
	sendNotifyBeforeResp   bool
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
	closeUpgrade := s.behavior.closeDuringUpgrade
	s.mu.Unlock()
	if closeUpgrade {
		return
	}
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
		if beh.sendServerReqBefore {
			// Server-initiated RPC request carrying the same id AND a method field; must be skipped.
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "method": "client/ping", "params": map[string]any{}})
			_ = writeServerWSFrame(conn, wsOpText, raw)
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
		if beh.overloadInit {
			msg := beh.overloadInitMsg
			if msg == "" {
				msg = "Server overloaded; retry later."
			}
			return writeErr(jsonRPCOverloaded, msg)
		}
		if beh.rejectInit {
			return writeErr(jsonRPCMethodNotFound, "Method not found")
		}
		return writeResult(map[string]any{"userAgent": "codex-fake/0.177.4"})
	case "thread/read":
		if beh.hangOnRead {
			time.Sleep(5 * time.Second)
			return false
		}
		if beh.readBothResultAndError {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": threadResultObj(threadID, "idle"), "error": map[string]any{"code": -32000, "message": "err"}})
			return writeServerWSFrame(conn, wsOpText, raw) == nil
		}
		return replyFakeThreadRead(writeResult, writeErr, beh, threadID)
	case "thread/resume":
		s.mu.Lock()
		s.resumeParams = append(s.resumeParams, params)
		s.mu.Unlock()
		ok := replyFakeThreadResume(writeResult, writeErr, beh, threadID)
		if beh.onResumeReplied != nil {
			beh.onResumeReplied()
		}
		return ok
	case "turn/start":
		s.mu.Lock()
		s.turnParams = append(s.turnParams, params)
		s.turnCount++
		n := s.turnCount
		s.mu.Unlock()
		if beh.onTurnStart != nil {
			beh.onTurnStart()
			return false
		}
		if beh.turnBothResultAndError {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"turnId": "t-1"}, "error": map[string]any{"code": -32000, "message": "err"}})
			return writeServerWSFrame(conn, wsOpText, raw) == nil
		}
		return replyFakeTurnStart(writeResult, writeErr, beh, n)
	default:
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
}

func replyFakeThreadRead(writeResult func(any) bool, writeErr func(int, string) bool, beh fakeCodexBehavior, threadID string) bool {
	if beh.overloadRead {
		return writeErr(jsonRPCOverloaded, "Server overloaded; retry later.")
	}
	if beh.unsupportedRead {
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
	if beh.invalidRead != "" {
		return writeErr(jsonRPCInvalidRequest, beh.invalidRead)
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
	if beh.overloadResume {
		return writeErr(jsonRPCOverloaded, "Server overloaded; retry later.")
	}
	if beh.unsupportedResume {
		return writeErr(jsonRPCMethodNotFound, "Method not found")
	}
	if beh.invalidResume != "" {
		return writeErr(jsonRPCInvalidRequest, beh.invalidResume)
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

func assertCheckFailure(t *testing.T, adapter CodexAppServerAdapter, threadID, wantReason string) {
	t.Helper()
	rep := adapter.Check(t.Context(), threadID)
	if rep.Supported || rep.Reason != wantReason || rep.TargetState != "" {
		t.Fatalf("expected unsupported reason=%q empty TargetState, got %+v", wantReason, rep)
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

	// Server-initiated request with method + matching ID must be skipped cleanly.
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", sendServerReqBefore: true})
	if rep := adapter.Check(t.Context(), threadID); !rep.Supported || rep.TargetState != "idle" {
		t.Fatalf("expected server request skip to succeed, got %+v", rep)
	}

	cases := []struct {
		name       string
		beh        fakeCodexBehavior
		wantReason string
	}{
		{"omit_status", fakeCodexBehavior{threadStatus: "OMIT"}, domain.CallbackFailureUnsupportedClient},
		{"unknown_status", fakeCodexBehavior{threadStatus: "mystery_state"}, domain.CallbackFailureUnsupportedClient},
		{"upgrade_eof", fakeCodexBehavior{closeDuringUpgrade: true}, domain.CallbackFailureClientUnavailable},
		{"overload_init", fakeCodexBehavior{overloadInit: true, overloadInitMsg: "unsupported queue overloaded"}, domain.CallbackFailureClientUnavailable},
		{"overload_read", fakeCodexBehavior{overloadRead: true}, domain.CallbackFailureClientUnavailable},
		{"reject_init", fakeCodexBehavior{rejectInit: true}, domain.CallbackFailureUnsupportedClient},
		{"result_and_error", fakeCodexBehavior{readBothResultAndError: true}, domain.CallbackFailureUnsupportedClient},
		{"non_ws", fakeCodexBehavior{nonWS: true}, domain.CallbackFailureUnsupportedClient},
		{"unsupported_read", fakeCodexBehavior{unsupportedRead: true}, domain.CallbackFailureUnsupportedClient},
		{"missing_thread", fakeCodexBehavior{missingThread: true}, domain.CallbackFailureSessionUnavailable},
		{"unloaded_thread", fakeCodexBehavior{invalidRead: "thread/read failed: thread not loaded: " + threadID}, domain.CallbackFailureSessionUnavailable},
		{"invalid_read", fakeCodexBehavior{invalidRead: "invalid thread id"}, domain.CallbackFailureUnsupportedClient},
		{"missing_config", fakeCodexBehavior{invalidRead: "failed to load configuration: file not found"}, domain.CallbackFailureUnsupportedClient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.setBehavior(tc.beh)
			assertCheckFailure(t, adapter, threadID, tc.wantReason)
		})
	}

	srv.setBehavior(fakeCodexBehavior{threadStatus: "closed"})
	if rep := adapter.Check(t.Context(), threadID); rep.Supported || rep.Reason != domain.CallbackFailureSessionClosed {
		t.Fatalf("expected session_closed on closed thread, got %+v", rep)
	}

	srv.stop()
	assertCheckFailure(t, adapter, threadID, domain.CallbackFailureClientUnavailable)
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

func allowPreSend(context.Context) error { return nil }

func TestCodexAdapterPreStartValidationRefusesUnsafeTurnLaunch(t *testing.T) {
	threadID := uuid.NewV4().String()
	payload := makeTestPayload(t)
	srv := startFakeCodexServer(t, threadID, fakeCodexBehavior{threadStatus: "active"})
	adapter := CodexAppServerAdapter{Socket: srv.socketPath, Timeout: 5 * time.Second}

	// Nil pre-send guard must fail closed without launching turn/start.
	if res := adapter.Dispatch(t.Context(), threadID, payload, nil); res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureTemporaryError {
		t.Fatalf("nil pre-send guard must fail closed, got %+v", res)
	}

	// Active turn on thread/read -> session_busy, 0 resume, 0 turn/start.
	res := adapter.Dispatch(t.Context(), threadID, payload, allowPreSend)
	if res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureSessionBusy {
		t.Fatalf("expected session_busy while active, got %+v", res)
	}
	_, turns, resumes, _ := srv.snapshot()
	if turns != 0 || len(resumes) != 0 {
		t.Fatalf("active turn must not call resume/turn/start: turns=%d resumes=%d", turns, len(resumes))
	}

	// Pre-start protocol/state/overload refusals MUST NOT call turn/start.
	for _, tc := range []struct {
		name    string
		beh     fakeCodexBehavior
		outcome string
		reason  string
	}{
		{"omit_read_status", fakeCodexBehavior{threadStatus: "OMIT"}, domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient},
		{"missing_on_read", fakeCodexBehavior{invalidRead: "thread not found: " + threadID}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionUnavailable},
		{"missing_on_resume", fakeCodexBehavior{invalidResume: "no rollout found for thread id " + threadID}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionUnavailable},
		{"resume_active", fakeCodexBehavior{threadStatus: "idle", resumeStatus: "active"}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionBusy},
		{"resume_active_writer", fakeCodexBehavior{threadStatus: "notLoaded", invalidResume: "thread " + threadID + " already has an active writer"}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionBusy},
		{"resume_other_writer", fakeCodexBehavior{invalidResume: "thread " + uuid.NewV4().String() + " already has an active writer"}, domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient},
		{"resume_wrong_thread", fakeCodexBehavior{threadStatus: "idle", resumeWrongThread: true}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionUnavailable},
		{"resume_empty_result", fakeCodexBehavior{threadStatus: "idle", resumeEmptyResult: true}, domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient},
		{"resume_omit_status", fakeCodexBehavior{threadStatus: "idle", resumeStatus: "OMIT"}, domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient},
		{"overload_init", fakeCodexBehavior{overloadInit: true, overloadInitMsg: "unsupported text should not override -32001"}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureClientUnavailable},
		{"overload_read", fakeCodexBehavior{overloadRead: true}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureClientUnavailable},
		{"overload_resume", fakeCodexBehavior{threadStatus: "idle", overloadResume: true}, domain.CallbackAttemptRetryableFailure, domain.CallbackFailureClientUnavailable},
	} {
		srv.setBehavior(tc.beh)
		if res = adapter.Dispatch(t.Context(), threadID, payload, allowPreSend); res.Outcome != tc.outcome || res.FailureReason != tc.reason {
			t.Fatalf("%s: got %+v, want outcome=%s reason=%s", tc.name, res, tc.outcome, tc.reason)
		}
	}

	// Failing pre-send guard after thread/resume succeeds MUST abort BEFORE writing turn/start!
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle"})
	guardCalled := false
	res = adapter.Dispatch(t.Context(), threadID, payload, func(context.Context) error {
		guardCalled = true
		return io.EOF
	})
	if !guardCalled || res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureTemporaryError {
		t.Fatalf("failing pre-send guard must abort before turn/start: guardCalled=%v res=%+v", guardCalled, res)
	}

	_, turns, _, _ = srv.snapshot()
	if turns != 0 {
		t.Fatalf("expected 0 turn/start calls across all unsafe pre-start cases, got %d", turns)
	}
}

func assertPostStartUnknown(t *testing.T, adapter CodexAppServerAdapter, threadID, payload, wantReason string) {
	t.Helper()
	res := adapter.Dispatch(t.Context(), threadID, payload, allowPreSend)
	if res.Outcome != domain.CallbackAttemptUnknown || res.UnknownReason != wantReason {
		t.Fatalf("expected unknown/%s, got %+v", wantReason, res)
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
	res := adapter.Dispatch(t.Context(), threadID, payload, allowPreSend)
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

	// Confirmed -32601 on turn/start is diagnosed separately as unsupported_client.
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", unsupportedTurnStart: true})
	if res = adapter.Dispatch(t.Context(), threadID, payload, allowPreSend); res.Outcome != domain.CallbackAttemptUnsupportedClient || res.FailureReason != domain.CallbackFailureUnsupportedClient {
		t.Fatalf("-32601 on turn/start must be unsupported_client, got %+v", res)
	}

	// Post-turn/start RPC error, missing/contradictory receipts, result+error, and drops -> unknown (NEVER accepted/retryable)!
	unknownCases := []struct {
		name   string
		beh    fakeCodexBehavior
		reason string
	}{
		{"rpc_error_closed", fakeCodexBehavior{threadStatus: "idle", turnStartErrCode: -32603, turnStartErrMsg: "connection closed after submitting turn"}, domain.CallbackUnknownAmbiguousResponse},
		{"rpc_error_overloaded_after_start", fakeCodexBehavior{threadStatus: "idle", turnStartErrCode: jsonRPCOverloaded, turnStartErrMsg: "Server overloaded; retry later."}, domain.CallbackUnknownAmbiguousResponse},
		{"result_and_error", fakeCodexBehavior{threadStatus: "idle", turnBothResultAndError: true}, domain.CallbackUnknownAmbiguousResponse},
		{"drop_after_turn_start", fakeCodexBehavior{threadStatus: "idle", dropAfterTurnStart: true}, domain.CallbackUnknownTransportDisconnected},
	}
	for _, raw := range []string{
		`null`,
		`{}`,
		`{"ok":true}`,
		`{"turn":{}}`,
		`{"turn":{"id":"t1","status":"failed"}}`,
		`{"turn":{"id":"t1","status":"unrecognized_status"}}`,
		`{"turnId":"t1","turn":{"id":"t2"}}`,
		`{"turnId":"t1","status":"queued","turn":{"id":"t1","status":"running"}}`,
		`{"turnId":"t1","threadId":"` + uuid.NewV4().String() + `"}`,
		`{"turn":{"id":"t1","threadId":"` + uuid.NewV4().String() + `"}}`,
	} {
		unknownCases = append(unknownCases, struct {
			name   string
			beh    fakeCodexBehavior
			reason string
		}{raw, fakeCodexBehavior{threadStatus: "idle", turnStartRawResult: json.RawMessage(raw)}, domain.CallbackUnknownAmbiguousResponse})
	}
	for _, tc := range unknownCases {
		srv.setBehavior(tc.beh)
		assertPostStartUnknown(t, adapter, threadID, payload, tc.reason)
	}
}

func TestCodexAdapterCancellationAbortsBlockedIOAndPreventsTurnStart(t *testing.T) {
	threadID := uuid.NewV4().String()
	payload := makeTestPayload(t)
	srv := startFakeCodexServer(t, threadID, fakeCodexBehavior{hangOnRead: true})
	adapter := CodexAppServerAdapter{Socket: srv.socketPath, Timeout: 10 * time.Second}

	// 1. Cancel while blocked reading thread/read aborts promptly (not waiting 10s).
	ctx1, cancel1 := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel1()
	start := time.Now()
	rep := adapter.Check(ctx1, threadID)
	if rep.Supported || rep.Reason != domain.CallbackFailureClientUnavailable || time.Since(start) > 2*time.Second {
		t.Fatalf("blocked Check did not abort promptly on cancel: rep=%+v elapsed=%v", rep, time.Since(start))
	}

	// 2. Cancel at the pre-send guard, after resume and before any turn/start bytes.
	// Canceling from the server after replying to resume races the client's write.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle"})
	res := adapter.Dispatch(ctx2, threadID, payload, func(context.Context) error {
		cancel2()
		return nil
	})
	if res.Outcome != domain.CallbackAttemptRetryableFailure || res.FailureReason != domain.CallbackFailureTemporaryError {
		t.Fatalf("cancel before turn/start must return retryable_failure/temporary_error, got %+v", res)
	}
	_, turns, _, _ := srv.snapshot()
	if turns != 0 {
		t.Fatalf("expected 0 turn/start calls when canceled before send, got %d", turns)
	}

	// 3. Cancel while blocked waiting for turn/start response aborts promptly as unknown/interrupted.
	ctx3, cancel3 := context.WithCancel(t.Context())
	defer cancel3()
	release := make(chan struct{})
	defer close(release)
	srv.setBehavior(fakeCodexBehavior{threadStatus: "idle", onTurnStart: func() {
		cancel3()
		<-release
	}})
	start = time.Now()
	res = adapter.Dispatch(ctx3, threadID, payload, allowPreSend)
	if res.Outcome != domain.CallbackAttemptUnknown || res.UnknownReason != domain.CallbackUnknownInterrupted || time.Since(start) > 2*time.Second {
		t.Fatalf("blocked turn/start did not abort promptly as unknown/interrupted: res=%+v elapsed=%v", res, time.Since(start))
	}
}
