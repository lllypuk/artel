package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type gitFixture struct {
	t       *testing.T
	store   *store.Store
	dbPath  string
	dataDir string
	repo    string
	project string
	manager Manager
	gitHome string
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repo := filepath.Join(base, "repo")
	gitHome := filepath.Join(base, "git-home")
	for _, dir := range []string{dataDir, repo, gitHome} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	f := &gitFixture{
		t:       t,
		store:   s,
		dbPath:  dbPath,
		dataDir: dataDir,
		repo:    repo,
		gitHome: gitHome,
		manager: Manager{Store: s, DataDir: dataDir},
	}
	t.Cleanup(func() {
		if f.store != nil {
			_ = f.store.Close()
		}
	})
	f.git(repo, "init", "-q", "-b", "main")
	f.git(repo, "config", "user.name", "Artel Test")
	f.git(repo, "config", "user.email", "artel-test@localhost")
	f.project = f.registerProject(repo)
	return f
}

func (f *gitFixture) registerProject(root string) string {
	f.t.Helper()
	p := domain.Project{ID: uuid.NewV4().String(), RootPath: root, Name: "test", Version: 1, QueueVersion: 1}
	_, err := f.store.Apply(f.t.Context(), store.Mutation{Key: uuid.NewV4().String()}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects = append(snap.Projects, p)
		snap.Queues[p.ID] = []string{}
		return store.Result{Status: 201, Body: []byte(`{}`)}, &store.Event{Action: "seed", ProjectID: p.ID, Timestamp: "2026-12-12T00:00:00Z", Changes: []store.Change{}}, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return p.ID
}

func (f *gitFixture) createRequest(projectID, goal string) string {
	f.t.Helper()
	res, err := f.store.MutateRequest(f.t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projectID,
		Goal:      goal,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	idStart := bytes.Index(res.Body, []byte(`"id":"`))
	if idStart < 0 {
		f.t.Fatalf("missing request id in %s", res.Body)
	}
	rest := res.Body[idStart+len(`"id":"`):]
	idEnd := bytes.IndexByte(rest, '"')
	return string(rest[:idEnd])
}

func (f *gitFixture) reopenStore() {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
		f.store = nil
	}
	s, err := store.Open(f.t.Context(), f.dbPath)
	if err != nil {
		f.t.Fatal(err)
	}
	f.store = s
	f.manager.Store = s
}

func (f *gitFixture) git(dir string, args ...string) string {
	f.t.Helper()
	// #nosec G204 -- Fixed local Git test invocation.
	cmd := exec.CommandContext(f.t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{
		"HOME=" + f.gitHome,
		"PATH=/usr/bin:/bin",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel-test@localhost",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel-test@localhost",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func (f *gitFixture) commitFile(dir, rel, content, msg string) string {
	f.t.Helper()
	target := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		f.t.Fatal(err)
	}
	mustWriteFixture(f.t, target, content)
	f.git(dir, "add", "--", rel)
	f.git(dir, "commit", "-q", "-m", msg)
	return f.git(dir, "rev-parse", "HEAD")
}

func mustWriteFixture(t *testing.T, path, content string) {
	t.Helper()
	// #nosec G306 G703 -- Test-owned fixture file path.
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustReadFixtureEquals(t *testing.T, path, want string) {
	t.Helper()
	// #nosec G304 -- Test-owned fixture file path.
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("unexpected contents at %s: got %q err=%v want %q", path, data, err, want)
	}
}

func mustPrepare(t *testing.T, m Manager, reqID, root string) VerifiedWorkspace {
	t.Helper()
	ws, err := m.Prepare(t.Context(), reqID, root)
	if err != nil {
		t.Fatalf("Prepare(%s) failed: %v", reqID, err)
	}
	return ws
}

func assertOwnerDirtyStateIntact(t *testing.T, f *gitFixture, wantHead string) {
	t.Helper()
	if head := f.git(f.repo, "rev-parse", "HEAD"); head != wantHead {
		t.Fatalf("owner HEAD moved: %s != %s", head, wantHead)
	}
	if branch := f.git(f.repo, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("owner branch moved: %s", branch)
	}
	mustReadFixtureEquals(t, filepath.Join(f.repo, "shared.txt"), "owner-dirty\n")
	mustReadFixtureEquals(t, filepath.Join(f.repo, "untracked.txt"), "owner-untracked\n")
	if diff := f.git(f.repo, "diff", "--cached", "--name-only"); diff != "staged2.txt" {
		t.Fatalf("owner staged index altered: %q", diff)
	}
}

func TestRequestWorktreesIsolationDirtyOwnerAndRestart(t *testing.T) {
	f := newGitFixture(t)
	baseA := f.commitFile(f.repo, "shared.txt", "base\n", "base commit")
	mustWriteFixture(t, filepath.Join(f.repo, "shared.txt"), "owner-dirty\n")
	mustWriteFixture(t, filepath.Join(f.repo, "staged.txt"), "owner-staged\n")
	f.git(f.repo, "add", "staged.txt")
	mustWriteFixture(t, filepath.Join(f.repo, "untracked.txt"), "owner-untracked\n")

	reqA := f.createRequest(f.project, "Request A")
	wsA := mustPrepare(t, f.manager, reqA, f.repo)
	if wsA.Binding.BaseRevision != baseA || wsA.HeadRevision != baseA || wsA.BranchRevision != baseA {
		t.Fatalf("unexpected A revisions: %+v", wsA)
	}
	if wsA.Binding.State != store.RequestWorkspaceReady || wsA.Binding.Branch != store.RequestWorkspaceBranchPrefix+reqA {
		t.Fatalf("unexpected A binding: %+v", wsA.Binding)
	}
	if info, err := os.Lstat(f.dataDir + ".worktrees"); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("unexpected worktrees root info: %+v %v", info, err)
	}
	if status := f.git(wsA.Binding.WorktreePath, "status", "--porcelain"); status != "" {
		t.Fatalf("expected clean freshly prepared worktree, got status %q", status)
	}
	mustWriteFixture(t, filepath.Join(wsA.Binding.WorktreePath, "shared.txt"), "A-wip\n")
	mustWriteFixture(t, filepath.Join(wsA.Binding.WorktreePath, "a-notes.txt"), "keep-a\n")

	f.git(f.repo, "commit", "-q", "-m", "owner advances main")
	baseB := f.git(f.repo, "rev-parse", "HEAD")
	mustWriteFixture(t, filepath.Join(f.repo, "staged2.txt"), "owner-staged-2\n")
	f.git(f.repo, "add", "staged2.txt")

	reqB := f.createRequest(f.project, "Request B")
	wsB := mustPrepare(t, f.manager, reqB, f.repo)
	if wsB.Binding.BaseRevision != baseB {
		t.Fatalf("expected B base %s, got %s", baseB, wsB.Binding.BaseRevision)
	}
	commitB := f.commitFile(wsB.Binding.WorktreePath, "shared.txt", "B-result\n", "B changes shared.txt")
	if _, err := f.manager.ValidateResultRevision(t.Context(), wsB.Binding, commitB); err != nil {
		t.Fatalf("ValidateResultRevision B failed: %v", err)
	}

	f.reopenStore()
	wsAAgain := mustPrepare(t, f.manager, reqA, f.repo)
	if wsAAgain.Binding.BaseRevision != baseA {
		t.Fatalf("A base changed across restart: got %s want %s", wsAAgain.Binding.BaseRevision, baseA)
	}
	mustReadFixtureEquals(t, filepath.Join(wsAAgain.Binding.WorktreePath, "shared.txt"), "A-wip\n")
	mustReadFixtureEquals(t, filepath.Join(wsAAgain.Binding.WorktreePath, "a-notes.txt"), "keep-a\n")

	commitA := f.commitFile(wsAAgain.Binding.WorktreePath, "shared.txt", "A-result\n", "A changes shared.txt")
	if _, err := f.manager.ValidateResultRevision(t.Context(), wsAAgain.Binding, commitA); err != nil {
		t.Fatalf("ValidateResultRevision A failed: %v", err)
	}
	assertIsolatedRangesAndOrphanOwner(t, f, baseA, baseB, commitA, commitB, wsAAgain.Binding, wsB.Binding)
}

func assertIsolatedRangesAndOrphanOwner(t *testing.T, f *gitFixture, baseA, baseB, commitA, commitB string, bA, bB store.RequestWorkspace) {
	t.Helper()
	if rangeA := f.git(f.repo, "rev-list", baseA+".."+commitA); rangeA != commitA {
		t.Fatalf("unexpected A commit range: %q != %s", rangeA, commitA)
	}
	if rangeB := f.git(f.repo, "rev-list", baseB+".."+commitB); rangeB != commitB {
		t.Fatalf("unexpected B commit range: %q != %s", rangeB, commitB)
	}
	if got := f.git(f.repo, "show", commitA+":shared.txt"); got != "A-result" {
		t.Fatalf("unexpected commitA shared.txt: %q", got)
	}
	if got := f.git(f.repo, "show", commitB+":shared.txt"); got != "B-result" {
		t.Fatalf("unexpected commitB shared.txt: %q", got)
	}
	assertOwnerDirtyStateIntact(t, f, baseB)

	f.git(f.repo, "checkout", "-q", "--orphan", "owner-orphan")
	f.commitFile(f.repo, "orphan.txt", "orphan\n", "owner orphan commit")
	for _, tc := range []struct {
		binding store.RequestWorkspace
		rev     string
	}{{bA, commitA}, {bB, commitB}} {
		if _, err := f.manager.ValidateResultRevision(t.Context(), tc.binding, tc.rev); err != nil {
			t.Fatalf("ValidateResultRevision after owner orphan failed: %v", err)
		}
		if _, err := os.Stat(tc.binding.WorktreePath); err != nil {
			t.Fatalf("expected retained worktree %s: %v", tc.binding.WorktreePath, err)
		}
	}
}

type faultBindingStore struct {
	inner     *store.Store
	failPin   bool
	failReady bool
}

func (s *faultBindingStore) RequestWorkspace(ctx context.Context, requestID string) (store.RequestWorkspace, bool, error) {
	return s.inner.RequestWorkspace(ctx, requestID)
}

func (s *faultBindingStore) PinRequestWorkspace(ctx context.Context, in store.RequestWorkspace) (store.RequestWorkspace, bool, error) {
	ws, created, err := s.inner.PinRequestWorkspace(ctx, in)
	if err != nil {
		return ws, created, err
	}
	if s.failPin {
		return store.RequestWorkspace{}, false, errors.New("simulated crash after pin before git worktree add")
	}
	return ws, created, nil
}

func (s *faultBindingStore) MarkRequestWorkspaceReady(ctx context.Context, requestID string, id store.RequestWorkspaceIdentity) (store.RequestWorkspace, error) {
	if s.failReady {
		return store.RequestWorkspace{}, errors.New("simulated crash after git worktree add before ready")
	}
	return s.inner.MarkRequestWorkspaceReady(ctx, requestID, id)
}

func TestFailedCheckoutIsNotAdopted(t *testing.T) {
	f := newGitFixture(t)
	f.commitFile(f.repo, "f.txt", "v1", "base")
	req := f.createRequest(f.project, "Hook failure")
	hooks := t.TempDir()
	f.git(f.repo, "config", "core.hooksPath", hooks)
	hook := filepath.Join(hooks, "post-checkout")
	fail, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fail, hook); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); err == nil {
		t.Fatal("expected hook failure")
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceAmbiguous) {
		t.Fatalf("unexpected retry after failed checkout: %v", err)
	}
}

func TestGitCancellation(t *testing.T) {
	f := newGitFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := inspectRepoIdentity(ctx, defaultGitTimeout, f.repo); !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	// Waiting for a foreground helper must respect the command deadline.
	before := time.Now()
	if _, _, err := gitRun(t.Context(), 150*time.Millisecond, f.repo, false, "-c", "alias.pause=!sleep 5", "pause"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost timeout: %v", err)
	}
	if time.Since(before) >= 4*time.Second {
		t.Fatal("checkout waited for its child after cancellation")
	}
	// A successful hook that leaves a helper on stderr must not turn a
	// completed checkout into an ambiguous failure on the next start.
	_, code, err := gitRun(t.Context(), defaultGitTimeout, f.repo, false, "-c", "alias.background=!sleep 5 >&2 &", "background")
	if err != nil || code != 0 {
		t.Fatalf("successful Git exit lost to inherited stderr: code=%d err=%v", code, err)
	}
}

func TestPreparePinBeforeSideEffectsAndRecovery(t *testing.T) {
	t.Run("crash after pin before git worktree add preserves pinned base", testCrashAfterPinBeforeWorktree)
	t.Run("crash after git worktree add before mark ready preserves dirty files", testCrashAfterWorktreeBeforeReady)
	t.Run("crash before ready with unexpected descendant commit blocks", testCrashBeforeReadyWithUnexpectedCommit)
	t.Run("locked worktree during binding is ambiguous without force or unlock", testLockedWorktreeDuringBinding)
}

func testCrashAfterPinBeforeWorktree(t *testing.T) {
	f := newGitFixture(t)
	base1 := f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Interrupted after pin")

	crashMgr := Manager{Store: &faultBindingStore{inner: f.store, failPin: true}, DataDir: f.dataDir}
	if _, err := crashMgr.Prepare(t.Context(), req, f.repo); err == nil {
		t.Fatal("expected simulated crash error")
	}
	binding, found, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil || !found || binding.State != store.RequestWorkspaceBinding || binding.BaseRevision != base1 {
		t.Fatalf("expected binding at base1, found=%v err=%v %+v", found, err, binding)
	}
	_ = f.commitFile(f.repo, "f.txt", "v2\n", "c2")
	ws := mustPrepare(t, f.manager, req, f.repo)
	if ws.Binding.BaseRevision != base1 || ws.HeadRevision != base1 || ws.Binding.State != store.RequestWorkspaceReady {
		t.Fatalf("expected worktree pinned at base1=%s, got %+v", base1, ws)
	}
}

func testCrashAfterWorktreeBeforeReady(t *testing.T) {
	f := newGitFixture(t)
	base := f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Interrupted before ready")

	crashMgr := Manager{Store: &faultBindingStore{inner: f.store, failReady: true}, DataDir: f.dataDir}
	if _, err := crashMgr.Prepare(t.Context(), req, f.repo); err == nil {
		t.Fatal("expected simulated ready failure")
	}
	binding, found, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil || !found || binding.State != store.RequestWorkspaceBinding {
		t.Fatalf("expected binding state, found=%v err=%v %+v", found, err, binding)
	}
	wipFile := filepath.Join(binding.WorktreePath, "wip.txt")
	mustWriteFixture(t, wipFile, "uncommitted")

	ws := mustPrepare(t, f.manager, req, f.repo)
	if ws.Binding.State != store.RequestWorkspaceReady || ws.HeadRevision != base {
		t.Fatalf("unexpected resumed workspace: %+v", ws)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); err != nil {
		t.Fatalf("Verify after resumed worktree failed: %v", err)
	}
	mustReadFixtureEquals(t, wipFile, "uncommitted")
}

func testCrashBeforeReadyWithUnexpectedCommit(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Interrupted with unexpected commit")

	crashMgr := Manager{Store: &faultBindingStore{inner: f.store, failReady: true}, DataDir: f.dataDir}
	if _, err := crashMgr.Prepare(t.Context(), req, f.repo); err == nil {
		t.Fatal("expected simulated ready failure")
	}
	binding, found, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil || !found || binding.State != store.RequestWorkspaceBinding {
		t.Fatalf("expected binding state, found=%v err=%v %+v", found, err, binding)
	}
	extraSHA := f.commitFile(binding.WorktreePath, "extra.txt", "unexpected\n", "unexpected descendant")
	extraWIP := filepath.Join(binding.WorktreePath, "extra-wip.txt")
	mustWriteFixture(t, extraWIP, "keep-dirty")

	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceAmbiguous) || !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrWorkspaceAmbiguous & ErrBranchMismatch, got %v", err)
	}
	after, _, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil || after.State != store.RequestWorkspaceBinding {
		t.Fatalf("binding state changed unexpectedly: %+v %v", after, err)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+binding.Branch); got != extraSHA {
		t.Fatalf("branch ref modified during blocked resume: %s != %s", got, extraSHA)
	}
	mustReadFixtureEquals(t, extraWIP, "keep-dirty")
}

func testLockedWorktreeDuringBinding(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Locked worktree")

	crashMgr := Manager{Store: &faultBindingStore{inner: f.store, failReady: true}, DataDir: f.dataDir}
	if _, err := crashMgr.Prepare(t.Context(), req, f.repo); err == nil {
		t.Fatal("expected simulated ready failure")
	}
	binding, _, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "worktree", "lock", "--reason", "initializing", binding.WorktreePath)

	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceAmbiguous) {
		t.Fatalf("expected ErrWorkspaceAmbiguous, got %v", err)
	}
	after, _, err := f.store.RequestWorkspace(t.Context(), req)
	if err != nil || after.State != store.RequestWorkspaceBinding {
		t.Fatalf("binding state changed unexpectedly: %+v %v", after, err)
	}
}

func TestPrepareCollisionsAndStaleRegistrations(t *testing.T) {
	t.Run("pre-existing branch at base fails before pinning", testBranchCollision)
	t.Run("pre-existing directory preserves contents", testDirCollision)
	t.Run("pre-existing file preserves contents", testFileCollision)
	t.Run("stale prunable worktree registration fails without pruning", testStalePrunableCollision)
}

func testBranchCollision(t *testing.T) {
	f := newGitFixture(t)
	base := f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Branch collision")
	branch := store.RequestWorkspaceBranchPrefix + req
	for _, conflict := range []string{"artel", "artel/request", branch, branch + "/child"} {
		f.git(f.repo, "branch", conflict, base)

		if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrBranchCollision) {
			t.Fatalf("expected ErrBranchCollision, got %v", err)
		}
		if _, found, err := f.store.RequestWorkspace(t.Context(), req); err != nil || found {
			t.Fatalf("expected no binding persisted on collision, found=%v err=%v", found, err)
		}
		if got := f.git(f.repo, "rev-parse", "refs/heads/"+conflict); got != base {
			t.Fatalf("existing branch modified: %s != %s", got, base)
		}
		f.git(f.repo, "branch", "-d", conflict)
	}
}

func testDirCollision(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Dir collision")
	wtRoot := f.dataDir + ".worktrees"
	existing := filepath.Join(wtRoot, req)
	if err := os.MkdirAll(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(existing, "keep.txt")
	mustWriteFixture(t, keep, "precious")

	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceCollision) {
		t.Fatalf("expected ErrWorkspaceCollision, got %v", err)
	}
	if _, found, err := f.store.RequestWorkspace(t.Context(), req); err != nil || found {
		t.Fatalf("expected no binding persisted, found=%v err=%v", found, err)
	}
	mustReadFixtureEquals(t, keep, "precious")
}

func testFileCollision(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "File collision")
	wtRoot := f.dataDir + ".worktrees"
	if err := os.Mkdir(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(wtRoot, req)
	mustWriteFixture(t, existing, "keep-file")

	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceCollision) {
		t.Fatalf("expected ErrWorkspaceCollision, got %v", err)
	}
	if _, found, err := f.store.RequestWorkspace(t.Context(), req); err != nil || found {
		t.Fatalf("expected no binding persisted, found=%v err=%v", found, err)
	}
	mustReadFixtureEquals(t, existing, "keep-file")
}

func testStalePrunableCollision(t *testing.T) {
	f := newGitFixture(t)
	base := f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Stale registration")
	wtRoot := f.dataDir + ".worktrees"
	if err := os.Mkdir(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(wtRoot, req)
	f.git(f.repo, "worktree", "add", "--detach", stalePath, base)
	if err := os.RemoveAll(stalePath); err != nil {
		t.Fatal(err)
	}

	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceAmbiguous) {
		t.Fatalf("expected ErrWorkspaceAmbiguous, got %v", err)
	}
	if _, found, err := f.store.RequestWorkspace(t.Context(), req); err != nil || found {
		t.Fatalf("expected no binding persisted, found=%v err=%v", found, err)
	}
	if list := f.git(f.repo, "worktree", "list", "--porcelain"); !strings.Contains(list, stalePath) {
		t.Fatalf("stale entry unexpectedly pruned: %s", list)
	}
}

func setupReadyWorkspace(t *testing.T) (*gitFixture, string, VerifiedWorkspace) {
	t.Helper()
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Ready request")
	return f, req, mustPrepare(t, f.manager, req, f.repo)
}

func TestVerifyAndPrepareLossAndTampering(t *testing.T) {
	t.Run("deleted worktree directory reports lost without recreating", testDeletedWorktreeLost)
	t.Run("deleted worktrees root reports lost without recreating", testDeletedWorktreesRootLost)
	t.Run("symlink replacement", testSymlinkReplacement)
	t.Run("rename aside mkdir copy dot git", testRenameAsideMkdirCopyDotGit)
	t.Run("rename aside mkdir hardlink dot git", testRenameAsideMkdirHardlinkDotGit)
	t.Run("tampered or missing admin marker", testTamperedOrMissingAdminMarker)
	t.Run("recreated worktree via git after delete and prune", testRecreatedWorktreeAfterDeleteAndPrune)
	t.Run("empty dir replacement", testEmptyDirReplacement)
	t.Run("independent git init repo replacement", testIndependentRepoReplacement)
	t.Run("forged dot git pointing to another request admin dir", testForgedDotGitReplacement)
	t.Run("detached HEAD and switched branch", testDetachedAndSwitchedBranch)
	t.Run("force-reset branch to unrelated orphan commit", testForceResetOrphanBranch)
	t.Run("swapped projectRoot with different repo", testSwappedProjectRoot)
}

func testDeletedWorktreeLost(t *testing.T) {
	f, req, ws := setupReadyWorkspace(t)
	commit := f.commitFile(ws.Binding.WorktreePath, "work.txt", "saved\n", "work commit")
	if err := os.RemoveAll(ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceLost) {
		t.Fatalf("expected Verify ErrWorkspaceLost, got %v", err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceLost) {
		t.Fatalf("expected Prepare ErrWorkspaceLost, got %v", err)
	}
	if _, err := os.Lstat(ws.Binding.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("Prepare recreated lost worktree: %v", err)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+ws.Binding.Branch); got != commit {
		t.Fatalf("request branch lost: %s != %s", got, commit)
	}
}

func testDeletedWorktreesRootLost(t *testing.T) {
	f, req, ws := setupReadyWorkspace(t)
	if err := os.RemoveAll(f.dataDir + ".worktrees"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceLost) {
		t.Fatalf("expected Verify ErrWorkspaceLost, got %v", err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceLost) {
		t.Fatalf("expected Prepare ErrWorkspaceLost, got %v", err)
	}
	if _, err := os.Lstat(f.dataDir + ".worktrees"); !os.IsNotExist(err) {
		t.Fatalf("worktrees root recreated unexpectedly: %v", err)
	}
}

func testSymlinkReplacement(t *testing.T) {
	f, req, ws := setupReadyWorkspace(t)
	decoy := t.TempDir()
	if err := os.RemoveAll(ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected Verify ErrWorkspaceReplaced, got %v", err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected Prepare ErrUnsafePath, got %v", err)
	}
}

func testRenameAsideMkdirCopyDotGit(t *testing.T) {
	f, req, ws := setupReadyWorkspace(t)
	c1 := f.commitFile(ws.Binding.WorktreePath, "work.txt", "committed\n", "work")
	mustWriteFixture(t, filepath.Join(ws.Binding.WorktreePath, "pending.txt"), "unsaved-work\n")

	aside := ws.Binding.WorktreePath + ".aside"
	if err := os.Rename(ws.Binding.WorktreePath, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ws.Binding.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Test-owned fixture file path.
	dotGitBytes, err := os.ReadFile(filepath.Join(aside, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFixture(t, filepath.Join(ws.Binding.WorktreePath, ".git"), string(dotGitBytes))

	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected Verify ErrWorkspaceReplaced, got %v", err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected Prepare ErrWorkspaceReplaced, got %v", err)
	}
	if _, err := f.manager.ValidateResultRevision(t.Context(), ws.Binding, c1); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ValidateResultRevision ErrWorkspaceReplaced, got %v", err)
	}
	mustReadFixtureEquals(t, filepath.Join(aside, "pending.txt"), "unsaved-work\n")
	mustReadFixtureEquals(t, filepath.Join(ws.Binding.WorktreePath, ".git"), string(dotGitBytes))
}

func testRenameAsideMkdirHardlinkDotGit(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	_ = f.commitFile(ws.Binding.WorktreePath, "work.txt", "committed\n", "work")
	mustWriteFixture(t, filepath.Join(ws.Binding.WorktreePath, "pending.txt"), "unsaved-work\n")

	aside := ws.Binding.WorktreePath + ".aside"
	if err := os.Rename(ws.Binding.WorktreePath, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ws.Binding.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(aside, ".git"), filepath.Join(ws.Binding.WorktreePath, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected Verify ErrWorkspaceReplaced for hard-linked .git in new dir, got %v", err)
	}
	mustReadFixtureEquals(t, filepath.Join(aside, "pending.txt"), "unsaved-work\n")
	if _, err := os.Lstat(filepath.Join(ws.Binding.WorktreePath, ".git")); err != nil {
		t.Fatalf("expected replacement .git preserved: %v", err)
	}
}

func testTamperedOrMissingAdminMarker(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	markerPath := filepath.Join(ws.Binding.Identity.AdminGitDir, adminMarkerFile)
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced for missing admin marker, got %v", err)
	}
	mustWriteFixture(t, markerPath, uuid.NewV4().String()+"\n")
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced for mismatched admin marker UUID, got %v", err)
	}
	mustWriteFixture(t, markerPath, "bad-marker\n")
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced for malformed admin marker, got %v", err)
	}
}

func testRecreatedWorktreeAfterDeleteAndPrune(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	c1 := f.commitFile(ws.Binding.WorktreePath, "work.txt", "saved\n", "work")
	if err := os.RemoveAll(ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "worktree", "prune")
	f.git(f.repo, "worktree", "add", ws.Binding.WorktreePath, ws.Binding.Branch)

	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected Verify ErrWorkspaceReplaced for recreated worktree, got %v", err)
	}
	if _, err := f.manager.ValidateResultRevision(t.Context(), ws.Binding, c1); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ValidateResultRevision ErrWorkspaceReplaced for recreated worktree, got %v", err)
	}
}

func testEmptyDirReplacement(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	if err := os.RemoveAll(ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ws.Binding.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced, got %v", err)
	}
}

func testIndependentRepoReplacement(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	if err := os.RemoveAll(ws.Binding.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(ws.Binding.WorktreePath, 0o700); err != nil {
		t.Fatal(err)
	}
	f.git(ws.Binding.WorktreePath, "init", "-q", "-b", "main")
	f.commitFile(ws.Binding.WorktreePath, "fake.txt", "fake\n", "fake")
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced, got %v", err)
	}
}

func testForgedDotGitReplacement(t *testing.T) {
	f, _, wsA := setupReadyWorkspace(t)
	reqB := f.createRequest(f.project, "Other request")
	wsB := mustPrepare(t, f.manager, reqB, f.repo)
	adminA := f.git(wsA.Binding.WorktreePath, "rev-parse", "--path-format=absolute", "--git-dir")
	mustWriteFixture(t, filepath.Join(wsB.Binding.WorktreePath, ".git"), "gitdir: "+adminA+"\n")
	if _, err := f.manager.Verify(t.Context(), wsB.Binding); !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced, got %v", err)
	}
}

func testDetachedAndSwitchedBranch(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	f.git(ws.Binding.WorktreePath, "checkout", "-q", "--detach", ws.HeadRevision)
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch for detached HEAD, got %v", err)
	}
	f.git(ws.Binding.WorktreePath, "checkout", "-q", "-b", "wrong-branch")
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch for wrong branch, got %v", err)
	}
}

func testForceResetOrphanBranch(t *testing.T) {
	f, _, ws := setupReadyWorkspace(t)
	f.git(ws.Binding.WorktreePath, "checkout", "-q", "--orphan", "temp-orphan")
	orphanSHA := f.commitFile(ws.Binding.WorktreePath, "o.txt", "orphan\n", "orphan")
	f.git(ws.Binding.WorktreePath, "checkout", "-q", "-B", ws.Binding.Branch, orphanSHA)
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrAncestryViolation) {
		t.Fatalf("expected ErrAncestryViolation, got %v", err)
	}
}

func testSwappedProjectRoot(t *testing.T) {
	f, req, ws := setupReadyWorkspace(t)
	otherRepo := filepath.Join(t.TempDir(), "other")
	if err := os.Mkdir(otherRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	f.git(otherRepo, "init", "-q", "-b", "main")
	baseOther := f.commitFile(otherRepo, "x.txt", "x\n", "other")

	// Passing a different repository path must return ErrRepositoryMismatch.
	if _, err := f.manager.Prepare(t.Context(), req, otherRepo); !errors.Is(err, ErrRepositoryMismatch) {
		t.Fatalf("expected ErrRepositoryMismatch on Prepare with otherRepo, got %v", err)
	}
	otherBinding := ws.Binding
	otherBinding.ProjectRoot = otherRepo
	if _, err := f.manager.Verify(t.Context(), otherBinding); !errors.Is(err, ErrRepositoryMismatch) {
		t.Fatalf("expected ErrRepositoryMismatch on Verify with otherRepo, got %v", err)
	}

	// Swapping f.repo in place with a linked worktree of otherRepo also changes common-dir.
	linkedOther := filepath.Join(t.TempDir(), "linked-other")
	f.git(otherRepo, "worktree", "add", "-b", "other-branch", linkedOther, baseOther)
	if err := os.RemoveAll(f.repo); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(linkedOther, f.repo); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); !errors.Is(err, ErrRepositoryMismatch) {
		t.Fatalf("expected ErrRepositoryMismatch after swapping repo common-dir, got %v", err)
	}
}

func TestPrepareUnsafePathsAndInvalidReposBeforeWrites(t *testing.T) {
	t.Run("symlinked dataDir", testSymlinkedDataDir)
	t.Run("symlinked and unsafe worktrees root", testUnsafeWorktreesRoot)
	t.Run("overlapping forbidden roots vs allowed sibling token file", testForbiddenRootsOverlap)
	t.Run("unborn non-git and nested subdir rejected", testInvalidReposRejected)
}

func testSymlinkedDataDir(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Symlink dataDir")
	link := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(f.dataDir, link); err != nil {
		t.Fatal(err)
	}
	mgr := Manager{Store: f.store, DataDir: link}
	if _, err := mgr.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath, got %v", err)
	}
	if _, found, _ := f.store.RequestWorkspace(t.Context(), req); found {
		t.Fatal("unexpected binding created")
	}
}

func testUnsafeWorktreesRoot(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	req := f.createRequest(f.project, "Unsafe worktrees root")
	wtRoot := f.dataDir + ".worktrees"
	if err := os.Symlink(t.TempDir(), wtRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath for symlinked .worktrees, got %v", err)
	}
	if err := os.Remove(wtRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Deliberately unsafe permissions on test-owned fixture exercise rejection.
	if err := os.Chmod(wtRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.manager.Prepare(t.Context(), req, f.repo); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath for 0755 .worktrees, got %v", err)
	}
	if _, found, _ := f.store.RequestWorkspace(t.Context(), req); found {
		t.Fatal("unexpected binding created")
	}
}

func testForbiddenRootsOverlap(t *testing.T) {
	f := newGitFixture(t)
	_ = f.commitFile(f.repo, "f.txt", "v1\n", "c1")
	wtRoot := f.dataDir + ".worktrees"
	siblingToken := filepath.Join(filepath.Dir(f.dataDir), "owner.token")
	mustWriteFixture(t, siblingToken, "secret")

	reqBad := f.createRequest(f.project, "Overlap home")
	for _, forbidden := range []string{filepath.Join(wtRoot, "profile-home"), filepath.Dir(f.dataDir)} {
		if _, err := f.manager.WithForbiddenRoots(forbidden).Prepare(t.Context(), reqBad, f.repo); !errors.Is(err, ErrUnsafePath) {
			t.Fatalf("expected ErrUnsafePath for forbidden %q, got %v", forbidden, err)
		}
	}
	if _, found, _ := f.store.RequestWorkspace(t.Context(), reqBad); found {
		t.Fatal("unexpected binding created")
	}
	reqOK := f.createRequest(f.project, "Allowed sibling token")
	_ = mustPrepare(t, f.manager.WithForbiddenRoots(siblingToken), reqOK, f.repo)
}

func testInvalidReposRejected(t *testing.T) {
	f := newGitFixture(t)
	unbornRepo := filepath.Join(t.TempDir(), "unborn")
	nonGit := filepath.Join(t.TempDir(), "plain")
	for _, d := range []string{unbornRepo, nonGit} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.git(unbornRepo, "init", "-q")
	_ = f.commitFile(f.repo, "sub/file.txt", "nested\n", "nested")
	subDir := filepath.Join(f.repo, "sub")

	for _, dir := range []string{unbornRepo, nonGit, subDir} {
		proj := f.registerProject(dir)
		req := f.createRequest(proj, "invalid repo")
		if _, err := f.manager.Prepare(t.Context(), req, dir); !errors.Is(err, ErrInvalidRepository) {
			t.Fatalf("expected ErrInvalidRepository for %s, got %v", dir, err)
		}
		if _, found, _ := f.store.RequestWorkspace(t.Context(), req); found {
			t.Fatalf("unexpected binding persisted for %s", req)
		}
	}
}

func TestLinkedCheckoutAsRegisteredProjectRoot(t *testing.T) {
	f := newGitFixture(t)
	base := f.commitFile(f.repo, "root.txt", "root\n", "initial")
	linkedCheckout := filepath.Join(t.TempDir(), "linked-checkout")
	f.git(f.repo, "worktree", "add", "-b", "feature/base", linkedCheckout, base)
	linkedBase := f.commitFile(linkedCheckout, "feat.txt", "feat\n", "linked base")

	proj := f.registerProject(linkedCheckout)
	req := f.createRequest(proj, "Linked checkout request")
	ws := mustPrepare(t, f.manager, req, linkedCheckout)
	if ws.Binding.RepoCommonDir != filepath.Join(f.repo, ".git") || ws.Binding.BaseRevision != linkedBase {
		t.Fatalf("unexpected linked binding: %+v", ws.Binding)
	}
	if _, err := f.manager.Verify(t.Context(), ws.Binding); err != nil {
		t.Fatalf("Verify on linked checkout failed: %v", err)
	}
	nextCommit := f.commitFile(ws.Binding.WorktreePath, "feat.txt", "feat-done\n", "finish")
	if _, err := f.manager.ValidateResultRevision(t.Context(), ws.Binding, nextCommit); err != nil {
		t.Fatalf("ValidateResultRevision on linked checkout failed: %v", err)
	}
}

func TestConcurrentBranchUpdateAtAcceptance(t *testing.T) {
	f := newGitFixture(t)
	base := f.commitFile(f.repo, "f", "base", "base")
	ws := mustPrepare(t, f.manager, f.createRequest(f.project, "close"), f.repo)
	dir := ws.Binding.WorktreePath
	tip := f.commitFile(dir, "f", "work", "work")
	verified, err := f.manager.ValidateCloseRevisions(t.Context(), ws.Binding, tip, []string{tip})
	if err != nil {
		t.Fatal(err)
	}

	ref := "refs/heads/" + ws.Binding.Branch
	applied := false
	err = verified.WithLockedTip(t.Context(), func() error {
		applied = true
		if _, _, err := gitRun(t.Context(), defaultGitTimeout, dir, false, "update-ref", ref, base, tip); err == nil {
			t.Fatal("concurrent branch update succeeded during acceptance")
		}
		return nil
	})
	if err != nil || !applied {
		t.Fatalf("acceptance failed: %v", err)
	}
	// The same update can proceed after acceptance. A caller holding the old
	// validation must now fail before it writes a stale result.
	f.git(dir, "update-ref", ref, base, tip)
	apply := func() error { t.Fatal("stale acceptance"); return nil }
	if err := verified.WithLockedTip(t.Context(), apply); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("changed tip: %v", err)
	}
	f.git(dir, "checkout", "-q", "-b", "other", tip)
	if err := verified.WithLockedTip(t.Context(), apply); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("wrong branch at same tip: %v", err)
	}
}

func TestRevisionAndCardAncestryValidation(t *testing.T) {
	f := newGitFixture(t)
	preBase := f.commitFile(f.repo, "pre.txt", "0\n", "pre-base")
	base := f.commitFile(f.repo, "base.txt", "1\n", "base")

	reqA, reqB := f.createRequest(f.project, "Multi-card"), f.createRequest(f.project, "Sibling")
	wsA, wsB := mustPrepare(t, f.manager, reqA, f.repo), mustPrepare(t, f.manager, reqB, f.repo)
	siblingCommit := f.commitFile(wsB.Binding.WorktreePath, "b.txt", "b\n", "sibling")

	if _, err := f.manager.ValidateResultRevision(t.Context(), wsA.Binding, base); !errors.Is(err, ErrNoSubmittedWork) || !errors.Is(err, ErrAncestryViolation) {
		t.Fatalf("expected ErrNoSubmittedWork & ErrAncestryViolation for base, got %v", err)
	}

	c1 := f.commitFile(wsA.Binding.WorktreePath, "c1.txt", "card1\n", "card 1")
	c2 := f.commitFile(wsA.Binding.WorktreePath, "c2.txt", "card2\n", "card 2")
	mustWriteFixture(t, filepath.Join(wsA.Binding.WorktreePath, "fixture-turns-"+reqA), "[\"coordinator\"]\n")

	verified, err := f.manager.ValidateResultRevision(t.Context(), wsA.Binding, c2)
	if err != nil || verified.HeadRevision != c2 || verified.BranchRevision != c2 {
		t.Fatalf("ValidateResultRevision c2 failed: %v %+v", err, verified)
	}
	assertInvalidAndMismatchedResultRevs(t, f.manager, wsA.Binding, c1, c2, siblingCommit)
	assertCardAndCloseRevisions(t, f.manager, wsA.Binding, base, preBase, c1, c2, siblingCommit)
}

func assertInvalidAndMismatchedResultRevs(t *testing.T, m Manager, b store.RequestWorkspace, c1, c2, sibling string) {
	t.Helper()
	for _, bad := range []string{"", "deadbeef", strings.ToUpper(c2)} {
		if _, err := m.ValidateResultRevision(t.Context(), b, bad); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %q, got %v", bad, err)
		}
	}
	for _, mismatch := range []string{c1, sibling} {
		if _, err := m.ValidateResultRevision(t.Context(), b, mismatch); !errors.Is(err, ErrRevisionMismatch) {
			t.Fatalf("expected ErrRevisionMismatch for %s, got %v", mismatch, err)
		}
	}
}

func assertCardAndCloseRevisions(t *testing.T, m Manager, b store.RequestWorkspace, base, preBase, c1, c2, sibling string) {
	t.Helper()
	for _, okCard := range []string{c1, c2} {
		if err := m.ValidateCardRevision(t.Context(), b, c2, okCard); err != nil {
			t.Fatalf("ValidateCardRevision(%s) failed: %v", okCard, err)
		}
	}
	if _, err := m.ValidateCloseRevisions(t.Context(), b, c2, []string{c1, c2}); err != nil {
		t.Fatalf("ValidateCloseRevisions multi-card failed: %v", err)
	}
	if _, err := m.ValidateCloseRevisions(t.Context(), b, c2, []string{c2}); err != nil {
		t.Fatalf("ValidateCloseRevisions single-card failed: %v", err)
	}
	if _, err := m.ValidateCloseRevisions(t.Context(), b, c2, []string{c1}); !errors.Is(err, ErrRevisionMismatch) {
		t.Fatalf("expected ErrRevisionMismatch for non-tip single card, got %v", err)
	}
	if err := m.ValidateCardRevision(t.Context(), b, c2, base); !errors.Is(err, ErrNoSubmittedWork) {
		t.Fatalf("expected ErrNoSubmittedWork for base card, got %v", err)
	}
	for _, badCard := range []string{preBase, sibling, strings.Repeat("0", 40)} {
		if err := m.ValidateCardRevision(t.Context(), b, c2, badCard); !errors.Is(err, ErrAncestryViolation) {
			t.Fatalf("expected ErrAncestryViolation for %s, got %v", badCard, err)
		}
	}
	if err := m.ValidateCardRevision(t.Context(), b, c2, "bad"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for malformed card SHA, got %v", err)
	}
}

func TestOperationalErrorsPreservedOverDeterministicWorktreeSentinels(t *testing.T) {
	emfileErr := &os.PathError{Op: "open", Path: "/tmp/x", Err: syscall.EMFILE}
	if got := wrapWorkspaceReplacedOrOperational(emfileErr, "tampered"); errors.Is(got, ErrWorkspaceReplaced) || !errors.Is(got, syscall.EMFILE) {
		t.Fatalf("expected raw EMFILE preserved, got %v", got)
	}
	if got := wrapWorkspaceReplacedOrOperational(os.ErrNotExist, "missing"); !errors.Is(got, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced on ENOENT, got %v", got)
	}
	pipeErr := errors.New("git ls-files stdout pipe failed: " + syscall.EMFILE.Error())
	if got := gitFailure(pipeErr, ErrWorkspaceAmbiguous); errors.Is(got, ErrWorkspaceAmbiguous) || got != pipeErr {
		t.Fatalf("expected non-ExitError operational git failure preserved, got %v", got)
	}
	if got := gitFailure(nil, ErrWorkspaceReplaced); !errors.Is(got, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced on nil err mismatch, got %v", got)
	}
	if !isPorcelainUnmergedState("UU") || !isPorcelainUnmergedState("DD") || !isPorcelainUnmergedState("AA") ||
		!isPorcelainUnmergedState("AU") || !isPorcelainUnmergedState("UD") || !isPorcelainUnmergedState("UA") || !isPorcelainUnmergedState("DU") {
		t.Fatalf("expected all 7 porcelain unmerged states recognized")
	}
	if isPorcelainUnmergedState("M ") || isPorcelainUnmergedState("??") || isPorcelainUnmergedState("!!") {
		t.Fatalf("non-unmerged porcelain state misclassified as unmerged")
	}
}

func TestLockCandidateHeadSymrefBlocksCheckoutDuringBranchCAS(t *testing.T) {
	f := newGitFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "add", "base.txt")
	f.git(f.repo, "commit", "-m", "base")
	reqID := f.createRequest(f.project, "head lock test")
	verified, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	wantRef, ok := expectedBranchRef(verified.Binding.Branch)
	if !ok {
		t.Fatalf("invalid branch ref %q", verified.Binding.Branch)
	}
	// Create an equal-SHA sibling branch in the main repo.
	f.git(f.repo, "branch", "other-same-sha", verified.BranchRevision)
	// Hold Git 2.43-compatible verify-only HEAD lock on the linked worktree: external checkout MUST fail!
	release, err := lockCandidateHeadVerifyOnly(t.Context(), verified.Binding.WorktreePath, verified.Binding.RepoCommonDir, wantRef, verified.BranchRevision)
	if err != nil {
		t.Fatalf("lockCandidateHeadVerifyOnly: %v", err)
	}
	// #nosec G204 -- fixed local git executable in test t.TempDir().
	extCmd := exec.CommandContext(t.Context(), "git", "-C", verified.Binding.WorktreePath, "checkout", "-q", "other-same-sha")
	if out, extErr := extCmd.CombinedOutput(); extErr == nil {
		release()
		t.Fatalf("expected external checkout to fail while HEAD verify-only lock is held; out=%s", out)
	}
	release()
	// Mismatched expectedTip MUST return ErrRevisionMismatch!
	if relBadTip, err := lockCandidateHeadVerifyOnly(t.Context(), verified.Binding.WorktreePath, verified.Binding.RepoCommonDir, wantRef, strings.Repeat("1", len(verified.BranchRevision))); !errors.Is(err, ErrRevisionMismatch) {
		if relBadTip != nil {
			relBadTip()
		}
		t.Fatalf("expected ErrRevisionMismatch on stale tip, got %v", err)
	}
	// Switching HEAD to other-same-sha BEFORE locking MUST return ErrBranchMismatch!
	f.git(verified.Binding.WorktreePath, "checkout", "-q", "other-same-sha")
	if rel2, err := lockCandidateHeadVerifyOnly(t.Context(), verified.Binding.WorktreePath, verified.Binding.RepoCommonDir, wantRef, verified.BranchRevision); !errors.Is(err, ErrBranchMismatch) {
		if rel2 != nil {
			rel2()
		}
		t.Fatalf("expected ErrBranchMismatch after external switch, got %v", err)
	}
	// Detaching HEAD BEFORE locking MUST ALSO return ErrBranchMismatch!
	f.git(verified.Binding.WorktreePath, "checkout", "-q", "--detach", verified.BranchRevision)
	if rel3, err := lockCandidateHeadVerifyOnly(t.Context(), verified.Binding.WorktreePath, verified.Binding.RepoCommonDir, wantRef, verified.BranchRevision); !errors.Is(err, ErrBranchMismatch) {
		if rel3 != nil {
			rel3()
		}
		t.Fatalf("expected ErrBranchMismatch on detached HEAD, got %v", err)
	}
}

func TestVerifyTreeChangedPathsSafeRejectsLateForbiddenPath(t *testing.T) {
	f := newGitFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "add", "base.txt")
	f.git(f.repo, "commit", "-m", "base")
	baseTree := strings.TrimSpace(f.git(f.repo, "rev-parse", "HEAD^{tree}"))

	// Add a normal file -> safe.
	if err := os.WriteFile(filepath.Join(f.repo, "ok.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "add", "ok.txt")
	okTree := strings.TrimSpace(f.git(f.repo, "write-tree"))
	if err := verifyTreeChangedPathsSafe(t.Context(), f.repo, baseTree, okTree); err != nil {
		t.Fatalf("expected safe tree to pass, got %v", err)
	}

	// Stage a late-arriving forbidden .env directly into tree -> MUST fail with ErrUnsafePath!
	if err := os.WriteFile(filepath.Join(f.repo, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "add", ".env")
	badTree := strings.TrimSpace(f.git(f.repo, "write-tree"))
	if err := verifyTreeChangedPathsSafe(t.Context(), f.repo, baseTree, badTree); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("expected ErrUnsafePath for late .env in candidate tree, got %v", err)
	}
}
