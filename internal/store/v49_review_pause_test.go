package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestV49MigrationUpgradeRollbackSequenceAndDeliveries(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v49-migrate.sqlite")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	proj, req, evID := seedDowngradedV48DBForV49Test(t, dbPath, now)

	// Broken v49 DDL rolls back atomically to v48.
	assertBrokenV49RollsBackToV48(t, dbPath)

	// Clean v48 -> v49 upgrade preserves events, confirmed deliveries, high-water seq, and FK integrity.
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v48->v49: %v", err)
	}
	assertV49UpgradedIntegrityAndHighWaterSeq(t, upgraded, proj.ID, req.ID, evID, now)

	// Future schemaVersion+1 fails closed.
	if _, err := upgraded.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = upgraded.Close()
	if future, err := Open(ctx, dbPath); err == nil {
		_ = future.Close()
		t.Fatal("expected fail-closed error on future schema version")
	}
}

func seedDowngradedV48DBForV49Test(t *testing.T, dbPath, now string) (domain.Project, domain.Request, string) {
	t.Helper()
	ctx := t.Context()
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateProject(t, s, "v49-proj")
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Migrate v48 to v49 preserving sequence and deliveries", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	evID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(7,?,?,?,?,?,'{"block_source":"acp","participant":"coordinator"}')`,
		evID, req.ID, proj.ID, domain.RequestEventWorkBlocked, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name='request_events';
 INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', 25);`); err != nil {
		t.Fatal(err)
	}
	instID, err := s.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmRequestEventDelivery(ctx, evID, uuid.NewV4().String(), ConfirmEventDeliveryInput{
		Consumer: "leadmes", InstanceID: instID, DeliveryRef: "tg-42",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE request_review_pauses;
ALTER TABLE request_events RENAME TO request_events_tmp;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsV41Schema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_tmp ORDER BY seq;
DROP TABLE request_events_tmp;
DELETE FROM sqlite_sequence WHERE name='request_events';
INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', 25);
PRAGMA user_version=48;`); err != nil {
		t.Fatalf("downgrade to v48: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return proj, req, evID
}

func assertBrokenV49RollsBackToV48(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	orig := v49Schema
	v49Schema = orig + "\nBROKEN V49 DDL;"
	broken, err := Open(ctx, dbPath)
	v49Schema = orig
	if err == nil {
		_ = broken.Close()
		t.Fatal("broken v49 migration succeeded")
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	var ver, tblCount int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 48 {
		t.Fatalf("rolled back version=%d want 48 (err=%v)", ver, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='request_review_pauses'").Scan(&tblCount); err != nil || tblCount != 0 {
		t.Fatalf("partial request_review_pauses left behind: %d (%v)", tblCount, err)
	}
}

func assertV49UpgradedIntegrityAndHighWaterSeq(t *testing.T, upgraded *Store, projectID, reqID, evID, now string) {
	t.Helper()
	ctx := t.Context()
	var ver int
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d (err=%v)", ver, schemaVersion, err)
	}
	fkRows, err := upgraded.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("foreign_key_check failed after v49 upgrade")
	}
	_ = fkRows.Close()

	delPage, err := upgraded.ListRequestEventDeliveries(ctx, RequestEventDeliveryQuery{
		Consumer: "leadmes", State: domain.EventDeliveryStateConfirmed,
	})
	if err != nil || len(delPage.Deliveries) != 1 || delPage.Deliveries[0].EventID != evID || delPage.Deliveries[0].DeliveryRef != "tg-42" {
		t.Fatalf("confirmed deliveries not preserved: %+v err=%v", delPage, err)
	}
	tx, err := upgraded.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID: uuid.NewV4().String(), Kind: domain.RequestEventReviewCandidateReady,
		RequestID: reqID, ProjectID: projectID, OccurredAt: now,
		Revision: strings.Repeat("a", 40), CardVersions: []string{uuid.NewV4().String() + "@3"},
		ReviewID: uuid.NewV4().String(), ConsumedRounds: 6, EffectiveMaxRounds: 6,
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert review_candidate_ready after v49 upgrade: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	evPage, err := upgraded.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil || len(evPage.Events) != 2 || evPage.Events[0].Seq != 7 || evPage.Events[1].Seq != 26 ||
		evPage.Events[1].Kind != domain.RequestEventReviewCandidateReady || evPage.Events[1].ConsumedRounds != 6 {
		t.Fatalf("unexpected events after v49 upgrade: %+v err=%v", evPage, err)
	}
}

// TestV49ReviewPauseD2D5ScenarioThroughRealClaimAndFinish reproduces the #96
// D2-D5 scenario end-to-end through real ClaimACP -> StartACPPrompt ->
// MutateRequestVerified -> FinishACPWithObservation across 4 new SHAs,
// verifying: 1 pause decision (atomically answering a review_id-bound decision
// without waking coordinator), 4 review_candidate_ready events, 0 repeated asks,
// 0 no_handoff / unsolicited coordinator claims, restart survival without
// duplicate emission, D6 product-decision isolation, and explicit review-continue.
func TestV49ReviewPauseD2D5ScenarioThroughRealClaimAndFinish(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v49-d2d5.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	s.acpClock = func() time.Time { return now }

	proj := mustCreateRevmuxProject(t, s, "inspect-v49")
	req, card, ws := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	if b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy); !b0.Exhausted || b0.CurrentReviewBlockEventID == "" {
		t.Fatalf("expected exhausted review-blocked budget, got %+v", b0)
	}

	pauseOut := enterLocalReworkWithAtomicD1Answer(t, s, proj.ID, req.ID, r1.ID, policy)
	cardVer, latestSHA := runFourLocalReworkCyclesAndAssertZeroNoise(t, s, proj.ID, req.ID, card.ID, card.Version, ws, policy, r1.ID, func() {
		now = now.Add(time.Minute)
	})
	assertFourReadyEventsAndCleanMetrics(t, s, req.ID, r1.ID, now.Add(time.Minute))

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen after restart: %v", err)
	}
	defer func() { _ = s2.Close() }()
	s2.acpClock = func() time.Time { return now.Add(2 * time.Minute) }

	assertRestartDedupD6IsolationAndExplicitContinue(t, s2, proj.ID, req.ID, card.ID, cardVer, latestSHA, r1.ID, pauseOut.Pause.PauseID, policy)
}

func mustSingleReview(t *testing.T, s *Store, reqID string) domain.RequestReview {
	t.Helper()
	revs, err := s.ListRequestReviews(t.Context(), reqID)
	if err != nil || len(revs) != 1 {
		t.Fatalf("expected 1 review, got %+v err=%v", revs, err)
	}
	return revs[0]
}

func enterLocalReworkWithAtomicD1Answer(t *testing.T, s *Store, projectID, reqID, reviewID string, policy ReviewPolicy) domain.RequestReviewPauseResult {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "inspect exhausted limit",
	}); err != nil {
		t.Fatal(err)
	}
	coordClaim := mustClaimAndStartACP(t, s, projectID, domain.Coordinator)
	d1Res, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: reqID, Claim: coordClaim.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Limit 1/1 reached; authorize +1, local_rework, or pause?", Scope: "request", ReviewID: reviewID,
		Options: []string{"Grant +1", "Local rework without repeated asks", "Pause"}, Recommendation: "Local rework without repeated asks",
	})
	if err != nil {
		t.Fatalf("ask review-bound D1: %v", err)
	}
	var d1 domain.RequestDecision
	if err := json.Unmarshal(d1Res.Body, &d1); err != nil {
		t.Fatal(err)
	}
	if d1.ReviewID != reviewID {
		t.Fatalf("expected D1.ReviewID=%s, got %+v", reviewID, d1)
	}
	if err := s.FinishACPWithObservation(ctx, coordClaim, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	pauseKey := uuid.NewV4().String()
	pauseIn := RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: reviewID,
		Reason:     "Run local I3 matrix checks before spending grant #1",
		DecisionID: d1.ID, Choice: "Local rework without repeated asks",
		ResponderKind: string(domain.ExternalAssistanceInitiatorAgent),
	}
	pauseRes, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: reqID}, pauseKey, pauseIn, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatalf("review-pause with atomic D1 answer: %v", err)
	}
	pauseReplay, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: reqID}, pauseKey, pauseIn, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil || !bytes.Equal(pauseRes.Body, pauseReplay.Body) {
		t.Fatalf("review-pause replay mismatch: err=%v", err)
	}
	var pauseOut domain.RequestReviewPauseResult
	if err := json.Unmarshal(pauseRes.Body, &pauseOut); err != nil {
		t.Fatal(err)
	}
	if pauseOut.Pause.Mode != domain.ReviewPauseModeLocalRework || pauseOut.Decision == nil || pauseOut.Decision.Choice != "Local rework without repeated asks" {
		t.Fatalf("unexpected pause result: %+v", pauseOut)
	}
	if stray, err := s.ClaimACP(ctx, projectID); err != nil || stray != nil {
		t.Fatalf("expected nil claim after review-pause atomic answer, got %+v err=%v", stray, err)
	}
	return pauseOut
}

func runFourLocalReworkCyclesAndAssertZeroNoise(
	t *testing.T, s *Store, projectID, reqID, cardID string, cardVer int64,
	ws RequestWorkspace, policy ReviewPolicy, _ string, advanceClock func(),
) (int64, string) {
	t.Helper()
	var latestSHA string
	for i := 2; i <= 5; i++ {
		advanceClock()
		sha := strings.Repeat(fmt.Sprintf("%x", i), 40)
		latestSHA = sha
		cardVer = runOnePausedLocalReworkIteration(t, s, projectID, reqID, cardID, cardVer, sha, i, ws, policy)
	}
	return cardVer, latestSHA
}

func runOnePausedLocalReworkIteration(
	t *testing.T, s *Store, projectID, reqID, cardID string,
	cardVer int64, sha string, iter int, ws RequestWorkspace, policy ReviewPolicy,
) int64 {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: fmt.Sprintf("local rework iteration %d", iter),
	}); err != nil {
		t.Fatal(err)
	}
	cTurn := mustClaimAndStartACP(t, s, projectID, domain.Coordinator)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: reqID, CardID: cardID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardVer, Reason: fmt.Sprintf("fix iter %d", iter),
	}); err != nil {
		t.Fatal(err)
	}
	cardVer++
	if err := s.FinishACPWithObservation(ctx, cTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	dTurn := mustClaimAndStartACP(t, s, projectID, cardID)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: cardID, Action: "move", RequestID: reqID, CardID: cardID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardVer, Revision: sha,
	}); err != nil {
		t.Fatal(err)
	}
	cardVer++
	if err := s.FinishACPWithObservation(ctx, dTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	cAccept := mustClaimAndStartACP(t, s, projectID, domain.Coordinator)
	guard := &RequestCommitGuard{
		RequireReadyWorkspace: true, ExpectedWorkspace: &ws, ExpectedMoveRevision: sha,
		VerifiedCandidateHead: sha, ExpectedAcceptedCards: []domain.VerifiedCard{{CardID: cardID, Version: cardVer + 1, Revision: sha}},
		ReviewPolicy: &policy,
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: reqID, CardID: cardID, Claim: cAccept.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardVer, Reason: fmt.Sprintf("accepted iter %d", iter),
	}, guard); err != nil {
		t.Fatalf("iter %d accept: %v", iter, err)
	}
	cardVer++
	if err := s.FinishACPWithObservation(ctx, cAccept, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatalf("iter %d finish accept: %v", iter, err)
	}
	if nextClaim, err := s.ClaimACP(ctx, projectID); err != nil || nextClaim != nil {
		t.Fatalf("iter %d: expected nil claim after paused accept (no auto-rewake!), got %+v err=%v", iter, nextClaim, err)
	}
	return cardVer
}

func assertFourReadyEventsAndCleanMetrics(t *testing.T, s *Store, reqID, reviewID string, asOf time.Time) {
	t.Helper()
	ctx := t.Context()
	evPage, err := s.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	var readyEvents []domain.RequestEvent
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventReviewCandidateReady {
			readyEvents = append(readyEvents, ev)
		}
	}
	if len(readyEvents) != 4 {
		t.Fatalf("expected 4 review_candidate_ready events, got %d (%+v)", len(readyEvents), readyEvents)
	}
	for idx, ev := range readyEvents {
		wantSHA := strings.Repeat(fmt.Sprintf("%x", idx+2), 40)
		if ev.Revision != wantSHA || ev.ReviewID != reviewID || ev.ConsumedRounds != 1 || ev.EffectiveMaxRounds != 1 || len(ev.CardVersions) != 1 {
			t.Fatalf("unexpected review_candidate_ready[%d]: %+v", idx, ev)
		}
	}
	metrics, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	if metrics.Reliability.StalledTurns != 0 || metrics.Reliability.BlockedTurns != 0 || metrics.Autonomy.OwnerDecisionsAsked != 1 {
		t.Fatalf("unexpected reliability/autonomy after 4 local cycles: rel=%+v aut=%+v", metrics.Reliability, metrics.Autonomy)
	}
}

func assertRestartDedupD6IsolationAndExplicitContinue(
	t *testing.T, s2 *Store, projectID, reqID, cardID string, cardVer int64, latestSHA, reviewID, pauseID string, policy ReviewPolicy,
) {
	t.Helper()
	ctx := t.Context()
	bAfterRestartVal, err := s2.ReadRequest(ctx, RequestTarget{Action: "review-budget", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{
		ReviewPolicy: &policy, ResolvedCandidate: CandidateRevisionHint{Revision: latestSHA},
	})
	if err != nil {
		t.Fatalf("read review-budget after restart: %v", err)
	}
	bAfterRestart := bAfterRestartVal.(domain.RequestReviewBudget)
	if bAfterRestart.Pause == nil || bAfterRestart.Pause.PauseID != pauseID || bAfterRestart.CandidateRevision != latestSHA {
		t.Fatalf("pause/candidate lost after restart: %+v", bAfterRestart)
	}
	updatedPauseRes, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: reviewID, ExpectedPauseID: pauseID, Reason: "refresh note after restart",
	}, &RequestCommitGuard{
		ReviewPolicy: &policy, VerifiedCandidateHead: latestSHA,
		ExpectedAcceptedCards: []domain.VerifiedCard{{CardID: cardID, Version: cardVer, Revision: latestSHA}},
	})
	if err != nil {
		t.Fatalf("update pause after restart: %v", err)
	}
	var updatedPause domain.RequestReviewPauseResult
	if err := json.Unmarshal(updatedPauseRes.Body, &updatedPause); err != nil {
		t.Fatal(err)
	}
	evAfterRestart, err := s2.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	readyCount := 0
	for _, ev := range evAfterRestart.Events {
		if ev.Kind == domain.RequestEventReviewCandidateReady {
			readyCount++
		}
	}
	if readyCount != 4 {
		t.Fatalf("expected deduplicated 4 review_candidate_ready events after restart, got %d", readyCount)
	}
	assertD6IsolationAndFinalReviewContinue(t, s2, projectID, reqID, latestSHA, reviewID, pauseID, updatedPause.Pause.PauseID, policy)
}

func assertD6IsolationAndFinalReviewContinue(t *testing.T, s2 *Store, projectID, reqID, latestSHA, reviewID, stalePauseID, currentPauseID string, policy ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	if _, err := s2.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "check MVP scope boundary",
	}); err != nil {
		t.Fatal(err)
	}
	cD6 := mustClaimAndStartACP(t, s2, projectID, domain.Coordinator)
	// Repeated review-bound ask while review pause is active MUST be rejected by server!
	if _, err := s2.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: reqID, Claim: cD6.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Repeat review limit ask?", Scope: "request", ReviewID: reviewID, Options: []string{"Yes", "No"}, Recommendation: "Yes",
	}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict on review-bound ask while paused, got %v", err)
	}
	d6Res, err := s2.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: reqID, Claim: cD6.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Allow one extra MVP boundary fix?", Scope: "request", Options: []string{"Yes", "No"}, Recommendation: "Yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	var d6 domain.RequestDecision
	if err := json.Unmarshal(d6Res.Body, &d6); err != nil {
		t.Fatal(err)
	}
	if err := s2.FinishACPWithObservation(ctx, cD6, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-continue", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: latestSHA, Verification: "all green", Reason: "try swallowing D6", ExpectedReviewID: reviewID, ExpectedPauseID: currentPauseID,
		DecisionID: d6.ID, Choice: "Yes",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); !isDomainCode(err, "conflict") {
		t.Fatalf("review-continue must refuse swallowing non-review decision D6, got %v", err)
	}
	if _, err := s2.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "answer", RequestID: reqID, DecisionID: d6.ID}, uuid.NewV4().String(), RequestInput{
		Choice: "No", ResponderKind: string(domain.ExternalAssistanceHuman),
	}); err != nil {
		t.Fatal(err)
	}
	cAfterD6 := mustClaimAndStartACP(t, s2, projectID, domain.Coordinator)
	if _, err := s2.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "message", RequestID: reqID, Claim: cAfterD6.Claim}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.RequestOwner, Text: "Acknowledged D6 pause on scope; standing by.",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s2.FinishACPWithObservation(ctx, cAfterD6, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	// Stale review-continue missing expected_pause_id or carrying old pause_id must fail closed (409).
	if _, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-continue", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: latestSHA, Verification: "all green on sha5", Reason: "missing pause CAS", ExpectedReviewID: reviewID,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); !isDomainCode(err, "conflict") {
		t.Fatalf("review-continue missing expected_pause_id while paused must fail with 409, got %v", err)
	}
	if _, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-continue", RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: latestSHA, Verification: "all green on sha5", Reason: "stale pause CAS", ExpectedReviewID: reviewID, ExpectedPauseID: stalePauseID,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); !isDomainCode(err, "conflict") {
		t.Fatalf("review-continue with stale pause_id must fail with 409, got %v", err)
	}
	contKey := uuid.NewV4().String()
	contIn := RequestInput{
		Revision: latestSHA, Verification: "all green on sha5", Reason: "explicit +1 grant after local fixes",
		ExpectedReviewID: reviewID, ExpectedPauseID: currentPauseID,
	}
	contRes, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-continue", RequestID: reqID}, contKey, contIn, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatalf("review-continue after local_rework: %v", err)
	}
	// Byte-exact idempotent replay must succeed AFTER pause was cleared by commit!
	contReplay, err := s2.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-continue", RequestID: reqID}, contKey, contIn, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil || !bytes.Equal(contRes.Body, contReplay.Body) {
		t.Fatalf("review-continue idempotent replay after clearing pause failed: err=%v", err)
	}
	var cont domain.RequestReviewContinueResult
	if err := json.Unmarshal(contRes.Body, &cont); err != nil {
		t.Fatal(err)
	}
	if cont.Grant.GrantNo != 1 || cont.Review.Round != 2 || cont.Budget.EffectiveMaxRounds != 2 || cont.Budget.Pause != nil {
		t.Fatalf("expected grant #1, round 2, cleared pause: %+v", cont)
	}
}

func TestV49ReviewPausePreservesGenuinePendingWakeAndDirectedMessage(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "preserve-wake")
	req, card, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)

	p1Res, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "initial local_rework",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p1 domain.RequestReviewPauseResult
	if err := json.Unmarshal(p1Res.Body, &p1); err != nil {
		t.Fatal(err)
	}

	// 1) Owner sends addressed message to coordinator -> before coordinator claims,
	//    owner updates local_rework reason -> coordinator wake MUST be preserved!
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "rework card C1",
	}); err != nil {
		t.Fatal(err)
	}
	p2Res, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedPauseID: p1.Pause.PauseID, Reason: "updated note while owner msg pending",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p2 domain.RequestReviewPauseResult
	if err := json.Unmarshal(p2Res.Body, &p2); err != nil {
		t.Fatal(err)
	}
	cTurn := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, cTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	// 2) Developer resubmits (pending_review) -> before coordinator claims,
	//    owner updates local_rework reason -> coordinator wake for pending_review MUST be preserved!
	dTurn := mustClaimAndStartACP(t, s, proj.ID, card.ID)
	sha2 := strings.Repeat("2", 40)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version + 1, Revision: sha2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, dTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedPauseID: p2.Pause.PauseID, Reason: "updated note while resubmit pending_review",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	cReview := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	if cReview.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claim preserved for pending_review, got %+v", cReview)
	}
}

func TestV49ReviewPauseModesCASStaleClearAndPausedFreeze(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "cas-pause")
	req, card, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}

	revs, err := s.ListRequestReviews(ctx, req.ID)
	if err != nil || len(revs) != 1 {
		t.Fatalf("reviews: %+v %v", revs, err)
	}
	r1 := revs[0]
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)
	if b0.CurrentReviewBlockEventID == "" {
		t.Fatalf("expected active review block: %+v", b0)
	}

	// Plant a pre-existing stale non-directed wake on coordinator while blocked,
	// then pause in mode=paused -> ClaimACP must remain nil (no accidental paid turn!).
	if _, err := s.db.ExecContext(ctx, "UPDATE acp_assignments SET wake=consumed+3 WHERE request_id=? AND participant='coordinator'", req.ID); err != nil {
		t.Fatal(err)
	}
	resA, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "pause A",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatalf("pause A: %v", err)
	}
	var outA domain.RequestReviewPauseResult
	if err := json.Unmarshal(resA.Body, &outA); err != nil {
		t.Fatal(err)
	}
	if claim, err := s.ClaimACP(ctx, proj.ID); err != nil || claim != nil {
		t.Fatalf("paused mode must prevent ACP claim even with prior wake/directed: %+v %v", claim, err)
	}
	// Under mode=paused, message to coordinator and rework move must both fail closed (409).
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "blocked while paused",
	}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected conflict messaging paused request, got %v", err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "cannot rework while paused",
	}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected conflict reworking paused request, got %v", err)
	}

	// Clear A -> POST B -> stale clear A MUST return 409 conflict!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause-clear", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedPauseID: outA.Pause.PauseID,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatalf("clear A: %v", err)
	}
	resB, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, Reason: "pause B",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatalf("pause B: %v", err)
	}
	var outB domain.RequestReviewPauseResult
	if err := json.Unmarshal(resB.Body, &outB); err != nil {
		t.Fatal(err)
	}
	if outB.Pause.PauseID == outA.Pause.PauseID {
		t.Fatalf("expected fresh pause_id for B, got identical %s", outB.Pause.PauseID)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause-clear", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedPauseID: outA.Pause.PauseID,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict on stale pause_id clear A, got %v", err)
	}

	// close-external --expected-review-id works under active pause and clears request_review_pauses!
	extSHA := strings.Repeat("e", 40)
	src := string(domain.ExternalAssistanceInitiatorAgent)
	if _, err := s.RecordExternalCompletion(ctx, req.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: extSHA, AssistanceSource: &src,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseExternalRequestWithPolicy(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		ExpectedReviewID: r1.ID, Revision: extSHA, Reason: "close external while paused",
	}, &policy); err != nil {
		t.Fatalf("close-external under active pause: %v", err)
	}
	var pauseRows int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM request_review_pauses WHERE request_id=?", req.ID).Scan(&pauseRows); err != nil || pauseRows != 0 {
		t.Fatalf("expected request_review_pauses cleared on close-external, got %d (%v)", pauseRows, err)
	}
}

func TestV49DirectModeReviewPauseLocalReworkAndNoBlockLoop(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "direct-pause")
	req, card, ws := setupDirectExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)
	if b0.CurrentReviewBlockEventID == "" {
		t.Fatalf("expected active direct review block: %+v", b0)
	}
	pauseRes, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "direct local iterations",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatalf("direct review-pause: %v", err)
	}
	var pauseOut domain.RequestReviewPauseResult
	if err := json.Unmarshal(pauseRes.Body, &pauseOut); err != nil {
		t.Fatal(err)
	}

	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	cardVer := runOneDirectPausedIteration(t, s, proj.ID, req.ID, card.ID, card.Version, sha2, "local rework 1", ws, policy)
	assertDirectPauseSuppressesReviewAndBlocks(t, s, proj.ID, req.ID, card.ID, cardVer, sha2, ws, policy)
	cardVer = runOneDirectPausedIteration(t, s, proj.ID, req.ID, card.ID, cardVer, sha3, "local rework 2 on sha2", ws, policy)

	evPage, err := s.RequestEvents(ctx, RequestEventQuery{RequestID: req.ID})
	if err != nil {
		t.Fatal(err)
	}
	var readySHAs []string
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventReviewCandidateReady {
			readySHAs = append(readySHAs, ev.Revision)
		}
	}
	if !slices.Equal(readySHAs, []string{sha2, sha3}) {
		t.Fatalf("expected direct review_candidate_ready for [sha2, sha3], got %+v", readySHAs)
	}
	// Under mode=paused on failed revision, budget must NOT advertise owner_rework_card_before_review_continue!
	req2, _, _ := setupDirectExhaustedFailedReviewRequest(t, s, proj, 1)
	r2 := mustSingleReview(t, s, req2.ID)
	bReq2 := readBudgetForActor(t, s, req2.ID, domain.RequestOwner, &policy)
	if !slices.Contains(bReq2.AvailableActions, "owner_rework_card_before_review_continue") {
		t.Fatalf("expected rework action advertised before hard pause: %+v", bReq2)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req2.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: r2.ID, ExpectedBlockEventID: bReq2.CurrentReviewBlockEventID, Reason: "hard pause direct failed rev",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	bReq2Paused := readBudgetForActor(t, s, req2.ID, domain.RequestOwner, &policy)
	if slices.Contains(bReq2Paused.AvailableActions, "owner_rework_card_before_review_continue") {
		t.Fatalf("hard-paused direct request must NOT advertise rework action: %+v", bReq2Paused)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: r1.ID, ExpectedPauseID: pauseOut.Pause.PauseID, Reason: "hard pause direct",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "move", RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardVer, Reason: "must fail while paused",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected conflict on direct rework while mode=paused, got %v", err)
	}
}

func runOneDirectPausedIteration(t *testing.T, s *Store, projectID, reqID, cardID string, cardVer int64, sha, reason string, ws RequestWorkspace, policy ReviewPolicy) int64 {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "move", RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardVer, Reason: reason,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatalf("owner direct rework (%s): %v", reason, err)
	}
	cardVer++
	d := mustClaimAndStartACP(t, s, projectID, cardID)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: cardID, Action: "move", RequestID: reqID, CardID: cardID, Claim: d.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardVer, Revision: sha,
	}); err != nil {
		t.Fatal(err)
	}
	cardVer++
	if err := s.FinishACPWithObservation(ctx, d, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	if accepted, err := s.DirectAcceptCard(ctx, reqID, cardID, cardVer, sha, &ws); err != nil || !accepted {
		t.Fatalf("DirectAcceptCard %s: accepted=%v err=%v", sha, accepted, err)
	}
	return cardVer + 1
}

func assertDirectPauseSuppressesReviewAndBlocks(t *testing.T, s *Store, projectID, reqID, cardID string, cardVer int64, sha string, ws RequestWorkspace, policy ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	if _, started, err := s.DirectStartFinalReview(ctx, reqID, sha, []domain.VerifiedCard{{CardID: cardID, Version: cardVer, Revision: sha}}, policy, &ws); err != nil || started {
		t.Fatalf("DirectStartFinalReview must no-op under pause: started=%v err=%v", started, err)
	}
	if err := s.DirectBlockReviewLimit(ctx, reqID, cardID, cardVer, sha, 1, "should not block"); err != nil {
		t.Fatal(err)
	}
	if err := s.DirectBlockRequest(ctx, reqID, cardID, cardVer, sha, domain.RequestBlockSourceReview, "should not block"); err != nil {
		t.Fatal(err)
	}
	directStates, err := s.ListDirectRequests(ctx, projectID)
	if err != nil || len(directStates) != 1 || directStates[0].HasBlocked || directStates[0].ReviewPause == nil {
		t.Fatalf("expected unblocked paused direct state, got %+v err=%v", directStates, err)
	}
}

func mustClaimAndStartACP(t *testing.T, s *Store, projectID, wantParticipant string) *ACPAssignment {
	t.Helper()
	ctx := t.Context()
	a, err := s.ClaimACP(ctx, projectID)
	if err != nil || a == nil || a.Participant != wantParticipant {
		t.Fatalf("ClaimACP want %s, got %+v err=%v", wantParticipant, a, err)
	}
	if err := s.StartACPPrompt(ctx, a, "sess-"+wantParticipant, "codex"); err != nil {
		t.Fatalf("StartACPPrompt(%s): %v", wantParticipant, err)
	}
	return a
}

func isDomainCode(err error, code string) bool {
	var dErr *domain.Error
	return errors.As(err, &dErr) && dErr.Code == code
}

func mustCreateRevmuxProject(t *testing.T, s *Store, name string) domain.Project {
	t.Helper()
	proj := mustCreateProject(t, s, name)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode=? WHERE id=?", string(domain.ReviewModeRevmux), proj.ID); err != nil {
		t.Fatal(err)
	}
	proj.ReviewMode = domain.ReviewModeRevmux
	return proj
}

func setupExhaustedFailedReviewRequest(t *testing.T, s *Store, proj domain.Project, maxRounds int) (domain.Request, domain.RequestCard, RequestWorkspace) {
	t.Helper()
	ctx := t.Context()
	projectID := proj.ID
	baseSHA := strings.Repeat("0", 40)
	sha1 := strings.Repeat("1", 40)
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: "Exhausted review pause test", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID: req.ID, ProjectRoot: proj.RootPath, RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision: baseSHA, Branch: RequestWorkspaceBranchPrefix + req.ID, WorktreePath: "/wt/" + req.ID,
	}); err != nil {
		t.Fatal(err)
	}
	ws, err := s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(proj.RootPath, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cStart := mustClaimAndStartACP(t, s, projectID, domain.Coordinator)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: req.ID, Claim: cStart.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "add-card", RequestID: req.ID, Claim: cStart.Claim}, uuid.NewV4().String(), RequestInput{Title: "C1"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, cStart, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	dTurn := mustClaimAndStartACP(t, s, projectID, card.ID)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, dTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	cRev := mustClaimAndStartACP(t, s, projectID, domain.Coordinator)
	accRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: cRev.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accept v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(accRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	policy := ReviewPolicy{MaxRounds: maxRounds}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.Coordinator, Action: "request-review", RequestID: req.ID, Claim: cRev.Claim}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "v1 verified",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, cRev, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimReview(ctx, projectID, maxRounds)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := s.FinishReview(ctx, claimed, ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 3,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, maxRounds); err != nil {
		t.Fatal(err)
	}
	return req, card, ws
}

func setupDirectExhaustedFailedReviewRequest(t *testing.T, s *Store, proj domain.Project, maxRounds int) (domain.Request, domain.RequestCard, RequestWorkspace) {
	t.Helper()
	ctx := t.Context()
	projectID := proj.ID
	baseSHA := strings.Repeat("0", 40)
	sha1 := strings.Repeat("1", 40)
	hasDev := true
	reqRes, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: "Direct exhausted pause test", ExecutionMode: domain.ExecutionModeDirect,
	}, &RequestCommitGuard{ProjectHasACPDeveloper: &hasDev})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID: req.ID, ProjectRoot: proj.RootPath, RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision: baseSHA, Branch: RequestWorkspaceBranchPrefix + req.ID, WorktreePath: "/wt/" + req.ID,
	}); err != nil {
		t.Fatal(err)
	}
	ws, err := s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(proj.RootPath, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatalf("StartDirectRequest: %v", err)
	}
	dTurn := mustClaimAndStartACP(t, s, projectID, card.ID)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, dTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	if okAcc, err := s.DirectAcceptCard(ctx, req.ID, card.ID, 3, sha1, &ws); err != nil || !okAcc {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", okAcc, err)
	}
	card.Version = 4
	card.Revision = sha1
	policy := ReviewPolicy{MaxRounds: maxRounds}
	if _, started, err := s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: 4, Revision: sha1}}, policy, &ws); err != nil || !started {
		t.Fatalf("DirectStartFinalReview: started=%v err=%v", started, err)
	}
	claimed, err := s.ClaimReview(ctx, projectID, maxRounds)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := s.FinishReview(ctx, claimed, ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, maxRounds); err != nil {
		t.Fatal(err)
	}
	return req, card, ws
}

func TestV49ReviewPauseUpdatePreservesAnswerWakeAndAllowsCleanIdleTurn(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "pause-answer-wake")
	req, _, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)

	p1Res, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "local rework",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p1 domain.RequestReviewPauseResult
	if err := json.Unmarshal(p1Res.Body, &p1); err != nil {
		t.Fatal(err)
	}
	// Coordinator asks an ordinary (non-review) decision, ends turn; owner answers it (non-directed wake).
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "confirm scope",
	}); err != nil {
		t.Fatal(err)
	}
	c1 := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	decRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: c1.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Keep helper?", Scope: "request", Options: []string{"Yes", "No"}, Recommendation: "Yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(decRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, c1, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "answer", RequestID: req.ID, DecisionID: dec.ID}, uuid.NewV4().String(), RequestInput{Choice: "Yes"}); err != nil {
		t.Fatal(err)
	}
	// Updating existing pause MUST preserve the non-directed wake created by owner answer (adversarial-1).
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedPauseID: p1.Pause.PauseID, Reason: "updated note",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	c2 := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	// Coordinator inspects accepted local_rework candidate and exits cleanly without handoff (adversarial-3):
	// must transition to idle (NOT blocked/no_handoff) and never re-wake.
	if err := s.FinishACPWithObservation(ctx, c2, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	assertCleanLocalReworkTurnCompleted(t, s, proj.ID, req.ID, c2.Claim)
}

func assertCleanLocalReworkTurnCompleted(t *testing.T, s *Store, projID, reqID, claimID string) {
	t.Helper()
	ctx := t.Context()
	var phase string
	if err := s.db.QueryRowContext(ctx, "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&phase); err != nil || phase != "idle" {
		t.Fatalf("expected coordinator phase=idle (not blocked/no_handoff), got %q err=%v", phase, err)
	}
	var turnOutcome string
	var failureKind sql.NullString
	var turnBlocked int
	if err := s.db.QueryRowContext(ctx, "SELECT outcome, failure_kind, blocked FROM acp_turns WHERE claim_id=?", claimID).Scan(&turnOutcome, &failureKind, &turnBlocked); err != nil {
		t.Fatalf("query acp_turns for clean local_rework turn: %v", err)
	}
	if turnOutcome != "completed" || failureKind.Valid || turnBlocked != 0 {
		t.Fatalf("expected completed/NULL/0 for clean local_rework idle turn, got outcome=%q failure_kind=%+v blocked=%d", turnOutcome, failureKind, turnBlocked)
	}
	if metrics, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID}); err != nil || metrics.Reliability.StalledTurns != 0 || metrics.Reliability.BlockedTurns != 0 {
		t.Fatalf("expected 0 stalled/blocked turns in metrics, got rel=%+v err=%v", metrics.Reliability, err)
	}
	if stray, err := s.ClaimACP(ctx, projID); err != nil || stray != nil {
		t.Fatalf("expected nil claim after clean local_rework idle finish, got %+v err=%v", stray, err)
	}
}

func TestV49HardPauseExcludesQueuesBlocksAllMessagesAndPreservesResume(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "hard-pause-queues")
	req, _, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)

	p1Res, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "local",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p1 domain.RequestReviewPauseResult
	_ = json.Unmarshal(p1Res.Body, &p1)

	// Queue a genuine directed message in local_rework, then switch to hard pause BEFORE claiming (docs+tests-2).
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "queued work before hard pause",
	}); err != nil {
		t.Fatal(err)
	}
	p2Res, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: r1.ID, ExpectedPauseID: p1.Pause.PauseID, Reason: "hard pause",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p2 domain.RequestReviewPauseResult
	_ = json.Unmarshal(p2Res.Body, &p2)

	// Hard pause suppresses ClaimACP, rejects messages to owner too (adversarial-7), and hides queued work in Kanban/Overview/Metrics (bugs+impl-5).
	if claim, err := s.ClaimACP(ctx, proj.ID); err != nil || claim != nil {
		t.Fatalf("expected nil claim during hard pause with preserved directed work, got %+v err=%v", claim, err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.RequestOwner, Text: "must reject even to owner during hard pause",
	}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict on coordinator->owner message during hard pause, got %v", err)
	}
	assertHardPausedNotQueuedInAllProjections(t, s, proj.ID, req.ID)

	// Resuming pause restores claimability of the exact preserved directed work!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause-clear", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedPauseID: p2.Pause.PauseID,
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	resumedClaim := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	if resumedClaim.Participant != domain.Coordinator {
		t.Fatalf("expected preserved coordinator work claimed after resume, got %+v", resumedClaim)
	}
}

func assertHardPausedNotQueuedInAllProjections(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, ProjectReviewMaxRounds: map[string]int{projID: 1}})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range kb.Tasks {
		if task.RequestID == reqID && task.Queued != nil {
			t.Fatalf("Kanban must NOT show hard-paused task as queued: %+v", task)
		}
	}
	ov, err := s.Overview(ctx, OverviewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, or := range ov.OpenRequests {
		if or.ID == reqID && or.Queued != nil {
			t.Fatalf("Overview must NOT show hard-paused request as queued: %+v", or)
		}
	}
	rm, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm.Live.Queued) != 0 {
		t.Fatalf("Metrics must NOT show hard-paused assignment as queued: %+v", rm.Live.Queued)
	}
}

func TestV49PauseWithRaisedMaxRoundsDirectCapAndAskValidation(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "raised-limit-and-caps")
	req, _, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy1 := ReviewPolicy{MaxRounds: 1}
	policy3 := ReviewPolicy{MaxRounds: 3}
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy1)

	// 1. Whitespace-only / padded review_id on ask fails closed with invalid_request (bugs+impl-7);
	//    duplicate open review-bound decision fails with conflict (adversarial-6).
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "ask once",
	}); err != nil {
		t.Fatal(err)
	}
	cTurn := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	for _, bad := range []string{"   ", " " + r1.ID + " "} {
		if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
			Question: "Bad review_id?", Scope: "request", ReviewID: bad, Options: []string{"A", "B"}, Recommendation: "A",
		}); !isDomainCode(err, "invalid_request") {
			t.Fatalf("expected invalid_request for review_id=%q, got %v", bad, err)
		}
	}
	d1Res, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "First review decision", Scope: "request", ReviewID: r1.ID, Options: []string{"A", "B"}, Recommendation: "A",
	})
	if err != nil {
		t.Fatal(err)
	}
	var d1 domain.RequestDecision
	_ = json.Unmarshal(d1Res.Body, &d1)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Second review decision", Scope: "request", ReviewID: r1.ID, Options: []string{"A", "B"}, Recommendation: "A",
	}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict on duplicate open review-bound ask, got %v", err)
	}

	// 2. While coordinator turn is running AND open decision exists + external-completion recorded:
	//    AvailableActionsAfterTurn must NOT falsely advertise owner_close_external (bugs+impl-6),
	//    AND coordinator self-read must still receive AvailableActionsAfterTurn (adversarial-9)!
	src := string(domain.ExternalAssistanceInitiatorAgent)
	if _, err := s.RecordExternalCompletion(ctx, req.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: strings.Repeat("e", 40), AssistanceSource: &src,
	}); err != nil {
		t.Fatal(err)
	}
	bOwnerTurn := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy1)
	if slices.Contains(bOwnerTurn.AvailableActionsAfterTurn, "owner_close_external") {
		t.Fatalf("after-turn budget must NOT advertise owner_close_external while open decision remains: %+v", bOwnerTurn)
	}
	bCoordTurn := readBudgetForActor(t, s, req.ID, domain.Coordinator, &policy1)
	if !bCoordTurn.ActiveTurn || !slices.Contains(bCoordTurn.AvailableActionsAfterTurn, "owner_review_pause") {
		t.Fatalf("coordinator self-read must still populate available_actions_after_turn: %+v", bCoordTurn)
	}
	if err := s.FinishACPWithObservation(ctx, cTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	// 3. Enter pause, then raise policy max_rounds from 1 -> 3 (arch+quality-3 & bugs+impl-3):
	//    budget exposes owner_review_resume, hides owner_review_pause & request_review, and request-review returns 409!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, DecisionID: d1.ID, Choice: "A", Reason: "pause at 1/1",
	}, &RequestCommitGuard{ReviewPolicy: &policy1}); err != nil {
		t.Fatal(err)
	}
	bRaised := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy3)
	if bRaised.Exhausted || !slices.Contains(bRaised.AvailableActions, "owner_review_resume") ||
		slices.Contains(bRaised.AvailableActions, "owner_review_pause") ||
		slices.Contains(bRaised.AvailableActions, "request_review") {
		t.Fatalf("unexpected budget when max_rounds raised under active pause: %+v (b0=%+v)", bRaised, b0.Exhausted)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.Coordinator, Action: "request-review", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: strings.Repeat("9", 40), Verification: "v2",
	}, &RequestCommitGuard{ReviewPolicy: &policy3}); !isDomainCode(err, "conflict") {
		t.Fatalf("ordinary request-review must fail closed while review pause is active, got %v", err)
	}
}

func TestV49DirectLocalReworkIgnoresGrantCapAndAcceptUsesLivePolicy(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "direct-live-policy")
	// Round 1 fails under persisted max_rounds=3 (not exhausted at 3), then live policy drops to max_rounds=1!
	req, card, ws := setupDirectExhaustedFailedReviewRequest(t, s, proj, 3)
	policy1 := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)
	// Record 3 synthetic owner grants to hit the 3-grant continuation cap (bugs+impl-4).
	for g := 1; g <= domain.MaxOwnerReviewExtraRounds; g++ {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO request_review_grants(id,request_id,grant_no,extra_rounds,target_revision,expected_block_event_id,expected_review_id,reason,granted_by,review_id,granted_at)
 VALUES(?,?,?,1,?,'',?,'cap','owner',?,?)`,
			uuid.NewV4().String(), req.ID, g, strings.Repeat("1", 40), r1.ID, r1.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	// With 3 grants, effectiveMax=4 at policy1 (1+3=4), so bump consumed candidate_reviews to 5 (>4)
	// so budget is exhausted AND exceeds effectiveMax AND hit 3-grant cap!
	for i := 0; i < 4; i++ {
		insertConsumedCandidateReviewErrorOp(t, s, req.ID, card.ID, card.Revision)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, Reason: "local rework past grant cap",
	}, &RequestCommitGuard{ReviewPolicy: &policy1}); err != nil {
		t.Fatalf("review-pause past grant cap: %v", err)
	}
	// Owner direct rework under local_rework MUST succeed despite 3-grant cap and consumed > effectiveMax (bugs+impl-4)!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "move", RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "local fix past cap",
	}, &RequestCommitGuard{ReviewPolicy: &policy1}); err != nil {
		t.Fatalf("direct owner rework under local_rework must ignore grant/overflow caps, got %v", err)
	}
	dTurn := mustClaimAndStartACP(t, s, proj.ID, card.ID)
	sha2 := strings.Repeat("2", 40)
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID, Claim: dTurn.Claim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version + 1, Revision: sha2,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, dTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	// DirectAcceptCardWithPolicy using live policy1 MUST emit review_candidate_ready with EffectiveMaxRounds=4 (bugs+impl-1)!
	if ok, err := s.DirectAcceptCardWithPolicy(ctx, req.ID, card.ID, card.Version+2, sha2, &ws, &policy1); err != nil || !ok {
		t.Fatalf("DirectAcceptCardWithPolicy: ok=%v err=%v", ok, err)
	}
	evPage, err := s.RequestEvents(ctx, RequestEventQuery{RequestID: req.ID})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventReviewCandidateReady && ev.Revision == sha2 && ev.EffectiveMaxRounds == 4 {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected review_candidate_ready with live policy EffectiveMaxRounds=4, got %+v", evPage.Events)
	}
}

func TestV49HardPauseRejectsTechOpsPlanReopenAndPreservesBlockedDirectedMessage(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "hard-pause-guards")
	policy := ReviewPolicy{MaxRounds: 1}

	// 1. Owner message during running review sets directed=1; review fails at limit ->
	//    review-pause releases block while preserving directed=1 (adversarial-3)!
	req, card, ws := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	r1 := mustSingleReview(t, s, req.ID)
	b0 := readBudgetForActor(t, s, req.ID, domain.RequestOwner, &policy)
	// Simulate directed=1 preserved on the blocked coordinator (sent while review was running).
	if _, err := s.db.ExecContext(ctx, "UPDATE acp_assignments SET directed=1 WHERE request_id=? AND participant='coordinator' AND phase='blocked'", req.ID); err != nil {
		t.Fatal(err)
	}
	pRes, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "local rework with queued msg",
	}, &RequestCommitGuard{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	var p1 domain.RequestReviewPauseResult
	_ = json.Unmarshal(pRes.Body, &p1)
	claimed, err := s.ClaimACP(ctx, proj.ID)
	if err != nil || claimed == nil || claimed.Participant != domain.Coordinator {
		t.Fatalf("expected queued directed message preserved across block release into local_rework, got %+v err=%v", claimed, err)
	}
	if err := s.StartACPPrompt(ctx, claimed, "sess-directed-preserved", "codex"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(ctx, claimed, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	// 2. Hard pause (mode=paused) rejects CreateRequestTechOp (adversarial-1) and
	//    ReopenRequestPlanApproval (adversarial-2), and planReviewPauseAction ALWAYS
	//    requests workspace serialization while workspace is ready (adversarial-4).
	projD := mustCreateRevmuxProject(t, s, "hard-pause-guards-direct")
	reqD, cardD, _ := setupDirectExhaustedFailedReviewRequest(t, s, projD, 1)
	rD := mustSingleReview(t, s, reqD.ID)
	bD := readBudgetForActor(t, s, reqD.ID, domain.RequestOwner, &policy)
	// Even while a card is pending_review (!allReady), PrepareRequestMutationWithPolicies
	// for review-pause must still return NeedsWorkspaceOp=true to serialize with DirectAcceptCard!
	if _, err := s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.review_status','pending_review') WHERE id=?`, cardD.ID); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PrepareRequestMutationWithPolicies(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: reqD.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rD.ID, ExpectedBlockEventID: bD.CurrentReviewBlockEventID, Reason: "serialize while pending_review",
	}, &policy, nil)
	if err != nil || !plan.NeedsWorkspaceOp || !plan.VerifyCandidateTip {
		t.Fatalf("expected NeedsWorkspaceOp+VerifyCandidateTip even while pending_review, got %+v err=%v", plan, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.review_status','accepted') WHERE id=?`, cardD.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: reqD.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: rD.ID, ExpectedBlockEventID: bD.CurrentReviewBlockEventID, Reason: "hard pause direct",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatal(err)
	}
	// CreateRequestTechOp rejected under mode=paused.
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: reqD.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: cardD.ID, ExpectedVersion: cardD.Version, Revision: cardD.Revision, Kind: domain.TechOpKindCandidateCheck,
	}, TechOpPolicy{MaxAutoReworkAttempts: 2, MaxReviewRounds: 1, DefaultCheckProfile: "default", AllowedCheckProfiles: map[string]bool{"default": true}}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict creating tech-op under hard pause, got %v", err)
	}
	// ReopenRequestPlanApproval rejected under mode=paused.
	if _, err := s.ReopenRequestPlanApproval(ctx, reqD.ID, uuid.NewV4().String(), ReopenPlanApprovalInput{Note: "replan while paused"}); !isDomainCode(err, "conflict") {
		t.Fatalf("expected 409 conflict reopening plan approval under hard pause, got %v", err)
	}
	_ = card
	_ = ws
}

func TestV49FirstReviewPauseCreationPreservesOrdinaryDecisionAnswerWake(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateRevmuxProject(t, s, "first-pause-preserves-answer")
	req, _, _ := setupExhaustedFailedReviewRequest(t, s, proj, 1)
	policy := ReviewPolicy{MaxRounds: 1}
	r1 := mustSingleReview(t, s, req.ID)

	// Unblock coordinator via message; coordinator asks BOTH a product question (D_prod)
	// and a review-bound question (D_rev) in the same turn, then finishes turn.
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "clarify scope and review next step",
	}); err != nil {
		t.Fatal(err)
	}
	cTurn := mustClaimAndStartACP(t, s, proj.ID, domain.Coordinator)
	dProdRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Keep optional field in MVP?", Scope: "request", Options: []string{"Keep", "Drop"}, Recommendation: "Keep",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dProd domain.RequestDecision
	_ = json.Unmarshal(dProdRes.Body, &dProd)
	dRevRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Continue or local rework?", Scope: "request", ReviewID: r1.ID, Options: []string{"Continue", "Local rework"}, Recommendation: "Local rework",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dRev domain.RequestDecision
	_ = json.Unmarshal(dRevRes.Body, &dRev)
	if err := s.FinishACPWithObservation(ctx, cTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	// Owner answers D_prod normally -> wake++ (non-directed), still blocked from claiming while D_rev is open.
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "answer", RequestID: req.ID, DecisionID: dProd.ID}, uuid.NewV4().String(), RequestInput{Choice: "Keep"}); err != nil {
		t.Fatal(err)
	}
	if blockedByDRev, err := s.ClaimACP(ctx, proj.ID); err != nil || blockedByDRev != nil {
		t.Fatalf("coordinator must not claim while D_rev is still open: %+v err=%v", blockedByDRev, err)
	}

	// Owner creates FIRST review-pause (v.existingPause == nil) while atomically answering D_rev!
	// The wake from D_prod's ordinary answer MUST be preserved so coordinator runs to process it!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r1.ID,
		DecisionID: dRev.ID, Choice: "Local rework", Reason: "handle product decision then local rework",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatalf("first review-pause with D_rev atomic answer: %v", err)
	}
	claimed, err := s.ClaimACP(ctx, proj.ID)
	if err != nil || claimed == nil || claimed.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claim preserved for D_prod ordinary answer after first review-pause, got %+v err=%v", claimed, err)
	}
	assertFailedSetupDoesNotAdvanceWakeCutoffForFirstPause(t, s, proj.ID, policy)
}

func assertFailedSetupDoesNotAdvanceWakeCutoffForFirstPause(t *testing.T, s *Store, projID string, policy ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	proj2 := mustCreateRevmuxProject(t, s, "first-pause-after-failed-setup")
	_ = projID
	req2, _, _ := setupExhaustedFailedReviewRequest(t, s, proj2, 1)
	r2 := mustSingleReview(t, s, req2.ID)
	// Unblock coordinator, ask D_prod, finish turn.
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "message", RequestID: req2.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "ask product choice",
	}); err != nil {
		t.Fatal(err)
	}
	cTurn := mustClaimAndStartACP(t, s, proj2.ID, domain.Coordinator)
	dRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "ask", RequestID: req2.ID, Claim: cTurn.Claim}, uuid.NewV4().String(), RequestInput{
		Question: "Product choice?", Scope: "request", Options: []string{"A", "B"}, Recommendation: "A",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dProd domain.RequestDecision
	_ = json.Unmarshal(dRes.Body, &dProd)
	if err := s.FinishACPWithObservation(ctx, cTurn, "", ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	// Owner answers D_prod -> ClaimACP -> retryable setup failure (no StartACPPrompt, so prompt_started_at IS NULL!).
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "answer", RequestID: req2.ID, DecisionID: dProd.ID}, uuid.NewV4().String(), RequestInput{Choice: "A"}); err != nil {
		t.Fatal(err)
	}
	setupFailClaim, err := s.ClaimACP(ctx, proj2.ID)
	if err != nil || setupFailClaim == nil {
		t.Fatalf("ClaimACP before setup fail: %+v %v", setupFailClaim, err)
	}
	if err := s.FinishACPWithObservation(ctx, setupFailClaim, "transient setup failure", ACPTurnFinish{SetupRetryable: true}); err != nil {
		t.Fatal(err)
	}
	// First review-pause while setup retry backoff is pending must NOT swallow D_prod's unconsumed wake!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "review-pause", RequestID: req2.ID}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: r2.ID, Reason: "local rework during setup retry backoff",
	}, &RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatalf("first review-pause after retryable setup failure: %v", err)
	}
	// Expire backoff and confirm ClaimACP still delivers the coordinator turn!
	if _, err := s.db.ExecContext(ctx, "UPDATE acp_assignments SET setup_retry_after_ms=NULL WHERE request_id=? AND participant='coordinator'", req2.ID); err != nil {
		t.Fatal(err)
	}
	afterBackoff, err := s.ClaimACP(ctx, proj2.ID)
	if err != nil || afterBackoff == nil || afterBackoff.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator wake preserved after failed setup + first review-pause, got %+v err=%v", afterBackoff, err)
	}
}
