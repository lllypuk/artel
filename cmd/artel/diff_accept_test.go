package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
)

func runGitInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- test helper executes trusted git in temp repo.
	cmd := exec.CommandContext(t.Context(), gitBin, append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + t.TempDir(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@local",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newDiffAcceptFixtureServer(t *testing.T, repoDir, baseSHA, resultSHA, projID, rootReqID, reqID, cardID string, lastDiffScope *string, postCalls *atomic.Int32) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCalls.Add(1)
		}
		switch r.URL.Path {
		case "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case "/v1/projects":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []app.ProjectSummary{{ID: projID, Name: "demo", RootPath: repoDir}}})
		case "/v1/requests/by-number/12":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{
				ShortID: 12, Kind: domain.RequestNumberKindRequest, RequestShortID: 12,
				RequestID: reqID, ProjectID: projID, State: "done",
			})
		case "/v1/requests/by-number/13":
			_ = json.NewEncoder(w).Encode(domain.RequestNumberLookup{
				ShortID: 13, Kind: domain.RequestNumberKindCard, RequestShortID: 12,
				RequestID: reqID, CardID: cardID, CardTitle: "SD11", CardStage: "done",
				ProjectID: projID, State: "done",
			})
		case "/v1/requests/" + reqID + "/diff":
			*lastDiffScope = r.URL.Query().Get("scope")
			_ = json.NewEncoder(w).Encode(domain.RequestDiffPatch{
				RequestID: reqID, ProjectID: projID, Scope: *lastDiffScope,
				BaseRevision: baseSHA, HeadRevision: resultSHA, Range: baseSHA + ".." + resultSHA,
				Available: true, Patch: "+new feature\n", Truncated: true, HiddenCount: 1, ChangedFiles: 2,
			})
		case "/acp/v1/requests/" + reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: reqID, ShortID: 12, ProjectID: projID, State: "done",
				Continuation: &domain.RequestContinuation{
					ParentRequestID: rootReqID, RootRequestID: rootReqID, ChainDepth: 1,
				},
				Workspace: &domain.RequestWorkspace{BaseRevision: baseSHA, Branch: "artel/request/" + reqID, State: "cleaned"},
				Result:    &domain.RequestResult{Revision: resultSHA, Summary: "done"},
			})
		case "/acp/v1/requests/" + reqID + "/chain":
			_ = json.NewEncoder(w).Encode(domain.RequestChain{
				ProjectID: projID, RootRequestID: rootReqID, TargetRequestID: reqID,
				Nodes: []domain.RequestChainNode{
					{RequestID: rootReqID, BaseRevision: baseSHA, HeadRevision: baseSHA, State: "done"},
					{RequestID: reqID, ParentRequestID: rootReqID, BaseRevision: baseSHA, HeadRevision: resultSHA, State: "done"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func TestArtelDiffAndAcceptReadOnlyModes(t *testing.T) {
	repoDir, baseSHA := initTempGitRepoForArtelTest(t)
	// Create a candidate branch with a new commit, then return to main.
	runGitInDir(t, repoDir, "checkout", "-b", "artel/candidate")
	if err := os.WriteFile(filepath.Join(repoDir, "feature.txt"), []byte("new feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoDir, "add", "feature.txt")
	runGitInDir(t, repoDir, "commit", "-m", "feat")
	resultSHA := runGitInDir(t, repoDir, "rev-parse", "HEAD")
	runGitInDir(t, repoDir, "checkout", "main")

	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	projID := uuid.NewV4().String()
	rootReqID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	var lastDiffScope string
	var postCalls atomic.Int32
	srv := localtest.NewServer(t, newDiffAcceptFixtureServer(t, repoDir, baseSHA, resultSHA, projID, rootReqID, reqID, cardID, &lastDiffScope, &postCalls))
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	// 1. artel diff #12 --chain prints patch, hidden count, and truncated notice.
	var out, errOut bytes.Buffer
	if rc := diffCmd([]string{"--chain", "--token-file", tokFile, "#12"}, &out, &errOut); rc != 0 {
		t.Fatalf("diff rc=%d err=%q", rc, errOut.String())
	}
	if lastDiffScope != "chain" || !strings.Contains(out.String(), "+new feature") || !strings.Contains(out.String(), "truncated=true") {
		t.Fatalf("unexpected diff output: scope=%q out=%q", lastDiffScope, out.String())
	}

	assertCardDiffAndAcceptGuards(t, repoDir, tokFile, reqID, &postCalls)

	// 2. artel accept #12 on clean fast-forward checkout prints git -C <quoted-root> merge --ff-only <full-sha> + follow-up ancestor warning, without modifying HEAD.
	out.Reset()
	errOut.Reset()
	indexPath := filepath.Join(repoDir, ".git", "index")
	// #nosec G304 -- test reads .git/index inside t.TempDir().
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if rc := acceptCmd([]string{"--root", repoDir, "--token-file", tokFile, "12"}, &out, &errOut); rc != 0 {
		t.Fatalf("accept ff rc=%d err=%q", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "git -C "+shellQuote(repoDir)+" merge --ff-only "+resultSHA) || !strings.Contains(out.String(), "follow-up") {
		t.Fatalf("unexpected accept ff output:\n%s", out.String())
	}
	if curHead := runGitInDir(t, repoDir, "rev-parse", "HEAD"); curHead != baseSHA {
		t.Fatalf("accept mutated HEAD: %s -> %s", baseSHA, curHead)
	}
	// #nosec G304 -- test reads .git/index inside t.TempDir().
	if indexAfter, err := os.ReadFile(indexPath); err != nil || !bytes.Equal(indexBefore, indexAfter) {
		t.Fatalf("accept mutated .git/index on read-only path (err=%v)", err)
	}

	assertAcceptRejectionsAndDivergence(t, repoDir, tokFile, resultSHA)
}

func assertCardDiffAndAcceptGuards(t *testing.T, repoDir, tokFile, reqID string, postCalls *atomic.Int32) {
	t.Helper()
	var out, errOut bytes.Buffer
	// artel diff #13 (card of #12): text prints explicit card+parent header; --json prints pure JSON.
	if rc := diffCmd([]string{"13", "--token-file", tokFile}, &out, &errOut); rc != 0 {
		t.Fatalf("card diff rc=%d err=%q", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "Карточка #13 (запрос #12)") || !strings.Contains(out.String(), "+new feature") {
		t.Fatalf("unexpected card diff text output:\n%s", out.String())
	}
	out.Reset()
	errOut.Reset()
	if rc := diffCmd([]string{"13", "--json", "--token-file", tokFile}, &out, &errOut); rc != 0 {
		t.Fatalf("card diff --json rc=%d err=%q", rc, errOut.String())
	}
	var jsonPatch domain.RequestDiffPatch
	if err := json.Unmarshal(out.Bytes(), &jsonPatch); err != nil || jsonPatch.RequestID != reqID || !jsonPatch.Available {
		t.Fatalf("card diff --json must output pure RequestDiffPatch JSON, got err=%v out=%q", err, out.String())
	}

	// artel accept #13 (card of #12) MUST fail closed with 0 POSTs, preserving --root/--token-file and `--`.
	out.Reset()
	errOut.Reset()
	rc := acceptCmd([]string{"13", "--root", repoDir, "--token-file", tokFile}, &out, &errOut)
	wantHint := "artel accept --root " + shellQuote(repoDir) + " --token-file " + shellQuote(tokFile) + " -- '12'"
	if rc != 1 || postCalls.Load() != 0 || strings.Contains(out.String(), "merge --") || !strings.Contains(errOut.String(), wantHint) {
		t.Fatalf("card accept must fail closed with 0 POSTs and full hint %q: rc=%d posts=%d out=%q err=%q",
			wantHint, rc, postCalls.Load(), out.String(), errOut.String())
	}
}

func assertAcceptRejectionsAndDivergence(t *testing.T, repoDir, tokFile, resultSHA string) {
	t.Helper()
	// Test positional-first syntax for diff (`artel diff 12 --chain`) and accept (`artel accept 12 --root ...`).
	var out, errOut bytes.Buffer
	if rc := diffCmd([]string{"12", "--chain", "--token-file", tokFile}, &out, &errOut); rc != 0 || !strings.Contains(out.String(), "объединённый diff") {
		t.Fatalf("diff positional-first --chain failed: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	otherRepo, _ := initTempGitRepoForArtelTest(t)
	if rc := acceptCmd([]string{"12", "--root", otherRepo, "--token-file", tokFile}, &out, &errOut); rc != 1 || strings.Contains(out.String(), "merge --") {
		t.Fatalf("foreign repo must fail without printing command: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}

	if err := os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", repoDir, "--token-file", tokFile, "12"}, &out, &errOut); rc != 1 || strings.Contains(out.String(), "merge --") {
		t.Fatalf("dirty tree must fail without printing command: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	_ = os.Remove(filepath.Join(repoDir, "dirty.txt"))

	if err := os.WriteFile(filepath.Join(repoDir, "other.txt"), []byte("diverge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitInDir(t, repoDir, "add", "other.txt")
	runGitInDir(t, repoDir, "commit", "-m", "diverge")
	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", repoDir, "--token-file", tokFile, "12"}, &out, &errOut); rc != 0 {
		t.Fatalf("accept diverged rc=%d err=%q", rc, errOut.String())
	}
	if strings.Contains(out.String(), "--ff-only") || !strings.Contains(out.String(), "git -C "+shellQuote(repoDir)+" merge --no-ff "+resultSHA) {
		t.Fatalf("diverged checkout must suggest git -C <root> merge --no-ff, never --ff-only:\n%s", out.String())
	}

	runGitInDir(t, repoDir, "merge", "--no-ff", "-m", "merge feat", resultSHA)
	out.Reset()
	errOut.Reset()
	if rc := acceptCmd([]string{"--root", repoDir, "--token-file", tokFile, "12"}, &out, &errOut); rc != 0 {
		t.Fatalf("accept already contained rc=%d err=%q", rc, errOut.String())
	}
	if strings.Contains(out.String(), "merge --") || !strings.Contains(out.String(), "уже содержится") {
		t.Fatalf("already-contained result must not suggest merging again:\n%s", out.String())
	}
}
