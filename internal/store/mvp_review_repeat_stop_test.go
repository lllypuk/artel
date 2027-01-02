package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func createStartedTaskResultRequestWithPolicy(t *testing.T, s *Store, projectID, goal, reviewPolicy string) domain.Request {
	t.Helper()
	ctx := t.Context()
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:       projectID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolTaskResult,
		ReviewPolicy:    reviewPolicy,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	return req
}

func testGroundedBodyForTitle(title string) string {
	t := strings.TrimSpace(title)
	if t == "" {
		return "Observed defect without structured cause."
	}
	if strings.Contains(strings.ToLower(t), "tenant authz") {
		return "Criterion: tenant_authz_enforced\nMechanism: pre_mutation_tenant_guard\nEffect: cross_tenant_mutation_allowed\nControl: reject foreign tenant\nCounterexample: tenant B mutated tenant A\n"
	}
	return "Criterion: " + t + "\nMechanism: rule_" + t + "\nEffect: violated_" + t + "\n"
}

func runOneFailedCardReview(t *testing.T, s *Store, projID, reqID, cardID, rev, findingID, file, title string, maxRounds int) domain.CardReview {
	t.Helper()
	mustRequestCardReview(t, s, reqID, cardID, rev, "verify "+rev[:8], maxRounds)
	code := 1
	return mustClaimAndFinishCardReview(t, s, projID, cardID, maxRounds, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &code,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID:       findingID,
			File:     file,
			Line:     12,
			Severity: "major",
			Title:    title,
			Body:     testGroundedBodyForTitle(title),
			Verdict:  "confirmed",
			Sources:  []string{"reviewer"},
			Lenses:   []string{"bugs"},
		}},
	})
}

func runOnePassedCardReview(t *testing.T, s *Store, projID, reqID, cardID, rev string, maxRounds int) domain.CardReview {
	t.Helper()
	mustRequestCardReview(t, s, reqID, cardID, rev, "verify pass "+rev[:8], maxRounds)
	return mustClaimAndFinishCardReview(t, s, projID, cardID, maxRounds, passReviewFinish())
}

// Observable failure: under explicit review_policy=mvp with max_rounds=5, two
// consecutive failed reviews on distinct result versions for the SAME cause
// must stop ONLY card A without consuming sibling card D's budget or blocking D,
// must block ALL bypass paths (requests message, rework, card-request-review,
// candidate_review tech-op, submit-candidate, eligibleACP), must survive DB
// restart without duplicate events, and must clear strictly via owner-only
// card-review-repeat-clear with full CAS and 0 extra grants spent.
func TestMVPRepeatCauseStopBarriersRestartClearAndSiblingIsolation(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "mvp-repeat-stop.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateRevmuxProject(t, s, "mvp-repeat-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "MVP repeat stop test", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A Quota", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D Independent", nil, nil)

	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardD.ID, baseSHA)

	// Card A v1 -> fails r1 with cause K1 -> coordinator woken normally (no stop yet).
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "v1 tests"})
	rv1 := runOneFailedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA1, "f1", "internal/quota.go", "Missing tenant authz check before write", 5)
	if rv1.ContractBoundary == nil || !rv1.ContractBoundary.GateAuthoritative || len(rv1.Findings) != 1 || rv1.Findings[0].CauseKey == "" {
		t.Fatalf("expected annotated finding & contract boundary on r1: %+v", rv1)
	}
	if b1 := mustReadCardReviewBudget(t, s, req.ID, cardA.ID, 5); b1.RepeatStop != nil {
		t.Fatalf("r1 must not trigger repeat stop: %+v", b1.RepeatStop)
	}

	// Rework Card A -> v2 -> fails r2 with SAME cause K1 (shifted wording/line) -> triggers repeat-stop!
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix authz",
	})
	shaA2 := strings.Repeat("2", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA2, Evidence: "v2 tests",
	})
	rv2 := runOneFailedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA2, "f2", "internal/quota.go", "Round 2: Missing tenant authz check before write (line 88)", 5)
	stop := assertTriggeredRepeatStop(t, s, req.ID, cardA.ID, rv1, rv2)

	// Verify ALL independent barriers on cardA while RepeatStop is active!
	assertRepeatStopBarriers(t, s, req.ID, cardA, shaA2)

	// Verify sibling card D is completely unaffected and completes independently!
	verifySiblingCardDIndependentCompletion(t, s, proj.ID, req.ID, cardD)

	// Verify restart persistence + single work_blocked event (no duplicates).
	s2 := reopenAndVerifyRepeatStopPersisted(t, s, dbPath, req.ID, cardA.ID, stop, rv2.ID)
	defer func() { _ = s2.Close() }()

	// Verify strict CAS & owner-only enforcement on card-review-repeat-clear.
	clearAndResumeRepeatStop(t, s2, proj.ID, req.ID, cardA, stop, rv2)
}

func assertTriggeredRepeatStop(t *testing.T, s *Store, reqID, cardAID string, rv1, rv2 domain.CardReview) *domain.CardReviewRepeatStop {
	t.Helper()
	if rv2.Findings[0].Lineage != domain.FindingLineageRepeated || rv2.Findings[0].PriorReviewID != rv1.ID || rv2.Findings[0].PriorFindingID != "f1" {
		t.Fatalf("expected repeated lineage on r2 finding: %+v", rv2.Findings[0])
	}
	if rv2.Diagnostic == nil || rv2.Diagnostic.ReasonCode != "repeat_cause_stopped" {
		t.Fatalf("expected repeat_cause_stopped diagnostic on r2, got %+v", rv2.Diagnostic)
	}
	b2 := mustReadCardReviewBudget(t, s, reqID, cardAID, 5)
	if b2.Exhausted || b2.ConsumedRounds != 2 || b2.RemainingRounds != 3 || b2.RepeatStop == nil {
		t.Fatalf("expected non-exhausted 2/5 budget with active RepeatStop, got %+v", b2)
	}
	stop := b2.RepeatStop
	if stop.ReviewID != rv2.ID || stop.PriorReviewID != rv1.ID || stop.ResultVersion != 2 || stop.PriorResultVersion != 1 || stop.BlockEventID == "" {
		t.Fatalf("unexpected RepeatStop details: %+v", stop)
	}
	return stop
}

func verifySiblingCardDIndependentCompletion(t *testing.T, s *Store, projID, reqID string, cardD domain.RequestCard) {
	t.Helper()
	cardD = mustMoveTaskResultCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: cardD.Version})
	shaD1 := strings.Repeat("d", 40)
	cardD = mustMoveTaskResultCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD1, Evidence: "D tests"})
	runOnePassedCardReview(t, s, projID, reqID, cardD.ID, shaD1, 5)
	cardD = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardD.ID, RequestInput{
		State: "review", ExpectedVersion: cardD.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "D passed",
	})
	if cardD.State != "done" {
		t.Fatalf("sibling card D expected done, got %s", cardD.State)
	}
	if bD := mustReadCardReviewBudget(t, s, reqID, cardD.ID, 5); bD.ConsumedRounds != 1 || bD.RepeatStop != nil {
		t.Fatalf("sibling card D budget corrupted: %+v", bD)
	}
}

func reopenAndVerifyRepeatStopPersisted(t *testing.T, s *Store, dbPath, reqID, cardAID string, stop *domain.CardReviewRepeatStop, rv2ID string) *Store {
	t.Helper()
	ctx := t.Context()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	bAfterRestart := mustReadCardReviewBudget(t, s2, reqID, cardAID, 5)
	if bAfterRestart.RepeatStop == nil || bAfterRestart.RepeatStop.StopID != stop.StopID || bAfterRestart.RepeatStop.BlockEventID != stop.BlockEventID {
		t.Fatalf("repeat stop did not survive restart cleanly: %+v", bAfterRestart.RepeatStop)
	}
	var blockEvCount int
	if err := s2.db.QueryRowContext(ctx, `SELECT count(*) FROM request_events WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.review_id')=?`, reqID, rv2ID).Scan(&blockEvCount); err != nil || blockEvCount != 1 {
		t.Fatalf("expected exactly 1 work_blocked event for r2, got %d err=%v", blockEvCount, err)
	}
	return s2
}

func assertRepeatStopBarriers(t *testing.T, s *Store, reqID string, cardA domain.RequestCard, shaA2 string) {
	t.Helper()
	ctx := t.Context()
	// 1. Owner requests message to cardA must be rejected AND must not unblock cardA.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: cardA.ID, Text: "try to unblock via message",
	}); err == nil {
		t.Fatal("expected owner message to repeat-stopped card to fail with 409")
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, reqID, cardA.ID).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("cardA assignment must remain blocked, got phase=%q err=%v", phase, err)
	}
	// 2. Coordinator rework rejected.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "auto loop",
	}); err == nil {
		t.Fatal("expected rework on repeat-stopped card to fail")
	}
	// 2b. Coordinator advancing stopped card review->testing rejected (bugs+impl-3).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		State: "testing", ExpectedVersion: cardA.Version, Reason: "advance stopped card",
	}); err == nil || !strings.Contains(err.Error(), "stopped after repeated findings") {
		t.Fatalf("expected review->testing move on repeat-stopped card to fail with repeat-stop error, got %v", err)
	}
	// 3. Coordinator card-request-review rejected.
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		Revision: shaA2, Verification: "retry",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("expected card-request-review on repeat-stopped card to fail")
	}
	// 4. candidate_review tech-op rejected.
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: cardA.ID, ExpectedVersion: cardA.Version, Revision: shaA2,
	}, TechOpPolicy{MaxReviewRounds: 5}); err == nil {
		t.Fatal("expected candidate_review tech-op on repeat-stopped card to fail")
	}
	// 5. submit-candidate fence directly rejects an otherwise-ready repeat-stopped card with the exact conflict (docs+tests-8).
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	fenceErr := validateSubmitCandidateTaskResultFences(&requestTx{ctx: ctx, tx: tx}, RequestTarget{RequestID: reqID, CardID: cardA.ID})
	_ = tx.Rollback()
	if fenceErr == nil || !strings.Contains(fenceErr.Error(), "stopped after repeated findings") {
		t.Fatalf("expected submit-candidate fence on repeat-stopped card to fail with repeat-stop conflict, got %v", fenceErr)
	}
	// 6. Owner review-pause and review-continue rejected while repeat-stop is active (bugs+impl-4).
	b := mustReadCardReviewBudget(t, s, reqID, cardA.ID, 5)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: b.RepeatStop.ReviewID, ExpectedBlockEventID: b.RepeatStop.BlockEventID, Reason: "try pause bypass",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err == nil || !strings.Contains(err.Error(), "repeat stop is active") {
		t.Fatalf("expected review-pause while repeat-stop active to fail, got %v", err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		Revision: shaA2, Verification: "try continue bypass", Reason: "try continue bypass", ExpectedResultVersion: 2, ExpectedBlockEventID: b.RepeatStop.BlockEventID,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err == nil || !strings.Contains(err.Error(), "repeat stop is active") {
		t.Fatalf("expected review-continue while repeat-stop active to fail, got %v", err)
	}
}

func clearAndResumeRepeatStop(t *testing.T, s *Store, projID, reqID string, cardA domain.RequestCard, stop *domain.CardReviewRepeatStop, rv2 domain.CardReview) {
	t.Helper()
	ctx := t.Context()
	// Coordinator cannot clear repeat-stop (owner-only).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: rv2.ID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID, Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "coord attempt",
	}); err == nil {
		t.Fatal("coordinator must not be allowed to clear repeat stop")
	}
	// Wrong CAS fields must fail.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: uuid.NewV4().String(), ExpectedReviewID: rv2.ID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID, Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "wrong stop",
	}); err == nil {
		t.Fatal("wrong expected_stop_id must fail")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: rv2.ID, ExpectedResultVersion: 2, Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "missing block event id",
	}); err == nil {
		t.Fatal("missing expected_block_event_id must fail while block active")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: rv2.ID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID, Reason: "missing strategy",
	}); err == nil {
		t.Fatal("missing strategy must fail on new clear")
	}

	// Valid owner clear with idempotency key.
	clearKey := uuid.NewV4().String()
	clearIn := RequestInput{
		ExpectedStopID:        stop.StopID,
		ExpectedReviewID:      rv2.ID,
		ExpectedResultVersion: 2,
		ExpectedBlockEventID:  stop.BlockEventID,
		Strategy:              domain.RepeatClearStrategyReworkNewApproach,
		Reason:                "Owner narrowed authz rule; proceed with rework on v3",
	}
	res1, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, clearKey, clearIn, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("owner card-review-repeat-clear failed: %v", err)
	}
	var cleared domain.CardReviewRepeatClearResult
	if err := json.Unmarshal(res1.Body, &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.Cleared || cleared.Stop.State != domain.CardReviewRepeatStopCleared || cleared.Budget.RepeatStop != nil ||
		cleared.Budget.OwnerGrantedRounds != 0 || cleared.Budget.RemainingRounds != 3 || cleared.Budget.ActiveReviewID != "" {
		t.Fatalf("unexpected clear result (must spend 0 grants and launch no review): %+v", cleared)
	}
	if slices.Contains(cleared.Budget.AvailableActions, "request_review") || !slices.Contains(cleared.Budget.AvailableActions, "rework_and_resubmit_new_revision") {
		t.Fatalf("after clear on unchanged failed SHA, budget must require rework_and_resubmit_new_revision (NOT request_review): actions=%v unavailable=%v",
			cleared.Budget.AvailableActions, cleared.Budget.UnavailableReasons)
	}

	// Idempotent replay with same key returns byte-exact body.
	resReplay, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, clearKey, clearIn, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil || string(resReplay.Body) != string(res1.Body) {
		t.Fatalf("idempotent replay mismatch: err=%v", err)
	}
	// Second clear with fresh key fails (no active stop).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), clearIn); err == nil {
		t.Fatal("second clear with new key must fail")
	}

	// After clear, normal rework -> v3 -> review r3 (3/5) passes -> accept -> done!
	cardA = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "apply owner guidance",
	})
	shaA3 := strings.Repeat("3", 40)
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA3, Evidence: "v3 fixed",
	})
	runOnePassedCardReview(t, s, projID, reqID, cardA.ID, shaA3, 5)
	cardA = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A accepted at v3",
	})
	if cardA.State != "done" {
		t.Fatalf("expected cardA done after v3 pass, got %s", cardA.State)
	}
}

func TestMVPRepeatStopNotTriggeredForDistinctCausesStrictModeOrExhaustedBudget(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mvp-negative-cases.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "mvp-neg-proj")
	baseSHA := strings.Repeat("a", 40)

	// Case 1: MVP with 2 DIFFERENT causes on v1 and v2 -> NO repeat-stop (NOT a 2-round global limit!).
	reqMVP := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "MVP distinct causes", domain.RequestReviewPolicyMVP)
	cDiff := mustAddTaskResultCard(t, s, reqMVP.ID, "Distinct Causes", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, reqMVP.ID, cDiff.ID, baseSHA)
	cDiff = mustMoveTaskResultCard(t, s, reqMVP.ID, cDiff.ID, cDiff.ID, RequestInput{State: "development", ExpectedVersion: cDiff.Version})
	sha1 := strings.Repeat("1", 40)
	cDiff = mustMoveTaskResultCard(t, s, reqMVP.ID, cDiff.ID, cDiff.ID, RequestInput{State: "review", ExpectedVersion: cDiff.Version, Revision: sha1, Evidence: "v1"})
	runOneFailedCardReview(t, s, proj.ID, reqMVP.ID, cDiff.ID, sha1, "f1", "internal/a.go", "Missing tenant authz guard on write", 5)
	cDiff = mustMoveTaskResultCard(t, s, reqMVP.ID, domain.Coordinator, cDiff.ID, RequestInput{State: "review", ExpectedVersion: cDiff.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix f1"})
	sha2 := strings.Repeat("2", 40)
	cDiff = mustMoveTaskResultCard(t, s, reqMVP.ID, cDiff.ID, cDiff.ID, RequestInput{State: "review", ExpectedVersion: cDiff.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2"})
	runOneFailedCardReview(t, s, proj.ID, reqMVP.ID, cDiff.ID, sha2, "f2", "internal/b.go", "SQL transaction leaks open rows cursor", 5)
	if b := mustReadCardReviewBudget(t, s, reqMVP.ID, cDiff.ID, 5); b.RepeatStop != nil || b.CurrentReviewBlockEventID != "" {
		t.Fatalf("distinct causes must NOT trigger repeat-stop: %+v", b)
	}

	// Case 2: Strict mode with 2 SAME causes on v1 and v2 -> NO repeat-stop (strict mode unchanged!).
	projStrict := mustCreateRevmuxProject(t, s, "mvp-neg-strict")
	reqStrict := createStartedTaskResultRequestWithPolicy(t, s, projStrict.ID, "Strict same cause", domain.RequestReviewPolicyStrict)
	cStrict := mustAddTaskResultCard(t, s, reqStrict.ID, "Strict Card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, projStrict, reqStrict.ID, cStrict.ID, baseSHA)
	cStrict = mustMoveTaskResultCard(t, s, reqStrict.ID, cStrict.ID, cStrict.ID, RequestInput{State: "development", ExpectedVersion: cStrict.Version})
	cStrict = mustMoveTaskResultCard(t, s, reqStrict.ID, cStrict.ID, cStrict.ID, RequestInput{State: "review", ExpectedVersion: cStrict.Version, Revision: sha1, Evidence: "v1"})
	runOneFailedCardReview(t, s, projStrict.ID, reqStrict.ID, cStrict.ID, sha1, "fs1", "internal/a.go", "Missing tenant authz guard on write", 5)
	cStrict = mustMoveTaskResultCard(t, s, reqStrict.ID, domain.Coordinator, cStrict.ID, RequestInput{State: "review", ExpectedVersion: cStrict.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix fs1"})
	cStrict = mustMoveTaskResultCard(t, s, reqStrict.ID, cStrict.ID, cStrict.ID, RequestInput{State: "review", ExpectedVersion: cStrict.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2"})
	runOneFailedCardReview(t, s, projStrict.ID, reqStrict.ID, cStrict.ID, sha2, "fs2", "internal/a.go", "Missing tenant authz guard on write", 5)
	if b := mustReadCardReviewBudget(t, s, reqStrict.ID, cStrict.ID, 5); b.RepeatStop != nil || b.CurrentReviewBlockEventID != "" {
		t.Fatalf("strict mode must NOT trigger repeat-stop: %+v", b)
	}

	// Case 3: MVP with max_rounds=2 hitting 2/2 with DISTINCT causes -> pure budget exhaustion (no RepeatStop).
	projCap := mustCreateRevmuxProject(t, s, "mvp-neg-cap2")
	reqCap2 := createStartedTaskResultRequestWithPolicy(t, s, projCap.ID, "MVP cap 2", domain.RequestReviewPolicyMVP)
	cCap := mustAddTaskResultCard(t, s, reqCap2.ID, "Cap2 Card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, projCap, reqCap2.ID, cCap.ID, baseSHA)
	cCap = mustMoveTaskResultCard(t, s, reqCap2.ID, cCap.ID, cCap.ID, RequestInput{State: "development", ExpectedVersion: cCap.Version})
	cCap = mustMoveTaskResultCard(t, s, reqCap2.ID, cCap.ID, cCap.ID, RequestInput{State: "review", ExpectedVersion: cCap.Version, Revision: sha1, Evidence: "v1"})
	runOneFailedCardReview(t, s, projCap.ID, reqCap2.ID, cCap.ID, sha1, "fc1", "internal/a.go", "Missing tenant authz guard on write", 2)
	cCap = mustMoveTaskResultCard(t, s, reqCap2.ID, domain.Coordinator, cCap.ID, RequestInput{State: "review", ExpectedVersion: cCap.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix fc1"})
	cCap = mustMoveTaskResultCard(t, s, reqCap2.ID, cCap.ID, cCap.ID, RequestInput{State: "review", ExpectedVersion: cCap.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2"})
	runOneFailedCardReview(t, s, projCap.ID, reqCap2.ID, cCap.ID, sha2, "fc2", "internal/b.go", "SQL transaction leaks open rows cursor", 2)
	bCap := mustReadCardReviewBudget(t, s, reqCap2.ID, cCap.ID, 2)
	if !bCap.Exhausted || bCap.RepeatStop != nil || bCap.CurrentReviewBlockEventID == "" {
		t.Fatalf("2/2 distinct-cause exhaustion must keep pure budget exhaustion flow (no RepeatStop): %+v", bCap)
	}
}

func TestCandidateReviewTechOpRejectsStaleDependencyPins(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "stale-dep-techop.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "stale-dep-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Stale dep tech-op test", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Upstream A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Downstream B", []string{cardA.ID}, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseSHA)

	// Accept Card A@v1.
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "A1"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA1, 5)
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A1 ok"})

	// Submit Card B@v1 pinned to A@v1.
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	shaB1 := strings.Repeat("b", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Evidence: "B1"})

	// Rework Card A -> invalidates Card B to reverify_required while keeping shaB1.
	mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "done", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "reopen A"})
	valB, err := s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardB.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	curB := valB.(domain.RequestCard)

	// Creating candidate_review on stale B must fail closed (409) without spending budget.
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: cardB.ID, ExpectedVersion: curB.Version, Revision: shaB1,
	}, TechOpPolicy{MaxReviewRounds: 5}); err == nil {
		t.Fatal("expected candidate_review tech-op on invalidated dependency card to be rejected")
	}
}

func runOneFailedCandidateReviewOp(t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, sha, file, title string, maxRounds int) domain.RequestTechOp {
	t.Helper()
	ctx := t.Context()
	res, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: card.ID, ExpectedVersion: card.Version, Revision: sha,
	}, TechOpPolicy{MaxReviewRounds: maxRounds})
	if err != nil {
		t.Fatalf("create candidate_review op: %v", err)
	}
	var op domain.RequestTechOp
	if err := json.Unmarshal(res.Body, &op); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimTechOpV44(t, s, projID, op.ID, maxRounds)
	if err := s.MarkTechOpBudgetConsumed(ctx, claimed.Op.ID, claimed.Op.Claim); err != nil {
		t.Fatalf("mark candidate_review budget: %v", err)
	}
	fin, err := s.FinishTechOp(ctx, claimed.Op.ID, claimed.Op.Claim, TechOpFinish{
		Status:         domain.TechOpStatusFailed,
		BudgetConsumed: true,
		ErrorCode:      "review_failed",
		Summary:        "candidate review found 1 gating finding",
		Findings: []domain.TechOpFinding{{
			Severity: "major",
			File:     file,
			Line:     12,
			Title:    title,
			Body:     testGroundedBodyForTitle(title),
			Message:  title + ": concrete defect",
		}},
		Policy: TechOpPolicy{MaxReviewRounds: maxRounds},
	})
	if err != nil {
		t.Fatalf("finish candidate_review op: %v", err)
	}
	return fin
}

func mustReadCardForRepeatTest(t *testing.T, s *Store, reqID, cardID string) domain.RequestCard {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return val.(domain.RequestCard)
}

func assertCandidateRepeatStopProjection(t *testing.T, s *Store, projID, reqID string, cardA, cardB domain.RequestCard, op1ID, op2ID, shaA2 string) *domain.CardReviewRepeatStop {
	t.Helper()
	b := mustReadCardReviewBudget(t, s, reqID, cardA.ID, 5)
	if b.RepeatStop == nil || b.RepeatStop.ReviewID != op2ID || b.RepeatStop.PriorReviewID != op1ID ||
		b.RepeatStop.ResultVersion != 2 || b.RepeatStop.PriorResultVersion != 1 || b.ConsumedRounds != 2 || b.Exhausted ||
		b.CurrentReviewBlockEventID == "" || !slices.Contains(b.AvailableActions, "owner_review_repeat_clear") {
		t.Fatalf("unexpected budget after candidate_review repeat-stop: %+v", b)
	}
	kb, err := s.KanbanTasks(t.Context(), KanbanTasksQuery{ProjectID: projID})
	if err != nil {
		t.Fatal(err)
	}
	kbA := findKanbanTask(t, kb.Tasks, "card:"+cardA.ID)
	kbB := findKanbanTask(t, kb.Tasks, "card:"+cardB.ID)
	if kbA.ReviewBudget == nil || !kbA.ReviewBudget.RepeatStopActive || (kbB.ReviewBudget != nil && kbB.ReviewBudget.RepeatStopActive) {
		t.Fatalf("kanban repeat-stop projection mismatch: A=%+v B=%+v", kbA.ReviewBudget, kbB.ReviewBudget)
	}
	assertRepeatStopBarriers(t, s, reqID, cardA, shaA2)
	if cardB = mustMoveTaskResultCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version}); cardB.State != "development" {
		t.Fatalf("expected sibling cardB to advance freely, got %s", cardB.State)
	}
	return b.RepeatStop
}

func assertCandidateRepeatStopOwnerClear(t *testing.T, s *Store, projID, reqID string, cardA domain.RequestCard, stop *domain.CardReviewRepeatStop, op2ID, shaA2 string) {
	t.Helper()
	ctx := t.Context()
	clearRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID:        stop.StopID,
		ExpectedReviewID:      op2ID,
		ExpectedResultVersion: 2,
		ExpectedBlockEventID:  stop.BlockEventID,
		Strategy:              domain.RepeatClearStrategyReworkNewApproach,
		Reason:                "Owner clarified authz scope; submit v3",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("owner clear of candidate_review repeat-stop failed: %v", err)
	}
	var cleared domain.CardReviewRepeatClearResult
	if err := json.Unmarshal(clearRes.Body, &cleared); err != nil {
		t.Fatal(err)
	}
	if !cleared.Cleared || cleared.Budget.OwnerGrantedRounds != 0 ||
		slices.Contains(cleared.Budget.AvailableActions, "request_review") ||
		!slices.Contains(cleared.Budget.AvailableActions, "rework_and_resubmit_new_revision") {
		t.Fatalf("unexpected post-clear budget for candidate_review repeat-stop: %+v", cleared.Budget)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{
		Revision: shaA2, Verification: "same failed sha",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err == nil {
		t.Fatal("expected card-request-review on unchanged repeat-stopped SHA to fail with 409")
	}

	cardA = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "apply owner guidance",
	})
	shaA3 := strings.Repeat("3", 40)
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA3, Evidence: "v3 fixed",
	})
	runOnePassedCardReview(t, s, projID, reqID, cardA.ID, shaA3, 5)
	cardA = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A accepted at v3",
	})
	if cardA.State != "done" {
		t.Fatalf("expected cardA done after v3 pass, got %s", cardA.State)
	}
}

// Observable failure: under review_policy=mvp with budget 5, two consecutive
// candidate_review FAILs on distinct result versions with the same blocking
// cause must trigger a durable per-card repeat-cause stop WITHOUT launching a
// third automatic rework, while keeping sibling cards unblocked and requiring a
// new revision after owner clear.
func TestCandidateReviewRepeatCauseStopBlocksWithoutThirdAutoRework(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "candidate-repeat-stop.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "cand-repeat-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Candidate review repeat-stop", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Sibling B", nil, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseSHA)

	// v1 -> candidate_review FAIL -> auto-rework moves cardA to rework_requested.
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "v1"})
	op1 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, cardA, shaA1, "internal/auth.go", "Missing tenant authz check on delete (line 12)", 5)
	cardA = mustReadCardForRepeatTest(t, s, req.ID, cardA.ID)
	if cardA.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected 1st candidate_review FAIL to auto-rework cardA, got %s", cardA.ReviewStatus)
	}

	// v2 -> same candidate_review FAIL -> MUST repeat-stop cardA (NO 3rd auto-rework!).
	shaA2 := strings.Repeat("2", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA2, Evidence: "v2",
	})
	op2 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, cardA, shaA2, "internal/auth.go", "Missing tenant authz check on delete (line 99)", 5)
	cardA = mustReadCardForRepeatTest(t, s, req.ID, cardA.ID)
	if cardA.ReviewStatus != domain.CardReviewStatusPendingReview {
		t.Fatalf("2nd same-cause candidate_review FAIL must stop cardA without auto-rework (want pending_review, got %s)", cardA.ReviewStatus)
	}
	stop := assertCandidateRepeatStopProjection(t, s, proj.ID, req.ID, cardA, cardB, op1.ID, op2.ID, shaA2)
	assertCandidateRepeatStopOwnerClear(t, s, proj.ID, req.ID, cardA, stop, op2.ID, shaA2)
}

func assertCandidateStopNotificationAndReactionContext(t *testing.T, s *Store, reqID, cardID, op2ID, blockEventID string) {
	t.Helper()
	ctx := t.Context()
	// Single-review read (used by notifications/details.go) returns valid repeat-stopped CardReview without 404.
	rvVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-review", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID, ReviewID: op2ID}, RequestQuery{})
	if err != nil {
		t.Fatalf("card-review read for candidate_review repeat-stop failed: %v", err)
	}
	rv := rvVal.(domain.CardReview)
	if rv.Diagnostic == nil || rv.Diagnostic.ReasonCode != "repeat_cause_stopped" || rv.Diagnostic.NextStep != "owner_review_repeat_stop" {
		t.Fatalf("unexpected projected candidate repeat-stop CardReview diagnostic: %+v", rv.Diagnostic)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	cands, covered, err := resolveActiveCardReviewBlockCandidatesTx(ctx, tx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 || cands[0].ReviewID != op2ID || cands[0].BlockSource != domain.RequestBlockSourceReview || !covered[cardID] {
		t.Fatalf("late notification binding must resolve candidate_review repeat-stop as review block: cands=%+v covered=%v", cands, covered)
	}
	revCtx, cause, err := buildReviewBlockContextTx(ctx, tx, domain.BlockReaction{
		RequestID: reqID, Participant: cardID, BlockSource: domain.RequestBlockSourceReview, ReviewID: op2ID, EventID: blockEventID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if revCtx == nil || revCtx.CardID != cardID || revCtx.RoundLimitReached || cause != domain.BlockCauseReviewRepeatStopped || !revCtx.RepeatStopActive || revCtx.RemainingRounds != 3 || !revCtx.BudgetRemaining {
		t.Fatalf("2/5 repeat-stop must classify as review_repeat_stopped with remaining=3: ctx=%+v cause=%q", revCtx, cause)
	}
}

// Observable failure: under review_mode=coordinator (optional revmux) with
// review_policy=mvp, two identical candidate_review FAILs must: (1) include
// prior candidate_review findings in the 2nd reviewer's TaskContract,
// (2) reject accept even though review_required=false, (3) resolve late
// notification details and non-exhausted block reaction context for op.ID, and
// (4) surface owner_review_repeat_clear in budget and reject re-running
// candidate_review on the unchanged failed SHA after clear.
func TestCandidateReviewRepeatStopCoordinatorModeNotificationsAndPriorContract(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "cand-coord-mode.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateProject(t, s, "coord-opt-revmux")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Optional revmux candidate repeat-stop", domain.RequestReviewPolicyMVP)
	card := mustAddTaskResultCard(t, s, req.ID, "Optional Card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("a", 40))

	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	sha1 := strings.Repeat("1", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, card, sha1, "internal/auth.go", "Missing tenant authz check on delete (line 12)", 5)
	card = mustReadCardForRepeatTest(t, s, req.ID, card.ID)

	sha2 := strings.Repeat("2", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2, Evidence: "v2",
	})
	op2Res, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: card.ID, ExpectedVersion: card.Version, Revision: sha2,
	}, TechOpPolicy{MaxReviewRounds: 5})
	if err != nil {
		t.Fatalf("create 2nd candidate_review: %v", err)
	}
	var op2 domain.RequestTechOp
	if err := json.Unmarshal(op2Res.Body, &op2); err != nil {
		t.Fatal(err)
	}
	claimed2 := mustClaimTechOpV44(t, s, proj.ID, op2.ID, 5)
	if claimed2.TaskContract == nil || len(claimed2.TaskContract.PriorRounds) != 1 || len(claimed2.TaskContract.PriorRounds[0].Findings) != 1 ||
		!strings.Contains(claimed2.TaskContract.PriorRounds[0].Findings[0].Title, "Missing tenant authz check") {
		t.Fatalf("2nd candidate_review contract missing prior candidate_review finding: %+v", claimed2.TaskContract)
	}
	if err := s.MarkTechOpBudgetConsumed(ctx, claimed2.Op.ID, claimed2.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, claimed2.Op.ID, claimed2.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusFailed, BudgetConsumed: true, ErrorCode: "review_failed", Summary: "1 gating finding",
		Findings: []domain.TechOpFinding{{
			Severity: "major", File: "internal/auth.go", Line: 88,
			Title:   "Missing tenant authz check on delete (line 88)",
			Body:    testGroundedBodyForTitle("Missing tenant authz check on delete"),
			Message: "still missing",
		}},
		Policy: TechOpPolicy{MaxReviewRounds: 5},
	}); err != nil {
		t.Fatal(err)
	}
	card = mustReadCardForRepeatTest(t, s, req.ID, card.ID)

	// Accept MUST be rejected even though review_mode=coordinator (review_required=false).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "try bypass",
	}); err == nil {
		t.Fatal("expected accept on repeat-stopped card to fail even under review_mode=coordinator")
	}

	b := mustReadCardReviewBudget(t, s, req.ID, card.ID, 5)
	if b.RepeatStop == nil || !slices.Contains(b.AvailableActions, "owner_review_repeat_clear") {
		t.Fatalf("expected owner_review_repeat_clear under review_mode=coordinator: %+v", b)
	}
	assertCandidateStopNotificationAndReactionContext(t, s, req.ID, card.ID, op2.ID, b.RepeatStop.BlockEventID)

	assertOptionalReviewPostClearAndResubmit(t, s, req.ID, card, b.RepeatStop, op2.ID, sha2)
}

func assertOptionalReviewPostClearAndResubmit(t *testing.T, s *Store, reqID string, card domain.RequestCard, stop *domain.CardReviewRepeatStop, op2ID, sha2 string) {
	t.Helper()
	ctx := t.Context()
	clearRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: stop.StopID, ExpectedReviewID: op2ID, ExpectedResultVersion: 2, ExpectedBlockEventID: stop.BlockEventID, Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "owner cleared",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("clear stop under coordinator mode failed: %v", err)
	}
	var cleared domain.CardReviewRepeatClearResult
	if err := json.Unmarshal(clearRes.Body, &cleared); err != nil {
		t.Fatal(err)
	}
	bAfterClear := mustReadCardReviewBudget(t, s, reqID, card.ID, 5)
	for _, bud := range []domain.CardReviewBudget{cleared.Budget, bAfterClear} {
		if !slices.Contains(bud.AvailableActions, "rework_and_resubmit_new_revision") ||
			slices.Contains(bud.AvailableActions, "request_review") ||
			slices.Contains(bud.AvailableActions, "owner_review_continue_on_new_revision") ||
			slices.Contains(bud.AvailableActions, "owner_review_pause") {
			t.Fatalf("optional-review post-clear budget must expose rework_and_resubmit_new_revision without mandatory review actions: %+v", bud)
		}
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "try accept unchanged sha2 after clear",
	}); err == nil || !strings.Contains(err.Error(), "repeat-stopped revision cannot be accepted") {
		t.Fatalf("expected accept of unchanged repeat-stopped SHA after clear to fail, got %v", err)
	}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: card.ID, ExpectedVersion: card.Version, Revision: sha2,
	}, TechOpPolicy{MaxReviewRounds: 5}); err == nil {
		t.Fatal("expected candidate_review on unchanged repeat-stopped SHA after clear to fail with 409")
	}

	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix after clear",
	})
	sha3 := strings.Repeat("3", 40)
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha3, Evidence: "v3 fixed",
	})
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept v3",
	})
	if card.State != "done" {
		t.Fatalf("expected card done after v3 acceptance, got %s", card.State)
	}
	assertHistoricalLineageAndLatchedReviewRequired(t, s, reqID, card, op2ID, sha3)
}

func assertHistoricalLineageAndLatchedReviewRequired(t *testing.T, s *Store, reqID string, card domain.RequestCard, op2ID, sha3 string) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `UPDATE work_requests SET review_required=1 WHERE id=?`, reqID); err != nil {
		t.Fatal(err)
	}
	txChk, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	reqSnap, err := requestRecord[domain.Request](txChk.QueryRowContext(ctx, `SELECT record FROM work_requests WHERE id=?`, reqID))
	if err != nil {
		_ = txChk.Rollback()
		t.Fatal(err)
	}
	contract, err := buildCardReviewContractTx(ctx, txChk, reqSnap, card.ID, 3, card.Version, sha3, "")
	_ = txChk.Rollback()
	if err != nil || contract == nil || !contract.ReviewRequired {
		t.Fatalf("expected latched SQL review_required=1 reflected in ReviewTaskContract, got contract=%+v err=%v", contract, err)
	}
	v3PassID := uuid.NewV4().String()
	v3PassJSON, err := json.Marshal(domain.CardReview{
		ID: v3PassID, RequestID: reqID, CardID: card.ID, ResultVersion: 3, CardVersion: card.Version,
		Round: 1, Cycle: 1, Scope: domain.CardReviewScopeTask, State: domain.RequestReviewPassed,
		BaseRevision: strings.Repeat("a", 40), HeadRevision: sha3, GatePassed: true, Findings: []domain.RequestReviewFinding{},
		CreatedAt: "2099-01-01T00:00:00Z", FinishedAt: "2099-01-01T00:00:01Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO card_reviews(
 id,request_id,card_id,result_version,round,cycle,scope,revmux_task,revmux_run,profile,state,
 base_revision,head_revision,card_version,verification,retry_of,claim,record
) VALUES(?,?,?,?,1,1,'task','t','r','p','passed',?,?,?,'v','','',?)`,
		v3PassID, reqID, card.ID, 3, strings.Repeat("a", 40), sha3, card.Version, string(v3PassJSON)); err != nil {
		t.Fatal(err)
	}
	histVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-review", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID, ReviewID: op2ID}, RequestQuery{})
	if err != nil {
		t.Fatalf("historical card-review read after v3 pass failed: %v", err)
	}
	histRV := histVal.(domain.CardReview)
	if len(histRV.Findings) != 1 || histRV.Findings[0].Lineage != domain.FindingLineageRepeated {
		t.Fatalf("later v3 PASS retroactively rewrote historical v2 repeat-stop lineage: %+v", histRV.Findings)
	}
}

// Observable failure: (1) a pass on v1 for sha1 must NOT hide request_review
// when a valid resubmission creates v2 on the same sha1 (adversarial-5),
// (2) untitled candidate_review findings must NOT fabricate a cause_key from
// generic message text (adversarial-6), and (3) candidate_review claim must
// carry the matched result's base_revision rather than a stale workspace base
// after dependency update (adversarial-3).
func TestCardReviewBudgetSameSHAResubmissionUntitledAndResultBase(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "edge-cases.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "edge-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Edge cases", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Upstream A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Child B", []string{cardA.ID}, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseSHA)

	// Accept A@v1 on shaA1.
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	shaA1 := strings.Repeat("1", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "A1"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA1, 5)
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A1 ok"})

	// Rework A -> resubmit SAME shaA1 as v2 -> review-budget MUST offer request_review for v2!
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "done", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "re-verify evidence"})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA1, Evidence: "A2 stronger evidence"})
	bV2 := mustReadCardReviewBudget(t, s, req.ID, cardA.ID, 5)
	if !slices.Contains(bV2.AvailableActions, "request_review") {
		t.Fatalf("same-SHA v2 resubmission must keep request_review available, got actions=%v unavailable=%v", bV2.AvailableActions, bV2.UnavailableReasons)
	}
	// Accept A@v2 on shaA2 so Child B resubmits anchored to shaA2 while its card_workspace stays at baseSHA.
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "new commit"})
	shaA2 := strings.Repeat("2", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaA2, Evidence: "A3"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA2, 5)
	mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A3 ok"})

	// Child B submits v1 anchored to A@shaA2 -> candidate_review claim must report BaseRevision==shaA2 (not stale baseSHA!).
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	shaB1 := strings.Repeat("b", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Evidence: "B1"})
	opRes, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: cardB.ID, ExpectedVersion: cardB.Version, Revision: shaB1,
	}, TechOpPolicy{MaxReviewRounds: 5})
	if err != nil {
		t.Fatal(err)
	}
	var op domain.RequestTechOp
	if err := json.Unmarshal(opRes.Body, &op); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimTechOpV44(t, s, proj.ID, op.ID, 5)
	if claimed.BaseRevision != shaA2 || claimed.TaskContract == nil || claimed.TaskContract.BaseRevision != shaA2 {
		t.Fatalf("expected candidate_review claim BaseRevision=%s (matched result base), got claim=%s contract=%+v", shaA2, claimed.BaseRevision, claimed.TaskContract)
	}
	// Untitled findings on two consecutive candidate_review FAILs must NOT trigger a repeat-stop (adversarial-6).
	if err := s.MarkTechOpBudgetConsumed(ctx, claimed.Op.ID, claimed.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, claimed.Op.ID, claimed.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusFailed, BudgetConsumed: true, ErrorCode: "review_failed", Summary: "1 gating",
		Findings: []domain.TechOpFinding{{Severity: "major", File: "internal/b.go", Line: 5, Title: "", Message: "Fails under load"}},
		Policy:   TechOpPolicy{MaxReviewRounds: 5},
	}); err != nil {
		t.Fatal(err)
	}
	cardB = mustReadCardForRepeatTest(t, s, req.ID, cardB.ID)
	shaB2 := strings.Repeat("c", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB2, Evidence: "B2",
	})
	runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, cardB, shaB2, "internal/b.go", "", 5)
	if bUnt := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, 5); bUnt.RepeatStop != nil {
		t.Fatalf("untitled candidate_review findings must NOT trigger repeat-stop: %+v", bUnt.RepeatStop)
	}
}

// Observable failure: advancing a card from review to testing increments
// card_version without inserting a new card_results row. When a candidate_review
// fails at testing (v1) and the developer later resubmits the SAME SHA as v2,
// resolveCardResultVersionForTechOpTx must keep the earlier failure bound to v1
// (card_version <= op.CardVersion) so the 2nd matching failure triggers a repeat
// stop (PriorResultVersion=1, ResultVersion=2) instead of being skipped as v2==v2.
func TestHistoricalCandidateReviewResultVersionBoundOnTestingAdvanceAndSameSHA(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "testing-same-sha.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "testing-same-sha-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Testing advance same-SHA repeat-stop", domain.RequestReviewPolicyMVP)
	card := mustAddTaskResultCard(t, s, req.ID, "Card T", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("a", 40))

	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	sha1 := strings.Repeat("1", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	// Advance review -> testing (bumps card_version without inserting a new card_results row).
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{State: "testing", ExpectedVersion: card.Version, Reason: "run candidate review in testing"})
	op1 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, card, sha1, "internal/auth.go", "Missing tenant authz check on delete", 5)
	card = mustReadCardForRepeatTest(t, s, req.ID, card.ID)

	// Resubmit the SAME SHA as v2 (card_version > op1.CardVersion) and fail with the same cause -> MUST repeat-stop!
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "testing", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha1, Evidence: "v2 same sha",
	})
	op2 := runOneFailedCandidateReviewOp(t, s, proj.ID, req.ID, card, sha1, "internal/auth.go", "Missing tenant authz check on delete", 5)
	b := mustReadCardReviewBudget(t, s, req.ID, card.ID, 5)
	if b.RepeatStop == nil || b.RepeatStop.PriorReviewID != op1.ID || b.RepeatStop.ReviewID != op2.ID ||
		b.RepeatStop.PriorResultVersion != 1 || b.RepeatStop.ResultVersion != 2 {
		t.Fatalf("expected repeat-stop linking v1 (%s) -> v2 (%s) across testing advance and same-SHA resubmit, got %+v", op1.ID, op2.ID, b.RepeatStop)
	}
}

func mustFindKanbanCardItem(t *testing.T, s *Store, projectID, cardID string, maxRounds int) KanbanTaskItem {
	t.Helper()
	rep, err := s.KanbanTasks(t.Context(), KanbanTasksQuery{
		ProjectID:              projectID,
		Closed:                 ClosedFilterAll,
		ProjectReviewMaxRounds: map[string]int{projectID: maxRounds},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range rep.Tasks {
		if it.CardID != nil && *it.CardID == cardID {
			return it
		}
	}
	t.Fatalf("card %s not found in KanbanTasks", cardID)
	return KanbanTaskItem{}
}

// Observable failure: with max_rounds=1, a passed v1 card_review exhausts the
// card's budget (1/1) without creating a block. If the coordinator requests
// rework and the developer resubmits the SAME SHA as v2, KanbanTasks retains
// v1 as LatestReview(state=passed) — without CurrentCandidatePassed=false, CLI
// and TUI would falsely suppress the owner exhaustion guidance for v2.
func TestKanbanReviewBudgetCurrentCandidatePassedInvalidatedOnSameSHAResubmit(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "kanban-stale-pass.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "kanban-stale-pass-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Stale pass after rework", domain.RequestReviewPolicyMVP)
	card := mustAddTaskResultCard(t, s, req.ID, "Card K", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("a", 40))

	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	sha1 := strings.Repeat("1", 40)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, card.ID, sha1, 1)

	itemV1 := mustFindKanbanCardItem(t, s, proj.ID, card.ID, 1)
	if itemV1.ReviewBudget == nil || !itemV1.ReviewBudget.Exhausted ||
		itemV1.ReviewBudget.CurrentCandidatePassed == nil || !*itemV1.ReviewBudget.CurrentCandidatePassed {
		t.Fatalf("expected v1 passed 1/1 to set Exhausted=true & CurrentCandidatePassed=true, got %+v", itemV1.ReviewBudget)
	}

	// Rework clears candidate revision -> CurrentCandidatePassed must become false.
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework v1",
	})
	itemRework := mustFindKanbanCardItem(t, s, proj.ID, card.ID, 1)
	if itemRework.ReviewBudget == nil || !itemRework.ReviewBudget.Exhausted ||
		itemRework.ReviewBudget.CurrentCandidatePassed == nil || *itemRework.ReviewBudget.CurrentCandidatePassed {
		t.Fatalf("expected rework to clear CurrentCandidatePassed, got %+v", itemRework.ReviewBudget)
	}

	// Resubmit SAME SHA as v2 -> LatestReview is still v1(passed), but CurrentCandidatePassed MUST be false!
	_ = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha1, Evidence: "v2 same sha",
	})
	itemV2 := mustFindKanbanCardItem(t, s, proj.ID, card.ID, 1)
	if itemV2.LatestReview == nil || itemV2.LatestReview.State != domain.RequestReviewPassed {
		t.Fatalf("expected LatestReview to retain historical v1 pass, got %+v", itemV2.LatestReview)
	}
	if itemV2.ReviewBudget == nil || !itemV2.ReviewBudget.Exhausted ||
		itemV2.ReviewBudget.ReviewRequired == nil || !*itemV2.ReviewBudget.ReviewRequired ||
		itemV2.ReviewBudget.CurrentCandidatePassed == nil || *itemV2.ReviewBudget.CurrentCandidatePassed {
		t.Fatalf("expected same-SHA v2 resubmission to keep Exhausted=true, ReviewRequired=true & CurrentCandidatePassed=false, got %+v", itemV2.ReviewBudget)
	}
}

// Observable failure: in review_mode=coordinator (review_required=false) with
// max_rounds=1, a passing optional candidate_review consumes 1/1 without any
// card_reviews rows. KanbanReviewBudgetSummary must project ReviewRequired=false
// so CLI/TUI do not falsely demand an owner review grant when acceptance is allowed.
func TestKanbanReviewBudgetOptionalCandidateReviewMarksReviewNotRequired(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "kanban-opt-review.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	optProj := mustCreateProject(t, s, "kanban-opt-review-proj")
	optReq := createStartedTaskResultRequestWithPolicy(t, s, optProj.ID, "Optional candidate review", domain.RequestReviewPolicyMVP)
	optCard := mustAddTaskResultCard(t, s, optReq.ID, "Optional Card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, optProj, optReq.ID, optCard.ID, strings.Repeat("a", 40))

	sha1 := strings.Repeat("1", 40)
	optCard = mustMoveTaskResultCard(t, s, optReq.ID, optCard.ID, optCard.ID, RequestInput{State: "development", ExpectedVersion: optCard.Version})
	optCard = mustMoveTaskResultCard(t, s, optReq.ID, optCard.ID, optCard.ID, RequestInput{State: "review", ExpectedVersion: optCard.Version, Revision: sha1, Evidence: "opt v1"})
	opRes, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.Coordinator, RequestID: optReq.ID, CardID: optCard.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		Kind: domain.TechOpKindCandidateReview, CardID: optCard.ID, ExpectedVersion: optCard.Version, Revision: sha1,
	}, TechOpPolicy{MaxReviewRounds: 1})
	if err != nil {
		t.Fatal(err)
	}
	var op domain.RequestTechOp
	if err := json.Unmarshal(opRes.Body, &op); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimTechOpV44(t, s, optProj.ID, op.ID, 1)
	if err := s.MarkTechOpBudgetConsumed(ctx, claimed.Op.ID, claimed.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, claimed.Op.ID, claimed.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, BudgetConsumed: true, Summary: "0 gating",
		Policy: TechOpPolicy{MaxReviewRounds: 1},
	}); err != nil {
		t.Fatal(err)
	}
	optItem := mustFindKanbanCardItem(t, s, optProj.ID, optCard.ID, 1)
	if optItem.ReviewBudget == nil || !optItem.ReviewBudget.Exhausted ||
		optItem.ReviewBudget.ReviewRequired == nil || *optItem.ReviewBudget.ReviewRequired {
		t.Fatalf("expected optional candidate_review 1/1 to set Exhausted=true & ReviewRequired=false, got %+v", optItem.ReviewBudget)
	}
}

// Observable failure: in a revmux-enabled task_result_v1 request containing both
// Git and artifact cards, Kanban must NOT copy req.ReviewRequired=true onto the
// artifact card (which revmux rejects and acceptance allows without review).
func TestKanbanReviewBudgetSkipsArtifactCardInRevmuxMixedRequest(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "kanban-mixed-artifact.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "kanban-mixed-artifact-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Mixed git and artifact", domain.RequestReviewPolicyMVP)
	gitCard := mustAddTaskResultCard(t, s, req.ID, "Git Card", nil, nil)
	artCard := mustAddTaskResultCard(t, s, req.ID, "Artifact Card", nil, &domain.TaskSpec{
		DeliverableKind:    domain.DeliverableKindArtifact,
		DeliveryTarget:     domain.DeliveryTargetLocal,
		ExpectedResult:     "Structured JSON report",
		AcceptanceCriteria: "valid JSON",
		VerificationMethod: "schema check",
	})
	artCard = mustMoveTaskResultCard(t, s, req.ID, artCard.ID, artCard.ID, RequestInput{State: "development", ExpectedVersion: artCard.Version})
	artCard = mustMoveTaskResultCard(t, s, req.ID, artCard.ID, artCard.ID, RequestInput{
		State: "review", ExpectedVersion: artCard.Version,
		ArtifactContent: `{"ok":true}`, ArtifactMediaType: "application/json", Evidence: "validated",
	})

	gitItem := mustFindKanbanCardItem(t, s, proj.ID, gitCard.ID, 5)
	if gitItem.ReviewBudget == nil || gitItem.ReviewBudget.ReviewRequired == nil || !*gitItem.ReviewBudget.ReviewRequired {
		t.Fatalf("expected git card in revmux project to have ReviewRequired=true, got %+v", gitItem.ReviewBudget)
	}
	artItem := mustFindKanbanCardItem(t, s, proj.ID, artCard.ID, 5)
	if artItem.ReviewBudget != nil {
		t.Fatalf("expected artifact card in revmux project to omit mandatory ReviewBudget, got %+v", artItem.ReviewBudget)
	}
}

// Observable failure: if a card passes a task-scope review on v1/sha1 and then
// gets a newer degraded round on the same v1/sha1 while rounds remain, budget
// must treat the newer degraded round as superseding the earlier pass and keep
// request_review available for explicit --retry-of recovery.
func TestCardReviewBudgetDegradedRoundSupersedesEarlierPass(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "degraded-supersedes-pass.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	proj := mustCreateRevmuxProject(t, s, "deg-pass-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Degraded supersedes pass", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Upstream A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Child B", []string{cardA.ID}, nil)
	baseSHA := strings.Repeat("a", 40)
	shaA1 := strings.Repeat("1", 40)
	if _, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO request_pinned_bases(request_id,base_revision,repo_common_dir,created_at) VALUES(?,?,?,?)`,
		req.ID, baseSHA, filepath.Join(proj.RootPath, ".git"), "2027-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, shaA1)

	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "A1"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, cardA.ID, shaA1, 5)
	mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "A1 ok"})

	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	shaB1 := strings.Repeat("b", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Evidence: "B1"})
	runOnePassedCardReview(t, s, proj.ID, req.ID, cardB.ID, shaB1, 5)
	if bPass := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, 5); slices.Contains(bPass.AvailableActions, "request_review") {
		t.Fatalf("passed latest round should suppress request_review until new scope/version: %+v", bPass.AvailableActions)
	}

	// Request chain-scope review on same v1/shaB1 -> finishes degraded below limit (2/5).
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-request-review", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), RequestInput{
		Revision: shaB1, Verification: "chain check", ReviewScope: domain.CardReviewScopeChain,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err != nil {
		t.Fatalf("request chain-scope card review: %v", err)
	}
	mustClaimAndFinishCardReview(t, s, proj.ID, cardB.ID, 5, ReviewFinish{
		State:      domain.RequestReviewDegraded,
		GatePassed: false,
		StopReason: "peer degraded",
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"adversarial"}},
	})
	bDeg := mustReadCardReviewBudget(t, s, req.ID, cardB.ID, 5)
	if !slices.Contains(bDeg.AvailableActions, "request_review") {
		t.Fatalf("degraded round after earlier pass must keep request_review available for retry, got actions=%v unavailable=%v",
			bDeg.AvailableActions, bDeg.UnavailableReasons)
	}
}
