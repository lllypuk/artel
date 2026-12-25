package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Observable failure: acceptance criterion 3 timeline, post-close CI check
// between close and delivery, and historical cutoff projection could miscompute
// age, WIP, lead time, wait-to-start, or clip post-close checks to zero.
func TestFlowMetricsCriterion3AndPostCloseCI(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	baseSHA := strings.Repeat("0", 40)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	mergeSHA := strings.Repeat("3", 40)

	// 09:00 arrive, 09:10 start1, 09:40 close1, 09:45 attempt2, 09:55 close2,
	// 10:00-10:08 CI, 10:10 confirmed delivery.
	r1, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "criterion 3", FlowTargetBranch: "main"})
	mustCompleteRequest(t, s, r1.ID, sha1, &now, base.Add(10*time.Minute), base.Add(40*time.Minute))

	now = base.Add(45 * time.Minute)
	r2, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "criterion 3 retry", FlowPreviousRequest: r1.ID})
	mustCompleteRequest(t, s, r2.ID, sha2, &now, base.Add(46*time.Minute), base.Add(55*time.Minute))

	now = base.Add(60 * time.Minute) // 10:00
	ci := mustStartFlowCheck(t, s, r1.FlowUnitID, StartFlowCheckInput{
		RequestID: r2.ID, Kind: domain.FlowCheckKindCI, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha2,
	})
	now = base.Add(68 * time.Minute) // 10:08
	if _, err := s.FinishFlowCheck(t.Context(), r1.FlowUnitID, ci.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomePassed}); err != nil {
		t.Fatal(err)
	}

	now = base.Add(70 * time.Minute) // 10:10
	if _, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: r2.ID, Revision: sha2, DeliveredAt: base.Add(70 * time.Minute).Format(time.RFC3339Nano),
		TargetBranch: "main", TargetRevision: mergeSHA,
	}); err != nil {
		t.Fatal(err)
	}

	// Cutoff at 09:50: age=40m, WIP=1, throughput=0, and unit history must hide future delivery revisions.
	assertCriterion3At0950(t, s, p.ID, r1.FlowUnitID, base)

	// Window [09:30, 10:30): throughput=1, lead_time=60m, wait_to_start=10m, post-close CI=8m.
	from0930 := base.Add(30 * time.Minute)
	to1030 := base.Add(90 * time.Minute)
	repWin, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p.ID, From: &from0930, To: &to1030, AsOf: base.Add(90 * time.Minute), UnitID: r1.FlowUnitID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repWin.Summary.Throughput.Total != 1 || repWin.Summary.WIP != 0 {
		t.Fatalf("unexpected [09:30,10:30) summary: %+v", repWin.Summary)
	}
	if repWin.Summary.LeadTime.TargetBranch.MedianMS == nil || *repWin.Summary.LeadTime.TargetBranch.MedianMS != float64((60*time.Minute).Milliseconds()) {
		t.Fatalf("expected target_branch median=60m, got %+v", repWin.Summary.LeadTime.TargetBranch)
	}
	if repWin.Summary.WaitToStartMS.AvgMS == nil || *repWin.Summary.WaitToStartMS.AvgMS != float64((10*time.Minute).Milliseconds()) {
		t.Fatalf("expected wait_to_start=10m, got %+v", repWin.Summary.WaitToStartMS)
	}
	if repWin.Summary.Waits.ExternalChecksWaitMS != (8 * time.Minute).Milliseconds() {
		t.Fatalf("expected post-close CI=8m, got %d ms", repWin.Summary.Waits.ExternalChecksWaitMS)
	}
	if repWin.Unit == nil || len(repWin.Unit.Attempts) != 2 {
		t.Fatalf("expected 2 attempts in unit history, got %+v", repWin.Unit)
	}
}

func assertCriterion3At0950(t *testing.T, s *Store, projectID, unitID string, base time.Time) {
	t.Helper()
	fromEarly := base
	to0950 := base.Add(50 * time.Minute)
	rep0950, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, From: &fromEarly, To: &to0950, AsOf: base.Add(50 * time.Minute), List: FlowListWIP,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep0950.Summary.WIP != 1 || rep0950.Summary.Throughput.Total != 0 || rep0950.List == nil || len(rep0950.List.Items) != 1 {
		t.Fatalf("unexpected 09:50 report: summary=%+v list=%+v", rep0950.Summary, rep0950.List)
	}
	if got := rep0950.List.Items[0].AgeMS; got == nil || *got != (40*time.Minute).Milliseconds() {
		t.Fatalf("expected 09:50 age=40m, got %v", got)
	}
	rep0950Unit, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, From: &fromEarly, To: &to0950, AsOf: base.Add(50 * time.Minute), UnitID: unitID,
	})
	if err != nil || rep0950Unit.Unit == nil {
		t.Fatalf("09:50 unit history failed: %+v err=%v", rep0950Unit.Unit, err)
	}
	if rep0950Unit.Unit.DeliveredRev != "" || rep0950Unit.Unit.TargetRev != "" {
		t.Fatalf("09:50 unit history must not expose future delivery revisions: %+v", rep0950Unit.Unit)
	}
}

// Observable failure: acceptance criterion 4 overlapping decision and two checks
// could double-count or misattribute owner-token answers as human.
func TestFlowMetricsCriterion4OverlapAndResponderAttribution(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	baseSHA := strings.Repeat("0", 40)
	sha1 := strings.Repeat("1", 40)

	r, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "overlap check"})
	now = base.Add(10 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}

	// Decision 09:30-09:40 answered via owner token WITHOUT responder_kind -> unknown.
	now = base.Add(30 * time.Minute)
	decRes, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "ask"}, uuid.NewV4().String(), RequestInput{
		Question: "Choose?", Scope: "request", Options: []string{"A", "B"}, Recommendation: "A",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(decRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	now = base.Add(35 * time.Minute)
	c1 := mustStartFlowCheck(t, s, r.FlowUnitID, StartFlowCheckInput{RequestID: r.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha1})
	now = base.Add(40 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.RequestOwner, DecisionID: dec.ID, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "A"}); err != nil {
		t.Fatal(err)
	}
	now = base.Add(42 * time.Minute)
	c2 := mustStartFlowCheck(t, s, r.FlowUnitID, StartFlowCheckInput{RequestID: r.ID, Kind: domain.FlowCheckKindCI, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha1})
	now = base.Add(45 * time.Minute)
	if _, err := s.FinishFlowCheck(t.Context(), r.FlowUnitID, c1.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomePassed}); err != nil {
		t.Fatal(err)
	}
	now = base.Add(50 * time.Minute)
	if _, err := s.FinishFlowCheck(t.Context(), r.FlowUnitID, c2.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomePassed}); err != nil {
		t.Fatal(err)
	}

	seedSecondUnitDecision(t, s, p.ID, base, &now)

	from := base
	to := base.Add(60 * time.Minute)
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, From: &from, To: &to, AsOf: to, UnitID: r.FlowUnitID})
	if err != nil {
		t.Fatal(err)
	}
	uw := rep.Unit.Item.Waits
	if uw.DecisionWaitMS != (10*time.Minute).Milliseconds() ||
		uw.CheckWaitMS != (15*time.Minute).Milliseconds() ||
		uw.DecisionAndCheckCombinedMS != (20*time.Minute).Milliseconds() ||
		uw.DecisionAndCheckOverlapMS != (5*time.Minute).Milliseconds() {
		t.Fatalf("criterion 4 unit wait algebra mismatch: %+v", uw)
	}
	sw := rep.Summary.Waits
	if sw.DecisionWaitMS != (20*time.Minute).Milliseconds() ||
		sw.CheckWaitMS != (15*time.Minute).Milliseconds() ||
		sw.DecisionAndCheckCombinedMS != (30*time.Minute).Milliseconds() ||
		sw.DecisionAndCheckOverlapMS != (5*time.Minute).Milliseconds() {
		t.Fatalf("cross-unit wait sum must preserve independent waits without cross-unit overlap: %+v", sw)
	}
	if sw.HumanResponderWaitMS != 0 || sw.UnknownResponderWaitMS != (20*time.Minute).Milliseconds() {
		t.Fatalf("owner token without responder_kind must stay unknown: %+v", sw)
	}
}

func seedSecondUnitDecision(t *testing.T, s *Store, projectID string, base time.Time, now *time.Time) {
	t.Helper()
	*now = base
	r2, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: projectID, Goal: "second unit decision"})
	*now = base.Add(10 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r2.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	*now = base.Add(30 * time.Minute)
	dec2Res, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r2.ID, Actor: domain.Coordinator, Action: "ask"}, uuid.NewV4().String(), RequestInput{
		Question: "Choose 2?", Scope: "request", Options: []string{"A", "B"}, Recommendation: "A",
	})
	if err != nil {
		t.Fatal(err)
	}
	var dec2 domain.RequestDecision
	if err := json.Unmarshal(dec2Res.Body, &dec2); err != nil {
		t.Fatal(err)
	}
	*now = base.Add(40 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r2.ID, Actor: domain.RequestOwner, DecisionID: dec2.ID, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "A"}); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: structured review-limit block without ACP turn could be
// missed, degraded event without participant could open a phantom block, or
// overlapping ACP turn + work_blocked event could double-count block duration.
func TestFlowMetricsBlockEventsDegradedAndTwoDenominators(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)

	// Unit 1: attempt 1 closed_external (with external_completion), attempt 2 done + confirmed -> external assisted delivery!
	r1, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "mixed assist", FlowTargetBranch: "main"})
	mustBlockAndCloseExternal(t, s, p.ID, r1.ID, sha1, &now, base.Add(5*time.Minute), base.Add(15*time.Minute))
	now = base.Add(20 * time.Minute)
	r2, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "clean finish", FlowPreviousRequest: r1.ID})
	mustCompleteRequest(t, s, r2.ID, sha2, &now, base.Add(21*time.Minute), base.Add(30*time.Minute))
	now = base.Add(35 * time.Minute)
	if _, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: r2.ID, Revision: sha2, DeliveredAt: base.Add(35 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha2,
	}); err != nil {
		t.Fatal(err)
	}

	// Unit 2: review-limit work_blocked without ACP turn (10m) + degraded event without participant (0m).
	now = base.Add(40 * time.Minute)
	rBlk, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "review stop block"})
	now = base.Add(41 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: rBlk.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	// Insert structured review-limit block event for coordinator at +45m and degraded event (no participant) at +46m.
	insertSyntheticBlockEvent(t, s, p.ID, rBlk.ID, base.Add(45*time.Minute), domain.RequestBlockSourceReview, domain.Coordinator, domain.RequestReviewFailed)
	insertSyntheticBlockEvent(t, s, p.ID, rBlk.ID, base.Add(46*time.Minute), domain.RequestBlockSourceReview, "", domain.RequestReviewDegraded)

	// Two parallel cards on rBlk in development & review -> WIP=1, both stages shown.
	addAndMoveParallelCards(t, s, rBlk.ID, sha1, &now, base.Add(42*time.Minute))

	from := base
	to := base.Add(55 * time.Minute)
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, From: &from, To: &to, AsOf: to, List: FlowListWIP})
	if err != nil {
		t.Fatal(err)
	}
	// Check two denominators: 3 linked requests created (r1 closed_external, r2 autonomous done, rBlk open); 1 delivered unit (external assisted via attempt 1).
	aut := rep.Summary.Autonomy
	if aut.LinkedRequestsCreated != 3 || aut.AutonomousAccepted != 1 || aut.ClosedExternal != 1 || aut.NotCompleted != 1 ||
		aut.DeliveredUnitsInWindow != 1 || aut.ExternalAssistedDeliveredUnits != 1 {
		t.Fatalf("unexpected two-denominator autonomy summary: %+v", aut)
	}
	if rep.List == nil || len(rep.List.Items) != 1 || rep.List.Items[0].UnitID != rBlk.FlowUnitID {
		t.Fatalf("expected rBlk as sole WIP unit: %+v", rep.List)
	}
	wipItem := rep.List.Items[0]
	if len(wipItem.ActiveCardStages) != 2 || wipItem.ActiveCardStages[0] != "development" || wipItem.ActiveCardStages[1] != "review" {
		t.Fatalf("expected parallel stages [development review], got %v", wipItem.ActiveCardStages)
	}
	if wipItem.Waits.BlockWaitMS != (10 * time.Minute).Milliseconds() {
		t.Fatalf("expected 10m block wait from coordinator review block (ignoring participant-less degraded), got %d ms", wipItem.Waits.BlockWaitMS)
	}
}

func insertSyntheticBlockEvent(t *testing.T, s *Store, projectID, reqID string, at time.Time, source, participant string, revState domain.RequestReviewState) {
	t.Helper()
	evID := uuid.NewV4().String()
	rec, err := json.Marshal(domain.RequestEvent{
		EventID: evID, Kind: domain.RequestEventWorkBlocked, RequestID: reqID, ProjectID: projectID,
		OccurredAt: at.Format(time.RFC3339Nano), BlockSource: source, Participant: participant,
		ReviewID: uuid.NewV4().String(), ReviewState: string(revState),
	})
	if err != nil {
		t.Fatal(err)
	}
	mustExecStore(t, s, `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record) VALUES(?,?,?,?,?,?)`,
		evID, reqID, projectID, domain.RequestEventWorkBlocked, at.Format(time.RFC3339Nano), string(rec))
}

func addAndMoveParallelCards(t *testing.T, s *Store, reqID, sha string, clock *time.Time, at time.Time) {
	t.Helper()
	*clock = at
	addCard := func(title string) string {
		res, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: title})
		if err != nil {
			t.Fatal(err)
		}
		var c domain.RequestCard
		if err := json.Unmarshal(res.Body, &c); err != nil {
			t.Fatal(err)
		}
		return c.ID
	}
	c1 := addCard("dev card")
	c2 := addCard("review card")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: c1, CardID: c1, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 1, State: "development"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: c2, CardID: c2, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 1, State: "development"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: c2, CardID: c2, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 2, State: "review", Revision: sha}); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: DST calendar boundaries, weekly Monday alignment, median
// parity, pagination cursors, and stale_snapshot detection on late writes could fail.
func TestFlowMetricsCalendarDSTMedsSnapshotAndPagination(t *testing.T) {
	// DST spring-forward in America/New_York: 2026-03-08 has 23 hours.
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	startLocal := time.Date(2026, 3, 7, 0, 0, 0, 0, loc)
	now := startLocal.Add(2 * time.Hour).UTC()
	s, p := openFlowTestStore(t, &now)
	sha := strings.Repeat("9", 40)

	// Create 3 units with lead times 10m, 30m, 50m (odd median=30m), then a 4th with 70m (even median=40m).
	for i, mins := range []int{10, 30, 50} {
		now = startLocal.Add(time.Duration(i+1) * time.Hour).UTC()
		in := RequestInput{ProjectID: p.ID, Goal: "dst unit"}
		if i == 0 {
			in.FlowTimezone = "America/New_York"
		}
		r, _, _ := mustCreateFlowRequest(t, s, in)
		mustCompleteRequest(t, s, r.ID, sha, &now, now.Add(5*time.Minute), now.Add(time.Duration(5+mins)*time.Minute))
	}

	from := startLocal.UTC()
	to := startLocal.AddDate(0, 0, 3).UTC() // 2026-03-07, 03-08 (23h DST), 03-09
	now = to
	repDay, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p.ID, From: &from, To: &to, Bucket: FlowBucketDay, AsOf: to, List: FlowListDelivered, Limit: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(repDay.Series) != 3 {
		t.Fatalf("expected 3 calendar day buckets across DST, got %d", len(repDay.Series))
	}
	bDSTStart, _ := parseRequiredRFC3339(repDay.Series[1].Start)
	bDSTEnd, _ := parseRequiredRFC3339(repDay.Series[1].End)
	if bDSTEnd.Sub(bDSTStart) != 23*time.Hour {
		t.Fatalf("expected 23h DST day bucket on 2026-03-08, got %v", bDSTEnd.Sub(bDSTStart))
	}
	if repDay.Summary.LeadTime.All.MedianMS == nil || *repDay.Summary.LeadTime.All.MedianMS != float64((30*time.Minute).Milliseconds()) {
		t.Fatalf("expected odd median 30m, got %+v", repDay.Summary.LeadTime.All)
	}
	// Verify CFD mutually exclusive totals equal unit count.
	if cfd := repDay.Series[2].CFD; cfd.Total != 3 || cfd.Delivered != 3 {
		t.Fatalf("unexpected CFD on final bucket: %+v", cfd)
	}

	assertFlowPaginationStaleAndWeekly(t, s, p.ID, startLocal, from, to, sha, &now, repDay)
}

func assertFlowPaginationStaleAndWeekly(t *testing.T, s *Store, projectID string, startLocal, from, to time.Time, sha string, now *time.Time, repDay ProjectFlowMetricsReport) {
	t.Helper()
	if repDay.List == nil || repDay.List.Total != 3 || len(repDay.List.Items) != 1 || repDay.List.NextCursor == nil {
		t.Fatalf("expected first page of 3 delivered units, got %+v", repDay.List)
	}
	page2, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, SnapshotID: repDay.SnapshotID, List: FlowListDelivered, After: *repDay.List.NextCursor, Limit: 2,
	})
	if err != nil || page2.List == nil || len(page2.List.Items) != 2 || page2.List.NextCursor != nil {
		t.Fatalf("unexpected page2: list=%+v err=%v", page2.List, err)
	}
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, SnapshotID: repDay.SnapshotID, List: FlowListWIP, After: *repDay.List.NextCursor,
	})
	assertDomainCode(t, err, "invalid_request")

	*now = startLocal.Add(10 * time.Hour).UTC()
	r4, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: projectID, Goal: "fourth unit"})
	mustCompleteRequest(t, s, r4.ID, sha, now, now.Add(5*time.Minute), now.Add(75*time.Minute))
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, SnapshotID: repDay.SnapshotID, List: FlowListDelivered,
	})
	assertDomainCode(t, err, "stale_snapshot")

	repWeek, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projectID, From: &from, To: &to, Bucket: FlowBucketWeek, AsOf: to,
	})
	if err != nil {
		t.Fatal(err)
	}
	if repWeek.Summary.LeadTime.All.MedianMS == nil || *repWeek.Summary.LeadTime.All.MedianMS != float64((40*time.Minute).Milliseconds()) {
		t.Fatalf("expected even median 40m, got %+v", repWeek.Summary.LeadTime.All)
	}
	if len(repWeek.Series) < 1 || repWeek.Series[0].Label != "2026-03-02" {
		t.Fatalf("expected Monday week label 2026-03-02, got %+v", repWeek.Series)
	}
	tooFar := startLocal.AddDate(0, 0, 367).UTC()
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: projectID, From: &from, To: &tooFar, AsOf: tooFar})
	assertDomainCode(t, err, "invalid_request")
}

// Observable failure: tampered snapshots, unpinned cursors, card-move fingerprint
// drift, sub-second timestamp ordering, skipped DST dates, late external
// declarations, incoming blocks, and reconciled turns could distort flow metrics.
func TestFlowMetricsRevmuxRound1Regressions(t *testing.T) {
	t.Run("snapshot-auth-cursor-binding-and-card-fingerprint", testFlowSnapshotAuthAndCardFingerprint)
	t.Run("subsecond-ordering-and-pacific-apia-skipped-date", testFlowSubsecondAndSkippedDate)
	t.Run("late-midnight-external-assist-and-closure-decisions", testFlowLateAssistAndClosureDecisions)
	t.Run("incoming-block-and-reconciled-turn-unknown", testFlowIncomingBlockAndReconciledTurn)
	t.Run("revmux-round2-reconciled-prior-day-santiago-default-and-undelivered-ext", testFlowRound2Regressions)
}

func testFlowSnapshotAuthAndCardFingerprint(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	s, p := openFlowTestStore(t, &now)
	r, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "fp test"})
	now = now.Add(time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, AsOf: now.Add(time.Minute), List: FlowListAll, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Tampering signature or payload rejected.
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, SnapshotID: rep.SnapshotID + "x"})
	assertDomainCode(t, err, "invalid_request")
	// Cursor without snapshot rejected.
	fakeCur, _ := encodeFlowCursor(flowCursorToken{Project: p.ID, Snapshot: rep.SnapshotID, List: FlowListAll, Time: now.Format(time.RFC3339Nano), ID: r.FlowUnitID})
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, List: FlowListAll, After: fakeCur})
	assertDomainCode(t, err, "invalid_request")
	// Adding a card mutates the snapshot fingerprint -> stale_snapshot.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: "new card"}); err != nil {
		t.Fatal(err)
	}
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, SnapshotID: rep.SnapshotID})
	assertDomainCode(t, err, "stale_snapshot")
}

func testFlowSubsecondAndSkippedDate(t *testing.T) {
	// Pacific/Apia skipped 2011-12-30 completely; bucket loop must advance cleanly without stalling.
	loc, err := time.LoadLocation("Pacific/Apia")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2011, 12, 29, 10, 0, 0, 0, loc).UTC()
	s, p := openFlowTestStore(t, &now)
	sha := strings.Repeat("5", 40)

	// Two deliveries in the same second: 00.0Z must sort before 00.5Z!
	tWhole := time.Date(2011, 12, 29, 23, 0, 0, 0, time.UTC)
	tFrac := tWhole.Add(500 * time.Millisecond)
	rFrac, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "frac", FlowTimezone: "Pacific/Apia"})
	mustCompleteRequest(t, s, rFrac.ID, sha, &now, tWhole.Add(-10*time.Minute), tFrac)
	rWhole, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "whole"})
	mustCompleteRequest(t, s, rWhole.ID, sha, &now, tWhole.Add(-10*time.Minute), tWhole)

	from := time.Date(2011, 12, 29, 0, 0, 0, 0, loc).UTC()
	to := time.Date(2012, 1, 1, 0, 0, 0, 0, loc).UTC()
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p.ID, From: &from, To: &to, AsOf: to, List: FlowListDelivered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.List == nil || len(rep.List.Items) != 2 || rep.List.Items[0].UnitID != rWhole.FlowUnitID || rep.List.Items[1].UnitID != rFrac.FlowUnitID {
		t.Fatalf("sub-second instant ordering violated: %+v", rep.List)
	}
	for _, b := range rep.Series {
		if b.Label == "2011-12-30" {
			t.Fatalf("skipped civil date 2011-12-30 in Pacific/Apia should not emit a bucket: %+v", rep.Series)
		}
	}
}

func testFlowLateAssistAndClosureDecisions(t *testing.T) {
	base := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	sha := strings.Repeat("c", 40)

	rExt, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "midnight ext", FlowTargetBranch: "main"})
	closedNextMorning := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	mustBlockAndCloseExternal(t, s, p.ID, rExt.ID, sha, &now, base.Add(10*time.Minute), closedNextMorning)

	// Confirm delivery before midnight on Dec 24, recorded on Dec 25 morning.
	now = time.Date(2026, 12, 25, 9, 5, 0, 0, time.UTC)
	delivAt := time.Date(2026, 12, 24, 23, 45, 0, 0, time.UTC)
	if _, err := s.ConfirmFlowDelivery(t.Context(), rExt.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: rExt.ID, Revision: sha, DeliveredAt: delivAt.Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha,
	}); err != nil {
		t.Fatal(err)
	}

	// Query Dec 24 window with as_of on Dec 25 morning -> must see external assistance + late declaration!
	fromDec24 := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	toDec25 := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p.ID, From: &fromDec24, To: &toDec25, AsOf: now, List: FlowListDelivered,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Summary.Throughput.ExternalAssisted != 1 || rep.Summary.Autonomy.LateExternalDeclarationDelivered != 1 {
		t.Fatalf("post-midnight external completion must count on delivery day: summary=%+v", rep.Summary)
	}
}

func testFlowIncomingBlockAndReconciledTurn(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	b := workBoard{t, s, p.ID}

	// Coordinator crashes before start -> reconciled turn (EndedAt==nil, ReconciledAt!=nil) + blocked while unit stays incoming.
	r, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "crash before start"})
	claim := b.start(r.ID, domain.Coordinator)
	now = base.Add(5 * time.Minute)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	_ = claim

	from := base
	to := base.Add(20 * time.Minute)
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p.ID, From: &from, To: &to, AsOf: to, List: FlowListIncoming,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.List == nil || len(rep.List.Items) != 1 {
		t.Fatalf("expected 1 incoming unit, got %+v", rep.List)
	}
	it := rep.List.Items[0]
	if it.RequiredAction != "unblock_or_recover" {
		t.Fatalf("blocked incoming unit must prioritize unblock_or_recover, got reasons=%v action=%q", it.WaitReasons, it.RequiredAction)
	}
	if it.Waits.ActiveACPMS != 0 || it.Waits.UnknownIntervals == 0 {
		t.Fatalf("reconciled turn without EndedAt must count as unknown instead of active ACP: %+v", it.Waits)
	}
}

func testFlowRound2Regressions(t *testing.T) {
	// 1. America/Santiago 2026-09-06 midnight DST spring-forward: default 28-day window must yield exactly 28 buckets starting 2026-08-10.
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	asOfSantiago := time.Date(2026, 9, 6, 12, 0, 0, 0, loc).UTC()
	now := asOfSantiago.Add(-24 * time.Hour)
	s, p := openFlowTestStore(t, &now)
	mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "santiago", FlowTimezone: "America/Santiago"})
	repSan, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, AsOf: asOfSantiago})
	if err != nil {
		t.Fatal(err)
	}
	if len(repSan.Series) != 28 || repSan.Series[0].Label != "2026-08-10" {
		t.Fatalf("expected 28 daily buckets starting 2026-08-10 in America/Santiago, got %d starting %q", len(repSan.Series), repSan.Series[0].Label)
	}
	// 366-calendar-day explicit range ending on DST midnight gap (2025-09-05T00:00 -> 2026-09-06T01:00) must be accepted.
	from366 := time.Date(2025, 9, 5, 0, 0, 0, 0, loc).UTC()
	to366 := time.Date(2026, 9, 6, 1, 0, 0, 0, loc).UTC()
	if _, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, From: &from366, To: &to366, AsOf: asOfSantiago}); err != nil {
		t.Fatalf("valid 366-day range ending at Santiago DST midnight gap rejected: %v", err)
	}
	tooLong366 := to366.Add(time.Second)
	_, err = s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: p.ID, From: &from366, To: &tooLong366, AsOf: asOfSantiago})
	assertDomainCode(t, err, "invalid_request")

	// America/Nuuk 2026-03-28 skips 23:00-23:59 directly into 2026-03-29T00:00-01:00:
	// a valid 366-day range from 2025-03-27T23:30-02:00 to 2026-03-28T12:00-02:00 (and up to 2026-03-29T00:00-01:00) must be accepted.
	nuuk, err := time.LoadLocation("America/Nuuk")
	if err != nil {
		t.Fatal(err)
	}
	nowNuuk := time.Date(2026, 3, 29, 12, 0, 0, 0, nuuk).UTC()
	sNuuk, pNuuk := openFlowTestStore(t, &nowNuuk)
	mustCreateFlowRequest(t, sNuuk, RequestInput{ProjectID: pNuuk.ID, Goal: "nuuk", FlowTimezone: "America/Nuuk"})
	fromNuuk := time.Date(2025, 3, 27, 23, 30, 0, 0, nuuk).UTC()
	toNuukMid := time.Date(2026, 3, 28, 12, 0, 0, 0, nuuk).UTC()
	toNuukGapEnd := time.Date(2026, 3, 29, 0, 0, 0, 0, nuuk).UTC()
	if _, err := sNuuk.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: pNuuk.ID, From: &fromNuuk, To: &toNuukMid, AsOf: nowNuuk}); err != nil {
		t.Fatalf("valid America/Nuuk 366-day range rejected: %v", err)
	}
	if _, err := sNuuk.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: pNuuk.ID, From: &fromNuuk, To: &toNuukGapEnd, AsOf: nowNuuk}); err != nil {
		t.Fatalf("valid America/Nuuk 366-day boundary at gap end rejected: %v", err)
	}
	toNuukTooLong := toNuukGapEnd.Add(time.Second)
	_, err = sNuuk.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: pNuuk.ID, From: &fromNuuk, To: &toNuukTooLong, AsOf: nowNuuk})
	assertDomainCode(t, err, "invalid_request")

	// 2. Crashed turn claimed Dec 24 23:00 and reconciled Dec 25 09:00 must NOT count as active ACP on Dec 24 slice,
	//    AND external completion recorded Dec 25 10:00 on an UNDELIVERED Dec 24 WIP unit must NOT leak into Dec 24 slice!
	dec24 := time.Date(2026, 12, 24, 23, 0, 0, 0, time.UTC)
	now2 := dec24
	s2, p2 := openFlowTestStore(t, &now2)
	b2 := workBoard{t, s2, p2.ID}
	r, _, _ := mustCreateFlowRequest(t, s2, RequestInput{ProjectID: p2.ID, Goal: "undelivered wip"})
	b2.start(r.ID, domain.Coordinator)
	b2.act(r.ID, domain.Coordinator, "", "start", RequestInput{})
	now2 = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	if err := b2.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	now2 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	human := string(domain.ExternalAssistanceHuman)
	if _, err := s2.RecordExternalCompletion(t.Context(), r.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: strings.Repeat("7", 40), AssistanceSource: &human,
	}); err != nil {
		t.Fatal(err)
	}

	from24 := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	to25 := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	rep24, err := s2.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: p2.ID, From: &from24, To: &to25, AsOf: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC), UnitID: r.FlowUnitID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep24.Unit.Item.Waits.ActiveACPMS != 0 || rep24.Unit.Item.Waits.UnknownIntervals == 0 {
		t.Fatalf("turn reconciled next day must not count as active ACP on Dec 24: %+v", rep24.Unit.Item.Waits)
	}
	if rep24.Unit.Item.ExternalAssisted || rep24.Summary.Autonomy.RequestsWithHuman != 0 {
		t.Fatalf("post-cutoff external completion on undelivered Dec 24 WIP must not leak into Dec 24 slice: item=%+v aut=%+v", rep24.Unit.Item, rep24.Summary.Autonomy)
	}
}
