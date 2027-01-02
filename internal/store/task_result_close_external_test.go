package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustIdleAllACPAssignmentsForTest(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), `UPDATE acp_assignments
 SET phase='idle', claim='', directed=0, consumed=wake, setup_retry_after_ms=NULL
 WHERE request_id=?`, reqID); err != nil {
		t.Fatalf("idle acp assignments: %v", err)
	}
}

func mustAdvanceCardAndFailReview(t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, sha string, maxRounds int) (domain.RequestCard, domain.CardReview) {
	t.Helper()
	if card.State == "planned" {
		card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
		card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha, Evidence: "submit " + sha[:8]})
	} else {
		card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework before " + sha[:8]})
		card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha, Evidence: "resubmit " + sha[:8]})
	}
	rv := mustFinishOneCardReviewWithTelemetry(t, s, projID, reqID, card.ID, sha, domain.RequestReviewFailed, 1, maxRounds, nil)
	return card, rv
}

func mustSetupExhaustedGrantedLocalReworkCardForTest(t *testing.T, s *Store, proj domain.Project, reqID string, card domain.RequestCard, baseMax int) (domain.RequestCard, domain.CardReview, domain.CardReview) {
	t.Helper()
	ctx := t.Context()
	// Match #108/#109 verbatim: v1 submitted without a server review, then v2..v6 fail rounds 1..5,
	// v7 fails granted round 6 (6/6), and v8 is resubmitted pending_review under local_rework.
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: strings.Repeat("0", 39) + "1", Evidence: "v1 without server round"})
	var rvPrev, rvLast domain.CardReview
	for round := 1; round <= baseMax; round++ {
		sha := strings.Repeat(strconv.Itoa(round), 40)
		card, rvLast = mustAdvanceCardAndFailReview(t, s, proj.ID, reqID, card, sha, baseMax)
	}
	bBeforeGrant := mustReadCardReviewBudget(t, s, reqID, card.ID, baseMax)
	if !bBeforeGrant.Exhausted || bBeforeGrant.CurrentReviewBlockEventID == "" {
		t.Fatalf("expected exhausted blocked card after %d rounds, got %+v", baseMax, bBeforeGrant)
	}
	// Rework to v7 under local_rework, then grant +1 via card-review-continue and fail round 6 (6/6)!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rvLast.ID, ExpectedBlockEventID: bBeforeGrant.CurrentReviewBlockEventID, Reason: "prepare grant revision",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: baseMax}}); err != nil {
		t.Fatalf("card-review-pause before grant: %v", err)
	}
	bPaused := mustReadCardReviewBudget(t, s, reqID, card.ID, baseMax)
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix for grant round"})
	shaGrant := strings.Repeat("a", 40)
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaGrant, Evidence: "v7 grant candidate"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		ExpectedReviewID:      rvLast.ID,
		ExpectedPauseID:       bPaused.Pause.PauseID,
		ExpectedResultVersion: int64(baseMax + 2),
		Revision:              shaGrant,
		Verification:          "verify grant round",
		Reason:                "grant +1 round",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: baseMax}}); err != nil {
		t.Fatalf("card-review-continue: %v", err)
	}
	work, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 4, ReviewMaxRounds: baseMax})
	if err != nil || work == nil || work.Review == nil || work.Review.CardID != card.ID {
		t.Fatalf("claim granted round: work=%+v err=%v", work, err)
	}
	rvPrev = rvLast
	rvLast, err = s.FinishCardReview(ctx, work.Review, ReviewFinish{
		State: domain.RequestReviewFailed, GatePassed: false, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID: "f-grant", File: "internal/final.go", Line: 10, Severity: "major", Title: "Still failing on grant round",
		}},
	}, baseMax)
	if err != nil {
		t.Fatalf("finish granted round: %v", err)
	}
	if rvLast.ResultVersion != int64(baseMax+2) {
		t.Fatalf("expected round 6 on result_version=%d, got %d", baseMax+2, rvLast.ResultVersion)
	}
	// Pause again in local_rework (clears active block), rework + resubmit v8 pending_review -> emits review_candidate_ready.
	bAfterGrant := mustReadCardReviewBudget(t, s, reqID, card.ID, baseMax)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rvLast.ID, ExpectedBlockEventID: bAfterGrant.CurrentReviewBlockEventID, Reason: "local rework after 6/6",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: baseMax}}); err != nil {
		t.Fatalf("card-review-pause after 6/6: %v", err)
	}
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionRework, Reason: "post-6/6 local rework"})
	shaFinalCand := strings.Repeat("b", 40)
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaFinalCand, Evidence: "v8 pending_review"})
	if card.ResultState == nil || card.ResultState.LatestResultVersion != int64(baseMax+3) {
		t.Fatalf("expected latest result_version=%d (v8), got %+v", baseMax+3, card.ResultState)
	}
	mustIdleAllACPAssignmentsForTest(t, s, reqID)
	return card, rvPrev, rvLast
}

func assertCloseExtErrCode(t *testing.T, err error, wantCode, label string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error %q, got nil", label, wantCode)
	}
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != wantCode {
		t.Fatalf("%s: expected domain error %q, got %v", label, wantCode, err)
	}
}

// Observable failure (LM-CLOSE-109): on task_result_v1, a single-card request
// with 6/6 exhausted rounds (base 5 + 1 owner grant), latest round failed on v7,
// v8 pending_review under local_rework pause, idle with no active block, and
// recorded external completion on an external SHA distinct from v7 and v8 MUST
// close cleanly via close-external --expected-review-id <r6>, preserving r6 as
// failed, keeping Result=nil and flow unit open (no auto-delivery), clearing
// card_review_pauses, and replaying idempotently.
func TestTaskResultCloseExternalReviewLimitExactScenario109(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-close-ext-109.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-close-109")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "LM-CLOSE-109 reproduction", domain.RequestReviewPolicyStrict)
	card := mustAddTaskResultCard(t, s, req.ID, "Card 109", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("0", 40))

	const baseMax = 5
	card, rv5, rv6 := mustSetupExhaustedGrantedLocalReworkCardForTest(t, s, proj, req.ID, card, baseMax)

	// External completion SHA differs from BOTH v6 (shaGrant 'a'*40) and v7 (shaFinalCand 'b'*40).
	extSHA := strings.Repeat("e", 40)
	humanSrc := string(domain.ExternalAssistanceHuman)
	if _, err := s.RecordExternalCompletion(ctx, req.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: extSHA, AssistanceSource: &humanSrc,
	}); err != nil {
		t.Fatalf("RecordExternalCompletion: %v", err)
	}

	// Negative checks before closing: stale r5 and mismatched external revision.
	assertCloseExtErrCode(t, func() error {
		_, e := s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
			Reason: "stale round", Revision: extSHA, ExpectedReviewID: rv5.ID,
		}, &ReviewPolicy{MaxRounds: baseMax})
		return e
	}(), "conflict", "stale round r5")
	assertCloseExtErrCode(t, func() error {
		_, e := s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
			Reason: "mismatched revision", Revision: strings.Repeat("9", 40), ExpectedReviewID: rv6.ID,
		}, &ReviewPolicy{MaxRounds: baseMax})
		return e
	}(), "conflict", "mismatched external revision")

	// Closing with policy==nil MUST also succeed (resolveCardBudgetBaseMaxRoundsTx restores 6-1=5, 5+1=6).
	closeKey := uuid.NewV4().String()
	closeIn := CloseExternalRequestInput{
		Reason: "Merged externally after 6/6 review limit", Revision: extSHA, ExpectedReviewID: rv6.ID,
	}
	res, err := s.CloseExternalRequest(ctx, req.ID, closeKey, closeIn)
	if err != nil {
		t.Fatalf("CloseExternalRequest on 6/6 task_result_v1 card failed: %v", err)
	}
	var closure domain.ExternalRequestClosure
	if err := json.Unmarshal(res.Body, &closure); err != nil {
		t.Fatal(err)
	}
	if closure.ReviewID != rv6.ID || closure.Revision != extSHA || closure.FlowOutcomeAtClose != "open" || closure.FlowCancelled {
		t.Fatalf("unexpected closure receipt: %+v", closure)
	}
	// Idempotent replay returns identical receipt.
	replay, err := s.CloseExternalRequest(ctx, req.ID, closeKey, closeIn)
	if err != nil || string(replay.Body) != string(res.Body) {
		t.Fatalf("idempotent replay mismatch: err=%v got=%s want=%s", err, replay.Body, res.Body)
	}

	assertClosedExternal109Postconditions(t, s, req.ID, card.ID, rv6.ID, extSHA)
}

func assertClosedExternal109Postconditions(t *testing.T, s *Store, reqID, cardID, rv6ID, extSHA string) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	afterReq, err := loadWorkRequestTx(ctx, tx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReq.State != domain.RequestClosedExternal || afterReq.Result != nil ||
		afterReq.ExternalClosure == nil || afterReq.ExternalClosure.ReviewID != rv6ID || afterReq.ExternalClosure.Revision != extSHA {
		t.Fatalf("unexpected request state after close-external: %+v", afterReq)
	}
	revs, err := loadCardReviewsTx(ctx, tx, reqID, cardID)
	if err != nil || len(revs) != 6 || revs[5].State != domain.RequestReviewFailed {
		t.Fatalf("r6 must remain failed (never rewritten to passed), got err=%v len=%d last=%+v", err, len(revs), revs)
	}
	pause, err := loadCardReviewPauseTx(ctx, tx, cardID)
	if err != nil || pause != nil {
		t.Fatalf("card_review_pauses must be cleared on close-external, got pause=%+v err=%v", pause, err)
	}
	unit, hasUnit, err := loadFlowUnitByRequestTx(ctx, tx, reqID)
	if err != nil || !hasUnit || unit.Outcome != domain.FlowOutcomeOpen {
		t.Fatalf("flow unit must remain open (no auto-delivery), got has=%v unit=%+v err=%v", hasUnit, unit, err)
	}
}

func mustRecordExtCompletionForTest(t *testing.T, s *Store, reqID, sha string) {
	t.Helper()
	src := string(domain.ExternalAssistanceHuman)
	if _, err := s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: sha, AssistanceSource: &src,
	}); err != nil {
		t.Fatalf("RecordExternalCompletion(%s): %v", reqID, err)
	}
}

func mustSetupSingleExhaustedCard2of2(t *testing.T, s *Store, proj domain.Project, goal string, policy string) (domain.Request, domain.RequestCard, domain.CardReview, string) {
	t.Helper()
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, goal, policy)
	card := mustAddTaskResultCard(t, s, req.ID, "Target card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, strings.Repeat("0", 40))
	card, _ = mustAdvanceCardAndFailReview(t, s, proj.ID, req.ID, card, strings.Repeat("1", 40), 2)
	card, rv2 := mustAdvanceCardAndFailReview(t, s, proj.ID, req.ID, card, strings.Repeat("2", 40), 2)
	b := mustReadCardReviewBudget(t, s, req.ID, card.ID, 2)
	if _, err := s.MutateRequestVerified(t.Context(), RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv2.ID, ExpectedBlockEventID: b.CurrentReviewBlockEventID, Reason: "unblock for close-external test",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err != nil {
		t.Fatalf("pause card: %v", err)
	}
	mustIdleAllACPAssignmentsForTest(t, s, req.ID)
	extSHA := strings.Repeat("f", 40)
	mustRecordExtCompletionForTest(t, s, req.ID, extSHA)
	return req, card, rv2, extSHA
}

// Observable failure: close-external --expected-review-id on task_result_v1
// MUST reject unexhausted budgets (both 1/2 and elevated live policy 2/5),
// foreign review IDs, active work (running/queued ACP, active card_reviews,
// active card_acceptance_runs, in_progress/unknown card_deliveries, blocked
// assignment, open decision), active repeat-stops (even if assignment is idle),
// passed latest rounds, and already-accepted target cards.
func TestTaskResultCloseExternalReviewLimitRefusals(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-close-ext-refusals.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-refusals")
	req, card, rv2, extSHA := mustSetupSingleExhaustedCard2of2(t, s, proj, "Refusals target", domain.RequestReviewPolicyStrict)
	otherReq, _, otherRV, _ := mustSetupSingleExhaustedCard2of2(t, s, proj, "Foreign request", domain.RequestReviewPolicyStrict)
	_ = otherReq
	pol2 := &ReviewPolicy{MaxRounds: 2}
	tryClose := func(revID string, pol *ReviewPolicy) error {
		_, e := s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
			Reason: "attempt close", Revision: extSHA, ExpectedReviewID: revID,
		}, pol)
		return e
	}

	assertCloseExtErrCode(t, tryClose(rv2.ID, &ReviewPolicy{MaxRounds: 5}), "conflict", "elevated live policy 2/5")
	assertCloseExtErrCode(t, tryClose(otherRV.ID, pol2), "conflict", "foreign review_id from other request")
	assertCloseExtErrCode(t, tryClose(uuid.NewV4().String(), pol2), "conflict", "unknown review_id")

	// Unexhausted 2/3 when an extra +1 grant exists on the card.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO card_review_grants(id,request_id,card_id,grant_no,extra_rounds,target_result_version,target_revision,reason,granted_by,review_id,granted_at)
 VALUES(?,?,?,1,1,2,?,'grant','owner',?,'2027-01-02T00:00:00Z')`,
		uuid.NewV4().String(), req.ID, card.ID, strings.Repeat("2", 40), rv2.ID); err != nil {
		t.Fatal(err)
	}
	assertCloseExtErrCode(t, tryClose(rv2.ID, pol2), "conflict", "unexhausted 2/3 after grant")
	if _, err := s.db.ExecContext(ctx, `DELETE FROM card_review_grants WHERE card_id=?`, card.ID); err != nil {
		t.Fatal(err)
	}

	assertCloseExternalActiveWorkRefusals(t, s, proj.ID, req.ID, card.ID, rv2.ID, pol2, tryClose)
	assertCloseExternalRepeatStopAndPassedRefusals(t, s, proj)
}

func assertCloseExternalActiveWorkRefusals(
	t *testing.T, s *Store, projID, reqID, cardID, rvID string, pol *ReviewPolicy, tryClose func(string, *ReviewPolicy) error,
) {
	t.Helper()
	ctx := t.Context()

	// Active blocked assignment must use --block-event-id.
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?`, reqID, cardID); err != nil {
		t.Fatal(err)
	}
	assertCloseExtErrCode(t, tryClose(rvID, pol), "conflict", "blocked assignment")
	mustIdleAllACPAssignmentsForTest(t, s, reqID)

	// Pending scheduled wake.
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET wake=consumed+1 WHERE request_id=? AND participant='coordinator'`, reqID); err != nil {
		t.Fatal(err)
	}
	assertCloseExtErrCode(t, tryClose(rvID, pol), "conflict", "pending scheduled wake")
	mustIdleAllACPAssignmentsForTest(t, s, reqID)

	// Active card_acceptance_runs.
	runID := seedCardAcceptanceRunRowForTest(t, s, projID, reqID, cardID, 2, strings.Repeat("2", 40), domain.AcceptanceCheckRunning, s.acpNow(), s.acpNow(), s.acpNow().Add(0), "")
	if _, err := s.db.ExecContext(ctx, `UPDATE card_acceptance_runs SET finished_at='' WHERE id=?`, runID); err != nil {
		t.Fatal(err)
	}
	assertCloseExtErrCode(t, tryClose(rvID, pol), "conflict", "active card_acceptance_run")
	if _, err := s.db.ExecContext(ctx, `DELETE FROM card_acceptance_runs WHERE id=?`, runID); err != nil {
		t.Fatal(err)
	}

	// Active / unknown card_deliveries.
	for _, state := range []string{"in_progress", "unknown"} {
		delID := uuid.NewV4().String()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO card_deliveries(
 id,request_id,card_id,result_version,project_id,idempotency_key,request_path,request_hash,
 action,target_branch,verified_revision,base_revision,branch,state,version,attempt_count,
 active_attempt_id,created_at,updated_at
) VALUES(?,?,?,2,?,?,'/p','h','create_pull_request','main',?,?,?,?,1,1,'','2027-01-02T00:00:00Z','2027-01-02T00:00:00Z')`,
			delID, reqID, cardID, projID, uuid.NewV4().String(), strings.Repeat("2", 40), strings.Repeat("0", 40), "artel/task/"+cardID, state); err != nil {
			t.Fatal(err)
		}
		assertCloseExtErrCode(t, tryClose(rvID, pol), "conflict", "card_delivery state="+state)
		if _, err := s.db.ExecContext(ctx, `DELETE FROM card_deliveries WHERE id=?`, delID); err != nil {
			t.Fatal(err)
		}
	}

	// Open owner decision.
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "ask", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Question: "Pick option?", Scope: "scope", Options: []string{"A", "B"}, Recommendation: "A",
	}); err != nil {
		t.Fatal(err)
	}
	assertCloseExtErrCode(t, tryClose(rvID, pol), "conflict", "open owner decision")
}

func assertCloseExternalRepeatStopAndPassedRefusals(t *testing.T, s *Store, proj domain.Project) {
	t.Helper()
	ctx := t.Context()

	// 1. Active repeat-stop MUST reject --expected-review-id even if acp_assignments was forced idle!
	reqStop := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Repeat-stop refusal", domain.RequestReviewPolicyMVP)
	cardStop := mustAddTaskResultCard(t, s, reqStop.ID, "Stop card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, reqStop.ID, cardStop.ID, strings.Repeat("0", 40))
	const grounded = "Criterion: confirmed_shortage_only\nMechanism: serial_cardinality_tokenization\nEffect: ambiguous_item_classified_as_confirmed_shortage\n"
	cardStop = mustMoveTaskResultCard(t, s, reqStop.ID, cardStop.ID, cardStop.ID, RequestInput{State: "development", ExpectedVersion: cardStop.Version})
	cardStop = mustMoveTaskResultCard(t, s, reqStop.ID, cardStop.ID, cardStop.ID, RequestInput{State: "review", ExpectedVersion: cardStop.Version, Revision: strings.Repeat("1", 40), Evidence: "v1"})
	_ = runFailedCardReviewWithFindings(t, s, proj.ID, reqStop.ID, cardStop.ID, strings.Repeat("1", 40), []domain.RequestReviewFinding{{ID: "f1", File: "a.go", Line: 1, Severity: "major", Title: "V1", Body: grounded}}, 2)
	cardStop = mustMoveTaskResultCard(t, s, reqStop.ID, domain.Coordinator, cardStop.ID, RequestInput{State: "review", ExpectedVersion: cardStop.Version, ReviewAction: domain.CardReviewActionRework, Reason: "r1"})
	cardStop = mustMoveTaskResultCard(t, s, reqStop.ID, cardStop.ID, cardStop.ID, RequestInput{State: "review", ExpectedVersion: cardStop.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: strings.Repeat("2", 40), Evidence: "v2"})
	rvStop := runFailedCardReviewWithFindings(t, s, proj.ID, reqStop.ID, cardStop.ID, strings.Repeat("2", 40), []domain.RequestReviewFinding{{ID: "f2", File: "b.go", Line: 2, Severity: "major", Title: "V2", Body: grounded}}, 2)
	if bStop := mustReadCardReviewBudget(t, s, reqStop.ID, cardStop.ID, 2); bStop.RepeatStop == nil {
		t.Fatalf("expected active repeat-stop on last round 2/2, got %+v", bStop)
	}
	mustIdleAllACPAssignmentsForTest(t, s, reqStop.ID)
	extSHA := strings.Repeat("d", 40)
	mustRecordExtCompletionForTest(t, s, reqStop.ID, extSHA)
	_, err := s.CloseExternalRequestWithPolicy(ctx, reqStop.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "bypass repeat stop", Revision: extSHA, ExpectedReviewID: rvStop.ID,
	}, &ReviewPolicy{MaxRounds: 2})
	assertCloseExtErrCode(t, err, "conflict", "active repeat-stop must refuse expected_review_id even when idle")

	// 2. Passed latest card_reviews round MUST reject --expected-review-id!
	reqPass := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Passed review refusal", domain.RequestReviewPolicyStrict)
	cardPass := mustAddTaskResultCard(t, s, reqPass.ID, "Pass card", nil, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, reqPass.ID, cardPass.ID, strings.Repeat("0", 40))
	cardPass = mustMoveTaskResultCard(t, s, reqPass.ID, cardPass.ID, cardPass.ID, RequestInput{State: "development", ExpectedVersion: cardPass.Version})
	cardPass = mustMoveTaskResultCard(t, s, reqPass.ID, cardPass.ID, cardPass.ID, RequestInput{State: "review", ExpectedVersion: cardPass.Version, Revision: strings.Repeat("3", 40), Evidence: "v1"})
	rvPass := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, reqPass.ID, cardPass.ID, strings.Repeat("3", 40), domain.RequestReviewPassed, 0, 1, nil)
	mustIdleAllACPAssignmentsForTest(t, s, reqPass.ID)
	mustRecordExtCompletionForTest(t, s, reqPass.ID, extSHA)
	_, err = s.CloseExternalRequestWithPolicy(ctx, reqPass.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "close passed review", Revision: extSHA, ExpectedReviewID: rvPass.ID,
	}, &ReviewPolicy{MaxRounds: 1})
	assertCloseExtErrCode(t, err, "conflict", "passed latest review round")
}

// Observable failure: on multi-card task_result_v1 requests, close-external
// --expected-review-id MUST refuse while ANY sibling card is unfinished
// (planned, review, pull_request awaiting MR publication, or done with stale
// accepted version), and MUST succeed once all sibling cards satisfy
// cardDeliverySatisfiedForClose, including when budget_consumed=1
// candidate_review tech-op rounds contribute to exhausting the target card's
// review budget (while rejecting the tech-op ID itself as expected_review_id).
func TestTaskResultCloseExternalSiblingCardsAndCandidateReviewBudget(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-close-ext-siblings.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-siblings")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Sibling and candidate_review budget", domain.RequestReviewPolicyStrict)
	target := mustAddTaskResultCard(t, s, req.ID, "Exhausted card", nil, nil)
	sibMR := mustAddTaskResultCard(t, s, req.ID, "MR sibling", nil, &domain.TaskSpec{
		ExpectedResult: "mr fix", AcceptanceCriteria: "passes", VerificationMethod: "revmux",
		DeliverableKind: domain.DeliverableKindGit, DeliveryTarget: domain.DeliveryTargetMR,
	})
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, target.ID, strings.Repeat("0", 40))
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, sibMR.ID, strings.Repeat("0", 40))

	// Target runs 1 final card_review (failed) + 1 budget_consumed=1 candidate_review tech-op -> 2/2 exhausted!
	target, rv1 := mustAdvanceCardAndFailReview(t, s, proj.ID, req.ID, target, strings.Repeat("1", 40), 2)
	techOpID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_tech_ops(
 id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,
 claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,
 created_at,started_at,finished_at,updated_at
) VALUES(?,?,?,?,?,'candidate_review',1,'hybrid','v1','','failed',1,'cand failed','[]','review_failed','','','2027-01-02T00:00:00Z','2027-01-02T00:00:01Z','2027-01-02T00:01:00Z','2027-01-02T00:01:00Z')`,
		techOpID, req.ID, target.ID, target.Version, strings.Repeat("1", 40)); err != nil {
		t.Fatal(err)
	}
	mustIdleAllACPAssignmentsForTest(t, s, req.ID)
	extSHA := strings.Repeat("c", 40)
	mustRecordExtCompletionForTest(t, s, req.ID, extSHA)
	pol2 := &ReviewPolicy{MaxRounds: 2}

	// Sibling still planned -> MUST refuse!
	_, err = s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "sibling planned", Revision: extSHA, ExpectedReviewID: rv1.ID,
	}, pol2)
	assertCloseExtErrCode(t, err, "conflict", "unfinished planned sibling")

	// Move MR sibling through review pass + local accept -> pull_request (awaiting_publish_approval) -> MUST still refuse!
	sibMR = mustMoveTaskResultCard(t, s, req.ID, sibMR.ID, sibMR.ID, RequestInput{State: "development", ExpectedVersion: sibMR.Version})
	sibMR = mustMoveTaskResultCard(t, s, req.ID, sibMR.ID, sibMR.ID, RequestInput{State: "review", ExpectedVersion: sibMR.Version, Revision: strings.Repeat("5", 40), Evidence: "sib v1"})
	_ = mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, sibMR.ID, strings.Repeat("5", 40), domain.RequestReviewPassed, 0, 2, nil)
	sibMR = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, sibMR.ID, RequestInput{State: "review", ExpectedVersion: sibMR.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept mr sibling locally"})
	if sibMR.State != "pull_request" {
		t.Fatalf("expected MR sibling in pull_request, got %s", sibMR.State)
	}
	mustIdleAllACPAssignmentsForTest(t, s, req.ID)
	_, err = s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "sibling pull_request", Revision: extSHA, ExpectedReviewID: rv1.ID,
	}, pol2)
	assertCloseExtErrCode(t, err, "conflict", "unpublished pull_request MR sibling")

	// Mark MR sibling done but NOT published yet (cardDeliverySatisfiedForClose must STILL refuse!).
	if _, err := s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, sibMR.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "sibling done but unpublished MR", Revision: extSHA, ExpectedReviewID: rv1.ID,
	}, pol2)
	assertCloseExtErrCode(t, err, "conflict", "done MR sibling without published publication_state")

	// Now mark MR sibling published (satisfied for close):
	// 1) Tech-op ID MUST STILL be rejected strictly by CAS (not masked by unfinished sibling!).
	if _, err := s.db.ExecContext(ctx, `UPDATE card_result_state SET publication_state=? WHERE card_id=?`, domain.CardPublicationStatePublished, sibMR.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "tech op id after sibling satisfied", Revision: extSHA, ExpectedReviewID: techOpID,
	}, pol2)
	assertCloseExtErrCode(t, err, "conflict", "candidate_review tech-op ID rejected strictly by CAS")

	// 2) Exact final card_reviews ID MUST succeed!
	res, err := s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "close after MR sibling published and target 2/2 via candidate_review", Revision: extSHA, ExpectedReviewID: rv1.ID,
	}, pol2)
	if err != nil {
		t.Fatalf("expected close-external to succeed once sibling satisfied and target 2/2 (1 card_review + 1 candidate_review), got %v", err)
	}
	var closure domain.ExternalRequestClosure
	if err := json.Unmarshal(res.Body, &closure); err != nil || closure.ReviewID != rv1.ID {
		t.Fatalf("unexpected closure body: %s err=%v", res.Body, err)
	}
}
