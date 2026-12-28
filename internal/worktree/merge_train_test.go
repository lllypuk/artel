package worktree

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runMTGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Test helper invokes git with fixed test arguments.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel@example.test",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel@example.test",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestInspectMergeTrainRepoIdentitySharesQueueAcrossTwoClones(t *testing.T) {
	// Observable failure: two separate clones of the same upstream repository
	// must map to the exact same QueueKey, while an unrelated repository must not.
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	runMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)

	clone1 := filepath.Join(tmp, "clone1")
	clone2 := filepath.Join(tmp, "clone2")
	other := filepath.Join(tmp, "other")
	runMTGit(t, tmp, "clone", bare, clone1)
	if err := os.WriteFile(filepath.Join(clone1, "a.txt"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone1, "add", "a.txt")
	runMTGit(t, clone1, "commit", "-m", "init")
	runMTGit(t, clone1, "push", "-u", "origin", "main")
	// Use a file:// origin URL in clone2 to prove equivalent local path and file:// spellings share one QueueKey.
	runMTGit(t, tmp, "clone", "file://"+bare, clone2)

	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, other, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(other, "b.txt"), []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, other, "add", "b.txt")
	runMTGit(t, other, "commit", "-m", "other")

	id1, err := InspectMergeTrainRepoIdentity(t.Context(), clone1)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := InspectMergeTrainRepoIdentity(t.Context(), clone2)
	if err != nil {
		t.Fatal(err)
	}
	idOther, err := InspectMergeTrainRepoIdentity(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if id1.QueueKey != id2.QueueKey {
		t.Fatalf("expected identical QueueKey for two clones, got %s vs %s", id1.QueueKey, id2.QueueKey)
	}
	if id1.QueueKey == idOther.QueueKey {
		t.Fatalf("expected distinct QueueKey for unrelated repo, both %s", id1.QueueKey)
	}

	// Clones pointing at the same upstream repo via HTTPS, SSH, SCP, or git://
	// must share one canonical QueueKey regardless of transport scheme.
	runMTGit(t, clone1, "remote", "set-url", "origin", "https://user:token@Git.Example:443/team/repo.git/")
	runMTGit(t, clone2, "remote", "set-url", "origin", "git@git.example:team/repo.git")
	runMTGit(t, other, "remote", "add", "origin", "ssh://git@git.example:22/team/repo")
	httpsID, err := InspectMergeTrainRepoIdentity(t.Context(), clone1)
	if err != nil {
		t.Fatal(err)
	}
	scpID, err := InspectMergeTrainRepoIdentity(t.Context(), clone2)
	if err != nil {
		t.Fatal(err)
	}
	sshID, err := InspectMergeTrainRepoIdentity(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if httpsID.QueueKey != scpID.QueueKey || httpsID.QueueKey != sshID.QueueKey {
		t.Fatalf("expected identical QueueKey across https/scp/ssh origins, got %s vs %s vs %s", httpsID.QueueKey, scpID.QueueKey, sshID.QueueKey)
	}
	runMTGit(t, other, "remote", "set-url", "origin", "https://git.example/team/other-repo.git")
	diffID, err := InspectMergeTrainRepoIdentity(t.Context(), other)
	if err != nil {
		t.Fatal(err)
	}
	if diffID.QueueKey == httpsID.QueueKey {
		t.Fatalf("expected distinct QueueKey for different repo path, both %s", diffID.QueueKey)
	}
}

func TestAssembleMergeTrainCandidateOnMovedRemoteBasePreservesOwnerCheckout(t *testing.T) {
	// Observable failure: assembling a merge train candidate onto a newer remote
	// main must produce a verified commit descending from remote main without
	// touching the owner's local main ref or dirty uncommitted files.
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	runMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)

	clone1 := filepath.Join(tmp, "clone1")
	clone2 := filepath.Join(tmp, "clone2")
	runMTGit(t, tmp, "clone", bare, clone1)
	if err := os.WriteFile(filepath.Join(clone1, "base.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone1, "add", "base.txt")
	runMTGit(t, clone1, "commit", "-m", "base")
	baseA := runMTGit(t, clone1, "rev-parse", "HEAD")
	runMTGit(t, clone1, "push", "-u", "origin", "main")
	// Use a file:// origin URL in clone2 to prove equivalent local path and file:// spellings share one QueueKey.
	runMTGit(t, tmp, "clone", "file://"+bare, clone2)

	// Prepare a request worktree in clone1 from baseA using a minimal binding store.
	dataDir := filepath.Join(tmp, "artel-data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	projID := uuid.NewV4().String()
	_, err = st.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: projID}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		snap.Projects = append(snap.Projects, domain.Project{ID: projID, Name: "p", RootPath: clone1, Version: 1})
		return store.Result{Status: 201, Body: []byte(`{}`)}, &store.Event{Action: "project_create", ProjectID: projID, Timestamp: "2026-12-27T00:00:00Z"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reqRes, err := st.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{ProjectID: projID, Goal: "feat"})
	if err != nil {
		t.Fatal(err)
	}
	reqID := extractJSONID(t, reqRes.Body)
	mgr := Manager{Store: st, DataDir: dataDir}
	prepared, err := mgr.Prepare(t.Context(), reqID, clone1)
	if err != nil {
		t.Fatalf("prepare worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(prepared.Binding.WorktreePath, "feature.txt"), []byte("feat\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, prepared.Binding.WorktreePath, "add", "feature.txt")
	runMTGit(t, prepared.Binding.WorktreePath, "commit", "-m", "feature")
	reqRev := runMTGit(t, prepared.Binding.WorktreePath, "rev-parse", "HEAD")

	// Owner leaves dirty uncommitted edits in clone1 while clone2 pushes a new commit to origin/main.
	if err := os.WriteFile(filepath.Join(clone1, "owner-dirty.txt"), []byte("wip\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone2, "other.txt"), []byte("from other author\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone2, "add", "other.txt")
	runMTGit(t, clone2, "commit", "-m", "other author")
	baseB := runMTGit(t, clone2, "rev-parse", "HEAD")
	runMTGit(t, clone2, "push", "origin", "main")

	fetchedBase, err := mgr.FetchRemoteBranchIntoObjectDB(t.Context(), clone1, prepared.Binding.RepoCommonDir, "origin", "main")
	if err != nil || fetchedBase != baseB {
		t.Fatalf("fetch remote base=%q want %q err=%v", fetchedBase, baseB, err)
	}

	itemID := uuid.NewV4().String()
	delBranch := domain.MergeTrainBranchName(itemID)
	member := DeliverySourceMember{
		RequestID:        reqID,
		VerifiedRevision: reqRev,
		Workspace:        prepared.Binding,
		Cards:            []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Version: 1, Revision: reqRev}},
	}
	asm, err := mgr.AssembleMergeTrainCandidate(t.Context(), AssembleMergeTrainCandidateInput{
		ProjectRoot:           clone1,
		ExpectedRepoCommonDir: prepared.Binding.RepoCommonDir,
		TargetBranch:          "main",
		DeliveryBranch:        delBranch,
		ExplicitBaseRevision:  baseB,
		Member:                member,
	}, nil)
	if err != nil {
		t.Fatalf("assemble candidate: %v", err)
	}
	if asm.Outcome != domain.DeliveryUnitAssemblyOutcomeAssembled || asm.BaseRevision != baseB {
		t.Fatalf("unexpected assembly result: %+v", asm)
	}
	verified, err := mgr.VerifyMergeTrainCandidate(t.Context(), clone1, prepared.Binding.RepoCommonDir, "main", delBranch, baseB, asm.AssembledRevision, member, false)
	if err != nil || verified.AssembledRevision != asm.AssembledRevision {
		t.Fatalf("verify candidate: %+v err=%v", verified, err)
	}
	if gotLocalMain := runMTGit(t, clone1, "rev-parse", "refs/heads/main"); gotLocalMain != baseA {
		t.Fatalf("owner local main moved to %s, want untouched %s", gotLocalMain, baseA)
	}
	// #nosec G304 -- Path is inside t.TempDir().
	if data, err := os.ReadFile(filepath.Join(clone1, "owner-dirty.txt")); err != nil || string(data) != "wip\n" {
		t.Fatalf("owner dirty file altered: %q err=%v", string(data), err)
	}
}

func extractJSONID(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	id, _ := m["id"].(string)
	if id == "" {
		t.Fatalf("missing id in %s", string(body))
	}
	return id
}

func TestResolveMergeTrainPredecessorBaseUsesGitAncestry(t *testing.T) {
	// Observable failure (adversarial-4): when predecessor A's merge is observed
	// after B even though B sits on top of A in Git, selecting by Git ancestry
	// must pick B (which contains both A and B), and diverged predecessors with
	// no containing commit must fail closed with ErrAncestryViolation.
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "add", "a.txt")
	runMTGit(t, repo, "commit", "-m", "commit A")
	revA := runMTGit(t, repo, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "add", "b.txt")
	runMTGit(t, repo, "commit", "-m", "commit B on A")
	revB := runMTGit(t, repo, "rev-parse", "HEAD")

	got, err := resolveMergeTrainPredecessorBase(t.Context(), repo, "sha1", "main", []string{revB, revA})
	if err != nil || got != revB {
		t.Fatalf("expected descendant revB=%s regardless of slice order, got %q err=%v", revB, got, err)
	}
	got2, err := resolveMergeTrainPredecessorBase(t.Context(), repo, "sha1", "main", []string{revA, revB})
	if err != nil || got2 != revB {
		t.Fatalf("expected descendant revB=%s for [A,B], got %q err=%v", revB, got2, err)
	}

	// Diverged branch commit D is not an ancestor of B and B is not an ancestor of D.
	runMTGit(t, repo, "checkout", "-b", "side", revA)
	if err := os.WriteFile(filepath.Join(repo, "d.txt"), []byte("D\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "add", "d.txt")
	runMTGit(t, repo, "commit", "-m", "diverged D")
	revD := runMTGit(t, repo, "rev-parse", "HEAD")
	runMTGit(t, repo, "checkout", "main")
	if _, err := resolveMergeTrainPredecessorBase(t.Context(), repo, "sha1", "main", []string{revB, revD}); !errors.Is(err, ErrAncestryViolation) {
		t.Fatalf("expected ErrAncestryViolation for diverged predecessors, got %v", err)
	}
}

func TestResolveMergeTrainPredecessorBaseFetchesTargetBranchInSingleBranchClone(t *testing.T) {
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	cloneMain := filepath.Join(tmp, "clone-main")
	cloneDev := filepath.Join(tmp, "clone-dev")

	runMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)
	runMTGit(t, tmp, "clone", bare, cloneMain)
	if err := os.WriteFile(filepath.Join(cloneMain, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, cloneMain, "add", "base.txt")
	runMTGit(t, cloneMain, "commit", "-m", "init")
	runMTGit(t, cloneMain, "push", "-u", "origin", "main")
	runMTGit(t, cloneMain, "checkout", "-b", "develop")
	runMTGit(t, cloneMain, "push", "-u", "origin", "develop")
	runMTGit(t, cloneMain, "checkout", "main")

	// Single-branch clone tracks only develop; default `git fetch origin` will NOT fetch main.
	runMTGit(t, tmp, "clone", "--single-branch", "--branch", "develop", bare, cloneDev)

	// Push new merged predecessor commit to main from cloneMain.
	if err := os.WriteFile(filepath.Join(cloneMain, "task-a.txt"), []byte("task a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, cloneMain, "add", "task-a.txt")
	runMTGit(t, cloneMain, "commit", "-m", "merge task A")
	revA := runMTGit(t, cloneMain, "rev-parse", "HEAD")
	runMTGit(t, cloneMain, "push", "origin", "main")

	got, err := resolveMergeTrainPredecessorBase(t.Context(), cloneDev, "sha1", "main", []string{revA})
	if err != nil || got != revA {
		t.Fatalf("expected target-branch fetch in single-branch clone to resolve %s, got %q err=%v", revA, got, err)
	}
}

func TestInspectMergeTrainRepoIdentityPropagatesOriginLookupError(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "init", "--initial-branch=main")

	// Without origin remote, common-dir fallback succeeds cleanly.
	idNoOrigin, err := InspectMergeTrainRepoIdentity(t.Context(), repo)
	if err != nil {
		t.Fatalf("expected common-dir fallback without origin, got %v", err)
	}
	if idNoOrigin.QueueKey == "" {
		t.Fatal("expected non-empty queue key")
	}

	// Cancelled context must fail rather than falling back to common-dir.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := InspectMergeTrainRepoIdentity(canceledCtx, repo); err == nil {
		t.Fatal("expected error on canceled context")
	}

	// Simulate a subprocess timeout on `git remote get-url origin` AFTER
	// InspectRepoIdentity succeeds: must propagate error, NOT substitute common-dir.
	origRun := originLookupGitRun
	t.Cleanup(func() { originLookupGitRun = origRun })
	originLookupGitRun = func(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) ([]byte, int, error) {
		return nil, -1, context.DeadlineExceeded
	}
	if _, err := InspectMergeTrainRepoIdentity(t.Context(), repo); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on origin lookup timeout instead of common-dir fallback, got %v", err)
	}
}

func TestFetchObjectOnlyDoesNotApplyConfiguredLocalRefmap(t *testing.T) {
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	clone1 := filepath.Join(tmp, "clone1")
	clone2 := filepath.Join(tmp, "clone2")

	runMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)
	runMTGit(t, tmp, "clone", bare, clone1)
	if err := os.WriteFile(filepath.Join(clone1, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone1, "add", "a.txt")
	runMTGit(t, clone1, "commit", "-m", "base")
	baseA := runMTGit(t, clone1, "rev-parse", "HEAD")
	runMTGit(t, clone1, "push", "-u", "origin", "main")
	runMTGit(t, clone1, "checkout", "-b", "topic")

	// Configure a hazardous local refspec mapping origin main -> local refs/heads/main.
	runMTGit(t, clone1, "config", "--replace-all", "remote.origin.fetch", "+refs/heads/main:refs/heads/main")

	// Push commit B to origin/main from clone2.
	runMTGit(t, tmp, "clone", bare, clone2)
	if err := os.WriteFile(filepath.Join(clone2, "b.txt"), []byte("b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone2, "add", "b.txt")
	runMTGit(t, clone2, "commit", "-m", "advance main")
	baseB := runMTGit(t, clone2, "rev-parse", "HEAD")
	runMTGit(t, clone2, "push", "origin", "main")

	// Both FetchRemoteBranchIntoObjectDB and predecessor resolution must fetch baseB
	// WITHOUT moving clone1's local refs/heads/main off baseA.
	id, err := InspectMergeTrainRepoIdentity(t.Context(), clone1)
	if err != nil {
		t.Fatalf("inspect repo: %v", err)
	}
	mgr := Manager{DataDir: tmp}
	fetched, err := mgr.FetchRemoteBranchIntoObjectDB(t.Context(), clone1, id.CommonDir, "origin", "main")
	if err != nil || fetched != baseB {
		t.Fatalf("FetchRemoteBranchIntoObjectDB got %q want %q err=%v", fetched, baseB, err)
	}
	if localMain := runMTGit(t, clone1, "rev-parse", "refs/heads/main"); localMain != baseA {
		t.Fatalf("FetchRemoteBranchIntoObjectDB moved local refs/heads/main to %s, want %s", localMain, baseA)
	}

	// Push commit C and test predecessor fallback fetch (empty targetBranch) too.
	if err := os.WriteFile(filepath.Join(clone2, "c.txt"), []byte("c\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, clone2, "add", "c.txt")
	runMTGit(t, clone2, "commit", "-m", "advance main C")
	baseC := runMTGit(t, clone2, "rev-parse", "HEAD")
	runMTGit(t, clone2, "push", "origin", "main")

	gotC, err := resolveMergeTrainPredecessorBase(t.Context(), clone1, "sha1", "", []string{baseC})
	if err != nil || gotC != baseC {
		t.Fatalf("resolveMergeTrainPredecessorBase got %q want %q err=%v", gotC, baseC, err)
	}
	if localMain := runMTGit(t, clone1, "rev-parse", "refs/heads/main"); localMain != baseA {
		t.Fatalf("predecessor fetch moved local refs/heads/main to %s, want %s", localMain, baseA)
	}
}

func mustCanonicalOrigin(t *testing.T, projectRoot, raw string) string {
	t.Helper()
	got, err := canonicalOriginIdentity(t.Context(), projectRoot, raw)
	if err != nil {
		t.Fatalf("canonicalOriginIdentity(%q): %v", raw, err)
	}
	return got
}

func TestCanonicalOriginURLNormalizesLeadingZeroPortsAndIPv6(t *testing.T) {
	base := mustCanonicalOrigin(t, "", "https://git.example/team/repo.git")
	for _, variant := range []string{
		"https://git.example:0443/team/repo.git",
		"https://GIT.EXAMPLE:443/team/repo",
		"ssh://git@git.example:0022/team/repo.git",
		"git+ssh://git@git.example:0022/team/repo.git",
		"ssh+git://git@git.example/team/repo.git",
		"http://git.example:0080/team/repo.git",
	} {
		if got := mustCanonicalOrigin(t, "", variant); got != base {
			t.Fatalf("expected %q to normalize to %q, got %q", variant, base, got)
		}
	}
	ipv6Base := mustCanonicalOrigin(t, "", "https://[2001:db8::1]/team/repo.git")
	for _, variant := range []string{
		"https://[2001:0DB8:0:0:0:0:0:1]:0443/team/repo.git",
		"git@[2001:0DB8:0:0:0:0:0:1]:team/repo.git",
	} {
		if got := mustCanonicalOrigin(t, "", variant); got != ipv6Base {
			t.Fatalf("expected IPv6 origin %q to normalize to %q, got %q", variant, ipv6Base, got)
		}
	}
}

func TestCanonicalLocalOriginCoversLoopbackHomeSuffixlessBareAndErrors(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	repo := filepath.Join(tmp, "repo")
	wt := filepath.Join(tmp, "wt")
	bare := filepath.Join(tmp, "origin.git")
	runMTGit(t, tmp, "init", "--initial-branch=main", repo)
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMTGit(t, repo, "add", "f.txt")
	runMTGit(t, repo, "commit", "-m", "init")
	runMTGit(t, repo, "worktree", "add", "-b", "wt-branch", wt)
	runMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)

	rootID := mustCanonicalOrigin(t, "", repo)
	for _, localVariant := range []string{
		filepath.Join(repo, ".git"),
		"file://" + repo,
		"file://" + filepath.Join(repo, ".git"),
		"file://127.0.0.1" + repo,
		"file://[::1]" + filepath.Join(repo, ".git"),
		"~/repo",
		wt,
		filepath.Join(wt, ".git"),
	} {
		if got := mustCanonicalOrigin(t, "/unrelated/root", localVariant); got != rootID {
			t.Fatalf("expected local Git origin %q to match %q, got %q", localVariant, rootID, got)
		}
	}

	// Suffixless bare path (origin) must resolve to origin.git even when origin does not exist.
	bareID := mustCanonicalOrigin(t, "", bare)
	for _, bareVariant := range []string{
		filepath.Join(tmp, "origin"),
		"file://" + filepath.Join(tmp, "origin"),
		"file://127.0.0.1" + filepath.Join(tmp, "origin"),
		"~/origin",
	} {
		if got := mustCanonicalOrigin(t, "", bareVariant); got != bareID {
			t.Fatalf("expected suffixless bare origin %q to match %q, got %q", bareVariant, bareID, got)
		}
	}

	// Subprocess timeout (code < 0) during local common-dir lookup must propagate, not fall back.
	origRun := originLookupGitRun
	t.Cleanup(func() { originLookupGitRun = origRun })
	originLookupGitRun = func(ctx context.Context, timeout time.Duration, dir string, readOnly bool, args ...string) ([]byte, int, error) {
		return nil, -1, context.DeadlineExceeded
	}
	if _, err := canonicalOriginIdentity(t.Context(), "", repo); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded from local common-dir lookup, got %v", err)
	}
}
