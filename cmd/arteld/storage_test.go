package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func TestDatabaseFailureIsFatalAndRedacted(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	lock, err := local.Acquire(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(data, "artel.sqlite")
	original := []byte("not a database; private diagnostic sentinel")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	code := serveTest(t, t.Context(), []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", filepath.Join(base, "private", "token")}, &out, &diagnostic)
	if code != 1 || out.Len() != 0 || diagnostic.String() != "arteld: cannot initialize database\n" {
		t.Fatal("unsafe database failure handling")
	}
	// #nosec G304 -- Test-owned database fixture under t.TempDir only.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("failed startup replaced database")
	}
	assertUnlocked(t, data)
}

func startCallbackTestDaemon(t *testing.T, callbackClients *domain.CallbackClientRegistry) (string, string, func()) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	tokenFile := filepath.Join(base, "private", "token")
	pr, pw := io.Pipe()
	var errOut bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	args := []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile}
	scope := newTestScope(t)
	go func() {
		defer func() { _ = pw.Close() }()
		done <- serveInScope(ctx, args, pw, &errOut, scope, callbackClients)
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		cancel()
		t.Fatalf("read daemon ready line: %v (err=%q)", err, errOut.String())
	}
	addr, ok := strings.CutPrefix(strings.TrimSpace(line), "arteld: listening ")
	if !ok || addr == "" {
		cancel()
		t.Fatalf("unexpected daemon ready line %q", line)
	}
	token, err := local.ReadToken(tokenFile)
	if err != nil {
		cancel()
		t.Fatalf("read owner token: %v", err)
	}
	stop := func() {
		cancel()
		_ = pr.Close()
		if code := <-done; code != 0 {
			t.Fatalf("daemon exited %d: %q", code, errOut.String())
		}
	}
	localtest.RegisterDirectory(t, "https://"+addr, local.OwnerDirectory(scope.lockBase))
	return "https://" + addr, token, stop
}

func createDaemonRequest(t *testing.T, endpoint, token string) string {
	t.Helper()
	projRoot := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(projRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	projBody := daemonJSONCall(t, endpoint, token, "POST", "/v1/projects", map[string]any{
		"name": "DaemonCB", "root_path": projRoot,
	}, 201)
	var proj struct{ ID string }
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}
	reqBody := daemonJSONCall(t, endpoint, token, "POST", "/acp/v1/requests", map[string]any{
		"project_id": proj.ID, "goal": "Verify daemon callback registry wiring",
	}, 200)
	var req domain.Request
	if err := json.Unmarshal(reqBody, &req); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func daemonJSONCall(t *testing.T, endpoint, token, method, path string, payload any, wantStatus int) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", uuid.NewV4().String())
	client := localtest.Daemon(t, endpoint).HTTPClient(5 * time.Second)
	// #nosec G704 -- Test-owned ephemeral loopback daemon listener.
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, resp.StatusCode, wantStatus, string(respBody))
	}
	return respBody
}

func TestDaemonUsesSharedCallbackClientRegistryOnStartup(t *testing.T) {
	// Visible failure: arteld opens Store with an independent default client list
	// rather than callbacks.DefaultRegistry().Clients(), or accepts non-ASCII raw
	// addresses on bind that fail OpenAPI/claim validation.
	endpoint, token, stop := startCallbackTestDaemon(t, nil)
	defer stop()
	reqID := createDaemonRequest(t, endpoint, token)

	cbClient, err := callbacks.NewClient(localtest.Daemon(t, endpoint), token)
	if err != nil {
		t.Fatal(err)
	}
	defer cbClient.Close()

	// Production arteld path accepts codex with uppercase ASCII UUID (normalized) and rejects unregistered clients.
	upperUUID := strings.ToUpper(uuid.NewV4().String())
	bound, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: upperUUID,
	})
	if err != nil || bound.ConversationID != strings.ToLower(upperUUID) {
		t.Fatalf("production arteld codex bind failed: bound=%+v err=%v", bound, err)
	}
	if _, err := cbClient.PutBinding(t.Context(), reqID, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "claude", ConversationID: "sess-1", ExpectedVersion: &bound.Version,
	}); err == nil {
		t.Fatal("production arteld must reject unregistered claude client")
	}

	// Custom shared registry passed into serveWithCallbackClients wires Store at open time before any API call.
	extClients, err := callbacks.DefaultRegistry().Clients().With(domain.CallbackClientSpec{
		Name: "testchat",
		NormalizeConversationID: func(raw string) (string, bool) {
			lower := strings.ToLower(raw)
			if !strings.HasPrefix(lower, "room:") || len(lower) <= len("room:") {
				return "", false
			}
			return lower, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ep2, tok2, stop2 := startCallbackTestDaemon(t, extClients)
	defer stop2()
	reqID2 := createDaemonRequest(t, ep2, tok2)
	cbClient2, err := callbacks.NewClient(localtest.Daemon(t, ep2), tok2)
	if err != nil {
		t.Fatal(err)
	}
	defer cbClient2.Close()

	if _, err := cbClient2.PutBinding(t.Context(), reqID2, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "testchat", ConversationID: "room:\u212a",
	}); err == nil {
		t.Fatal("arteld must reject non-ASCII U+212A conversation_id before normalization")
	}
	b2, err := cbClient2.PutBinding(t.Context(), reqID2, uuid.NewV4().String(), store.PutCallbackBindingInput{
		Client: "testchat", ConversationID: "ROOM:Alpha-42",
	})
	if err != nil || b2.Client != "testchat" || b2.ConversationID != "room:alpha-42" {
		t.Fatalf("arteld with shared test registry failed bind: %+v err=%v", b2, err)
	}
}
