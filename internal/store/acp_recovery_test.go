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
	b.act(req, domain.Coordinator, cardID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified after manual resume"})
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
	b.act(req, domain.Coordinator, cardID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified after lost prompt response"})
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
//   - queued operations remain queued and claimable;
//   - setup operations finish as failed without automatic re-claim;
//   - running operations without a committed version finish as unknown without
//     automatic re-claim, freeing the slot for independent work while blocking
//     blind re-enqueue on the same version;
//   - running operations with a committed research_turn_id version reconcile as
//     succeeded (proposed) with produced_version preserved.
func TestRecoverACPBackgroundOperationsSetupRunningAndQueued(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sha := strings.Repeat("f", 40)
	opt4 := ProjectWorkClaimOptions{MaxConcurrent: 4, IncludeResearch: true}

	// 1. Setup attempt interrupted before prompt.
	gSetup, _ := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, gSetup, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimedSetup := mustClaimResearchWork(t, b.s, b.projectID, opt4, gSetup)

	// 2. Running attempt with NO committed proposal version -> unknown.
	gUnknown, _ := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, gUnknown, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimedUnknown := mustClaimResearchWork(t, b.s, b.projectID, opt4, gUnknown)
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='running' WHERE id=?", claimedUnknown.AttemptID); err != nil {
		t.Fatal(err)
	}

	// 3. Running attempt WITH already-committed proposal version (research_turn_id match) -> proposed.
	gProposed, propIn := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, gProposed, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	claimedProposed := mustClaimResearchWork(t, b.s, b.projectID, opt4, gProposed)
	if err := b.s.StartEpicResearchPrompt(t.Context(), claimedProposed); err != nil {
		t.Fatal(err)
	}
	turn := EpicResearchTurn{
		Binding:   claimedProposed.Binding,
		ProjectID: b.projectID, GoalID: gProposed, TurnID: claimedProposed.AttemptID, BaseSHA: sha,
		ExpectedVersion: 0, Claim: claimedProposed.Claim, DecisionID: claimedProposed.DecisionID,
	}
	if _, err := b.s.AcceptEpicResearch(t.Context(), turn, researchFixture{checked: turn, proposal: propIn}); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash fixture where the version row exists with research_turn_id
	// while background_operations/attempt remained running prior to recovery.
	if _, err := b.s.db.ExecContext(t.Context(),
		"UPDATE background_operations SET state='running', claim=?, finished_at=NULL WHERE id=?",
		claimedProposed.Claim, claimedProposed.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(t.Context(),
		"UPDATE epic_research_attempts SET produced_version=NULL, active=1 WHERE operation_id=?",
		claimedProposed.AttemptID); err != nil {
		t.Fatal(err)
	}

	// 4. Queued attempt must stay queued across RecoverACP.
	gQueued, _ := newEpicBrief(t, b)
	_, attQueued := mustEnqueueEpicResearch(t, b.s, gQueued, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))

	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}

	assertResearchState := func(goalID string, wantState domain.EpicResearchState, wantReason string, wantProduced int64) {
		t.Helper()
		v, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalID)
		if err != nil || v.Research == nil {
			t.Fatalf("ReadEpicGoal(%s): %+v err=%v", goalID, v, err)
		}
		if v.Research.State != wantState || v.Research.ReasonCode != wantReason || v.Research.ProducedVersion != wantProduced {
			t.Fatalf("goal %s research=%+v want state=%s reason=%q produced=%d", goalID, v.Research, wantState, wantReason, wantProduced)
		}
	}
	assertResearchState(gSetup, domain.EpicResearchFailed, "daemon_restart_before_prompt", 0)
	assertResearchState(gUnknown, domain.EpicResearchUnknown, "daemon_restart_outcome_unknown", 0)
	assertResearchState(gProposed, domain.EpicResearchProposed, "", 1)
	assertResearchState(gQueued, domain.EpicResearchQueued, "", 0)

	// Interrupted setup/unknown must not be re-claimed; queued attempt and independent request can claim freed slots.
	claimedAfter := mustClaimResearchWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, gQueued)
	if claimedAfter.AttemptID != attQueued.AttemptID {
		t.Fatalf("unexpected claimed attempt after recovery: %+v", claimedAfter)
	}
	indepReq := createStoreRequest(t, b.s, b.projectID, "Independent work after research recovery")
	mustClaimACPWork(t, b.s, b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true}, indepReq, domain.Coordinator)

	// Blind re-enqueue on unknown version 0 stays blocked; setup failure permits explicit re-enqueue with a new key.
	_, err := b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, gUnknown, uuid.NewV4().String(), sampleResearchInput(b.projectID, "/test-review", sha, 0))
	assertStoreErrCode(t, err, "conflict")
	_, retrySetup := mustEnqueueEpicResearch(t, b.s, gSetup, "", sampleResearchInput(b.projectID, "/test-review", sha, 0))
	if retrySetup.AttemptID == claimedSetup.AttemptID {
		t.Fatal("explicit retry reused prior setup attempt ID")
	}
}
