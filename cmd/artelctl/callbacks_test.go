package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCallbacksCLIValidationAndUnsupportedCheckExit3(t *testing.T) {
	// Help works with exit 0.
	var out, errOut bytes.Buffer
	if code := run([]string{"callbacks", "--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artelctl callbacks") {
		t.Fatalf("callbacks --help: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// Reject agent-file, non-UUID conversation, unsupported bind clients (including claude/agy), missing cursor on receive.
	cases := [][]string{
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "agterm", "--conversation", uuid.NewV4().String()},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "claude", "--conversation", "sess-123"},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "agy", "--conversation", "conv-123"},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "codex", "--conversation", "latest"},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "codex", "--conversation", uuid.NewV4().String(), "--agent-file", "/tmp/grant"},
		{"callbacks", "receive", "--request", uuid.NewV4().String(), "--client", "claude", "--cursor-file", filepath.Join(t.TempDir(), "c.json")},
		{"callbacks", "receive", "--request", uuid.NewV4().String(), "--client", "agy", "--cursor-file", filepath.Join(t.TempDir(), "c.json")},
		{"callbacks", "receive", "--request", uuid.NewV4().String(), "--client", "codex", "--codex-socket", "/tmp/codex.sock"},
		{"callbacks", "ack", "--callback", uuid.NewV4().String()},
		{"callbacks", "confirm-reply", "--callback", uuid.NewV4().String()},
	}
	for _, args := range cases {
		out.Reset()
		errOut.Reset()
		if code := run(args, &out, &errOut); code != 2 {
			t.Fatalf("%v: got exit %d want 2 (out=%q err=%q)", args, code, out.String(), errOut.String())
		}
	}

	// `callbacks check` with unsupported clients (agterm, claude, agy) returns exit 3 and structured JSON diagnostic.
	for _, unreg := range []string{"agterm", "claude", "agy"} {
		out.Reset()
		errOut.Reset()
		code := run([]string{"callbacks", "check", "--client", unreg, "--conversation", uuid.NewV4().String()}, &out, &errOut)
		if code != 3 || errOut.Len() != 0 {
			t.Fatalf("unsupported client %q check: code=%d out=%q err=%q", unreg, code, out.String(), errOut.String())
		}
		var rep callbacks.CapabilityReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Supported || rep.Reason != domain.CallbackFailureUnsupportedClient || rep.Client != unreg {
			t.Fatalf("unexpected check report for %q: %q err=%v", unreg, out.String(), err)
		}
	}

	// `callbacks check` against missing codex socket returns exit 3 with client_unavailable.
	out.Reset()
	errOut.Reset()
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	code := run([]string{"callbacks", "check", "--client", "codex", "--codex-socket", missingSock, "--conversation", uuid.NewV4().String()}, &out, &errOut)
	if code != 3 || errOut.Len() != 0 {
		t.Fatalf("missing socket check: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	var rep callbacks.CapabilityReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Supported || rep.Reason != domain.CallbackFailureClientUnavailable {
		t.Fatalf("unexpected missing socket report: %q err=%v", out.String(), err)
	}

	// Pre-configured initiator CLI context via ARTEL_ENDPOINT / ARTEL_TOKEN_FILE:
	// non-loopback ARTEL_ENDPOINT is rejected with exit 2; explicit --endpoint overrides env.
	t.Setenv("ARTEL_ENDPOINT", "http://example.com:7331")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"callbacks", "list"}, &out, &errOut); code != 2 {
		t.Fatalf("non-loopback ARTEL_ENDPOINT: got exit %d want 2 (err=%q)", code, errOut.String())
	}
	t.Setenv("ARTEL_ENDPOINT", "http://127.0.0.1:7331")
	t.Setenv("ARTEL_TOKEN_FILE", filepath.Join(t.TempDir(), "missing.token"))
	out.Reset()
	errOut.Reset()
	if code := run([]string{"callbacks", "list"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "owner credential unavailable or unsafe") {
		t.Fatalf("missing ARTEL_TOKEN_FILE: got exit %d err=%q", code, errOut.String())
	}
}

type cliTestRoomAdapter struct {
	mu           sync.Mutex
	dispatchHook func(convID, payload string) callbacks.DispatchResult
	checked      []string
	dispatches   int
}

func (a *cliTestRoomAdapter) Client() string { return "testchat" }

func (a *cliTestRoomAdapter) Check(_ context.Context, convID string) callbacks.CapabilityReport {
	a.mu.Lock()
	a.checked = append(a.checked, convID)
	a.mu.Unlock()
	return callbacks.CapabilityReport{
		Client:         "testchat",
		ConversationID: convID,
		Supported:      true,
		TargetState:    "idle",
		Diagnostic:     "testchat ready",
	}
}

func (a *cliTestRoomAdapter) Dispatch(ctx context.Context, convID, payload string, beforeSend callbacks.PreSendGuard) callbacks.DispatchResult {
	if beforeSend == nil {
		return callbacks.DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureTemporaryError}
	}
	if err := beforeSend(ctx); err != nil {
		return callbacks.DispatchResult{Outcome: domain.CallbackAttemptRetryableFailure, FailureReason: domain.CallbackFailureTemporaryError}
	}
	a.mu.Lock()
	a.dispatches++
	hook := a.dispatchHook
	a.mu.Unlock()
	if hook != nil {
		return hook(convID, payload)
	}
	return callbacks.DispatchResult{Outcome: domain.CallbackAttemptAccepted, ClientRef: "cli-room-1"}
}

func cliNormalizeRoom(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "room:") {
		return "", false
	}
	slug := strings.TrimPrefix(lower, "room:")
	if len(slug) == 0 || len(slug) > 64 {
		return "", false
	}
	for i := range len(slug) {
		c := slug[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return "", false
		}
	}
	return "room:" + slug, true
}

type cliMultiClientEnv struct {
	s         *store.Store
	reg       *callbacks.Registry
	adapter   *cliTestRoomAdapter
	endpoint  string
	tokenFile string
	reqID     string
	dir       string
}

func setupCLIMultiClientEnv(t *testing.T) cliMultiClientEnv {
	t.Helper()
	adapter := &cliTestRoomAdapter{}
	reg, err := callbacks.DefaultRegistry().With(callbacks.AdapterRegistration{
		Spec:  domain.CallbackClientSpec{Name: "testchat", NormalizeConversationID: cliNormalizeRoom},
		Build: func(callbacks.AdapterConfig) (callbacks.Adapter, error) { return adapter, nil },
	})
	if err != nil {
		t.Fatalf("build test registry: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetCallbackClients(reg.Clients())

	token := strings.Repeat("e", 64)
	tokenFile := filepath.Join(dir, "owner.token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(t.Context())
	t.Cleanup(srvCancel)
	var handler http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	handler = api.Protect(token, srv.Listener.Addr().String(), api.New(srvCtx, s))
	t.Cleanup(srv.Close)

	a := app.New(s)
	projRoot := filepath.Join(dir, "repo")
	if err := os.MkdirAll(projRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	pRes, err := a.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: new("CLIMulti"), RootPath: new(projRoot),
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj struct{ ID string }
	if err := json.Unmarshal(pRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	rRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "CLI multi-client test",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(rRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return cliMultiClientEnv{s: s, reg: reg, adapter: adapter, endpoint: srv.URL, tokenFile: tokenFile, reqID: req.ID, dir: dir}
}

func (e cliMultiClientEnv) run(ctx context.Context, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := callbacksCmdWithRegistry(ctx, args, &out, &errOut, e.reg)
	return code, out.String(), errOut.String()
}

func assertCLIMultiClientCheckAndBind(t *testing.T, env cliMultiClientEnv) {
	t.Helper()
	code, outStr, errStr := env.run(t.Context(), "check", "--client", "testchat", "--conversation", "ROOM:Alpha-42")
	if code != 0 || errStr != "" {
		t.Fatalf("check testchat: code=%d out=%q err=%q", code, outStr, errStr)
	}
	var rep callbacks.CapabilityReport
	if err := json.Unmarshal([]byte(outStr), &rep); err != nil || !rep.Supported || rep.Client != "testchat" || rep.ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected testchat check report: %q err=%v", outStr, err)
	}
	if code, _, _ := env.run(t.Context(), "check", "--client", "testchat", "--codex-socket", filepath.Join(env.dir, "x.sock"), "--conversation", "room:alpha-42"); code != 2 {
		t.Fatalf("expected exit 2 for --codex-socket on testchat, got %d", code)
	}
	// Non-ASCII U+212A (folds to 'k' under strings.ToLower) must be rejected consistently in check and bind.
	if code, _, _ := env.run(t.Context(), "check", "--client", "testchat", "--conversation", "room:\u212a"); code != 2 {
		t.Fatalf("expected exit 2 for non-ASCII U+212A in check, got %d", code)
	}
	if code, _, _ := env.run(t.Context(), "bind", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--request", env.reqID, "--client", "testchat", "--conversation", "room:\u212a"); code != 2 {
		t.Fatalf("expected exit 2 for non-ASCII U+212A in bind, got %d", code)
	}

	code, outStr, errStr = env.run(t.Context(), "bind", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--request", env.reqID, "--client", "testchat", "--conversation", "ROOM:Alpha-42")
	if code != 0 || errStr != "" {
		t.Fatalf("bind testchat: code=%d out=%q err=%q", code, outStr, errStr)
	}
	var bound domain.CallbackBinding
	if err := json.Unmarshal([]byte(outStr), &bound); err != nil || bound.Client != "testchat" || bound.ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected bound output: %q err=%v", outStr, err)
	}
	code, outStr, errStr = env.run(t.Context(), "check", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--client", "testchat", "--request", env.reqID)
	if code != 0 || errStr != "" {
		t.Fatalf("check testchat by request: code=%d out=%q err=%q", code, outStr, errStr)
	}
	code, outStr, _ = env.run(t.Context(), "check", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--client", "codex", "--codex-socket", filepath.Join(env.dir, "codex.sock"), "--request", env.reqID)
	if code != 3 || !strings.Contains(outStr, domain.CallbackFailureUnsupportedClient) {
		t.Fatalf("expected exit 3 unsupported_client when checking testchat binding with codex, got code=%d out=%q", code, outStr)
	}
}

func assertCLIMultiClientReceiveAndRecovery(t *testing.T, env cliMultiClientEnv) {
	t.Helper()
	unknownSent := make(chan struct{})
	var sentOnce sync.Once
	env.adapter.mu.Lock()
	env.adapter.dispatchHook = func(convID, _ string) callbacks.DispatchResult {
		if convID != "room:alpha-42" {
			t.Errorf("expected canonical room:alpha-42, got %q", convID)
		}
		sentOnce.Do(func() { close(unknownSent) })
		return callbacks.DispatchResult{Outcome: domain.CallbackAttemptUnknown, UnknownReason: domain.CallbackUnknownTransportDisconnected}
	}
	env.adapter.mu.Unlock()

	if _, err := env.s.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", RequestID: env.reqID, Actor: domain.Coordinator}, uuid.NewV4().String(), store.RequestInput{
		Question: "CLI room unknown", Scope: "cli", Options: []string{"1", "2"}, Recommendation: "1",
	}); err != nil {
		t.Fatal(err)
	}

	recCtx, recCancel := context.WithCancel(t.Context())
	var recOut, recErr bytes.Buffer
	recDone := make(chan int, 1)
	go func() {
		recDone <- callbacksCmdWithRegistry(recCtx, []string{
			"receive", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--client", "testchat", "--request", env.reqID,
			"--cursor-file", filepath.Join(env.dir, "cli-room.cursor.json"), "--retry-interval", "100ms",
		}, &recOut, &recErr, env.reg)
	}()

	select {
	case <-unknownSent:
	case <-time.After(5 * time.Second):
		recCancel()
		t.Fatalf("timed out waiting for CLI receive dispatch; err=%q out=%q", recErr.String(), recOut.String())
	}
	cbID := waitForUnknownCallbackID(t, env.s, env.reqID)
	recCancel()
	if code := <-recDone; code != 0 {
		t.Fatalf("CLI receive exited %d; err=%q out=%q", code, recErr.String(), recOut.String())
	}

	code, outStr, errStr := env.run(t.Context(), "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--callback", cbID)
	if code != 0 || errStr != "" {
		t.Fatalf("callbacks show: code=%d out=%q err=%q", code, outStr, errStr)
	}
	var shown callbackShowOutput
	if err := json.Unmarshal([]byte(outStr), &shown); err != nil || shown.Recovery == nil || !strings.Contains(shown.Recovery.Warning, "room:alpha-42") {
		t.Fatalf("expected non-nil recovery in callbacks show for room:alpha-42, got %q err=%v", outStr, err)
	}

	code, outStr, errStr = env.run(t.Context(), "details", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--callback", cbID)
	if code != 0 || errStr != "" {
		t.Fatalf("callbacks details: code=%d out=%q err=%q", code, outStr, errStr)
	}
	var det callbacks.CallbackDetails
	if err := json.Unmarshal([]byte(outStr), &det); err != nil || det.Recovery == nil || !strings.Contains(det.Recovery.Warning, "room:alpha-42") {
		t.Fatalf("expected non-nil recovery in callbacks details for room:alpha-42, got %q err=%v", outStr, err)
	}
}

func waitForUnknownCallbackID(t *testing.T, s *store.Store, reqID string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		page, err := s.ListCallbacks(t.Context(), store.CallbackQuery{RequestID: reqID})
		if err == nil && len(page.Callbacks) == 1 && page.Callbacks[0].State == domain.CallbackStateUnknown {
			return page.Callbacks[0].ID
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("timed out waiting for callback to enter unknown state")
	return ""
}

func TestCallbacksCLIMultiClientRegistryCheckBindReceiveAndRecovery(t *testing.T) {
	// Visible failure: CLI callbacks bind/check/receive/show/details rejects a
	// second registered adapter with a non-UUID address, routes it to Codex,
	// demands --codex-socket, or omits recovery guidance for non-UUID addresses.
	env := setupCLIMultiClientEnv(t)
	assertCLIMultiClientCheckAndBind(t, env)
	assertCLIMultiClientReceiveAndRecovery(t, env)
}
