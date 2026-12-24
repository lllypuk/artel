package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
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

func seedV34DaemonCompatibilityFixture(t *testing.T, dbPath, repoDir string) (string, string) {
	t.Helper()
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := domain.Project{
		ID: uuid.NewV4().String(), Name: "LegacyDaemonProj", RootPath: repoDir,
		Version: 1, CreatedAt: "2026-12-20T00:00:00Z", UpdatedAt: "2026-12-20T00:00:00Z",
	}
	if _, err := s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: proj.ID}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects = append(snap.Projects, proj)
		snap.Queues[proj.ID] = []string{}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "project.create", ProjectID: proj.ID, Timestamp: proj.CreatedAt, Changes: []store.Change{}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reqRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Linked legacy epic request",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return proj.ID, req.ID
}

func assertV34DaemonDBUnchanged(t *testing.T, dbPath, reqID string) {
	t.Helper()
	checkDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = checkDB.Close() }()
	var version int
	var phase string
	if err := checkDB.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 34 {
		t.Fatalf("user_version mutated on failed startup: version=%d err=%v", version, err)
	}
	if err := checkDB.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&phase); err != nil || phase != "setup" {
		t.Fatalf("RecoverACP ran despite failed compatibility check: phase=%q err=%v", phase, err)
	}
}

// Observable failure: starting arteld against a v34 database that still holds
// legacy epic goal links, epic research records, or a damaged historical epic
// schema could either silently open/upgrade, run RecoverACP before rejecting
// the database, or hide the compatibility failure behind a generic database error.
func TestArteldRefusesIncompatibleV34EpicDBBeforeRecovery(t *testing.T) {
	cases := []struct {
		name    string
		corrupt func(t *testing.T, rawDB *sql.DB, projID, repoDir, reqID string)
	}{
		{
			name: "linked_epic_goal_request",
			corrupt: func(t *testing.T, rawDB *sql.DB, projID, _, reqID string) {
				goalID := uuid.NewV4().String()
				now := "2026-12-20T00:00:00Z"
				for _, stmt := range []struct {
					q    string
					args []any
				}{
					{"INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)", []any{goalID, projID, "epic-1", now, `{"id":"` + goalID + `"}`}},
					{"INSERT INTO epic_goal_versions(goal_id,version,created_by,created_at,record) VALUES(?,1,'owner',?,?)", []any{goalID, now, `{"version":1}`}},
					{"INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)", []any{reqID, goalID, projID, now}},
				} {
					if _, err := rawDB.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "epic_research_attempt_row",
			corrupt: func(t *testing.T, rawDB *sql.DB, projID, repoDir, _ string) {
				goalID := uuid.NewV4().String()
				opID := uuid.NewV4().String()
				now := "2026-12-20T00:00:00Z"
				for _, stmt := range []struct {
					q    string
					args []any
				}{
					{"INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)", []any{goalID, projID, "epic-1", now, `{"id":"` + goalID + `"}`}},
					{"INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at) VALUES(?,'epic_research',?,?,'succeeded','','',0,?,?)", []any{opID, projID, repoDir, now, now}},
					{"INSERT INTO epic_research_attempts(operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,produced_version,active,research_mode,profile_fingerprint) VALUES(?,?,?,0,'',?,?,NULL,0,'','')", []any{opID, goalID, projID, filepath.Join(repoDir, ".git"), strings.Repeat("a", 40)}},
				} {
					if _, err := rawDB.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "dropped_epic_goal_requests_table",
			corrupt: func(t *testing.T, rawDB *sql.DB, _, _, _ string) {
				if _, err := rawDB.ExecContext(t.Context(), "DROP TABLE epic_goal_requests"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "dropped_request_plan_versions_table",
			corrupt: func(t *testing.T, rawDB *sql.DB, _, _, _ string) {
				if _, err := rawDB.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF; DROP TABLE request_plan_versions;"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing_request_plan_versions_record",
			corrupt: func(t *testing.T, rawDB *sql.DB, _, _, _ string) {
				if _, err := rawDB.ExecContext(t.Context(), `PRAGMA foreign_keys=OFF;
DROP TABLE request_plan_versions;
CREATE TABLE request_plan_versions (request_id TEXT NOT NULL, version INTEGER NOT NULL, author TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY (request_id, version));`); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			dataDir := filepath.Join(base, "data")
			tokenFile := filepath.Join(base, "private", "token")
			repoDir := filepath.Join(base, "repo")
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dataDir, "artel.sqlite")
			projID, reqID := seedV34DaemonCompatibilityFixture(t, dbPath, repoDir)

			rawDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			tc.corrupt(t, rawDB, projID, repoDir, reqID)
			for _, stmt := range []struct {
				q    string
				args []any
			}{
				{"UPDATE acp_assignments SET phase='setup', claim='claim-pre-crash' WHERE request_id=? AND participant='coordinator'", []any{reqID}},
				{"DROP TABLE legacy_request_epic_keys", nil},
				{"PRAGMA user_version=34", nil},
			} {
				if _, err := rawDB.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
					t.Fatal(err)
				}
			}
			if err := rawDB.Close(); err != nil {
				t.Fatal(err)
			}

			var out, errOut bytes.Buffer
			code := serveTest(t, t.Context(), []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile}, &out, &errOut)
			if code != 1 || out.Len() != 0 {
				t.Fatalf("expected daemon exit 1 with empty stdout, got code=%d stdout=%q stderr=%q", code, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), "incompatible legacy epic data") {
				t.Fatalf("expected clear compatibility error on stderr, got %q", errOut.String())
			}
			assertV34DaemonDBUnchanged(t, dbPath, reqID)
			assertUnlocked(t, dataDir)
		})
	}
}
