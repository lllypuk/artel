package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type epicCLIEnv struct {
	t          *testing.T
	dbPath     string
	home       string
	tokenPath  string
	ownerToken string
	store      *store.Store
	server     *httptest.Server
	endpoint   string
}

func newEpicCLIEnv(t *testing.T) *epicCLIEnv {
	t.Helper()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	home := filepath.Join(root, "home")
	for _, dir := range []string{dataDir, home, filepath.Join(home, "private")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(home, "private", "owner.token")
	ownerToken, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	env := &epicCLIEnv{
		t:          t,
		dbPath:     filepath.Join(dataDir, "artel.sqlite"),
		home:       home,
		tokenPath:  tokenPath,
		ownerToken: ownerToken,
	}
	env.startDaemon()
	t.Cleanup(func() { env.stopDaemon() })
	return env
}

func (e *epicCLIEnv) startDaemon() {
	e.t.Helper()
	s, err := store.Open(e.t.Context(), e.dbPath)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := s.RecoverACP(e.t.Context()); err != nil {
		_ = s.Close()
		e.t.Fatal(err)
	}
	mux := api.New(e.t.Context(), s)
	srv := localtest.NewServer(e.t, api.Protect(e.ownerToken, "", mux))
	// Re-wrap with exact listening host so api.Protect validates r.Host identically to arteld.
	host := strings.TrimPrefix(srv.URL, "https://")
	srv.Config.Handler = api.Protect(e.ownerToken, host, mux)
	e.store = s
	e.server = srv
	e.endpoint = srv.URL
}

func (e *epicCLIEnv) stopDaemon() {
	if e.server != nil {
		e.server.Close()
		e.server = nil
	}
	if e.store != nil {
		_ = e.store.Close()
		e.store = nil
	}
}

func (e *epicCLIEnv) restartDaemon() {
	e.t.Helper()
	e.stopDaemon()
	e.startDaemon()
}

func (e *epicCLIEnv) createProject(name string) domain.Project {
	e.t.Helper()
	repo := filepath.Join(e.t.TempDir(), name)
	if err := os.Mkdir(repo, 0o700); err != nil {
		e.t.Fatal(err)
	}
	initCLIGitRepo(e.t, repo)
	res, err := app.New(e.store).Execute(e.t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &name,
		RootPath: &repo,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(res.Body, &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *epicCLIEnv) createRequest(projectID, goal, epicKey string) domain.Request {
	e.t.Helper()
	args := []string{"create", "--project", projectID, "--goal", goal}
	if epicKey != "" {
		args = append(args, "--epic-key", epicKey)
	}
	raw, _ := e.runOwner(0, args...)
	var r domain.Request
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *epicCLIEnv) runOwner(wantCode int, args ...string) (string, string) {
	e.t.Helper()
	e.t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e.t.Setenv("ARTEL_TOKEN_FILE", "")
	e.t.Setenv("ARTEL_ENDPOINT", "")
	var out, errOut bytes.Buffer
	full := append([]string{"requests"}, append(args, "--endpoint", e.endpoint, "--token-file", e.tokenPath)...)
	code := run(full, &out, &errOut)
	if code != wantCode {
		e.t.Fatalf("owner %v exit=%d want=%d\nout=%s\nerr=%s", args, code, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func (e *epicCLIEnv) runAgent(agentFile string, wantCode int, args ...string) (string, string) {
	e.t.Helper()
	e.t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	e.t.Setenv("ARTEL_TOKEN_FILE", "")
	e.t.Setenv("ARTEL_ENDPOINT", "")
	var out, errOut bytes.Buffer
	full := append([]string{"requests"}, append(args, "--endpoint", e.endpoint, "--agent-file", agentFile)...)
	code := run(full, &out, &errOut)
	if code != wantCode {
		e.t.Fatalf("agent %v exit=%d want=%d\nout=%s\nerr=%s", args, code, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func (e *epicCLIEnv) claimGrantFile(projectID, requestID, participant, session, fileName string) (*store.ACPAssignment, string) {
	e.t.Helper()
	var held []*store.ACPAssignment
	var target *store.ACPAssignment
	for range 16 {
		work, err := e.store.ClaimProjectWork(e.t.Context(), projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 16})
		if err != nil {
			e.t.Fatal(err)
		}
		if work == nil || work.Assignment == nil {
			break
		}
		if work.Assignment.RequestID == requestID && work.Assignment.Participant == participant {
			target = work.Assignment
			break
		}
		held = append(held, work.Assignment)
	}
	for _, other := range held {
		if err := e.store.ReleaseACPSetup(e.t.Context(), other, "profile-a", store.ACPTurnStart{}); err != nil {
			e.t.Fatal(err)
		}
	}
	if target == nil {
		e.t.Fatalf("could not claim (%s, %s) in project %s", requestID, participant, projectID)
	}
	if err := e.store.StartACPPrompt(e.t.Context(), target, session, "profile-a"); err != nil {
		e.t.Fatal(err)
	}
	instance, err := e.store.RequestInstance(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	grant := app.NewClaimCredential(e.ownerToken, instance, requestID, participant, target.Claim)
	record := localtest.Record(e.t, e.server)
	grant.Daemon = &record
	data, err := json.Marshal(grant)
	if err != nil {
		e.t.Fatal(err)
	}
	path := filepath.Join(e.home, "private", fileName)
	if err := local.WritePrivateFile(path, data, true); err != nil {
		e.t.Fatal(err)
	}
	return target, path
}

// Update only the fixture's public TLS record to exercise stale-claim
// rejection by the daemon independently of its new listener identity.
func (e *epicCLIEnv) rebindStaleGrant(path string) string {
	e.t.Helper()
	data, err := local.ReadPrivateFile(path)
	if err != nil {
		e.t.Fatal(err)
	}
	var grant app.RequestCredential
	if err := json.Unmarshal(data, &grant); err != nil {
		e.t.Fatal(err)
	}
	record := localtest.Record(e.t, e.server)
	grant.Daemon = &record
	data, err = json.Marshal(grant)
	if err != nil {
		e.t.Fatal(err)
	}
	path += ".stale"
	if err := local.WritePrivateFile(path, data, false); err != nil {
		e.t.Fatal(err)
	}
	return path
}

func mustUnmarshalJSON[T any](t *testing.T, raw string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return v
}

func assertEpicCLIRejections(t *testing.T, env *epicCLIEnv, reqA domain.Request, grantA, grantDevB, grantUnbound string) {
	t.Helper()
	// CLI argument validation failures (exit code 2).
	env.runAgent(grantA, 2, "epic-publish", "--text", "   ")
	env.runAgent(grantDevB, 2, "epic-ack", "--through-seq", "0")
	env.runAgent(grantDevB, 2, "epic-channel", "--limit", "0")

	// Owner CLI calls to epic channel fail with HTTP 403 (exit code 1).
	if _, errText := env.runOwner(1, "epic-publish", "--request", reqA.ID, "--text", "owner"); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for owner publish, got %s", errText)
	}
	if _, errText := env.runOwner(1, "epic-channel", "--request", reqA.ID, "--history"); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for owner history, got %s", errText)
	}

	// Static non-claim credential fails with HTTP 401 (exit code 1).
	staticPath := filepath.Join(env.home, "private", "static-a.grant")
	env.runOwner(0, "credential", "--request", reqA.ID, "--participant", domain.Coordinator, "--output", staticPath)
	if _, errText := env.runAgent(staticPath, 1, "epic-channel"); !strings.Contains(errText, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for static credential, got %s", errText)
	}

	// Unbound request fails with HTTP 403.
	if _, errText := env.runAgent(grantUnbound, 1, "epic-publish", "--text", "unbound"); !strings.Contains(errText, "HTTP 403") {
		t.Fatalf("expected HTTP 403 for unbound request, got %s", errText)
	}
}

func assertEpicCLIForeignAndScopeIsolation(t *testing.T, env *epicCLIEnv, grantDevB, grantOtherEpic, grantOtherProj string, foreignReqID string) {
	t.Helper()
	for _, cmd := range [][]string{
		{"show", "--request", foreignReqID},
		{"channel", "--request", foreignReqID},
		{"epic-channel", "--request", foreignReqID},
	} {
		if _, errOut := env.runAgent(grantDevB, 1, cmd...); !strings.Contains(errOut, "HTTP 401") {
			t.Fatalf("expected HTTP 401 for foreign %v, got %s", cmd, errOut)
		}
	}
	for _, grantFile := range []string{grantOtherEpic, grantOtherProj} {
		raw, _ := env.runAgent(grantFile, 0, "epic-channel", "--history")
		if p := mustUnmarshalJSON[domain.EpicChannelPage](t, raw); len(p.Items) != 0 {
			t.Fatalf("cross-scope leakage: %+v", p)
		}
		if _, errOut := env.runAgent(grantFile, 1, "epic-ack", "--through-seq", "1"); !strings.Contains(errOut, "HTTP 409") {
			t.Fatalf("expected HTTP 409 for cross-scope ack, got %s", errOut)
		}
	}
}

func assertEpicCLIAfterRestart(t *testing.T, env *epicCLIEnv, proj1ID string, reqA, reqB domain.Request, cardB domain.RequestCard, oldGrantA, pubKey1, msg1Raw string) {
	t.Helper()
	if _, errText := env.runAgent(oldGrantA, 1, "epic-channel"); !strings.Contains(errText, "HTTP 401") {
		t.Fatalf("expected HTTP 401 for pre-restart grant, got %s", errText)
	}

	env.runOwner(0, "message", "--request", reqA.ID, "--recipient", "coordinator", "--text", "turn 2 A")
	env.runOwner(0, "message", "--request", reqB.ID, "--recipient", cardB.ID, "--text", "turn 2 devB")
	_, grantA2 := env.claimGrantFile(proj1ID, reqA.ID, domain.Coordinator, "sess-a2", "coord-a2.grant")
	_, grantDevB2 := env.claimGrantFile(proj1ID, reqB.ID, cardB.ID, "sess-devb2", "dev-b2.grant")

	if replayRaw, _ := env.runAgent(grantA2, 0, "epic-publish", "--request-id", pubKey1, "--text", "Decision 1: freeze API schema"); replayRaw != msg1Raw {
		t.Fatalf("replay mismatch after restart:\ngot  %s\nwant %s", replayRaw, msg1Raw)
	}

	env.runAgent(grantA2, 0, "epic-publish", "--text", "Decision 2: keep error codes stable")

	unreadAfterRaw, _ := env.runAgent(grantDevB2, 0, "epic-channel")
	unreadAfter := mustUnmarshalJSON[domain.EpicChannelPage](t, unreadAfterRaw)
	if unreadAfter.ReadSeq != 1 || len(unreadAfter.Items) != 1 || unreadAfter.Items[0].Seq != 2 {
		t.Fatalf("unexpected unread after restart: %+v", unreadAfter)
	}
	histAfterRaw, _ := env.runAgent(grantDevB2, 0, "epic-channel", "--history")
	histAfter := mustUnmarshalJSON[domain.EpicChannelPage](t, histAfterRaw)
	if histAfter.ReadSeq != 1 || len(histAfter.Items) != 2 || histAfter.Items[0].Seq != 1 || histAfter.Items[1].Seq != 2 {
		t.Fatalf("unexpected history after restart: %+v", histAfter)
	}
	if chanA, _ := env.runAgent(grantA2, 0, "channel"); strings.Contains(chanA, "Decision 1") || strings.Contains(chanA, "Decision 2") {
		t.Fatalf("epic decision leaked into request_channel: %s", chanA)
	}
}

func assertCLICreateEmptyEpicKeyRejected(t *testing.T, env *epicCLIEnv, projID string) domain.Request {
	t.Helper()
	// Explicit empty or malformed --epic-key must exit non-zero without creating a request.
	env.runOwner(2, "create", "--project", projID, "--goal", "Empty epic", "--epic-key", "")
	env.runOwner(2, "create", "--project", projID, "--goal", "Bad epic", "--epic-key", "Bad/Key")

	// Omitted --epic-key succeeds and replays identically with the same --request-id.
	key := uuid.NewV4().String()
	firstRaw, _ := env.runOwner(0, "create", "--request-id", key, "--project", projID, "--goal", "No epic")
	replayRaw, _ := env.runOwner(0, "create", "--request-id", key, "--project", projID, "--goal", "No epic")
	if firstRaw != replayRaw {
		t.Fatalf("unbound create replay mismatch:\nfirst=%s\nreplay=%s", firstRaw, replayRaw)
	}
	req := mustUnmarshalJSON[domain.Request](t, firstRaw)
	if req.EpicKey != "" {
		t.Fatalf("expected empty epic_key when omitted, got %q", req.EpicKey)
	}
	listRaw, _ := env.runOwner(0, "list", "--project", projID)
	if page := mustUnmarshalJSON[store.RequestPage](t, listRaw); len(page.Items) != 1 {
		t.Fatalf("rejected --epic-key created extra requests: %d", len(page.Items))
	}
	return req
}

// TestRequestsEpicChannelCLIAndRestart verifies end-to-end CLI behavior across
// two requests of one epic, cross-epic/cross-project/foreign-link rejections,
// and durable read-cursor + idempotent-replay recovery across a daemon restart.
func TestRequestsEpicChannelCLIAndRestart(t *testing.T) {
	env := newEpicCLIEnv(t)
	proj1 := env.createProject("proj1")
	proj2 := env.createProject("proj2")

	reqUnbound := assertCLICreateEmptyEpicKeyRejected(t, env, proj1.ID)
	reqA := env.createRequest(proj1.ID, "Epic 15 A", "epic-15")
	reqB := env.createRequest(proj1.ID, "Epic 15 B", "epic-15")
	reqOtherEpic := env.createRequest(proj1.ID, "Other epic", "epic-99")
	reqOtherProj := env.createRequest(proj2.ID, "Other project same epic", "epic-15")

	coordA, grantA := env.claimGrantFile(proj1.ID, reqA.ID, domain.Coordinator, "sess-a1", "coord-a1.grant")
	coordB, grantCoordB := env.claimGrantFile(proj1.ID, reqB.ID, domain.Coordinator, "sess-b1", "coord-b1.grant")
	_, grantOtherEpic := env.claimGrantFile(proj1.ID, reqOtherEpic.ID, domain.Coordinator, "sess-oe1", "coord-oe1.grant")
	_, grantOtherProj := env.claimGrantFile(proj2.ID, reqOtherProj.ID, domain.Coordinator, "sess-op1", "coord-op1.grant")
	_, grantUnbound := env.claimGrantFile(proj1.ID, reqUnbound.ID, domain.Coordinator, "sess-u1", "coord-u1.grant")

	env.runAgent(grantCoordB, 0, "start")
	cardRaw, _ := env.runAgent(grantCoordB, 0, "add-card", "--title", "Dev B")
	cardB := mustUnmarshalJSON[domain.RequestCard](t, cardRaw)
	if err := env.store.FinishACP(t.Context(), coordB, ""); err != nil {
		t.Fatal(err)
	}
	devB, grantDevB := env.claimGrantFile(proj1.ID, reqB.ID, cardB.ID, "sess-devb1", "dev-b1.grant")

	assertEpicCLIRejections(t, env, reqA, grantA, grantDevB, grantUnbound)

	pubKey1 := uuid.NewV4().String()
	msg1Raw, _ := env.runAgent(grantA, 0, "epic-publish", "--request-id", pubKey1, "--text", "Decision 1: freeze API schema")
	msg1 := mustUnmarshalJSON[domain.EpicChannelMessage](t, msg1Raw)
	if msg1.Seq != 1 || msg1.SourceRequestID != reqA.ID || msg1.Author != domain.Coordinator {
		t.Fatalf("unexpected msg1: %+v", msg1)
	}

	unread1Raw, _ := env.runAgent(grantDevB, 0, "epic-channel")
	unread1 := mustUnmarshalJSON[domain.EpicChannelPage](t, unread1Raw)
	if unread1.ReadSeq != 0 || len(unread1.Items) != 1 || unread1.Items[0].ID != msg1.ID {
		t.Fatalf("unexpected unread1: %+v", unread1)
	}
	if unreadAgainRaw, _ := env.runAgent(grantDevB, 0, "epic-channel"); unreadAgainRaw != unread1Raw {
		t.Fatalf("read mutated cursor: first=%s second=%s", unread1Raw, unreadAgainRaw)
	}

	assertEpicCLIForeignAndScopeIsolation(t, env, grantDevB, grantOtherEpic, grantOtherProj, msg1.SourceRequestID)

	ackRaw, _ := env.runAgent(grantDevB, 0, "epic-ack", "--through-seq", "1")
	if cur := mustUnmarshalJSON[domain.EpicChannelCursor](t, ackRaw); cur.LastReadSeq != 1 {
		t.Fatalf("unexpected ack response: %+v", cur)
	}

	env.runAgent(grantA, 0, "message", "--recipient", "owner", "--text", "turn A done")
	env.runAgent(grantDevB, 0, "message", "--recipient", "owner", "--text", "turn B done")
	if err := env.store.FinishACP(t.Context(), coordA, ""); err != nil {
		t.Fatal(err)
	}
	if err := env.store.FinishACP(t.Context(), devB, ""); err != nil {
		t.Fatal(err)
	}
	env.restartDaemon()

	assertEpicCLIAfterRestart(t, env, proj1.ID, reqA, reqB, cardB, env.rebindStaleGrant(grantA), pubKey1, msg1Raw)
}

func TestRequestsEpicChannelHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"requests", "epic-channel", "--help"}, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("epic-channel --help exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	assertContainsAll(t, "epic-channel --help", out.String(), "--history", "--after", "epic-ack --through-seq")
}

func TestRequestsEpicPublishHelp(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"requests", "epic-publish", "--help"}, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("epic-publish --help exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	assertContainsAll(t, "epic-publish --help", out.String(),
		"Usage: artelctl requests epic-publish [flags]",
		"voluntary",
		"no server-side text filtering",
		"Who will change what decision or action because of this",
		"Distinguish a proposal from an agreement",
		"Merge order agreed: A merges first with the migration; B waits for A, then updates its branch and verifies compatibility.",
		"stay silent",
		"epic-ack --through-seq",
		"-text",
		"-agent-file",
		"-request-id",
	)

	out.Reset()
	errOut.Reset()
	if code := run([]string{"requests", "epic-publish", "--unknown"}, &out, &errOut); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
		t.Fatalf("epic-publish --unknown exit=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}
