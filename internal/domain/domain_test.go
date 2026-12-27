package domain

import "testing"

func TestTransitionTable(t *testing.T) {
	states := []State{Backlog, Queued, InProgress, Done, Cancelled}
	allowed := map[[2]State]bool{
		{Queued, InProgress}: true, {InProgress, Done}: true,
		{InProgress, Backlog}: true, {Backlog, Cancelled}: true,
		{Queued, Cancelled}: true, {InProgress, Cancelled}: true,
		{Done, Backlog}: true, {Cancelled, Backlog}: true,
	}
	for _, from := range states {
		for _, to := range states {
			if got := CanTransition(from, to); got != allowed[[2]State{from, to}] {
				t.Errorf("%s -> %s = %v", from, to, got)
			}
		}
	}
	if CanTransition(State("invalid"), Backlog) {
		t.Fatal("invalid state accepted")
	}
}

func TestCardTransitionMatrix(t *testing.T) {
	stages := []string{"planned", "development", "review", "testing", "pull_request", "release", "done"}
	devAllowed := map[[2]string]bool{
		{"planned", "development"}: true,
		{"development", "review"}:  true,
	}
	coordAllowed := map[[2]string]bool{
		{"review", "testing"}:           true,
		{"review", "development"}:       true,
		{"review", "done"}:              true,
		{"testing", "development"}:      true,
		{"testing", "pull_request"}:     true,
		{"testing", "done"}:             true,
		{"pull_request", "development"}: true,
		{"pull_request", "release"}:     true,
		{"pull_request", "done"}:        true,
		{"release", "development"}:      true,
		{"release", "done"}:             true,
		{"done", "development"}:         true,
	}
	for _, from := range stages {
		for _, to := range stages {
			key := [2]string{from, to}
			if devAllowed[key] && coordAllowed[key] {
				t.Fatalf("role permissions overlap on %s -> %s", from, to)
			}
			if got := CanDeveloperMoveCard(from, to); got != devAllowed[key] {
				t.Errorf("CanDeveloperMoveCard(%s, %s) = %v, want %v", from, to, got, devAllowed[key])
			}
			if got := CanCoordinatorMoveCard(from, to); got != coordAllowed[key] {
				t.Errorf("CanCoordinatorMoveCard(%s, %s) = %v, want %v", from, to, got, coordAllowed[key])
			}
			wantAny := devAllowed[key] || coordAllowed[key]
			if got := CanMoveCard(from, to); got != wantAny {
				t.Errorf("CanMoveCard(%s, %s) = %v, want %v", from, to, got, wantAny)
			}
		}
	}
	for _, invalid := range []string{"", "invalid"} {
		if CanDeveloperMoveCard(invalid, "development") || CanDeveloperMoveCard("planned", invalid) ||
			CanCoordinatorMoveCard(invalid, "done") || CanCoordinatorMoveCard("review", invalid) ||
			CanMoveCard(invalid, "development") || CanMoveCard("review", invalid) {
			t.Fatalf("invalid stage %q accepted", invalid)
		}
	}
}

func TestTextValidation(t *testing.T) {
	for _, value := range []string{"", "  ", string([]byte{0xff})} {
		if ValidateText(value, 1, 120) == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if err := ValidateText("Проект", 1, 6); err != nil {
		t.Fatal(err)
	}
	if ValidateText("1234567", 1, 6) == nil {
		t.Fatal("limit ignored")
	}
}

func TestReviewModeAndStates(t *testing.T) {
	if !ValidReviewMode(ReviewModeCoordinator) || !ValidReviewMode(ReviewModeRevmux) {
		t.Fatal("expected built-in review modes to be valid")
	}
	for _, bad := range []ReviewMode{"", "manual", "COORDINATOR"} {
		if ValidReviewMode(bad) {
			t.Fatalf("unexpectedly accepted review mode %q", bad)
		}
	}
	if got := (Project{}).EffectiveReviewMode(); got != ReviewModeCoordinator {
		t.Fatalf("default EffectiveReviewMode = %q, want %q", got, ReviewModeCoordinator)
	}
	if got := (Project{ReviewMode: ReviewModeRevmux}).EffectiveReviewMode(); got != ReviewModeRevmux {
		t.Fatalf("revmux EffectiveReviewMode = %q, want %q", got, ReviewModeRevmux)
	}
	for _, st := range []RequestReviewState{
		RequestReviewPending,
		RequestReviewRunning,
		RequestReviewPassed,
		RequestReviewFailed,
		RequestReviewDegraded,
		RequestReviewError,
		RequestReviewInterrupted,
	} {
		if !ValidRequestReviewState(st) {
			t.Fatalf("expected %q to be valid", st)
		}
	}
	for _, bad := range []RequestReviewState{"", "done", "unknown"} {
		if ValidRequestReviewState(bad) {
			t.Fatalf("unexpectedly accepted review state %q", bad)
		}
	}
}

// Observable failure: an incorrect review-flow matrix could allow manual done,
// review -> development rollback, arbitrary same-stage moves, or role overlap
// across post-submission stages, or misclassify unknown protocol versions.
func TestReviewFlowMoveMatrixAndProtocol(t *testing.T) {
	assertReviewFlowProtocolHelpers(t)
	assertReviewFlowMoveInvariants(t)
	assertReviewFlowStageActionDecoupling(t)
	assertHasValidAcceptanceCases(t)
}

func assertReviewFlowProtocolHelpers(t *testing.T) {
	t.Helper()
	if !(Request{}).IsLegacyProtocol() || !(Request{}).HasSupportedProtocol() || (Request{}).UsesReviewFlow() {
		t.Fatal("empty protocol version must be legacy and supported")
	}
	rf := Request{ProtocolVersion: RequestProtocolReviewFlow}
	if !rf.UsesReviewFlow() || !rf.HasSupportedProtocol() || rf.IsLegacyProtocol() {
		t.Fatal("review_flow_v1 must be supported and use review flow")
	}
	unknown := Request{ProtocolVersion: "review_flow_v999"}
	if unknown.HasSupportedProtocol() || unknown.UsesReviewFlow() || unknown.IsLegacyProtocol() {
		t.Fatal("unknown protocol version must fail closed")
	}
}

func assertReviewFlowMoveInvariants(t *testing.T) {
	t.Helper()
	stages := []string{"planned", "development", "review", "testing", "pull_request", "release", "done"}
	actions := []string{"", CardReviewActionAccept, CardReviewActionRework, CardReviewActionResubmit, "unknown"}
	for _, from := range stages {
		for _, to := range stages {
			for _, act := range actions {
				assertSingleReviewFlowMoveInvariant(t, from, to, act)
			}
		}
	}
}

func assertSingleReviewFlowMoveInvariant(t *testing.T, from, to, act string) {
	t.Helper()
	dev := CanDeveloperPerformReviewFlowMove(from, to, act)
	coord := CanCoordinatorPerformReviewFlowMove(from, to, act)
	if dev && coord {
		t.Fatalf("role permissions overlap on %s -> %s (action=%q)", from, to, act)
	}
	allowed := dev || coord
	if got := CanPerformReviewFlowMove(from, to, act); got != allowed {
		t.Fatalf("CanPerformReviewFlowMove(%s,%s,%q) = %v, want %v", from, to, act, got, allowed)
	}
	if !allowed {
		return
	}
	if to == "done" {
		t.Fatalf("manual done must be disallowed in review flow: %s -> done (action=%q)", from, act)
	}
	if CardReviewStage(from) && to == "development" {
		t.Fatalf("rollback to development must be disallowed in review flow: %s -> development (action=%q)", from, act)
	}
	if act == "" && from == to {
		t.Fatalf("same-stage move without review action must be disallowed: %s -> %s", from, to)
	}
	if act != "" && from != to {
		t.Fatalf("review action %q must require matching stage: %s -> %s", act, from, to)
	}
}

func assertReviewFlowStageActionDecoupling(t *testing.T) {
	t.Helper()
	for _, stage := range []string{"review", "testing", "pull_request", "release"} {
		if !CanDeveloperPerformReviewFlowMove(stage, stage, CardReviewActionResubmit) {
			t.Fatalf("developer resubmit must be allowed in %s", stage)
		}
		if !CanCoordinatorPerformReviewFlowMove(stage, stage, CardReviewActionAccept) ||
			!CanCoordinatorPerformReviewFlowMove(stage, stage, CardReviewActionRework) {
			t.Fatalf("coordinator accept/rework must be allowed in %s", stage)
		}
	}
}

func assertHasValidAcceptanceCases(t *testing.T) {
	t.Helper()
	sha := "0123456789012345678901234567890123456789"
	validCard := RequestCard{
		State:        "testing",
		ReviewStatus: CardReviewStatusAccepted,
		Revision:     sha,
		Acceptance:   &CardAcceptance{Version: 4, Revision: sha},
	}
	if !validCard.HasValidAcceptance() {
		t.Fatal("expected valid intermediate acceptance in testing stage")
	}
	for _, bad := range []RequestCard{
		{State: "development", ReviewStatus: CardReviewStatusAccepted, Revision: sha, Acceptance: &CardAcceptance{Version: 4, Revision: sha}},
		{State: "review", ReviewStatus: CardReviewStatusReverifyRequired, Revision: sha, Acceptance: &CardAcceptance{Version: 4, Revision: sha}},
		{State: "review", ReviewStatus: CardReviewStatusAccepted, Revision: sha, Acceptance: nil},
		{State: "review", ReviewStatus: CardReviewStatusAccepted, Revision: sha, Acceptance: &CardAcceptance{Version: 4, Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		{State: "review", ReviewStatus: CardReviewStatusAccepted, Revision: sha, Acceptance: &CardAcceptance{Version: 0, Revision: sha}},
	} {
		if bad.HasValidAcceptance() {
			t.Fatalf("unexpectedly accepted invalid acceptance state: %+v", bad)
		}
	}
}
