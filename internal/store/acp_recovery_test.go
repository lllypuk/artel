package store

import (
	"database/sql"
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
