package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestDeliveryUnitAssemblyRollbackAndRefLock(t *testing.T) {
	// Observable failures:
	// 1) If SQLite commit fails after Git updates refs/heads/artel/delivery/...,
	//    a dangling delivery branch ref would remain out of sync with SQLite.
	// 2) If WithLockedRefs does not lock both target_branch and delivery_branch
	//    (including packed refs), a concurrent branch update could race with delivery.
	f := newGitFixture(t)
	mainHead := f.commitFile(f.repo, "README.md", "base\n", "initial commit")

	reqID := f.createRequest(f.project, "Delivery unit worktree test")
	verifiedWS, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatalf("prepare request worktree: %v", err)
	}
	revA := f.commitFile(verifiedWS.Binding.WorktreePath, "a.txt", "change A\n", "commit A")

	groupID := uuid.NewV4().String()
	deliveryBranch, err := DeliveryUnitBranchName(groupID, "pr-1")
	if err != nil {
		t.Fatal(err)
	}
	member := DeliverySourceMember{
		RequestID:        reqID,
		Workspace:        verifiedWS.Binding,
		VerifiedRevision: revA,
		Cards:            []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: revA, Version: 4}},
	}

	// 1. Simulated SQLite commit failure must roll back the newly created delivery branch ref.
	wantErr := errors.New("simulated store failure")
	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot:    f.repo,
		TargetBranch:   "main",
		DeliveryBranch: deliveryBranch,
		Members:        []DeliverySourceMember{member},
	}, func(_ AssembleDeliveryUnitResult) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected commit error, got %v", err)
	}
	if deliveryRefExists(t, f.repo, "refs/heads/"+deliveryBranch) {
		t.Fatalf("delivery branch %s must be rolled back on commit failure", deliveryBranch)
	}

	// 2. Successful assembly publishes deliveryBranch without modifying main.
	asmRes, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot:    f.repo,
		TargetBranch:   "main",
		DeliveryBranch: deliveryBranch,
		Members:        []DeliverySourceMember{member},
	}, nil)
	if err != nil {
		t.Fatalf("assemble delivery unit: %v", err)
	}
	if asmRes.BaseRevision != mainHead || asmRes.AssembledRevision != revA {
		t.Fatalf("unexpected assembly result: %+v", asmRes)
	}
	if gotMain := f.git(f.repo, "rev-parse", "refs/heads/main"); gotMain != mainHead {
		t.Fatalf("main moved during assembly: got %s want %s", gotMain, mainHead)
	}

	// Pack all refs to ensure WithLockedRefs locks packed refs too.
	f.git(f.repo, "pack-refs", "--all")

	verifiedUnit, err := f.manager.VerifyDeliveryUnit(t.Context(), f.repo, "main", deliveryBranch, mainHead, revA, []DeliverySourceMember{member})
	if err != nil {
		t.Fatalf("verify delivery unit: %v", err)
	}

	// 3. While WithLockedRefs is held, neither main nor deliveryBranch can be updated concurrently.
	err = verifiedUnit.WithLockedRefs(t.Context(), func() error {
		if updateDeliveryRefSucceeds(t.Context(), f.repo, "refs/heads/main", revA) {
			t.Fatal("expected concurrent update-ref on main to fail while WithLockedRefs is held")
		}
		if updateDeliveryRefSucceeds(t.Context(), f.repo, "refs/heads/"+deliveryBranch, mainHead) {
			t.Fatal("expected concurrent update-ref on deliveryBranch to fail while WithLockedRefs is held")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithLockedRefs failed: %v", err)
	}

	// Both refs remain intact after verify-only transaction abort.
	if got := f.git(f.repo, "rev-parse", "refs/heads/main"); got != mainHead {
		t.Fatalf("main changed after WithLockedRefs: %s != %s", got, mainHead)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+deliveryBranch); got != revA {
		t.Fatalf("delivery branch changed after WithLockedRefs: %s != %s", got, revA)
	}
}

func TestDeliveryUnitAssemblyProtectsMainAndForeignRefs(t *testing.T) {
	// Observable failure: a symbolic delivery ref pointing to main could overwrite
	// or delete main on assembly/conflict, and a pre-existing or tampered direct
	// branch could be silently overwritten or deleted during preparation.
	f := newGitFixture(t)
	mainHead := f.commitFile(f.repo, "shared.txt", "base\n", "initial commit")

	reqA := f.createRequest(f.project, "Request A")
	wsA, err := f.manager.Prepare(t.Context(), reqA, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	revA := f.commitFile(wsA.Binding.WorktreePath, "shared.txt", "from A\n", "commit A")

	reqB := f.createRequest(f.project, "Request B")
	wsB, err := f.manager.Prepare(t.Context(), reqB, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	revB := f.commitFile(wsB.Binding.WorktreePath, "shared.txt", "from B\n", "commit B")

	// Create an unrelated foreign commit tip not owned by any delivery unit.
	f.git(f.repo, "checkout", "-q", "-b", "foreign-tmp", mainHead)
	foreignTip := f.commitFile(f.repo, "foreign.txt", "keep me\n", "foreign commit")
	f.git(f.repo, "checkout", "-q", "main")
	f.git(f.repo, "branch", "-D", "foreign-tmp")

	memberA := DeliverySourceMember{
		RequestID: reqA, Workspace: wsA.Binding, VerifiedRevision: revA,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: revA, Version: 4}},
	}
	memberB := DeliverySourceMember{
		RequestID: reqB, Workspace: wsB.Binding, VerifiedRevision: revB,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: revB, Version: 4}},
	}

	groupID := uuid.NewV4().String()
	deliveryBranch, err := DeliveryUnitBranchName(groupID, "pr-1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. First preparation must reject a pre-existing foreign direct branch without overwriting it.
	f.git(f.repo, "update-ref", "refs/heads/"+deliveryBranch, foreignTip)
	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: deliveryBranch,
		ExpectedPreviousRevision: "", Members: []DeliverySourceMember{memberA},
	}, nil)
	if !errors.Is(err, ErrBranchCollision) {
		t.Fatalf("expected ErrBranchCollision for foreign branch on first prepare, got %v", err)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+deliveryBranch); got != foreignTip {
		t.Fatalf("foreign branch tip was modified: got %s want %s", got, foreignTip)
	}
	f.git(f.repo, "update-ref", "-d", "refs/heads/"+deliveryBranch, foreignTip)

	// 2. Symbolic ref pointing to main must be rejected on both clean and conflicting assembly, leaving main intact.
	f.git(f.repo, "symbolic-ref", "refs/heads/"+deliveryBranch, "refs/heads/main")
	for _, members := range [][]DeliverySourceMember{{memberA}, {memberA, memberB}} {
		_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
			ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: deliveryBranch,
			ExpectedPreviousRevision: "", Members: members,
		}, nil)
		if !errors.Is(err, ErrBranchMismatch) {
			t.Fatalf("expected ErrBranchMismatch for symbolic delivery ref, got %v", err)
		}
		if gotMain := f.git(f.repo, "rev-parse", "refs/heads/main"); gotMain != mainHead {
			t.Fatalf("main was modified or deleted via symbolic ref: got %s want %s", gotMain, mainHead)
		}
	}
	f.git(f.repo, "symbolic-ref", "-d", "refs/heads/"+deliveryBranch)

	// 3. Re-preparation (including when main moves to a conflicting commit) must reject a tampered direct tip and preserve both main and the foreign tip.
	if _, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: deliveryBranch,
		ExpectedPreviousRevision: "", Members: []DeliverySourceMember{memberA},
	}, nil); err != nil {
		t.Fatalf("initial clean assembly: %v", err)
	}
	conflictMain := f.commitFile(f.repo, "shared.txt", "from main\n", "conflicting main commit")
	f.git(f.repo, "update-ref", "refs/heads/"+deliveryBranch, foreignTip)

	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: deliveryBranch,
		ExpectedPreviousRevision: revA, Members: []DeliverySourceMember{memberA},
	}, nil)
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("expected ErrBranchMismatch on tampered branch re-prepare, got %v", err)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+deliveryBranch); got != foreignTip {
		t.Fatalf("tampered foreign tip was overwritten or deleted: got %s want %s", got, foreignTip)
	}
	if gotMain := f.git(f.repo, "rev-parse", "refs/heads/main"); gotMain != conflictMain {
		t.Fatalf("main changed unexpectedly: got %s want %s", gotMain, conflictMain)
	}
}

func TestDeliveryUnitGitMergeDeterminismRenameDiffAndUTF8ConflictSummary(t *testing.T) {
	// Observable failures:
	// 1) bugs+impl-4: assembling a member containing a merge commit failed or produced
	//    non-deterministic SHAs without external Git author config/date.
	// 2) arch+quality-2 / adversarial-10: ListRevisionChangedFiles mixed stderr into
	//    stdout and omitted old paths on renames.
	// 3) bugs+impl-6: truncating multi-byte UTF-8 conflict paths split a rune,
	//    producing invalid UTF-8 rejected by store validation.
	f := newGitFixture(t)
	baseRev := f.commitFile(f.repo, "old_name.txt", "same content for rename detection\n", "initial commit")

	// Rename old_name.txt -> new_name.txt on a branch and verify BOTH paths are reported.
	reqRename := f.createRequest(f.project, "Rename file")
	wsRename, err := f.manager.Prepare(t.Context(), reqRename, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	f.git(wsRename.Binding.WorktreePath, "mv", "old_name.txt", "new_name.txt")
	f.git(wsRename.Binding.WorktreePath, "commit", "-q", "-m", "rename file")
	renameHead := f.git(wsRename.Binding.WorktreePath, "rev-parse", "HEAD")

	changed, err := f.manager.ListRevisionChangedFiles(t.Context(), f.repo, baseRev, renameHead)
	if err != nil {
		t.Fatalf("ListRevisionChangedFiles: %v", err)
	}
	if !slices.Contains(changed, "old_name.txt") || !slices.Contains(changed, "new_name.txt") {
		t.Fatalf("expected both old and new rename paths, got %v", changed)
	}

	// Build a member branch containing an internal merge commit and remove repo user.name/user.email.
	reqMerge := f.createRequest(f.project, "Member with merge commit")
	wsMerge, err := f.manager.Prepare(t.Context(), reqMerge, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	f.git(wsMerge.Binding.WorktreePath, "checkout", "-q", "-b", "side-tmp", baseRev)
	sideRev := f.commitFile(wsMerge.Binding.WorktreePath, "side.txt", "side work\n", "side commit")
	f.git(wsMerge.Binding.WorktreePath, "checkout", "-q", wsMerge.Binding.Branch)
	f.commitFile(wsMerge.Binding.WorktreePath, "mainline.txt", "mainline work\n", "mainline commit")
	f.git(wsMerge.Binding.WorktreePath, "merge", "-q", "--no-ff", "-m", "merge side", sideRev)
	f.git(wsMerge.Binding.WorktreePath, "branch", "-D", "side-tmp")
	mergeHead := f.git(wsMerge.Binding.WorktreePath, "rev-parse", "HEAD")

	// Unset local repo author config so git merge MUST rely purely on deterministic Artel env.
	f.git(f.repo, "config", "--unset", "user.name")
	f.git(f.repo, "config", "--unset", "user.email")

	// Advance main so assembleInStagingWorktree runs mergeMemberInStaging.
	f.commitFile(f.repo, "unrelated.txt", "moved\n", "advance main")

	member := DeliverySourceMember{
		RequestID: reqMerge, Workspace: wsMerge.Binding, VerifiedRevision: mergeHead,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: mergeHead, Version: 4}},
	}
	b1, _ := DeliveryUnitBranchName(uuid.NewV4().String(), "pr-1")
	b2, _ := DeliveryUnitBranchName(uuid.NewV4().String(), "pr-2")
	res1, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: b1, Members: []DeliverySourceMember{member},
	}, nil)
	if err != nil {
		t.Fatalf("first merge assembly without git config failed: %v", err)
	}
	res2, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: b2, Members: []DeliverySourceMember{member},
	}, nil)
	if err != nil {
		t.Fatalf("second merge assembly failed: %v", err)
	}
	if res1.AssembledRevision != res2.AssembledRevision {
		t.Fatalf("expected deterministic merge SHA without external git config, got %s != %s", res1.AssembledRevision, res2.AssembledRevision)
	}

	// Verify UTF-8-safe truncation of long multi-byte conflict summaries.
	longUTF8 := strings.Repeat("файл_конфликта_тест_", 80) + ".txt"
	summary := formatConflictSummary(reqMerge, "main", longUTF8)
	if !utf8.ValidString(summary) || len(summary) > 900 || len(summary) == 0 {
		t.Fatalf("expected valid UTF-8 summary <= 900 bytes, valid=%v len=%d", utf8.ValidString(summary), len(summary))
	}
}

func TestDeliveryUnitCheckoutCleanupPreservesUnrelatedPrunableWorktree(t *testing.T) {
	// Observable failure (adversarial-5): running global `git worktree prune`
	// during ephemeral checkout cleanup could prune an unrelated temporarily
	// missing worktree's admin entry.
	f := newGitFixture(t)
	mainHead := f.commitFile(f.repo, "README.md", "base\n", "initial commit")

	// Create an unrelated worktree and remove its directory so it is prunable.
	unrelatedDir := filepath.Join(t.TempDir(), "unrelated-wt")
	f.git(f.repo, "worktree", "add", "-q", "--detach", unrelatedDir, mainHead)
	if err := os.RemoveAll(unrelatedDir); err != nil {
		t.Fatal(err)
	}
	adminDir := filepath.Join(f.repo, ".git", "worktrees")
	beforeEntries, err := os.ReadDir(adminDir)
	if err != nil || len(beforeEntries) != 1 {
		t.Fatalf("expected 1 unrelated prunable worktree admin entry, got %v err=%v", beforeEntries, err)
	}
	unrelatedAdminName := beforeEntries[0].Name()

	reqID := f.createRequest(f.project, "Checkout cleanup isolation")
	ws, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	rev := f.commitFile(ws.Binding.WorktreePath, "a.txt", "A\n", "commit A")
	branch, _ := DeliveryUnitBranchName(uuid.NewV4().String(), "pr-1")
	member := DeliverySourceMember{
		RequestID: reqID, Workspace: ws.Binding, VerifiedRevision: rev,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: rev, Version: 4}},
	}
	if _, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: branch, Members: []DeliverySourceMember{member},
	}, nil); err != nil {
		t.Fatal(err)
	}
	verified, err := f.manager.VerifyDeliveryUnit(t.Context(), f.repo, "main", branch, mainHead, rev, []DeliverySourceMember{member})
	if err != nil {
		t.Fatal(err)
	}

	var observedWorkdir string
	if err := f.manager.WithDeliveryUnitCheckout(t.Context(), verified, func(workdir string) error {
		observedWorkdir = workdir
		return nil
	}); err != nil {
		t.Fatalf("WithDeliveryUnitCheckout: %v", err)
	}

	// Our own ephemeral checkout must be gone, while unrelated prunable admin entry stays intact.
	if _, err := os.Stat(observedWorkdir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ephemeral checkout %s removed, stat err=%v", observedWorkdir, err)
	}
	if _, err := os.Stat(filepath.Join(adminDir, unrelatedAdminName)); err != nil {
		t.Fatalf("unrelated prunable worktree admin entry %s was pruned: %v", unrelatedAdminName, err)
	}
}

func deliveryRefExists(t *testing.T, repo, ref string) bool {
	t.Helper()
	// #nosec G204 -- Fixed git command against test repository.
	cmd := exec.CommandContext(t.Context(), "git", "-C", repo, "show-ref", "--verify", "--quiet", ref)
	return cmd.Run() == nil
}

func updateDeliveryRefSucceeds(ctx context.Context, repo, ref, target string) bool {
	// #nosec G204 -- Fixed git command against test repository.
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "update-ref", ref, target)
	out, err := cmd.CombinedOutput()
	_ = strings.TrimSpace(string(out))
	return err == nil
}
