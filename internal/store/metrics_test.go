package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func tsAt(sec int64) time.Time {
	return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC).Add(time.Duration(sec) * time.Second)
}

func tsPtr(sec int64) *time.Time {
	t := tsAt(sec)
	return &t
}

func secPtr(sec int64) *int64 { return &sec }

func tsStr(sec int64) string {
	return tsAt(sec).Format(time.RFC3339Nano)
}

func assertIntPtr(t *testing.T, label string, got *int64, want int64, wantOK bool) {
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

func assertFloatPtr(t *testing.T, label string, got *float64, want float64, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %g", label, *got)
		}
		return
	}
	if got == nil || math.Abs(*got-want) > 1e-9 {
		t.Fatalf("%s: want %g, got %v", label, want, got)
	}
}

func assertBoolPtr(t *testing.T, label string, got *bool, want, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %v", label, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s: want %v, got %v", label, want, got)
	}
}

func stampRequest(t *testing.T, s *Store, reqID string, createdSec int64, startedSec, completedSec *int64) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE work_requests SET record=json_set(record,'$.created_at',?) WHERE id=?`,
		tsStr(createdSec), reqID); err != nil {
		t.Fatal(err)
	}
	if startedSec != nil {
		if _, err := s.db.ExecContext(t.Context(), `UPDATE work_requests SET started_at=? WHERE id=?`, tsStr(*startedSec), reqID); err != nil {
			t.Fatal(err)
		}
	}
	if completedSec != nil {
		if _, err := s.db.ExecContext(t.Context(),
			`UPDATE work_requests SET record=json_set(record,'$.result.created_at',?) WHERE id=?`,
			tsStr(*completedSec), reqID); err != nil {
			t.Fatal(err)
		}
	}
}

func stampCard(t *testing.T, s *Store, cardID string, createdSec int64) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), `UPDATE request_cards SET created_at=? WHERE id=?`, tsStr(createdSec), cardID); err != nil {
		t.Fatal(err)
	}
}

func stampTransitions(t *testing.T, s *Store, cardID string, secs ...int64) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), `SELECT rowid FROM request_transitions WHERE card_id=? ORDER BY rowid`, cardID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != len(secs) {
		t.Fatalf("card %s: got %d transitions, want %d", cardID, len(ids), len(secs))
	}
	for i := 0; i < len(ids) && i < len(secs); i++ {
		if _, err := s.db.ExecContext(t.Context(),
			`UPDATE request_transitions SET record=json_set(record,'$.created_at',?) WHERE rowid=?`,
			tsStr(secs[i]), ids[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func stampDecision(t *testing.T, s *Store, decID string, createdSec int64, answeredSec *int64) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE request_decisions SET record=json_set(record,'$.created_at',?) WHERE id=?`,
		tsStr(createdSec), decID); err != nil {
		t.Fatal(err)
	}
	if answeredSec != nil {
		if _, err := s.db.ExecContext(t.Context(),
			`UPDATE request_decisions SET record=json_set(record,'$.answered_at',?) WHERE id=?`,
			tsStr(*answeredSec), decID); err != nil {
			t.Fatal(err)
		}
	}
}

func stampMessage(t *testing.T, s *Store, msgID string, sec int64) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE request_channel SET record=json_set(record,'$.created_at',?) WHERE id=?`,
		tsStr(sec), msgID); err != nil {
		t.Fatal(err)
	}
}

func stampTurnTimes(t *testing.T, s *Store, claimID string, claimedSec int64, promptSec, endedSec, reconciledSec, unblockedSec *int64) {
	t.Helper()
	optStr := func(sec *int64) any {
		if sec == nil {
			return nil
		}
		return tsStr(*sec)
	}
	var durMS, setupMS, promptMS any
	if endedSec != nil {
		d := (*endedSec - claimedSec) * 1000
		durMS = d
		if promptSec != nil {
			setupMS = (*promptSec - claimedSec) * 1000
			promptMS = (*endedSec - *promptSec) * 1000
		} else {
			setupMS = d
		}
	} else if promptSec != nil {
		setupMS = (*promptSec - claimedSec) * 1000
	}
	if _, err := s.db.ExecContext(t.Context(), `UPDATE acp_turns SET
 claimed_at=?, prompt_started_at=?, ended_at=?, reconciled_at=?, unblocked_at=?,
 duration_ms=?, setup_ms=?, prompt_ms=?
 WHERE claim_id=?`,
		tsStr(claimedSec), optStr(promptSec), optStr(endedSec), optStr(reconciledSec), optStr(unblockedSec),
		durMS, setupMS, promptMS, claimID); err != nil {
		t.Fatal(err)
	}
}

func seedV10MetricsDB(t *testing.T, path string) (projectID, unblockMsg, otherMsg string) {
	t.Helper()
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
);`+acpTurnsSchema); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: db}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	p, _ := seedAt(t, s, t.TempDir())
	old := workBoard{t, s, p.ID}

	rDone := old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: p.ID, Goal: "legacy done"})
	old.legacyAction(rDone, "coordinator", "", "start", RequestInput{})
	cDone := old.legacyAction(rDone, "coordinator", "", "add-card", RequestInput{Title: "legacy done card"})
	old.legacyAction(rDone, cDone, cDone, "move", RequestInput{State: "development", ExpectedVersion: 1})
	old.legacyAction(rDone, cDone, cDone, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	old.legacyAction(rDone, "coordinator", cDone, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"})
	old.legacyAction(rDone, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok"})
	stampRequest(t, s, rDone, 0, nil, secPtr(60))
	stampTransitions(t, s, cDone, 10, 20, 50)

	rOpen := old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: p.ID, Goal: "legacy open"})
	old.legacyAction(rOpen, "coordinator", "", "start", RequestInput{})
	cOpenDev := old.legacyAction(rOpen, "coordinator", "", "add-card", RequestInput{Title: "legacy dev"})
	old.legacyAction(rOpen, cOpenDev, cOpenDev, "move", RequestInput{State: "development", ExpectedVersion: 1})
	stampTransitions(t, s, cOpenDev, 70)
	_ = old.legacyAction(rOpen, "coordinator", "", "add-card", RequestInput{Title: "legacy planned"})
	stampRequest(t, s, rOpen, 5, nil, nil)

	claimID := uuid.NewV4().String()
	old.sql(`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,ended_at,outcome,failure_kind,blocked,unblocked_at)
 VALUES(?,?,?,'coordinator','coordinator',NULL,'closed','running',?,?,'interrupted','rpc_error',1,?)`,
		claimID, p.ID, rOpen, tsStr(10), tsStr(20), tsStr(30))
	unblockMsg = old.legacyAction(rOpen, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "proceed after rpc error"})
	otherMsg = old.legacyAction(rOpen, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "ordinary owner ping"})
	stampMessage(t, s, unblockMsg, 30)
	stampMessage(t, s, otherMsg, 40)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return p.ID, unblockMsg, otherMsg
}

func assertV11UpgradeAndWireContracts(t *testing.T, upgraded *Store, projectID, unblockMsg, otherMsg string) {
	t.Helper()
	var ver, relUnblock, relOther int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d err=%v", ver, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT released_block FROM request_channel WHERE id=?", unblockMsg).Scan(&relUnblock); err != nil || relUnblock != 1 {
		t.Fatalf("unblock backfill failed: %d %v", relUnblock, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT released_block FROM request_channel WHERE id=?", otherMsg).Scan(&relOther); err != nil || relOther != 0 {
		t.Fatalf("unrelated message marked released_block: %d %v", relOther, err)
	}

	b := workBoard{t, upgraded, projectID}
	rNew := b.create()
	b.act(rNew, "coordinator", "", "start", RequestInput{})
	cNew := b.act(rNew, "coordinator", "", "add-card", RequestInput{Title: "v11 card"})
	stampRequest(t, upgraded, rNew, 85, secPtr(90), nil)
	stampCard(t, upgraded, cNew, 92)

	reqRaw, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: "owner", RequestID: rNew}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if reqBytes, _ := json.Marshal(reqRaw); strings.Contains(string(reqBytes), "started_at") {
		t.Fatalf("wire WorkRequest leaked started_at: %s", reqBytes)
	}
	cardRaw, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: "owner", RequestID: rNew, CardID: cNew}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if cardBytes, _ := json.Marshal(cardRaw); strings.Contains(string(cardBytes), "created_at") {
		t.Fatalf("wire WorkCard leaked created_at: %s", cardBytes)
	}
}

func assertV11LiveCoverage(t *testing.T, liveRep ProjectMetricsReport) {
	t.Helper()
	if liveRep.Live.Counts.OpenRequests.Total != 2 || liveRep.Live.Counts.OpenCards.Total != 3 || liveRep.Live.Counts.OpenCards.UnknownCreatedAtCards != 2 {
		t.Fatalf("unexpected live backlog counts: %+v", liveRep.Live.Counts)
	}
	if liveRep.Flow.CardsIncoming != 1 || liveRep.Flow.CardsIncomingUnknownCreated != 3 {
		t.Fatalf("unexpected incoming card coverage: %+v", liveRep.Flow)
	}
	if liveRep.Flow.CompletedRequestQueueTime.UnknownCount != 1 || liveRep.Flow.CompletedRequestQueueTime.TotalMS != nil {
		t.Fatalf("expected unknown completed request queue time, got %+v", liveRep.Flow.CompletedRequestQueueTime)
	}
	if liveRep.Flow.CompletedCardLeadTime.UnknownCount != 1 || liveRep.Flow.CompletedCardLeadTime.TotalMS != nil {
		t.Fatalf("expected unknown completed card lead time, got %+v", liveRep.Flow.CompletedCardLeadTime)
	}
	if devStage := liveRep.Flow.CardStageTime["development"]; devStage.KnownCards != 2 || devStage.TotalMS == nil || *devStage.TotalMS != 40000 {
		t.Fatalf("expected 40s known development time across 2 legacy cards, got %+v", devStage)
	}
	if planStage := liveRep.Flow.CardStageTime["planned"]; planStage.KnownCards != 1 || planStage.UnknownCards != 3 || planStage.TotalMS == nil || *planStage.TotalMS != 8000 {
		t.Fatalf("expected 8s known + 3 unknown in planned, got %+v", planStage)
	}
	if liveRep.Autonomy.OwnerMessages != 2 || liveRep.Autonomy.ConfirmedOperationalRecoveries != 1 || liveRep.Autonomy.OtherOwnerContactMessages != 1 {
		t.Fatalf("unexpected autonomy backfill counts: %+v", liveRep.Autonomy)
	}
}

func TestMetricsV11MigrationAndLegacyUnknowns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v10.sqlite")
	projectID, unblockMsg, otherMsg := seedV10MetricsDB(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()

	hist, err := upgraded.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: projectID,
		Period:    MetricsPeriod{From: tsPtr(0), To: tsPtr(15), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hist.Flow.RequestsBacklog.Total != 2 || hist.Flow.RequestsBacklog.UnknownState != 2 {
		t.Fatalf("expected 2 unknown-state historical backlog requests, got %+v", hist.Flow.RequestsBacklog)
	}
	if hist.Flow.CardsBacklog.Total != 1 || hist.Flow.CardsBacklog.ByStage["development"] != 1 || hist.Flow.CardsBacklog.UnknownExistenceCards != 2 {
		t.Fatalf("unexpected historical card backlog with legacy unknowns: %+v", hist.Flow.CardsBacklog)
	}

	assertV11UpgradeAndWireContracts(t, upgraded, projectID, unblockMsg, otherMsg)

	liveRep, err := upgraded.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: projectID,
		Period:    MetricsPeriod{AsOf: tsAt(100)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertV11LiveCoverage(t, liveRep)
}

type liveMetricsFixture struct {
	s       *Store
	p1, p2  string
	r2, r3  string
	c1, c2  string
	c2Ready string
}

func setupLiveMetricsFixture(t *testing.T) liveMetricsFixture {
	t.Helper()
	s := openTest(t)
	p1, _ := seedAt(t, s, filepath.Join(t.TempDir(), "p1"))
	p2, _ := seedAt(t, s, filepath.Join(t.TempDir(), "p2"))
	b1 := workBoard{t, s, p1.ID}
	b2 := workBoard{t, s, p2.ID}

	r3 := b1.create()
	coord3 := b1.start(r3, "coordinator")
	b1.act(r3, "coordinator", "", "start", RequestInput{})
	_ = b1.act(r3, "coordinator", "", "add-card", RequestInput{Title: "c3"})
	b1.act(r3, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "SECRET_CHANNEL_DO_NOT_LEAK"})
	if err := s.FinishACPWithObservation(t.Context(), coord3, "rpc error", ACPTurnFinish{
		Adapter: strPtr("codex"), FailureKind: "rpc_error", PromptFinished: false,
	}); err != nil {
		t.Fatal(err)
	}
	stampTurnTimes(t, s, coord3.Claim, 16, secPtr(17), secPtr(20), nil, nil)

	r1 := b1.create()
	coord1 := b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", "", "start", RequestInput{})
	c1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "c1"})
	c2 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "c2", DependsOn: []string{c1}})
	b1.end(coord1)
	stampCard(t, s, c2, 10)

	r2 := b1.create()
	coord2 := b1.start(r2, "coordinator")
	b1.act(r2, "coordinator", "", "start", RequestInput{})
	c2Ready := b1.act(r2, "coordinator", "", "add-card", RequestInput{Title: "c2 ready"})
	dec2 := b1.act(r2, "coordinator", "", "ask", RequestInput{
		Question: "keep private text out", Scope: "scope", Options: []string{"a", "b"}, Recommendation: "a",
	})
	b1.end(coord2)
	stampRequest(t, s, r1, 0, secPtr(5), nil)
	stampTurnTimes(t, s, coord1.Claim, 1, secPtr(2), secPtr(11), nil, nil)
	stampCard(t, s, c1, 10)
	stampRequest(t, s, r2, 0, secPtr(5), nil)
	stampTurnTimes(t, s, coord2.Claim, 1, secPtr(2), secPtr(11), nil, nil)
	stampCard(t, s, c2Ready, 12)
	stampDecision(t, s, dec2, 15, nil)

	runA, err := s.ClaimACPWithProfile(t.Context(), p1.ID, func(string, string) ACPTurnProfile {
		return ACPTurnProfile{Key: "agy-dev", Model: strPtr("gemini-pro-orchestrator-neon")}
	})
	if err != nil || runA == nil || runA.Participant != c1 {
		t.Fatalf("expected running claim for c1, got %+v %v", runA, err)
	}
	if err := s.StartACPPromptWithMeta(t.Context(), runA, "s-run", "agy-dev", ACPTurnStart{
		Adapter: strPtr("agy"), AdapterVersion: strPtr("1.5.28"), SessionReused: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	stampTurnTimes(t, s, runA.Claim, 22, secPtr(24), nil, nil, nil)

	_ = b2.create()
	archiveProject(t, s, p2.ID, true)
	return liveMetricsFixture{s: s, p1: p1.ID, p2: p2.ID, r2: r2, r3: r3, c1: c1, c2: c2, c2Ready: c2Ready}
}

func assertLiveMonitoringItems(t *testing.T, f liveMetricsFixture, rep ProjectMetricsReport) {
	t.Helper()
	runItem := rep.Live.Running[0]
	if runItem.Participant != f.c1 || runItem.TurnPhase != "running" || *runItem.Adapter != "agy" {
		t.Fatalf("unexpected running item: %+v", runItem)
	}
	assertIntPtr(t, "running.ElapsedMS", runItem.ElapsedMS, 8000, true)
	assertIntPtr(t, "running.SetupElapsedMS", runItem.SetupElapsedMS, 2000, true)
	assertIntPtr(t, "running.PromptElapsedMS", runItem.PromptElapsedMS, 6000, true)

	qItem := rep.Live.Queued[0]
	if qItem.Participant != f.c2Ready || qItem.QueueReason != "ready_for_slot" {
		t.Fatalf("unexpected queued item: %+v", qItem)
	}
	assertIntPtr(t, "queued.ElapsedMS", qItem.ElapsedMS, 18000, true)

	wItem := rep.Live.WaitingForOwner[0]
	if wItem.RequestID != f.r2 || wItem.BlockerKind != "owner_decision" || wItem.ElapsedMS != 15000 {
		t.Fatalf("unexpected owner wait item: %+v", wItem)
	}
	bItem := rep.Live.Blocked[0]
	if bItem.RequestID != f.r3 || bItem.Blocker.Kind != "turn_interrupted" || *bItem.Blocker.FailureKind != "rpc_error" {
		t.Fatalf("unexpected blocked item: %+v", bItem)
	}
	assertIntPtr(t, "blocked.ElapsedMS", bItem.ElapsedMS, 10000, true)

	dItem := rep.Live.DependencyWaiting[0]
	if dItem.CardID != f.c2 || len(dItem.UnfinishedDependencies) != 1 || dItem.UnfinishedDependencies[0] != f.c1 {
		t.Fatalf("unexpected dependency wait item: %+v", dItem)
	}
	assertIntPtr(t, "depWait.ElapsedMS", dItem.ElapsedMS, 20000, true)
}

func TestMetricsLiveMonitoringStatesAndBlockers(t *testing.T) {
	f := setupLiveMetricsFixture(t)

	p2Rep, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: f.p2, Period: MetricsPeriod{AsOf: tsAt(30)}})
	if err != nil {
		t.Fatal(err)
	}
	if !p2Rep.Archived || p2Rep.Live.Counts.QueuedAssignments != 0 {
		t.Fatalf("archived project leaked queued assignment: %+v", p2Rep.Live)
	}

	rep, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: f.p1, Period: MetricsPeriod{AsOf: tsAt(30)}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "SECRET_CHANNEL_DO_NOT_LEAK") || strings.Contains(string(raw), "keep private text out") {
		t.Fatalf("metrics projection leaked private channel/decision text: %s", raw)
	}
	if rep.Live.Counts.RunningAssignments != 1 || rep.Live.Counts.QueuedAssignments != 1 ||
		rep.Live.Counts.WaitingForOwnerDecisions != 1 || rep.Live.Counts.BlockedAssignments != 1 ||
		rep.Live.Counts.DependencyWaitingCards != 1 {
		t.Fatalf("unexpected live counts: %+v", rep.Live.Counts)
	}
	assertLiveMonitoringItems(t, f, rep)

	c2Rep, err := f.s.CardMetrics(t.Context(), CardMetricsQuery{CardID: f.c2, Period: MetricsPeriod{AsOf: tsAt(30)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(c2Rep.Live.Running) != 0 || len(c2Rep.Live.DependencyWaiting) != 1 || c2Rep.Live.DependencyWaiting[0].CardID != f.c2 {
		t.Fatalf("unexpected card live scope: %+v", c2Rep.Live)
	}
}

func setupClippingFixture(t *testing.T, b workBoard) (r, c1, c2 string) {
	t.Helper()
	r = b.create()
	coord1 := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	c1 = b.act(r, "coordinator", "", "add-card", RequestInput{Title: "c1"})
	c2 = b.act(r, "coordinator", "", "add-card", RequestInput{Title: "c2", DependsOn: []string{c1}})
	b.end(coord1)

	dev1 := b.start(r, c1)
	b.act(r, c1, c1, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, c1, c1, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(dev1)

	coord2 := b.start(r, "coordinator")
	b.act(r, "coordinator", c1, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"})
	b.end(coord2)

	dev2 := b.start(r, c2)
	b.act(r, c2, c2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, c2, c2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
	b.end(dev2)

	coord3 := b.start(r, "coordinator")
	b.act(r, "coordinator", c2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"})
	b.act(r, "coordinator", "", "close", RequestInput{
		Revision: strings.Repeat("b", 40), Verification: "ok",
		CardVersions: []string{c1 + "@4", c2 + "@4"},
	})
	b.end(coord3)

	rOpen := b.create()
	openTurn, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || openTurn == nil || openTurn.RequestID != rOpen {
		t.Fatalf("expected open turn on rOpen, got %+v %v", openTurn, err)
	}
	if err := b.StartACPPrompt(t.Context(), openTurn, "sess-open", "test-profile"); err != nil {
		t.Fatal(err)
	}

	stampRequest(t, b.Store, r, 0, secPtr(10), secPtr(100))
	stampCard(t, b.Store, c1, 10)
	stampTransitions(t, b.Store, c1, 20, 50, 60)
	stampCard(t, b.Store, c2, 10)
	stampTransitions(t, b.Store, c2, 70, 90, 95)
	stampTurnTimes(t, b.Store, coord1.Claim, 2, secPtr(4), secPtr(10), nil, nil)
	stampTurnTimes(t, b.Store, dev1.Claim, 25, secPtr(30), secPtr(50), nil, nil)
	stampTurnTimes(t, b.Store, coord2.Claim, 55, secPtr(56), secPtr(60), nil, nil)
	stampTurnTimes(t, b.Store, dev2.Claim, 72, secPtr(75), secPtr(90), nil, nil)
	stampTurnTimes(t, b.Store, coord3.Claim, 92, secPtr(94), secPtr(100), nil, nil)
	stampRequest(t, b.Store, rOpen, 80, nil, nil)
	stampTurnTimes(t, b.Store, openTurn.Claim, 95, secPtr(98), nil, nil, nil)
	return r, c1, c2
}

func assertPeriodSplitAndAgentEffort(t *testing.T, b workBoard) {
	t.Helper()
	p1, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(40), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(40), To: tsPtr(120), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p1.Flow.RequestsBacklog.Total != 1 || p1.Flow.RequestsBacklog.InProgress != 1 ||
		p1.Flow.CardsBacklog.Total != 2 || p1.Flow.CardsBacklog.ByStage["development"] != 1 || p1.Flow.CardsBacklog.ByStage["planned"] != 1 {
		t.Fatalf("unexpected P1 end backlog: req=%+v card=%+v", p1.Flow.RequestsBacklog, p1.Flow.CardsBacklog)
	}
	if p1.Flow.RequestsIncoming != 1 || p2.Flow.RequestsIncoming != 1 || p2.Flow.RequestsCompleted != 1 {
		t.Fatalf("unexpected incoming/completed split: p1=%+v p2=%+v", p1.Flow, p2.Flow)
	}
	assertIntPtr(t, "p1.dev.TotalMS", p1.Effort.Developer.TotalMS, 15000, true)
	assertIntPtr(t, "p1.dev.SetupMS", p1.Effort.Developer.SetupMS, 5000, true)
	assertIntPtr(t, "p1.dev.PromptMS", p1.Effort.Developer.PromptMS, 10000, true)
	assertIntPtr(t, "p2.dev.TotalMS", p2.Effort.Developer.TotalMS, 28000, true)
	assertIntPtr(t, "p2.dev.SetupMS", p2.Effort.Developer.SetupMS, 3000, true)
	assertIntPtr(t, "p2.dev.PromptMS", p2.Effort.Developer.PromptMS, 25000, true)
	assertIntPtr(t, "p2.coord.TotalMS", p2.Effort.Coordinator.TotalMS, 28000, true)
	if p2.Effort.Coordinator.OpenTurns != 1 {
		t.Fatalf("expected 1 open coordinator turn in P2, got %+v", p2.Effort.Coordinator)
	}

	p2DevAgents, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{
		ProjectID: b.project, Role: "developer",
		Period: MetricsPeriod{From: tsPtr(40), To: tsPtr(120), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p2DevAgents.Totals.Effort.OverlappingTurns != 2 || p2DevAgents.Totals.Effort.ClaimedTurns != 1 ||
		p2DevAgents.Totals.Reliability.TotalTurns != 1 {
		t.Fatalf("unexpected P2 agent straddling effort/reliability: %+v", p2DevAgents.Totals)
	}
	assertIntPtr(t, "p2DevAgents.TotalMS", p2DevAgents.Totals.Effort.TotalMS, 28000, true)
}

func TestMetricsHistoricalPeriodsHalfOpenClippingAndElapsedVsEffort(t *testing.T) {
	b := board(t)
	r, _, c2 := setupClippingFixture(t, b)
	assertPeriodSplitAndAgentEffort(t, b)

	reqRep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(110)}})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "req.LeadTimeMS", reqRep.Flow.LeadTimeMS, 100000, true)
	assertIntPtr(t, "req.QueueTimeTotalMS", reqRep.Flow.QueueTimeTotalMS, 10000, true)
	assertIntPtr(t, "req.Effort.Coordinator", reqRep.Effort.Coordinator.TotalMS, 21000, true)
	assertIntPtr(t, "req.Effort.Developer", reqRep.Effort.Developer.TotalMS, 43000, true)

	c2Rep, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: c2, Period: MetricsPeriod{AsOf: tsAt(110)}})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "c2.LeadTimeMS", c2Rep.Flow.LeadTimeMS, 85000, true)
	assertIntPtr(t, "c2.PlannedMS", c2Rep.Flow.StageTime["planned"].TotalMS, 60000, true)
	assertIntPtr(t, "c2.DepWaitMS", c2Rep.Flow.DependencyWaitInPeriod.TotalMS, 50000, true)
	assertIntPtr(t, "c2.QueueMS", c2Rep.Flow.QueueTimeInPeriod.TotalMS, 10000, true)
	assertIntPtr(t, "c2.DeveloperEffort", c2Rep.DeveloperEffort.TotalMS, 18000, true)
	if c2Rep.DeveloperEffort.ClaimedTurns != 1 {
		t.Fatalf("unexpected c2 turn count: %+v", c2Rep.DeveloperEffort)
	}
}

func setupOverlappingWaitsFixture(t *testing.T, b workBoard) string {
	t.Helper()
	rA := b.create()
	cA := b.start(rA, "coordinator")
	b.act(rA, "coordinator", "", "start", RequestInput{})
	d1 := b.act(rA, "coordinator", "", "ask", RequestInput{Question: "q1", Scope: "s1", Options: []string{"1", "2"}, Recommendation: "1"})
	d2 := b.act(rA, "coordinator", "", "ask", RequestInput{Question: "q2", Scope: "s2", Options: []string{"1", "2"}, Recommendation: "1"})
	if err := b.FinishACPWithObservation(t.Context(), cA, "timeout", ACPTurnFinish{FailureKind: "timeout"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: rA, Actor: "owner", DecisionID: d1, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: rA, Actor: "owner", DecisionID: d2, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "1"}); err != nil {
		t.Fatal(err)
	}
	unblockA := b.act(rA, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "resume"})
	stampDecision(t, b.Store, d1, 10, secPtr(50))
	stampDecision(t, b.Store, d2, 30, secPtr(70))
	stampTurnTimes(t, b.Store, cA.Claim, 0, secPtr(2), secPtr(40), nil, secPtr(90))
	stampMessage(t, b.Store, unblockA, 90)

	rB := b.create()
	cB := b.start(rB, "coordinator")
	if err := b.FinishACPWithObservation(t.Context(), cB, "timeout", ACPTurnFinish{FailureKind: "timeout"}); err != nil {
		t.Fatal(err)
	}
	unblockB := b.act(rB, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "resume B"})
	stampTurnTimes(t, b.Store, cB.Claim, 5, secPtr(6), secPtr(60), nil, secPtr(100))
	stampMessage(t, b.Store, unblockB, 100)
	return rA
}

func TestMetricsOverlappingWaitsNoDoubleCounting(t *testing.T) {
	b := board(t)
	rA := setupOverlappingWaitsFixture(t, b)

	reqRep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: rA, Period: MetricsPeriod{AsOf: tsAt(120)}})
	if err != nil {
		t.Fatal(err)
	}
	if reqRep.Waits.OwnerDecisionWaitMS != 60000 || reqRep.Waits.BlockedMS != 50000 ||
		reqRep.Waits.CombinedHumanWaitMS != 80000 || reqRep.Waits.OverlapMS != 30000 {
		t.Fatalf("unexpected request waits: %+v", reqRep.Waits)
	}
	projFull, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: MetricsPeriod{AsOf: tsAt(120)}})
	if err != nil {
		t.Fatal(err)
	}
	if projFull.Waits.PerRequestTotals.BlockedMS != 90000 || projFull.Waits.PerRequestTotals.CombinedHumanWaitMS != 120000 ||
		projFull.Waits.WallClock.BlockedMS != 60000 || projFull.Waits.WallClock.CombinedHumanWaitMS != 90000 ||
		projFull.Waits.WallClock.OverlapMS != 30000 {
		t.Fatalf("unexpected project waits: %+v", projFull.Waits)
	}
	projSub, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(20), To: tsPtr(65), AsOf: tsAt(120)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if projSub.Waits.WallClock.OwnerDecisionWaitMS != 45000 || projSub.Waits.WallClock.BlockedMS != 25000 ||
		projSub.Waits.WallClock.CombinedHumanWaitMS != 45000 || projSub.Waits.WallClock.OverlapMS != 25000 {
		t.Fatalf("unexpected clipped project waits: %+v", projSub.Waits.WallClock)
	}
}

type qualityAutonomyIDs struct {
	rClean, rDec, rRel    string
	cFirst, cRet, cDirect string
}

func setupCleanQualityRequest(b workBoard) (rClean, cFirst, cRet, cDirect string, claims []string) {
	rClean = b.create()
	ca := b.start(rClean, "coordinator")
	claims = append(claims, ca.Claim)
	b.act(rClean, "coordinator", "", "start", RequestInput{})
	cFirst = b.act(rClean, "coordinator", "", "add-card", RequestInput{Title: "first pass"})
	cRet = b.act(rClean, "coordinator", "", "add-card", RequestInput{Title: "returned"})
	cDirect = b.act(rClean, "coordinator", "", "add-card", RequestInput{Title: "direct"})
	b.end(ca)

	d1 := b.start(rClean, cFirst)
	claims = append(claims, d1.Claim)
	b.act(rClean, cFirst, cFirst, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rClean, cFirst, cFirst, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
	b.end(d1)

	ca = b.start(rClean, "coordinator")
	claims = append(claims, ca.Claim)
	b.act(rClean, "coordinator", cFirst, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "pass"})
	b.act(rClean, "coordinator", cDirect, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("3", 40), Reason: "direct"})
	b.end(ca)

	d2 := b.start(rClean, cRet)
	claims = append(claims, d2.Claim)
	b.act(rClean, cRet, cRet, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rClean, cRet, cRet, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
	b.end(d2)

	ca = b.start(rClean, "coordinator")
	claims = append(claims, ca.Claim)
	b.act(rClean, "coordinator", cRet, "move", RequestInput{State: "development", ExpectedVersion: 3, Reason: "fix"})
	b.end(ca)

	d2 = b.start(rClean, cRet)
	claims = append(claims, d2.Claim)
	b.act(rClean, cRet, cRet, "move", RequestInput{State: "review", ExpectedVersion: 4, Revision: strings.Repeat("4", 40)})
	b.end(d2)

	ca = b.start(rClean, "coordinator")
	claims = append(claims, ca.Claim)
	b.act(rClean, "coordinator", cRet, "move", RequestInput{State: "done", ExpectedVersion: 5, Reason: "pass"})
	b.act(rClean, "coordinator", "", "close", RequestInput{
		Revision: strings.Repeat("4", 40), Verification: "ok",
		CardVersions: []string{cFirst + "@4", cRet + "@6", cDirect + "@2"},
	})
	b.end(ca)

	stampRequest(b.T, b.Store, rClean, 10, secPtr(11), secPtr(40))
	stampCard(b.T, b.Store, cFirst, 11)
	stampCard(b.T, b.Store, cRet, 11)
	stampCard(b.T, b.Store, cDirect, 11)
	stampTransitions(b.T, b.Store, cFirst, 12, 14, 16)
	stampTransitions(b.T, b.Store, cDirect, 16)
	stampTransitions(b.T, b.Store, cRet, 17, 18, 19, 20, 21)
	return rClean, cFirst, cRet, cDirect, claims
}

func setupQualityAutonomyFixture(t *testing.T, b workBoard) qualityAutonomyIDs {
	t.Helper()
	rClean, cFirst, cRet, cDirect, _ := setupCleanQualityRequest(b)

	rDec := b.create()
	cDec := b.start(rDec, "coordinator")
	b.act(rDec, "coordinator", "", "start", RequestInput{})
	cardDec := b.act(rDec, "coordinator", "", "add-card", RequestInput{Title: "dec card"})
	dec := b.act(rDec, "coordinator", "", "ask", RequestInput{Question: "q", Scope: "s", Options: []string{"x", "y"}, Recommendation: "x"})
	b.end(cDec)
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: rDec, Actor: "owner", DecisionID: dec, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "x"}); err != nil {
		t.Fatal(err)
	}
	cDec = b.start(rDec, "coordinator")
	b.act(rDec, "coordinator", cardDec, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("5", 40), Reason: "done"})
	b.act(rDec, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("5", 40), Verification: "ok"})
	b.end(cDec)
	stampRequest(t, b.Store, rDec, 14, secPtr(15), secPtr(60))
	stampCard(t, b.Store, cardDec, 15)
	stampDecision(t, b.Store, dec, 15, secPtr(50))
	stampTransitions(t, b.Store, cardDec, 55)

	rRel := b.create()
	setupCrash, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || setupCrash == nil || setupCrash.RequestID != rRel {
		t.Fatalf("expected setup claim for rRel, got %+v %v", setupCrash, err)
	}
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	runCrash := b.start(rRel, "coordinator")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	unblockMsg := b.act(rRel, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "resume after crash"})
	extraMsg := b.act(rRel, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "check log too"})
	afterUnblock := b.start(rRel, "coordinator")
	b.act(rRel, "coordinator", "", "start", RequestInput{})
	cardRel := b.act(rRel, "coordinator", "", "add-card", RequestInput{Title: "rel card"})
	b.act(rRel, "coordinator", cardRel, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("6", 40), Reason: "done"})
	b.act(rRel, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("6", 40), Verification: "ok"})
	b.end(afterUnblock)

	stampRequest(t, b.Store, rRel, 20, secPtr(32), secPtr(70))
	stampCard(t, b.Store, cardRel, 33)
	stampTurnTimes(t, b.Store, setupCrash.Claim, 21, nil, nil, secPtr(22), nil)
	stampTurnTimes(t, b.Store, runCrash.Claim, 23, secPtr(25), nil, secPtr(28), secPtr(29))
	stampMessage(t, b.Store, unblockMsg, 29)
	stampMessage(t, b.Store, extraMsg, 31)
	stampTurnTimes(t, b.Store, afterUnblock.Claim, 31, secPtr(32), secPtr(35), nil, nil)
	stampTransitions(t, b.Store, cardRel, 34)
	if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET claimed_at=?, prompt_started_at=?, ended_at=? WHERE claim_id NOT IN (?,?,?)`,
		tsStr(36), tsStr(37), tsStr(38), setupCrash.Claim, runCrash.Claim, afterUnblock.Claim); err != nil {
		t.Fatal(err)
	}
	return qualityAutonomyIDs{rClean: rClean, rDec: rDec, rRel: rRel, cFirst: cFirst, cRet: cRet, cDirect: cDirect}
}

func assertCardAndRequestFlags(t *testing.T, b workBoard, ids qualityAutonomyIDs) {
	t.Helper()
	cf, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cFirst, Period: MetricsPeriod{AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertBoolPtr(t, "cFirst.FirstPassAccepted", cf.Quality.FirstPassAccepted, true, true)

	cr, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cRet, Period: MetricsPeriod{AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertBoolPtr(t, "cRet.FirstPassAccepted", cr.Quality.FirstPassAccepted, false, true)

	cd, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cDirect, Period: MetricsPeriod{AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertBoolPtr(t, "cDirect.FirstPassAccepted", cd.Quality.FirstPassAccepted, false, false)

	rc, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: ids.rClean, Period: MetricsPeriod{AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertBoolPtr(t, "rClean.NoHelp", rc.Autonomy.CompletedWithoutRecordedOwnerHelp, true, true)
	assertBoolPtr(t, "rClean.DecFree", rc.Autonomy.DecisionFree, true, true)
	assertBoolPtr(t, "rClean.RecFree", rc.Autonomy.ConfirmedRecoveryFree, true, true)

	rr, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: ids.rRel, Period: MetricsPeriod{AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertBoolPtr(t, "rRel.NoHelp", rr.Autonomy.CompletedWithoutRecordedOwnerHelp, false, true)
	assertBoolPtr(t, "rRel.DecFree", rr.Autonomy.DecisionFree, true, true)
	assertBoolPtr(t, "rRel.RecFree", rr.Autonomy.ConfirmedRecoveryFree, false, true)
}

func assertFullQualityAndReliability(t *testing.T, full ProjectMetricsReport) {
	t.Helper()
	if full.Quality.ReviewSubmissions != 3 || full.Quality.ReviewReturns != 1 || full.Quality.ReworkReturns != 1 ||
		full.Quality.CompletedCards != 5 || full.Quality.ReviewedCompletedCards != 2 ||
		full.Quality.UnreviewedCompletedCards != 3 || full.Quality.FirstPassAcceptedCards != 1 ||
		full.Quality.CompletedReviewIterations != 3 {
		t.Fatalf("unexpected quality metrics: %+v", full.Quality)
	}
	assertFloatPtr(t, "FirstPassRate", full.Quality.FirstPassAcceptanceRate, 0.5, true)
	assertFloatPtr(t, "AvgIterations", full.Quality.AvgIterationsPerReviewedCard, 1.5, true)
	assertFloatPtr(t, "NoHelpShare", full.Autonomy.CompletedWithoutRecordedOwnerHelpShare, 1.0/3.0, true)
	assertFloatPtr(t, "DecisionFreeShare", full.Autonomy.CompletedDecisionFreeShare, 2.0/3.0, true)

	rel := full.Reliability
	if rel.DaemonRestartInterruptions != 2 || rel.AutomaticSetupRequeues != 1 ||
		rel.ConfirmedOwnerUnblocks != 1 || rel.FollowUpTurnsAfterFailure != 2 ||
		rel.FollowUpAfterAutoRequeue != 1 || rel.FollowUpAfterOwnerUnblock != 1 {
		t.Fatalf("unexpected reliability counts: %+v", rel)
	}
	if full.Effort.Coordinator.UnknownDurationTurns != 2 || full.Effort.Coordinator.SetupUnknownTurns != 1 {
		t.Fatalf("expected reconciled unknown duration turns, got %+v", full.Effort.Coordinator)
	}
}

func TestMetricsQualityAutonomyAndReliability(t *testing.T) {
	b := board(t)
	ids := setupQualityAutonomyFixture(t, b)

	emptyCohort, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(5), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertFloatPtr(t, "empty.NoHelpShare", emptyCohort.Autonomy.CompletedWithoutRecordedOwnerHelpShare, 0, false)
	assertFloatPtr(t, "empty.DecisionFreeShare", emptyCohort.Autonomy.CompletedDecisionFreeShare, 0, false)

	// Straddling reconciled turn (runCrash claimed=23, prompt=25, reconciled=28) overlaps [26, 40).
	overlapUnk, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: ids.rRel, Period: MetricsPeriod{From: tsPtr(26), To: tsPtr(40), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if overlapUnk.Effort.Coordinator.UnknownDurationTurns != 1 || overlapUnk.Effort.Coordinator.PromptUnknownTurns != 1 {
		t.Fatalf("straddling reconciled turn missed unknown duration: %+v", overlapUnk.Effort.Coordinator)
	}

	p2, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(45), To: tsPtr(80), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p2.Autonomy.OwnerDecisionsAsked != 0 || p2.Autonomy.OwnerDecisionsAnswered != 1 ||
		p2.Autonomy.CompletedRequests != 2 || p2.Autonomy.CompletedWithoutRecordedOwnerHelp != 0 ||
		p2.Autonomy.CompletedDecisionFree != 1 || p2.Autonomy.CompletedConfirmedRecoveryFree != 1 {
		t.Fatalf("unexpected P2 whole-history autonomy: %+v", p2.Autonomy)
	}

	full, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(80), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertFullQualityAndReliability(t, full)
	assertCardAndRequestFlags(t, b, ids)
}

func seedUsageAndAgentsFixture(t *testing.T, b workBoard) {
	t.Helper()
	r := b.create()
	t1 := runUsageTurn(b, r, "s1", "", false, ACPTurnFinish{
		Adapter: strPtr("codex"), AdapterVersion: strPtr("2.13.0"), StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.10, Currency: "USD"},
		Usage:       ACPTurnUsage{ModelCalls: intPtr(2), InputTokens: intPtr(100), OutputTokens: intPtr(0), TotalTokens: intPtr(100)},
	})
	t2 := runUsageTurn(b, r, "s2", "", false, ACPTurnFinish{
		Adapter: strPtr("agy"), AdapterVersion: strPtr("1.5.28"), StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 1e-15, Currency: "USD"},
		Usage:       ACPTurnUsage{InputTokens: intPtr(50), OutputTokens: intPtr(25), TotalTokens: intPtr(75)},
	})
	t3 := runUsageTurn(b, r, "s3", "", false, ACPTurnFinish{
		Adapter: strPtr("pi"), AdapterVersion: strPtr("0.1.9"), StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.05, Currency: "EUR"},
		Usage:       ACPTurnUsage{ModelCalls: intPtr(1)},
	})
	aFail, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || aFail == nil {
		t.Fatal(aFail, err)
	}
	if err := b.FinishACPWithObservation(t.Context(), aFail, "failed config", ACPTurnFinish{FailureKind: "config"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct{ claim, model, profileKey string }{
		{t1.ClaimID, "gpt-6.2-astra", "profile-codex-coord"},
		{t2.ClaimID, "gemini-pro-orchestrator-neon", "profile-agy-coord"},
		{t3.ClaimID, "provider/model-1", "profile-pi-coord"},
	} {
		if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model=?, profile_key=? WHERE claim_id=?`, m.model, m.profileKey, m.claim); err != nil {
			t.Fatal(err)
		}
	}
}

func assertProjectUsageSummary(t *testing.T, u UsageMetrics) {
	t.Helper()
	if u.ACPTurns != 4 {
		t.Fatalf("expected 4 ACP turns, got %+v", u)
	}
	assertIntPtr(t, "ModelCalls", u.ModelCalls.Total, 3, true)
	if u.ModelCalls.ReportedTurns != 2 || u.ModelCalls.MissingTurns != 2 || u.ModelCalls.TotalTurns != 4 {
		t.Fatalf("unexpected model calls coverage: %+v", u.ModelCalls)
	}
	assertIntPtr(t, "OutputTokens", u.OutputTokens.Total, 25, true)
	assertIntPtr(t, "ThoughtTokens", u.ThoughtTokens.Total, 0, false)
	if u.ThoughtTokens.ReportedTurns != 0 || u.ThoughtTokens.MissingTurns != 4 {
		t.Fatalf("missing usage reported as zero: %+v", u.ThoughtTokens)
	}
	if len(u.Cost.ByCurrency) != 2 || u.Cost.ByCurrency[0].Currency != "EUR" || u.Cost.ByCurrency[1].Currency != "USD" ||
		u.Cost.ReportedTurns != 3 || u.Cost.MissingTurns != 1 {
		t.Fatalf("unexpected multi-currency cost summary: %+v", u.Cost)
	}
	if u.Cost.ByCurrency[1].Overflow || u.Cost.ByCurrency[1].Total == nil || math.Abs(*u.Cost.ByCurrency[1].Total-(0.10+1e-15)) > 1e-18 {
		t.Fatalf("USD tiny delta lost: %+v", u.Cost.ByCurrency[1])
	}
}

func assertProfileFilterQueries(t *testing.T, b workBoard) {
	t.Helper()
	profileAgents, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, ProfileKey: "profile-codex-coord"})
	if err != nil {
		t.Fatal(err)
	}
	if len(profileAgents.Groups) != 1 || profileAgents.Totals.Usage.ACPTurns != 1 ||
		profileAgents.Groups[0].Key.ProfileKey == nil || *profileAgents.Groups[0].Key.ProfileKey != "profile-codex-coord" {
		t.Fatalf("unexpected profile-filtered agent metrics: %+v", profileAgents)
	}
	assertIntPtr(t, "profile.InputTokens", profileAgents.Totals.Usage.InputTokens.Total, 100, true)
	if profileAgents.Totals.Usage.InputTokens.ReportedTurns != 1 || profileAgents.Totals.Usage.InputTokens.MissingTurns != 0 {
		t.Fatalf("profile-filtered usage coverage mismatch: %+v", profileAgents.Totals.Usage.InputTokens)
	}

	unknownProfileAgents, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, ProfileKey: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	if len(unknownProfileAgents.Groups) != 1 || unknownProfileAgents.Totals.Reliability.FailedStarts != 1 ||
		unknownProfileAgents.Groups[0].Key.ProfileKey != nil {
		t.Fatalf("unexpected unknown profile_key agent metrics: %+v", unknownProfileAgents)
	}
}

func TestMetricsUsageCoverageNullabilityAndGroupedAgents(t *testing.T) {
	b := board(t)
	seedUsageAndAgentsFixture(t, b)

	rep, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project})
	if err != nil {
		t.Fatal(err)
	}
	assertProjectUsageSummary(t, rep.Usage)

	codexAgents, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, Adapter: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "codex.OutputTokens", codexAgents.Totals.Usage.OutputTokens.Total, 0, true)
	if codexAgents.Totals.Usage.OutputTokens.ReportedTurns != 1 || codexAgents.Totals.Usage.OutputTokens.MissingTurns != 0 {
		t.Fatalf("explicit zero output tokens lost: %+v", codexAgents.Totals.Usage.OutputTokens)
	}

	unknownAgents, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, Adapter: "unknown", Model: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	if len(unknownAgents.Groups) != 1 || unknownAgents.Totals.Reliability.FailedStarts != 1 {
		t.Fatalf("unexpected unknown agent group: %+v", unknownAgents)
	}
	assertIntPtr(t, "unknown.InputTokens", unknownAgents.Totals.Usage.InputTokens.Total, 0, false)
	assertProfileFilterQueries(t, b)

	var domErr *domain.Error
	if _, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: "not-a-uuid"}); !errors.As(err, &domErr) || domErr.Code != "invalid_request" {
		t.Fatalf("expected invalid_request UUID error, got %v", err)
	}
	if _, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: uuid.NewV4().String()}); !errors.As(err, &domErr) || domErr.Code != "not_found" {
		t.Fatalf("expected not_found error, got %v", err)
	}
	if _, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{Role: "invalid"}); !errors.As(err, &domErr) || domErr.Code != "invalid_request" {
		t.Fatalf("expected invalid_request role error, got %v", err)
	}
	if _, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProfileKey: "bad\nkey"}); !errors.As(err, &domErr) || domErr.Code != "invalid_request" {
		t.Fatalf("expected invalid_request profile_key error, got %v", err)
	}
	assertAgentRefLookupsAndErrors(t, b)
}

func assertAgentRefLookupsAndErrors(t *testing.T, b workBoard) {
	t.Helper()
	otherProj, _ := seedAt(t, b.Store, filepath.Join(t.TempDir(), "other-proj"))
	r := b.create()
	ca := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	c := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "ref check"})
	b.end(ca)
	rOther := b.create()

	var domErr *domain.Error
	missing := uuid.NewV4().String()
	for _, q := range []AgentMetricsQuery{
		{RequestID: missing},
		{CardID: missing},
		{ProjectID: otherProj.ID, RequestID: r},
		{RequestID: rOther, CardID: c},
		{ProjectID: otherProj.ID, CardID: c},
	} {
		if _, err := b.AgentMetrics(t.Context(), q); !errors.As(err, &domErr) || domErr.Code != "not_found" {
			t.Fatalf("expected not_found for %+v, got %v", q, err)
		}
	}

	tx, err := b.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, q := range []AgentMetricsQuery{{RequestID: r}, {CardID: c}} {
		err := verifyAgentQueryRefs(cctx, tx, q)
		if !errors.Is(err, context.Canceled) || errors.As(err, &domErr) {
			t.Fatalf("expected raw context.Canceled for %+v, got %v", q, err)
		}
	}
	_ = tx.Rollback()

	disposable := board(t)
	dr := disposable.create()
	dca := disposable.start(dr, "coordinator")
	disposable.act(dr, "coordinator", "", "start", RequestInput{})
	dc := disposable.act(dr, "coordinator", "", "add-card", RequestInput{Title: "drop ref"})
	disposable.end(dca)
	if _, err := disposable.db.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF; DROP TABLE request_cards;`); err != nil {
		t.Fatal(err)
	}
	if _, err := disposable.AgentMetrics(t.Context(), AgentMetricsQuery{CardID: dc}); err == nil || errors.As(err, &domErr) {
		t.Fatalf("expected operational error for dropped request_cards, got %v", err)
	}
	if _, err := disposable.db.ExecContext(t.Context(), `DROP TABLE work_requests;`); err != nil {
		t.Fatal(err)
	}
	if _, err := disposable.AgentMetrics(t.Context(), AgentMetricsQuery{RequestID: dr}); err == nil || errors.As(err, &domErr) {
		t.Fatalf("expected operational error for dropped work_requests, got %v", err)
	}
}

func assertRequestNotCreated(t *testing.T, s *Store, reqID string, period MetricsPeriod) {
	t.Helper()
	rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Flow.State != "not_created" {
		t.Fatalf("want state not_created for %s at %+v, got %+v", reqID, period, rep.Flow)
	}
	assertIntPtr(t, "LeadTimeMS", rep.Flow.LeadTimeMS, 0, false)
	assertIntPtr(t, "OpenElapsedMS", rep.Flow.OpenElapsedMS, 0, false)
	assertIntPtr(t, "QueueTimeTotalMS", rep.Flow.QueueTimeTotalMS, 0, false)
	assertIntPtr(t, "QueueTimeInPeriodMS", rep.Flow.QueueTimeInPeriodMS, 0, true)
	if rep.Flow.StartedAt != nil || rep.Flow.CompletedAt != nil {
		t.Fatalf("uncreated request exposed lifecycle timestamps: %+v", rep.Flow)
	}
}

func TestMetricsRequestNotCreatedAtOrAfterExclusiveTo(t *testing.T) {
	b := board(t)
	rNew := b.create()
	ca := b.start(rNew, "coordinator")
	b.act(rNew, "coordinator", "", "start", RequestInput{})
	cNew := b.act(rNew, "coordinator", "", "add-card", RequestInput{Title: "future card"})
	b.act(rNew, "coordinator", cNew, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("a", 40), Reason: "ok"})
	b.act(rNew, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok"})
	b.end(ca)
	stampRequest(t, b.Store, rNew, 50, secPtr(60), secPtr(80))
	stampCard(t, b.Store, cNew, 62)
	stampTransitions(t, b.Store, cNew, 70)

	// Legacy in_progress request with started_at=NULL created at T=50 must not pollute earlier windows.
	rLeg := b.create()
	if _, err := b.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.state','in_progress'), started_at=NULL WHERE id=?`, rLeg); err != nil {
		t.Fatal(err)
	}
	stampRequest(t, b.Store, rLeg, 50, nil, nil)

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(50), AsOf: tsAt(90)}, // exact equality To == created_at
		{From: tsPtr(0), To: tsPtr(40), AsOf: tsAt(90)}, // strictly before created_at
		{AsOf: tsAt(40)}, // AsOf < created_at
	} {
		assertRequestNotCreated(t, b.Store, rNew, period)
		assertRequestNotCreated(t, b.Store, rLeg, period)

		cRep, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cNew, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if cRep.Flow.State != "not_created" {
			t.Fatalf("want card state not_created for %+v, got %+v", period, cRep.Flow)
		}
		assertIntPtr(t, "card.LeadTimeMS", cRep.Flow.LeadTimeMS, 0, false)
		assertIntPtr(t, "card.OpenElapsedMS", cRep.Flow.OpenElapsedMS, 0, false)
		assertIntPtr(t, "card.QueueMS", cRep.Flow.QueueTimeInPeriod.TotalMS, 0, true)
		assertIntPtr(t, "card.DepMS", cRep.Flow.DependencyWaitInPeriod.TotalMS, 0, true)
		if cRep.Flow.QueueTimeInPeriod.KnownCards != 0 || cRep.Flow.QueueTimeInPeriod.UnknownCards != 0 ||
			cRep.Flow.DependencyWaitInPeriod.KnownCards != 0 || cRep.Flow.DependencyWaitInPeriod.UnknownCards != 0 {
			t.Fatalf("pre-creation card flow expected zero queue/dep counts: %+v", cRep.Flow)
		}
	}

	proj, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(50), AsOf: tsAt(90)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if proj.Flow.RequestsIncoming != 0 || proj.Flow.RequestsBacklog.Total != 0 ||
		proj.Flow.RequestQueueTimeInPeriod.TotalCount != 0 || proj.Flow.RequestQueueTimeInPeriod.UnknownCount != 0 {
		t.Fatalf("future requests leaked into [0, 50) project flow: %+v", proj.Flow)
	}
}

func assertClosedTimelineAt65(t *testing.T, s *Store, projID, reqID, cardID string, period MetricsPeriod) {
	t.Helper()
	proj, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	wantReq := RequestBacklog{Total: 1, InProgress: 1}
	if proj.Flow.RequestsBacklog != wantReq || proj.Live.Counts.OpenRequests != wantReq {
		t.Fatalf("at T65 (%+v) expected %+v, flow=%+v live=%+v", period, wantReq, proj.Flow.RequestsBacklog, proj.Live.Counts.OpenRequests)
	}
	if proj.Flow.CardsBacklog.Total != 1 || proj.Flow.CardsBacklog.ByStage["planned"] != 1 {
		t.Fatalf("at T65 (%+v) flow cards backlog=%+v", period, proj.Flow.CardsBacklog)
	}
	if proj.Live.Counts.OpenCards.Total != 1 || proj.Live.Counts.OpenCards.ByStage["planned"] != 1 {
		t.Fatalf("at T65 (%+v) live open cards=%+v", period, proj.Live.Counts.OpenCards)
	}

	reqRep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertClosedReqAt65(t, period, reqRep)

	cardRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	if cardRep.Flow.State != "planned" || cardRep.Flow.CompletedAt != nil {
		t.Fatalf("at T65 (%+v) card flow mismatch: %+v", period, cardRep.Flow)
	}
	assertIntPtr(t, "card65.LeadTimeMS", cardRep.Flow.LeadTimeMS, 0, false)
	assertIntPtr(t, "card65.OpenElapsedMS", cardRep.Flow.OpenElapsedMS, 3000, true)
	assertIntPtr(t, "card65.PlannedMS", cardRep.Flow.StageTime["planned"].TotalMS, 3000, true)
	assertIntPtr(t, "card65.QueueMS", cardRep.Flow.QueueTimeInPeriod.TotalMS, 3000, true)
}

func assertClosedReqAt65(t *testing.T, period MetricsPeriod, reqRep RequestMetricsReport) {
	t.Helper()
	if reqRep.Flow.State != "in_progress" || reqRep.Flow.CompletedAt != nil {
		t.Fatalf("at T65 (%+v) request flow mismatch: %+v", period, reqRep.Flow)
	}
	if reqRep.Flow.CardsBacklog.Total != 1 || reqRep.Flow.CardsBacklog.ByStage["planned"] != 1 {
		t.Fatalf("at T65 (%+v) request cards backlog=%+v", period, reqRep.Flow.CardsBacklog)
	}
	if len(reqRep.Cards) != 1 || reqRep.Cards[0].State != "planned" || reqRep.Cards[0].CompletedAt != nil {
		t.Fatalf("at T65 (%+v) request card summary mismatch: %+v", period, reqRep.Cards)
	}
	assertIntPtr(t, "req65.LeadTimeMS", reqRep.Flow.LeadTimeMS, 0, false)
	assertIntPtr(t, "req65.OpenElapsedMS", reqRep.Flow.OpenElapsedMS, 15000, true)
	assertIntPtr(t, "req65.Card.LeadTimeMS", reqRep.Cards[0].LeadTimeMS, 0, false)
	assertIntPtr(t, "req65.Card.OpenElapsedMS", reqRep.Cards[0].OpenElapsedMS, 3000, true)
}

func assertClosedTimelineBoundaries(t *testing.T, s *Store, projID, reqID, cardID string) {
	t.Helper()
	assertReqState := func(period MetricsPeriod, wantState string, wantTodo, wantInProg int) {
		t.Helper()
		pRep, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if pRep.Flow.RequestsBacklog.Todo != wantTodo || pRep.Flow.RequestsBacklog.InProgress != wantInProg {
			t.Fatalf("period %+v: backlog=%+v", period, pRep.Flow.RequestsBacklog)
		}
		rRep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if rRep.Flow.State != wantState {
			t.Fatalf("period %+v: request state=%q want %q", period, rRep.Flow.State, wantState)
		}
	}
	assertReqState(MetricsPeriod{AsOf: tsAt(55)}, "todo", 1, 0)
	assertReqState(MetricsPeriod{From: tsPtr(0), To: tsPtr(60), AsOf: tsAt(80)}, "todo", 1, 0)
	assertReqState(MetricsPeriod{From: tsPtr(0), To: tsPtr(60), AsOf: tsAt(60)}, "todo", 1, 0)
	assertReqState(MetricsPeriod{AsOf: tsAt(60)}, "in_progress", 0, 1)
	assertReqState(MetricsPeriod{From: tsPtr(0), To: tsPtr(80), AsOf: tsAt(80)}, "in_progress", 0, 1)
	assertReqState(MetricsPeriod{AsOf: tsAt(80)}, "done", 0, 0)

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(70), AsOf: tsAt(80)},
		{From: tsPtr(0), To: tsPtr(70), AsOf: tsAt(70)},
	} {
		pRep, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if pRep.Flow.CardsBacklog.Total != 1 || pRep.Flow.CardsBacklog.ByStage["planned"] != 1 {
			t.Fatalf("exclusive T70 backlog mismatch for %+v: %+v", period, pRep.Flow.CardsBacklog)
		}
		cRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if cRep.Flow.State != "planned" || cRep.Flow.CompletedAt != nil {
			t.Fatalf("exclusive T70 card flow mismatch for %+v: %+v", period, cRep.Flow)
		}
		assertIntPtr(t, "card70Excl.OpenElapsedMS", cRep.Flow.OpenElapsedMS, 8000, true)
		assertIntPtr(t, "card70Excl.LeadTimeMS", cRep.Flow.LeadTimeMS, 0, false)
	}

	cDone70, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, Period: MetricsPeriod{AsOf: tsAt(70)}})
	if err != nil {
		t.Fatal(err)
	}
	if cDone70.Flow.State != "done" || cDone70.Flow.CompletedAt == nil {
		t.Fatalf("inclusive T70 expected done card, got %+v", cDone70.Flow)
	}
	assertIntPtr(t, "card70Incl.LeadTimeMS", cDone70.Flow.LeadTimeMS, 8000, true)
}

func assertLegacyHistoricalAt65(t *testing.T) {
	b := board(t)

	// 1) Legacy done request without started_at (completed T80) -> unknown at T65.
	rLegDone := b.create()
	ca1 := b.start(rLegDone, "coordinator")
	b.act(rLegDone, "coordinator", "", "start", RequestInput{})
	cFuture := b.act(rLegDone, "coordinator", "", "add-card", RequestInput{Title: "leg future trans"})
	b.act(rLegDone, "coordinator", cFuture, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("a", 40), Reason: "ok"})
	cMid := b.act(rLegDone, "coordinator", "", "add-card", RequestInput{Title: "leg mid trans"})
	b.act(rLegDone, cMid, cMid, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rLegDone, "coordinator", cMid, "move", RequestInput{State: "done", ExpectedVersion: 2, Revision: strings.Repeat("b", 40), Reason: "ok"})
	b.act(rLegDone, "coordinator", "", "close", RequestInput{
		Revision:     strings.Repeat("b", 40),
		Verification: "ok",
		CardVersions: []string{cFuture + "@2", cMid + "@3"},
	})
	b.end(ca1)
	stampRequest(t, b.Store, rLegDone, 50, nil, secPtr(80))
	stampTransitions(t, b.Store, cFuture, 70)
	stampTransitions(t, b.Store, cMid, 60, 70)
	if _, err := b.db.ExecContext(t.Context(), `UPDATE work_requests SET started_at=NULL WHERE id=?`, rLegDone); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE request_cards SET created_at=NULL WHERE id IN (?,?)`, cFuture, cMid); err != nil {
		t.Fatal(err)
	}

	// 2) Legacy open in_progress request without started_at + no-transition legacy card.
	rLegOpen := b.create()
	ca2 := b.start(rLegOpen, "coordinator")
	b.act(rLegOpen, "coordinator", "", "start", RequestInput{})
	cNoTrans := b.act(rLegOpen, "coordinator", "", "add-card", RequestInput{Title: "leg no trans"})
	b.end(ca2)
	stampRequest(t, b.Store, rLegOpen, 50, nil, nil)
	if _, err := b.db.ExecContext(t.Context(), `UPDATE work_requests SET started_at=NULL WHERE id=?`, rLegOpen); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE request_cards SET created_at=NULL WHERE id=?`, cNoTrans); err != nil {
		t.Fatal(err)
	}

	proj, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: MetricsPeriod{AsOf: tsAt(65)}})
	if err != nil {
		t.Fatal(err)
	}
	if proj.Flow.RequestsBacklog != (RequestBacklog{Total: 2, InProgress: 1, UnknownState: 1}) {
		t.Fatalf("legacy non-strict request backlog mismatch at T65: %+v", proj.Flow.RequestsBacklog)
	}
	if proj.Flow.CardsBacklog.Total != 2 || proj.Flow.CardsBacklog.ByStage["development"] != 1 ||
		proj.Flow.CardsBacklog.ByStage["planned"] != 1 || proj.Flow.CardsBacklog.UnknownCreatedAtCards != 2 ||
		proj.Flow.CardsBacklog.UnknownExistenceCards != 1 {
		t.Fatalf("legacy non-strict card backlog mismatch at T65: %+v", proj.Flow.CardsBacklog)
	}

	assertState := func(reqID string, period MetricsPeriod, want string) {
		t.Helper()
		r, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if r.Flow.State != want {
			t.Fatalf("req %s period %+v: got %q want %q", reqID, period, r.Flow.State, want)
		}
	}
	assertCardState := func(cardID string, period MetricsPeriod, want string) {
		t.Helper()
		c, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, Period: period})
		if err != nil {
			t.Fatal(err)
		}
		if c.Flow.State != want {
			t.Fatalf("card %s period %+v: got %q want %q", cardID, period, c.Flow.State, want)
		}
	}

	assertState(rLegDone, MetricsPeriod{AsOf: tsAt(65)}, "unknown")
	assertState(rLegDone, MetricsPeriod{AsOf: tsAt(80)}, "done")
	assertState(rLegOpen, MetricsPeriod{AsOf: tsAt(65)}, "in_progress")
	assertState(rLegOpen, MetricsPeriod{From: tsPtr(0), To: tsPtr(65), AsOf: tsAt(80)}, "unknown")

	assertCardState(cFuture, MetricsPeriod{AsOf: tsAt(65)}, "unknown")
	assertCardState(cMid, MetricsPeriod{AsOf: tsAt(65)}, "development")
	assertCardState(cNoTrans, MetricsPeriod{AsOf: tsAt(65)}, "planned")
	assertCardState(cNoTrans, MetricsPeriod{From: tsPtr(0), To: tsPtr(65), AsOf: tsAt(80)}, "unknown")
}

func TestMetricsBacklogAndCardFlowRespectAsOfAndExclusiveTo(t *testing.T) {
	b := board(t)
	rNew := b.create()
	ca := b.start(rNew, "coordinator")
	b.act(rNew, "coordinator", "", "start", RequestInput{})
	cNew := b.act(rNew, "coordinator", "", "add-card", RequestInput{Title: "timeline card"})
	b.act(rNew, "coordinator", cNew, "move", RequestInput{State: "done", ExpectedVersion: 1, Revision: strings.Repeat("a", 40), Reason: "ok"})
	b.act(rNew, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok"})
	b.end(ca)
	stampRequest(t, b.Store, rNew, 50, secPtr(60), secPtr(80))
	stampCard(t, b.Store, cNew, 62)
	stampTransitions(t, b.Store, cNew, 70)

	assertClosedTimelineAt65(t, b.Store, b.project, rNew, cNew, MetricsPeriod{AsOf: tsAt(65)})
	assertClosedTimelineAt65(t, b.Store, b.project, rNew, cNew, MetricsPeriod{From: tsPtr(0), To: tsPtr(75), AsOf: tsAt(65)})
	assertClosedTimelineBoundaries(t, b.Store, b.project, rNew, cNew)
	t.Run("legacy_rows", assertLegacyHistoricalAt65)
}

func runMetricsBehindWriter[T any](t *testing.T, db *sql.DB, writeFn func(*sql.Tx) time.Time, readFn func() (T, error)) (time.Time, T) {
	t.Helper()
	wtx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()
	started := make(chan struct{})
	type res struct {
		val T
		err error
	}
	done := make(chan res, 1)
	go func() {
		close(started)
		v, err := readFn()
		done <- res{val: v, err: err}
	}()
	<-started
	time.Sleep(25 * time.Millisecond)
	select {
	case r := <-done:
		t.Fatalf("metrics read returned before writer commit: %+v %v", r.val, r.err)
	default:
	}
	writtenAt := writeFn(wtx)
	if err := wtx.Commit(); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	return writtenAt, r.val
}

func assertRunningSnapshotWindow(t *testing.T, label, rawAsOf string, promptAt time.Time, running []LiveRunningItem) {
	t.Helper()
	asOf, err := time.Parse(time.RFC3339Nano, rawAsOf)
	if err != nil {
		t.Fatal(err)
	}
	if asOf.Before(promptAt) {
		t.Fatalf("%s as_of %s precedes prompt_started_at %s", label, asOf, promptAt)
	}
	if len(running) != 1 || running[0].TurnPhase != "running" {
		t.Fatalf("%s unexpected live running items: %+v", label, running)
	}
	item := running[0]
	if item.PromptStartedAt == nil || *item.PromptStartedAt != promptAt.Format(time.RFC3339Nano) {
		t.Fatalf("%s prompt_started_at mismatch: got %v want %s", label, item.PromptStartedAt, promptAt.Format(time.RFC3339Nano))
	}
	if item.PromptElapsedMS == nil || *item.PromptElapsedMS < 0 {
		t.Fatalf("%s expected non-negative prompt_elapsed_ms: %+v", label, item)
	}
}

func TestMetricsDefaultAsOfWaitsForSnapshot(t *testing.T) {
	b := board(t)
	reqID := b.create()
	ca := b.start(reqID, "coordinator")
	b.act(reqID, "coordinator", "", "start", RequestInput{})
	cardID := b.act(reqID, "coordinator", "", "add-card", RequestInput{Title: "snapshot wait"})
	b.end(ca)

	devClaim := b.start(reqID, cardID)
	promptAt, projRep := runMetricsBehindWriter(t, b.db, func(wtx *sql.Tx) time.Time {
		time.Sleep(5 * time.Millisecond)
		ts := time.Now().UTC()
		if _, err := wtx.ExecContext(t.Context(),
			`UPDATE acp_assignments SET phase='running' WHERE request_id=? AND participant=?`,
			reqID, cardID); err != nil {
			t.Fatal(err)
		}
		if _, err := wtx.ExecContext(t.Context(),
			`UPDATE acp_turns SET phase='running', prompt_started_at=? WHERE claim_id=?`,
			ts.Format(time.RFC3339Nano), devClaim.Claim); err != nil {
			t.Fatal(err)
		}
		return ts
	}, func() (ProjectMetricsReport, error) {
		return b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project})
	})
	assertRunningSnapshotWindow(t, "ProjectMetrics", projRep.Window.AsOf, promptAt, projRep.Live.Running)
	if projRep.Effort.Developer.PromptKnownTurns != 1 {
		t.Fatalf("ProjectMetrics missed concurrent prompt effort: %+v", projRep.Effort.Developer)
	}

	bumpPrompt := func(wtx *sql.Tx) time.Time {
		time.Sleep(5 * time.Millisecond)
		ts := time.Now().UTC()
		if _, err := wtx.ExecContext(t.Context(),
			`UPDATE acp_turns SET prompt_started_at=? WHERE claim_id=?`,
			ts.Format(time.RFC3339Nano), devClaim.Claim); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	reqPromptAt, reqRep := runMetricsBehindWriter(t, b.db, bumpPrompt, func() (RequestMetricsReport, error) {
		return b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID})
	})
	assertRunningSnapshotWindow(t, "RequestMetrics", reqRep.Window.AsOf, reqPromptAt, reqRep.Live.Running)

	cardPromptAt, cardRep := runMetricsBehindWriter(t, b.db, bumpPrompt, func() (CardMetricsReport, error) {
		return b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID})
	})
	assertRunningSnapshotWindow(t, "CardMetrics", cardRep.Window.AsOf, cardPromptAt, cardRep.Live.Running)

	agentClaimAt, agentRep := runMetricsBehindWriter(t, b.db, func(wtx *sql.Tx) time.Time {
		time.Sleep(5 * time.Millisecond)
		ts := time.Now().UTC()
		if _, err := wtx.ExecContext(t.Context(),
			`UPDATE acp_turns SET claimed_at=?, prompt_started_at=? WHERE claim_id=?`,
			ts.Format(time.RFC3339Nano), ts.Add(time.Millisecond).Format(time.RFC3339Nano), devClaim.Claim); err != nil {
			t.Fatal(err)
		}
		return ts.Add(time.Millisecond)
	}, func() (AgentMetricsReport, error) {
		return b.AgentMetrics(t.Context(), AgentMetricsQuery{CardID: cardID})
	})
	if agentAsOf, err := time.Parse(time.RFC3339Nano, agentRep.Window.AsOf); err != nil || agentAsOf.Before(agentClaimAt) {
		t.Fatalf("AgentMetrics as_of %s precedes committed turn %s (err=%v)", agentRep.Window.AsOf, agentClaimAt, err)
	}
	if agentRep.Totals.Effort.ClaimedTurns != 1 || agentRep.Totals.Effort.OpenTurns != 1 {
		t.Fatalf("AgentMetrics effort missed concurrent turn: %+v", agentRep.Totals.Effort)
	}
}

func setupQueuedDirectedCase(t *testing.T, s *Store) (projID, rDir, cWork string) {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-dir"))
	b := workBoard{t, s, p.ID}
	rDir = b.create()
	ca := b.start(rDir, "coordinator")
	b.act(rDir, "coordinator", "", "start", RequestInput{})
	cWork = b.act(rDir, "coordinator", "", "add-card", RequestInput{Title: "work then directed"})
	b.end(ca)
	mWorkDir := b.act(rDir, "owner", "", "message", RequestInput{Recipient: cWork, Text: "ping 1"})
	mCoord1 := b.act(rDir, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "ping 1"})
	mCoord2 := b.act(rDir, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "ping 2"})
	stampRequest(t, s, rDir, 0, secPtr(5), nil)
	stampTurnTimes(t, s, ca.Claim, 1, secPtr(2), secPtr(15), nil, nil)
	stampCard(t, s, cWork, 10)
	stampMessage(t, s, mWorkDir, 20)
	stampMessage(t, s, mCoord1, 25)
	stampMessage(t, s, mCoord2, 35)
	return p.ID, rDir, cWork
}

func setupQueuedBlockedCase(t *testing.T, s *Store) (projID, rBlk, cBlk string) {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-blk"))
	b := workBoard{t, s, p.ID}
	rBlk = b.create()
	cb := b.start(rBlk, "coordinator")
	b.act(rBlk, "coordinator", "", "start", RequestInput{})
	cBlk = b.act(rBlk, "coordinator", "", "add-card", RequestInput{Title: "blocked sibling"})
	if err := b.FinishACPWithObservation(t.Context(), cb, "wire error", ACPTurnFinish{FailureKind: "wire_error"}); err != nil {
		t.Fatal(err)
	}
	mUnblk := b.act(rBlk, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "unblock"})
	cb2 := b.start(rBlk, "coordinator")
	b.act(rBlk, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "resumed"})
	b.end(cb2)
	stampRequest(t, s, rBlk, 0, secPtr(5), nil)
	stampCard(t, s, cBlk, 12)
	stampTurnTimes(t, s, cb.Claim, 1, secPtr(2), secPtr(20), nil, secPtr(30))
	stampMessage(t, s, mUnblk, 30)
	stampTurnTimes(t, s, cb2.Claim, 32, secPtr(33), secPtr(34), nil, nil)
	return p.ID, rBlk, cBlk
}

func setupQueuedDecisionCase(t *testing.T, s *Store) (projID, rDec string) {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-dec"))
	b := workBoard{t, s, p.ID}
	rDec = b.create()
	cd := b.start(rDec, "coordinator")
	b.act(rDec, "coordinator", "", "start", RequestInput{})
	cDec := b.act(rDec, "coordinator", "", "add-card", RequestInput{Title: "dec wait"})
	dec := b.act(rDec, "coordinator", "", "ask", RequestInput{Question: "q", Scope: "s", Options: []string{"a", "b"}, Recommendation: "a"})
	b.end(cd)
	devDec := b.start(rDec, cDec)
	b.act(rDec, cDec, cDec, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rDec, cDec, cDec, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("d", 40)})
	b.end(devDec)
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: rDec, Actor: "owner", DecisionID: dec, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "a"}); err != nil {
		t.Fatal(err)
	}
	stampRequest(t, s, rDec, 0, secPtr(5), nil)
	stampTurnTimes(t, s, cd.Claim, 1, secPtr(2), secPtr(15), nil, nil)
	stampCard(t, s, cDec, 10)
	stampTurnTimes(t, s, devDec.Claim, 16, secPtr(17), secPtr(20), nil, nil)
	stampTransitions(t, s, cDec, 18, 20)
	stampDecision(t, s, dec, 12, secPtr(35))
	return p.ID, rDec
}

func setupQueuedLegacyNilCase(t *testing.T, s *Store) (projID, rLeg, cLeg string) {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-leg"))
	b := workBoard{t, s, p.ID}
	rLeg = b.create()
	cl := b.start(rLeg, "coordinator")
	b.act(rLeg, "coordinator", "", "start", RequestInput{})
	cLeg = b.act(rLeg, "coordinator", "", "add-card", RequestInput{Title: "legacy nil created"})
	b.end(cl)
	stampRequest(t, s, rLeg, 0, secPtr(5), nil)
	stampTurnTimes(t, s, cl.Claim, 1, secPtr(2), secPtr(10), nil, nil)
	if _, err := s.db.ExecContext(t.Context(), `UPDATE request_cards SET created_at=NULL WHERE id=?`, cLeg); err != nil {
		t.Fatal(err)
	}
	return p.ID, rLeg, cLeg
}

func queuedByParticipant(t *testing.T, s *Store, projID string, asOfSec int64) map[string]LiveQueuedItem {
	t.Helper()
	rep, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projID, Period: MetricsPeriod{AsOf: tsAt(asOfSec)}})
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]LiveQueuedItem, len(rep.Live.Queued))
	for _, item := range rep.Live.Queued {
		out[item.RequestID+":"+item.Participant] = item
	}
	return out
}

func TestMetricsQueuedSinceContinuousEligibilityAndSuppressors(t *testing.T) {
	s := openTest(t)
	pDir, rDir, cWork := setupQueuedDirectedCase(t, s)
	pBlk, rBlk, cBlk := setupQueuedBlockedCase(t, s)
	pDec, rDec := setupQueuedDecisionCase(t, s)
	pLeg, rLeg, cLeg := setupQueuedLegacyNilCase(t, s)

	dirQueued := queuedByParticipant(t, s, pDir, 40)
	assertQueuedAt(t, "cWork", dirQueued[rDir+":"+cWork], 10)
	assertQueuedAt(t, "coordDir", dirQueued[rDir+":coordinator"], 25)

	blkQueued := queuedByParticipant(t, s, pBlk, 40)
	assertQueuedAt(t, "cBlk", blkQueued[rBlk+":"+cBlk], 30)

	decQueued := queuedByParticipant(t, s, pDec, 40)
	assertQueuedAt(t, "coordDec", decQueued[rDec+":coordinator"], 35)

	legQueued := queuedByParticipant(t, s, pLeg, 40)
	if item, ok := legQueued[rLeg+":"+cLeg]; !ok || item.QueuedSince != nil || item.ElapsedMS != nil {
		t.Fatalf("expected nil queued_since for legacy card without created_at, got %+v (ok=%v)", item, ok)
	}
}

func assertQueuedAt(t *testing.T, label string, item LiveQueuedItem, wantSinceSec int64) {
	t.Helper()
	wantStr := tsStr(wantSinceSec)
	wantEl := (40 - wantSinceSec) * 1000
	if item.QueuedSince == nil || *item.QueuedSince != wantStr {
		t.Fatalf("%s: want queued_since=%s, got %+v", label, wantStr, item)
	}
	assertIntPtr(t, label+".ElapsedMS", item.ElapsedMS, wantEl, true)
}

func seedUsageOverflowFixture(t *testing.T, b workBoard) {
	t.Helper()
	r := b.create()
	t1 := runUsageTurn(b, r, "s1", "", false, ACPTurnFinish{
		Adapter: strPtr("codex"), StopReason: strPtr("end_turn"), PromptFinished: true,
		ExplicitTurnCost: true,
		Usage: ACPTurnUsage{
			InputTokens:  intPtr(math.MaxInt64 - 5),
			OutputTokens: intPtr(100),
			Cost:         &ACPTurnCost{Amount: 1e300, Currency: "USD"},
		},
	})
	t2 := runUsageTurn(b, r, "s2", "", false, ACPTurnFinish{
		Adapter: strPtr("codex"), StopReason: strPtr("end_turn"), PromptFinished: true,
		ExplicitTurnCost: true,
		Usage: ACPTurnUsage{
			InputTokens:  intPtr(5),
			OutputTokens: intPtr(math.MaxInt64),
			Cost:         &ACPTurnCost{Amount: 5e299, Currency: "USD"},
		},
	})
	t3 := runUsageTurn(b, r, "s3", "", false, ACPTurnFinish{
		Adapter: strPtr("agy"), StopReason: strPtr("end_turn"), PromptFinished: true,
		ExplicitTurnCost: true,
		Usage: ACPTurnUsage{
			InputTokens: intPtr(1),
			Cost:        &ACPTurnCost{Amount: 1e308, Currency: "USD"},
		},
	})
	t4 := runUsageTurn(b, r, "s4", "", false, ACPTurnFinish{
		Adapter: strPtr("agy"), StopReason: strPtr("end_turn"), PromptFinished: true,
		ExplicitTurnCost: true,
		Usage: ACPTurnUsage{
			Cost: &ACPTurnCost{Amount: 1e308, Currency: "USD"},
		},
	})
	t5 := runUsageTurn(b, r, "s5", "", false, ACPTurnFinish{
		Adapter: strPtr("pi"), StopReason: strPtr("end_turn"), PromptFinished: true,
		ExplicitTurnCost: true,
		Usage: ACPTurnUsage{
			Cost: &ACPTurnCost{Amount: 0.25, Currency: "EUR"},
		},
	})
	for _, claim := range []string{t1.ClaimID, t2.ClaimID} {
		if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model='gpt-6.2-astra' WHERE claim_id=?`, claim); err != nil {
			t.Fatal(err)
		}
	}
	for _, claim := range []string{t3.ClaimID, t4.ClaimID} {
		if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model='gemini-pro-orchestrator-neon' WHERE claim_id=?`, claim); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model='provider/model-1' WHERE claim_id=?`, t5.ClaimID); err != nil {
		t.Fatal(err)
	}
}

func assertProjectOverflowCosts(t *testing.T, cost UsageCostSummary) {
	t.Helper()
	if len(cost.ByCurrency) != 2 {
		t.Fatalf("expected EUR and USD entries, got %+v", cost.ByCurrency)
	}
	eur := cost.ByCurrency[0]
	usd := cost.ByCurrency[1]
	if eur.Currency != "EUR" || eur.Overflow || eur.Total == nil || *eur.Total != 0.25 || eur.ReportedTurns != 1 {
		t.Fatalf("EUR should remain representable: %+v", eur)
	}
	if usd.Currency != "USD" || !usd.Overflow || usd.Total != nil || usd.ReportedTurns != 4 {
		t.Fatalf("USD should signal overflow with nil Total: %+v", usd)
	}
}

func assertProjectOverflowReport(t *testing.T, rep ProjectMetricsReport) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("overflow report failed json.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"overflow":true`) {
		t.Fatalf("expected overflow flag in JSON: %s", raw)
	}
	if !rep.Usage.InputTokens.Overflow || rep.Usage.InputTokens.Total != nil ||
		rep.Usage.InputTokens.ReportedTurns != 3 || rep.Usage.InputTokens.MissingTurns != 2 || rep.Usage.InputTokens.TotalTurns != 5 {
		t.Fatalf("unexpected project input token overflow: %+v", rep.Usage.InputTokens)
	}
	if !rep.Usage.OutputTokens.Overflow || rep.Usage.OutputTokens.Total != nil || rep.Usage.OutputTokens.ReportedTurns != 2 {
		t.Fatalf("unexpected project output token overflow: %+v", rep.Usage.OutputTokens)
	}
	assertProjectOverflowCosts(t, rep.Usage.Cost)
}

func assertCodexOverflowBoundary(t *testing.T, b workBoard) {
	t.Helper()
	codex, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, Adapter: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if codex.Totals.Usage.InputTokens.Overflow || codex.Totals.Usage.InputTokens.Total == nil || *codex.Totals.Usage.InputTokens.Total != math.MaxInt64 {
		t.Fatalf("exact MaxInt64 sum should stay representable: %+v", codex.Totals.Usage.InputTokens)
	}
	if !codex.Totals.Usage.OutputTokens.Overflow || codex.Totals.Usage.OutputTokens.Total != nil {
		t.Fatalf("codex output tokens should overflow: %+v", codex.Totals.Usage.OutputTokens)
	}
	if len(codex.Groups) != 1 || len(codex.Groups[0].Usage.Cost.ByCurrency) != 1 {
		t.Fatalf("unexpected codex group cost: %+v", codex.Groups)
	}
	codexUSD := codex.Groups[0].Usage.Cost.ByCurrency[0]
	if codexUSD.Overflow || codexUSD.Total == nil || math.Abs(*codexUSD.Total-1.5e300) > 1e290 {
		t.Fatalf("representable 1.5e300 USD lost: %+v", codexUSD)
	}
}

func TestMetricsUsageOverflowAndRepresentableExtremes(t *testing.T) {
	b := board(t)
	seedUsageOverflowFixture(t, b)

	rep, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project})
	if err != nil {
		t.Fatal(err)
	}
	assertProjectOverflowReport(t, rep)
	assertCodexOverflowBoundary(t, b)
}
