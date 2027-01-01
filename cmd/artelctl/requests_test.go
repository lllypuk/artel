package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func runCLIGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test repository.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initCLIGitRepo(t *testing.T, dir string) string {
	t.Helper()
	runCLIGit(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, dir, "add", "base.txt")
	runCLIGit(t, dir, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "base")
	return runCLIGit(t, dir, "rev-parse", "HEAD")
}

func assertCLICloseAndOutcome(t *testing.T, h *cliResultHarness, baseSHA string, started domain.Request, card domain.RequestCard, runAgent func(...string) string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "change.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, started.Workspace.Path, "add", "change.txt")
	runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "implement")
	commitSHA := runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	devPath := filepath.Join(h.home, "private", card.ID+".json")
	prevAgentFile := os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h.call(t, 0, "requests", "credential", "--request", started.ID, "--participant", card.ID, "--output", devPath)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", prevAgentFile)
	runDev := func(args ...string) string {
		t.Helper()
		var devOut, devErr bytes.Buffer
		full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--agent-file", devPath)...)
		if code := run(full, &devOut, &devErr); code != 0 {
			t.Fatalf("developer %v exit %d: %s", args, code, devErr.String())
		}
		return devOut.String()
	}
	runDev("move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	runDev("move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", commitSHA)
	var badOut, badErr bytes.Buffer
	if code := run([]string{"requests", "move", "--endpoint", h.endpoint, "--agent-file", devPath, "--card", card.ID, "--state", "done", "--expected-version", "3", "--reason", "self accept"}, &badOut, &badErr); code != 1 {
		t.Fatalf("expected developer self-accept to fail, got code=%d out=%s err=%s", code, badOut.String(), badErr.String())
	}
	runAgent("move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "verified commit")
	assertCLICloseSummaryContract(t, h, baseSHA, commitSHA, started, runAgent)
	if head := runCLIGit(t, h.project.RootPath, "rev-parse", "HEAD"); head != baseSHA {
		t.Fatalf("project root HEAD changed: got %s want %s", head, baseSHA)
	}
	if status := runCLIGit(t, h.project.RootPath, "status", "--porcelain"); status != "" {
		t.Fatalf("project root dirtied: %q", status)
	}
}

func assertCLICloseSummaryContract(t *testing.T, h *cliResultHarness, baseSHA, commitSHA string, started domain.Request, runAgent func(...string) string) {
	t.Helper()
	expectFail := func(label string, args ...string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		full := append([]string{"requests", "close", "--endpoint", h.endpoint}, args...)
		if code := run(full, &stdout, &stderr); code != 1 {
			t.Fatalf("expected %s to fail, got code=%d out=%s err=%s", label, code, stdout.String(), stderr.String())
		}
	}
	expectFail("close on baseSHA", "--revision", baseSHA, "--verification", "base only", "--summary", "attempt base only")
	expectFail("close without --summary", "--revision", commitSHA, "--verification", "missing summary")
	expectFail("close with blank --summary", "--revision", commitSHA, "--verification", "blank summary", "--summary", "   \n  ")

	closeKey := uuid.NewV4().String()
	wantSummary := "Изменено: добавлен локальный файл.\nПроверено: CLI тест."
	closedJSON := runAgent("close", "--request-id", closeKey, "--revision", commitSHA, "--verification", "verified via CLI", "--summary", wantSummary)
	var closed domain.Request
	if err := json.Unmarshal([]byte(closedJSON), &closed); err != nil || closed.Workspace == nil || closed.Result == nil || closed.Result.Revision != commitSHA || closed.Result.Summary != wantSummary {
		t.Fatalf("unexpected closed request: %s (%v)", closedJSON, err)
	}
	expectFail("close key reuse with different --summary", "--request-id", closeKey, "--revision", commitSHA, "--verification", "verified via CLI", "--summary", "другой итог")
	if replayJSON := runAgent("close", "--request-id", closeKey, "--revision", commitSHA, "--verification", "verified via CLI", "--summary", wantSummary); replayJSON != closedJSON {
		t.Fatalf("expected identical close replay, got %s vs %s", replayJSON, closedJSON)
	}
	outcomeJSON := runAgent("result")
	var outcome domain.RequestOutcome
	if err := json.Unmarshal([]byte(outcomeJSON), &outcome); err != nil || outcome.Workspace == nil || *outcome.Workspace != *started.Workspace || outcome.Result == nil || outcome.Result.Revision != commitSHA || outcome.Result.Summary != wantSummary {
		t.Fatalf("unexpected outcome after close: %s (%v)", outcomeJSON, err)
	}
}

func TestRequestsCLIThroughDaemon(t *testing.T) {
	h := newCLIResultHarness(t)
	baseSHA := initCLIGitRepo(t, h.project.RootPath)

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Local change")
	var r domain.Request
	if err := json.Unmarshal([]byte(created), &r); err != nil || r.Goal != "Local change" || r.Workspace != nil {
		t.Fatal(created)
	}
	path := filepath.Join(h.home, "private", "coordinator.json")
	out, diag := h.call(t, 0, "requests", "credential", "--request", r.ID, "--participant", "coordinator", "--output", path)
	if strings.Contains(out+diag, "token") {
		t.Fatal("credential printed")
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", path)
	var stdout, stderr bytes.Buffer
	runAgent := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		args = append(args, "--endpoint", h.endpoint)
		if code := run(append([]string{"requests"}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		return stdout.String()
	}
	if beforeShow := runAgent("show"); !strings.Contains(beforeShow, `"workspace":null`) {
		t.Fatalf("expected null workspace before start: %s", beforeShow)
	}
	startedJSON := runAgent("start")
	var started domain.Request
	if err := json.Unmarshal([]byte(startedJSON), &started); err != nil || started.Workspace == nil {
		t.Fatalf("expected workspace on start: %s (%v)", startedJSON, err)
	}
	if started.Workspace.BaseRevision != baseSHA || started.Workspace.Branch != store.RequestWorkspaceBranchPrefix+r.ID || started.Workspace.State != store.RequestWorkspaceReady {
		t.Fatalf("unexpected workspace metadata: %+v", started.Workspace)
	}
	cardJSON := runAgent("add-card", "--title", "Implement")
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil || !strings.Contains(cardJSON, "Implement") {
		t.Fatal(cardJSON)
	}
	key := uuid.NewV4().String()
	args := []string{"message", "--recipient", "owner", "--text", "Review now", "--request-id", key}
	if first := runAgent(args...); first != runAgent(args...) {
		t.Fatal("CLI replay differs")
	}
	for _, pair := range [][2]string{
		{"show", started.Workspace.Path},
		{"channel", "Review now"},
		{"result", started.Workspace.Branch},
		{"cards", "Implement"},
	} {
		if got := runAgent(pair[0]); !strings.Contains(got, pair[1]) {
			t.Fatalf("%s: %s", pair[0], got)
		}
	}
	assertCLICloseAndOutcome(t, h, baseSHA, started, card, runAgent)
}

type cliReviewHarness struct {
	s         *store.Store
	ws        *app.RequestWorkspaces
	proj      domain.Project
	baseSHA   string
	priv      string
	endpoint  string
	tokenPath string
}

func newCLIReviewHarness(t *testing.T) *cliReviewHarness {
	t.Helper()
	root := t.TempDir()
	priv := filepath.Join(root, "private")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	ownerToken, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(root, "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	baseSHA := initCLIGitRepo(t, repoDir)

	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, dataDir)
	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	localtest.Start(t, srv)
	t.Cleanup(srv.Close)
	handler = api.Protect(ownerToken, strings.TrimPrefix(srv.URL, "https://"), api.New(t.Context(), s, api.WithRequestWorkspaces(ws)))

	mode := domain.ReviewModeRevmux
	projName := "CLI Review"
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{proj.ID: {MaxRounds: 3}})
	return &cliReviewHarness{s: s, ws: ws, proj: proj, baseSHA: baseSHA, priv: priv, endpoint: srv.URL, tokenPath: tokenPath}
}

func (h *cliReviewHarness) runOwner(t *testing.T, want int, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--token-file", h.tokenPath)...)
	if code := run(full, &out, &errOut); code != want {
		t.Fatalf("owner %v exit=%d want=%d stderr=%s", args, code, want, errOut.String())
	}
	return out.String()
}

func (h *cliReviewHarness) runAgent(t *testing.T, credFile string, want int, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--agent-file", credFile)...)
	if code := run(full, &out, &errOut); code != want {
		t.Fatalf("agent %v exit=%d want=%d stderr=%s", args, code, want, errOut.String())
	}
	return out.String()
}

func TestRequestsCLIReviewCommands(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newCLIReviewHarness(t)

	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI review flow")), &req); err != nil || !req.ReviewRequired {
		t.Fatalf("expected review_required=true on create: %+v (%v)", req, err)
	}
	coordFile := filepath.Join(h.priv, "coordinator.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	if listed := h.runOwner(t, 0, "list", "--project", h.proj.ID); !strings.Contains(listed, `"review_required":true`) {
		t.Fatalf("expected review_required=true in list: %s", listed)
	}
	var started domain.Request
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "start")), &started); err != nil || !started.ReviewRequired {
		t.Fatalf("expected review_required=true on start: %+v (%v)", started, err)
	}
	if shown := h.runAgent(t, coordFile, 0, "show"); !strings.Contains(shown, `"review_required":true`) {
		t.Fatalf("expected review_required=true in show: %s", shown)
	}

	var card domain.RequestCard
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "add-card", "--title", "Implement")), &card); err != nil {
		t.Fatal(err)
	}
	devFile := filepath.Join(h.priv, card.ID+".grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devFile)
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "feature.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, started.Workspace.Path, "add", "feature.txt")
	runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "feature")
	tipSHA := runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")
	if tipSHA == h.baseSHA {
		t.Fatal("expected new commit")
	}
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", tipSHA)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "accepted")

	// Auth and syntax boundaries.
	h.runOwner(t, 1, "request-review", "--request", req.ID, "--revision", tipSHA, "--verification", "owner blocked")
	h.runAgent(t, devFile, 1, "request-review", "--revision", tipSHA, "--verification", "dev blocked")
	h.runAgent(t, devFile, 1, "reviews")
	h.runAgent(t, devFile, 1, "review", "--review", uuid.NewV4().String())
	h.runAgent(t, coordFile, 2, "review", "--review", "bad-uuid")

	assertCLIReviewDegradedRetryAndClose(t, h, req.ID, card.ID, coordFile, tipSHA)
}

func (h *cliReviewHarness) finishClaimedRound(t *testing.T, finish store.ReviewFinish) {
	t.Helper()
	claimed, err := h.s.ClaimReview(t.Context(), h.proj.ID, 3)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	if _, err := h.s.FinishReview(t.Context(), claimed, finish, 3); err != nil {
		t.Fatal(err)
	}
}

func assertCLIReviewDegradedRetryAndClose(t *testing.T, h *cliReviewHarness, reqID, cardID, coordFile, tipSHA string) {
	t.Helper()
	reqKey := uuid.NewV4().String()
	rr1JSON := h.runAgent(t, coordFile, 0, "request-review", "--revision", tipSHA, "--verification", "checked feature", "--card-version", cardID+"@4", "--request-id", reqKey)
	if replay := h.runAgent(t, coordFile, 0, "request-review", "--revision", tipSHA, "--verification", "checked feature", "--card-version", cardID+"@4", "--request-id", reqKey); replay != rr1JSON {
		t.Fatalf("CLI request-review replay mismatch:\n%s\nvs\n%s", rr1JSON, replay)
	}
	var rr1 domain.RequestReview
	if err := json.Unmarshal([]byte(rr1JSON), &rr1); err != nil || rr1.State != domain.RequestReviewPending {
		t.Fatalf("unexpected rr1: %s (%v)", rr1JSON, err)
	}
	exit0 := 0
	h.finishClaimedRound(t, store.ReviewFinish{
		State:      domain.RequestReviewDegraded,
		ExitCode:   &exit0,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
		StopReason: "peer degraded",
	})

	var rr2 domain.RequestReview
	rr2JSON := h.runAgent(t, coordFile, 0, "request-review", "--revision", tipSHA, "--verification", "retry degraded", "--retry-of", rr1.ID)
	if err := json.Unmarshal([]byte(rr2JSON), &rr2); err != nil || rr2.RetryOf != rr1.ID {
		t.Fatalf("unexpected rr2: %s (%v)", rr2JSON, err)
	}
	h.finishClaimedRound(t, store.ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   &exit0,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	})
	assertCLIReviewPagesAndClose(t, h, reqID, coordFile, tipSHA, rr1.ID, rr2.ID)
}

func assertCLIReviewPagesAndClose(t *testing.T, h *cliReviewHarness, reqID, coordFile, tipSHA, rr1ID, rr2ID string) {
	t.Helper()
	page1JSON := h.runOwner(t, 0, "reviews", "--request", reqID, "--limit", "1")
	var page1 store.RequestPage
	if err := json.Unmarshal([]byte(page1JSON), &page1); err != nil || len(page1.Items) != 1 || page1.NextAfter == 0 {
		t.Fatalf("unexpected owner reviews page 1: %s (%v)", page1JSON, err)
	}
	page2JSON := h.runAgent(t, coordFile, 0, "reviews", "--after", "1", "--limit", "5")
	var page2 store.RequestPage
	if err := json.Unmarshal([]byte(page2JSON), &page2); err != nil || len(page2.Items) != 1 || page2.NextAfter != 0 {
		t.Fatalf("unexpected coord reviews page 2: %s (%v)", page2JSON, err)
	}
	singleJSON := h.runOwner(t, 0, "review", "--request", reqID, "--review", rr2ID)
	var single domain.RequestReview
	if err := json.Unmarshal([]byte(singleJSON), &single); err != nil || single.ID != rr2ID || single.State != domain.RequestReviewPassed {
		t.Fatalf("unexpected owner single review: %s (%v)", singleJSON, err)
	}
	if coordSingle := h.runAgent(t, coordFile, 0, "review", "--review", rr1ID); !strings.Contains(coordSingle, `"state":"degraded"`) {
		t.Fatalf("unexpected coord single review: %s", coordSingle)
	}
	h.runAgent(t, coordFile, 0, "close", "--revision", tipSHA, "--verification", "verified after revmux pass", "--summary", "Completed after revmux pass")
}

func runCLIWithWant(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != want {
		t.Fatalf("artelctl %v: exit=%d want=%d stdout=%s stderr=%s", args, code, want, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func TestRequestsCLIOwnerEnvDefaultsAndAgentGrantIsolation(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	h := newCLIReviewHarness(t)

	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--goal", "Env context test")), &req); err != nil {
		t.Fatal(err)
	}
	coordFile := filepath.Join(h.priv, "coord-env.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	h.runAgent(t, coordFile, 0, "start")
	h.runAgent(t, coordFile, 0, "message", "--recipient", "owner", "--text", "Blocked on isolated daemon")
	var dec domain.RequestDecision
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "ask", "--question", "Pick one", "--scope", "cli", "--option", "a", "--option", "b", "--recommendation", "a")), &dec); err != nil {
		t.Fatal(err)
	}

	// 1. Owner context via ARTEL_ENDPOINT + ARTEL_TOKEN_FILE executes generated details commands without flags.
	t.Setenv("ARTEL_ENDPOINT", h.endpoint)
	t.Setenv("ARTEL_TOKEN_FILE", h.tokenPath)
	outShow, _ := runCLIWithWant(t, 0, "requests", "show", "--request", req.ID)
	if !strings.Contains(outShow, req.ID) {
		t.Fatalf("unexpected show output: %s", outShow)
	}
	outChan, _ := runCLIWithWant(t, 0, "requests", "channel", "--request", req.ID)
	if !strings.Contains(outChan, "Blocked on isolated daemon") {
		t.Fatalf("unexpected channel output: %s", outChan)
	}
	outDec, _ := runCLIWithWant(t, 0, "requests", "decisions", "--request", req.ID)
	if !strings.Contains(outDec, dec.ID) {
		t.Fatalf("unexpected decisions output: %s", outDec)
	}
	outAns, _ := runCLIWithWant(t, 0, "requests", "answer", "--request", req.ID, "--decision", dec.ID, "--choice", "a")
	if !strings.Contains(outAns, `"choice":"a"`) {
		t.Fatalf("unexpected answer output: %s", outAns)
	}
	outRes, _ := runCLIWithWant(t, 0, "requests", "result", "--request", req.ID)
	if !strings.Contains(outRes, req.ID) {
		t.Fatalf("unexpected result output: %s", outRes)
	}

	// 2. Explicit --endpoint / --token-file override ambient env; non-loopback ARTEL_ENDPOINT fails with exit 2.
	t.Setenv("ARTEL_ENDPOINT", "http://example.com:7331")
	t.Setenv("ARTEL_TOKEN_FILE", filepath.Join(h.priv, "nonexistent.token"))
	runCLIWithWant(t, 2, "requests", "show", "--request", req.ID)
	runCLIWithWant(t, 0, "requests", "show", "--request", req.ID, "--endpoint", h.endpoint, "--token-file", h.tokenPath)

	// 3. Explicit --agent-file is strictly isolated from owner env defaults (ARTEL_ENDPOINT & ARTEL_TOKEN_FILE):
	// succeeds on allowed agent route without "choose one credential", NEVER escalates to owner token on owner-only answer.
	t.Setenv("ARTEL_ENDPOINT", "http://example.com:7331")
	t.Setenv("ARTEL_TOKEN_FILE", h.tokenPath)
	runCLIWithWant(t, 0, "requests", "show", "--endpoint", h.endpoint, "--agent-file", coordFile)
	_, errAns := runCLIWithWant(t, 1, "requests", "answer", "--endpoint", h.endpoint, "--agent-file", coordFile, "--decision", dec.ID, "--choice", "b")
	if !strings.Contains(errAns, "HTTP 403") {
		t.Fatalf("expected coordinator grant rejected with 403 even with ARTEL_TOKEN_FILE set, got %q", errAns)
	}
	// Without --endpoint, --agent-file does NOT inherit non-loopback ARTEL_ENDPOINT (would fail exit 2 if it did;
	// instead targets loopback 7331 / unavailable -> exit 1, not exit 2 invalid loopback endpoint).
	_, errNoEp := runCLIWithWant(t, 1, "requests", "show", "--agent-file", coordFile)
	if strings.Contains(errNoEp, "invalid loopback endpoint") {
		t.Fatalf("--agent-file must ignore ARTEL_ENDPOINT, got %q", errNoEp)
	}

	// 4. ARTEL_REQUEST_CREDENTIAL_FILE + ARTEL_TOKEN_FILE together without explicit credential flag -> exit 2 (no silent mixing).
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coordFile)
	t.Setenv("ARTEL_TOKEN_FILE", h.tokenPath)
	_, errMix := runCLIWithWant(t, 2, "requests", "show", "--endpoint", h.endpoint)
	if !strings.Contains(errMix, "choose one credential") {
		t.Fatalf("expected choose one credential when both env vars set, got %q", errMix)
	}
	// Explicit --token-file + ARTEL_REQUEST_CREDENTIAL_FILE still fails closed with exit 2.
	_, errMixFlag := runCLIWithWant(t, 2, "requests", "show", "--endpoint", h.endpoint, "--token-file", h.tokenPath)
	if !strings.Contains(errMixFlag, "choose one credential") {
		t.Fatalf("expected choose one credential for --token-file + ARTEL_REQUEST_CREDENTIAL_FILE, got %q", errMixFlag)
	}
	// ARTEL_REQUEST_CREDENTIAL_FILE alone ignores non-loopback ARTEL_ENDPOINT and enforces grant boundaries.
	t.Setenv("ARTEL_TOKEN_FILE", "")
	runCLIWithWant(t, 0, "requests", "show", "--endpoint", h.endpoint)
	_, errEnvAgent := runCLIWithWant(t, 1, "requests", "answer", "--endpoint", h.endpoint, "--decision", dec.ID, "--choice", "b")
	if !strings.Contains(errEnvAgent, "HTTP 403") {
		t.Fatalf("expected ARTEL_REQUEST_CREDENTIAL_FILE grant boundary (403), got %q", errEnvAgent)
	}
}

func TestRequestsCLIPlanningConsultationCommands(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newCLIReviewHarness(t)

	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI consultation flow")), &req); err != nil {
		t.Fatal(err)
	}
	coordFile := filepath.Join(h.priv, "coord-consult.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	h.runAgent(t, coordFile, 0, "start")

	// Normal card omits consultation; --consultation sets consultation="pending".
	var directCard domain.RequestCard
	directRaw := h.runAgent(t, coordFile, 0, "add-card", "--title", "Direct task")
	if strings.Contains(directRaw, `"consultation"`) {
		t.Fatalf("normal add-card unexpectedly emitted consultation field: %s", directRaw)
	}
	if err := json.Unmarshal([]byte(directRaw), &directCard); err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	consultRaw := h.runAgent(t, coordFile, 0, "add-card", "--title", "Initial plan", "--depends-on", directCard.ID, "--consultation")
	if err := json.Unmarshal([]byte(consultRaw), &card); err != nil || card.Consultation != domain.CardConsultationPending || len(card.DependsOn) != 1 {
		t.Fatalf("expected consultation=pending card with dependency, got %s (%v)", consultRaw, err)
	}
	devFile := filepath.Join(h.priv, card.ID+".grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devFile)

	// Developer cannot start development or self-approve during consultation,
	// and coordinator cannot approve before the ordered channel exchange completes.
	h.runAgent(t, devFile, 1, "move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	h.runAgent(t, devFile, 1, "approve-card", "--card", card.ID, "--expected-version", "1", "--reason", "self approve")
	h.runAgent(t, coordFile, 1, "approve-card", "--card", card.ID, "--expected-version", "1", "--reason", "before exchange")
	h.runAgent(t, coordFile, 0, "message", "--recipient", card.ID, "--text", "Goal, constraints, hypothesis and risk question")
	h.runAgent(t, coordFile, 1, "approve-card", "--card", card.ID, "--expected-version", "1", "--reason", "before developer reply")
	h.runAgent(t, devFile, 0, "message", "--recipient", "coordinator", "--text", "Grounded risk recommendation")

	// Combining --clear-depends-on with --depends-on is rejected with exit 2.
	h.runAgent(t, coordFile, 2, "approve-card", "--card", card.ID, "--expected-version", "1",
		"--reason", "conflicting flags", "--clear-depends-on", "--depends-on", directCard.ID)

	// Coordinator approves with revised title, reason, and --clear-depends-on; transitions record planned->planned.
	approvedRaw := h.runAgent(t, coordFile, 0, "approve-card", "--card", card.ID, "--expected-version", "1",
		"--title", "Revised plan from consultation", "--reason", "Applied developer risk recommendation", "--clear-depends-on")
	var approved domain.RequestCard
	if err := json.Unmarshal([]byte(approvedRaw), &approved); err != nil {
		t.Fatal(err)
	}
	if approved.Title != "Revised plan from consultation" || approved.Consultation != domain.CardConsultationResolved || approved.Version != 2 || len(approved.DependsOn) != 0 {
		t.Fatalf("unexpected approved card: %+v", approved)
	}
	trRaw := h.runOwner(t, 0, "transitions", "--request", req.ID, "--card", card.ID)
	if !strings.Contains(trRaw, `"from":"planned","to":"planned"`) || !strings.Contains(trRaw, "Applied developer risk recommendation") {
		t.Fatalf("expected planned->planned transition in CLI output: %s", trRaw)
	}
	// Developer can now start development at version 2.
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "development", "--expected-version", "2")
}

type requestCLIEnv struct {
	t          *testing.T
	dbPath     string
	home       string
	tokenPath  string
	ownerToken string
	store      *store.Store
	server     *httptest.Server
	endpoint   string
}

func newRequestCLIEnv(t *testing.T) *requestCLIEnv {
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
	env := &requestCLIEnv{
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

func (e *requestCLIEnv) startDaemon() {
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

func (e *requestCLIEnv) stopDaemon() {
	if e.server != nil {
		e.server.Close()
		e.server = nil
	}
	if e.store != nil {
		_ = e.store.Close()
		e.store = nil
	}
}

func (e *requestCLIEnv) restartDaemon() {
	e.t.Helper()
	e.stopDaemon()
	e.startDaemon()
}

func (e *requestCLIEnv) createProject(name string) domain.Project {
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

func (e *requestCLIEnv) createRequest(projectID, goal string) domain.Request {
	e.t.Helper()
	raw, _ := e.runOwner(0, "create", "--project", projectID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", goal)
	var r domain.Request
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *requestCLIEnv) runOwner(wantCode int, args ...string) (string, string) {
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

func (e *requestCLIEnv) runAgent(agentFile string, wantCode int, args ...string) (string, string) {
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

func (e *requestCLIEnv) claimGrantFile(projectID, requestID, participant, session, fileName string) (*store.ACPAssignment, string) {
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
func (e *requestCLIEnv) rebindStaleGrant(path string) string {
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

// Observable failure: an older caller or agent invoking removed epic commands
// or flags (--epic-key, --expected-epic-version) could silently create an
// ordinary request or perform a mutation without its old preconditions if the
// CLI accepted or ignored them.
// Coverage gap: existing CLI tests only check generic --unknown flags and do
// not verify that removed epic commands/flags exit 2 with zero HTTP traffic
// across create, save-plan, direct card mutations, and request lifecycle ops.
func TestRemovedEpicCLICommandsAndFlagsSendNoRequest(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")

	var hits atomic.Int64
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	priv := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	ownerToken, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rev := strings.Repeat("a", 40)
	grant := app.NewRequestCredential(ownerToken, uuid.NewV4().String(), reqID, domain.Coordinator)
	record := localtest.Record(t, srv)
	grant.Daemon = &record
	grantData, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	grantPath := filepath.Join(priv, "coord.grant")
	if err := local.WritePrivateFile(grantPath, grantData, true); err != nil {
		t.Fatal(err)
	}

	cases := [][]string{
		{"epic-goals", "--help"},
		{"epic-goals", "create", "--project", projID, "--brief", "Old brief", "--endpoint", srv.URL, "--token-file", tokenPath},
		{"epic-goals", "research", "--project", projID, "--goal", uuid.NewV4().String(), "--expected-version", "0", "--endpoint", srv.URL, "--token-file", tokenPath},
		{"requests", "epic-channel", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "epic-publish", "--text", "Decision", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "epic-ack", "--through-seq", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "create", "--project", projID, "--goal", "No epic", "--epic-key", "epic-1", "--endpoint", srv.URL, "--token-file", tokenPath},
		{"requests", "start", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "add-card", "--title", "Card", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "approve-card", "--card", cardID, "--expected-version", "1", "--reason", "ok", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "move", "--card", cardID, "--state", "development", "--expected-version", "1", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "save-plan", "--expected-version", "0", "--text", "Plan", "--card", cardID, "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "message", "--recipient", "owner", "--text", "hi", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "ask", "--question", "Q?", "--scope", "s", "--option", "a", "--option", "b", "--recommendation", "a", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "request-review", "--revision", rev, "--verification", "v", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
		{"requests", "close", "--revision", rev, "--verification", "v", "--summary", "s", "--expected-epic-version", "1", "--endpoint", srv.URL, "--agent-file", grantPath},
	}
	for _, argv := range cases {
		var out, errOut bytes.Buffer
		code := run(argv, &out, &errOut)
		if code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Errorf("%v: exit=%d want=2 stdout=%q stderr=%q", argv, code, out.String(), errOut.String())
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("removed epic CLI commands/flags sent %d HTTP requests, want 0", got)
	}

	for _, helpArgs := range [][]string{{"--help"}, {"requests", "--help"}} {
		var out, errOut bytes.Buffer
		if code := run(helpArgs, &out, &errOut); code != 0 || errOut.Len() != 0 {
			t.Fatalf("%v exit=%d err=%q", helpArgs, code, errOut.String())
		}
		for _, forbidden := range []string{"epic-goals", "epic-channel", "epic-publish", "epic-ack"} {
			if strings.Contains(out.String(), forbidden) {
				t.Errorf("%v output still advertises %q: %s", helpArgs, forbidden, out.String())
			}
		}
	}
}

func setSQLiteRequestProtocol(t *testing.T, dbPath, reqID, protocol string) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?", protocol, reqID); err != nil {
		t.Fatal(err)
	}
}

func assertReviewFlowCLITextOutputs(t *testing.T, callCLI func(int, ...string) (string, string), reqID, cardID, sha2, endpoint, tokenPath string) {
	t.Helper()
	cardJSON, _ := callCLI(0, "card", "--request", reqID, "--card", cardID, "--endpoint", endpoint, "--token-file", tokenPath)
	var gotCard domain.RequestCard
	if err := json.Unmarshal([]byte(cardJSON), &gotCard); err != nil || gotCard.ReviewStatus != domain.CardReviewStatusAccepted || gotCard.ReviewRound != 2 || gotCard.Acceptance == nil || gotCard.Acceptance.Revision != sha2 {
		t.Fatalf("unexpected card JSON: %s (%v)", cardJSON, err)
	}
	cardsJSON, _ := callCLI(0, "cards", "--request", reqID, "--endpoint", endpoint, "--token-file", tokenPath)
	if !strings.Contains(cardsJSON, `"review_status":"accepted"`) || !strings.Contains(cardsJSON, `"review_round":2`) {
		t.Fatalf("unexpected cards JSON: %s", cardsJSON)
	}
	trJSON, _ := callCLI(0, "transitions", "--request", reqID, "--card", cardID, "--endpoint", endpoint, "--token-file", tokenPath)
	for _, want := range []string{`"action":"submit"`, `"action":"rework"`, `"action":"resubmit"`, `"action":"accept"`} {
		if !strings.Contains(trJSON, want) {
			t.Fatalf("transitions JSON missing %s: %s", want, trJSON)
		}
	}

	cardText, _ := callCLI(0, "card", "--request", reqID, "--card", cardID, "--format", "text", "--endpoint", endpoint, "--token-file", tokenPath)
	for _, want := range []string{"Review status: accepted", "Review round: 2", "Acceptance: v6 rev=" + sha2, "Title: Implement flow"} {
		if !strings.Contains(cardText, want) {
			t.Fatalf("card --format text missing %q:\n%s", want, cardText)
		}
	}
	if strings.Contains(cardText, "\x1b[") {
		t.Fatalf("card --format text leaked ANSI escape:\n%q", cardText)
	}
	cardsText, _ := callCLI(0, "cards", "--request", reqID, "--format", "text", "--endpoint", endpoint, "--token-file", tokenPath)
	for _, want := range []string{"state=review", "review_status=accepted", "round=2", "accepted=v6:" + sha2} {
		if !strings.Contains(cardsText, want) {
			t.Fatalf("cards --format text missing %q:\n%s", want, cardsText)
		}
	}
	trText, _ := callCLI(0, "transitions", "--request", reqID, "--card", cardID, "--format", "text", "--endpoint", endpoint, "--token-file", tokenPath)
	for _, want := range []string{"action=submit", "action=rework", "action=resubmit", "action=accept", "reason=fix edge"} {
		if !strings.Contains(trText, want) {
			t.Fatalf("transitions --format text missing %q:\n%s", want, trText)
		}
	}
	if strings.Contains(trText, "\x1b[") {
		t.Fatalf("transitions --format text leaked ANSI escape:\n%q", trText)
	}
}

func setupCLIReviewFlowServer(t *testing.T) (dbPath, priv, tokenPath, endpoint string, proj domain.Project) {
	t.Helper()
	root := t.TempDir()
	priv = filepath.Join(root, "private")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath = filepath.Join(priv, "owner.token")
	ownerToken, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(root, "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, dataDir)
	var handler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	localtest.Start(t, srv)
	t.Cleanup(srv.Close)
	handler = api.Protect(ownerToken, strings.TrimPrefix(srv.URL, "https://"), api.New(t.Context(), s, api.WithRequestWorkspaces(ws)))

	projName := "CLI Review Flow"
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	return dbPath, priv, tokenPath, srv.URL, proj
}

func commitCLIWorktreeFile(t *testing.T, wtDir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wtDir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, wtDir, "add", name)
	runCLIGit(t, wtDir, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", msg)
	return runCLIGit(t, wtDir, "rev-parse", "HEAD")
}

func TestRequestsCLIReviewFlowActionsAndOutputFormats(t *testing.T) {
	dbPath, priv, tokenPath, endpoint, proj := setupCLIReviewFlowServer(t)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")

	callCLI := func(want int, args ...string) (string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(append([]string{"requests"}, args...), &out, &errOut); code != want {
			t.Fatalf("requests %v exit=%d want=%d stdout=%q stderr=%q", args, code, want, out.String(), errOut.String())
		}
		return out.String(), errOut.String()
	}

	createdRaw, _ := callCLI(0, "create", "--project", proj.ID, "--goal", "CLI review flow", "--endpoint", endpoint, "--token-file", tokenPath)
	var req domain.Request
	if err := json.Unmarshal([]byte(createdRaw), &req); err != nil {
		t.Fatal(err)
	}
	setSQLiteRequestProtocol(t, dbPath, req.ID, domain.RequestProtocolReviewFlow)

	coordPath := filepath.Join(priv, "coord.grant")
	callCLI(0, "credential", "--request", req.ID, "--participant", domain.Coordinator, "--output", coordPath, "--endpoint", endpoint, "--token-file", tokenPath)
	startedRaw, _ := callCLI(0, "start", "--endpoint", endpoint, "--agent-file", coordPath)
	var started domain.Request
	if err := json.Unmarshal([]byte(startedRaw), &started); err != nil || started.Workspace == nil {
		t.Fatalf("unexpected start: %s (%v)", startedRaw, err)
	}

	cardRaw, _ := callCLI(0, "add-card", "--title", "Implement \x1b[31mflow\x1b[0m", "--endpoint", endpoint, "--agent-file", coordPath)
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(cardRaw), &card); err != nil {
		t.Fatal(err)
	}
	devPath := filepath.Join(priv, card.ID+".grant")
	callCLI(0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devPath, "--endpoint", endpoint, "--token-file", tokenPath)

	sha1 := commitCLIWorktreeFile(t, started.Workspace.Path, "f1.txt", "v1\n", "v1")
	callCLI(0, "move", "--card", card.ID, "--state", "development", "--expected-version", "1", "--endpoint", endpoint, "--agent-file", devPath)
	callCLI(0, "move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", sha1, "--endpoint", endpoint, "--agent-file", devPath)

	// Negative CLI argument & authorization checks.
	callCLI(2, "move", "--card", card.ID, "--state", "review", "--review-action", "bogus", "--expected-version", "3", "--reason", "bad", "--endpoint", endpoint, "--agent-file", coordPath)
	callCLI(2, "cards", "--request", req.ID, "--format", "yaml", "--endpoint", endpoint, "--token-file", tokenPath)
	callCLI(2, "card", "--request", req.ID, "--card", card.ID, "--format", "yaml", "--endpoint", endpoint, "--token-file", tokenPath)
	callCLI(2, "transitions", "--request", req.ID, "--card", card.ID, "--format", "yaml", "--endpoint", endpoint, "--token-file", tokenPath)
	callCLI(1, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "self accept", "--endpoint", endpoint, "--agent-file", devPath)
	callCLI(1, "move", "--card", card.ID, "--state", "done", "--expected-version", "3", "--reason", "manual done", "--endpoint", endpoint, "--agent-file", coordPath)

	reworkKey := uuid.NewV4().String()
	reworkOut1, _ := callCLI(0, "move", "--request-id", reworkKey, "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "3", "--reason", "fix \x1b[31medge\x1b[0m", "--endpoint", endpoint, "--agent-file", coordPath)
	reworkOut2, _ := callCLI(0, "move", "--request-id", reworkKey, "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "3", "--reason", "fix \x1b[31medge\x1b[0m", "--endpoint", endpoint, "--agent-file", coordPath)
	if reworkOut1 != reworkOut2 {
		t.Fatalf("CLI rework replay differed:\n%s\nvs\n%s", reworkOut1, reworkOut2)
	}

	sha2 := commitCLIWorktreeFile(t, started.Workspace.Path, "f2.txt", "v2\n", "v2")
	callCLI(1, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "4", "--revision", sha2, "--reason", "wrong role", "--endpoint", endpoint, "--agent-file", coordPath)
	callCLI(0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "4", "--revision", sha2, "--endpoint", endpoint, "--agent-file", devPath)
	callCLI(0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "5", "--reason", "verified round 2", "--endpoint", endpoint, "--agent-file", coordPath)

	assertReviewFlowCLITextOutputs(t, callCLI, req.ID, card.ID, sha2, endpoint, tokenPath)

	callCLI(0, "close", "--revision", sha2, "--verification", "verified", "--summary", "Done via CLI", "--endpoint", endpoint, "--agent-file", coordPath)
	trAfterText, _ := callCLI(0, "transitions", "--request", req.ID, "--card", card.ID, "--format", "text", "--endpoint", endpoint, "--token-file", tokenPath)
	if !strings.Contains(trAfterText, "review->done action=close_done") {
		t.Fatalf("transitions --format text missing close_done:\n%s", trAfterText)
	}
}

func TestRequestsCLITextOutputStrictDecoding(t *testing.T) {
	root := t.TempDir()
	priv := filepath.Join(root, "private")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(priv, "owner.token")
	if _, err := local.InitToken(tokenPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")

	var responseBody string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responseBody))
	}))
	localtest.Start(t, srv)
	t.Cleanup(srv.Close)

	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	runText := func(wantCode int, cmd string, extra ...string) string {
		t.Helper()
		args := append([]string{"requests", cmd, "--request", reqID, "--format", "text", "--endpoint", srv.URL, "--token-file", tokenPath}, extra...)
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != wantCode {
			t.Fatalf("cmd=%s body=%s exit=%d want=%d stdout=%q stderr=%q", cmd, responseBody, code, wantCode, out.String(), errOut.String())
		}
		if wantCode == 1 && !strings.Contains(errOut.String(), "invalid API response") {
			t.Fatalf("cmd=%s body=%s expected invalid API response stderr, got %q", cmd, responseBody, errOut.String())
		}
		return out.String()
	}

	// Empty object {} must be rejected for all three commands.
	responseBody = `{}`
	runText(1, "card", "--card", cardID)
	runText(1, "cards")
	runText(1, "transitions", "--card", cardID)

	// Unknown fields must be rejected.
	responseBody = fmt.Sprintf(`{"id":%q,"request_id":%q,"title":"T","developer":%q,"depends_on":[],"state":"planned","revision":"","version":1,"extra":true}`, cardID, reqID, cardID)
	runText(1, "card", "--card", cardID)
	responseBody = `{"items":[],"next_after":0,"extra":1}`
	runText(1, "cards")
	runText(1, "transitions", "--card", cardID)

	// Missing next_after or null items must be rejected.
	responseBody = `{"items":[]}`
	runText(1, "cards")
	runText(1, "transitions", "--card", cardID)
	responseBody = `{"items":null,"next_after":0}`
	runText(1, "cards")
	runText(1, "transitions", "--card", cardID)

	// Valid empty pages remain accepted.
	responseBody = `{"items":[],"next_after":0}`
	if got := strings.TrimSpace(runText(0, "cards")); got != "No cards." {
		t.Fatalf("unexpected empty cards text: %q", got)
	}
	if got := strings.TrimSpace(runText(0, "transitions", "--card", cardID)); got != "No transitions." {
		t.Fatalf("unexpected empty transitions text: %q", got)
	}
}

func TestRequestsCLIDeveloperCardTextReportsDependencyReadiness(t *testing.T) {
	_, priv, tokenPath, endpoint, proj := setupCLIReviewFlowServer(t)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")

	callCLI := func(want int, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(append([]string{"requests"}, args...), &out, &errOut); code != want {
			t.Fatalf("requests %v exit=%d want=%d stdout=%q stderr=%q", args, code, want, out.String(), errOut.String())
		}
		return out.String()
	}

	var req domain.Request
	if err := json.Unmarshal([]byte(callCLI(0, "create", "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI dep readiness", "--endpoint", endpoint, "--token-file", tokenPath)), &req); err != nil {
		t.Fatal(err)
	}
	coordPath := filepath.Join(priv, "coord.grant")
	callCLI(0, "credential", "--request", req.ID, "--participant", domain.Coordinator, "--output", coordPath, "--endpoint", endpoint, "--token-file", tokenPath)
	var started domain.Request
	if err := json.Unmarshal([]byte(callCLI(0, "start", "--endpoint", endpoint, "--agent-file", coordPath)), &started); err != nil {
		t.Fatal(err)
	}

	var cardA, cardB domain.RequestCard
	if err := json.Unmarshal([]byte(callCLI(0, "add-card", "--title", "Prereq A", "--endpoint", endpoint, "--agent-file", coordPath)), &cardA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(callCLI(0, "add-card", "--title", "Dependent B", "--depends-on", cardA.ID, "--endpoint", endpoint, "--agent-file", coordPath)), &cardB); err != nil {
		t.Fatal(err)
	}
	devAPath := filepath.Join(priv, cardA.ID+".grant")
	devBPath := filepath.Join(priv, cardB.ID+".grant")
	callCLI(0, "credential", "--request", req.ID, "--participant", cardA.ID, "--output", devAPath, "--endpoint", endpoint, "--token-file", tokenPath)
	callCLI(0, "credential", "--request", req.ID, "--participant", cardB.ID, "--output", devBPath, "--endpoint", endpoint, "--token-file", tokenPath)

	cardTextBefore := callCLI(0, "card", "--card", cardB.ID, "--format", "text", "--endpoint", endpoint, "--agent-file", devBPath)
	for _, want := range []string{"Dependencies ready: no", "Unsatisfied dependencies: " + cardA.ID} {
		if !strings.Contains(cardTextBefore, want) {
			t.Fatalf("card --format text missing %q:\n%s", want, cardTextBefore)
		}
	}
	cardsTextBefore := callCLI(0, "cards", "--format", "text", "--endpoint", endpoint, "--agent-file", devBPath)
	for _, want := range []string{"deps_ready=false", "unsatisfied_deps=" + cardA.ID} {
		if !strings.Contains(cardsTextBefore, want) {
			t.Fatalf("cards --format text missing %q:\n%s", want, cardsTextBefore)
		}
	}

	shaA := commitCLIWorktreeFile(t, started.Workspace.Path, "dep_a.txt", "a\n", "a")
	callCLI(0, "move", "--card", cardA.ID, "--state", "development", "--expected-version", "1", "--endpoint", endpoint, "--agent-file", devAPath)
	callCLI(0, "move", "--card", cardA.ID, "--state", "review", "--expected-version", "2", "--revision", shaA, "--endpoint", endpoint, "--agent-file", devAPath)
	callCLI(0, "move", "--card", cardA.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "accepted A", "--endpoint", endpoint, "--agent-file", coordPath)

	cardTextAfter := callCLI(0, "card", "--card", cardB.ID, "--format", "text", "--endpoint", endpoint, "--agent-file", devBPath)
	if !strings.Contains(cardTextAfter, "Dependencies ready: yes") || strings.Contains(cardTextAfter, "Unsatisfied dependencies:") {
		t.Fatalf("unexpected card --format text after A accepted:\n%s", cardTextAfter)
	}
	cardsTextAfter := callCLI(0, "cards", "--format", "text", "--endpoint", endpoint, "--agent-file", devBPath)
	if !strings.Contains(cardsTextAfter, "deps_ready=true") || strings.Contains(cardsTextAfter, "unsatisfied_deps=") {
		t.Fatalf("unexpected cards --format text after A accepted:\n%s", cardsTextAfter)
	}
}

func setupCLISubmitCandidateGrant(t *testing.T) (endpoint, devPath, cardID string) {
	t.Helper()
	root := t.TempDir()
	priv := filepath.Join(root, "private")
	repoDir := filepath.Join(root, "repo")
	dataDir := filepath.Join(root, "data")
	for _, dir := range []string{priv, repoDir, dataDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ownerToken, err := local.InitToken(filepath.Join(priv, "owner.token"))
	if err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, dataDir)
	record := startPinnedMCPServer(t, instance, ownerToken, api.New(t.Context(), s, api.WithRequestWorkspaces(ws)))

	projName := "CLI Submit Candidate"
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	mustDecodeJSONBytes(t, projRes.Body, &proj)

	reqRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "CLI submit candidate", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	mustDecodeJSONBytes(t, reqRes.Body, &req)
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{Title: "Dev card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	mustDecodeJSONBytes(t, cardRes.Body, &card)

	head := runCLIGit(t, repoDir, "rev-parse", "HEAD")
	claim := claimDevCardForCLITest(t, s, ws, proj.ID, req.ID, card, head)
	devGrant := app.NewClaimCredential(ownerToken, instance, req.ID, card.ID, claim)
	devGrant.Daemon = &record
	grantBytes, err := json.Marshal(devGrant)
	if err != nil {
		t.Fatal(err)
	}
	devPath = filepath.Join(priv, "dev-claim.grant")
	if err := local.WritePrivateFile(devPath, grantBytes, false); err != nil {
		t.Fatal(err)
	}
	return record.Endpoint, devPath, card.ID
}

func mustDecodeJSONBytes(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatal(err)
	}
}

func claimDevCardForCLITest(t *testing.T, s *store.Store, ws *app.RequestWorkspaces, projID, reqID string, card domain.RequestCard, head string) string {
	t.Helper()
	cw, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{})
	if err != nil || cw == nil || cw.Assignment == nil {
		t.Fatalf("claim coord: %+v %v", cw, err)
	}
	if err := s.StartACPPrompt(t.Context(), cw.Assignment, "s-c", "pk"); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "message", Actor: domain.Coordinator, RequestID: reqID, Claim: cw.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: card.ID, Text: "go"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), cw.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	dw, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{})
	if err != nil || dw == nil || dw.Assignment == nil || dw.Assignment.Participant != card.ID {
		t.Fatalf("claim dev: %+v %v", dw, err)
	}
	if err := s.StartACPPromptWithMeta(t.Context(), dw.Assignment, "s-d", "pk", store.ACPTurnStart{TurnStartHead: &head}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID, Claim: dw.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: card.Version}); err != nil {
		t.Fatal(err)
	}
	return dw.Assignment.Claim
}

func TestRequestsCLISubmitCandidateAccepts202AndReplays(t *testing.T) {
	endpoint, devPath, cardID := setupCLISubmitCandidateGrant(t)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	callCLI := func(want int, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		if code := run(append([]string{"requests"}, args...), &out, &errOut); code != want {
			t.Fatalf("requests %v exit=%d want=%d stdout=%q stderr=%q", args, code, want, out.String(), errOut.String())
		}
		return out.String()
	}

	reqKey := uuid.NewV4().String()
	out1 := callCLI(0, "submit-candidate",
		"--request-id", reqKey,
		"--card", cardID,
		"--expected-version", "2",
		"--summary", "feat: submitted via CLI",
		"--endpoint", endpoint,
		"--agent-file", devPath,
	)
	var intent domain.CandidateCommitIntent
	if err := json.Unmarshal([]byte(out1), &intent); err != nil || intent.Status != domain.CandidateCommitSubmitted || intent.CardID != cardID {
		t.Fatalf("unexpected submit-candidate output: %s (err=%v)", out1, err)
	}
	out2 := callCLI(0, "submit-candidate",
		"--request-id", reqKey,
		"--card", cardID,
		"--expected-version", "2",
		"--summary", "feat: submitted via CLI",
		"--endpoint", endpoint,
		"--agent-file", devPath,
	)
	if out2 != out1 {
		t.Fatalf("replay mismatch:\nout1=%s\nout2=%s", out1, out2)
	}
	// Second submit on same claim with a different request-id must fail (HTTP 409).
	callCLI(1, "submit-candidate",
		"--request-id", uuid.NewV4().String(),
		"--card", cardID,
		"--expected-version", "2",
		"--summary", "feat: duplicate submit",
		"--endpoint", endpoint,
		"--agent-file", devPath,
	)
}

func TestRequestsCLISwitchExecutor(t *testing.T) {
	root := t.TempDir()
	priv := filepath.Join(root, "private")
	repoDir := filepath.Join(root, "repo")
	dataDir := filepath.Join(root, "data")
	homeAlt := filepath.Join(root, "home-alt")
	for _, dir := range []string{priv, repoDir, dataDir, homeAlt} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(priv, "owner.token")
	ownerToken, err := local.InitToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	altProf := acp.Profile{Command: []string{"/bin/echo", "alt"}, Home: homeAlt, Model: "model-alt"}
	rt, err := app.NewACPRuntime(t.Context(), s, local.Paths{DataDir: dataDir, TokenFile: tokenPath}, instance, true, acp.Config{
		Artelctl: "/bin/true",
		Profiles: map[string]acp.Profile{"dev-alt": altProf},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspacesWithRuntime(s, dataDir, rt)
	srv := httptest.NewUnstartedServer(nil)
	localtest.Start(t, srv)
	t.Cleanup(srv.Close)
	srv.Config.Handler = api.Protect(ownerToken, strings.TrimPrefix(srv.URL, "https://"), api.New(t.Context(), s, api.WithACPRuntime(rt), api.WithRequestWorkspaces(ws)))

	projName := "CLI Switch"
	pRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	mustDecodeJSONBytes(t, pRes.Body, &proj)
	rRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "CLI switch executor",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	mustDecodeJSONBytes(t, rRes.Body, &req)

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	var out, errOut bytes.Buffer
	code := run([]string{
		"requests", "switch-executor",
		"--request", req.ID,
		"--role", "developer",
		"--profile", "dev-alt",
		"--version", altProf.Version(),
		"--endpoint", srv.URL,
		"--token-file", tokenPath,
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("switch-executor exit=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	var sw domain.SwitchExecutorResult
	mustDecodeJSONBytes(t, out.Bytes(), &sw)
	if sw.Override.ProfileName != "dev-alt" || sw.Override.ProfileVersion != altProf.Version() || sw.Override.AttemptNo != 2 {
		t.Fatalf("unexpected CLI switch result: %+v", sw)
	}
}
