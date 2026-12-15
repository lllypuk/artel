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
	"github.com/lllypuk/artel/internal/store"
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

func TestDeliveryUnitAssemblyPreservesOtherMembersWhenAFileIsReverted(t *testing.T) {
	f := newGitFixture(t)
	f.commitFile(f.repo, "README.md", "base\n", "base")
	prepare := func(name string) DeliverySourceMember {
		t.Helper()
		id := f.createRequest(f.project, name)
		ws, err := f.manager.Prepare(t.Context(), id, f.repo)
		if err != nil {
			t.Fatal(err)
		}
		return DeliverySourceMember{RequestID: id, Workspace: ws.Binding}
	}
	a, b := prepare("A"), prepare("B")
	a.VerifiedRevision = f.commitFile(a.Workspace.WorktreePath, "shared.txt", "shared\n", "keep shared file")

	// B's accepted change is only b.txt. Its intermediate shared.txt is identical
	// to A's, so replaying the deletion can silently discard A's work.
	dir := b.Workspace.WorktreePath
	mustWriteFixture(t, filepath.Join(dir, "shared.txt"), "shared\n")
	f.git(dir, "add", "shared.txt")
	f.commitFile(dir, "b.txt", "B\n", "add both files")
	f.git(dir, "rm", "shared.txt")
	f.git(dir, "commit", "-qm", "drop temporary file")
	b.VerifiedRevision = f.git(dir, "rev-parse", "HEAD")
	members := []DeliverySourceMember{a, b}
	for i := range members {
		members[i].Cards = []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: members[i].VerifiedRevision, Version: 4}}
	}
	branch, err := DeliveryUnitBranchName(uuid.NewV4().String(), "pr-1")
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, TargetBranch: "main", DeliveryBranch: branch, Members: members,
	}, nil)
	if err != nil || res.Outcome != domain.DeliveryUnitAssemblyOutcomeAssembled {
		t.Fatalf("assemble disjoint changes: %+v, %v", res, err)
	}
	if got := f.git(f.repo, "diff", "--name-status", "main", branch); got != "A\tb.txt\nA\tshared.txt" {
		t.Fatalf("expected both accepted additions, got %q", got)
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

func openCheckedOutOwnerWorktree(t *testing.T, f *gitFixture, branch string) (string, string, func()) {
	t.Helper()
	ownerDir := filepath.Join(t.TempDir(), "owner-checkout")
	f.git(f.repo, "worktree", "add", "-q", ownerDir, branch)
	head := f.git(ownerDir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(ownerDir, "staged.txt"), []byte("owner staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(ownerDir, "add", "--", "staged.txt")
	if err := os.WriteFile(filepath.Join(ownerDir, "dirty.txt"), []byte("owner unstaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	detach := func() {
		f.git(f.repo, "worktree", "remove", "--force", ownerDir)
	}
	return ownerDir, head, detach
}

func assertOwnerCheckoutIntact(t *testing.T, f *gitFixture, ownerDir, branch, wantHead string) {
	t.Helper()
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+branch); got != wantHead {
		t.Fatalf("checked-out branch %s mutated: got %s want %s", branch, got, wantHead)
	}
	if got := f.git(ownerDir, "rev-parse", "HEAD"); got != wantHead {
		t.Fatalf("owner worktree HEAD mutated: got %s want %s", got, wantHead)
	}
	status := f.git(ownerDir, "status", "--porcelain")
	if !strings.Contains(status, "A  staged.txt") || !strings.Contains(status, "?? dirty.txt") {
		t.Fatalf("owner worktree staged/unstaged state corrupted: status=%q", status)
	}
	// #nosec G304 -- Temporary test worktree path created by t.TempDir().
	raw, err := os.ReadFile(filepath.Join(ownerDir, "dirty.txt"))
	if err != nil || string(raw) != "owner unstaged\n" {
		t.Fatalf("owner unstaged file altered: content=%q err=%v", string(raw), err)
	}
}

func TestDeliveryUnitCheckedOutBranchBlockedAtPublishRollbackAndDelete(t *testing.T) {
	// Observable failure (adversarial-1): validateAssemblyInputs only checked
	// checkDeliveryBranchAvailable before staging assembly. If the owner opened
	// an existing delivery branch in another worktree while assembly ran (without
	// changing its SHA), publishBranchRefAtomic moved refs/heads/<branch> anyway,
	// shifting the owner's HEAD under their staged index and files.
	// Coverage gap: prior tests only checked worktree checkout before recovery or
	// before validateAssemblyInputs, never between validateAssemblyInputs and
	// publishBranchRefAtomic / rollbackBranchRef / deleteBranchRefIfMatch.
	verifyCheckedOutBetweenPrecheckAndPublish(t)
	verifyCheckedOutBlocksCommitRollbackAndConflictDelete(t)
}

func verifyCheckedOutBetweenPrecheckAndPublish(t *testing.T) {
	t.Helper()
	f := newGitFixture(t)
	f.commitFile(f.repo, "shared.txt", "base\n", "initial commit")
	reqID := f.createRequest(f.project, "Replace checked-out branch")
	ws, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	rev := f.commitFile(ws.Binding.WorktreePath, "feature.txt", "A\n", "commit A")
	branch, _ := DeliveryUnitBranchName(uuid.NewV4().String(), "pr-1")
	member := DeliverySourceMember{
		RequestID: reqID, Workspace: ws.Binding, VerifiedRevision: rev,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: rev, Version: 4}},
	}

	// Initial assembly publishes branch at oldHead.
	res1, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, Members: []DeliverySourceMember{member},
	}, nil)
	if err != nil {
		t.Fatalf("initial assembly: %v", err)
	}
	oldHead := res1.AssembledRevision
	f.commitFile(f.repo, "unrelated.txt", "main moved\n", "advance main")

	// 1. Owner opens branch in a linked worktree AFTER validateAssemblyInputs
	// (deterministically inside SavePublishIntent) without changing oldHead.
	var (
		ownerDir     string
		ownerHead    string
		detachOwner  func()
		savedIntent  bool
		clearedCount int
	)
	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, ExpectedPreviousRevision: oldHead,
		Members: []DeliverySourceMember{member},
		SavePublishIntent: func(prevRev, targetRev string) error {
			savedIntent = prevRev == oldHead && targetRev != "" && targetRev != oldHead
			ownerDir, ownerHead, detachOwner = openCheckedOutOwnerWorktree(t, f, branch)
			return nil
		},
		ClearPublishIntent: func(prevRev, targetRev string) error {
			if prevRev == oldHead && targetRev != "" {
				clearedCount++
			}
			return nil
		},
	}, nil)
	if !errors.Is(err, ErrBranchCollision) {
		t.Fatalf("expected ErrBranchCollision when branch is checked out before publishBranchRefAtomic, got %v", err)
	}
	if !savedIntent || clearedCount != 1 {
		t.Fatalf("expected unapplied publish intent saved and cleanly cleared (saved=%v cleared=%d)", savedIntent, clearedCount)
	}
	assertOwnerCheckoutIntact(t, f, ownerDir, branch, ownerHead)

	// 2. Prove maybeClearUnappliedPublishIntent does NOT clear when branch moved away from oldHead.
	notClearedCount := 0
	foreignRev := f.commitFile(f.repo, "other.txt", "other\n", "other commit on main")
	f.git(ownerDir, "commit", "-q", "-m", "owner local commit on checked-out branch")
	ownerMovedHead := f.git(ownerDir, "rev-parse", "HEAD")
	f.manager.maybeClearUnappliedPublishIntent(AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, DeliveryBranch: branch,
		ClearPublishIntent: func(_, _ string) error {
			notClearedCount++
			return nil
		},
	}, "sha1", oldHead, true, foreignRev)
	if notClearedCount != 0 {
		t.Fatalf("maybeClearUnappliedPublishIntent must not clear when live tip (%s) != oldHead (%s)", ownerMovedHead, oldHead)
	}
	f.git(ownerDir, "reset", "--hard", oldHead)

	// 3. After owner releases the branch, re-assembly succeeds cleanly.
	detachOwner()
	res2, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, ExpectedPreviousRevision: oldHead,
		Members: []DeliverySourceMember{member},
	}, nil)
	if err != nil || res2.AssembledRevision == oldHead {
		t.Fatalf("expected replacement assembly to succeed after owner detaches worktree, got %+v err=%v", res2, err)
	}
}

func verifyCheckedOutBlocksCommitRollbackAndConflictDelete(t *testing.T) {
	t.Helper()
	f := newGitFixture(t)
	f.commitFile(f.repo, "shared.txt", "base\n", "initial commit")
	reqID := f.createRequest(f.project, "Rollback and conflict delete checked-out branch")
	ws, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	rev := f.commitFile(ws.Binding.WorktreePath, "shared.txt", "from request\n", "commit request")
	groupID := uuid.NewV4().String()
	unitID := uuid.NewV4().String()
	branch, _ := DeliveryUnitBranchName(groupID, "pr-1")
	member := DeliverySourceMember{
		RequestID: reqID, Workspace: ws.Binding, VerifiedRevision: rev,
		Cards: []domain.VerifiedCard{{CardID: uuid.NewV4().String(), Revision: rev, Version: 4}},
	}
	res1, err := f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, Members: []DeliverySourceMember{member},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldHead := res1.AssembledRevision
	f.commitFile(f.repo, "unrelated.txt", "clean advance\n", "clean advance")

	// 1. Adjacent rollback path: publish succeeds, SQLite fails/crashes leaving a
	// pending publish intent, owner opens branch in a linked worktree before
	// rollback runs -> rollbackBranchRefErr & ReconcileDeliveryUnitRefIntentVerified
	// refuse to move the checked-out branch, then succeed cleanly after detach.
	var newTargetRev string
	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, ExpectedPreviousRevision: oldHead,
		Members: []DeliverySourceMember{member},
		SavePublishIntent: func(_, targetRev string) error {
			newTargetRev = targetRev
			return nil
		},
	}, nil)
	if err != nil || newTargetRev == "" || newTargetRev == oldHead {
		t.Fatalf("publish replacement for rollback test failed: target=%s err=%v", newTargetRev, err)
	}
	ownerDir, ownerHead, detachOwner := openCheckedOutOwnerWorktree(t, f, branch)
	if rbErr := rollbackBranchRefErr(t.Context(), f.repo, branch, newTargetRev, oldHead, true); !errors.Is(rbErr, ErrBranchCollision) {
		t.Fatalf("expected ErrBranchCollision from rollbackBranchRefErr while branch is checked out, got %v", rbErr)
	}
	assertOwnerCheckoutIntact(t, f, ownerDir, branch, ownerHead)
	if recErr := f.manager.ReconcileDeliveryUnitRefIntentVerified(t.Context(), f.repo, ws.Binding.RepoCommonDir, []DeliverySourceMember{member}, store.DeliveryUnitRefIntent{
		UnitID: unitID, GroupID: groupID, DeliveryBranch: branch,
		Operation: store.DeliveryUnitRefIntentPublish, PreviousRevision: oldHead, TargetRevision: newTargetRev,
	}); !errors.Is(recErr, ErrBranchCollision) {
		t.Fatalf("expected ErrBranchCollision from publish intent reconcile while branch is checked out, got %v", recErr)
	}
	assertOwnerCheckoutIntact(t, f, ownerDir, branch, ownerHead)
	detachOwner()
	if err := f.manager.ReconcileDeliveryUnitRefIntentVerified(t.Context(), f.repo, ws.Binding.RepoCommonDir, []DeliverySourceMember{member}, store.DeliveryUnitRefIntent{
		UnitID: unitID, GroupID: groupID, DeliveryBranch: branch,
		Operation: store.DeliveryUnitRefIntentPublish, PreviousRevision: oldHead, TargetRevision: newTargetRev,
	}); err != nil {
		t.Fatalf("expected publish intent rollback to succeed after detach: %v", err)
	}
	if got := f.git(f.repo, "rev-parse", "refs/heads/"+branch); got != oldHead {
		t.Fatalf("expected branch rolled back to oldHead=%s, got %s", oldHead, got)
	}

	// 2. Adjacent conflict-deletion path: owner opens branch inside conflict commit before deleteBranchRefIfMatch.
	f.commitFile(f.repo, "shared.txt", "conflicting main\n", "conflict on main")
	clearedDel := 0
	_, err = f.manager.AssembleDeliveryUnit(t.Context(), AssembleDeliveryUnitInput{
		ProjectRoot: f.repo, ExpectedRepoCommonDir: ws.Binding.RepoCommonDir,
		TargetBranch: "main", DeliveryBranch: branch, ExpectedPreviousRevision: oldHead,
		Members: []DeliverySourceMember{member},
		ClearDeleteIntent: func(_ string) error {
			clearedDel++
			return nil
		},
	}, func(res AssembleDeliveryUnitResult) error {
		if res.Outcome != domain.DeliveryUnitAssemblyOutcomeConflict {
			t.Fatalf("expected conflict outcome, got %+v", res)
		}
		ownerDir, ownerHead, detachOwner = openCheckedOutOwnerWorktree(t, f, branch)
		return nil
	})
	if !errors.Is(err, ErrBranchCollision) || clearedDel != 0 {
		t.Fatalf("expected ErrBranchCollision on checked-out conflict delete with delete intent retained, err=%v cleared=%d", err, clearedDel)
	}
	assertOwnerCheckoutIntact(t, f, ownerDir, branch, ownerHead)
	detachOwner()
	if err := f.manager.ReconcileDeliveryUnitRefIntentVerified(t.Context(), f.repo, ws.Binding.RepoCommonDir, []DeliverySourceMember{member}, store.DeliveryUnitRefIntent{
		UnitID: unitID, GroupID: groupID, DeliveryBranch: branch,
		Operation: store.DeliveryUnitRefIntentDelete, PreviousRevision: oldHead,
	}); err != nil {
		t.Fatalf("expected delete intent reconciliation to succeed after detach: %v", err)
	}
	if deliveryRefExists(t, f.repo, "refs/heads/"+branch) {
		t.Fatalf("expected stale branch %s deleted after detach", branch)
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
