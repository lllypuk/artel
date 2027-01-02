package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustUpdateCardReviewTimestampsForTest(t *testing.T, s *Store, reviewID string, created, started, finished time.Time) {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRowContext(t.Context(), "SELECT record FROM card_reviews WHERE id=?", reviewID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var rv domain.CardReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		t.Fatal(err)
	}
	rv.CreatedAt = created.UTC().Format(time.RFC3339Nano)
	if !started.IsZero() {
		rv.StartedAt = started.UTC().Format(time.RFC3339Nano)
	}
	if !finished.IsZero() {
		rv.FinishedAt = finished.UTC().Format(time.RFC3339Nano)
	}
	updated, err := json.Marshal(rv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE card_reviews SET record=? WHERE id=?", string(updated), reviewID); err != nil {
		t.Fatal(err)
	}
}

func mustFinishOneCardReviewWithTelemetry(
	t *testing.T,
	s *Store,
	projID, reqID, cardID, headRev string,
	state domain.RequestReviewState,
	gatingCount int,
	maxRounds int,
	tel *domain.RequestReviewTelemetry,
) domain.CardReview {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: headRev, Verification: "verify " + cardID,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}); err != nil {
		t.Fatalf("card-request-review(%s): %v", cardID, err)
	}
	work, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 8, ReviewMaxRounds: maxRounds})
	if err != nil || work == nil || work.Review == nil || work.Review.CardID != cardID {
		t.Fatalf("claim card review(%s): work=%+v err=%v", cardID, work, err)
	}
	fin := ReviewFinish{
		State:       state,
		GatePassed:  state == domain.RequestReviewPassed,
		GatingCount: gatingCount,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Telemetry:   tel,
	}
	if state == domain.RequestReviewFailed {
		fin.Findings = []domain.RequestReviewFinding{{
			ID: "f-" + cardID, File: "internal/pkg.go", Line: 10, Severity: "major",
			Title: "Blocking failure on " + cardID,
			Body:  "Criterion: card_gate_rule\nMechanism: missing_guard_" + cardID[:8] + "\nEffect: invalid_result_emitted\n",
		}}
	}
	rv, err := s.FinishCardReview(ctx, work.Review, fin, maxRounds)
	if err != nil {
		t.Fatalf("FinishCardReview(%s): %v", cardID, err)
	}
	return rv
}

func seedCardAcceptanceRunRowForTest(
	t *testing.T,
	s *Store,
	projID, reqID, cardID string,
	resultVer int64,
	rev string,
	state domain.AcceptanceCheckRunState,
	created, started, finished time.Time,
	supersededBy string,
) string {
	t.Helper()
	runID := uuid.NewV4().String()
	startStr := ""
	if !started.IsZero() {
		startStr = started.UTC().Format(time.RFC3339Nano)
	}
	finStr := ""
	if !finished.IsZero() {
		finStr = finished.UTC().Format(time.RFC3339Nano)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO card_acceptance_runs(
 id,request_id,card_id,result_version,project_id,criteria_version,check_id,verifier_profile,
 verifier_config_digest,revision,artifact_digest,state,attempt,claim,summary,exit_code,
 started_at,finished_at,superseded_by,created_at
) VALUES(?,?,?,?,?,1,'unit','default','sha256:test',?,'',?,1,'','ok',0,?,?,?,?)`,
		runID, reqID, cardID, resultVer, projID, rev, string(state), startStr, finStr, supersededBy, created.UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("seed card_acceptance_runs: %v", err)
	}
	return runID
}

// Observable failure:
//  1. On task_result_v1 requests, stats reviews and stats flow MUST include
//     card_reviews (with card_id, result_version, telemetry, and merged
//     non-overlapping during_review ACP intervals using review_ids[]) and
//     card_acceptance_runs without double-counting overlapping concurrent cards
//     or contaminating external_checks_wait_ms, and without a pending card
//     review halting sibling cards.
//  2. Adding card_reviews/card_acceptance_runs to metricsDataset MUST NOT cause
//     request-wide false blocking: independent sibling card D must remain
//     visible in live.queued, and starting card C's review must NOT clear card
//     B's open review block.
//  3. stats request & stats project MUST preserve CombinedHumanWaitMS = union(decisions, acp_blocks)
//     while separately reporting event_blocked_ms and total_blocked_ms (union across
//     both per_request_totals and wall_clock).
func TestTaskResultStatsParallelCardReviewsEventBlocksAndSiblingIsolation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-stats-obs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	baseTime := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	now := baseTime
	s.SetACPClock(func() time.Time { return now })

	proj := mustCreateRevmuxProject(t, s, "tr-obs-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Parallel card reviews observability", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Card B", nil, nil)
	cardC := mustAddTaskResultCard(t, s, req.ID, "Card C", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Card D Independent", nil, nil)
	baseSHA := strings.Repeat("a", 40)
	for _, cid := range []string{cardA.ID, cardB.ID, cardC.ID, cardD.ID} {
		pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cid, baseSHA)
	}

	// Move A, B, C to review with distinct candidate SHAs; leave D planned & ready!
	shaA := strings.Repeat("1", 40)
	shaB := strings.Repeat("2", 40)
	shaC := strings.Repeat("3", 40)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v1"})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	cardC = mustMoveTaskResultCard(t, s, req.ID, cardC.ID, cardC.ID, RequestInput{State: "development", ExpectedVersion: cardC.Version})
	cardC = mustMoveTaskResultCard(t, s, req.ID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, Revision: shaC, Evidence: "C v1"})

	// Card A passes with complete telemetry; Card B fails on 1/1 limit -> review block; Card C passes overlapping A!
	durA, tokA := int64(29000), int64(8000)
	rvA := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, cardA.ID, shaA, domain.RequestReviewPassed, 0, 5, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceReport,
		DurationMS: &durA, Tokens: &tokA,
	})
	now = baseTime.Add(25 * time.Second)
	rvB := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, cardB.ID, shaB, domain.RequestReviewFailed, 1, 1, nil)
	now = baseTime.Add(30 * time.Second)
	rvC := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, cardC.ID, shaC, domain.RequestReviewPassed, 0, 5, nil)

	// Pin deterministic overlapping execution intervals:
	//   A: created +5s, started +10s, finished +40s (30s)
	//   B: created +12s, started +15s, finished +25s (10s, nested inside A; review block starts at +25s!)
	//   C: created +28s, started +30s, finished +50s (20s, overlaps A -> merged during_review [10s, 50s) = 40s!)
	mustUpdateCardReviewTimestampsForTest(t, s, rvA.ID, baseTime.Add(5*time.Second), baseTime.Add(10*time.Second), baseTime.Add(40*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rvB.ID, baseTime.Add(12*time.Second), baseTime.Add(15*time.Second), baseTime.Add(25*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rvC.ID, baseTime.Add(28*time.Second), baseTime.Add(30*time.Second), baseTime.Add(50*time.Second))
	// Align Card B's work_blocked event timestamp to +25s.
	if _, err := s.db.ExecContext(ctx, `UPDATE request_events SET occurred_at=? WHERE request_id=? AND kind='work_blocked'`,
		baseTime.Add(25*time.Second).Format(time.RFC3339Nano), req.ID); err != nil {
		t.Fatal(err)
	}
	// Seed a card_acceptance_run on Card A [45s, 55s) so union(reviews, acceptance) = [5s, 55s) with review_run = 40s and acceptance = 10s.
	seedCardAcceptanceRunRowForTest(t, s, proj.ID, req.ID, cardA.ID, 1, shaA, domain.AcceptanceCheckPassed,
		baseTime.Add(45*time.Second), baseTime.Add(45*time.Second), baseTime.Add(55*time.Second), "")

	asOf := baseTime.Add(85 * time.Second)
	assertParallelCardReviewsStats(t, s, req.ID, cardA.ID, cardB.ID, cardC.ID, rvA.ID, rvB.ID, rvC.ID, asOf)
	assertParallelCardFlowAndRequestIsolation(t, s, proj.ID, req.ID, cardB.ID, cardD.ID, rvB.ID, asOf)
}

func assertParallelCardReviewsStats(t *testing.T, s *Store, reqID, cardAID, cardBID, cardCID, rvAID, rvBID, rvCID string, asOf time.Time) {
	t.Helper()
	rep, err := s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: asOf})
	if err != nil {
		t.Fatalf("RequestReviewsMetrics: %v", err)
	}
	if rep.Revmux.TotalRounds != 3 || len(rep.Rounds) != 3 {
		t.Fatalf("expected 3 card_reviews rounds in stats reviews, got total=%d len=%d", rep.Revmux.TotalRounds, len(rep.Rounds))
	}
	assertCardARoundMetrics(t, rep.Rounds[0], cardAID)
	if rep.Rounds[1].CardID != cardBID || rep.Rounds[2].CardID != cardCID {
		t.Fatalf("expected deterministic created_at order A,B,C, got %+v", rep.Rounds)
	}
	assertMergedDuringReviewIntervals(t, rep.ACP.Intervals, rvAID, rvBID, rvCID)
}

func assertCardARoundMetrics(t *testing.T, rd RequestReviewRoundMetrics, cardAID string) {
	t.Helper()
	if rd.CardID != cardAID || rd.ResultVersion != 1 || rd.Revmux.Status != domain.RequestReviewTelemetryComplete ||
		rd.Revmux.Tokens == nil || *rd.Revmux.Tokens != 8000 {
		t.Fatalf("unexpected Card A round metrics: %+v", rd)
	}
}

func assertMergedDuringReviewIntervals(t *testing.T, ivs []RequestReviewACPInterval, rvAID, rvBID, rvCID string) {
	t.Helper()
	if len(ivs) != 3 || ivs[0].Kind != ReviewIntervalBeforeFirstReview ||
		ivs[1].Kind != ReviewIntervalDuringReview || ivs[2].Kind != ReviewIntervalAfterLastReview {
		t.Fatalf("expected 3 merged intervals (before, merged during, after), got %+v", ivs)
	}
	during := ivs[1]
	if during.ReviewID != nil || during.Round != nil || len(during.ReviewIDs) != 3 ||
		!slices.Contains(during.ReviewIDs, rvAID) || !slices.Contains(during.ReviewIDs, rvBID) || !slices.Contains(during.ReviewIDs, rvCID) {
		t.Fatalf("merged during_review must list all 3 review_ids without single-review attribution: %+v", during)
	}
}

func assertParallelCardFlowAndRequestIsolation(t *testing.T, s *Store, projID, reqID, cardBID, cardDID, rvBID string, asOf time.Time) {
	t.Helper()
	ctx := t.Context()
	flowRep, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, AsOf: asOf})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics: %v", err)
	}
	if flowRep.Summary.Waits.ReviewRunWaitMS != 40000 ||
		flowRep.Summary.Waits.AcceptanceChecksWaitMS != 10000 ||
		flowRep.Summary.Waits.ExternalChecksWaitMS != 0 {
		t.Fatalf("unexpected flow waits: %+v", flowRep.Summary.Waits)
	}
	if flowRep.Summary.ReviewTelemetry.TotalRounds != 3 || flowRep.Summary.ReviewTelemetry.CompleteRounds != 1 {
		t.Fatalf("expected flow ReviewTelemetry TotalRounds=3 CompleteRounds=1, got %+v", flowRep.Summary.ReviewTelemetry)
	}
	assertRequestAndProjectEventBlockSeparation(t, s, projID, reqID, cardBID, cardDID, rvBID, asOf)
}

func assertRequestAndProjectEventBlockSeparation(t *testing.T, s *Store, projID, reqID, cardBID, cardDID, rvBID string, asOf time.Time) {
	t.Helper()
	ctx := t.Context()
	reqRep, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatalf("RequestMetrics: %v", err)
	}
	assertCardBBlockedAndCardDQueued(t, reqRep.Live, cardBID, cardDID, rvBID)
	if reqRep.Waits.BlockedMS != 0 || reqRep.Waits.CombinedHumanWaitMS != 0 ||
		reqRep.Waits.EventBlockedMS != 60000 || reqRep.Waits.TotalBlockedMS != 60000 {
		t.Fatalf("unexpected WaitMetric separation on review-blocked request: %+v", reqRep.Waits)
	}
	projRep, err := s.ProjectMetrics(ctx, ProjectMetricsQuery{ProjectID: projID, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatalf("ProjectMetrics: %v", err)
	}
	if projRep.Waits.PerRequestTotals.EventBlockedMS != 60000 || projRep.Waits.WallClock.EventBlockedMS != 60000 ||
		projRep.Waits.PerRequestTotals.TotalBlockedMS != 60000 || projRep.Waits.WallClock.TotalBlockedMS != 60000 {
		t.Fatalf("unexpected ProjectMetrics EventBlockedMS/TotalBlockedMS: %+v", projRep.Waits)
	}
}

func assertCardBBlockedAndCardDQueued(t *testing.T, live LiveMetrics, cardBID, cardDID, rvBID string) {
	t.Helper()
	var foundBBlocked, foundDQueued bool
	for _, b := range live.Blocked {
		if b.Participant == cardBID && b.Blocker.ReviewID == rvBID && b.Blocker.StopReason != nil && *b.Blocker.StopReason != "" {
			foundBBlocked = true
		}
	}
	for _, q := range live.Queued {
		if q.Participant == cardDID {
			foundDQueued = true
		}
	}
	if !foundBBlocked {
		t.Fatalf("Card B review block missing or cleared prematurely in live.blocked: %+v", live.Blocked)
	}
	if !foundDQueued {
		t.Fatalf("Independent sibling Card D hidden from live.queued by sibling card reviews/blocks: %+v", live.Queued)
	}
}

func mustFlowUnitIDForRequest(t *testing.T, s *Store, reqID string) string {
	t.Helper()
	var unitID string
	if err := s.db.QueryRowContext(t.Context(), `SELECT id FROM flow_units WHERE current_request_id=?`, reqID).Scan(&unitID); err != nil {
		t.Fatalf("lookup flow_unit for request %s: %v", reqID, err)
	}
	return unitID
}

// Observable failure: on task_result_v1 + review_policy=mvp, stats flow --unit
// MUST surface active repeat-stops, active review_pause (local_rework/paused),
// and review_candidate_ready with version/revision for multiple cards
// simultaneously, respect historical cutoffs (never leaking future candidate or
// cleared repeat-stop), invalidate candidate_ready after subsequent rework,
// and update snapshot_id whenever pause/repeat-stop/candidate state changes.
func TestFlowUnitReviewPauseRepeatStopCandidateReadyAndCutoffIsolation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "flow-pause-cand-cutoff.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "flow-pause-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Flow pause and candidate ready", domain.RequestReviewPolicyMVP)
	unitID := mustFlowUnitIDForRequest(t, s, req.ID)
	card1 := mustAddTaskResultCard(t, s, req.ID, "Card 1 Repeat Stop", nil, nil)
	card2 := mustAddTaskResultCard(t, s, req.ID, "Card 2 Local Rework", nil, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card1.ID, baseSHA)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card2.ID, baseSHA)

	// Card 1: v1 fail -> rework -> v2 fail (same grounded cause) -> active repeat_stop!
	const grounded = "Criterion: confirmed_shortage_only\nMechanism: serial_cardinality_tokenization\nEffect: ambiguous_item_classified_as_confirmed_shortage\n"
	card1 = mustMoveTaskResultCard(t, s, req.ID, card1.ID, card1.ID, RequestInput{State: "development", ExpectedVersion: card1.Version})
	sha1a := strings.Repeat("1", 40)
	card1 = mustMoveTaskResultCard(t, s, req.ID, card1.ID, card1.ID, RequestInput{State: "review", ExpectedVersion: card1.Version, Revision: sha1a, Evidence: "c1 v1"})
	_ = runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, card1.ID, sha1a, []domain.RequestReviewFinding{{
		ID: "c1-f1", File: "a.go", Line: 1, Severity: "major", Title: "V1", Body: grounded,
	}}, 5)
	card1 = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card1.ID, RequestInput{State: "review", ExpectedVersion: card1.Version, ReviewAction: domain.CardReviewActionRework, Reason: "fix c1"})
	sha1b := strings.Repeat("2", 40)
	card1 = mustMoveTaskResultCard(t, s, req.ID, card1.ID, card1.ID, RequestInput{State: "review", ExpectedVersion: card1.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha1b, Evidence: "c1 v2"})
	rv1b := runFailedCardReviewWithFindings(t, s, proj.ID, req.ID, card1.ID, sha1b, []domain.RequestReviewFinding{{
		ID: "c1-f2", File: "b.go", Line: 2, Severity: "major", Title: "V2", Body: grounded,
	}}, 5)
	b1 := mustReadCardReviewBudget(t, s, req.ID, card1.ID, 5)
	if b1.RepeatStop == nil {
		t.Fatalf("expected Card 1 repeat-stop active, got %+v", b1)
	}

	// Card 2: hits 1/1 limit -> owner sets local_rework pause -> developer resubmits v2 -> review_candidate_ready!
	card2 = mustMoveTaskResultCard(t, s, req.ID, card2.ID, card2.ID, RequestInput{State: "development", ExpectedVersion: card2.Version})
	sha2a := strings.Repeat("3", 40)
	card2 = mustMoveTaskResultCard(t, s, req.ID, card2.ID, card2.ID, RequestInput{State: "review", ExpectedVersion: card2.Version, Revision: sha2a, Evidence: "c2 v1"})
	rv2a := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, card2.ID, sha2a, domain.RequestReviewFailed, 1, 1, nil)
	b2 := mustReadCardReviewBudget(t, s, req.ID, card2.ID, 1)

	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card2.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv2a.ID, ExpectedBlockEventID: b2.CurrentReviewBlockEventID, Reason: "local rework on card 2",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 1}}); err != nil {
		t.Fatalf("card-review-pause: %v", err)
	}
	beforeCandAt := time.Now().UTC().Add(20 * time.Millisecond)
	flowBeforeCand, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: proj.ID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: beforeCandAt})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics before candidate: %v", err)
	}
	snapBeforeCand := flowBeforeCand.SnapshotID

	// Rework + resubmit Card 2 to v2 -> emits review_candidate_ready!
	time.Sleep(30 * time.Millisecond)
	card2 = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card2.ID, RequestInput{State: "review", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionRework, Reason: "local rework c2"})
	sha2b := strings.Repeat("4", 40)
	card2 = mustMoveTaskResultCard(t, s, req.ID, card2.ID, card2.ID, RequestInput{State: "review", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2b, Evidence: "c2 v2"})
	afterCandAt := time.Now().UTC().Add(20 * time.Millisecond)

	flowBoth, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: proj.ID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: afterCandAt})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics with both cards waiting: %v", err)
	}
	if flowBoth.SnapshotID == snapBeforeCand {
		t.Fatal("expected flow SnapshotID to change after review_candidate_ready")
	}
	item := flowBoth.Unit.Item
	if item.RequiredAction != "review_repeat_clear" {
		t.Fatalf("expected RequiredAction=review_repeat_clear when repeat_stop is active, got %q (reasons=%+v)", item.RequiredAction, item.WaitReasons)
	}
	for _, wantReason := range []string{"review_repeat_stop", "review_local_rework", "review_candidate_ready"} {
		if !slices.Contains(item.WaitReasons, wantReason) {
			t.Fatalf("expected wait_reasons to include %q, got %+v (action=%q)", wantReason, item.WaitReasons, item.RequiredAction)
		}
	}
	if len(item.ReviewCandidates) != 2 {
		t.Fatalf("expected 2 ReviewCandidates (Card 1 repeat_stop + Card 2 candidate_ready), got %+v", item.ReviewCandidates)
	}
	assertFlowCandidatesContainBoth(t, item.ReviewCandidates, card1.ID, b1.RepeatStop.StopID, card2.ID, sha2b)

	// Historical cutoff BEFORE candidate submission must NOT leak future review_candidate_ready!
	flowHist, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: proj.ID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: beforeCandAt})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics historical cutoff: %v", err)
	}
	if slices.Contains(flowHist.Unit.Item.WaitReasons, "review_candidate_ready") {
		t.Fatalf("historical cutoff leaked future review_candidate_ready: %+v", flowHist.Unit.Item)
	}

	// Rework Card 2 again -> supersedes v2 candidate_ready; clear Card 1 repeat_stop -> removes review_repeat_stop!
	time.Sleep(30 * time.Millisecond)
	card2 = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card2.ID, RequestInput{State: "review", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionRework, Reason: "second local rework"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-repeat-clear", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card1.ID,
	}, uuid.NewV4().String(), RequestInput{
		ExpectedStopID: b1.RepeatStop.StopID, ExpectedReviewID: rv1b.ID, ExpectedResultVersion: 2, ExpectedBlockEventID: b1.RepeatStop.BlockEventID,
		Strategy: domain.RepeatClearStrategyReworkNewApproach, Reason: "new approach",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err != nil {
		t.Fatalf("clear repeat-stop: %v", err)
	}
	assertFlowLocalReworkAndPausedTransitions(t, s, proj.ID, req.ID, unitID, card2, rv2a.ID)
}

func assertFlowCandidateReadyOnRevision(t *testing.T, s *Store, projID, unitID, wantRev, label string) {
	t.Helper()
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: time.Now().UTC().Add(20 * time.Millisecond)})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics (%s): %v", label, err)
	}
	if !slices.Contains(rep.Unit.Item.WaitReasons, "review_candidate_ready") ||
		rep.Unit.Item.RequiredAction != "review_continue_or_close" ||
		len(rep.Unit.Item.ReviewCandidates) != 1 || rep.Unit.Item.ReviewCandidates[0].Revision != wantRev {
		t.Fatalf("%s must expose review_candidate_ready + review_continue_or_close on %s, got %+v", label, wantRev, rep.Unit.Item)
	}
}

func assertFlowLocalReworkAndPausedTransitions(t *testing.T, s *Store, projID, reqID, unitID string, card2 domain.RequestCard, rv2aID string) {
	t.Helper()
	ctx := t.Context()
	flowAfter, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: time.Now().UTC().Add(20 * time.Millisecond)})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics after rework+clear: %v", err)
	}
	if slices.Contains(flowAfter.Unit.Item.WaitReasons, "review_repeat_stop") ||
		slices.Contains(flowAfter.Unit.Item.WaitReasons, "review_candidate_ready") ||
		!slices.Contains(flowAfter.Unit.Item.WaitReasons, "review_local_rework") ||
		flowAfter.Unit.Item.RequiredAction != "review_rework_or_resume" {
		t.Fatalf("expected review_local_rework + review_rework_or_resume after second rework + repeat-stop clear, got %+v", flowAfter.Unit.Item)
	}

	// Advance Card 2 to testing: review -> testing bumps card.version without changing result_version or SHA,
	// so review_candidate_ready MUST remain active immediately after stage_advance (before rework/resubmit)!
	time.Sleep(30 * time.Millisecond)
	sha2c := strings.Repeat("8", 40)
	sha2d := strings.Repeat("9", 40)
	card2 = mustMoveTaskResultCard(t, s, reqID, card2.ID, card2.ID, RequestInput{State: "review", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2c, Evidence: "c2 v3 review"})
	card2 = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card2.ID, RequestInput{State: "testing", ExpectedVersion: card2.Version, Reason: "advance to testing"})
	assertFlowCandidateReadyOnRevision(t, s, projID, unitID, sha2c, "review->testing stage_advance")

	card2 = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card2.ID, RequestInput{State: "testing", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework in testing"})
	card2 = mustMoveTaskResultCard(t, s, reqID, card2.ID, card2.ID, RequestInput{State: "testing", ExpectedVersion: card2.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2d, Evidence: "c2 v4 testing"})
	assertFlowCandidateReadyOnRevision(t, s, projID, unitID, sha2d, "testing-stage resubmit")

	// Switch Card 2 pause from local_rework -> paused: old review_candidate_ready MUST be suppressed!
	time.Sleep(30 * time.Millisecond)
	b2Now := mustReadCardReviewBudget(t, s, reqID, card2.ID, 1)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: reqID, CardID: card2.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModePaused, ExpectedReviewID: rv2aID, ExpectedPauseID: b2Now.Pause.PauseID, Reason: "switch to hard pause",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 1}}); err != nil {
		t.Fatalf("switch pause to paused: %v", err)
	}
	flowPaused, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: time.Now().UTC().Add(20 * time.Millisecond)})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics after switch to paused: %v", err)
	}
	if slices.Contains(flowPaused.Unit.Item.WaitReasons, "review_candidate_ready") ||
		!slices.Contains(flowPaused.Unit.Item.WaitReasons, "review_paused") ||
		flowPaused.Unit.Item.RequiredAction != "review_continue_or_resume" {
		t.Fatalf("switching local_rework->paused must suppress review_candidate_ready and report review_paused/review_continue_or_resume, got %+v", flowPaused.Unit.Item)
	}
}

func assertFlowCandidatesContainBoth(t *testing.T, cands []FlowReviewCandidate, card1ID, stopID, card2ID, sha2b string) {
	t.Helper()
	var saw1, saw2 bool
	for _, c := range cands {
		if c.CardID == card1ID && c.RepeatStopID == stopID {
			saw1 = true
		}
		if c.CardID == card2ID && c.ResultVersion == 2 && c.Revision == sha2b && c.PauseMode == domain.ReviewPauseModeLocalRework && c.ReadyAt != "" {
			saw2 = true
		}
	}
	if !saw1 || !saw2 {
		t.Fatalf("expected both Card 1 repeat_stop and Card 2 local_rework candidate, got %+v", cands)
	}
}

// Observable failure:
//  1. A pending card review on Card 1 MUST NOT halt sibling Card 2's started
//     review from emitting a during_review ACP interval in stats reviews.
//  2. A restart-interrupted card review MUST report telemetry status=unknown,
//     source=none, daemon_duration_ms=nil, gate_passed=nil, gating_count=nil.
//  3. A card_acceptance_run superseded later MUST remain active and counted at
//     historical cutoffs before the superseding run's created_at.
//  4. A mutable card_review_pauses row MUST NOT project its current pause mode
//     backward before updated_at.
func mustCreateInterruptedCardReview(t *testing.T, s *Store, projID, reqID, cardID, pendingReviewID, sha string) string {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha, Verification: "verify " + cardID}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}}); err != nil {
		t.Fatal(err)
	}
	var rvID string
	for range 3 {
		w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 8, ReviewMaxRounds: 5})
		if err != nil || w == nil || w.Review == nil {
			t.Fatalf("claim work: w=%+v err=%v", w, err)
		}
		if w.Review.CardID == cardID {
			rvID = w.Review.Review.ID
			break
		}
	}
	if rvID == "" {
		t.Fatal("failed to claim card review for interruption test")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE card_reviews SET state='pending', claim='', record=json_set(record,'$.state','pending','$.started_at','') WHERE id=?`, pendingReviewID); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverReviews(ctx); err != nil {
		t.Fatal(err)
	}
	return rvID
}

func assertPendingAndInterruptedReviews(t *testing.T, s *Store, reqID, rv2ID, rv3ID string, asOf time.Time) {
	t.Helper()
	revRep, err := s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: asOf})
	if err != nil {
		t.Fatalf("RequestReviewsMetrics: %v", err)
	}
	var sawDuringRV2, sawInterruptedRV3 bool
	for _, iv := range revRep.ACP.Intervals {
		if iv.Kind == ReviewIntervalDuringReview && iv.ReviewID != nil && *iv.ReviewID == rv2ID {
			sawDuringRV2 = true
		}
	}
	for _, rd := range revRep.Rounds {
		if rd.ReviewID == rv3ID {
			sawInterruptedRV3 = true
			if rd.State != domain.RequestReviewInterrupted || rd.Revmux.Status != domain.RequestReviewTelemetryUnknown ||
				rd.Revmux.Source != domain.RequestReviewTelemetrySourceNone || rd.DaemonDurationMS != nil ||
				rd.GatePassed != nil || rd.GatingCount != nil {
				t.Fatalf("interrupted card_review must report unknown telemetry and nil durations/gates: %+v", rd)
			}
		}
	}
	if !sawDuringRV2 || !sawInterruptedRV3 {
		t.Fatalf("expected during_review for rv2 (%v) and interrupted rv3 (%v); intervals=%+v rounds=%+v",
			sawDuringRV2, sawInterruptedRV3, revRep.ACP.Intervals, revRep.Rounds)
	}
	// Also verify stored CardReview JSON for interrupted rv3 has nil Telemetry (never persisted as unavailable!).
	var rawRV3 []byte
	if err := s.db.QueryRowContext(t.Context(), "SELECT record FROM card_reviews WHERE id=?", rv3ID).Scan(&rawRV3); err != nil {
		t.Fatal(err)
	}
	var storedRV3 domain.CardReview
	if err := json.Unmarshal(rawRV3, &storedRV3); err != nil {
		t.Fatal(err)
	}
	if storedRV3.Telemetry != nil {
		t.Fatalf("recoverCardReviewsTx must leave Telemetry nil on interrupted CardReview, got %+v", storedRV3.Telemetry)
	}
}

func assertFlowAcceptanceAndPauseHonestyCutoffs(t *testing.T, s *Store, projID, unitID string, baseTime time.Time) {
	t.Helper()
	ctx := t.Context()
	flowAt35, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: baseTime.Add(35 * time.Second)})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics at +35s: %v", err)
	}
	if flowAt35.Unit.Item.Waits.AcceptanceChecksWaitMS != 20000 || !slices.Contains(flowAt35.Unit.Item.WaitReasons, "check_running") {
		t.Fatalf("expected ar1 active at +35s (20000ms, check_running), got waits=%+v reasons=%+v", flowAt35.Unit.Item.Waits, flowAt35.Unit.Item.WaitReasons)
	}
	if slices.Contains(flowAt35.Unit.Item.WaitReasons, "review_local_rework") {
		t.Fatalf("mutable pause leaked backward before updated_at (+42s): %+v", flowAt35.Unit.Item)
	}

	flowAt60, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, Bucket: FlowBucketDay, UnitID: unitID, AsOf: baseTime.Add(60 * time.Second)})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics at +60s: %v", err)
	}
	if flowAt60.Unit.Item.Waits.AcceptanceChecksWaitMS != 35000 {
		t.Fatalf("expected AcceptanceChecksWaitMS=35000 at +60s, got %+v", flowAt60.Unit.Item.Waits)
	}
	if !slices.Contains(flowAt60.Unit.Item.WaitReasons, "review_local_rework") {
		t.Fatalf("expected review_local_rework visible at +60s, got %+v", flowAt60.Unit.Item.WaitReasons)
	}
}

func TestTaskResultStatsPendingSiblingInterruptedAndAcceptanceCutoff(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-edge-cutoffs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	baseTime := time.Date(2027, 1, 2, 11, 0, 0, 0, time.UTC)
	s.SetACPClock(func() time.Time { return baseTime })

	proj := mustCreateRevmuxProject(t, s, "tr-edge-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Pending sibling, interrupted review, and cutoff honesty", domain.RequestReviewPolicyMVP)
	unitID := mustFlowUnitIDForRequest(t, s, req.ID)
	card1 := mustAddTaskResultCard(t, s, req.ID, "Card 1 Pending + Acceptance", nil, nil)
	card2 := mustAddTaskResultCard(t, s, req.ID, "Card 2 Started + Paused", nil, nil)
	card3 := mustAddTaskResultCard(t, s, req.ID, "Card 3 Interrupted", nil, nil)
	baseSHA := strings.Repeat("b", 40)
	sha1, sha2, sha3 := strings.Repeat("5", 40), strings.Repeat("6", 40), strings.Repeat("7", 40)
	for _, pair := range []struct {
		c   *domain.RequestCard
		sha string
	}{{&card1, sha1}, {&card2, sha2}, {&card3, sha3}} {
		pinReadyCardWorkspaceForTest(t, s, proj, req.ID, pair.c.ID, baseSHA)
		*pair.c = mustMoveTaskResultCard(t, s, req.ID, pair.c.ID, pair.c.ID, RequestInput{State: "development", ExpectedVersion: pair.c.Version})
		*pair.c = mustMoveTaskResultCard(t, s, req.ID, pair.c.ID, pair.c.ID, RequestInput{State: "review", ExpectedVersion: pair.c.Version, Revision: pair.sha, Evidence: "v1"})
	}

	// Finish Card 2 first so ClaimProjectWork claims Card 2 deterministically before Card 1 is queued pending.
	rv2 := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, card2.ID, sha2, domain.RequestReviewFailed, 1, 1, nil)
	b2 := mustReadCardReviewBudget(t, s, req.ID, card2.ID, 1)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card2.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv2.ID, ExpectedBlockEventID: b2.CurrentReviewBlockEventID, Reason: "local rework",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 1}}); err != nil {
		t.Fatal(err)
	}
	rv1 := mustQueueCardReviewForTest(t, s, req.ID, card1.ID, sha1)
	rv3ID := mustCreateInterruptedCardReview(t, s, proj.ID, req.ID, card3.ID, rv1.ID, sha3)

	mustUpdateCardReviewTimestampsForTest(t, s, rv1.ID, baseTime.Add(5*time.Second), time.Time{}, time.Time{})
	mustUpdateCardReviewTimestampsForTest(t, s, rv2.ID, baseTime.Add(10*time.Second), baseTime.Add(12*time.Second), baseTime.Add(30*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rv3ID, baseTime.Add(33*time.Second), baseTime.Add(35*time.Second), baseTime.Add(45*time.Second))
	if _, err := s.db.ExecContext(ctx, `UPDATE card_review_pauses SET paused_at=?, updated_at=? WHERE card_id=?`,
		baseTime.Add(32*time.Second).Format(time.RFC3339Nano), baseTime.Add(42*time.Second).Format(time.RFC3339Nano), card2.ID); err != nil {
		t.Fatal(err)
	}
	ar2ID := seedCardAcceptanceRunRowForTest(t, s, proj.ID, req.ID, card1.ID, 1, sha1, domain.AcceptanceCheckPassed,
		baseTime.Add(40*time.Second), baseTime.Add(40*time.Second), baseTime.Add(50*time.Second), "")
	_ = seedCardAcceptanceRunRowForTest(t, s, proj.ID, req.ID, card1.ID, 1, sha1, domain.AcceptanceCheckRunning,
		baseTime.Add(15*time.Second), baseTime.Add(15*time.Second), time.Time{}, ar2ID)

	assertPendingAndInterruptedReviews(t, s, req.ID, rv2.ID, rv3ID, baseTime.Add(60*time.Second))
	assertFlowAcceptanceAndPauseHonestyCutoffs(t, s, proj.ID, unitID, baseTime)
}

// Observable failure:
//  1. A pre-execution preflight error at +20s occurring between overlapping
//     reviews A [10s,40s) and C [30s,50s) MUST NOT split the merged
//     during_review [10s,50s) or emit empty between_reviews, and MUST report
//     telemetry status=unavailable (not unknown).
//  2. Two pending card reviews after [10s,50s) MUST emit trailing
//     between_reviews (not after_last_review) with nil single-review refs.
//  3. Retrying a hard-failed card_acceptance_run (attempt=1 unavailable ->
//     attempt=2 passed on the same card/result_version/revision) MUST NOT keep
//     attempt 1's hard failure in attempt 2's wake group and MUST respect
//     historical asOf cutoffs.
func TestTaskResultStatsPreflightErrorMergeMultiplePendingAndRetryAcceptanceWake(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "tr-preflight-retry.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	baseTime := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	s.SetACPClock(func() time.Time { return baseTime })

	proj := mustCreateRevmuxProject(t, s, "tr-preflight-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "Preflight merge, multi-pending, and retry acceptance wake", domain.RequestReviewPolicyMVP)
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Card B Preflight", nil, nil)
	cardC := mustAddTaskResultCard(t, s, req.ID, "Card C", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Card D Pending 1", nil, nil)
	cardE := mustAddTaskResultCard(t, s, req.ID, "Card E Pending 2", nil, nil)
	baseSHA := strings.Repeat("c", 40)
	for i, c := range []*domain.RequestCard{&cardA, &cardB, &cardC, &cardD, &cardE} {
		pinReadyCardWorkspaceForTest(t, s, proj, req.ID, c.ID, baseSHA)
		*c = mustMoveTaskResultCard(t, s, req.ID, c.ID, c.ID, RequestInput{State: "development", ExpectedVersion: c.Version})
		sha := strings.Repeat(strconv.Itoa(i+1), 40)
		*c = mustMoveTaskResultCard(t, s, req.ID, c.ID, c.ID, RequestInput{State: "review", ExpectedVersion: c.Version, Revision: sha, Evidence: "v1"})
	}

	rvA := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, cardA.ID, strings.Repeat("1", 40), domain.RequestReviewPassed, 0, 5, nil)
	rvC := mustFinishOneCardReviewWithTelemetry(t, s, proj.ID, req.ID, cardC.ID, strings.Repeat("3", 40), domain.RequestReviewPassed, 0, 5, nil)
	rvB := mustQueueCardReviewForTest(t, s, req.ID, cardB.ID, strings.Repeat("2", 40))
	// ReconcileUnservicedReviews fails Card B at preflight (without revmux worker) -> must persist telemetry=unavailable!
	if err := s.ReconcileUnservicedReviews(ctx, map[string]bool{}); err != nil {
		t.Fatalf("ReconcileUnservicedReviews: %v", err)
	}
	rvD := mustQueueCardReviewForTest(t, s, req.ID, cardD.ID, strings.Repeat("4", 40))
	rvE := mustQueueCardReviewForTest(t, s, req.ID, cardE.ID, strings.Repeat("5", 40))

	mustUpdateCardReviewTimestampsForTest(t, s, rvA.ID, baseTime.Add(5*time.Second), baseTime.Add(10*time.Second), baseTime.Add(40*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rvB.ID, baseTime.Add(15*time.Second), time.Time{}, baseTime.Add(20*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rvC.ID, baseTime.Add(25*time.Second), baseTime.Add(30*time.Second), baseTime.Add(50*time.Second))
	mustUpdateCardReviewTimestampsForTest(t, s, rvD.ID, baseTime.Add(52*time.Second), time.Time{}, time.Time{})
	mustUpdateCardReviewTimestampsForTest(t, s, rvE.ID, baseTime.Add(54*time.Second), time.Time{}, time.Time{})

	assertPreflightErrorMergedAndMultiPending(t, s, req.ID, rvA.ID, rvB.ID, rvC.ID, baseTime.Add(60*time.Second))
	assertRetriedCardAcceptanceWakeIsolation(t, s, proj.ID, req.ID, cardA.ID, strings.Repeat("1", 40), baseTime)
}

func mustQueueCardReviewForTest(t *testing.T, s *Store, reqID, cardID, sha string) domain.CardReview {
	t.Helper()
	res, err := s.MutateRequestVerified(t.Context(), RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha, Verification: "verify " + cardID}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("queue card review(%s): %v", cardID, err)
	}
	var rv domain.CardReview
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		t.Fatal(err)
	}
	return rv
}

func assertPreflightErrorMergedAndMultiPending(t *testing.T, s *Store, reqID, rvAID, rvBID, rvCID string, asOf time.Time) {
	t.Helper()
	rep, err := s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: asOf})
	if err != nil {
		t.Fatalf("RequestReviewsMetrics: %v", err)
	}
	var sawPreflightUnavail bool
	for _, rd := range rep.Rounds {
		if rd.ReviewID == rvBID {
			sawPreflightUnavail = true
			if rd.State != domain.RequestReviewError || rd.Revmux.Status != domain.RequestReviewTelemetryUnavailable || rd.Revmux.RecordedAt == nil {
				t.Fatalf("preflight error card review must report unavailable telemetry, got %+v", rd)
			}
		}
	}
	if !sawPreflightUnavail {
		t.Fatalf("missing preflight error round %s in %+v", rvBID, rep.Rounds)
	}
	// Expect exactly 3 intervals: before_first_review, merged during_review [10s,50s) with [A,C], trailing between_reviews (2 pending).
	if len(rep.ACP.Intervals) != 3 ||
		rep.ACP.Intervals[0].Kind != ReviewIntervalBeforeFirstReview ||
		rep.ACP.Intervals[1].Kind != ReviewIntervalDuringReview ||
		rep.ACP.Intervals[2].Kind != ReviewIntervalBetweenReviews {
		t.Fatalf("expected [before_first_review, merged during_review, between_reviews(2 pending)], got %+v", rep.ACP.Intervals)
	}
	during := rep.ACP.Intervals[1]
	if len(during.ReviewIDs) != 2 || !slices.Contains(during.ReviewIDs, rvAID) || !slices.Contains(during.ReviewIDs, rvCID) || slices.Contains(during.ReviewIDs, rvBID) {
		t.Fatalf("expected merged during_review with only [A,C], got %+v", during)
	}
	trailing := rep.ACP.Intervals[2]
	if trailing.BeforeRound != nil || trailing.BeforeReviewID != nil {
		t.Fatalf("expected nil before_round/before_review_id for 2 pending reviews, got %+v", trailing)
	}
}

func assertRetriedCardAcceptanceWakeIsolation(t *testing.T, s *Store, projID, reqID, cardID, sha string, baseTime time.Time) {
	t.Helper()
	t10 := baseTime.Add(10 * time.Second)
	t20 := baseTime.Add(20 * time.Second)
	t30 := baseTime.Add(30 * time.Second)
	t40 := baseTime.Add(40 * time.Second)
	ar2ID := uuid.NewV4().String()
	// Attempt 1: unavailable at +20s, superseded by Attempt 2 (created +30s, passed +40s).
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO card_acceptance_runs(
 id,request_id,card_id,result_version,project_id,criteria_version,check_id,verifier_profile,
 verifier_config_digest,revision,artifact_digest,state,attempt,claim,summary,exit_code,
 started_at,finished_at,superseded_by,created_at
) VALUES
 (?,?,?,1,?,1,'unit','default','sha256:t',?,'','unavailable',1,'','env err',NULL,?,?,?,?),
 (?,?,?,1,?,1,'unit','default','sha256:t',?,'','passed',2,'','ok',0,?,?,?,?)`,
		uuid.NewV4().String(), reqID, cardID, projID, sha, t10.Format(time.RFC3339Nano), t20.Format(time.RFC3339Nano), ar2ID, t10.Format(time.RFC3339Nano),
		ar2ID, reqID, cardID, projID, sha, t30.Format(time.RFC3339Nano), t40.Format(time.RFC3339Nano), "", t30.Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("seed retried card acceptance runs: %v", err)
	}
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ds, err := loadMetricsDataset(t.Context(), tx, "", reqID)
	if err != nil {
		t.Fatal(err)
	}
	var wakesAt35, wakesAt50 []time.Time
	considerAcceptanceCheckCoordinatorWakes(reqID, ds, baseTime.Add(35*time.Second), func(ts time.Time) { wakesAt35 = append(wakesAt35, ts) })
	considerAcceptanceCheckCoordinatorWakes(reqID, ds, baseTime.Add(50*time.Second), func(ts time.Time) { wakesAt50 = append(wakesAt50, ts) })
	if len(wakesAt35) != 0 {
		t.Fatalf("expected 0 coordinator wakes at historical cutoff +35s (attempt 1 unavailable, attempt 2 running), got %v", wakesAt35)
	}
	if len(wakesAt50) != 1 || !wakesAt50[0].Equal(t40) {
		t.Fatalf("expected exactly 1 coordinator wake at +40s from attempt 2 passed, got %v", wakesAt50)
	}
}
