package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func buildV13Database(t *testing.T, path string) Snapshot {
	t.Helper()
	before := buildV12Database(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, ddl := range []string{
		"ALTER TABLE projects ADD COLUMN review_mode TEXT NOT NULL DEFAULT 'coordinator' CHECK(review_mode IN ('coordinator','revmux'));",
		"ALTER TABLE work_requests ADD COLUMN review_required INTEGER NOT NULL DEFAULT 0 CHECK(review_required IN (0,1));",
		requestReviewsSchema,
	} {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	return before
}

func TestRequestEventsMigrationV13ToV14AndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v13.sqlite")
	before := buildV13Database(t, path)

	orig := requestEventsSchema
	requestEventsSchema = orig + "\nTHIS IS AN INJECTED REQUEST EVENTS UPGRADE ERROR;"
	s, err := Open(t.Context(), path)
	requestEventsSchema = orig
	if err == nil {
		_ = s.Close()
		t.Fatal("broken v14 migration succeeded")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version, hasTable int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 13 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_events'").Scan(&hasTable); err != nil || hasTable != 0 {
		t.Fatalf("partial request_events table left behind: count=%d err=%v", hasTable, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	after, err := upgraded.Snapshot(t.Context())
	if err != nil || len(after.Projects) != len(before.Projects) {
		t.Fatalf("unexpected migrated snapshot: %+v %v", after, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", version, schemaVersion, err)
	}
	page, err := upgraded.RequestEvents(t.Context(), RequestEventQuery{})
	if err != nil || len(page.Events) != 0 || page.NextAfter != 0 || page.HasMore {
		t.Fatalf("unexpected initial request events page: %+v %v", page, err)
	}
}

func TestRequestEventsAtomicEmissionIsolationAndSafety(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()

	// Manual panel mutations remain isolated in events and never appear in request_events.
	if _, err := b.s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects[0].Name = "Renamed safely"
		snap.Projects[0].Version++
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "project.edit", ProjectID: b.projectID, Timestamp: "2026-12-13T00:00:00Z", Changes: []Change{}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	manualBefore, err := b.s.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "Implement"}).Body, &card); err != nil {
		t.Fatal(err)
	}
	// Non-done card moves emit no events.
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	rev1 := strings.Repeat("a", 40)
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev1})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "testing", ExpectedVersion: 3, Reason: "secret testing reason"})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "secret return reason"})
	rev2 := strings.Repeat("b", 40)
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: rev2})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "secret done reason"})

	// Ask + idempotent replay + answer + channel message (channel message must never emit).
	askKey := uuid.NewV4().String()
	askRes, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "ask"}, askKey, RequestInput{
		Question:       "SENSITIVE_QUESTION_TEXT",
		Scope:          "SENSITIVE_SCOPE_TEXT",
		Options:        []string{"SENSITIVE_OPT_1", "SENSITIVE_OPT_2"},
		Recommendation: "SENSITIVE_OPT_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "ask"}, askKey, RequestInput{
		Question:       "SENSITIVE_QUESTION_TEXT",
		Scope:          "SENSITIVE_SCOPE_TEXT",
		Options:        []string{"SENSITIVE_OPT_1", "SENSITIVE_OPT_2"},
		Recommendation: "SENSITIVE_OPT_1",
	}); err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	if err := json.Unmarshal(askRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "SENSITIVE_CHANNEL_MSG"})
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, DecisionID: dec.ID, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "SENSITIVE_OPT_2"}); err != nil {
		t.Fatal(err)
	}

	assertReviewAndACPBlockedEvents(t, b, reqID, card.ID, rev2, dec.ID, len(manualBefore))
}

func mustRequestReview(t *testing.T, b *reviewStoreBoard, reqID, rev, verification, retryOf string, cardVersions []string) domain.RequestReview {
	t.Helper()
	res, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{
		RequestID: reqID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: verification, RetryOf: retryOf, CardVersions: cardVersions,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: MaxReviewMaxRounds}})
	if err != nil {
		t.Fatalf("request-review failed: %v", err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		t.Fatal(err)
	}
	return rv
}

func mustClaimAndFinishReview(t *testing.T, b *reviewStoreBoard, maxRounds int, finish ReviewFinish) {
	t.Helper()
	claimed, err := b.s.ClaimReview(t.Context(), b.projectID, maxRounds)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	if _, err := b.s.FinishReview(t.Context(), claimed, finish, maxRounds); err != nil {
		t.Fatal(err)
	}
}

func mustListRequestReviews(t *testing.T, s *Store, reqID string) []domain.RequestReview {
	t.Helper()
	reviews, err := s.ListRequestReviews(t.Context(), reqID)
	if err != nil {
		t.Fatal(err)
	}
	return reviews
}

func assertReviewAndACPBlockedEvents(t *testing.T, b *reviewStoreBoard, reqID, cardID, rev2, decID string, manualCount int) {
	t.Helper()
	// Ordinary failed review (< maxRounds=3) emits NO event.
	mustRequestReview(t, b, reqID, rev2, "checked", "", []string{cardID + "@7"})
	exit1 := 1
	mustClaimAndFinishReview(t, b, 3, ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, StopReason: "SENSITIVE_REVIEW_FAIL"})

	// Degraded review (< maxRounds=3) emits ONE work_blocked with participant="".
	b.mutate(reqID, domain.Coordinator, cardID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 7, Reason: "fix"})
	rev3 := strings.Repeat("c", 40)
	b.mutate(reqID, cardID, cardID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 8, Revision: rev3})
	b.mutate(reqID, domain.Coordinator, cardID, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 9, Reason: "fixed"})
	rv2 := mustRequestReview(t, b, reqID, rev3, "rechecked", "", []string{cardID + "@10"})
	exit0 := 0
	mustClaimAndFinishReview(t, b, 3, ReviewFinish{
		State: domain.RequestReviewDegraded, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}}, StopReason: "SENSITIVE_DEGRADED",
	})

	// Error review emits ONE work_blocked with participant="coordinator" (no duplicate!).
	rv3 := mustRequestReview(t, b, reqID, rev3, "retry", rv2.ID, nil)
	mustClaimAndFinishReview(t, b, 4, ReviewFinish{State: domain.RequestReviewError, StopReason: "SENSITIVE_STOP_REASON"})
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "resume"})

	// Passed review emits NO event, then close emits request_completed.
	mustRequestReview(t, b, reqID, rev3, "retry", rv3.ID, nil)
	mustClaimAndFinishReview(t, b, 5, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	})
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{Revision: rev3, Verification: "SENSITIVE_VERIFICATION", Summary: "SENSITIVE_SUMMARY", CardVersions: []string{cardID + "@10"}})

	// ACP block on a second request emits work_blocked with block_source="acp" and participant.
	req2 := b.startWithReadyWorkspace()
	a, err := b.s.ClaimACP(t.Context(), b.projectID)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if err := b.s.FinishACP(t.Context(), a, "SENSITIVE_SETUP_ERR"); err != nil {
		t.Fatal(err)
	}

	verifyBlockedAndManualIsolation(t, b, req2, decID, rv2.ID, rv3.ID, manualCount)
}

func verifyBlockedAndManualIsolation(t *testing.T, b *reviewStoreBoard, req2, decID, rv2ID, rv3ID string, manualCount int) {
	t.Helper()
	page, err := b.s.RequestEvents(t.Context(), RequestEventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	rawPage, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"SENSITIVE_", "secret"} {
		if strings.Contains(string(rawPage), forbidden) {
			t.Fatalf("event page leaked sensitive text %q: %s", forbidden, rawPage)
		}
	}
	wantKinds := []string{
		domain.RequestEventDecisionRequested,
		domain.RequestEventDecisionAnswered,
		domain.RequestEventWorkBlocked,
		domain.RequestEventWorkBlocked,
		domain.RequestEventCardDone,
		domain.RequestEventRequestCompleted,
		domain.RequestEventWorkBlocked,
	}
	if len(page.Events) != len(wantKinds) {
		t.Fatalf("got %d events (%+v), want %d", len(page.Events), page.Events, len(wantKinds))
	}
	for i, kind := range wantKinds {
		if page.Events[i].Kind != kind || page.Events[i].Seq != int64(i+1) {
			t.Fatalf("event[%d] = %+v, want kind=%s seq=%d", i, page.Events[i], kind, i+1)
		}
		if err := page.Events[i].Validate(); err != nil {
			t.Fatalf("event[%d] validate: %v", i, err)
		}
	}
	if page.Events[0].DecisionID != decID || page.Events[1].DecisionID != decID {
		t.Fatalf("unexpected decision IDs: %+v", page.Events[0:2])
	}
	assertReviewAndACPBlockedPayloads(t, page.Events, req2, rv2ID, rv3ID)
	manualAfter, err := b.s.Events(t.Context())
	if err != nil || len(manualAfter) != manualCount {
		t.Fatalf("manual events changed: got %d want %d (err=%v)", len(manualAfter), manualCount, err)
	}
}

func assertReviewAndACPBlockedPayloads(t *testing.T, events []domain.RequestEvent, req2, rv2ID, rv3ID string) {
	t.Helper()
	if events[2].BlockSource != domain.RequestBlockSourceReview || events[2].ReviewID != rv2ID || events[2].ReviewState != "degraded" || events[2].Participant != "" {
		t.Fatalf("unexpected degraded event: %+v", events[2])
	}
	if events[3].BlockSource != domain.RequestBlockSourceReview || events[3].ReviewID != rv3ID || events[3].ReviewState != "error" || events[3].Participant != domain.Coordinator {
		t.Fatalf("unexpected error review event: %+v", events[3])
	}
	if events[6].BlockSource != domain.RequestBlockSourceACP || events[6].RequestID != req2 || events[6].Participant != domain.Coordinator {
		t.Fatalf("unexpected ACP blocked event: %+v", events[6])
	}
}

func TestRequestEventsReviewRecoveryDegradedLimitAndRecoverACP(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "C"}).Body, &card); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	rev := strings.Repeat("d", 40)
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	mustRequestReview(t, b, reqID, rev, "ok", "", []string{card.ID + "@4"})
	if _, err := b.s.ClaimReview(t.Context(), b.projectID, 3); err != nil {
		t.Fatal(err)
	}
	if err := b.s.RecoverReviews(t.Context()); err != nil {
		t.Fatal(err)
	}
	reviews := mustListRequestReviews(t, b.s, reqID)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "ok"})

	// Pending review without serviced project triggers ReconcileUnservicedReviews -> work_blocked(error).
	mustRequestReview(t, b, reqID, rev, "ok", reviews[0].ID, nil)
	if err := b.s.ReconcileUnservicedReviews(t.Context(), map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	reviews = mustListRequestReviews(t, b.s, reqID)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry stale"})

	// Round 3 claimed with stricter maxRounds=2 hits ClaimReview stale stop -> work_blocked(error, coordinator).
	rv3 := mustRequestReview(t, b, reqID, rev, "ok", reviews[1].ID, nil)
	if claimedStale, err := b.s.ClaimReview(t.Context(), b.projectID, 2); err != nil || claimedStale != nil {
		t.Fatalf("expected stale ClaimReview stop, got %+v %v", claimedStale, err)
	}
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry degraded limit"})

	// Round 4 finishing degraded at maxRounds=4 emits work_blocked(degraded, coordinator).
	rv4 := mustRequestReview(t, b, reqID, rev, "ok", rv3.ID, nil)
	exit0 := 0
	mustClaimAndFinishReview(t, b, 4, ReviewFinish{
		State: domain.RequestReviewDegraded, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	})
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry failed limit"})

	// Round 5 finishing failed at maxRounds=5 emits work_blocked(failed, coordinator).
	mustRequestReview(t, b, reqID, rev, "ok", rv4.ID, nil)
	exit1 := 1
	mustClaimAndFinishReview(t, b, 5, ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2})
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "recover acp"})

	// Running ACP assignment interrupted by daemon restart resolves project_id via RecoverACP.
	a, err := b.s.ClaimACP(t.Context(), b.projectID)
	if err != nil || a == nil {
		t.Fatalf("claim ACP: %+v %v", a, err)
	}
	if err := b.s.StartACPPrompt(t.Context(), a, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatal(err)
	}
	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertRecoveryEventSequence(t, b.s, reqID, b.projectID)
}

func assertRecoveryEventSequence(t *testing.T, s *Store, reqID, projectID string) {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 6 {
		t.Fatalf("got %d events: %+v", len(page.Events), page.Events)
	}
	wantStates := []string{"interrupted", "error", "error", "degraded", "failed"}
	for i, want := range wantStates {
		ev := page.Events[i]
		if ev.Kind != domain.RequestEventWorkBlocked || ev.BlockSource != domain.RequestBlockSourceReview || ev.ReviewState != want || ev.Participant != domain.Coordinator {
			t.Fatalf("event[%d]=%+v want review work_blocked state=%s", i, ev, want)
		}
	}
	acpEv := page.Events[5]
	if acpEv.Kind != domain.RequestEventWorkBlocked || acpEv.BlockSource != domain.RequestBlockSourceACP || acpEv.Participant != domain.Coordinator || acpEv.ProjectID != projectID {
		t.Fatalf("expected ACP RecoverACP event with resolved project_id, got %+v", acpEv)
	}
}

func assertEventQueryUsesIndex(t *testing.T, s *Store, query, arg, wantIndex string) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), query, arg, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if !strings.Contains(strings.Join(details, " "), wantIndex) {
		t.Fatalf("expected index %s in plan %v", wantIndex, details)
	}
}

func TestRequestEventsQueryPlansPaginationAndReset(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	r1 := b.startWithReadyWorkspace()
	r2 := b.startWithReadyWorkspace()
	addAndClose := func(reqID string, shaChar string) {
		var c domain.RequestCard
		if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "Work"}).Body, &c); err != nil {
			t.Fatal(err)
		}
		b.mutate(reqID, c.ID, c.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		rev := strings.Repeat(shaChar, 40)
		b.mutate(reqID, c.ID, c.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
		b.mutate(reqID, domain.Coordinator, c.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
		b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{Revision: rev, Verification: "ok", Summary: "closed"})
	}
	addAndClose(r1, "1")
	addAndClose(r2, "2")

	// Verify SQLite uses dedicated indexes for request_id and project_id queries.
	assertEventQueryUsesIndex(t, b.s, "EXPLAIN QUERY PLAN SELECT seq FROM request_events WHERE request_id=? AND seq>? ORDER BY seq LIMIT ?", r1, "request_events_request_seq")
	assertEventQueryUsesIndex(t, b.s, "EXPLAIN QUERY PLAN SELECT seq FROM request_events WHERE project_id=? AND seq>? ORDER BY seq LIMIT ?", b.projectID, "request_events_project_seq")

	// Filtered pagination on r1 (seqs 1, 2 while high-water mark is 4).
	p1, err := b.s.RequestEvents(t.Context(), RequestEventQuery{RequestID: r1, After: 0, Limit: 1})
	if err != nil || !p1.HasMore || p1.NextAfter != 1 || len(p1.Events) != 1 || p1.Events[0].RequestID != r1 {
		t.Fatalf("unexpected page 1: %+v %v", p1, err)
	}
	p2, err := b.s.RequestEvents(t.Context(), RequestEventQuery{InstanceID: p1.InstanceID, RequestID: r1, After: p1.NextAfter, Limit: 10})
	if err != nil || p2.HasMore || p2.NextAfter != 4 || len(p2.Events) != 1 || p2.Events[0].Seq != 2 {
		t.Fatalf("unexpected page 2 (must advance NextAfter to high-water 4): %+v %v", p2, err)
	}

	if _, err := b.s.RequestEvents(t.Context(), RequestEventQuery{InstanceID: uuid.NewV4().String()}); err == nil || !strings.Contains(err.Error(), "reset") {
		t.Fatalf("expected reset_required for wrong instance, got %v", err)
	}
	if _, err := b.s.RequestEvents(t.Context(), RequestEventQuery{InstanceID: p1.InstanceID, After: 5}); err == nil || !strings.Contains(err.Error(), "reset") {
		t.Fatalf("expected reset_required for future after, got %v", err)
	}
}

// Observable failure: a mid-close database error must roll back atomically so
// zero cards become done and zero partial transitions/events persist; external
// closure (closed_external) must never transition review_flow_v1 cards to done.
func TestReviewFlowMidCloseRollbackAtomicityAndExternalClosure(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqID := b.startReviewFlowWithReadyWorkspace()
	shaA, shaB, headRev := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	cardA := b.addAcceptedReviewFlowCard(reqID, "Card A", shaA)
	cardB := b.addAcceptedReviewFlowCard(reqID, "Card B", shaB, cardA.ID)

	// Inject a mid-close failure right at request_completed insertion (after
	// work_requests, both request_cards, both close_done transitions, and both
	// card_done events have already executed in the same transaction).
	if _, err := b.s.db.ExecContext(t.Context(), `
CREATE TRIGGER fail_mid_close BEFORE INSERT ON request_events
WHEN NEW.kind='request_completed'
BEGIN
 SELECT RAISE(ABORT, 'injected mid-close failure');
END;`); err != nil {
		t.Fatal(err)
	}
	closeKey := uuid.NewV4().String()
	closeTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}
	closeIn := RequestInput{
		Revision:     headRev,
		Verification: "all checks passed",
		Summary:      "atomic close test",
		CardVersions: cardVersionTokens(cardA, cardB),
	}
	if _, err := b.s.MutateRequest(t.Context(), closeTarget, closeKey, closeIn); err == nil {
		t.Fatal("expected injected mid-close error")
	}
	if _, err := b.s.db.ExecContext(t.Context(), "DROP TRIGGER fail_mid_close"); err != nil {
		t.Fatal(err)
	}

	// Verify zero cards became done, versions unchanged, zero close_done transitions, zero events, request still in_progress.
	assertRolledBackReviewFlowClose(t, b.s, reqID, cardA, cardB)

	// Retrying with the exact same idempotency key now succeeds atomically.
	res, err := b.s.MutateRequest(t.Context(), closeTarget, closeKey, closeIn)
	if err != nil {
		t.Fatalf("retry close after rollback failed: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	assertReviewFlowClosedCardsAndEvents(t, b.s, reqID, req, sortedVerifiedCards(cardA, cardB), map[string]string{cardA.ID: "review", cardB.ID: "review"}, "atomic close test")

	// External closure (closed_external) must NOT transition review_flow_v1 cards to done.
	assertReviewFlowExternalClosureLeavesCardsOpen(t, b, shaA)
}

func assertRolledBackReviewFlowClose(t *testing.T, s *Store, reqID string, cards ...domain.RequestCard) {
	t.Helper()
	readRes, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatalf("read request after rollback: %v", err)
	}
	req, ok := readRes.(domain.Request)
	if !ok {
		t.Fatalf("unexpected ReadRequest result type: %T", readRes)
	}
	if req.State != "in_progress" || req.Result != nil {
		t.Fatalf("request must remain in_progress without result after rollback, got %+v", req)
	}
	ids := make([]string, len(cards))
	for i, want := range cards {
		ids[i] = want.ID
		if after := readStoreCard(t, s, reqID, want.ID); after.State != "review" || after.Version != want.Version {
			t.Fatalf("card %s mutated across rolled-back close: got %+v want %+v", want.ID, after, want)
		}
		for _, tr := range readStoreTransitions(t, s, reqID, want.ID) {
			if tr.Action == domain.CardTransitionActionCloseDone || tr.To == "done" {
				t.Fatalf("rolled-back close left close_done transition on %s: %+v", want.ID, tr)
			}
		}
	}
	assertNoDoneCardsOrCloseEvents(t, s, reqID, ids...)
}

func assertReviewFlowExternalClosureLeavesCardsOpen(t *testing.T, b *reviewStoreBoard, sha string) {
	t.Helper()
	reqExt := b.startReviewFlowWithReadyWorkspace()
	cardExt := b.addAcceptedReviewFlowCard(reqExt, "Card Ext", sha)
	blockEventID := uuid.NewV4().String()
	if _, err := b.s.db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?, 'coordinator', 0, 'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, reqExt); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(?,?,?,?,?,?)`, blockEventID, reqExt, b.projectID, domain.RequestEventWorkBlocked, "2026-12-24T00:00:00Z",
		`{"block_source":"acp","participant":"coordinator"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.RecordExternalCompletion(t.Context(), reqExt, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.CloseExternalRequest(t.Context(), reqExt, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "Merged externally", Revision: sha, BlockEventID: blockEventID,
	}); err != nil {
		t.Fatalf("CloseExternalRequest failed: %v", err)
	}
	afterExt := readStoreCard(t, b.s, reqExt, cardExt.ID)
	if afterExt.State != "review" || afterExt.Version != cardExt.Version {
		t.Fatalf("CloseExternalRequest must not transition cards to done: got %+v want %+v", afterExt, cardExt)
	}
	assertNoDoneCardsOrCloseEvents(t, b.s, reqExt, cardExt.ID)
	extEvents, err := b.s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqExt})
	if err != nil {
		t.Fatal(err)
	}
	if len(extEvents.Events) != 2 || extEvents.Events[1].Kind != domain.RequestEventClosedExternal {
		t.Fatalf("expected work_blocked + request_closed_external only, got %+v", extEvents.Events)
	}
}
