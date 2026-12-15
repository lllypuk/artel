package worktree

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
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
