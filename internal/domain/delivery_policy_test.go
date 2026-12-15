package domain

import (
	"slices"
	"strings"
	"testing"
)

func boolPtr(v bool) *bool { return &v }

func TestDeliveryPermissionsDefaultAndNarrowing(t *testing.T) {
	// Default project policy is strictly local-only across all four actions.
	var localOnly DeliveryPermissions
	if !localOnly.IsLocalOnly() {
		t.Fatal("zero-value permissions must be local-only")
	}
	for _, action := range AllDeliveryActions() {
		if localOnly.Allows(action) {
			t.Fatalf("local-only policy unexpectedly allows %s", action)
		}
	}

	// Independent permissions do not implicitly grant sibling actions.
	proj := DeliveryPermissions{
		PublishBranch:     true,
		CreatePullRequest: true,
		MergeTargetBranch: false,
		Release:           false,
	}
	if !proj.Allows(DeliveryActionPublishBranch) || !proj.Allows(DeliveryActionCreatePullRequest) ||
		proj.Allows(DeliveryActionMergeTargetBranch) || proj.Allows(DeliveryActionRelease) {
		t.Fatalf("unexpected project permissions: %+v", proj)
	}

	// Request trying to widen beyond current project policy is detected.
	widening := RequestDeliveryLimit{
		PublishBranch:     boolPtr(true),
		MergeTargetBranch: boolPtr(true),
		Release:           boolPtr(true),
	}
	exceeded := widening.ExceedsProject(proj)
	if !slices.Equal(exceeded, []DeliveryAction{DeliveryActionMergeTargetBranch, DeliveryActionRelease}) {
		t.Fatalf("expected merge_target_branch and release exceeded, got %v", exceeded)
	}

	// Request narrowing disables create_pull_request while keeping publish_branch.
	narrowed := RequestDeliveryLimit{
		PublishBranch:     boolPtr(true),
		CreatePullRequest: boolPtr(false),
	}
	if len(narrowed.ExceedsProject(proj)) != 0 {
		t.Fatalf("narrowed limit should not exceed project: %v", narrowed.ExceedsProject(proj))
	}
	eff, clamped := narrowed.Apply(proj)
	if !eff.PublishBranch || eff.CreatePullRequest || eff.MergeTargetBranch || eff.Release {
		t.Fatalf("unexpected effective permissions: %+v", eff)
	}
	if len(clamped) != 0 {
		t.Fatalf("unexpected clamped actions: %v", clamped)
	}

	// Stale request permission (PublishBranch=true) is immediately clamped when
	// the owner revokes publish_branch on the project.
	revokedProj := DeliveryPermissions{CreatePullRequest: true}
	effAfterRevoke, clampedAfterRevoke := narrowed.Apply(revokedProj)
	if !effAfterRevoke.IsLocalOnly() {
		t.Fatalf("revoked project + narrowed request must leave local-only, got %+v", effAfterRevoke)
	}
	if !slices.Equal(clampedAfterRevoke, []DeliveryAction{DeliveryActionPublishBranch}) {
		t.Fatalf("expected publish_branch clamped after project revocation, got %v", clampedAfterRevoke)
	}
}

func TestBuildRevisionDeliveryRecoveryGuideDistinguishesInProgressAndUnknown(t *testing.T) {
	inProg := BuildRevisionDeliveryRecoveryGuide(RevisionDelivery{
		ID:               "11111111-1111-4111-8111-111111111111",
		RequestID:        "22222222-2222-4222-8222-222222222222",
		Action:           DeliveryActionPublishBranch,
		VerifiedRevision: strings.Repeat("a", 40),
		Branch:           "artel/request/22222222-2222-4222-8222-222222222222",
		State:            RevisionDeliveryStateInProgress,
	})
	if inProg == nil || inProg.State != RevisionDeliveryStateInProgress {
		t.Fatalf("expected in_progress guide, got %+v", inProg)
	}
	joinedInProg := strings.Join(inProg.Steps, "\n")
	if !strings.Contains(joinedInProg, "only permitted once the delivery state is unknown") || strings.Contains(joinedInProg, "confirm_succeeded") {
		t.Fatalf("in_progress guide should instruct waiting and not offer resolve actions: %+v", inProg.Steps)
	}

	unknown := BuildRevisionDeliveryRecoveryGuide(RevisionDelivery{
		ID:               "11111111-1111-4111-8111-111111111111",
		RequestID:        "22222222-2222-4222-8222-222222222222",
		Action:           DeliveryActionPublishBranch,
		VerifiedRevision: strings.Repeat("a", 40),
		Branch:           "artel/request/22222222-2222-4222-8222-222222222222",
		State:            RevisionDeliveryStateUnknown,
		UnknownReason:    RevisionDeliveryUnknownResponseLost,
	})
	if unknown == nil || !strings.Contains(strings.Join(unknown.Steps, "\n"), "confirm_succeeded") {
		t.Fatalf("unknown guide must include reconciliation commands: %+v", unknown)
	}
}
