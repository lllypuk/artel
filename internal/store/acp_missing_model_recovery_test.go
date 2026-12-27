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

func failMissingModelSetup(t *testing.T, b workBoard, a *ACPAssignment, profileKey string) {
	t.Helper()
	if err := b.FinishACPWithObservation(t.Context(), a, "ACP configOptions omitted model selection option", ACPTurnFinish{
		ProfileKey:              profileKey,
		FailureKind:             "config",
		SetupMissingModelOption: true,
	}); err != nil {
		t.Fatal(err)
	}
}

func seedContinuationAssignment(t *testing.T, b workBoard, profileKey, sessionID string) (string, string) {
	t.Helper()
	req := b.create()
	coord := mustClaimSetupAttempt(t, b, req, "")
	if err := b.StartACPPrompt(t.Context(), coord, "coord-sess-1", "coord-profile"); err != nil {
		t.Fatal(err)
	}
	b.act(req, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "continuation card"})
	b.end(coord)

	dev1 := mustClaimSetupAttempt(t, b, req, "")
	if dev1.Participant != cardID {
		t.Fatalf("expected developer claim %s, got %+v", cardID, dev1)
	}
	if err := b.StartACPPrompt(t.Context(), dev1, sessionID, profileKey); err != nil {
		t.Fatal(err)
	}
	b.act(req, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(req, cardID, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "question before continuation"})
	b.end(dev1)

	coord2 := mustClaimSetupAttempt(t, b, req, "")
	if err := b.StartACPPrompt(t.Context(), coord2, "coord-sess-1", "coord-profile"); err != nil {
		t.Fatal(err)
	}
	b.act(req, domain.Coordinator, "", "message", RequestInput{Recipient: cardID, Text: "proceed"})
	b.end(coord2)
	return req, cardID
}

func TestACPSetupMissingModelOptionFirstRunAndChangedProfileNeverRetry(t *testing.T) {
	t.Run("first_run_blocks_immediately", func(t *testing.T) {
		b := board(t)
		req := b.create()
		a := mustClaimSetupAttempt(t, b, req, "")
		failMissingModelSetup(t, b, a, "profile-v1")
		b.idle()
		if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
			t.Fatalf("expected 1 work_blocked on first run, got %d", n)
		}
		notices := arteldBlockNotices(t, b.Store, req)
		if len(notices) != 1 || !strings.Contains(notices[0].Text, "ACP configOptions omitted model selection option") ||
			strings.Contains(notices[0].Text, "fresh-session retry") {
			t.Fatalf("unexpected first-run block notice: %v", notices)
		}
		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: req})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Reliability.AutomaticSetupRetries != 0 || rep.Reliability.BlockedTurns != 1 || rep.Reliability.ByFailureKind["config"] != 1 {
			t.Fatalf("unexpected first-run reliability: %+v", rep.Reliability)
		}
	})

	t.Run("changed_profile_blocks_immediately", func(t *testing.T) {
		b := board(t)
		req, cardID := seedContinuationAssignment(t, b, "profile-v1", "dev-sess-1")
		dev2 := mustClaimSetupAttempt(t, b, req, "")
		if dev2.Participant != cardID || dev2.ProfileKey != "profile-v1" || dev2.Session != "dev-sess-1" {
			t.Fatalf("unexpected continuation claim: %+v", dev2)
		}
		failMissingModelSetup(t, b, dev2, "profile-v2")
		b.idle()
		if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
			t.Fatalf("expected 1 work_blocked on changed profile, got %d", n)
		}
		notices := arteldBlockNotices(t, b.Store, req)
		if len(notices) != 1 || strings.Contains(notices[0].Text, "fresh-session retry") {
			t.Fatalf("changed profile must block directly without retry wording: %v", notices)
		}
	})
}

func assertMissingModelTurnDiagnostics(t *testing.T, s *Store, retryClaim, blockedClaim string) {
	t.Helper()
	t1, err := s.ACPTurn(t.Context(), retryClaim)
	if err != nil || t1.Phase != "setup" || t1.FailureKind == nil || *t1.FailureKind != "config" ||
		t1.RecoveryMode == nil || *t1.RecoveryMode != ACPRecoveryModeSetupMissingModelRetry || t1.Blocked {
		t.Fatalf("unexpected attempt 1 turn record: %+v %v", t1, err)
	}
	t2, err := s.ACPTurn(t.Context(), blockedClaim)
	if err != nil || t2.Phase != "setup" || t2.FailureKind == nil || *t2.FailureKind != "config" ||
		t2.RecoveryMode != nil || !t2.Blocked {
		t.Fatalf("unexpected attempt 2 turn record: %+v %v", t2, err)
	}
}

func assertOwnerUnblockResetsMissingModelCounterAndRunningNeverRetries(t *testing.T, b workBoard, reqA, cardID, prevClaim string, now *time.Time) {
	t.Helper()
	*now = now.Add(1 * time.Second)
	b.act(reqA, domain.RequestOwner, "", "message", RequestInput{Recipient: cardID, Text: "connectivity restored, continue"})
	a3 := mustClaimSetupAttempt(t, b, reqA, prevClaim)
	if a3.Session != "" || a3.ProfileKey != "dev-profile-k" || a3.SetupMissingModelRetries != 0 {
		t.Fatalf("unexpected claim after owner unblock: %+v", a3)
	}
	failMissingModelSetup(t, b, a3, "dev-profile-k")
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 1 {
		t.Fatalf("owner unblock should reset missing-model retry counter, got %d blocks", n)
	}
	*now = now.Add(DefaultACPSetupRetryDelay)
	a4 := mustClaimSetupAttempt(t, b, reqA, a3.Claim)
	if err := b.StartACPPrompt(t.Context(), a4, "dev-sess-new", "dev-profile-k"); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishACPWithObservation(t.Context(), a4, "unexpected post-prompt failure", ACPTurnFinish{
		ProfileKey:              "dev-profile-k",
		FailureKind:             "config",
		SetupMissingModelOption: true,
	}); err != nil {
		t.Fatal(err)
	}
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 2 {
		t.Fatalf("post-prompt failure must block immediately without retry, blocks=%d", n)
	}
}

func TestACPSetupMissingModelOptionFreshSessionRetryRepeatRestartAndUnblock(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })

	reqA, cardID := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-old")
	verifier := testTokenVerifier("missing-model")
	binding := mustCreateBlockBinding(t, b.Store, reqA, "missing-model-agent", verifier)

	// Continuation attempt 1: missing model option -> schedules 1 fresh-session retry (session cleared), no block.
	a1 := mustClaimSetupAttempt(t, b, reqA, "")
	if a1.Participant != cardID || a1.Session != "dev-sess-old" || a1.ProfileKey != "dev-profile-k" {
		t.Fatalf("unexpected attempt 1 claim: %+v", a1)
	}
	failMissingModelSetup(t, b, a1, "dev-profile-k")
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 0 || len(arteldBlockNotices(t, b.Store, reqA)) != 0 {
		t.Fatalf("first missing-model retry must not block: events=%d notices=%v", n, arteldBlockNotices(t, b.Store, reqA))
	}
	if reactions := mustListScopedReactions(t, b.Store, binding.ID, verifier, BlockReactionQuery{}); len(reactions) != 0 {
		t.Fatalf("unexpected block reactions during backoff: %d", len(reactions))
	}

	// Slot is released immediately for a peer request during backoff.
	reqPeer := b.create()
	peerClaim := b.start(reqPeer, domain.Coordinator)
	b.act(reqPeer, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "peer ran during backoff"})
	b.end(peerClaim)

	// Daemon restart mid-backoff must preserve cleared session, retry budget, and retry_after deadline.
	now = now.Add(1 * time.Second)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()

	// Backoff expires -> attempt 2 gets fresh claim, empty Session (forces session/new), same ProfileKey, SetupMissingModelRetries=1.
	now = now.Add(1500 * time.Millisecond)
	a2 := mustClaimSetupAttempt(t, b, reqA, a1.Claim)
	if a2.Participant != cardID || a2.Session != "" || a2.ProfileKey != "dev-profile-k" || a2.SetupMissingModelRetries != 1 {
		t.Fatalf("expected cleared session, preserved profile_key, and SetupMissingModelRetries=1 on retry, got %+v", a2)
	}

	// Second missing model option on the retry must block immediately (limit=1 even though MaxRetries=2).
	failMissingModelSetup(t, b, a2, "dev-profile-k")
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 1 {
		t.Fatalf("expected 1 work_blocked after repeated missing model option, got %d", n)
	}
	notices := arteldBlockNotices(t, b.Store, reqA)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "persisted after fresh-session retry (1 retry after 2 attempts)") {
		t.Fatalf("unexpected repeated missing-model block notice: %v", notices)
	}
	reactions := mustListScopedReactions(t, b.Store, binding.ID, verifier, BlockReactionQuery{})
	if len(reactions) != 1 {
		t.Fatalf("expected 1 block reaction after repeated failure, got %d", len(reactions))
	}
	assertACPBlockContext(t, b.Store, binding, verifier, reactions[0].ID, domain.BlockCauseACPSetupFailed, true, "failed_start", "config")

	// Restart while blocked must preserve block and not reset retries.
	now = now.Add(10 * time.Second)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, reqA); n != 1 {
		t.Fatalf("restart duplicated block event: %d", n)
	}
	assertMissingModelTurnDiagnostics(t, b.Store, a1.Claim, a2.Claim)
	assertOwnerUnblockResetsMissingModelCounterAndRunningNeverRetries(t, b, reqA, cardID, a2.Claim, &now)
}

func assertTempFailTwiceExhaustsBeforeMissingModel(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	req, _ := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-1")

	a1 := mustClaimSetupAttempt(t, b, req, "")
	failTransientSetup(t, b, a1, "init")
	now = now.Add(DefaultACPSetupRetryDelay)

	a2 := mustClaimSetupAttempt(t, b, req, a1.Claim)
	failTransientSetup(t, b, a2, "session")
	now = now.Add(2 * DefaultACPSetupRetryDelay)

	a3 := mustClaimSetupAttempt(t, b, req, a2.Claim)
	failMissingModelSetup(t, b, a3, "dev-profile-k")
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
		t.Fatalf("expected immediate block at shared budget exhaustion, got %d", n)
	}
	notices := arteldBlockNotices(t, b.Store, req)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "automatic retry budget exhausted (2 retries after 3 attempts)") {
		t.Fatalf("unexpected shared budget exhaustion notice: %v", notices)
	}
}

func assertTempFailThenMissingModelRecovers(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 13, 10, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	req, cardID := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-1")

	a1 := mustClaimSetupAttempt(t, b, req, "")
	failTransientSetup(t, b, a1, "init")
	now = now.Add(DefaultACPSetupRetryDelay)

	a2 := mustClaimSetupAttempt(t, b, req, a1.Claim)
	if a2.Session != "dev-sess-1" {
		t.Fatalf("EX_TEMPFAIL must preserve session before missing model option, got %+v", a2)
	}
	failMissingModelSetup(t, b, a2, "dev-profile-k")
	if n := countWorkBlockedEvents(t, b.Store, req); n != 0 {
		t.Fatalf("expected retry 2 within shared budget, got %d blocks", n)
	}
	now = now.Add(3 * time.Second)
	b.idle()
	now = now.Add(1500 * time.Millisecond)

	a3 := mustClaimSetupAttempt(t, b, req, a2.Claim)
	if a3.Participant != cardID || a3.Session != "" {
		t.Fatalf("expected cleared session on attempt 3, got %+v", a3)
	}
	if err := b.StartACPPrompt(t.Context(), a3, "dev-sess-2", "dev-profile-k"); err != nil {
		t.Fatal(err)
	}
	b.act(req, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(a3)
	if n := countWorkBlockedEvents(t, b.Store, req); n != 0 {
		t.Fatalf("expected 0 blocks on recovery, got %d", n)
	}
}

func assertMissingModelThenTempFailPreservesClearedSession(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 13, 20, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	req, cardID := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-1")

	a1 := mustClaimSetupAttempt(t, b, req, "")
	failMissingModelSetup(t, b, a1, "dev-profile-k")
	now = now.Add(DefaultACPSetupRetryDelay)

	a2 := mustClaimSetupAttempt(t, b, req, a1.Claim)
	if a2.Session != "" {
		t.Fatalf("expected cleared session on attempt 2, got %+v", a2)
	}
	failTransientSetup(t, b, a2, "init")
	now = now.Add(2 * DefaultACPSetupRetryDelay)

	a3 := mustClaimSetupAttempt(t, b, req, a2.Claim)
	if a3.Participant != cardID || a3.Session != "" {
		t.Fatalf("expected cleared session preserved after EX_TEMPFAIL on attempt 3, got %+v", a3)
	}
	if err := b.StartACPPrompt(t.Context(), a3, "dev-sess-3", "dev-profile-k"); err != nil {
		t.Fatal(err)
	}
	b.act(req, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
	b.end(a3)
	if n := countWorkBlockedEvents(t, b.Store, req); n != 0 {
		t.Fatalf("expected 0 blocks on recovery, got %d", n)
	}
}

func assertMissingModelThenSetupRestartPreservesCounter(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 13, 30, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	req, _ := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-1")

	a1 := mustClaimSetupAttempt(t, b, req, "")
	failMissingModelSetup(t, b, a1, "dev-profile-k")
	now = now.Add(DefaultACPSetupRetryDelay)

	a2 := mustClaimSetupAttempt(t, b, req, a1.Claim)
	if a2.Session != "" {
		t.Fatalf("expected cleared session on attempt 2, got %+v", a2)
	}
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * DefaultACPSetupRetryDelay)

	a3 := mustClaimSetupAttempt(t, b, req, a2.Claim)
	if a3.Session != "" {
		t.Fatalf("expected cleared session preserved across setup restart, got %+v", a3)
	}
	failMissingModelSetup(t, b, a3, "dev-profile-k")
	b.idle()
	if n := countWorkBlockedEvents(t, b.Store, req); n != 1 {
		t.Fatalf("expected immediate block on attempt 3 after setup restart, got %d", n)
	}
	notices := arteldBlockNotices(t, b.Store, req)
	if len(notices) != 1 || !strings.Contains(notices[0].Text, "persisted after fresh-session retry (2 retries after 3 attempts)") {
		t.Fatalf("unexpected block notice after setup restart: %v", notices)
	}
}

func TestACPSetupMissingModelOptionSharedBudgetWithTempFailAndSetupRestart(t *testing.T) {
	t.Run("tempfail_twice_exhausts_shared_budget_before_missing_model", assertTempFailTwiceExhaustsBeforeMissingModel)
	t.Run("tempfail_then_missing_model_recovers_within_shared_budget", assertTempFailThenMissingModelRecovers)
	t.Run("missing_model_then_tempfail_preserves_cleared_session", assertMissingModelThenTempFailPreservesClearedSession)
	t.Run("missing_model_then_setup_restart_preserves_counter_and_session", assertMissingModelThenSetupRestartPreservesCounter)
}

func TestACPSetupMissingModelOptionDistinctDiagnosticsFromTempFailConfig(t *testing.T) {
	b := board(t)
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })

	// Request 1: EX_TEMPFAIL on set_config_option (failure_kind=config, session_reused=false).
	reqTemp := b.create()
	t1 := mustClaimSetupAttempt(t, b, reqTemp, "")
	if t1.SetupMissingModelRetries != 0 {
		t.Fatalf("expected SetupMissingModelRetries=0 on initial claim, got %+v", t1)
	}
	failTransientSetup(t, b, t1, "config")
	now = now.Add(DefaultACPSetupRetryDelay)
	t2 := mustClaimSetupAttempt(t, b, reqTemp, t1.Claim)
	if t2.SetupMissingModelRetries != 0 {
		t.Fatalf("standalone EX_TEMPFAIL must keep SetupMissingModelRetries=0, got %+v", t2)
	}
	reusedFalse := false
	if err := b.StartACPPromptWithMeta(t.Context(), t2, "coord-fresh-1", "coord-profile", ACPTurnStart{SessionReused: &reusedFalse}); err != nil {
		t.Fatal(err)
	}
	b.act(reqTemp, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "tempfail recovered"})
	b.end(t2)

	// Request 2: missing model option on continuation (failure_kind=config, session_reused=false).
	reqMiss, cardID := seedContinuationAssignment(t, b, "dev-profile-k", "dev-sess-1")
	m1 := mustClaimSetupAttempt(t, b, reqMiss, "")
	failMissingModelSetup(t, b, m1, "dev-profile-k")
	now = now.Add(DefaultACPSetupRetryDelay)
	m2 := mustClaimSetupAttempt(t, b, reqMiss, m1.Claim)
	if err := b.StartACPPromptWithMeta(t.Context(), m2, "dev-fresh-2", "dev-profile-k", ACPTurnStart{SessionReused: &reusedFalse}); err != nil {
		t.Fatal(err)
	}
	b.act(reqMiss, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("c", 40)})
	b.end(m2)

	repTemp, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqTemp, Period: MetricsPeriod{AsOf: now.Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	repMiss, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqMiss, Period: MetricsPeriod{AsOf: now.Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if repTemp.Reliability.ByFailureKind["config"] != 1 ||
		repTemp.Reliability.ByRecoveryMode[ACPRecoveryModeSetupRetry] != 1 ||
		repTemp.Reliability.ByRecoveryMode[ACPRecoveryModeSetupMissingModelRetry] != 0 ||
		repTemp.Reliability.AutomaticSetupRetries != 1 || repTemp.Reliability.FollowUpAfterSetupRetry != 1 {
		t.Fatalf("unexpected EX_TEMPFAIL config reliability: %+v", repTemp.Reliability)
	}
	if repMiss.Reliability.ByFailureKind["config"] != 1 ||
		repMiss.Reliability.ByRecoveryMode[ACPRecoveryModeSetupMissingModelRetry] != 1 ||
		repMiss.Reliability.ByRecoveryMode[ACPRecoveryModeSetupRetry] != 0 ||
		repMiss.Reliability.AutomaticSetupRetries != 1 || repMiss.Reliability.FollowUpAfterSetupRetry != 1 {
		t.Fatalf("unexpected missing-model-option reliability: %+v", repMiss.Reliability)
	}
}

func TestV21ToV22ACPModelOptionRecoveryMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v21.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	b := workBoard{t, s, ""}
	now := time.Date(2026, 12, 16, 14, 30, 0, 0, time.UTC)
	b.SetACPClock(func() time.Time { return now })
	p, _ := seed(t, s)
	b.project = p.ID
	req := b.create()
	c1 := mustClaimSetupAttempt(t, b, req, "")
	failTransientSetup(t, b, c1, "init")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE acp_assignments DROP COLUMN setup_missing_model_retries",
		"ALTER TABLE acp_turns ADD COLUMN recovery_mode_v21 TEXT CHECK(recovery_mode_v21 IS NULL OR recovery_mode_v21 IN ('automatic_setup_retry','automatic_restart_requeue','owner_unblock'))",
		"UPDATE acp_turns SET recovery_mode_v21 = recovery_mode",
		"ALTER TABLE acp_turns DROP COLUMN recovery_mode",
		"ALTER TABLE acp_turns RENAME COLUMN recovery_mode_v21 TO recovery_mode",
		"DROP TABLE legacy_request_epic_keys",
		"PRAGMA user_version=21",
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			_ = db.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	var count int
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT setup_missing_model_retries FROM acp_assignments WHERE request_id=? AND participant='coordinator'", req).Scan(&count); err != nil || count != 0 {
		t.Fatalf("unexpected migrated setup_missing_model_retries=%d err=%v", count, err)
	}
	assertTurnRecoveryMode(t, upgraded, c1.Claim, ACPRecoveryModeSetupRetry)
	if _, err := upgraded.db.ExecContext(t.Context(), "UPDATE acp_turns SET recovery_mode=? WHERE claim_id=?", ACPRecoveryModeSetupMissingModelRetry, c1.Claim); err != nil {
		t.Fatalf("v22 must accept %s: %v", ACPRecoveryModeSetupMissingModelRetry, err)
	}
	if _, err := upgraded.db.ExecContext(t.Context(), "UPDATE acp_turns SET recovery_mode='invalid_mode' WHERE claim_id=?", c1.Claim); err == nil {
		t.Fatal("v22 CHECK constraint unexpectedly accepted invalid recovery_mode")
	}
	if _, err := uuid.Parse(req); err != nil {
		t.Fatal(err)
	}
}
