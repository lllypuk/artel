package store

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type syntheticTurnInput struct {
	reqID, projID, participant, role string
	cardID                           *string
	status, phase                    string
	claimedAt                        time.Time
	promptStartedAt                  *time.Time
	endedAt, reconciledAt            *time.Time
	outcome, failureKind             *string
	inputTokens, outputTokens        *int64
	cachedReadTokens                 *int64
}

func insertSyntheticTurnRow(t *testing.T, s *Store, row syntheticTurnInput) {
	t.Helper()
	var promptStr, endedStr, recStr any
	if row.promptStartedAt != nil {
		promptStr = row.promptStartedAt.UTC().Format(time.RFC3339Nano)
	}
	if row.endedAt != nil {
		endedStr = row.endedAt.UTC().Format(time.RFC3339Nano)
	}
	if row.reconciledAt != nil {
		recStr = row.reconciledAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.ExecContext(t.Context(), `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,reconciled_at,outcome,failure_kind,
 usage_input_tokens,usage_output_tokens,usage_cached_read_tokens
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), row.projID, row.reqID, row.participant, row.role,
		nullableStrPtr(row.cardID), row.status, row.phase,
		row.claimedAt.UTC().Format(time.RFC3339Nano), promptStr, endedStr, recStr,
		nullableStrPtr(row.outcome), nullableStrPtr(row.failureKind),
		nullableInt64Ptr(row.inputTokens), nullableInt64Ptr(row.outputTokens), nullableInt64Ptr(row.cachedReadTokens),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func insertSyntheticReviewRow(t *testing.T, s *Store, rv domain.RequestReview, tel *domain.RequestReviewTelemetry, recordedAt string) {
	t.Helper()
	if rv.Findings == nil {
		rv.Findings = []domain.RequestReviewFinding{}
	}
	if rv.Cards == nil {
		rv.Cards = []domain.VerifiedCard{}
	}
	cardsJSON, err := json.Marshal(rv.Cards)
	if err != nil {
		t.Fatal(err)
	}
	recJSON, err := json.Marshal(rv)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(t.Context(), `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,'',?)`,
		rv.ID, rv.RequestID, rv.Round, rv.Cycle, rv.RevmuxTask, rv.RevmuxRun, rv.Profile, string(rv.State),
		rv.BaseRevision, rv.HeadRevision, string(cardsJSON), rv.Verification, rv.RetryOf, string(recJSON),
	)
	if err != nil {
		t.Fatal(err)
	}
	if tel != nil {
		tx, err := s.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := insertRequestReviewMetricsTx(t.Context(), tx, rv, tel, recordedAt); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

func assertBoolPtrEq(t *testing.T, name string, got, want *bool) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s = %v, want nil", name, *got)
		}
		return
	}
	if got == nil || *got != *want {
		t.Fatalf("%s = %v, want %v", name, got, *want)
	}
}

func assertIntPtrEq(t *testing.T, name string, got, want *int) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s = %d, want nil", name, *got)
		}
		return
	}
	if got == nil || *got != *want {
		t.Fatalf("%s = %v, want %d", name, got, *want)
	}
}

func seedMajorReworkPassTimeline(t *testing.T, b *reviewStoreBoard, reqID, cardID string, t0 time.Time) {
	t.Helper()
	ts := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	tsPtr := func(sec int) *time.Time { v := ts(sec); return &v }
	i64 := func(v int64) *int64 { return &v }
	sPtr := func(v string) *string { return &v }
	completed := "completed"

	turns := []syntheticTurnInput{
		// Turn 1 (coordinator): [1s, 10s), before round 1.
		{
			reqID: reqID, projID: b.projectID, participant: domain.Coordinator, role: domain.Coordinator,
			status: "closed", phase: "running", claimedAt: ts(1), promptStartedAt: tsPtr(2), endedAt: tsPtr(10),
			outcome: &completed, inputTokens: i64(100), outputTokens: i64(20),
		},
		// Turn 2 (developer): [11s, 25s), straddles into round 1 [20s, 30s) by 5s.
		{
			reqID: reqID, projID: b.projectID, participant: cardID, role: "developer", cardID: &cardID,
			status: "closed", phase: "running", claimedAt: ts(11), promptStartedAt: tsPtr(12), endedAt: tsPtr(25),
			outcome: &completed, inputTokens: i64(300), outputTokens: i64(80),
		},
		// Turn 3 (coordinator): [26s, 29s), claimed & completed during round 1 [20s, 30s).
		{
			reqID: reqID, projID: b.projectID, participant: domain.Coordinator, role: domain.Coordinator,
			status: "closed", phase: "running", claimedAt: ts(26), promptStartedAt: tsPtr(27), endedAt: tsPtr(29),
			outcome: &completed, inputTokens: i64(50), outputTokens: i64(10),
		},
		// Turn 4 (developer rework): [35s, 50s), between rounds 1 and 2, explicit zero cached_read_tokens.
		{
			reqID: reqID, projID: b.projectID, participant: cardID, role: "developer", cardID: &cardID,
			status: "closed", phase: "running", claimedAt: ts(35), promptStartedAt: tsPtr(36), endedAt: tsPtr(50),
			outcome: &completed, inputTokens: i64(400), outputTokens: i64(120), cachedReadTokens: i64(0),
		},
		// Turn 5 (coordinator close): [66s, 70s), after round 2 passed (not developer rework).
		{
			reqID: reqID, projID: b.projectID, participant: domain.Coordinator, role: domain.Coordinator,
			status: "closed", phase: "running", claimedAt: ts(66), promptStartedAt: tsPtr(67), endedAt: tsPtr(70),
			outcome: &completed, inputTokens: i64(60), outputTokens: i64(15),
		},
	}
	for _, tr := range turns {
		insertSyntheticTurnRow(t, b.s, tr)
	}

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "artel-" + reqID, RevmuxRun: "01-initial", Profile: "hybrid",
		State: domain.RequestReviewFailed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("1", 40),
		ExitCode: oneIntPtr(), GatePassed: false, GatingCount: 1,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		CreatedAt:  ts(19).Format(time.RFC3339Nano),
		StartedAt:  ts(20).Format(time.RFC3339Nano),
		FinishedAt: ts(30).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceReport,
		DurationMS: i64(9800), Tokens: i64(12000),
		RevmuxStartedAt: sPtr(ts(20).Format(time.RFC3339Nano)), RevmuxFinishedAt: sPtr(ts(30).Format(time.RFC3339Nano)),
	}, ts(30).Format(time.RFC3339Nano))

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 2, Cycle: 1,
		RevmuxTask: "artel-" + reqID, RevmuxRun: "02-after-fix", Profile: "hybrid-final",
		State: domain.RequestReviewPassed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("2", 40),
		ExitCode: zeroIntPtr(), GatePassed: true, GatingCount: 0,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		CreatedAt:  ts(54).Format(time.RFC3339Nano),
		StartedAt:  ts(55).Format(time.RFC3339Nano),
		FinishedAt: ts(65).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceManifest,
		DurationMS: i64(9500), Tokens: i64(6500),
		RevmuxStartedAt: sPtr(ts(55).Format(time.RFC3339Nano)), RevmuxFinishedAt: sPtr(ts(65).Format(time.RFC3339Nano)),
	}, ts(65).Format(time.RFC3339Nano))
}

func assertMajorReworkPassRounds(t *testing.T, rep RequestReviewsMetricsReport) {
	t.Helper()
	i64 := func(v int64) *int64 { return &v }
	if rep.Revmux.TotalRounds != 2 || rep.Revmux.ActiveRounds != 0 ||
		rep.Revmux.ByState["failed"] != 1 || rep.Revmux.ByState["passed"] != 1 ||
		rep.Revmux.ByTelemetryStatus["complete"] != 2 {
		t.Fatalf("unexpected revmux summary: %+v", rep.Revmux)
	}
	assertNullInt64Eq(t, "revmux.duration_ms", rep.Revmux.DurationMS.Total, i64(19300))
	assertNullInt64Eq(t, "revmux.tokens", rep.Revmux.Tokens.Total, i64(18500))
	assertNullInt64Eq(t, "revmux.daemon_duration_ms", rep.Revmux.DaemonDurationMS.Total, i64(20000))
	if len(rep.Rounds) != 2 {
		t.Fatalf("rounds=%d, want 2", len(rep.Rounds))
	}
	fVal, tVal := false, true
	oneVal, zeroVal := 1, 0
	assertBoolPtrEq(t, "round1.gate_passed", rep.Rounds[0].GatePassed, &fVal)
	assertIntPtrEq(t, "round1.gating_count", rep.Rounds[0].GatingCount, &oneVal)
	assertBoolPtrEq(t, "round1.degraded", rep.Rounds[0].Degraded, &fVal)
	assertNullInt64Eq(t, "round1.revmux.tokens", rep.Rounds[0].Revmux.Tokens, i64(12000))
	if rep.Rounds[0].QueueWaitMS != 1000 {
		t.Fatalf("round1 queue_wait_ms=%d, want 1000", rep.Rounds[0].QueueWaitMS)
	}
	assertBoolPtrEq(t, "round2.gate_passed", rep.Rounds[1].GatePassed, &tVal)
	assertIntPtrEq(t, "round2.gating_count", rep.Rounds[1].GatingCount, &zeroVal)
	assertBoolPtrEq(t, "round2.degraded", rep.Rounds[1].Degraded, &fVal)
	assertNullInt64Eq(t, "round2.revmux.tokens", rep.Rounds[1].Revmux.Tokens, i64(6500))
}

func assertMajorReworkPassIntervalSums(t *testing.T, rep RequestReviewsMetricsReport) {
	t.Helper()
	i64 := func(v int64) *int64 { return &v }
	var sumClaimed, sumUsageTurns int
	var sumTotalMS, sumInTok, sumOutTok int64
	for _, iv := range rep.ACP.Intervals {
		sumClaimed += iv.Effort.Total.ClaimedTurns
		sumUsageTurns += iv.Usage.ACPTurns
		if iv.Effort.Total.TotalMS != nil {
			sumTotalMS += *iv.Effort.Total.TotalMS
		}
		if iv.Usage.InputTokens.Total != nil {
			sumInTok += *iv.Usage.InputTokens.Total
		}
		if iv.Usage.OutputTokens.Total != nil {
			sumOutTok += *iv.Usage.OutputTokens.Total
		}
	}
	if sumClaimed != rep.ACP.Totals.Effort.Total.ClaimedTurns || sumClaimed != 5 ||
		sumUsageTurns != rep.ACP.Totals.Usage.ACPTurns || sumTotalMS != 45000 || sumInTok != 910 || sumOutTok != 245 {
		t.Fatalf("interval sums mismatch totals: claimed=%d usage=%d ms=%d in=%d out=%d totals=%+v",
			sumClaimed, sumUsageTurns, sumTotalMS, sumInTok, sumOutTok, rep.ACP.Totals)
	}
	assertNullInt64Eq(t, "acp.totals.total_ms", rep.ACP.Totals.Effort.Total.TotalMS, i64(sumTotalMS))
	assertNullInt64Eq(t, "acp.totals.input_tokens", rep.ACP.Totals.Usage.InputTokens.Total, i64(sumInTok))
	assertNullInt64Eq(t, "acp.totals.output_tokens", rep.ACP.Totals.Usage.OutputTokens.Total, i64(sumOutTok))
}

func assertMajorReworkPassIntervals(t *testing.T, rep RequestReviewsMetricsReport) {
	t.Helper()
	i64 := func(v int64) *int64 { return &v }
	wantKinds := []RequestReviewACPIntervalKind{
		ReviewIntervalBeforeFirstReview,
		ReviewIntervalDuringReview,
		ReviewIntervalBetweenReviews,
		ReviewIntervalDuringReview,
		ReviewIntervalAfterLastReview,
	}
	if len(rep.ACP.Intervals) != len(wantKinds) {
		t.Fatalf("intervals=%d, want %d", len(rep.ACP.Intervals), len(wantKinds))
	}
	for i, iv := range rep.ACP.Intervals {
		if iv.Kind != wantKinds[i] {
			t.Fatalf("interval[%d].kind=%s, want %s", i, iv.Kind, wantKinds[i])
		}
	}
	ivBefore, ivDuring1, ivBetween, ivAfter := rep.ACP.Intervals[0], rep.ACP.Intervals[1], rep.ACP.Intervals[2], rep.ACP.Intervals[4]
	assertNullInt64Eq(t, "before_first_review.total_ms", ivBefore.Effort.Total.TotalMS, i64(18000))
	assertNullInt64Eq(t, "before_first_review.input_tokens", ivBefore.Usage.InputTokens.Total, i64(400))
	if ivDuring1.Effort.Total.ClaimedTurns != 1 || ivDuring1.Effort.Total.OverlappingTurns != 2 ||
		ivDuring1.Effort.Developer.ClaimedTurns != 0 || ivDuring1.Effort.Developer.OverlappingTurns != 1 ||
		ivDuring1.Usage.ACPTurns != 1 {
		t.Fatalf("during_review(1) overlap mismatch: %+v", ivDuring1)
	}
	assertNullInt64Eq(t, "during_review(1).total_ms", ivDuring1.Effort.Total.TotalMS, i64(8000))
	assertNullInt64Eq(t, "during_review(1).developer.total_ms", ivDuring1.Effort.Developer.TotalMS, i64(5000))
	assertNullInt64Eq(t, "during_review(1).coordinator.total_ms", ivDuring1.Effort.Coordinator.TotalMS, i64(3000))
	assertNullInt64Eq(t, "between.cached_read_tokens", ivBetween.Usage.CachedReadTokens.Total, i64(0))
	if ivBetween.Usage.CachedReadTokens.ReportedTurns != 1 || ivBetween.Usage.TotalTokens.Total != nil {
		t.Fatalf("between usage null vs zero mismatch: %+v", ivBetween.Usage)
	}
	if ivAfter.Effort.Coordinator.ClaimedTurns != 1 || ivAfter.Effort.Developer.ClaimedTurns != 0 {
		t.Fatalf("after_last_review role split mismatch: %+v", ivAfter.Effort)
	}
	assertMajorReworkPassIntervalSums(t, rep)
}

func TestRequestReviewsMetricsMajorReworkPassAndOverlaps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-stats.sqlite")
	b := openMetricsReviewBoard(t, path)
	reqID := b.startWithReadyWorkspace()
	cardRes, err := b.s.MutateRequest(t.Context(), RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), RequestInput{Title: "Review stats card"})
	if err != nil {
		t.Fatal(err)
	}
	var cardObj domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &cardObj); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	seedMajorReworkPassTimeline(t, b, reqID, cardObj.ID, t0)

	rep, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: t0.Add(75 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ProjectID != b.projectID || rep.RequestID != reqID || !rep.ReviewRequired {
		t.Fatalf("unexpected header: %+v", rep)
	}
	assertMajorReworkPassRounds(t, rep)
	assertMajorReworkPassIntervals(t, rep)

	if err := b.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	rep2, err := reopened.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: t0.Add(500 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	rep.Window.AsOf = rep2.Window.AsOf
	for i := range rep.ACP.Intervals {
		rep.ACP.Intervals[i].Window.AsOf = rep2.ACP.Intervals[i].Window.AsOf
	}
	j1, _ := json.Marshal(rep)
	j2, _ := json.Marshal(rep2)
	if string(j1) != string(j2) {
		t.Fatalf("report changed after reopen:\nbefore: %s\nafter:  %s", j1, j2)
	}
}

func seedMixedReviewStates(t *testing.T, b *reviewStoreBoard, reqID string, t0 time.Time) {
	t.Helper()
	ts := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	tsPtr := func(sec int) *time.Time { v := ts(sec); return &v }
	i64 := func(v int64) *int64 { return &v }
	interrupted := "interrupted"
	restart := "daemon_restart"

	insertSyntheticTurnRow(t, b.s, syntheticTurnInput{
		reqID: reqID, projID: b.projectID, participant: domain.Coordinator, role: domain.Coordinator,
		status: "closed", phase: "running", claimedAt: ts(5), promptStartedAt: tsPtr(6), reconciledAt: tsPtr(25),
		outcome: &interrupted, failureKind: &restart,
	})
	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 1, Cycle: 1,
		RevmuxTask: "artel-" + reqID, RevmuxRun: "01-initial", Profile: "hybrid",
		State: domain.RequestReviewError, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("a", 40),
		CreatedAt: ts(9).Format(time.RFC3339Nano), FinishedAt: ts(10).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryUnavailable, Source: domain.RequestReviewTelemetrySourceNone,
	}, ts(10).Format(time.RFC3339Nano))

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 2, Cycle: 2,
		RevmuxTask: "artel-" + reqID + "-c2", RevmuxRun: "01-after-fix", Profile: "hybrid",
		State: domain.RequestReviewFailed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("b", 40),
		ExitCode: oneIntPtr(), GatePassed: false, GatingCount: 2,
		Sources:   &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		CreatedAt: ts(14).Format(time.RFC3339Nano), StartedAt: ts(15).Format(time.RFC3339Nano), FinishedAt: ts(20).Format(time.RFC3339Nano),
	}, nil, "")

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 3, Cycle: 2,
		RevmuxTask: "artel-" + reqID + "-c2", RevmuxRun: "02-after-fix", Profile: "hybrid-final",
		State: domain.RequestReviewInterrupted, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("c", 40),
		CreatedAt: ts(29).Format(time.RFC3339Nano), StartedAt: ts(30).Format(time.RFC3339Nano), FinishedAt: ts(35).Format(time.RFC3339Nano),
	}, nil, "")

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 4, Cycle: 3,
		RevmuxTask: "artel-" + reqID + "-c3", RevmuxRun: "01-retry", Profile: "hybrid-final",
		State: domain.RequestReviewDegraded, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("c", 40),
		ExitCode: zeroIntPtr(), GatePassed: false, GatingCount: 0,
		Sources:   &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"/private/SECRET_CANARY.log"}},
		CreatedAt: ts(39).Format(time.RFC3339Nano), StartedAt: ts(40).Format(time.RFC3339Nano), FinishedAt: ts(42).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryPartial, Source: domain.RequestReviewTelemetrySourceManifest, DurationMS: i64(1200),
	}, ts(42).Format(time.RFC3339Nano))

	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqID, Round: 5, Cycle: 3,
		RevmuxTask: "artel-" + reqID + "-c3", RevmuxRun: "02-retry", Profile: "hybrid-final",
		State: domain.RequestReviewPassed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("c", 40),
		ExitCode: zeroIntPtr(), GatePassed: true, GatingCount: 0,
		Sources:   &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		CreatedAt: ts(49).Format(time.RFC3339Nano), StartedAt: ts(50).Format(time.RFC3339Nano), FinishedAt: ts(51).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceReport,
		DurationMS: i64(0), Tokens: i64(0),
	}, ts(51).Format(time.RFC3339Nano))
}

func assertMixedStateRounds(t *testing.T, rounds []RequestReviewRoundMetrics) {
	t.Helper()
	fVal, tVal := false, true
	zeroVal := 0
	i64 := func(v int64) *int64 { return &v }

	r1, r2, r3, r4, r5 := rounds[0], rounds[1], rounds[2], rounds[3], rounds[4]
	assertBoolPtrEq(t, "r1.gate", r1.GatePassed, nil)
	assertIntPtrEq(t, "r1.gating", r1.GatingCount, nil)
	assertBoolPtrEq(t, "r1.degraded", r1.Degraded, nil)
	assertNullInt64Eq(t, "r1.daemon_duration_ms", r1.DaemonDurationMS, nil)
	if r1.StartedAt != nil || r1.Revmux.Status != domain.RequestReviewTelemetryUnavailable {
		t.Fatalf("unexpected r1: %+v", r1)
	}
	if r2.Revmux.Status != domain.RequestReviewTelemetryUnknown || r2.Revmux.Tokens != nil {
		t.Fatalf("unexpected legacy r2: %+v", r2)
	}
	assertNullInt64Eq(t, "r3.daemon_duration_ms", r3.DaemonDurationMS, nil)
	assertBoolPtrEq(t, "r3.gate", r3.GatePassed, nil)
	assertIntPtrEq(t, "r3.gating", r3.GatingCount, nil)
	if r3.Revmux.Status != domain.RequestReviewTelemetryUnknown {
		t.Fatalf("unexpected r3: %+v", r3)
	}
	assertBoolPtrEq(t, "r4.degraded", r4.Degraded, &tVal)
	assertBoolPtrEq(t, "r4.gate", r4.GatePassed, &fVal)
	assertIntPtrEq(t, "r4.gating", r4.GatingCount, &zeroVal)
	if r4.Sources == nil || r4.Sources.Expected != 2 || r4.Sources.Reported != 1 || r4.Sources.DegradedCount != 1 ||
		r4.Revmux.Status != domain.RequestReviewTelemetryPartial || r4.Revmux.Tokens != nil {
		t.Fatalf("unexpected r4: %+v", r4)
	}
	assertNullInt64Eq(t, "r5.revmux.duration_ms", r5.Revmux.DurationMS, i64(0))
	assertNullInt64Eq(t, "r5.revmux.tokens", r5.Revmux.Tokens, i64(0))
	if r5.Revmux.Status != domain.RequestReviewTelemetryComplete {
		t.Fatalf("unexpected r5: %+v", r5)
	}
}

func TestRequestReviewsMetricsUnknownPartialZeroFailuresAndStates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-states.sqlite")
	b := openMetricsReviewBoard(t, path)
	defer func() { _ = b.s.Close() }()
	reqID := b.startWithReadyWorkspace()
	t0 := time.Date(2026, 12, 15, 11, 0, 0, 0, time.UTC)
	seedMixedReviewStates(t, b, reqID, t0)

	rep, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqID, AsOf: t0.Add(60 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	assertMixedStateRounds(t, rep.Rounds)
	rawJSON, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "/private/SECRET_CANARY.log") || strings.Contains(string(rawJSON), "SECRET_CANARY") {
		t.Fatalf("degraded source canary leaked into review stats JSON: %s", rawJSON)
	}

	i64 := func(v int64) *int64 { return &v }
	if rep.Revmux.ByTelemetryStatus["complete"] != 1 || rep.Revmux.ByTelemetryStatus["partial"] != 1 ||
		rep.Revmux.ByTelemetryStatus["unavailable"] != 1 || rep.Revmux.ByTelemetryStatus["unknown"] != 2 {
		t.Fatalf("unexpected telemetry status breakdown: %+v", rep.Revmux.ByTelemetryStatus)
	}
	assertNullInt64Eq(t, "summary.duration_ms", rep.Revmux.DurationMS.Total, i64(1200))
	assertNullInt64Eq(t, "summary.tokens", rep.Revmux.Tokens.Total, i64(0))
	assertNullInt64Eq(t, "summary.daemon_duration_ms", rep.Revmux.DaemonDurationMS.Total, i64(8000))
	if rep.Revmux.DurationMS.ReportedRounds != 2 || rep.Revmux.Tokens.ReportedRounds != 1 || rep.Revmux.DaemonDurationMS.ReportedRounds != 3 {
		t.Fatalf("unexpected summary coverage: %+v", rep.Revmux)
	}
	for _, iv := range rep.ACP.Intervals {
		if iv.Kind == ReviewIntervalDuringReview && iv.Round != nil && *iv.Round == 1 {
			t.Fatalf("pre-execution error round 1 must not emit during_review interval: %+v", iv)
		}
	}
	iv0 := rep.ACP.Intervals[0]
	if iv0.Effort.Total.UnknownDurationTurns != 1 || iv0.Effort.Total.TotalMS != nil {
		t.Fatalf("reconciled turn should leave total_ms nil: %+v", iv0.Effort.Total)
	}
	assertNullInt64Eq(t, "reconciled.setup_ms", iv0.Effort.Total.SetupMS, i64(1000))
}

func assertUnfinishedPendingAndRunning(t *testing.T, b *reviewStoreBoard, t0 time.Time) {
	t.Helper()
	ts := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	i64 := func(v int64) *int64 { return &v }

	reqPending := b.startWithReadyWorkspace()
	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqPending, Round: 1, Cycle: 1,
		RevmuxTask: "artel-" + reqPending, RevmuxRun: "01-initial", Profile: "hybrid",
		State: domain.RequestReviewPending, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("1", 40),
		CreatedAt: ts(5).Format(time.RFC3339Nano),
	}, nil, "")
	repPending, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqPending, AsOf: ts(8)})
	if err != nil {
		t.Fatal(err)
	}
	if repPending.Revmux.ActiveRounds != 1 || repPending.Rounds[0].QueueWaitMS != 3000 ||
		repPending.Rounds[0].DaemonDurationMS != nil || len(repPending.ACP.Intervals) != 1 ||
		repPending.ACP.Intervals[0].Window.To != nil || repPending.ACP.Intervals[0].BeforeRound == nil ||
		*repPending.ACP.Intervals[0].BeforeRound != 1 {
		t.Fatalf("unexpected pending report: %+v", repPending)
	}

	reqRunning := b.startWithReadyWorkspace()
	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqRunning, Round: 1, Cycle: 1,
		RevmuxTask: "artel-" + reqRunning, RevmuxRun: "01-initial", Profile: "hybrid",
		State: domain.RequestReviewRunning, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("1", 40),
		CreatedAt: ts(5).Format(time.RFC3339Nano), StartedAt: ts(6).Format(time.RFC3339Nano),
	}, nil, "")
	repRunning, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqRunning, AsOf: ts(11)})
	if err != nil {
		t.Fatal(err)
	}
	assertNullInt64Eq(t, "running.daemon_duration_ms", repRunning.Rounds[0].DaemonDurationMS, i64(5000))
	if len(repRunning.ACP.Intervals) != 2 || repRunning.ACP.Intervals[1].Kind != ReviewIntervalDuringReview ||
		repRunning.ACP.Intervals[1].Window.To != nil {
		t.Fatalf("unexpected running intervals: %+v", repRunning.ACP.Intervals)
	}
}

func assertRevmuxCounterOverflow(t *testing.T, b *reviewStoreBoard, t0 time.Time) {
	t.Helper()
	ts := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	i64 := func(v int64) *int64 { return &v }

	reqOverflow := b.startWithReadyWorkspace()
	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqOverflow, Round: 1, Cycle: 1,
		RevmuxTask: "artel-" + reqOverflow, RevmuxRun: "01-initial", Profile: "hybrid",
		State: domain.RequestReviewFailed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("1", 40),
		ExitCode: oneIntPtr(), GatePassed: false, GatingCount: 1,
		Sources:   &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
		CreatedAt: ts(1).Format(time.RFC3339Nano), StartedAt: ts(2).Format(time.RFC3339Nano), FinishedAt: ts(3).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceReport,
		DurationMS: i64(math.MaxInt64), Tokens: i64(math.MaxInt64),
	}, ts(3).Format(time.RFC3339Nano))
	insertSyntheticReviewRow(t, b.s, domain.RequestReview{
		ID: uuid.NewV4().String(), RequestID: reqOverflow, Round: 2, Cycle: 1,
		RevmuxTask: "artel-" + reqOverflow, RevmuxRun: "02-after-fix", Profile: "hybrid-final",
		State: domain.RequestReviewPassed, BaseRevision: b.baseSHA, HeadRevision: strings.Repeat("2", 40),
		ExitCode: zeroIntPtr(), GatePassed: true, GatingCount: 0,
		Sources:   &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
		CreatedAt: ts(4).Format(time.RFC3339Nano), StartedAt: ts(5).Format(time.RFC3339Nano), FinishedAt: ts(6).Format(time.RFC3339Nano),
	}, &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceManifest,
		DurationMS: i64(1), Tokens: i64(1),
	}, ts(6).Format(time.RFC3339Nano))
	repOv, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqOverflow, AsOf: ts(10)})
	if err != nil {
		t.Fatal(err)
	}
	if !repOv.Revmux.Tokens.Overflow || repOv.Revmux.Tokens.Total != nil || repOv.Revmux.Tokens.ReportedRounds != 2 ||
		!repOv.Revmux.DurationMS.Overflow || repOv.Revmux.DurationMS.Total != nil || repOv.Revmux.DurationMS.ReportedRounds != 2 {
		t.Fatalf("expected overflow with nil total and exact coverage: %+v", repOv.Revmux)
	}
}

func TestRequestReviewsMetricsUnfinishedOverflowAndErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review-unfinished.sqlite")
	b := openMetricsReviewBoard(t, path)
	defer func() { _ = b.s.Close() }()

	if _, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: "not-a-uuid"}); err == nil {
		t.Fatal("expected invalid_request error")
	}
	if _, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: uuid.NewV4().String()}); err == nil {
		t.Fatal("expected not_found error")
	}

	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	reqZero := b.startWithReadyWorkspace()
	repZero, err := b.s.RequestReviewsMetrics(t.Context(), RequestReviewsMetricsQuery{RequestID: reqZero, AsOf: t0.Add(10 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	if len(repZero.Rounds) != 0 || repZero.Revmux.DurationMS.Total != nil || repZero.Revmux.Tokens.Total != nil ||
		len(repZero.ACP.Intervals) != 1 || repZero.ACP.Intervals[0].Kind != ReviewIntervalBeforeFirstReview ||
		repZero.ACP.Intervals[0].BeforeRound != nil {
		t.Fatalf("unexpected zero-rounds report: %+v", repZero)
	}

	assertUnfinishedPendingAndRunning(t, b, t0)
	assertRevmuxCounterOverflow(t, b, t0)
}
