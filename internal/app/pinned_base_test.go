package app

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runGitForPinTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) // #nosec G204 -- test helper invoking git with controlled args
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupTwoCommitRepoForPinTest(t *testing.T) (repoDir, revA, revB string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitForPinTest(t, repoDir, "init", "-b", "main")
	runGitForPinTest(t, repoDir, "config", "user.email", "test@example.com")
	runGitForPinTest(t, repoDir, "config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitForPinTest(t, repoDir, "add", "a.txt")
	runGitForPinTest(t, repoDir, "commit", "-m", "commit A")
	revA = runGitForPinTest(t, repoDir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repoDir, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitForPinTest(t, repoDir, "add", "b.txt")
	runGitForPinTest(t, repoDir, "commit", "-m", "commit B")
	revB = runGitForPinTest(t, repoDir, "rev-parse", "HEAD")
	runGitForPinTest(t, repoDir, "checkout", "-q", revA)
	return repoDir, revA, revB
}

func assertConflictError(t *testing.T, err error, context string) {
	t.Helper()
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict (%s), got %v", context, err)
	}
}

func decodeRequestResult(t *testing.T, res store.Result) domain.Request {
	t.Helper()
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return req
}

func TestCreatePinsBaseRevisionExpectedHeadAndReplayBeforeGit(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()

	repoDir, revA, revB := setupTwoCommitRepoForPinTest(t)
	projName := "pin-base-proj"
	resProj, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(resProj.Body, &proj); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	ws := NewRequestWorkspaces(db, dataDir)

	// 1. New key with expected_head=B while HEAD is A -> 409 conflict, zero requests created.
	_, err = ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "wrong expected head", ExpectedHead: revB,
	})
	assertConflictError(t, err, "mismatched expected_head")
	listRaw, err := db.ReadRequest(ctx, store.RequestTarget{Action: "list", Actor: domain.RequestOwner}, store.RequestQuery{ProjectID: proj.ID})
	if err != nil || len(listRaw.(store.RequestPage).Items) != 0 {
		t.Fatalf("expected zero requests created after expected_head mismatch, err=%v", err)
	}

	// 2. Create with expected_head=A succeeds and pins A.
	createKey := uuid.NewV4().String()
	createIn := store.RequestInput{ProjectID: proj.ID, Goal: "pin A survive checkout B", ExpectedHead: revA}
	res1, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, createIn)
	if err != nil {
		t.Fatalf("create on A: %v", err)
	}
	req1 := decodeRequestResult(t, res1)
	if req1.PinnedBaseRevision != revA {
		t.Fatalf("pinned_base_revision=%q want %q", req1.PinnedBaseRevision, revA)
	}

	// 3. Checkout B and temporarily move repo away -> replay with same key & payload
	// returns the exact original request ID and pinned A without touching Git.
	runGitForPinTest(t, repoDir, "checkout", "-q", "main")
	movedRepo := repoDir + ".moved"
	if err := os.Rename(repoDir, movedRepo); err != nil {
		t.Fatal(err)
	}
	resReplay, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, createIn)
	if err != nil {
		t.Fatalf("replay create while repo unavailable: %v", err)
	}
	reqReplay := decodeRequestResult(t, resReplay)
	if reqReplay.ID != req1.ID || reqReplay.PinnedBaseRevision != revA {
		t.Fatalf("replay mismatch: got (%s,%s) want (%s,%s)", reqReplay.ID, reqReplay.PinnedBaseRevision, req1.ID, revA)
	}

	// 3b. New key WITHOUT expected_head while repo is temporarily unavailable -> fails closed,
	// never silently creating an unpinned request.
	_, err = ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "must fail closed while repo moved",
	})
	assertConflictError(t, err, "new key without expected_head while repo moved")

	// 4. Same key with modified expected_head -> idempotency conflict.
	_, err = ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, store.RequestInput{
		ProjectID: proj.ID, Goal: "pin A survive checkout B", ExpectedHead: revB,
	})
	assertConflictError(t, err, "modified expected_head on reused key")

	// 5. Restore repo (still checked out at B!) and start the request -> worktree base MUST be A, not B.
	if err := os.Rename(movedRepo, repoDir); err != nil {
		t.Fatal(err)
	}
	startRes, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req1.ID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start request pinned to A while repo is on B: %v", err)
	}
	started := decodeRequestResult(t, startRes)
	if started.Workspace == nil || started.Workspace.BaseRevision != revA {
		t.Fatalf("workspace base_revision=%+v want %q", started.Workspace, revA)
	}
	if wtHead := runGitForPinTest(t, started.Workspace.Path, "rev-parse", "HEAD"); wtHead != revA {
		t.Fatalf("worktree HEAD=%q want pinned base %q (not %q)", wtHead, revA, revB)
	}

	// 6. Successful no-flag (no expected_head) pin on A -> checkout B -> start branches from A.
	verifyNoFlagPinOnA(t, ws, proj.ID, repoDir, revA)
}

func verifyNoFlagPinOnA(t *testing.T, ws *RequestWorkspaces, projectID, repoDir, revA string) {
	t.Helper()
	ctx := t.Context()
	runGitForPinTest(t, repoDir, "checkout", "-q", revA)
	resNoFlag, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projectID, Goal: "no-flag pin on A",
	})
	if err != nil {
		t.Fatalf("create without expected_head on A: %v", err)
	}
	reqNoFlag := decodeRequestResult(t, resNoFlag)
	if reqNoFlag.PinnedBaseRevision != revA {
		t.Fatalf("no-flag pinned_base_revision=%q want %q", reqNoFlag.PinnedBaseRevision, revA)
	}
	runGitForPinTest(t, repoDir, "checkout", "-q", "main")
	startNoFlag, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: reqNoFlag.ID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start no-flag request: %v", err)
	}
	startedNF := decodeRequestResult(t, startNoFlag)
	if startedNF.Workspace == nil || startedNF.Workspace.BaseRevision != revA {
		t.Fatalf("no-flag workspace base=%+v want %q", startedNF.Workspace, revA)
	}
}

func TestCreateFailsClosedOnUnbornGitRepository(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = db.Close() }()
	ws := NewRequestWorkspaces(db, dataDir)

	// Unborn Git repository (has .git, no commits yet) MUST fail closed instead
	// of silently falling back to an unpinned manual directory.
	unbornDir := filepath.Join(t.TempDir(), "unborn-repo")
	if err := os.MkdirAll(unbornDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGitForPinTest(t, unbornDir, "init", "-q")
	unbornName := "unborn-git-proj"
	resUnbornProj, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &unbornName, RootPath: &unbornDir,
	})
	if err != nil {
		t.Fatalf("create unborn project: %v", err)
	}
	var unbornProj domain.Project
	if err := json.Unmarshal(resUnbornProj.Body, &unbornProj); err != nil {
		t.Fatal(err)
	}
	_, unbornErr := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: unbornProj.ID, Goal: "must fail on unborn HEAD",
	})
	assertConflictError(t, unbornErr, "create on unborn Git repository")
}
