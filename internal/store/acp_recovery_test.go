package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func countWorkBlockedEvents(t *testing.T, s *Store, reqID string) int {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, ev := range page.Events {
		if ev.Kind == domain.RequestEventWorkBlocked {
			count++
		}
	}
	return count
}

func channelItemCount(t *testing.T, s *Store, reqID string) []string {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	page := val.(RequestPage)
	out := make([]string, len(page.Items))
	for i, raw := range page.Items {
		out[i] = string(raw)
	}
	return out
}

func mustClaimSetupAttempt(t *testing.T, b workBoard, wantReq, prevClaim string) *ACPAssignment {
	t.Helper()
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil || a.RequestID != wantReq {
		t.Fatalf("claim %s: %+v %v", wantReq, a, err)
	}
	if prevClaim != "" && a.Claim == prevClaim {
		t.Fatalf("expected fresh claim ID, got repeated %s", a.Claim)
	}
	return a
}

func TestRecoverACPActivityIsScopedToAttemptEvenWithReusedSession(t *testing.T) {
	b := board(t)
	r := b.create()
	first := mustClaimSetupAttempt(t, b, r, "")
	ctx := t.Context()
	const session, profile = "same-session", "same-profile"
	fact := domain.ACPActivity{Kind: "execute", Status: "in_progress"}
	at := time.Now().UTC()
	if err := b.StartACPPrompt(ctx, first, session, profile); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.RecordACPActivity(ctx, first, fact, at); err != nil || !ok {
		t.Fatalf("record first attempt: %v %v", ok, err)
	}
	if err := b.RecoverACP(ctx); err != nil {
		t.Fatal(err)
	}
	b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Resume after inspection"})
	second := mustClaimSetupAttempt(t, b, r, first.Claim)
	if err := b.StartACPPrompt(ctx, second, session, profile); err != nil {
		t.Fatal(err)
	}
	stale := *second
	stale.Claim = first.Claim
	if ok, err := b.RecordACPActivity(ctx, &stale, fact, at.Add(time.Second)); err != nil || ok {
		t.Fatalf("recovered claim updated: %v %v", ok, err)
	}
	assertStoredActivity(t, b.Store, first.Claim, fact, at)
	assertStoredActivity(t, b.Store, second.Claim, domain.ACPActivity{}, time.Time{})
}

func failTransientSetup(t *testing.T, b workBoard, a *ACPAssignment, kind string) {
	t.Helper()
	if err := b.FinishACPWithObservation(t.Context(), a, "invalid or interrupted ACP exchange", ACPTurnFinish{
		FailureKind:    kind,
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func assertBackoffMetrics(t *testing.T, b workBoard, reqID string, asOf time.Time, wantRetry int) {
	t.Helper()
	rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: reqID,
		Period:    MetricsPeriod{AsOf: asOf},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Live.Blocked) != 0 || len(rep.Live.Queued) != 1 ||
		rep.Live.Queued[0].QueueReason != "setup_retry_backoff" ||
		rep.Live.Queued[0].SetupRetryCount != wantRetry || rep.Live.Queued[0].RetryAfter == nil {
		t.Fatalf("unexpected live backoff metrics: %+v", rep.Live)
	}
	if rep.Reliability.SetupOnlyAttempts != wantRetry || rep.Reliability.PromptedTurns != 0 ||
		rep.Reliability.AutomaticSetupRetries != wantRetry || rep.Reliability.BlockedTurns != 0 ||
		rep.Reliability.ByRecoveryMode[ACPRecoveryModeSetupRetry] != wantRetry {
		t.Fatalf("unexpected reliability in backoff: %+v", rep.Reliability)
	}
}

func assertExhaustedAndUnblockedMetrics(t *testing.T, b workBoard, reqID string, asOf time.Time) {
	t.Helper()
	rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: reqID,
		Period:    MetricsPeriod{AsOf: asOf},
	})
	if err != nil {
		t.Fatal(err)
	}
	rel := rep.Reliability
	if rel.TotalTurns != 4 || rel.SetupOnlyAttempts != 3 || rel.PromptedTurns != 1 ||
		rel.FailedStarts != 3 || rel.CompletedTurns != 1 || rel.BlockedTurns != 1 ||
		rel.AutomaticSetupRetries != 2 || rel.ConfirmedOwnerUnblocks != 1 ||
		rel.FollowUpAfterSetupRetry != 2 || rel.FollowUpAfterOwnerUnblock != 1 ||
		rel.ByRecoveryMode[ACPRecoveryModeSetupRetry] != 2 ||
		rel.ByRecoveryMode[ACPRecoveryModeOwnerUnblock] != 1 {
		t.Fatalf("unexpected final reliability metrics: %+v", rel)
	}
}

func assertRunningPhaseNeverAutoRetries(t *testing.T, b workBoard, reqID, cardID string) {
	t.Helper()
	dev1 := b.start(reqID, cardID)
	b.act(reqID, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(reqID, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("e", 40)})
	if err := b.FinishACPWithObservation(t.Context(), dev1, "interrupted after review", ACPTurnFinish{
		FailureKind:    "wire_error",
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
	if n := countWorkBlockedEvents(t, b.Store, reqID); n != 1 {
		t.Fatalf("committed handoff must not block, work_blocked=%d", n)
	}
	cRun := b.start(reqID, domain.Coordinator)
	if err := b.FinishACPWithObservation(t.Context(), cRun, "ACP turn timed out", ACPTurnFinish{
		FailureKind:    "timeout",
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
	if n := countWorkBlockedEvents(t, b.Store, reqID); n != 2 {
		t.Fatalf("post-prompt failure must block immediately without retry, work_blocked=%d", n)
	}
	b.idle()
}

func TestACPSetupRetryBackoffQueueFairnessRestartAndExhaustion(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })

	reqA := b.create()
	reqB := b.create()
	verifier := testTokenVerifier("setup-retry")
	binding := mustCreateBlockBinding(t, b.Store, reqA, "setup-retry-agent", verifier)

	// Attempt 1 on reqA fails transiently during setup before StartACPPrompt.
	a1 := mustClaimSetupAttempt(t, b, reqA, "")
	failTransientSetup(t, b, a1, "init")
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 0 || len(channelItemCount(t, b.Store, reqA)) != 0 {
		t.Fatalf("transient setup retry emitted block notice or event: work_blocked=%d", n)
	}
	assertBackoffMetrics(t, b, reqA, now.Add(500*time.Millisecond), 1)

	// Peer ready request reqB must immediately take the slot while reqA waits in backoff.
	bClaim := b.start(reqB, domain.Coordinator)
	b.act(reqB, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "peer progressed"})
	b.end(bClaim)

	// Daemon restart during backoff must preserve remaining budget and retry_after deadline.
	now = now.Add(1 * time.Second)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	reqC := b.create()
	cClaim := b.start(reqC, domain.Coordinator)
	b.act(reqC, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "reqC progressed"})
	b.end(cClaim)

	// Retry 1 expires after 2s -> attempt 2 fails -> 4s backoff.
	now = now.Add(1500 * time.Millisecond)
	a2 := mustClaimSetupAttempt(t, b, reqA, a1.Claim)
	failTransientSetup(t, b, a2, "session")
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 0 {
		t.Fatalf("retry 2 must not emit work_blocked, got %d", n)
	}
	if reactions := mustListScopedReactions(t, b.Store, binding.ID, verifier, BlockReactionQuery{}); len(reactions) != 0 {
		t.Fatalf("premature block reactions during backoff: %d", len(reactions))
	}
	now = now.Add(3 * time.Second)
	b.idle()

	// Retry 2 expires after 4s -> attempt 3 fails -> budget exhausted -> ONE block.
	now = now.Add(1500 * time.Millisecond)
	a3 := mustClaimSetupAttempt(t, b, reqA, a2.Claim)
	failTransientSetup(t, b, a3, "config")
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 1 {
		t.Fatalf("exhaustion must emit exactly 1 work_blocked event, got %d", n)
	}
	if msgs := channelItemCount(t, b.Store, reqA); len(msgs) != 1 || !strings.Contains(msgs[0], "automatic retry budget exhausted (2 retries after 3 attempts)") {
		t.Fatalf("unexpected exhaustion block notice: %v", msgs)
	}
	b.idle()

	reactions := mustListScopedReactions(t, b.Store, binding.ID, verifier, BlockReactionQuery{})
	if len(reactions) != 1 {
		t.Fatalf("expected one block reaction after exhaustion, got %d", len(reactions))
	}
	assertACPBlockContext(t, b.Store, binding, verifier, reactions[0].ID, domain.BlockCauseACPSetupFailed, true, "failed_start", "config")

	// Owner unblock resets retry budget and records owner_unblock recovery mode.
	now = now.Add(1 * time.Second)
	b.act(reqA, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "adapter fixed, resume"})
	a4 := b.start(reqA, domain.Coordinator)
	b.act(reqA, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(reqA, domain.Coordinator, "", "add-card", RequestInput{Title: "work card"})
	b.end(a4)

	assertExhaustedAndUnblockedMetrics(t, b, reqA, now.Add(time.Second))
	assertRunningPhaseNeverAutoRetries(t, b, reqA, cardID)
}

func TestACPSetupRestartLoopRespectsFiniteBudget(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	req := b.create()

	// Attempt 1 interrupted by restart -> 2s backoff (no immediate retry).
	mustClaimSetupAttempt(t, b, req, "")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	// A second restart while already in backoff must preserve the existing retry_after deadline.
	now = now.Add(1 * time.Second)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()

	// Advance past 2s backoff -> attempt 2 interrupted by restart -> 4s backoff.
	now = now.Add(1 * time.Second)
	mustClaimSetupAttempt(t, b, req, "")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Second)
	b.idle()

	// Advance past 4s backoff -> attempt 3 interrupted by restart -> budget exhausted -> block!
	now = now.Add(1 * time.Second)
	mustClaimSetupAttempt(t, b, req, "")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
		t.Fatalf("expected 1 work_blocked after setup restart exhaustion, got %d", n)
	}
	if msgs := channelItemCount(t, b.Store, req); len(msgs) != 1 || !strings.Contains(msgs[0], "interrupted by daemon restart; automatic retry budget exhausted") {
		t.Fatalf("unexpected restart exhaustion notice: %v", msgs)
	}
	rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: req, Period: MetricsPeriod{AsOf: now.Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Reliability.TotalTurns != 3 || rep.Reliability.SetupOnlyAttempts != 3 || rep.Reliability.PromptedTurns != 0 ||
		rep.Reliability.AutomaticSetupRequeues != 2 || rep.Reliability.BlockedTurns != 1 ||
		rep.Reliability.ByRecoveryMode[ACPRecoveryModeRestartRequeue] != 2 {
		t.Fatalf("unexpected restart exhaustion reliability: %+v", rep.Reliability)
	}
}

func TestRequestMutationHashExcludesClaimField(t *testing.T) {
	type legacyTarget struct {
		Action, Actor, RequestID, CardID, DecisionID, ReviewID string
	}
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	key := uuid.NewV4().String()
	in := RequestInput{Title: "card"}
	legacyHash := observerHash(struct {
		Target legacyTarget
		Input  RequestInput
	}{
		Target: legacyTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID},
		Input:  in,
	})
	withoutClaim := requestMutation(RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID,
	}, key, in)
	withClaim := requestMutation(RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, Claim: uuid.NewV4().String(), RequestID: reqID, CardID: cardID,
	}, key, in)
	if withoutClaim.Hash != legacyHash || withClaim.Hash != legacyHash {
		t.Fatalf("Claim polluted mutation receipt hash: legacy=%s without=%s with=%s", legacyHash, withoutClaim.Hash, withClaim.Hash)
	}
}

func downgradeDBToV16(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	for _, stmt := range []string{
		"ALTER TABLE acp_assignments DROP COLUMN setup_retry_count",
		"ALTER TABLE acp_assignments DROP COLUMN setup_retry_after_ms",
		"ALTER TABLE acp_turns DROP COLUMN recovery_mode",
		"DROP TABLE legacy_request_epic_keys",
		"PRAGMA user_version=16",
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func assertTurnRecoveryMode(t *testing.T, s *Store, claimID, want string) {
	t.Helper()
	turn, err := s.ACPTurn(t.Context(), claimID)
	if err != nil || turn.RecoveryMode == nil || *turn.RecoveryMode != want {
		t.Fatalf("expected recovery_mode=%q on %s, got %+v %v", want, claimID, turn, err)
	}
}

func TestV16ToV17ACPRecoveryMigrationBackfillsRecoveryMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v16.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	b := workBoard{t, s, ""}
	now := time.Now().UTC()
	b.SetACPClock(func() time.Time { return now })
	p, _ := seed(t, s)
	b.project = p.ID
	req := b.create()

	c1 := mustClaimSetupAttempt(t, b, req, "")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(DefaultACPSetupRetryDelay)
	c2 := b.start(req, domain.Coordinator)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.act(req, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "resume"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	downgradeDBToV16(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	assertTurnRecoveryMode(t, upgraded, c1.Claim, ACPRecoveryModeRestartRequeue)
	assertTurnRecoveryMode(t, upgraded, c2.Claim, ACPRecoveryModeOwnerUnblock)
	if _, err := uuid.Parse(c1.Claim); err != nil {
		t.Fatal(err)
	}
}

func arteldBlockNotices(t *testing.T, s *Store, reqID string) []domain.ChannelMessage {
	t.Helper()
	rawItems := channelItemCount(t, s, reqID)
	var out []domain.ChannelMessage
	for _, raw := range rawItems {
		var msg domain.ChannelMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Author == "arteld" && msg.Recipient == domain.RequestOwner {
			out = append(out, msg)
		}
	}
	return out
}

func assertRunningTimeoutNotice(t *testing.T, msg domain.ChannelMessage, participant, wantHandoff, forbidHandoff string) {
	t.Helper()
	for _, want := range []string{
		"ACP assignment " + participant + " blocked:",
		"ACP turn timed out in running phase (prompt delivery and execution unconfirmed)",
		wantHandoff,
		"turn outcome unknown",
		"inspect the card, channel, workspace and any external actions before resuming",
	} {
		if !strings.Contains(msg.Text, want) {
			t.Fatalf("running timeout notice missing %q:\n%s", want, msg.Text)
		}
	}
	if forbidHandoff != "" && strings.Contains(msg.Text, forbidHandoff) {
		t.Fatalf("running timeout notice unexpectedly contained %q:\n%s", forbidHandoff, msg.Text)
	}
}

func assertRunningTimeoutTurn(t *testing.T, s *Store, claimID string, wantHandedOff int, wantBlocked bool) {
	t.Helper()
	turn, err := s.ACPTurn(t.Context(), claimID)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Phase != "running" || turn.Outcome == nil || *turn.Outcome != "timeout" ||
		turn.FailureKind == nil || *turn.FailureKind != "timeout" ||
		turn.HandedOff != wantHandedOff || turn.Blocked != wantBlocked {
		t.Fatalf("unexpected running timeout turn: %+v", turn)
	}
}

func assertRunningTimeoutNoHandoffAndRestart(t *testing.T) {
	b := board(t)
	req := b.create()
	verifier := testTokenVerifier("dev-running-timeout")
	binding := mustCreateBlockBinding(t, b.Store, req, "timeout-diag-agent", verifier)

	coord := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "developer timeout card"})
	b.end(coord)

	dev := b.start(req, cardID)
	b.act(req, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	if err := b.FinishACPWithObservation(t.Context(), dev, "ACP turn timed out", ACPTurnFinish{
		FailureKind:    "timeout",
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
		t.Fatalf("expected 1 work_blocked event, got %d", n)
	}
	notices := arteldBlockNotices(t, b.Store, req)
	if len(notices) != 1 {
		t.Fatalf("expected 1 arteld block notice, got %v", notices)
	}
	assertRunningTimeoutNotice(t, notices[0], cardID, "no handoff recorded", "interim handoff")
	assertRunningTimeoutTurn(t, b.Store, dev.Claim, 0, true)

	reactions := mustListScopedReactions(t, b.Store, binding.ID, verifier, BlockReactionQuery{})
	if len(reactions) != 1 {
		t.Fatalf("expected 1 block reaction, got %d", len(reactions))
	}
	assertACPBlockContext(t, b.Store, binding, verifier, reactions[0].ID, domain.BlockCauseACPTurnTimeout, true, "timeout", "timeout")
	ctxData, err := b.GetScopedBlockReactionContext(t.Context(), binding.ID, verifier, reactions[0].ID)
	if err != nil || ctxData.ACP == nil || ctxData.ACP.HandedOff != 0 || ctxData.ACP.TurnPhase != "running" {
		t.Fatalf("unexpected ACP block reaction context: %+v %v", ctxData.ACP, err)
	}

	// Restart recovery must not resume an already-blocked assignment or duplicate the block.
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, req); n != 1 || len(arteldBlockNotices(t, b.Store, req)) != 1 {
		t.Fatalf("restart duplicated block or notice: events=%d notices=%d", n, len(arteldBlockNotices(t, b.Store, req)))
	}

	// Non-owner messages must not clear the block; only an owner message resumes.
	b.act(req, domain.Coordinator, "", "message", RequestInput{Recipient: cardID, Text: "ordinary wake"})
	b.idle()
	b.act(req, domain.RequestOwner, "", "message", RequestInput{Recipient: cardID, Text: "inspected workspace; continue"})
	resumed := b.start(req, cardID)
	if resumed.Claim == dev.Claim {
		t.Fatalf("expected fresh claim after owner unblock, got %s", resumed.Claim)
	}
	assertTurnRecoveryMode(t, b.Store, dev.Claim, ACPRecoveryModeOwnerUnblock)
	b.act(req, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(resumed)
	coordDone := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, cardID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified after manual resume"})
	b.act(req, domain.Coordinator, "", "close", RequestInput{
		Revision:     strings.Repeat("a", 40),
		Verification: "verified after manual resume",
		Summary:      "resumed after running timeout",
	})
	b.end(coordDone)
	b.idle()

	assertNonTimeoutRunningInterruptions(t, b)
}

func assertNonTimeoutRunningInterruptions(t *testing.T, b workBoard) {
	t.Helper()
	// Contrast with a non-timeout running interruption and daemon restart so the owner can distinguish timeout from other breaks.
	reqOther := b.create()
	cOther := b.start(reqOther, domain.Coordinator)
	if err := b.FinishACPWithObservation(t.Context(), cOther, "connection reset", ACPTurnFinish{
		FailureKind: "wire_error",
	}); err != nil {
		t.Fatal(err)
	}
	otherNotices := arteldBlockNotices(t, b.Store, reqOther)
	if len(otherNotices) != 1 || !strings.Contains(otherNotices[0].Text, unknownACP) ||
		strings.Contains(otherNotices[0].Text, "timed out in running phase") {
		t.Fatalf("unexpected non-timeout interruption notice: %v", otherNotices)
	}

	reqRestart := b.create()
	b.start(reqRestart, domain.Coordinator)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartNotices := arteldBlockNotices(t, b.Store, reqRestart)
	if len(restartNotices) != 1 || !strings.Contains(restartNotices[0].Text, unknownACP) ||
		strings.Contains(restartNotices[0].Text, "timed out in running phase") {
		t.Fatalf("unexpected daemon restart interruption notice: %v", restartNotices)
	}
}

func assertRunningTimeoutInterimHandoff(t *testing.T) {
	runCase := func(t *testing.T, action string) domain.ChannelMessage {
		t.Helper()
		b := board(t)
		req := b.create()
		coord := b.start(req, domain.Coordinator)
		b.act(req, domain.Coordinator, "", "start", RequestInput{})
		switch action {
		case "add-card":
			b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "interim card before timeout"})
		case "ask":
			b.act(req, domain.Coordinator, "", "ask", RequestInput{
				Question:       "Choose mode?",
				Scope:          "interim timeout",
				Options:        []string{"a", "b"},
				Recommendation: "a",
			})
		default:
			t.Fatalf("unsupported interim action %q", action)
		}
		if err := b.FinishACPWithObservation(t.Context(), coord, "ACP turn timed out", ACPTurnFinish{
			FailureKind: "timeout",
		}); err != nil {
			t.Fatal(err)
		}
		b.idle()
		if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
			t.Fatalf("%s: expected 1 work_blocked event, got %d", action, n)
		}
		notices := arteldBlockNotices(t, b.Store, req)
		if len(notices) != 1 {
			t.Fatalf("%s: expected 1 block notice, got %v", action, notices)
		}
		assertRunningTimeoutNotice(t, notices[0], domain.Coordinator, "interim handoff recorded without confirmed completion", "no handoff recorded")
		assertRunningTimeoutTurn(t, b.Store, coord.Claim, 1, true)
		if err := b.RecoverACP(t.Context()); err != nil {
			t.Fatal(err)
		}
		b.idle()
		if n := countWorkBlockedEvents(t, b.Store, req); n != 1 || len(arteldBlockNotices(t, b.Store, req)) != 1 {
			t.Fatalf("%s: restart duplicated block or notice", action)
		}
		return notices[0]
	}

	cardNotice := runCase(t, "add-card")
	decisionNotice := runCase(t, "ask")
	// With handed_off=1 alone the store cannot know whether the interim action was a card, message or decision.
	if cardNotice.Text != decisionNotice.Text {
		t.Fatalf("handed_off=1 notice guessed action type:\ncard:     %s\ndecision: %s", cardNotice.Text, decisionNotice.Text)
	}
}

func assertRunningTimeoutConfirmedHandoffAndSetupFailure(t *testing.T) {
	b := board(t)
	req := b.create()
	coord := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "confirmed handoff card"})
	b.end(coord)

	// Confirmed handoff (handed_off=2) must win even if the prompt response times out.
	dev := b.start(req, cardID)
	b.act(req, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(req, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("c", 40)})
	if err := b.FinishACPWithObservation(t.Context(), dev, "ACP turn timed out", ACPTurnFinish{
		FailureKind:    "timeout",
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
	if n := countWorkBlockedEvents(t, b.Store, req); n != 0 || len(arteldBlockNotices(t, b.Store, req)) != 0 {
		t.Fatalf("confirmed handoff must not block on timeout: events=%d notices=%v", n, arteldBlockNotices(t, b.Store, req))
	}
	assertRunningTimeoutTurn(t, b.Store, dev.Claim, 2, false)
	coordReview := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, cardID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified after lost prompt response"})
	b.act(req, domain.Coordinator, "", "close", RequestInput{
		Revision:     strings.Repeat("c", 40),
		Verification: "verified confirmed handoff",
		Summary:      "closed after lost prompt response",
	})
	b.end(coordReview)
	b.idle()

	// Failure before prompt delivery (setup phase) must preserve setup policy and not report a running timeout.
	reqSetup := b.create()
	setupClaim := mustClaimSetupAttempt(t, b, reqSetup, "")
	if err := b.FinishACPWithObservation(t.Context(), setupClaim, "ACP turn timed out during prompt setup", ACPTurnFinish{
		FailureKind:    "timeout",
		SetupRetryable: false,
	}); err != nil {
		t.Fatal(err)
	}
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, reqSetup); n != 1 {
		t.Fatalf("expected 1 work_blocked event for setup timeout, got %d", n)
	}
	setupNotices := arteldBlockNotices(t, b.Store, reqSetup)
	if len(setupNotices) != 1 || !strings.Contains(setupNotices[0].Text, "ACP turn timed out during prompt setup") ||
		strings.Contains(setupNotices[0].Text, "running phase") || strings.Contains(setupNotices[0].Text, "prompt delivery started") {
		t.Fatalf("unexpected setup timeout notice: %v", setupNotices)
	}
	setupTurn, err := b.ACPTurn(t.Context(), setupClaim.Claim)
	if err != nil || setupTurn.Phase != "setup" || setupTurn.Outcome == nil || *setupTurn.Outcome != "timeout" || !setupTurn.Blocked {
		t.Fatalf("unexpected setup timeout turn: %+v %v", setupTurn, err)
	}
}

func TestACPRunningTimeoutDiagnosticNoticeAndHandoffBoundaries(t *testing.T) {
	t.Run("no_handoff_vs_wire_error_and_restart", assertRunningTimeoutNoHandoffAndRestart)
	t.Run("interim_card_and_decision_without_confirmed_completion", assertRunningTimeoutInterimHandoff)
	t.Run("confirmed_handoff_and_setup_timeout", assertRunningTimeoutConfirmedHandoffAndSetupFailure)
}

// TestRecoverACPBackgroundOperationsSetupRunningAndQueued verifies RecoverACP
// behavior for background_operations across daemon restarts:
//   - queued operations remain queued;
//   - setup operations finish as failed without automatic re-claim;
//   - running operations finish as unknown without automatic re-claim,
//     freeing slots for independent work.
func TestRecoverACPBackgroundOperationsSetupRunningAndQueued(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)

	setupID := insertRawBackgroundOp(t, b.s, "custom_bg", b.projectID, "/test-review", "setup")
	runningID := insertRawBackgroundOp(t, b.s, "custom_bg", b.projectID, "/test-review", "running")
	queuedID := insertRawBackgroundOp(t, b.s, "custom_bg", b.projectID, "/test-review", "queued")

	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}

	assertOp := func(id, wantState, wantReason string) {
		t.Helper()
		var state, reason string
		if err := b.s.db.QueryRowContext(t.Context(), "SELECT state, reason_code FROM background_operations WHERE id=?", id).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != wantState || reason != wantReason {
			t.Fatalf("background_operations(%s) = (%q,%q), want (%q,%q)", id, state, reason, wantState, wantReason)
		}
	}
	assertOp(setupID, "failed", "daemon_restart_before_prompt")
	assertOp(runningID, "unknown", "daemon_restart_outcome_unknown")
	assertOp(queuedID, "queued", "")

	// Independent request can claim the freed slot immediately.
	indepReq := createStoreRequest(t, b.s, b.projectID, "Independent work after background recovery")
	mustClaimACPWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1}, indepReq, domain.Coordinator)
}

func reopenBoardStore(t *testing.T, dbPath string, projectID string) workBoard {
	t.Helper()
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	return workBoard{T: t, Store: s, project: projectID}
}

func TestRecoverACPReviewFlowRevokedAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sibling   string
		wantBlock bool
	}{
		{"only_acceptance_revoked", "", true},
		{"prior_turn_acceptance_is_not_evidence", "prior", true},
		{"same_turn_acceptance_survives_stage_advance", "same", false},
		{"dependent_acceptance_revoked_transitively", "dependent", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
			s, err := Open(t.Context(), dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			p, _ := seed(t, s)
			b := workBoard{t, s, p.ID}
			r := b.createReviewFlow()
			coord := b.start(r, domain.Coordinator)
			b.act(r, domain.Coordinator, "", "start", RequestInput{})
			a := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
			b.end(coord)
			submitDirectCardToReview(b, r, a, strings.Repeat("a", 40))
			coord = b.start(r, domain.Coordinator)
			accept := func(id string) {
				b.act(r, domain.Coordinator, id, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
			}
			if tc.sibling == "dependent" {
				accept(a)
				dep := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{a}})
				b.end(coord)
				submitDirectCardToReview(b, r, dep, strings.Repeat("b", 40))
				b.start(r, domain.Coordinator)
				accept(dep)
			} else {
				if tc.sibling != "" {
					other := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "independent"})
					// Submit while A is awaiting the coordinator.
					b.end(coord)
					submitDirectCardToReview(b, r, other, strings.Repeat("b", 40))
					coord = b.start(r, domain.Coordinator)
					accept(other)
					if tc.sibling == "prior" {
						b.end(coord)
						b.start(r, domain.Coordinator)
					} else {
						b.act(r, domain.Coordinator, other, "move", RequestInput{State: "testing", ExpectedVersion: 4, Reason: "testing"})
					}
				}
				accept(a)
			}
			b.act(r, domain.Coordinator, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "verification failed"})
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			b = reopenBoardStore(t, dbPath, p.ID)
			if tc.wantBlock {
				assertBlockedWithTurnOutcome(t, b, r, domain.Coordinator, "interrupted", "daemon_restart")
				b.idle()
			} else {
				b.start(r, a)
			}
		})
	}
}

func TestRecoverACPReviewFlowDependencyRestorationAndCrashBoundaries(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)

	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	b := workBoard{T: t, Store: s, project: p.ID}

	// Setup A -> B (started, wake==consumed), A -> B2 (rework_requested, wake>consumed), A -> B3 (reverify_required).
	r := b.createReviewFlow()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	cB1 := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B1 started", DependsOn: []string{cA}})
	cB2 := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B2 rework", DependsOn: []string{cA}})
	cB3 := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B3 submitted", DependsOn: []string{cA}})
	b.end(coord)

	devA := b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.end(devA)

	// Coordinator accepts A and crashes BEFORE FinishACP (handed_off=2 -> reconciles to idle and lets B1 run!).
	_ = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A accepted before crash"})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = reopenBoardStore(t, dbPath, p.ID)

	// B1 starts development (wake=1, consumed=1) and pauses; B2 submits; B3 submits.
	devB1 := b.start(r, cB1)
	b.act(r, cB1, cB1, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB1, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "paused in dev"})
	b.end(devB1)
	devB2 := b.start(r, cB2)
	b.act(r, cB2, cB2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB2, cB2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha2})
	b.end(devB2)
	// Coordinator drains wake by reworking B2, then B3 submits.
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "rework B2"})
	b.end(coord)
	// Let B3 run first by pausing B2? No, B2 is ahead of B3 in rowid; let B2 pause via owner message, no wait: B2 can stay rework_requested if we rework A now!
	// First submit B3 via static API? Better: claim B2, wait no — let B3 submit before B2 is reworked!
	// Actually B2 already has wake=2, consumed=1; let B3 submit by claiming B2? Wait: B2 is runnable right now.
	// Let's finish B2's resubmit -> accept -> submit B3 -> rework A + rework B2 -> clean!
	devB2 = b.start(r, cB2)
	b.act(r, cB2, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 4, Revision: sha2})
	b.end(devB2)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "B2 ok"})
	b.end(coord)
	devB3 := b.start(r, cB3)
	b.act(r, cB3, cB3, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB3, cB3, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha3})
	b.end(devB3)

	// Now: B1 is in development (wake=1, consumed=1), B2 is accepted (wake=2, consumed=2), B3 is pending_review (wake=1, consumed=1).
	// Coordinator reworks A AND reworks B2 (so B2 has wake=3, consumed=2 > consumed), leaving B3 reverify_required.
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework A"})
	b.act(r, domain.Coordinator, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 7, Reason: "rework B2"})
	b.end(coord)
	assertWakeState(t, b.Store, r, cB1, 1, 1, false, "idle")
	assertWakeState(t, b.Store, r, cB2, 3, 2, false, "idle")
	assertWakeState(t, b.Store, r, cB3, 1, 1, false, "idle")

	// Developer A resubmits and crashes BEFORE FinishACP (handed_off=2 -> reconciles cleanly to idle, coordinator wakes!).
	_ = b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha4})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = reopenBoardStore(t, dbPath, p.ID)

	// Coordinator re-accepts A -> B1 gets wake=2 (consumed=1), B2 keeps wake=3 (not doubled!), B3 stays wake=1 (consumed=1, waits for coordinator!).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A re-accepted"})
	b.end(coord)

	// Simulate daemon restart right after A's re-acceptance before B1/B2 run!
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = reopenBoardStore(t, dbPath, p.ID)

	assertWakeState(t, b.Store, r, cB1, 2, 1, false, "idle")
	assertWakeState(t, b.Store, r, cB2, 3, 2, false, "idle")
	assertWakeState(t, b.Store, r, cB3, 1, 1, false, "idle")

	// Coordinator wakes first (to re-verify B3 which is reverify_required with ready dep A!), NOT developer B3!
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB3, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B3 re-accepted"})
	b.end(coord)

	// B1 resumes ONCE and submits; B2 runs ONCE and resubmits; B3 developer is never woken.
	devB1 = b.start(r, cB1)
	b.act(r, cB1, cB1, "move", RequestInput{State: "review", ExpectedVersion: 3, Revision: sha4})
	b.end(devB1)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B1 ok"})
	b.end(coord)

	devB2 = b.start(r, cB2)
	b.act(r, cB2, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 8, Revision: sha4})
	b.end(devB2)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 9, Reason: "B2 ok"})
	b.end(coord)

	// Coordinator wakes for close, but crashes after rework (handed_off=1) on another request -> blocks with unknown outcome (no auto-retry).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "close", RequestInput{
		Revision:     sha4,
		Verification: "verified after restarts",
		Summary:      "Closed cleanly after restarts",
		CardVersions: []string{cA + "@7", cB1 + "@5", cB2 + "@10", cB3 + "@5"},
	})
	b.end(coord)
	b.idle()

	// Crash after coordinator rework (handed_off=1) MUST block as unknown/interrupted (not idle).
	rCrash := b.createReviewFlow()
	cCrash := b.start(rCrash, domain.Coordinator)
	b.act(rCrash, domain.Coordinator, "", "start", RequestInput{})
	cardCrash := b.act(rCrash, domain.Coordinator, "", "add-card", RequestInput{Title: "Crash"})
	b.end(cCrash)
	dCrash := b.start(rCrash, cardCrash)
	b.act(rCrash, cardCrash, cardCrash, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rCrash, cardCrash, cardCrash, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.end(dCrash)
	_ = b.start(rCrash, domain.Coordinator)
	b.act(rCrash, domain.Coordinator, cardCrash, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "rework before crash"})
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	b = reopenBoardStore(t, dbPath, p.ID)
	assertBlockedWithTurnOutcome(t, b, rCrash, domain.Coordinator, "interrupted", "daemon_restart")
	b.idle()
}

func assertAssignmentPhaseClaimAndRetries(t *testing.T, s *Store, reqID, participant, wantPhase, wantClaim string, wantRetries int) {
	t.Helper()
	var phase, claim string
	var retries int
	if err := s.db.QueryRowContext(t.Context(),
		"SELECT phase, claim, setup_retry_count FROM acp_assignments WHERE request_id=? AND participant=?",
		reqID, participant).Scan(&phase, &claim, &retries); err != nil {
		t.Fatal(err)
	}
	if phase != wantPhase || claim != wantClaim || retries != wantRetries {
		t.Fatalf("assignment(%s,%s) = (phase=%q, claim=%q, retries=%d), want (%q, %q, %d)",
			reqID, participant, phase, claim, retries, wantPhase, wantClaim, wantRetries)
	}
}

func assertOpenACPTurnStatus(t *testing.T, s *Store, claimID, wantStatus string) {
	t.Helper()
	turn, err := s.ACPTurn(t.Context(), claimID)
	if err != nil {
		t.Fatalf("ACPTurn(%s): %v", claimID, err)
	}
	if turn.Status != wantStatus {
		t.Fatalf("ACPTurn(%s).Status = %q, want %q", claimID, turn.Status, wantStatus)
	}
}

func assertNoBlockEventsOrNotices(t *testing.T, s *Store, reqIDs ...string) {
	t.Helper()
	for _, reqID := range reqIDs {
		if n := countWorkBlockedEvents(t, s, reqID); n != 0 {
			t.Fatalf("unknown-protocol request %s emitted %d work_blocked events, want 0", reqID, n)
		}
		if notices := arteldBlockNotices(t, s, reqID); len(notices) != 0 {
			t.Fatalf("unknown-protocol request %s got unexpected block notices: %v", reqID, notices)
		}
	}
}

func assertSupportedSiblingClaimable(t *testing.T, b workBoard, wantReq string) {
	t.Helper()
	ctx := t.Context()
	work, err := b.ClaimProjectWork(ctx, b.project, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.RequestID != wantReq || work.Assignment.Participant != domain.Coordinator {
		t.Fatalf("ClaimProjectWork must claim supported sibling %s, got %+v err=%v", wantReq, work, err)
	}
	if err := b.ReleaseACPSetup(ctx, work.Assignment, "pk-ready", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	a, err := b.ClaimACP(ctx, b.project)
	if err != nil || a == nil || a.RequestID != wantReq || a.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP must claim supported sibling %s, got %+v err=%v", wantReq, a, err)
	}
}

// Observable failure: RecoverACP (setup recovery, running recovery, and orphan
// turn cleanup) previously lacked a supported-protocol filter, so restarting
// arteld could mutate unknown-protocol assignments/turns and emit work_blocked
// events; leaving unknown-protocol setup/running rows untouched could also hold
// project slots and starve supported-protocol sibling requests.
func TestRecoverACPSkipsUnknownProtocolAndPreservesSchedulerIsolation(t *testing.T) {
	b := board(t)
	ctx := t.Context()

	// 1. Unknown-protocol request left in setup with open turn.
	reqUnkSetup := b.createReviewFlow()
	unkSetup := mustClaimSetupAttempt(t, b, reqUnkSetup, "")
	setStoreRequestProtocol(t, b.Store, reqUnkSetup, "review_flow_v99")

	// 2. Unknown-protocol request left in running with open turn.
	reqUnkRun := b.createReviewFlow()
	unkRun := mustClaimSetupAttempt(t, b, reqUnkRun, "")
	if err := b.StartACPPrompt(ctx, unkRun, "sess-unk-run", "pk-unk"); err != nil {
		t.Fatal(err)
	}
	setStoreRequestProtocol(t, b.Store, reqUnkRun, "review_flow_v99")

	// 3. Unknown-protocol request with an orphan open acp_turns row.
	reqUnkOrphan := b.createReviewFlow()
	orphanClaim := uuid.NewV4().String()
	if _, err := b.db.ExecContext(ctx,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at)
 VALUES(?,?,?,'coordinator','coordinator',NULL,'open','running',?)`,
		orphanClaim, b.project, reqUnkOrphan, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	setStoreRequestProtocol(t, b.Store, reqUnkOrphan, "review_flow_v99")

	// 4. Supported-protocol sibling requests in the same project:
	//    one in setup, one in running (via MaxConcurrent: 2), and one ready idle behind them.
	reqSupSetup := b.createReviewFlow()
	supSetup := mustClaimSetupAttempt(t, b, reqSupSetup, "")

	reqSupRun := b.createReviewFlow()
	supRunWork, err := b.ClaimProjectWork(ctx, b.project, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || supRunWork == nil || supRunWork.Assignment == nil || supRunWork.Assignment.RequestID != reqSupRun {
		t.Fatalf("claim reqSupRun: %+v err=%v", supRunWork, err)
	}
	supRun := supRunWork.Assignment
	if err := b.StartACPPrompt(ctx, supRun, "sess-sup-run", "pk-sup"); err != nil {
		t.Fatal(err)
	}

	reqSupReady := b.createReviewFlow()

	if err := b.RecoverACP(ctx); err != nil {
		t.Fatal(err)
	}

	// Unknown-protocol assignments and turns remain completely untouched with zero work_blocked events.
	assertAssignmentPhaseClaimAndRetries(t, b.Store, reqUnkSetup, domain.Coordinator, "setup", unkSetup.Claim, 0)
	assertOpenACPTurnStatus(t, b.Store, unkSetup.Claim, "open")
	assertAssignmentPhaseClaimAndRetries(t, b.Store, reqUnkRun, domain.Coordinator, "running", unkRun.Claim, 0)
	assertOpenACPTurnStatus(t, b.Store, unkRun.Claim, "open")
	assertOpenACPTurnStatus(t, b.Store, orphanClaim, "open")
	assertNoBlockEventsOrNotices(t, b.Store, reqUnkSetup, reqUnkRun, reqUnkOrphan)

	// Direct FinishACPWithObservation on an unknown-protocol running assignment also fails closed.
	err = b.FinishACPWithObservation(ctx, unkRun, unknownACP, ACPTurnFinish{IsRecovery: true})
	assertStoreErrCode(t, err, "conflict")
	assertAssignmentPhaseClaimAndRetries(t, b.Store, reqUnkRun, domain.Coordinator, "running", unkRun.Claim, 0)
	assertOpenACPTurnStatus(t, b.Store, unkRun.Claim, "open")

	// Supported-protocol siblings recover normally.
	assertAssignmentPhaseClaimAndRetries(t, b.Store, reqSupSetup, domain.Coordinator, "idle", "", 1)
	assertOpenACPTurnStatus(t, b.Store, supSetup.Claim, "closed")
	assertBlockedWithTurnOutcome(t, b, reqSupRun, domain.Coordinator, "interrupted", "daemon_restart")
	assertOpenACPTurnStatus(t, b.Store, supRun.Claim, "closed")
	if n := countWorkBlockedEvents(t, b.Store, reqSupRun); n != 1 {
		t.Fatalf("supported-protocol running request must emit 1 work_blocked event, got %d", n)
	}

	// Scheduler isolation: untouched unknown-protocol setup/running rows must
	// not occupy the single project slot or starve ready supported siblings.
	assertSupportedSiblingClaimable(t, b, reqSupReady)
}

func TestHandoffRecoveryRecoverACPNeverSynthesizesFactMessage(t *testing.T) {
	t.Run("running_turn_recovered_twice", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		handoffNoErr(t, f.s.RecoverACP(t.Context()))
		handoffNoErr(t, f.s.RecoverACP(t.Context()))
		assertHandoffFactAbsent(t, f)
		assertHandoffFactAssignmentBlocked(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "interrupted" || turn.FailureKind == nil || *turn.FailureKind != "daemon_restart" || !turn.Blocked || turn.HandedOff != 0 {
			t.Fatalf("turn after RecoverACP = %+v, want interrupted/daemon_restart blocked", turn)
		}
		if n := countWorkBlockedEvents(t, f.s, f.requestID); n != 1 {
			t.Fatalf("work_blocked events after repeated RecoverACP = %d, want 1", n)
		}
		if notices := arteldBlockNotices(t, f.s, f.requestID); len(notices) != 1 {
			t.Fatalf("block notices after repeated RecoverACP = %+v, want 1", notices)
		}
	})
	t.Run("setup_turn_recovered_twice", func(t *testing.T) {
		f := newHandoffFactBase(t)
		claim, err := f.s.ClaimACP(t.Context(), f.projectID)
		handoffNoErr(t, err)
		if claim == nil || claim.RequestID != f.requestID || claim.Participant != f.cardID {
			t.Fatalf("claim setup = %+v", claim)
		}
		f.claim = claim
		handoffNoErr(t, f.s.RecoverACP(t.Context()))
		handoffNoErr(t, f.s.RecoverACP(t.Context()))
		assertHandoffFactAbsent(t, f)
		var phase, claimID string
		var retries int
		handoffNoErr(t, f.s.db.QueryRowContext(t.Context(),
			"SELECT phase,claim,setup_retry_count FROM acp_assignments WHERE request_id=? AND participant=?",
			f.requestID, f.cardID).Scan(&phase, &claimID, &retries))
		if phase != "idle" || claimID != "" || retries != 1 {
			t.Fatalf("setup assignment after RecoverACP = phase=%q claim=%q retries=%d, want idle/''/1", phase, claimID, retries)
		}
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "interrupted" || turn.FailureKind == nil || *turn.FailureKind != "daemon_restart" || turn.Blocked {
			t.Fatalf("setup turn after RecoverACP = %+v, want interrupted/daemon_restart unblocked", turn)
		}
		handoffExpectCount(t, f.s, 2, "SELECT count(*) FROM acp_turns WHERE request_id=?", f.requestID)
	})
}
