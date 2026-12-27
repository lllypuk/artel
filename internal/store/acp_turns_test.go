package store

import (
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func strPtr(v string) *string { return &v }
func intPtr(v int64) *int64   { return &v }
func boolPtr(v bool) *bool    { return &v }

func assertTurnStr(t *testing.T, label string, got *string, want string, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %q", label, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s: want %q, got %v", label, want, got)
	}
}

func assertTurnInt(t *testing.T, label string, got *int64, want int64, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %d", label, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s: want %d, got %v", label, want, got)
	}
}

func assertTurnCost(t *testing.T, label string, got *ACPTurnCost, amount float64, currency string, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil cost, got %+v", label, got)
		}
		return
	}
	if got == nil || got.Currency != currency || math.IsNaN(got.Amount) || math.IsInf(got.Amount, 0) {
		t.Fatalf("%s: want finite %g %s, got %+v", label, amount, currency, got)
	}
	tol := max(1e-30, math.Abs(amount)*1e-9)
	if amount == 0 {
		tol = 0
	}
	if math.Abs(got.Amount-amount) > tol {
		t.Fatalf("%s: want %g %s, got %+v", label, amount, currency, got)
	}
}

func TestACPTurnsRoleAttributionAndConstraints(t *testing.T) {
	b := board(t)
	r := b.create()
	ca, err := b.ClaimACPWithProfile(t.Context(), b.project, func(string, string) ACPTurnProfile {
		return ACPTurnProfile{Key: "coord-key", Model: strPtr("gpt-6.2-astra"), LevelID: strPtr("reasoning_effort"), LevelValue: strPtr("high")}
	})
	if err != nil || ca == nil {
		t.Fatal(ca, err)
	}
	if err = b.StartACPPromptWithMeta(t.Context(), ca, "coord-sess", "coord-key", ACPTurnStart{
		Adapter: strPtr("codex"), AdapterVersion: strPtr("2.13.0"), SessionReused: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	b.act(r, "coordinator", "", "start", RequestInput{})
	cardID := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Single target card"})
	// Even though the coordinator touched only one card, coordinator effort stays request-scoped.
	if err = b.FinishACPWithObservation(t.Context(), ca, "", ACPTurnFinish{StopReason: strPtr("end_turn"), PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
	coordTurn, err := b.ACPTurn(t.Context(), ca.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if coordTurn.Role != domain.Coordinator || coordTurn.Status != "closed" {
		t.Fatalf("unexpected coordinator turn: %+v", coordTurn)
	}
	assertTurnStr(t, "coord.CardID", coordTurn.CardID, "", false)
	assertTurnStr(t, "coord.Outcome", coordTurn.Outcome, "completed", true)
	assertTurnStr(t, "coord.Adapter", coordTurn.Adapter, "codex", true)
	assertTurnStr(t, "coord.Model", coordTurn.ConfiguredModel, "gpt-6.2-astra", true)

	dev, err := b.ClaimACPWithProfile(t.Context(), b.project, func(string, string) ACPTurnProfile {
		return ACPTurnProfile{Key: "dev-key", Model: strPtr("gemini-pro-orchestrator-neon")}
	})
	if err != nil || dev == nil {
		t.Fatal(dev, err)
	}
	if err = b.StartACPPromptWithMeta(t.Context(), dev, "dev-sess", "dev-key", ACPTurnStart{
		Adapter: strPtr("agy"), AdapterVersion: strPtr("1.5.28"), SessionReused: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	b.act(r, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(dev)

	devTurn, err := b.ACPTurn(t.Context(), dev.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if devTurn.Role != "developer" {
		t.Fatalf("unexpected developer role: %+v", devTurn)
	}
	assertTurnStr(t, "dev.CardID", devTurn.CardID, cardID, true)

	for _, bad := range []string{
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at) VALUES('bad1','` + b.project + `','` + r + `','coordinator','coordinator','` + cardID + `','open','setup','2026-12-12T00:00:00Z')`,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,outcome) VALUES('bad2','` + b.project + `','` + r + `','coordinator','coordinator',NULL,'open','setup','2026-12-12T00:00:00Z','completed')`,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,ended_at,outcome,usage_cost_amount) VALUES('bad3','` + b.project + `','` + r + `','coordinator','coordinator',NULL,'closed','setup','2026-12-12T00:00:00Z','2026-12-12T00:00:01Z','completed',1.0)`,
	} {
		if _, err := b.db.ExecContext(t.Context(), bad); err == nil {
			t.Fatalf("expected CHECK failure for %s", bad)
		}
	}
}

func reopenStore(t *testing.T, s *Store, path string) *Store {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return reopened
}

func requireSingleOpenTurn(t *testing.T, s *Store, requestID, wantPhase string) ACPTurn {
	t.Helper()
	turns, err := s.ListACPTurns(t.Context(), ACPTurnFilter{RequestID: requestID, Status: "open"})
	if err != nil || len(turns) != 1 || turns[0].Phase != wantPhase || turns[0].Outcome != nil || turns[0].EndedAt != nil {
		t.Fatalf("expected 1 open %s turn, got %+v %v", wantPhase, turns, err)
	}
	return turns[0]
}

func TestACPTurnsOpenLifecycleReopenAndReleased(t *testing.T) {
	path := filepath.Join(t.TempDir(), "turns.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	b := workBoard{t, s, p.ID}
	r := b.create()

	a, err := b.ClaimACPWithProfile(t.Context(), b.project, func(string, string) ACPTurnProfile {
		return ACPTurnProfile{Key: "k1", Model: strPtr("provider/model-1")}
	})
	if err != nil || a == nil {
		t.Fatal(a, err)
	}
	s = reopenStore(t, s, path)
	b.Store = s
	requireSingleOpenTurn(t, s, r, "setup")

	if err = s.StartACPPromptWithMeta(t.Context(), a, "sess-1", "k1", ACPTurnStart{
		Adapter: strPtr("pi"), AdapterVersion: strPtr("0.1.9"), SessionReused: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	s = reopenStore(t, s, path)
	t.Cleanup(func() { _ = s.Close() })
	b.Store = s

	running := requireSingleOpenTurn(t, s, r, "running")
	if running.PromptStartedAt == nil || running.SetupMS == nil {
		t.Fatalf("missing running turn timing: %+v", running)
	}
	b.act(r, "coordinator", "", "start", RequestInput{})
	cardID := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Cancel before start"})
	b.end(a)

	a2, err := s.ClaimACP(t.Context(), b.project)
	if err != nil || a2 == nil || a2.Participant != cardID {
		t.Fatalf("want card claim, got %+v %v", a2, err)
	}
	if _, err := s.db.ExecContext(t.Context(), `UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, cardID); err != nil {
		t.Fatal(err)
	}
	startMeta := ACPTurnStart{
		Adapter: strPtr("agy"), AdapterVersion: strPtr("1.5.28"), SessionReused: boolPtr(true),
	}
	if err = s.StartACPPromptWithMeta(t.Context(), a2, "sess-2", "k-fallback", startMeta); err != ErrACPNoLongerReady {
		t.Fatalf("expected ErrACPNoLongerReady, got %v", err)
	}
	// Setup claim must stay held until the caller finishes reaping and calls ReleaseACPSetup.
	held, err := s.ACPTurn(t.Context(), a2.Claim)
	if err != nil || held.Status != "open" || held.Phase != "setup" {
		t.Fatalf("expected setup turn to stay open before ReleaseACPSetup, got %+v err=%v", held, err)
	}
	if err = s.ReleaseACPSetup(t.Context(), a2, "k-fallback", startMeta); err != nil {
		t.Fatal(err)
	}
	// Calling ReleaseACPSetup again is a no-op.
	if err = s.ReleaseACPSetup(t.Context(), a2, "k-fallback", startMeta); err != nil {
		t.Fatal(err)
	}
	released, err := s.ACPTurn(t.Context(), a2.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertReleasedSetupTurn(t, released, "k-fallback", "agy", "1.5.28", true)

	assertArchivedProjectSetupRelease(t, b)
}

func TestV31ToV32ACPActivityMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v31.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	b := workBoard{t, s, p.ID}
	r := b.create()
	a := b.start(r, domain.Coordinator)
	if _, err := s.db.ExecContext(t.Context(), `
		DROP TABLE IF EXISTS project_acp_bindings;
		DROP TABLE IF EXISTS legacy_request_epic_keys;
		ALTER TABLE acp_turns DROP COLUMN activity_kind;
		ALTER TABLE acp_turns DROP COLUMN activity_status;
		ALTER TABLE acp_turns DROP COLUMN activity_observed_at;
		PRAGMA user_version=31;`); err != nil {
		t.Fatal(err)
	}
	s = reopenStore(t, s, path)
	var version int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version=%d, error %v", version, err)
	}
	assertStoredActivity(t, s, a.Claim, domain.ACPActivity{}, time.Time{})
	now := time.Now().UTC()
	fact := domain.ACPActivity{Kind: "read", Status: "in_progress"}
	assertActivityRequiresCurrentAssignment(t, s, a, fact, now)
	if ok, err := s.RecordACPActivity(t.Context(), a, fact, now); err != nil || !ok {
		t.Fatalf("record activity: %v %v", ok, err)
	}
	s = reopenStore(t, s, path)
	defer func() { _ = s.Close() }()
	assertStoredActivity(t, s, a.Claim, fact, now)
	if err := s.FinishACP(t.Context(), a, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.RecordACPActivity(t.Context(), a, fact, now.Add(time.Second)); err != nil || ok {
		t.Fatalf("closed claim updated: %v %v", ok, err)
	}
	assertStoredActivity(t, s, a.Claim, fact, now)
}

func assertActivityRequiresCurrentAssignment(t *testing.T, s *Store, a *ACPAssignment, fact domain.ACPActivity, at time.Time) {
	t.Helper()
	query := "UPDATE acp_assignments SET claim=? WHERE request_id=? AND participant=?"
	if _, err := s.db.ExecContext(t.Context(), query, uuid.NewV4().String(), a.RequestID, a.Participant); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.RecordACPActivity(t.Context(), a, fact, at); err != nil || ok {
		t.Fatalf("open but superseded attempt updated: %v %v", ok, err)
	}
	if _, err := s.db.ExecContext(t.Context(), query, a.Claim, a.RequestID, a.Participant); err != nil {
		t.Fatal(err)
	}
}

func assertStoredActivity(t *testing.T, s *Store, claimID string, want domain.ACPActivity, at time.Time) {
	t.Helper()
	var got domain.ACPActivity
	var observedAt string
	err := s.db.QueryRowContext(t.Context(), `
		SELECT coalesce(activity_kind,''), coalesce(activity_status,''), coalesce(activity_observed_at,'')
		FROM acp_turns WHERE claim_id=?`, claimID).Scan(&got.Kind, &got.Status, &observedAt)
	wantAt := ""
	if !at.IsZero() {
		wantAt = at.Format(time.RFC3339Nano)
	}
	if err != nil || got != want || observedAt != wantAt {
		t.Fatalf("stored activity %+v at %q, want %+v at %q, error %v", got, observedAt, want, wantAt, err)
	}
}

func assertReleasedSetupTurn(t *testing.T, turn ACPTurn, wantProfile, wantAdapter, wantVer string, wantReused bool) {
	t.Helper()
	if turn.Status != "closed" || turn.Phase != "setup" || turn.PromptStartedAt != nil ||
		turn.PromptMS != nil || turn.SetupMS == nil || turn.DurationMS == nil || turn.Blocked {
		t.Fatalf("unexpected released setup turn: %+v", turn)
	}
	assertTurnStr(t, "released.Outcome", turn.Outcome, "released", true)
	assertTurnStr(t, "released.FailureKind", turn.FailureKind, "no_longer_ready", true)
	assertTurnStr(t, "released.Adapter", turn.Adapter, wantAdapter, true)
	assertTurnStr(t, "released.AdapterVersion", turn.AdapterVersion, wantVer, true)
	assertTurnStr(t, "released.ProfileKey", turn.ProfileKey, wantProfile, true)
	if turn.SessionReused == nil || *turn.SessionReused != wantReused {
		t.Fatalf("expected released.SessionReused=%v, got %v", wantReused, turn.SessionReused)
	}
}

func TestArchivedDuringCheckoutReleasesFailedSetup(t *testing.T) {
	b := board(t)
	r := b.create()
	claim, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || claim == nil {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	b.sql("UPDATE projects SET archived=1 WHERE id=?", b.project)
	if err = b.FinishACP(t.Context(), claim, "project is archived"); err != nil {
		t.Fatal(err)
	}
	turn, err := b.ACPTurn(t.Context(), claim.Claim)
	if err != nil || turn.Blocked {
		t.Fatalf("archived setup: %+v %v", turn, err)
	}
	assertTurnStr(t, "outcome", turn.Outcome, "released", true)
	assertTurnStr(t, "failure", turn.FailureKind, "no_longer_ready", true)
	b.sql("UPDATE projects SET archived=0 WHERE id=?", b.project)
	b.end(b.start(r, domain.Coordinator))
}

func assertArchivedProjectSetupRelease(t *testing.T, b workBoard) {
	t.Helper()
	rArch := b.create()
	claim, err := b.ClaimACPWithProfile(t.Context(), b.project, func(string, string) ACPTurnProfile {
		return ACPTurnProfile{
			Key:        "claim-prof-key",
			Model:      strPtr("gpt-6.2-astra"),
			LevelID:    strPtr("reasoning_effort"),
			LevelValue: strPtr("high"),
		}
	})
	if err != nil || claim == nil || claim.RequestID != rArch {
		t.Fatalf("want archived-release claim on %s, got %+v %v", rArch, claim, err)
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE projects SET archived=1 WHERE id=?`, b.project); err != nil {
		t.Fatal(err)
	}
	archMeta := ACPTurnStart{
		Adapter:        strPtr("codex"),
		AdapterVersion: strPtr("2.13.0"),
		SessionReused:  boolPtr(false),
	}
	if err := b.StartACPPromptWithMeta(t.Context(), claim, "sess-arch", "fallback-ignored", archMeta); err != ErrACPNoLongerReady {
		t.Fatalf("expected ErrACPNoLongerReady, got %v", err)
	}
	if err := b.ReleaseACPSetup(t.Context(), claim, "fallback-ignored", archMeta); err != nil {
		t.Fatal(err)
	}
	turn, err := b.ACPTurn(t.Context(), claim.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertReleasedSetupTurn(t, turn, "claim-prof-key", "codex", "2.13.0", false)
	assertTurnStr(t, "arch.Model", turn.ConfiguredModel, "gpt-6.2-astra", true)
	assertTurnStr(t, "arch.LevelID", turn.ConfiguredLevelID, "reasoning_effort", true)
	assertTurnStr(t, "arch.LevelValue", turn.ConfiguredLevelValue, "high", true)
	assertArchivedReleaseAgentMetrics(t, b, rArch)
}

func assertArchivedReleaseAgentMetrics(t *testing.T, b workBoard, rArch string) {
	t.Helper()
	codexRep, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{
		RequestID:  rArch,
		Adapter:    "codex",
		ProfileKey: "claim-prof-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(codexRep.Groups) != 1 || codexRep.Totals.Reliability.TotalTurns != 1 || codexRep.Totals.Reliability.ReleasedTurns != 1 ||
		codexRep.Totals.Reliability.ByFailureKind["no_longer_ready"] != 1 ||
		codexRep.Totals.Effort.SetupKnownTurns != 1 || codexRep.Totals.Effort.PromptKnownTurns != 0 || codexRep.Totals.Effort.PromptUnknownTurns != 0 {
		t.Fatalf("unexpected codex agent metrics for released setup turn: %+v", codexRep)
	}
	g := codexRep.Groups[0].Key
	assertTurnStr(t, "group.Adapter", g.Adapter, "codex", true)
	assertTurnStr(t, "group.ProfileKey", g.ProfileKey, "claim-prof-key", true)
	assertTurnStr(t, "group.Model", g.ConfiguredModel, "gpt-6.2-astra", true)

	unkRep, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{
		RequestID: rArch,
		Adapter:   "unknown",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(unkRep.Groups) != 0 || unkRep.Totals.Reliability.TotalTurns != 0 {
		t.Fatalf("expected zero unknown-adapter turns after setup release, got %+v", unkRep)
	}
}

func runUsageTurn(b workBoard, r, session, setupReason string, reused bool, obs ACPTurnFinish) ACPTurn {
	b.Helper()
	a, err := b.ClaimACP(b.Context(), b.project)
	if err != nil || a == nil {
		b.Fatal(a, err)
	}
	if err := b.StartACPPromptWithMeta(b.Context(), a, session, "k", ACPTurnStart{SessionReused: boolPtr(reused)}); err != nil {
		b.Fatal(err)
	}
	if setupReason == "" {
		b.act(r, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "progress"})
	}
	obs.SessionReused = reused
	if err := b.FinishACPWithObservation(b.Context(), a, setupReason, obs); err != nil {
		b.Fatal(err)
	}
	b.act(r, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "next"})
	turn, err := b.ACPTurn(b.Context(), a.Claim)
	if err != nil {
		b.Fatal(err)
	}
	return turn
}

func TestACPTurnsCostDeltaInvalidationAndExplicitZero(t *testing.T) {
	b := board(t)
	r := b.create()

	t1 := runUsageTurn(b, r, "s1", "", false, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.10, Currency: "USD"},
		Usage:       ACPTurnUsage{ModelCalls: intPtr(1), InputTokens: intPtr(100), OutputTokens: intPtr(0)},
	})
	assertTurnCost(t, "t1.Cost", t1.Usage.Cost, 0.10, "USD", true)
	assertTurnInt(t, "t1.OutputTokens", t1.Usage.OutputTokens, 0, true)
	assertTurnInt(t, "t1.TotalTokens", t1.Usage.TotalTokens, 0, false)
	assertTurnInt(t, "t1.ModelCalls", t1.Usage.ModelCalls, 1, true)

	t2 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.25, Currency: "USD"},
	})
	assertTurnCost(t, "t2.Cost", t2.Usage.Cost, 0.15, "USD", true)

	t3 := runUsageTurn(b, r, "s1", "wire error", true, ACPTurnFinish{
		FailureKind: "wire_error", PromptFinished: false,
		SessionCost: &ACPTurnCost{Amount: 0.30, Currency: "USD"},
		Usage:       ACPTurnUsage{InputTokens: intPtr(999)},
	})
	assertTurnCost(t, "t3.Cost", t3.Usage.Cost, 0, "", false)
	assertTurnInt(t, "t3.InputTokens", t3.Usage.InputTokens, 0, false)

	t4 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.40, Currency: "USD"},
	})
	assertTurnCost(t, "t4.Cost", t4.Usage.Cost, 0, "", false)

	t5 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		PrePromptSessionCost: &ACPTurnCost{Amount: 0.42, Currency: "USD"},
		SessionCost:          &ACPTurnCost{Amount: 0.55, Currency: "USD"},
	})
	assertTurnCost(t, "t5.Cost", t5.Usage.Cost, 0.13, "USD", true)

	t6 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true, ExplicitTurnCost: true,
		SessionCost: &ACPTurnCost{Amount: 0.59, Currency: "USD"},
		Usage:       ACPTurnUsage{Cost: &ACPTurnCost{Amount: 0.04, Currency: "USD"}},
	})
	assertTurnCost(t, "t6.Cost", t6.Usage.Cost, 0.04, "USD", true)

	t7 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.70, Currency: "EUR"},
	})
	assertTurnCost(t, "t7.Cost", t7.Usage.Cost, 0, "", false)

	t8 := runUsageTurn(b, r, "s1", "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.50, Currency: "EUR"},
	})
	assertTurnCost(t, "t8.Cost", t8.Usage.Cost, 0, "", false)
}

func assertRecoveredTurn(t *testing.T, turn ACPTurn, wantPhase string, wantBlocked bool) {
	t.Helper()
	if turn.Phase != wantPhase || turn.Blocked != wantBlocked || turn.EndedAt != nil || turn.ReconciledAt == nil {
		t.Fatalf("unexpected recovered turn: %+v", turn)
	}
	assertTurnStr(t, "Outcome", turn.Outcome, "interrupted", true)
	assertTurnStr(t, "FailureKind", turn.FailureKind, "daemon_restart", true)
	assertTurnInt(t, "DurationMS", turn.DurationMS, 0, false)
}

func TestACPTurnsRecoveryAndUnblockTimestamp(t *testing.T) {
	b := board(t)
	now := time.Now().UTC()
	b.SetACPClock(func() time.Time { return now })
	r := b.create()

	setupClaim, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || setupClaim == nil {
		t.Fatal(setupClaim, err)
	}
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	setupTurn, err := b.ACPTurn(t.Context(), setupClaim.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertRecoveredTurn(t, setupTurn, "setup", false)

	now = now.Add(DefaultACPSetupRetryDelay)
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	card := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Recoverable"})
	b.end(coord)

	dev1 := b.start(r, card)
	b.act(r, card, card, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, card, card, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("c", 40)})
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	handedTurn, err := b.ACPTurn(t.Context(), dev1.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertRecoveredTurn(t, handedTurn, "running", false)

	coord2 := b.start(r, "coordinator")
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	blockedTurn, err := b.ACPTurn(t.Context(), coord2.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertRecoveredTurn(t, blockedTurn, "running", true)
	assertTurnStr(t, "UnblockedAt", blockedTurn.UnblockedAt, "", false)

	b.act(r, "owner", "", "message", RequestInput{Recipient: card, Text: "ordinary note to non-blocked card"})
	stillBlocked, err := b.ACPTurn(t.Context(), coord2.Claim)
	if err != nil {
		t.Fatal(err)
	}
	assertTurnStr(t, "UnblockedAt(unrelated)", stillBlocked.UnblockedAt, "", false)

	b.act(r, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "inspected repo; proceed"})
	unblockedTurn, err := b.ACPTurn(t.Context(), coord2.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if unblockedTurn.UnblockedAt == nil {
		t.Fatalf("expected unblocked_at after owner unblock message, got %+v", unblockedTurn)
	}
}

func TestACPV9ToV10MigrationPreservesAndRecovers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v9.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{v1Schema, observerSchema, deliverySchema, questionsSchema, resultsSchema, currentReviewsSchema, requestsSchema, acpSchema} {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS acp_request_queue (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id), project_id TEXT NOT NULL REFERENCES projects(id),
 workspace TEXT NOT NULL, last_turn INTEGER NOT NULL DEFAULT 0, served INTEGER NOT NULL DEFAULT 0
);
PRAGMA user_version=9;`); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	p, _ := seedAt(t, s, t.TempDir())
	old := workBoard{t, s, p.ID}
	r := old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: p.ID, Goal: "v9 request"})
	old.sql("INSERT INTO acp_request_queue(request_id,project_id,workspace) VALUES(?,?,?)", r, p.ID, p.RootPath)
	old.sql("INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase,claim,handed_off) VALUES(?,'coordinator',1,1,'running',?,2)", r, uuid.NewV4().String())
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := upgraded.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b := workBoard{t, upgraded, p.ID}
	b.idle()
	b.act(r, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "check after v10 upgrade"})
	a := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "ready after v10 upgrade"})
	b.end(a)
	turns, err := upgraded.ListACPTurns(t.Context(), ACPTurnFilter{RequestID: r})
	if err != nil || len(turns) != 1 || turns[0].Status != "closed" {
		t.Fatalf("expected 1 closed post-upgrade turn, got %+v %v", turns, err)
	}
}

func TestACPTurnsSetupFailurePreservesAdapter(t *testing.T) {
	b := board(t)
	_ = b.create()
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(a, err)
	}
	err = b.FinishACPWithObservation(t.Context(), a, "model unavailable", ACPTurnFinish{
		Adapter:        strPtr("codex"),
		AdapterVersion: strPtr("2.13.0"),
		FailureKind:    "config",
		Usage:          ACPTurnUsage{InputTokens: intPtr(5)},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := b.ACPTurn(t.Context(), a.Claim)
	if err != nil {
		t.Fatal(err)
	}
	if turn.Phase != "setup" || !turn.Blocked {
		t.Fatalf("expected blocked setup failure turn, got %+v", turn)
	}
	assertTurnStr(t, "Outcome", turn.Outcome, "failed_start", true)
	assertTurnStr(t, "FailureKind", turn.FailureKind, "config", true)
	assertTurnStr(t, "Adapter", turn.Adapter, "codex", true)
	assertTurnStr(t, "AdapterVersion", turn.AdapterVersion, "2.13.0", true)
	assertTurnInt(t, "Usage.InputTokens", turn.Usage.InputTokens, 0, false)
}

func assertOpaqueSessionDigest(t *testing.T, b workBoard, requestID, rawSession string) {
	t.Helper()
	var sessionKey, assignmentSession string
	if err := b.db.QueryRowContext(t.Context(), `SELECT session_key FROM acp_session_usage WHERE request_id=? AND participant='coordinator'`, requestID).Scan(&sessionKey); err != nil {
		t.Fatal(err)
	}
	if err := b.db.QueryRowContext(t.Context(), `SELECT session FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, requestID).Scan(&assignmentSession); err != nil {
		t.Fatal(err)
	}
	if sessionKey != sessionDigest(rawSession) || strings.Contains(sessionKey, "secret") || strings.Contains(sessionKey, "/") {
		t.Fatalf("unexpected non-opaque session_key %q", sessionKey)
	}
	if assignmentSession != rawSession {
		t.Fatalf("operational resume session altered: got %q, want %q", assignmentSession, rawSession)
	}
}

func TestACPTurnsOpaqueSessionDigestAndExtremeFiniteCost(t *testing.T) {
	b := board(t)
	r := b.create()
	rawSession := "/private/home/user/session-secret-path"

	// Turn with no cost still hashes the session identifier in acp_session_usage.
	tNoCost := runUsageTurn(b, r, rawSession, "", false, ACPTurnFinish{StopReason: strPtr("end_turn"), PromptFinished: true})
	assertTurnCost(t, "no-cost", tNoCost.Usage.Cost, 0, "", false)
	assertOpaqueSessionDigest(t, b, r, rawSession)

	// Tiny positive cost and resumed delta must not be quantized to zero.
	tTiny1 := runUsageTurn(b, r, rawSession, "", false, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 1e-15, Currency: "USD"},
	})
	assertTurnCost(t, "tiny1", tTiny1.Usage.Cost, 1e-15, "USD", true)

	tTiny2 := runUsageTurn(b, r, rawSession, "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 3e-15, Currency: "USD"},
	})
	assertTurnCost(t, "tiny2", tTiny2.Usage.Cost, 2e-15, "USD", true)
	assertOpaqueSessionDigest(t, b, r, rawSession)

	// Large finite cost must remain finite without overflow from fixed scaling.
	tLarge1 := runUsageTurn(b, r, rawSession, "", false, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 1e300, Currency: "USD"},
	})
	assertTurnCost(t, "large1", tLarge1.Usage.Cost, 1e300, "USD", true)

	tLarge2 := runUsageTurn(b, r, rawSession, "", true, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 1.5e300, Currency: "USD"},
	})
	assertTurnCost(t, "large2", tLarge2.Usage.Cost, 5e299, "USD", true)
}

func TestV23ToV24ACPClaudeAdapterMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v23.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	b := workBoard{t, s, ""}
	p, _ := seed(t, s)
	b.project = p.ID
	r := b.create()

	tCodex := runUsageTurn(b, r, "s-codex", "", false, ACPTurnFinish{Adapter: strPtr("codex"), AdapterVersion: strPtr("2.13.0"), StopReason: strPtr("end_turn"), PromptFinished: true})
	tAgy := runUsageTurn(b, r, "s-agy", "", false, ACPTurnFinish{Adapter: strPtr("agy"), AdapterVersion: strPtr("1.5.28"), StopReason: strPtr("end_turn"), PromptFinished: true})
	tPi := runUsageTurn(b, r, "s-pi", "", false, ACPTurnFinish{Adapter: strPtr("pi"), AdapterVersion: strPtr("0.1.9"), StopReason: strPtr("end_turn"), PromptFinished: true})
	tUnknown := runUsageTurn(b, r, "s-unknown", "", false, ACPTurnFinish{StopReason: strPtr("end_turn"), PromptFinished: true})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing v23 database with the legacy 3-adapter CHECK constraint.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE acp_turns ADD COLUMN adapter_v23 TEXT CHECK(adapter_v23 IS NULL OR adapter_v23 IN ('codex','agy','pi'))",
		"UPDATE acp_turns SET adapter_v23 = adapter",
		"ALTER TABLE acp_turns DROP COLUMN adapter",
		"ALTER TABLE acp_turns RENAME COLUMN adapter_v23 TO adapter",
		"DROP TABLE legacy_request_epic_keys",
		"PRAGMA user_version=23",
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
	for _, tc := range []struct {
		claim, want string
		ok          bool
	}{
		{tCodex.ClaimID, "codex", true},
		{tAgy.ClaimID, "agy", true},
		{tPi.ClaimID, "pi", true},
		{tUnknown.ClaimID, "", false},
	} {
		got, err := upgraded.ACPTurn(t.Context(), tc.claim)
		if err != nil {
			t.Fatal(err)
		}
		assertTurnStr(t, "migrated("+tc.claim+")", got.Adapter, tc.want, tc.ok)
	}

	ub := workBoard{t, upgraded, p.ID}
	tClaude := runUsageTurn(ub, r, "s-claude", "", false, ACPTurnFinish{
		Adapter: strPtr("claude"), AdapterVersion: strPtr("0.21.0"), StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.08, Currency: "USD"},
		Usage:       ACPTurnUsage{InputTokens: intPtr(120), OutputTokens: intPtr(45), CachedReadTokens: intPtr(300), CachedWriteTokens: intPtr(50)},
	})
	assertTurnStr(t, "claude.Adapter", tClaude.Adapter, "claude", true)
	assertTurnStr(t, "claude.AdapterVersion", tClaude.AdapterVersion, "0.21.0", true)
	assertTurnInt(t, "claude.InputTokens", tClaude.Usage.InputTokens, 120, true)
	assertTurnInt(t, "claude.CachedWriteTokens", tClaude.Usage.CachedWriteTokens, 50, true)
	assertTurnInt(t, "claude.ModelCalls", tClaude.Usage.ModelCalls, 0, false)
	assertTurnInt(t, "claude.TotalTokens", tClaude.Usage.TotalTokens, 0, false)
	assertTurnCost(t, "claude.Cost", tClaude.Usage.Cost, 0.08, "USD", true)

	if _, err := upgraded.db.ExecContext(t.Context(), "UPDATE acp_turns SET adapter='unsupported' WHERE claim_id=?", tClaude.ClaimID); err == nil {
		t.Fatal("v24 CHECK constraint unexpectedly accepted unsupported adapter")
	}
}

func TestBindingMovedDuringCheckoutReleasesFailedSetup(t *testing.T) {
	b := board(t)
	ctx := t.Context()
	root := t.TempDir()
	updateStoreProjectRoot(t, b.Store, b.project, root)
	bindStoreTestProject(t, b.Store, b.project, root, root+"/.git", 1)
	r := b.create()
	a, err := b.ClaimACP(ctx, b.project)
	if err != nil || a == nil {
		t.Fatalf("claim: %v %v", a, err)
	}
	updateStoreProjectRoot(t, b.Store, b.project, t.TempDir())
	if err := b.FinishACP(ctx, a, "workspace changed"); err != nil {
		t.Fatal(err)
	}
	turn, err := b.ACPTurn(ctx, a.Claim)
	if err != nil || turn.Blocked {
		t.Fatalf("blocked during setup: %v %v", turn, err)
	}
	assertTurnStr(t, "outcome", turn.Outcome, "released", true)
	assertTurnStr(t, "failure", turn.FailureKind, "no_longer_ready", true)
	updateStoreProjectRoot(t, b.Store, b.project, root)
	b.end(b.start(r, domain.Coordinator))
}
