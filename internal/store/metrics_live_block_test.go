package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func recordCoordinatorNoHandoffBlock(t *testing.T, b *reviewStoreBoard, setNow func(time.Time)) {
	t.Helper()
	ctx := t.Context()
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP: %+v %v", claim, err)
	}
	setNow(time.Date(2026, 12, 30, 16, 11, 0, 0, time.UTC))
	codexAdapter := "codex"
	if err := b.s.StartACPPromptWithMeta(ctx, claim, "sess-1", "codex", ACPTurnStart{Adapter: &codexAdapter}); err != nil {
		t.Fatal(err)
	}
	setNow(time.Date(2026, 12, 30, 16, 12, 0, 0, time.UTC))
	endTurn := "end_turn"
	if err := b.s.FinishACPWithObservation(ctx, claim, "", ACPTurnFinish{
		Adapter:        &codexAdapter,
		ProfileKey:     "codex",
		FailureKind:    "no_handoff",
		StopReason:     &endTurn,
		PromptFinished: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func latestEventID(t *testing.T, s *Store, reqID string) string {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil || len(page.Events) == 0 {
		t.Fatalf("RequestEvents: %+v %v", page, err)
	}
	return page.Events[len(page.Events)-1].EventID
}

func mustRequestMetricsAt(t *testing.T, s *Store, reqID string, asOf time.Time) RequestMetricsReport {
	t.Helper()
	rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: reqID,
		Period:    MetricsPeriod{AsOf: asOf},
	})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func assertReviewLimitLiveBlock(t *testing.T, rep RequestMetricsReport, blockEvID, reviewID string) {
	t.Helper()
	if len(rep.Live.Blocked) != 1 {
		t.Fatalf("expected 1 live blocked item, got %+v", rep.Live.Blocked)
	}
	blk := rep.Live.Blocked[0]
	if blk.Participant != domain.Coordinator || blk.Blocker.Kind != "review_failed" ||
		blk.Blocker.BlockSource != domain.RequestBlockSourceReview ||
		blk.Blocker.EventID != blockEvID || blk.Blocker.ReviewID != reviewID {
		t.Fatalf("expected current review_failed block for coordinator, got %+v", blk)
	}
	if blk.BlockedSince == nil || *blk.BlockedSince != "2026-12-30T20:52:00Z" || blk.ElapsedMS == nil || *blk.ElapsedMS != 3*60*1000 {
		t.Fatalf("expected blocked_since=20:52 elapsed=3m (not stale 16:12), got since=%v elapsed=%v", blk.BlockedSince, blk.ElapsedMS)
	}
	if blk.Blocker.StopReason == nil || !strings.Contains(*blk.Blocker.StopReason, "review round limit (2) reached") {
		t.Fatalf("expected review round limit stop_reason, got %+v", blk.Blocker.StopReason)
	}
	if blk.Blocker.FailureKind != nil || blk.Blocker.Outcome != nil || blk.Blocker.TurnPhase != nil || blk.Blocker.Adapter != nil {
		t.Fatalf("review block must not leak stale turn fields from 16:12 no_handoff: %+v", blk.Blocker)
	}
}

// TestRequestMetricsLiveBlockedShowsCurrentReviewLimitNotStaleNoHandoff
// reproduces Priority 2 (#87 seq 327 & #88 seq 319/323):
//   - At 16:12 coordinator hits no_handoff (blocked turn), then owner unblocks at 16:15.
//   - At 19:00 degraded review (< maxRounds) emits work_blocked with participant="" (informational);
//     stats request MUST NOT show a blocked assignment or increment reliability.blocked_turns.
//   - At 20:52 review round hits maxRounds and blocks coordinator with block_source="review";
//     stats request MUST show the 20:52 review_failed block (NOT the old 16:12 no_handoff turn!),
//     with no leaked turn fields and without inflating reliability.blocked_turns.
func TestRequestMetricsLiveBlockedShowsCurrentReviewLimitNotStaleNoHandoff(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	now := time.Date(2026, 12, 30, 16, 10, 0, 0, time.UTC)
	b.s.SetACPClock(func() time.Time { return now })

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	reqID, card := b.createStartedWithAcceptedCard(sha1)

	recordCoordinatorNoHandoffBlock(t, b, func(ts time.Time) { now = ts })

	// Owner unblocks coordinator via owner message at 16:15.
	now = time.Date(2026, 12, 30, 16, 15, 0, 0, time.UTC)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "resume after no_handoff"})

	// At 19:00 degraded review round 1 (< maxRounds=2) emits work_blocked with participant="".
	policy := &ReviewPolicy{MaxRounds: 2}
	now = time.Date(2026, 12, 30, 18, 55, 0, 0, time.UTC)
	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy))
	exit1 := 1
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 2), ReviewFinish{
		State:       domain.RequestReviewDegraded,
		ExitCode:    &exit1,
		GatingCount: 3,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs+impl"}},
	}, 2)
	if _, err := b.s.db.ExecContext(ctx, "UPDATE request_events SET occurred_at=? WHERE kind='work_blocked' AND json_extract(record,'$.review_id')=?",
		"2026-12-30T19:00:00Z", r1.ID); err != nil {
		t.Fatal(err)
	}

	repDegraded := mustRequestMetricsAt(t, b.s, reqID, time.Date(2026, 12, 30, 19, 5, 0, 0, time.UTC))
	if len(repDegraded.Live.Blocked) != 0 || repDegraded.Reliability.BlockedTurns != 1 {
		t.Fatalf("informational work_blocked(participant='') polluted metrics: blocked=%+v turns=%d", repDegraded.Live.Blocked, repDegraded.Reliability.BlockedTurns)
	}

	// At 20:52 review round 2 fails at maxRounds=2 and blocks coordinator with block_source="review".
	_ = b.reworkAndAccept(reqID, card, sha2, "fix findings")
	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha2, Verification: "v2"}, policy))
	r2 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 2), ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: cleanSources(),
	}, 2)
	if _, err := b.s.db.ExecContext(ctx, "UPDATE request_events SET occurred_at=? WHERE kind='work_blocked' AND json_extract(record,'$.review_id')=?",
		"2026-12-30T20:52:00Z", r2.ID); err != nil {
		t.Fatal(err)
	}
	blockEvID := latestReviewBlockEventID(t, b.s, reqID)

	rep := mustRequestMetricsAt(t, b.s, reqID, time.Date(2026, 12, 30, 20, 55, 0, 0, time.UTC))
	assertReviewLimitLiveBlock(t, rep, blockEvID, r2.ID)
	if rep.Reliability.BlockedTurns != 1 {
		t.Fatalf("review block event must not inflate turn-based reliability.blocked_turns (want 1, got %d)", rep.Reliability.BlockedTurns)
	}
}

func mustSwitchCoordinatorExecutor(t *testing.T, s *Store, reqID, profile, version, expectedBlockID string) {
	t.Helper()
	if _, err := s.SwitchRequestExecutor(t.Context(), RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Profile: profile, Version: version, Role: domain.Coordinator, ExpectedBlockEventID: expectedBlockID,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: profile, Version: version}, nil
	}); err != nil {
		t.Fatalf("SwitchRequestExecutor(%s): %v", profile, err)
	}
}

// TestRequestMetricsLiveBlockedRepeatedSameRoleAfterSwitchExecutor verifies
// accurate source/timestamp on repeated blocks of the same role after
// switch-executor, and ensures non-turn work_blocked never leaks stale turns.
func TestRequestMetricsLiveBlockedRepeatedSameRoleAfterSwitchExecutor(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	now := time.Date(2026, 12, 30, 16, 10, 0, 0, time.UTC)
	b.s.SetACPClock(func() time.Time { return now })

	reqID, _ := b.createStartedWithAcceptedCard(strings.Repeat("1", 40))

	// Block 1 (16:12): coordinator fails no_handoff on codex, then owner switches executor at 16:15.
	recordCoordinatorNoHandoffBlock(t, b, func(ts time.Time) { now = ts })
	ev1ID := latestEventID(t, b.s, reqID)
	now = time.Date(2026, 12, 30, 16, 15, 0, 0, time.UTC)
	mustSwitchCoordinatorExecutor(t, b.s, reqID, "agy-coord", strings.Repeat("2", 64), ev1ID)

	// Block 2 (17:00): same coordinator role fails setup config on agy.
	now = time.Date(2026, 12, 30, 16, 59, 0, 0, time.UTC)
	a2, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || a2 == nil {
		t.Fatalf("ClaimACP 2: %+v %v", a2, err)
	}
	now = time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)
	agyAdapter := "agy"
	if err := b.s.FinishACPWithObservation(ctx, a2, "configured model option unavailable", ACPTurnFinish{
		Adapter: &agyAdapter, ProfileKey: "agy-coord", FailureKind: "config",
	}); err != nil {
		t.Fatal(err)
	}

	rep2 := mustRequestMetricsAt(t, b.s, reqID, time.Date(2026, 12, 30, 17, 5, 0, 0, time.UTC))
	assertAgyConfigLiveBlock(t, rep2)

	// Switch executor again at 17:05, then record a non-turn work_blocked at 18:00.
	ev2ID := latestEventID(t, b.s, reqID)
	now = time.Date(2026, 12, 30, 17, 5, 0, 0, time.UTC)
	mustSwitchCoordinatorExecutor(t, b.s, reqID, "codex-coord", strings.Repeat("3", 64), ev2ID)

	ev3ID := injectNonTurnACPWorkBlocked(t, b.s, b.projectID, reqID, "2026-12-30T18:00:00Z")
	rep3 := mustRequestMetricsAt(t, b.s, reqID, time.Date(2026, 12, 30, 18, 5, 0, 0, time.UTC))
	assertNonTurnLiveBlock(t, rep3, ev3ID)
}

func assertAgyConfigLiveBlock(t *testing.T, rep RequestMetricsReport) {
	t.Helper()
	if len(rep.Live.Blocked) != 1 || rep.Reliability.BlockedTurns != 2 {
		t.Fatalf("expected 1 live block and 2 blocked turns, got blocked=%+v turns=%d", rep.Live.Blocked, rep.Reliability.BlockedTurns)
	}
	blk := rep.Live.Blocked[0]
	if blk.Blocker.Kind != "setup_failure" || blk.Blocker.BlockSource != domain.RequestBlockSourceACP ||
		blk.Blocker.FailureKind == nil || *blk.Blocker.FailureKind != "config" ||
		blk.Blocker.Adapter == nil || *blk.Blocker.Adapter != "agy" ||
		blk.BlockedSince == nil || *blk.BlockedSince != "2026-12-30T17:00:00Z" {
		t.Fatalf("expected second block (17:00 agy config), got %+v", blk)
	}
}

func injectNonTurnACPWorkBlocked(t *testing.T, s *Store, projectID, reqID, occurredAt string) string {
	t.Helper()
	evID := uuid.NewV4().String()
	ev := domain.RequestEvent{
		EventID: evID, Kind: domain.RequestEventWorkBlocked, RequestID: reqID, ProjectID: projectID,
		OccurredAt: occurredAt, BlockSource: domain.RequestBlockSourceACP, Participant: domain.Coordinator,
	}
	raw, _ := json.Marshal(ev)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record) VALUES(?,?,?,?,?,?)`,
		evID, reqID, projectID, domain.RequestEventWorkBlocked, occurredAt, string(raw)); err != nil {
		t.Fatal(err)
	}
	return evID
}

func assertNonTurnLiveBlock(t *testing.T, rep RequestMetricsReport, evID string) {
	t.Helper()
	if len(rep.Live.Blocked) != 1 || rep.Reliability.BlockedTurns != 2 {
		t.Fatalf("unexpected non-turn metrics: blocked=%+v turns=%d", rep.Live.Blocked, rep.Reliability.BlockedTurns)
	}
	blk := rep.Live.Blocked[0]
	if blk.Blocker.Kind != "assignment_blocked" || blk.Blocker.EventID != evID ||
		blk.BlockedSince == nil || *blk.BlockedSince != "2026-12-30T18:00:00Z" ||
		blk.Blocker.FailureKind != nil || blk.Blocker.Adapter != nil {
		t.Fatalf("non-turn block must report 18:00 event without stale turn data: %+v", blk)
	}
}

// TestRequestMetricsLiveBlockedNeverResurrectsUnblockedTurn verifies that when an
// assignment is marked blocked without any open work_blocked event and the only
// historical blocked turn was already unblocked, stats request returns a clean
// assignment_blocked item instead of resurrecting the stale turn.
func TestRequestMetricsLiveBlockedNeverResurrectsUnblockedTurn(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	now := time.Date(2026, 12, 30, 16, 10, 0, 0, time.UTC)
	b.s.SetACPClock(func() time.Time { return now })

	reqID, _ := b.createStartedWithAcceptedCard(strings.Repeat("1", 40))
	recordCoordinatorNoHandoffBlock(t, b, func(ts time.Time) { now = ts })

	now = time.Date(2026, 12, 30, 16, 15, 0, 0, time.UTC)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "resume"})
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}

	rep := mustRequestMetricsAt(t, b.s, reqID, time.Date(2026, 12, 30, 16, 30, 0, 0, time.UTC))
	if len(rep.Live.Blocked) != 1 {
		t.Fatalf("expected 1 blocked item, got %+v", rep.Live.Blocked)
	}
	blk := rep.Live.Blocked[0]
	if blk.Blocker.Kind != "assignment_blocked" || blk.BlockedSince != nil || blk.Blocker.FailureKind != nil || blk.Blocker.Adapter != nil {
		t.Fatalf("must not resurrect already-unblocked 16:12 turn: %+v", blk)
	}
}
