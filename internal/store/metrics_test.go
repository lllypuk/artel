package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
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
	old.sql(`UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?`, rDone)
	old.legacyAction(rDone, "coordinator", "", "start", RequestInput{})
	cDone := old.legacyAction(rDone, "coordinator", "", "add-card", RequestInput{Title: "legacy done card"})
	old.legacyAction(rDone, cDone, cDone, "move", RequestInput{State: "development", ExpectedVersion: 1})
	old.legacyAction(rDone, cDone, cDone, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	old.legacyAction(rDone, "coordinator", cDone, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"})
	old.legacyAction(rDone, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok", Summary: "ok"})
	stampRequest(t, s, rDone, 0, nil, secPtr(60))
	stampTransitions(t, s, cDone, 10, 20, 50)

	rOpen := old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: p.ID, Goal: "legacy open"})
	old.sql(`UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?`, rOpen)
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
	b.act(r, "coordinator", c1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
	b.end(coord2)

	dev2 := b.start(r, c2)
	b.act(r, c2, c2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, c2, c2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
	b.end(dev2)

	coord3 := b.start(r, "coordinator")
	b.act(r, "coordinator", c2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
	b.act(r, "coordinator", "", "close", RequestInput{
		Revision: strings.Repeat("b", 40), Verification: "ok", Summary: "ok",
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
	stampTransitions(t, b.Store, c1, 20, 50, 60, 100)
	stampCard(t, b.Store, c2, 10)
	stampTransitions(t, b.Store, c2, 70, 90, 95, 100)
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
	r, c1, c2 := setupClippingFixture(t, b)
	assertPeriodSplitAndAgentEffort(t, b)
	assertPromptOverlapNormalBoundaries(t, b, c1)
	assertZeroDurationNormalPromptOverlap(t)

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
	assertIntPtr(t, "c2.LeadTimeMS", c2Rep.Flow.LeadTimeMS, 90000, true)
	assertIntPtr(t, "c2.PlannedMS", c2Rep.Flow.StageTime["planned"].TotalMS, 60000, true)
	assertIntPtr(t, "c2.DepWaitMS", c2Rep.Flow.DependencyWaitInPeriod.TotalMS, 50000, true)
	assertIntPtr(t, "c2.QueueMS", c2Rep.Flow.QueueTimeInPeriod.TotalMS, 10000, true)
	assertIntPtr(t, "c2.DeveloperEffort", c2Rep.DeveloperEffort.TotalMS, 18000, true)
	if c2Rep.DeveloperEffort.ClaimedTurns != 1 {
		t.Fatalf("unexpected c2 turn count: %+v", c2Rep.DeveloperEffort)
	}
}

func assertEffortCounts(t *testing.T, label string, m EffortMetric, claimed, overlap, knownDur, unkDur, setupKnown, setupUnk, promptKnown, promptUnk int) {
	t.Helper()
	if m.ClaimedTurns != claimed || m.OverlappingTurns != overlap ||
		m.KnownDurationTurns != knownDur || m.UnknownDurationTurns != unkDur ||
		m.SetupKnownTurns != setupKnown || m.SetupUnknownTurns != setupUnk ||
		m.PromptKnownTurns != promptKnown || m.PromptUnknownTurns != promptUnk {
		t.Fatalf("%s: got counts %+v, want claimed=%d overlap=%d knownDur=%d unkDur=%d setup=%d/%d prompt=%d/%d",
			label, m, claimed, overlap, knownDur, unkDur, setupKnown, setupUnk, promptKnown, promptUnk)
	}
}

func assertPromptOverlapNormalBoundaries(t *testing.T, b workBoard, c1 string) {
	t.Helper()
	// dev1 on c1 has claimed=25, prompt=30, ended=50.
	beforePrompt, err := b.CardMetrics(t.Context(), CardMetricsQuery{
		CardID: c1, Period: MetricsPeriod{From: tsPtr(25), To: tsPtr(28), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "dev1[25,28)", beforePrompt.DeveloperEffort, 1, 1, 1, 0, 1, 0, 0, 0)
	assertIntPtr(t, "dev1[25,28).TotalMS", beforePrompt.DeveloperEffort.TotalMS, 3000, true)
	assertIntPtr(t, "dev1[25,28).SetupMS", beforePrompt.DeveloperEffort.SetupMS, 3000, true)
	assertIntPtr(t, "dev1[25,28).PromptMS", beforePrompt.DeveloperEffort.PromptMS, 0, true)

	atPromptStart, err := b.CardMetrics(t.Context(), CardMetricsQuery{
		CardID: c1, Period: MetricsPeriod{From: tsPtr(25), To: tsPtr(30), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "dev1[25,30)", atPromptStart.DeveloperEffort, 1, 1, 1, 0, 1, 0, 0, 0)
	assertIntPtr(t, "dev1[25,30).TotalMS", atPromptStart.DeveloperEffort.TotalMS, 5000, true)
	assertIntPtr(t, "dev1[25,30).SetupMS", atPromptStart.DeveloperEffort.SetupMS, 5000, true)
	assertIntPtr(t, "dev1[25,30).PromptMS", atPromptStart.DeveloperEffort.PromptMS, 0, true)

	agentAtStart, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{
		ProjectID: b.project, CardID: c1, Role: "developer",
		Period: MetricsPeriod{From: tsPtr(25), To: tsPtr(30), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "agentDev1[25,30)", agentAtStart.Totals.Effort, 1, 1, 1, 0, 1, 0, 0, 0)
	assertIntPtr(t, "agentDev1[25,30).PromptMS", agentAtStart.Totals.Effort.PromptMS, 0, true)

	promptOnly, err := b.CardMetrics(t.Context(), CardMetricsQuery{
		CardID: c1, Period: MetricsPeriod{From: tsPtr(30), To: tsPtr(50), AsOf: tsAt(110)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "dev1[30,50)", promptOnly.DeveloperEffort, 0, 1, 1, 0, 0, 0, 1, 0)
	assertIntPtr(t, "dev1[30,50).SetupMS", promptOnly.DeveloperEffort.SetupMS, 0, true)
	assertIntPtr(t, "dev1[30,50).PromptMS", promptOnly.DeveloperEffort.PromptMS, 20000, true)
}

func assertZeroDurationNormalPromptOverlap(t *testing.T) {
	t.Helper()
	b := board(t)
	r := b.create()
	ca := b.start(r, "coordinator")
	b.end(ca)
	stampTurnTimes(t, b.Store, ca.Claim, 0, secPtr(10), secPtr(10), nil, nil)

	beforeEnd, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: r, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(10), AsOf: tsAt(20)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "zeroNormal[0,10)", beforeEnd.Effort.Coordinator, 1, 1, 1, 0, 1, 0, 0, 0)
	assertIntPtr(t, "zeroNormal[0,10).SetupMS", beforeEnd.Effort.Coordinator.SetupMS, 10000, true)
	assertIntPtr(t, "zeroNormal[0,10).PromptMS", beforeEnd.Effort.Coordinator.PromptMS, 0, true)

	containsZero, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: r, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(15), AsOf: tsAt(20)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "zeroNormal[0,15)", containsZero.Effort.Coordinator, 1, 1, 1, 0, 1, 0, 1, 0)
	assertIntPtr(t, "zeroNormal[0,15).SetupMS", containsZero.Effort.Coordinator.SetupMS, 10000, true)
	assertIntPtr(t, "zeroNormal[0,15).PromptMS", containsZero.Effort.Coordinator.PromptMS, 0, true)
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
	rClean = b.createLegacy()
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
	seedLegacyCardTransition(b, rClean, "coordinator", cDirect, "done", strings.Repeat("3", 40), "direct")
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
		Revision: strings.Repeat("4", 40), Verification: "ok", Summary: "ok",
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

	rDec := b.createLegacy()
	cDec := b.start(rDec, "coordinator")
	b.act(rDec, "coordinator", "", "start", RequestInput{})
	cardDec := b.act(rDec, "coordinator", "", "add-card", RequestInput{Title: "dec card"})
	dec := b.act(rDec, "coordinator", "", "ask", RequestInput{Question: "q", Scope: "s", Options: []string{"x", "y"}, Recommendation: "x"})
	b.end(cDec)
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: rDec, Actor: "owner", DecisionID: dec, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "x"}); err != nil {
		t.Fatal(err)
	}
	cDec = b.start(rDec, "coordinator")
	seedLegacyCardTransition(b, rDec, "coordinator", cardDec, "done", strings.Repeat("5", 40), "done")
	b.act(rDec, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("5", 40), Verification: "ok", Summary: "ok"})
	b.end(cDec)
	stampRequest(t, b.Store, rDec, 14, secPtr(15), secPtr(60))
	stampCard(t, b.Store, cardDec, 15)
	stampDecision(t, b.Store, dec, 15, secPtr(50))
	stampTransitions(t, b.Store, cardDec, 55)

	rRel := b.createLegacy()
	relNow := time.Now().UTC()
	b.SetACPClock(func() time.Time { return relNow })
	setupCrash, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || setupCrash == nil || setupCrash.RequestID != rRel {
		t.Fatalf("expected setup claim for rRel, got %+v %v", setupCrash, err)
	}
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	relNow = relNow.Add(DefaultACPSetupRetryDelay)
	runCrash := b.start(rRel, "coordinator")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	unblockMsg := b.act(rRel, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "resume after crash"})
	extraMsg := b.act(rRel, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "check log too"})
	afterUnblock := b.start(rRel, "coordinator")
	b.act(rRel, "coordinator", "", "start", RequestInput{})
	cardRel := b.act(rRel, "coordinator", "", "add-card", RequestInput{Title: "rel card"})
	seedLegacyCardTransition(b, rRel, "coordinator", cardRel, "done", strings.Repeat("6", 40), "done")
	b.act(rRel, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("6", 40), Verification: "ok", Summary: "ok"})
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
	assertReconciledPromptOverlapBoundaries(t, b, ids.rRel)
	assertZeroDurationReconciledPromptOverlap(t)
}

func assertReconciledPromptOverlapBoundaries(t *testing.T, b workBoard, rRel string) {
	t.Helper()
	// runCrash on rRel has claimed=23, prompt=25, reconciled=28, ended=nil.
	setupOnly, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: rRel, Period: MetricsPeriod{From: tsPtr(23), To: tsPtr(24), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "reconciled[23,24)", setupOnly.Effort.Coordinator, 1, 1, 0, 1, 1, 0, 0, 0)
	assertIntPtr(t, "reconciled[23,24).TotalMS", setupOnly.Effort.Coordinator.TotalMS, 0, false)
	assertIntPtr(t, "reconciled[23,24).WallClockActiveMS", setupOnly.Effort.Coordinator.WallClockActiveMS, 0, false)
	assertIntPtr(t, "reconciled[23,24).SetupMS", setupOnly.Effort.Coordinator.SetupMS, 1000, true)
	assertIntPtr(t, "reconciled[23,24).PromptMS", setupOnly.Effort.Coordinator.PromptMS, 0, true)

	atPromptStart, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: rRel, Period: MetricsPeriod{From: tsPtr(23), To: tsPtr(25), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "reconciled[23,25)", atPromptStart.Effort.Coordinator, 1, 1, 0, 1, 1, 0, 0, 0)
	assertIntPtr(t, "reconciled[23,25).TotalMS", atPromptStart.Effort.Coordinator.TotalMS, 0, false)
	assertIntPtr(t, "reconciled[23,25).WallClockActiveMS", atPromptStart.Effort.Coordinator.WallClockActiveMS, 0, false)
	assertIntPtr(t, "reconciled[23,25).SetupMS", atPromptStart.Effort.Coordinator.SetupMS, 2000, true)
	assertIntPtr(t, "reconciled[23,25).PromptMS", atPromptStart.Effort.Coordinator.PromptMS, 0, true)

	promptOnly, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: rRel, Period: MetricsPeriod{From: tsPtr(25), To: tsPtr(28), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "reconciled[25,28)", promptOnly.Effort.Coordinator, 0, 1, 0, 1, 0, 0, 0, 1)
	assertIntPtr(t, "reconciled[25,28).TotalMS", promptOnly.Effort.Coordinator.TotalMS, 0, false)
	assertIntPtr(t, "reconciled[25,28).SetupMS", promptOnly.Effort.Coordinator.SetupMS, 0, true)
	assertIntPtr(t, "reconciled[25,28).PromptMS", promptOnly.Effort.Coordinator.PromptMS, 0, false)
}

func assertZeroDurationReconciledPromptOverlap(t *testing.T) {
	t.Helper()
	b := board(t)
	r := b.create()
	ca := b.start(r, "coordinator")
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	stampTurnTimes(t, b.Store, ca.Claim, 10, secPtr(15), nil, secPtr(15), nil)

	beforeEnd, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: r, Period: MetricsPeriod{From: tsPtr(10), To: tsPtr(15), AsOf: tsAt(20)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "zeroReconciled[10,15)", beforeEnd.Effort.Coordinator, 1, 1, 0, 1, 1, 0, 0, 0)
	assertIntPtr(t, "zeroReconciled[10,15).SetupMS", beforeEnd.Effort.Coordinator.SetupMS, 5000, true)
	assertIntPtr(t, "zeroReconciled[10,15).PromptMS", beforeEnd.Effort.Coordinator.PromptMS, 0, true)
	assertIntPtr(t, "zeroReconciled[10,15).TotalMS", beforeEnd.Effort.Coordinator.TotalMS, 0, false)

	containsZero, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: r, Period: MetricsPeriod{From: tsPtr(10), To: tsPtr(16), AsOf: tsAt(20)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertEffortCounts(t, "zeroReconciled[10,16)", containsZero.Effort.Coordinator, 1, 1, 0, 1, 1, 0, 0, 1)
	assertIntPtr(t, "zeroReconciled[10,16).SetupMS", containsZero.Effort.Coordinator.SetupMS, 5000, true)
	assertIntPtr(t, "zeroReconciled[10,16).PromptMS", containsZero.Effort.Coordinator.PromptMS, 0, false)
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
	if _, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{Adapter: "unsupported"}); !errors.As(err, &domErr) || domErr.Code != "invalid_request" {
		t.Fatalf("expected invalid_request adapter error, got %v", err)
	}
	assertClaudeAdapterAgentMetrics(t, b)
	assertAgentRefLookupsAndErrors(t, b)
}

func assertClaudeAdapterAgentMetrics(t *testing.T, b workBoard) {
	t.Helper()
	rClaude := b.create()
	tObserved := runUsageTurn(b, rClaude, "s-claude-1", "", false, ACPTurnFinish{
		Adapter: strPtr("claude"), AdapterVersion: strPtr("0.21.0"), StopReason: strPtr("end_turn"), PromptFinished: true,
		SessionCost: &ACPTurnCost{Amount: 0.08, Currency: "USD"},
		Usage:       ACPTurnUsage{InputTokens: intPtr(120), OutputTokens: intPtr(45), CachedReadTokens: intPtr(300), CachedWriteTokens: intPtr(50)},
	})
	tMissing := runUsageTurn(b, rClaude, "s-claude-2", "", false, ACPTurnFinish{
		Adapter: strPtr("claude"), AdapterVersion: strPtr("0.21.0"), StopReason: strPtr("end_turn"), PromptFinished: true,
	})
	tUnknown := runUsageTurn(b, rClaude, "s-unknown", "", false, ACPTurnFinish{
		StopReason: strPtr("end_turn"), PromptFinished: true,
	})
	for _, claim := range []string{tObserved.ClaimID, tMissing.ClaimID} {
		if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model='claude-sonnet-4-5', profile_key='profile-claude-coord' WHERE claim_id=?`, claim); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE acp_turns SET configured_model='claude-sonnet-4-5', profile_key='profile-unknown-coord' WHERE claim_id=?`, tUnknown.ClaimID); err != nil {
		t.Fatal(err)
	}

	claudeRep, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, RequestID: rClaude, Adapter: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	if len(claudeRep.Groups) != 1 || claudeRep.Groups[0].Key.Adapter == nil || *claudeRep.Groups[0].Key.Adapter != "claude" {
		t.Fatalf("unexpected claude agent groups: %+v", claudeRep.Groups)
	}
	u := claudeRep.Totals.Usage
	if u.ACPTurns != 2 {
		t.Fatalf("expected 2 claude turns (excluding unknown), got %+v", u)
	}
	assertIntPtr(t, "claude.InputTokens", u.InputTokens.Total, 120, true)
	assertIntPtr(t, "claude.OutputTokens", u.OutputTokens.Total, 45, true)
	assertIntPtr(t, "claude.CachedReadTokens", u.CachedReadTokens.Total, 300, true)
	assertIntPtr(t, "claude.CachedWriteTokens", u.CachedWriteTokens.Total, 50, true)
	if u.InputTokens.ReportedTurns != 1 || u.InputTokens.MissingTurns != 1 || u.InputTokens.TotalTurns != 2 {
		t.Fatalf("unexpected claude input token coverage: %+v", u.InputTokens)
	}
	assertIntPtr(t, "claude.ModelCalls", u.ModelCalls.Total, 0, false)
	assertIntPtr(t, "claude.TotalTokens", u.TotalTokens.Total, 0, false)
	if u.ModelCalls.ReportedTurns != 0 || u.ModelCalls.MissingTurns != 2 || u.Cost.ReportedTurns != 1 || u.Cost.MissingTurns != 1 {
		t.Fatalf("missing claude metrics not preserved: %+v", u)
	}

	unknownRep, err := b.AgentMetrics(t.Context(), AgentMetricsQuery{ProjectID: b.project, RequestID: rClaude, Adapter: "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	if len(unknownRep.Groups) != 1 || unknownRep.Groups[0].Key.Adapter != nil || unknownRep.Totals.Usage.ACPTurns != 1 {
		t.Fatalf("unknown adapter turn with claude model leaked or missing: %+v", unknownRep)
	}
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
	b.act(rNew, cNew, cNew, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rNew, cNew, cNew, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.act(rNew, "coordinator", cNew, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	b.act(rNew, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok", Summary: "ok"})
	b.end(ca)
	stampRequest(t, b.Store, rNew, 50, secPtr(60), secPtr(80))
	stampCard(t, b.Store, cNew, 62)
	stampTransitions(t, b.Store, cNew, 64, 67, 70, 80)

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
	rLegDone := b.createLegacy()
	ca1 := b.start(rLegDone, "coordinator")
	b.act(rLegDone, "coordinator", "", "start", RequestInput{})
	cFuture := b.act(rLegDone, "coordinator", "", "add-card", RequestInput{Title: "leg future trans"})
	seedLegacyCardTransition(b, rLegDone, "coordinator", cFuture, "done", strings.Repeat("a", 40), "ok")
	cMid := b.act(rLegDone, "coordinator", "", "add-card", RequestInput{Title: "leg mid trans"})
	b.act(rLegDone, cMid, cMid, "move", RequestInput{State: "development", ExpectedVersion: 1})
	seedLegacyCardTransition(b, rLegDone, "coordinator", cMid, "done", strings.Repeat("b", 40), "ok")
	b.act(rLegDone, "coordinator", "", "close", RequestInput{
		Revision:     strings.Repeat("b", 40),
		Verification: "ok",
		Summary:      "ok",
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
	b.act(rNew, cNew, cNew, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rNew, cNew, cNew, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.act(rNew, "coordinator", cNew, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	b.act(rNew, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("a", 40), Verification: "ok", Summary: "ok"})
	b.end(ca)
	stampRequest(t, b.Store, rNew, 50, secPtr(60), secPtr(80))
	stampCard(t, b.Store, cNew, 62)
	stampTransitions(t, b.Store, cNew, 70, 70, 70, 70)

	assertClosedTimelineAt65(t, b.Store, b.project, rNew, cNew, MetricsPeriod{AsOf: tsAt(65)})
	assertClosedTimelineAt65(t, b.Store, b.project, rNew, cNew, MetricsPeriod{From: tsPtr(0), To: tsPtr(75), AsOf: tsAt(65)})
	assertClosedTimelineBoundaries(t, b.Store, b.project, rNew, cNew)
	t.Run("legacy_rows", assertLegacyHistoricalAt65)
}

type wantCardCutoff struct {
	state           string
	completedAt     *string
	leadTimeMS      *int64
	openElapsedMS   *int64
	lifetimeReviews int
	lifetimeReworks int
	firstPass       *bool
}

func assertOptStrPtr(t *testing.T, label string, got, want *string) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s: want nil, got %q", label, *got)
		}
		return
	}
	if got == nil || *got != *want {
		gotStr := "<nil>"
		if got != nil {
			gotStr = *got
		}
		t.Fatalf("%s: want %q, got %s", label, *want, gotStr)
	}
}

func assertOptIntPtr(t *testing.T, label string, got, want *int64) {
	t.Helper()
	if want == nil {
		assertIntPtr(t, label, got, 0, false)
		return
	}
	assertIntPtr(t, label, got, *want, true)
}

func assertOptBoolPtr(t *testing.T, label string, got, want *bool) {
	t.Helper()
	if want == nil {
		assertBoolPtr(t, label, got, false, false)
		return
	}
	assertBoolPtr(t, label, got, *want, true)
}

func assertCardCutoffSnapshot(t *testing.T, label, state string, completedAt *string, leadMS, openMS *int64, q CardQualityMetrics, want wantCardCutoff) {
	t.Helper()
	if state != want.state {
		t.Fatalf("%s state: want %q, got %q", label, want.state, state)
	}
	assertOptStrPtr(t, label+".CompletedAt", completedAt, want.completedAt)
	assertOptIntPtr(t, label+".LeadTimeMS", leadMS, want.leadTimeMS)
	assertOptIntPtr(t, label+".OpenElapsedMS", openMS, want.openElapsedMS)
	if q.LifetimeReviewSubmissions != want.lifetimeReviews {
		t.Fatalf("%s LifetimeReviewSubmissions: want %d, got %d", label, want.lifetimeReviews, q.LifetimeReviewSubmissions)
	}
	if q.LifetimeReworkReturns != want.lifetimeReworks {
		t.Fatalf("%s LifetimeReworkReturns: want %d, got %d", label, want.lifetimeReworks, q.LifetimeReworkReturns)
	}
	assertOptBoolPtr(t, label+".FirstPassAccepted", q.FirstPassAccepted, want.firstPass)
}

func findRequestCardSummary(t *testing.T, reqRep RequestMetricsReport, cardID string) RequestCardSummary {
	t.Helper()
	for _, c := range reqRep.Cards {
		if c.CardID == cardID {
			return c
		}
	}
	t.Fatalf("card %s missing from RequestMetricsReport.Cards", cardID)
	return RequestCardSummary{}
}

func assertCardAndRequestCutoff(t *testing.T, s *Store, reqID, cardID, label string, period MetricsPeriod, want wantCardCutoff) (CardMetricsReport, RequestMetricsReport) {
	t.Helper()
	cRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, RequestID: reqID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertCardCutoffSnapshot(t, label+".Task", cRep.Flow.State, cRep.Flow.CompletedAt, cRep.Flow.LeadTimeMS, cRep.Flow.OpenElapsedMS, cRep.Quality, want)

	reqRep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	summary := findRequestCardSummary(t, reqRep, cardID)
	assertCardCutoffSnapshot(t, label+".RequestCard", summary.State, summary.CompletedAt, summary.LeadTimeMS, summary.OpenElapsedMS, summary.Quality, want)
	return cRep, reqRep
}

func assertReopenedStillOpenSubtest(t *testing.T) {
	b := board(t)
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})

	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)

	cOpenRev := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "open reviewed after reopen"})
	moveCard(b, r, cOpenRev, cOpenRev, "development", 1, "", "")
	moveCard(b, r, cOpenRev, cOpenRev, "review", 2, revA, "")
	moveCard(b, r, "coordinator", cOpenRev, "done", 3, "", "pass")
	moveCard(b, r, "coordinator", cOpenRev, "development", 4, "", "reopen")

	cOpenDirect := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "open unreviewed after reopen"})
	seedLegacyCardTransition(b, r, "coordinator", cOpenDirect, "done", revB, "direct")
	moveCard(b, r, "coordinator", cOpenDirect, "development", 2, "", "reopen")

	stampRequest(t, b.Store, r, 0, secPtr(0), nil)
	stampCard(t, b.Store, cOpenRev, 0)
	stampTransitions(t, b.Store, cOpenRev, 120, 300, 600, 1200)
	stampCard(t, b.Store, cOpenDirect, 0)
	stampTransitions(t, b.Store, cOpenDirect, 600, 1200)

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(600), AsOf: tsAt(1800)},
		{From: tsPtr(0), To: tsPtr(600), AsOf: tsAt(600)},
	} {
		assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@excl600", period, wantCardCutoff{
			state: "review", openElapsedMS: secPtr(600000), lifetimeReviews: 1,
		})
		assertCardAndRequestCutoff(t, b.Store, r, cOpenDirect, "openDirect@excl600", period, wantCardCutoff{
			state: "planned", openElapsedMS: secPtr(600000),
		})
	}

	assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@incl600", MetricsPeriod{AsOf: tsAt(600)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
	})

	assertReopenedStillOpenMidDone(t, b, r, cOpenRev, cOpenDirect)

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(1200), AsOf: tsAt(1800)},
		{From: tsPtr(0), To: tsPtr(1200), AsOf: tsAt(1200)},
	} {
		assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@excl1200", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
		})
		assertCardAndRequestCutoff(t, b.Store, r, cOpenDirect, "openDirect@excl1200", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000),
		})
	}

	assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@incl1200", MetricsPeriod{AsOf: tsAt(1200)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1200000), lifetimeReviews: 1, lifetimeReworks: 1,
	})
	assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@1500", MetricsPeriod{From: tsPtr(0), To: tsPtr(1500), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1500000), lifetimeReviews: 1, lifetimeReworks: 1,
	})
	assertCardAndRequestCutoff(t, b.Store, r, cOpenDirect, "openDirect@1500", MetricsPeriod{From: tsPtr(0), To: tsPtr(1500), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1500000), lifetimeReworks: 1,
	})
	assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@live1800", MetricsPeriod{AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1800000), lifetimeReviews: 1, lifetimeReworks: 1,
	})
	assertCardAndRequestCutoff(t, b.Store, r, cOpenDirect, "openDirect@live1800", MetricsPeriod{AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1800000), lifetimeReworks: 1,
	})
}

func assertZeroReopenedDoneAggregatesAndLiveDev(t *testing.T, label string, backlogTotal, cardsCompleted, leadCount int, q QualityMetrics, liveCards CardBacklog, wantLiveDev int) {
	t.Helper()
	if backlogTotal != 0 || cardsCompleted != 0 || leadCount != 0 {
		t.Fatalf("%s expected zero backlog/completed/lead at done cutoff: backlog=%d completed=%d leadCount=%d", label, backlogTotal, cardsCompleted, leadCount)
	}
	if q.CompletedCards != 0 || q.FirstPassAcceptedCards != 0 {
		t.Fatalf("%s expected zero aggregate quality completion: %+v", label, q)
	}
	if liveCards.Total != wantLiveDev || liveCards.ByStage["development"] != wantLiveDev {
		t.Fatalf("%s expected live open cards %d development: %+v", label, wantLiveDev, liveCards)
	}
}

func assertReopenedStillOpenMidDone(t *testing.T, b workBoard, r, cOpenRev, cOpenDirect string) {
	t.Helper()
	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)},
		{From: tsPtr(720), To: tsPtr(900), AsOf: tsAt(1800)},
	} {
		cRevRep, reqRep := assertCardAndRequestCutoff(t, b.Store, r, cOpenRev, "openRev@done900", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
		})
		cDirRep, _ := assertCardAndRequestCutoff(t, b.Store, r, cOpenDirect, "openDirect@done900", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000),
		})
		assertZeroReopenedDoneAggregatesAndLiveDev(t, "request", reqRep.Flow.CardsBacklog.Total, reqRep.Flow.CardsCompleted, reqRep.Flow.CompletedCardLeadTime.TotalCount, reqRep.Quality, reqRep.Live.Counts.OpenCards, 2)
		if cRevRep.Live.Counts.OpenCards.Total != 1 || cRevRep.Live.Counts.OpenCards.ByStage["development"] != 1 ||
			cDirRep.Live.Counts.OpenCards.Total != 1 || cDirRep.Live.Counts.OpenCards.ByStage["development"] != 1 {
			t.Fatalf("expected live card open counts at 1 development: rev=%+v dir=%+v", cRevRep.Live.Counts.OpenCards, cDirRep.Live.Counts.OpenCards)
		}
	}

	projRep, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project,
		Period:    MetricsPeriod{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)},
	})
	if err != nil {
		t.Fatal(err)
	}
	assertZeroReopenedDoneAggregatesAndLiveDev(t, "project", projRep.Flow.CardsBacklog.Total, projRep.Flow.CardsCompleted, projRep.Flow.CompletedCardLeadTime.TotalCount, projRep.Quality, projRep.Live.Counts.OpenCards, 2)
}

func assertRecompletedSubtest(t *testing.T) {
	b := board(t)
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})

	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)

	cRecomp := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "re-completed card"})
	moveCard(b, r, cRecomp, cRecomp, "development", 1, "", "")
	moveCard(b, r, cRecomp, cRecomp, "review", 2, revA, "")
	moveCard(b, r, "coordinator", cRecomp, "done", 3, "", "pass1")
	moveCard(b, r, "coordinator", cRecomp, "development", 4, "", "reopen")
	moveCard(b, r, cRecomp, cRecomp, "review", 5, revB, "")
	moveCard(b, r, "coordinator", cRecomp, "done", 6, "", "pass2")

	stampRequest(t, b.Store, r, 0, secPtr(0), nil)
	stampCard(t, b.Store, cRecomp, 0)
	stampTransitions(t, b.Store, cRecomp, 120, 300, 600, 1200, 1500, 1800)

	assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@excl600", MetricsPeriod{From: tsPtr(0), To: tsPtr(600), AsOf: tsAt(2400)}, wantCardCutoff{
		state: "review", openElapsedMS: secPtr(600000), lifetimeReviews: 1,
	})

	_, req900 := assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@900", MetricsPeriod{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(2400)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
	})
	if req900.Flow.CardsCompleted != 0 || req900.Quality.CompletedCards != 0 || req900.Live.Counts.OpenCards.Total != 0 {
		t.Fatalf("unexpected aggregate/live at 900: flow=%+v quality=%+v live=%+v", req900.Flow, req900.Quality, req900.Live.Counts.OpenCards)
	}

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(1200), AsOf: tsAt(2400)},
		{From: tsPtr(0), To: tsPtr(1200), AsOf: tsAt(1200)},
	} {
		assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@excl1200", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
		})
	}

	_, req1500 := assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@1500", MetricsPeriod{From: tsPtr(0), To: tsPtr(1500), AsOf: tsAt(2400)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1500000), lifetimeReviews: 1, lifetimeReworks: 1,
	})
	if req1500.Flow.CardsBacklog.Total != 1 || req1500.Flow.CardsBacklog.ByStage["development"] != 1 || req1500.Live.Counts.OpenCards.Total != 0 {
		t.Fatalf("unexpected backlog/live at 1500: flow=%+v live=%+v", req1500.Flow.CardsBacklog, req1500.Live.Counts.OpenCards)
	}

	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(1800), AsOf: tsAt(2400)},
		{From: tsPtr(0), To: tsPtr(1800), AsOf: tsAt(1800)},
	} {
		_, reqExcl1800 := assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@excl1800", period, wantCardCutoff{
			state: "review", openElapsedMS: secPtr(1800000), lifetimeReviews: 2, lifetimeReworks: 1,
		})
		if reqExcl1800.Flow.CardsCompleted != 0 || reqExcl1800.Quality.CompletedCards != 0 {
			t.Fatalf("expected 0 completed before exclusive 1800, got flow=%+v quality=%+v", reqExcl1800.Flow, reqExcl1800.Quality)
		}
	}

	assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@incl1800", MetricsPeriod{AsOf: tsAt(1800)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(1800)), leadTimeMS: secPtr(1800000), lifetimeReviews: 2, lifetimeReworks: 1, firstPass: boolPtr(false),
	})

	_, req2100 := assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@2100", MetricsPeriod{From: tsPtr(1200), To: tsPtr(2100), AsOf: tsAt(2400)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(1800)), leadTimeMS: secPtr(1800000), lifetimeReviews: 2, lifetimeReworks: 1, firstPass: boolPtr(false),
	})
	assertRecompletedQualityAt2100(t, b, req2100)

	assertCardAndRequestCutoff(t, b.Store, r, cRecomp, "recomp@live2400", MetricsPeriod{AsOf: tsAt(2400)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(1800)), leadTimeMS: secPtr(1800000), lifetimeReviews: 2, lifetimeReworks: 1, firstPass: boolPtr(false),
	})
}

func assertRecompletedQualityAt2100(t *testing.T, b workBoard, req2100 RequestMetricsReport) {
	t.Helper()
	proj2100, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: b.project,
		Period:    MetricsPeriod{From: tsPtr(1200), To: tsPtr(2100), AsOf: tsAt(2400)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req2100.Flow.CardsCompleted != 1 || proj2100.Flow.CardsCompleted != 1 ||
		req2100.Quality.CompletedCards != 1 || req2100.Quality.ReviewedCompletedCards != 1 ||
		req2100.Quality.FirstPassAcceptedCards != 0 || req2100.Quality.CompletedReviewIterations != 2 ||
		req2100.Quality.ReworkReturns != 1 || req2100.Quality.ReviewReturns != 0 ||
		proj2100.Quality.FirstPassAcceptedCards != 0 || proj2100.Quality.CompletedReviewIterations != 2 ||
		proj2100.Quality.ReworkReturns != 1 || proj2100.Quality.ReviewReturns != 0 {
		t.Fatalf("unexpected final-completion aggregates at [1200,2100): req=(%+v,%+v) proj=(%+v,%+v)", req2100.Flow, req2100.Quality, proj2100.Flow, proj2100.Quality)
	}
	assertIntPtr(t, "req2100.CompletedCardLeadTime.TotalMS", req2100.Flow.CompletedCardLeadTime.TotalMS, 1800000, true)
	assertIntPtr(t, "proj2100.CompletedCardLeadTime.TotalMS", proj2100.Flow.CompletedCardLeadTime.TotalMS, 1800000, true)
}

func assertUnknownGapsAndConsecutiveDoneSubtest(t *testing.T) {
	b := board(t)
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})
	stampRequest(t, b.Store, r, 0, secPtr(0), nil)
	rev := strings.Repeat("c", 40)

	cLegacy := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "legacy null created"})
	moveCard(b, r, cLegacy, cLegacy, "development", 1, "", "")
	moveCard(b, r, cLegacy, cLegacy, "review", 2, rev, "")
	moveCard(b, r, "coordinator", cLegacy, "done", 3, "", "pass")
	moveCard(b, r, "coordinator", cLegacy, "development", 4, "", "reopen")
	stampTransitions(t, b.Store, cLegacy, 120, 300, 600, 1200)
	if _, err := b.db.ExecContext(t.Context(), `UPDATE request_cards SET created_at=NULL WHERE id=?`, cLegacy); err != nil {
		t.Fatal(err)
	}

	cNoEntry := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "no entering done transition"})
	seedLegacyCardTransition(b, r, "coordinator", cNoEntry, "done", rev, "done")
	moveCard(b, r, "coordinator", cNoEntry, "development", 2, "", "reopen")
	stampCard(t, b.Store, cNoEntry, 0)
	stampTransitions(t, b.Store, cNoEntry, 600, 1200)
	if _, err := b.db.ExecContext(t.Context(), `DELETE FROM request_transitions WHERE rowid=(SELECT MIN(rowid) FROM request_transitions WHERE card_id=?)`, cNoEntry); err != nil {
		t.Fatal(err)
	}

	cNoTrans := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "done with no transitions"})
	seedLegacyCardTransition(b, r, "coordinator", cNoTrans, "done", rev, "done")
	stampCard(t, b.Store, cNoTrans, 0)
	if _, err := b.db.ExecContext(t.Context(), `DELETE FROM request_transitions WHERE card_id=?`, cNoTrans); err != nil {
		t.Fatal(err)
	}

	cConsec := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "consecutive done transitions"})
	moveCard(b, r, cConsec, cConsec, "development", 1, "", "")
	moveCard(b, r, cConsec, cConsec, "review", 2, rev, "")
	moveCard(b, r, "coordinator", cConsec, "done", 3, "", "pass")
	seedLegacyCardTransition(b, r, "coordinator", cConsec, "review", "", "step")
	moveCard(b, r, "coordinator", cConsec, "development", 5, "", "reopen")
	stampCard(t, b.Store, cConsec, 0)
	stampTransitions(t, b.Store, cConsec, 120, 300, 600, 750, 1200)
	if _, err := b.db.ExecContext(t.Context(), `UPDATE request_transitions SET record=json_set(record,'$.to','done') WHERE card_id=? AND json_extract(record,'$.created_at')=?`, cConsec, tsStr(750)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.ExecContext(t.Context(), `UPDATE request_transitions SET record=json_set(record,'$.from','done') WHERE card_id=? AND json_extract(record,'$.created_at')=?`, cConsec, tsStr(1200)); err != nil {
		t.Fatal(err)
	}

	assertCardAndRequestCutoff(t, b.Store, r, cLegacy, "legacy@120", MetricsPeriod{From: tsPtr(0), To: tsPtr(120), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "unknown",
	})
	for _, period := range []MetricsPeriod{
		{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)},
		{From: tsPtr(0), To: tsPtr(1200), AsOf: tsAt(1800)},
	} {
		assertCardAndRequestCutoff(t, b.Store, r, cLegacy, "legacy@done", period, wantCardCutoff{
			state: "done", completedAt: strPtr(tsStr(600)), lifetimeReviews: 1, firstPass: boolPtr(true),
		})
	}
	assertCardAndRequestCutoff(t, b.Store, r, cLegacy, "legacy@1500", MetricsPeriod{From: tsPtr(0), To: tsPtr(1500), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", lifetimeReviews: 1, lifetimeReworks: 1,
	})

	assertCardAndRequestCutoff(t, b.Store, r, cNoEntry, "noEntry@900", MetricsPeriod{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "done",
	})
	assertCardAndRequestCutoff(t, b.Store, r, cNoEntry, "noEntry@1500", MetricsPeriod{From: tsPtr(0), To: tsPtr(1500), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "development", openElapsedMS: secPtr(1500000), lifetimeReworks: 1,
	})

	assertCardAndRequestCutoff(t, b.Store, r, cNoTrans, "noTrans@900", MetricsPeriod{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "done",
	})

	assertCardAndRequestCutoff(t, b.Store, r, cConsec, "consec@900", MetricsPeriod{From: tsPtr(0), To: tsPtr(900), AsOf: tsAt(1800)}, wantCardCutoff{
		state: "done", completedAt: strPtr(tsStr(600)), leadTimeMS: secPtr(600000), lifetimeReviews: 1, firstPass: boolPtr(true),
	})
}

func TestMetricsReopenedCardHistoricalCompletionCutoff(t *testing.T) {
	t.Run("StillOpenReviewedAndUnreviewed", assertReopenedStillOpenSubtest)
	t.Run("ReCompletedReviewedCardAndBoundaries", assertRecompletedSubtest)
	t.Run("UnknownLegacyGapsAndConsecutiveDone", assertUnknownGapsAndConsecutiveDoneSubtest)
}

func runMetricsBehindWriter[T any](t *testing.T, db *sql.DB, writeFn func(*sql.Tx) time.Time, readFn func() (T, error)) (time.Time, T) {
	t.Helper()
	wtx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtx.Rollback() }()
	// The writer owns the store's only connection. Wait until the reader
	// actually queues for it before timestamping the concurrent change.
	waits := db.Stats().WaitCount
	type res struct {
		val T
		err error
	}
	done := make(chan res, 1)
	go func() {
		v, err := readFn()
		done <- res{val: v, err: err}
	}()
	deadline := time.After(5 * time.Second)
	for db.Stats().WaitCount == waits {
		select {
		case r := <-done:
			t.Fatalf("metrics read returned before writer commit: %+v %v", r.val, r.err)
		case <-deadline:
			t.Fatal("metrics reader did not queue behind the writer")
		case <-time.After(time.Millisecond):
		}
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

	agentPromptAt, agentRep := runMetricsBehindWriter(t, b.db, func(wtx *sql.Tx) time.Time {
		claimed := time.Now().UTC()
		prompt := time.Now().UTC()
		if _, err := wtx.ExecContext(t.Context(),
			`UPDATE acp_turns SET claimed_at=?, prompt_started_at=? WHERE claim_id=?`,
			claimed.Format(time.RFC3339Nano), prompt.Format(time.RFC3339Nano), devClaim.Claim); err != nil {
			t.Fatal(err)
		}
		return prompt
	}, func() (AgentMetricsReport, error) {
		return b.AgentMetrics(t.Context(), AgentMetricsQuery{CardID: cardID})
	})
	if agentAsOf, err := time.Parse(time.RFC3339Nano, agentRep.Window.AsOf); err != nil || agentAsOf.Before(agentPromptAt) {
		t.Fatalf("AgentMetrics as_of %s precedes committed turn %s (err=%v)", agentRep.Window.AsOf, agentPromptAt, err)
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

func setupQueuedLegacyBlockWithSiblingTurnsCase(t *testing.T, s *Store) (projID, rLeg, cLeg, cSib string) {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-leg-blk"))
	b := workBoard{t, s, p.ID}

	rSib := b.create()
	cs := b.start(rSib, "coordinator")
	b.act(rSib, "coordinator", "", "start", RequestInput{})
	cSib = b.act(rSib, "coordinator", "", "add-card", RequestInput{Title: "sibling ready"})
	b.end(cs)
	stampRequest(t, s, rSib, 0, secPtr(5), nil)
	stampTurnTimes(t, s, cs.Claim, 1, secPtr(2), secPtr(10), nil, nil)
	stampCard(t, s, cSib, 12)

	rLeg = b.create()
	b.act(rLeg, "coordinator", "", "start", RequestInput{})
	cLeg = b.act(rLeg, "coordinator", "", "add-card", RequestInput{Title: "legacy blocked no turns"})
	stampRequest(t, s, rLeg, 0, secPtr(5), nil)
	stampCard(t, s, cLeg, 10)

	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: rLeg,
		Author:    "arteld",
		Recipient: domain.RequestOwner,
		Text:      "ACP assignment legacy blocked: rpc_error.",
		CreatedAt: tsStr(20),
	}
	rawNote, err := json.Marshal(note)
	if err != nil {
		t.Fatal(err)
	}
	b.sql(`INSERT INTO request_channel(id,request_id,record,released_block) VALUES(?,?,?,0)`, note.ID, rLeg, string(rawNote))
	mUnblk := b.act(rLeg, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "resume legacy"})
	stampMessage(t, s, mUnblk, 25)
	return p.ID, rLeg, cLeg, cSib
}

func assertQueuedLegacyBlockParity(t *testing.T, s *Store, pMix, rLeg, cLeg, cSib string) {
	t.Helper()
	projQueued := queuedByParticipant(t, s, pMix, 40)
	if item, ok := projQueued[rLeg+":"+cLeg]; !ok || item.QueuedSince != nil || item.ElapsedMS != nil {
		t.Fatalf("ProjectMetrics leaked pre-block queued_since for turnless legacy request: %+v (ok=%v)", item, ok)
	}
	if item, ok := projQueued[rLeg+":coordinator"]; !ok || item.QueuedSince != nil || item.ElapsedMS != nil {
		t.Fatalf("ProjectMetrics leaked pre-block queued_since for turnless legacy coordinator: %+v (ok=%v)", item, ok)
	}
	var sibQueued LiveQueuedItem
	for k, item := range projQueued {
		if strings.HasSuffix(k, ":"+cSib) {
			sibQueued = item
			break
		}
	}
	assertQueuedAt(t, "cSib", sibQueued, 12)

	reqRep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: rLeg, Period: MetricsPeriod{AsOf: tsAt(40)}})
	if err != nil {
		t.Fatal(err)
	}
	reqMap := make(map[string]LiveQueuedItem, len(reqRep.Live.Queued))
	for _, item := range reqRep.Live.Queued {
		reqMap[item.Participant] = item
	}
	if item, ok := reqMap[cLeg]; !ok || item.QueuedSince != nil || item.ElapsedMS != nil {
		t.Fatalf("RequestMetrics mismatch for turnless legacy card: %+v (ok=%v)", item, ok)
	}

	cardRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cLeg, Period: MetricsPeriod{AsOf: tsAt(40)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(cardRep.Live.Queued) != 1 || cardRep.Live.Queued[0].QueuedSince != nil || cardRep.Live.Queued[0].ElapsedMS != nil {
		t.Fatalf("CardMetrics mismatch for turnless legacy card: %+v", cardRep.Live.Queued)
	}
}

func TestMetricsQueuedSinceContinuousEligibilityAndSuppressors(t *testing.T) {
	s := openTest(t)
	pDir, rDir, cWork := setupQueuedDirectedCase(t, s)
	pBlk, rBlk, cBlk := setupQueuedBlockedCase(t, s)
	pDec, rDec := setupQueuedDecisionCase(t, s)
	pLeg, rLeg, cLeg := setupQueuedLegacyNilCase(t, s)
	pMix, rMix, cMix, cSib := setupQueuedLegacyBlockWithSiblingTurnsCase(t, s)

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

	assertQueuedLegacyBlockParity(t, s, pMix, rMix, cMix, cSib)
}

func queuedItemFromList(items []LiveQueuedItem, participant string) (LiveQueuedItem, bool) {
	for _, item := range items {
		if item.Participant == participant {
			return item, true
		}
	}
	return LiveQueuedItem{}, false
}

func assertQueuedAtAsOf(t *testing.T, label string, item LiveQueuedItem, ok bool, wantReason string, wantSinceSec *int64, asOfSec int64) {
	t.Helper()
	if !ok {
		t.Fatalf("%s: missing from live.queued", label)
	}
	if wantReason != "" && item.QueueReason != wantReason {
		t.Fatalf("%s: queue_reason=%q, want %q", label, item.QueueReason, wantReason)
	}
	if wantSinceSec == nil {
		if item.QueuedSince != nil || item.ElapsedMS != nil {
			gotSince := "<nil>"
			if item.QueuedSince != nil {
				gotSince = *item.QueuedSince
			}
			t.Fatalf("%s: want nil queued_since/elapsed_ms, got queued_since=%s elapsed=%v", label, gotSince, item.ElapsedMS)
		}
		return
	}
	wantStr := tsStr(*wantSinceSec)
	wantEl := (asOfSec - *wantSinceSec) * 1000
	if item.QueuedSince == nil || *item.QueuedSince != wantStr {
		gotSince := "<nil>"
		if item.QueuedSince != nil {
			gotSince = *item.QueuedSince
		}
		t.Fatalf("%s: want queued_since=%s, got %s", label, wantStr, gotSince)
	}
	assertIntPtr(t, label+".ElapsedMS", item.ElapsedMS, wantEl, true)
}

func assertAllViewsQueued(t *testing.T, s *Store, projID, reqID, cardID, label, wantReason string, wantSinceSec *int64, asOfSec int64) {
	t.Helper()
	period := MetricsPeriod{AsOf: tsAt(asOfSec)}

	projRep, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	pItem, pOK := queuedItemFromList(projRep.Live.Queued, cardID)
	assertQueuedAtAsOf(t, label+".Project", pItem, pOK, wantReason, wantSinceSec, asOfSec)

	reqRep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	rItem, rOK := queuedItemFromList(reqRep.Live.Queued, cardID)
	assertQueuedAtAsOf(t, label+".Request", rItem, rOK, wantReason, wantSinceSec, asOfSec)

	cardRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: cardID, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	cItem, cOK := queuedItemFromList(cardRep.Live.Queued, cardID)
	assertQueuedAtAsOf(t, label+".Card", cItem, cOK, wantReason, wantSinceSec, asOfSec)
}

type overlapGapCaseIDs struct {
	projID            string
	reqID             string
	cOverlap          string
	cGap              string
	cTouch            string
	cRecomp           string
	cRecompGap        string
	cMultiOverlap     string
	cStageExitOverlap string
	cStageExitGap     string
}

func setupOverlapGapCase(t *testing.T, s *Store) overlapGapCaseIDs {
	t.Helper()
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-overlap-gap"))
	b := workBoard{t, s, p.ID}
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})
	rev := strings.Repeat("a", 40)

	dOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dOverlap"})
	dGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dGap"})
	dTouch := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dTouch"})
	dRecomp := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dRecomp"})
	dRecompGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dRecompGap"})
	dStable := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dStable"})
	dStageDep := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dStageDep"})

	for _, id := range []string{dOverlap, dGap, dTouch, dRecomp, dRecompGap, dStable, dStageDep} {
		seedLegacyCardTransition(b, r, "coordinator", id, "done", rev, "dep done")
	}

	cOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cOverlap", DependsOn: []string{dOverlap}})
	cGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cGap", DependsOn: []string{dGap}})
	cTouch := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cTouch", DependsOn: []string{dTouch}})
	cRecomp := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cRecomp", DependsOn: []string{dRecomp}})
	cRecompGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cRecompGap", DependsOn: []string{dRecompGap}})
	cMultiOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cMultiOverlap", DependsOn: []string{dStable, dOverlap}})
	cStageExitOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cStageExitOverlap", DependsOn: []string{dStageDep}})
	cStageExitGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cStageExitGap", DependsOn: []string{dStageDep}})

	for _, id := range []string{dOverlap, dGap, dTouch, dRecomp, dRecompGap} {
		moveCard(b, r, "coordinator", id, "development", 2, "", "dep reopen")
	}
	seedLegacyCardTransition(b, r, "coordinator", dRecomp, "done", rev, "dRecomp re-done")
	seedLegacyCardTransition(b, r, "coordinator", dRecompGap, "done", rev, "dRecompGap re-done")
	seedLegacyCardTransition(b, r, "coordinator", cStageExitOverlap, "done", rev, "stage exit overlap")
	seedLegacyCardTransition(b, r, "coordinator", cStageExitGap, "done", rev, "stage exit gap")

	mOverlap := b.act(r, "owner", "", "message", RequestInput{Recipient: cOverlap, Text: "ping overlap"})
	mGap := b.act(r, "owner", "", "message", RequestInput{Recipient: cGap, Text: "ping gap"})
	mTouch := b.act(r, "owner", "", "message", RequestInput{Recipient: cTouch, Text: "ping touch"})
	mRecomp := b.act(r, "owner", "", "message", RequestInput{Recipient: cRecomp, Text: "ping recomp"})
	mRecompGap := b.act(r, "owner", "", "message", RequestInput{Recipient: cRecompGap, Text: "ping recomp gap"})
	mMulti := b.act(r, "owner", "", "message", RequestInput{Recipient: cMultiOverlap, Text: "ping multi"})
	mStageOverlap := b.act(r, "owner", "", "message", RequestInput{Recipient: cStageExitOverlap, Text: "ping stage overlap"})
	mStageGap := b.act(r, "owner", "", "message", RequestInput{Recipient: cStageExitGap, Text: "ping stage gap"})

	stampRequest(t, s, r, 0, secPtr(5), nil)
	for _, id := range []string{dOverlap, dGap, dTouch, dRecomp, dRecompGap, dStable, dStageDep} {
		stampCard(t, s, id, 0)
	}
	for _, id := range []string{cOverlap, cGap, cTouch, cRecomp, cRecompGap, cMultiOverlap, cStageExitOverlap, cStageExitGap} {
		stampCard(t, s, id, 6)
	}
	stampTransitions(t, s, dOverlap, 10, 20)
	stampTransitions(t, s, dGap, 10, 15)
	stampTransitions(t, s, dTouch, 10, 15)
	stampTransitions(t, s, dRecomp, 10, 20, 25)
	stampTransitions(t, s, dRecompGap, 10, 15, 25)
	stampTransitions(t, s, dStable, 8)
	stampTransitions(t, s, dStageDep, 10)
	stampTransitions(t, s, cStageExitOverlap, 20)
	stampTransitions(t, s, cStageExitGap, 15)

	stampMessage(t, s, mOverlap, 15)
	stampMessage(t, s, mGap, 20)
	stampMessage(t, s, mTouch, 15)
	stampMessage(t, s, mRecomp, 15)
	stampMessage(t, s, mRecompGap, 20)
	stampMessage(t, s, mMulti, 15)
	stampMessage(t, s, mStageOverlap, 15)
	stampMessage(t, s, mStageGap, 20)

	return overlapGapCaseIDs{
		projID: p.ID, reqID: r,
		cOverlap: cOverlap, cGap: cGap, cTouch: cTouch,
		cRecomp: cRecomp, cRecompGap: cRecompGap,
		cMultiOverlap: cMultiOverlap, cStageExitOverlap: cStageExitOverlap, cStageExitGap: cStageExitGap,
	}
}

func runOverlapGapSubtest(t *testing.T, s *Store) {
	t.Helper()
	ids := setupOverlapGapCase(t, s)

	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cOverlap, "cOverlap@30", "directed_message", secPtr(10), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cGap, "cGap@30", "directed_message", secPtr(20), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cTouch, "cTouch@30", "directed_message", secPtr(10), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cRecomp, "cRecomp@30", "directed_message", secPtr(10), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cRecompGap, "cRecompGap@30", "directed_message", secPtr(20), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cMultiOverlap, "cMultiOverlap@30", "directed_message", secPtr(10), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cStageExitOverlap, "cStageExitOverlap@30", "directed_message", secPtr(10), 30)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cStageExitGap, "cStageExitGap@30", "directed_message", secPtr(20), 30)

	cardRep, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cOverlap, Period: MetricsPeriod{AsOf: tsAt(30)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cOverlap.depWait@30", cardRep.Live.DependencyWaiting, "planned", tsStr(6), secPtr(10000))

	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cOverlap, "cOverlap@18", "directed_message", secPtr(10), 18)
	assertAllViewsQueued(t, s, ids.projID, ids.reqID, ids.cOverlap, "cOverlap@12", "directed_message", nil, 12)
}

func runConsumptionAndFloorSubtest(t *testing.T, s *Store) {
	t.Helper()
	rev := strings.Repeat("b", 40)

	// 1. Consumed prior turn (a.Consumed > 0), coordinator return, directed overlap before dep reopen.
	p1, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-floor-consumed"))
	b1 := workBoard{t, s, p1.ID}
	r1 := b1.createLegacy()
	ca := b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", "", "start", RequestInput{})
	d1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "d1"})
	cCons := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "cCons", DependsOn: []string{d1}})
	seedLegacyCardTransition(b1, r1, "coordinator", d1, "done", rev, "d1 done")
	b1.end(ca)

	dev := b1.start(r1, cCons)
	moveCard(b1, r1, cCons, cCons, "development", 1, "", "")
	moveCard(b1, r1, cCons, cCons, "review", 2, rev, "")
	b1.end(dev)

	ca2 := b1.start(r1, "coordinator")
	moveCard(b1, r1, "coordinator", cCons, "development", 3, "", "return")
	moveCard(b1, r1, "coordinator", d1, "development", 2, "", "reopen d1")
	b1.end(ca2)
	mDir1 := b1.act(r1, "owner", "", "message", RequestInput{Recipient: cCons, Text: "ping"})

	stampRequest(t, s, r1, 0, secPtr(3), nil)
	stampTurnTimes(t, s, ca.Claim, 1, secPtr(2), secPtr(4), nil, nil)
	stampCard(t, s, d1, 2)
	stampTransitions(t, s, d1, 3, 20)
	stampCard(t, s, cCons, 3)
	stampTransitions(t, s, cCons, 7, 8, 10)
	stampTurnTimes(t, s, dev.Claim, 5, secPtr(6), secPtr(9), nil, nil)
	stampTurnTimes(t, s, ca2.Claim, 9, secPtr(9), secPtr(10), nil, nil)
	stampMessage(t, s, mDir1, 15)
	assertAllViewsQueued(t, s, p1.ID, r1, cCons, "cConsumed@30", "directed_message", secPtr(10), 30)

	// 2. Request-level block suppression floor dominates overlapping work start.
	p2, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-floor-blk"))
	b2 := workBoard{t, s, p2.ID}
	r2 := b2.createLegacy()
	ca2Setup := b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "start", RequestInput{})
	d2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "d2"})
	cBlk := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "cBlk", DependsOn: []string{d2}})
	seedLegacyCardTransition(b2, r2, "coordinator", d2, "done", rev, "d2 done")
	b2.end(ca2Setup)

	mPre := b2.act(r2, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "reopen dep"})
	cb := b2.start(r2, "coordinator")
	moveCard(b2, r2, "coordinator", d2, "development", 2, "", "reopen d2")
	if err := b2.FinishACPWithObservation(t.Context(), cb, "wire error", ACPTurnFinish{FailureKind: "wire_error"}); err != nil {
		t.Fatal(err)
	}
	mDir2 := b2.act(r2, "owner", "", "message", RequestInput{Recipient: cBlk, Text: "ping"})
	mUnblk := b2.act(r2, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "unblock"})

	stampRequest(t, s, r2, 0, secPtr(5), nil)
	stampTurnTimes(t, s, ca2Setup.Claim, 0, secPtr(0), secPtr(1), nil, nil)
	stampCard(t, s, d2, 0)
	stampTransitions(t, s, d2, 10, 20)
	stampCard(t, s, cBlk, 6)
	stampMessage(t, s, mPre, 7)
	stampTurnTimes(t, s, cb.Claim, 8, secPtr(9), secPtr(12), nil, secPtr(25))
	stampMessage(t, s, mDir2, 15)
	stampMessage(t, s, mUnblk, 25)
	assertAllViewsQueued(t, s, p2.ID, r2, cBlk, "cBlkOverlap@30", "directed_message", secPtr(25), 30)

	// 3. Prior directed turn with unfinished dep (a.Consumed == 0) where idleFloor dominates work start.
	p3, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-floor-idle"))
	b3 := workBoard{t, s, p3.ID}
	r3 := b3.createLegacy()
	ca3 := b3.start(r3, "coordinator")
	b3.act(r3, "coordinator", "", "start", RequestInput{})
	d3 := b3.act(r3, "coordinator", "", "add-card", RequestInput{Title: "d3"})
	cIdle := b3.act(r3, "coordinator", "", "add-card", RequestInput{Title: "cIdle", DependsOn: []string{d3}})
	b3.end(ca3)

	m1 := b3.act(r3, "owner", "", "message", RequestInput{Recipient: cIdle, Text: "m1"})
	dev3 := b3.start(r3, cIdle)
	mDevWait := b3.act(r3, cIdle, "", "message", RequestInput{Recipient: "owner", Text: "waiting for dep"})
	b3.end(dev3)
	seedLegacyCardTransition(b3, r3, "coordinator", d3, "done", rev, "d3 done")
	moveCard(b3, r3, "coordinator", d3, "development", 2, "", "d3 reopen")
	m2 := b3.act(r3, "owner", "", "message", RequestInput{Recipient: cIdle, Text: "m2"})

	stampRequest(t, s, r3, 0, secPtr(1), nil)
	stampTurnTimes(t, s, ca3.Claim, 0, secPtr(0), secPtr(1), nil, nil)
	stampCard(t, s, d3, 1)
	stampTransitions(t, s, d3, 8, 20)
	stampCard(t, s, cIdle, 1)
	stampMessage(t, s, m1, 2)
	stampMessage(t, s, mDevWait, 10)
	stampTurnTimes(t, s, dev3.Claim, 3, secPtr(4), secPtr(12), nil, nil)
	stampMessage(t, s, m2, 15)
	assertAllViewsQueued(t, s, p3.ID, r3, cIdle, "cIdleFloor@30", "directed_message", secPtr(12), 30)
}

func runUnknownHistorySubtest(t *testing.T, s *Store) {
	t.Helper()
	rev := strings.Repeat("c", 40)

	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-unk"))
	b := workBoard{t, s, p.ID}
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})

	dUnkDone := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dUnkDone"})
	dKnownOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dKnownOverlap"})
	dKnownGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dKnownGap"})
	dInconsistent := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dInconsistent"})
	dNever := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dNever"})

	seedLegacyCardTransition(b, r, "coordinator", dKnownOverlap, "done", rev, "done")
	seedLegacyCardTransition(b, r, "coordinator", dKnownGap, "done", rev, "done")
	seedLegacyCardTransition(b, r, "coordinator", dInconsistent, "done", rev, "done")

	cUnkDepOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cUnkDepOverlap", DependsOn: []string{dUnkDone, dKnownOverlap}})
	cUnkDepGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cUnkDepGap", DependsOn: []string{dUnkDone, dKnownGap}})
	cInconsistentDep := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cInconsistentDep", DependsOn: []string{dInconsistent}})
	cNilCreatedOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cNilCreatedOverlap", DependsOn: []string{dKnownOverlap}})
	cNilCreatedNever := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cNilCreatedNever", DependsOn: []string{dNever}})

	moveCard(b, r, "coordinator", dKnownOverlap, "development", 2, "", "reopen")
	moveCard(b, r, "coordinator", dKnownGap, "development", 2, "", "reopen")

	b.sql(`UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, dUnkDone)
	b.sql(`UPDATE request_cards SET record=json_set(record,'$.state','development') WHERE id=?`, dInconsistent)
	b.sql(`UPDATE request_cards SET created_at=NULL WHERE id=?`, cNilCreatedOverlap)
	b.sql(`UPDATE request_cards SET created_at=NULL WHERE id=?`, cNilCreatedNever)

	m1 := b.act(r, "owner", "", "message", RequestInput{Recipient: cUnkDepOverlap, Text: "p1"})
	m2 := b.act(r, "owner", "", "message", RequestInput{Recipient: cUnkDepGap, Text: "p2"})
	m3 := b.act(r, "owner", "", "message", RequestInput{Recipient: cInconsistentDep, Text: "p3"})
	m4 := b.act(r, "owner", "", "message", RequestInput{Recipient: cNilCreatedOverlap, Text: "p4"})
	m5 := b.act(r, "owner", "", "message", RequestInput{Recipient: cNilCreatedNever, Text: "p5"})

	stampRequest(t, s, r, 0, secPtr(5), nil)
	for _, id := range []string{dUnkDone, dKnownOverlap, dKnownGap, dInconsistent, dNever} {
		stampCard(t, s, id, 0)
	}
	for _, id := range []string{cUnkDepOverlap, cUnkDepGap, cInconsistentDep} {
		stampCard(t, s, id, 6)
	}
	stampTransitions(t, s, dKnownOverlap, 10, 20)
	stampTransitions(t, s, dKnownGap, 10, 15)
	stampTransitions(t, s, dInconsistent, 10)
	stampMessage(t, s, m1, 15)
	stampMessage(t, s, m2, 20)
	stampMessage(t, s, m3, 15)
	stampMessage(t, s, m4, 15)
	stampMessage(t, s, m5, 15)

	assertAllViewsQueued(t, s, p.ID, r, cUnkDepOverlap, "cUnkDepOverlap@30", "directed_message", nil, 30)
	assertAllViewsQueued(t, s, p.ID, r, cUnkDepGap, "cUnkDepGap@30", "directed_message", secPtr(20), 30)
	assertAllViewsQueued(t, s, p.ID, r, cInconsistentDep, "cInconsistentDep@30", "directed_message", nil, 30)
	assertAllViewsQueued(t, s, p.ID, r, cNilCreatedOverlap, "cNilCreatedOverlap@30", "directed_message", nil, 30)
	assertAllViewsQueued(t, s, p.ID, r, cNilCreatedNever, "cNilCreatedNever@30", "directed_message", secPtr(15), 30)

	// Dominated uncertainty: block floor T25 is later than both dirSince T15 and unknown work start.
	pDom, _ := seedAt(t, s, filepath.Join(t.TempDir(), "q-unk-dom"))
	bDom := workBoard{t, s, pDom.ID}
	rDom := bDom.create()
	cb := bDom.start(rDom, "coordinator")
	bDom.act(rDom, "coordinator", "", "start", RequestInput{})
	dUnkDom := bDom.act(rDom, "coordinator", "", "add-card", RequestInput{Title: "dUnkDom"})
	cDom := bDom.act(rDom, "coordinator", "", "add-card", RequestInput{Title: "cDom", DependsOn: []string{dUnkDom}})
	if err := bDom.FinishACPWithObservation(t.Context(), cb, "wire error", ACPTurnFinish{FailureKind: "wire_error"}); err != nil {
		t.Fatal(err)
	}
	mDom := bDom.act(rDom, "owner", "", "message", RequestInput{Recipient: cDom, Text: "ping"})
	mUnblk := bDom.act(rDom, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "unblock"})
	bDom.sql(`UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, dUnkDom)

	stampRequest(t, s, rDom, 0, secPtr(5), nil)
	stampCard(t, s, dUnkDom, 0)
	stampCard(t, s, cDom, 6)
	stampTurnTimes(t, s, cb.Claim, 1, secPtr(2), secPtr(12), nil, secPtr(25))
	stampMessage(t, s, mDom, 15)
	stampMessage(t, s, mUnblk, 25)
	assertAllViewsQueued(t, s, pDom.ID, rDom, cDom, "cDom@30", "directed_message", secPtr(25), 30)
}

func TestMetricsQueuedSinceDirectedWorkOverlapAndGaps(t *testing.T) {
	s := openTest(t)
	t.Run("OverlapGapTouchRecompAndStageExit", func(t *testing.T) {
		runOverlapGapSubtest(t, s)
	})
	t.Run("ConsumptionAndSuppressionFloors", func(t *testing.T) {
		runConsumptionAndFloorSubtest(t, s)
	})
	t.Run("UnknownHistoryAndDominatedUncertainty", func(t *testing.T) {
		runUnknownHistorySubtest(t, s)
	})
}

type liveDepWaitCaseIDs struct {
	p1, r1                       string
	d1, dA, dB, dC, dD           string
	cReopen, cGap, cOverlap      string
	p2, r2                       string
	cStageSwitch, cDevStage      string
	cSelfDone, cNilCreated       string
	cUncertainBridge, cKnownFull string
}

func moveCard(b workBoard, reqID, actor, cardID, state string, ver int64, rev, reason string) {
	b.Helper()
	b.act(reqID, actor, cardID, "move", RequestInput{
		State:           state,
		ExpectedVersion: ver,
		Revision:        rev,
		Reason:          reason,
	})
}

// seedLegacyCardTransition writes synthetic/historical card transition rows for
// metrics tests that inspect pre-hardening or corrupt DB timelines directly.
func seedLegacyCardTransition(b workBoard, reqID, actor, cardID, state, rev, reason string) {
	b.Helper()
	var raw []byte
	if err := b.db.QueryRowContext(b.Context(), `SELECT record FROM request_cards WHERE request_id=? AND id=?`, reqID, cardID).Scan(&raw); err != nil {
		b.Fatal(err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(raw, &c); err != nil {
		b.Fatal(err)
	}
	old := c.State
	c.State = state
	c.Version++
	if rev != "" || c.State == "development" || c.State == "planned" {
		c.Revision = rev
	}
	updated, err := json.Marshal(c)
	if err != nil {
		b.Fatal(err)
	}
	b.sql(`UPDATE request_cards SET record=? WHERE id=?`, string(updated), c.ID)
	tr := domain.CardTransition{
		RequestID: reqID, CardID: c.ID, From: old, To: c.State,
		Revision: c.Revision, Version: c.Version, Author: actor, Reason: reason,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	trRaw, err := json.Marshal(tr)
	if err != nil {
		b.Fatal(err)
	}
	b.sql(`INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)`, string(trRaw), reqID, c.ID)
}

func setupLiveDepWaitCaseA(t *testing.T, s *Store) liveDepWaitCaseIDs {
	t.Helper()
	p1, _ := seedAt(t, s, filepath.Join(t.TempDir(), "dep-wait-a"))
	b := workBoard{t, s, p1.ID}
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})

	rev := strings.Repeat("a", 40)
	d1 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "d1"})
	dA := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dA"})
	dB := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dB"})
	dC := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dC"})
	dD := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dD"})
	seedLegacyCardTransition(b, r, "coordinator", d1, "done", rev, "d1 done")
	seedLegacyCardTransition(b, r, "coordinator", dB, "done", rev, "dB done")
	seedLegacyCardTransition(b, r, "coordinator", dD, "done", rev, "dD done")

	cReopen := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cReopen", DependsOn: []string{d1}})
	cGap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cGap", DependsOn: []string{dA, dB}})
	cOverlap := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cOverlap", DependsOn: []string{dC, dD}})

	seedLegacyCardTransition(b, r, "coordinator", dA, "done", rev, "dA done")
	seedLegacyCardTransition(b, r, "coordinator", dC, "done", rev, "dC done")
	moveCard(b, r, "coordinator", dD, "development", 2, "", "dD reopen")
	moveCard(b, r, "coordinator", dB, "development", 2, "", "dB reopen")
	moveCard(b, r, "coordinator", d1, "development", 2, "", "d1 reopen")

	mDir := b.act(r, "owner", "", "message", RequestInput{Recipient: cGap, Text: "status check"})
	stampRequest(t, s, r, 0, secPtr(5), nil)
	for _, id := range []string{d1, dA, dB, dC, dD} {
		stampCard(t, s, id, 0)
	}
	for _, id := range []string{cReopen, cGap, cOverlap} {
		stampCard(t, s, id, 20)
	}
	stampTransitions(t, s, d1, 10, 80)
	stampTransitions(t, s, dA, 40)
	stampTransitions(t, s, dB, 10, 70)
	stampTransitions(t, s, dC, 50)
	stampTransitions(t, s, dD, 10, 40)
	stampMessage(t, s, mDir, 85)

	return liveDepWaitCaseIDs{
		p1: p1.ID, r1: r, d1: d1, dA: dA, dB: dB, dC: dC, dD: dD,
		cReopen: cReopen, cGap: cGap, cOverlap: cOverlap,
	}
}

func setupLiveDepWaitCaseB(t *testing.T, s *Store, ids *liveDepWaitCaseIDs) {
	t.Helper()
	p2, _ := seedAt(t, s, filepath.Join(t.TempDir(), "dep-wait-b"))
	b := workBoard{t, s, p2.ID}
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})

	rev := strings.Repeat("b", 40)
	d2 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "d2"})
	seedLegacyCardTransition(b, r, "coordinator", d2, "done", rev, "d2 done")
	dUnkDone := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dUnkDone"})
	dAlways := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dAlways"})

	cSwitch := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cSwitch", DependsOn: []string{d2}})
	cDev := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cDev", DependsOn: []string{d2}})
	cSelf := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cSelf", DependsOn: []string{d2}})
	cNil := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cNil", DependsOn: []string{d2}})
	cBridge := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cBridge", DependsOn: []string{d2, dUnkDone}})
	cSpan := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cSpan", DependsOn: []string{dAlways, dUnkDone}})

	seedLegacyCardTransition(b, r, "coordinator", cSwitch, "development", "", "start switch")
	seedLegacyCardTransition(b, r, "coordinator", cDev, "development", "", "start dev")
	seedLegacyCardTransition(b, r, "coordinator", cSelf, "done", rev, "done early")
	moveCard(b, r, "coordinator", d2, "development", 2, "", "reopen d2")
	seedLegacyCardTransition(b, r, "coordinator", cSwitch, "planned", "", "back to planned")
	seedLegacyCardTransition(b, r, "coordinator", cSelf, "planned", "", "reopen self")

	b.sql(`UPDATE request_cards SET created_at=NULL WHERE id=?`, cNil)
	b.sql(`UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, dUnkDone)

	stampRequest(t, s, r, 0, secPtr(5), nil)
	for _, id := range []string{d2, dUnkDone, dAlways} {
		stampCard(t, s, id, 0)
	}
	for _, id := range []string{cSwitch, cDev, cSelf, cBridge, cSpan} {
		stampCard(t, s, id, 20)
	}
	stampTransitions(t, s, d2, 10, 40)
	stampTransitions(t, s, cSwitch, 30, 50)
	stampTransitions(t, s, cDev, 30)
	stampTransitions(t, s, cSelf, 30, 60)

	ids.p2 = p2.ID
	ids.r2 = r
	ids.cStageSwitch = cSwitch
	ids.cDevStage = cDev
	ids.cSelfDone = cSelf
	ids.cNilCreated = cNil
	ids.cUncertainBridge = cBridge
	ids.cKnownFull = cSpan
}

func depWaitsByCard(items []LiveDependencyWaitItem) map[string]LiveDependencyWaitItem {
	out := make(map[string]LiveDependencyWaitItem, len(items))
	for _, item := range items {
		out[item.CardID] = item
	}
	return out
}

func assertDepWaitItem(t *testing.T, label string, item LiveDependencyWaitItem, ok bool, wantStage, wantCreated string, wantElapsed *int64) {
	t.Helper()
	if !ok {
		t.Fatalf("%s: missing from live.dependency_waiting", label)
	}
	if wantStage != "" && item.Stage != wantStage {
		t.Fatalf("%s: stage=%s, want %s", label, item.Stage, wantStage)
	}
	if wantCreated == "" {
		if item.CreatedAt != nil {
			t.Fatalf("%s: want nil created_at, got %s", label, *item.CreatedAt)
		}
	} else if item.CreatedAt == nil || *item.CreatedAt != wantCreated {
		t.Fatalf("%s: created_at=%v, want %s", label, item.CreatedAt, wantCreated)
	}
	if wantElapsed == nil {
		assertIntPtr(t, label+".ElapsedMS", item.ElapsedMS, 0, false)
	} else {
		assertIntPtr(t, label+".ElapsedMS", item.ElapsedMS, *wantElapsed, true)
	}
}

func assertSingleDepWait(t *testing.T, label string, items []LiveDependencyWaitItem, wantStage, wantCreated string, wantElapsed *int64) {
	t.Helper()
	if len(items) != 1 {
		t.Fatalf("%s: want 1 live.dependency_waiting item, got %+v", label, items)
	}
	assertDepWaitItem(t, label, items[0], true, wantStage, wantCreated, wantElapsed)
}

func TestMetricsLiveDependencyWaitContinuousElapsed(t *testing.T) {
	s := openTest(t)
	ids := setupLiveDepWaitCaseA(t, s)
	setupLiveDepWaitCaseB(t, s, &ids)

	p1At90, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: ids.p1, Period: MetricsPeriod{AsOf: tsAt(90)}})
	if err != nil {
		t.Fatal(err)
	}
	waits1 := depWaitsByCard(p1At90.Live.DependencyWaiting)
	assertDepWaitItem(t, "cReopen@90", waits1[ids.cReopen], true, "planned", tsStr(20), secPtr(10000))
	assertDepWaitItem(t, "cGap@90", waits1[ids.cGap], true, "planned", tsStr(20), secPtr(20000))
	assertDepWaitItem(t, "cOverlap@90", waits1[ids.cOverlap], true, "planned", tsStr(20), secPtr(70000))

	// docs+tests-3: directed message makes dependency-waiting card eligible in live.queued simultaneously.
	qMap := make(map[string]LiveQueuedItem, len(p1At90.Live.Queued))
	for _, q := range p1At90.Live.Queued {
		qMap[q.Participant] = q
	}
	qGap, ok := qMap[ids.cGap]
	if !ok || qGap.QueueReason != "directed_message" || qGap.QueuedSince == nil || *qGap.QueuedSince != tsStr(85) {
		t.Fatalf("expected directed cGap at T85 in live.queued alongside dependency_waiting: %+v (ok=%v)", qGap, ok)
	}
	assertIntPtr(t, "qGap.ElapsedMS", qGap.ElapsedMS, 5000, true)

	// Historical AsOf predating reopen clamps elapsed_ms to 0 for both single-dep and multi-dep gap cases.
	cReopenAt50, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cReopen, Period: MetricsPeriod{AsOf: tsAt(50)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cReopen@50", cReopenAt50.Live.DependencyWaiting, "planned", tsStr(20), secPtr(0))
	cGapAt35, err := s.CardMetrics(t.Context(), CardMetricsQuery{CardID: ids.cGap, Period: MetricsPeriod{AsOf: tsAt(35)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cGap@35", cGapAt35.Live.DependencyWaiting, "planned", tsStr(20), secPtr(0))

	p2At90, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: ids.p2, Period: MetricsPeriod{AsOf: tsAt(90)}})
	if err != nil {
		t.Fatal(err)
	}
	waits2 := depWaitsByCard(p2At90.Live.DependencyWaiting)
	assertDepWaitItem(t, "cStageSwitch@90", waits2[ids.cStageSwitch], true, "planned", tsStr(20), secPtr(50000))
	assertDepWaitItem(t, "cDevStage@90", waits2[ids.cDevStage], true, "development", tsStr(20), secPtr(50000))
	assertDepWaitItem(t, "cSelfDone@90", waits2[ids.cSelfDone], true, "planned", tsStr(20), secPtr(30000))
	assertDepWaitItem(t, "cNilCreated@90", waits2[ids.cNilCreated], true, "planned", "", nil)
	assertDepWaitItem(t, "cUncertainBridge@90", waits2[ids.cUncertainBridge], true, "planned", tsStr(20), nil)
	assertDepWaitItem(t, "cKnownFull@90", waits2[ids.cKnownFull], true, "planned", tsStr(20), secPtr(70000))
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

func TestMetricsDoneToDevelopmentCountsAsReworkReturn(t *testing.T) {
	b := board(t)
	r := b.createLegacy()
	b.act(r, "coordinator", "", "start", RequestInput{})
	card := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "done rework"})
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)

	moveCard(b, r, card, card, "development", 1, "", "")
	moveCard(b, r, card, card, "review", 2, sha1, "")
	moveCard(b, r, "coordinator", card, "done", 3, "", "accepted first pass")
	moveCard(b, r, "coordinator", card, "development", 4, "", "revmux major finding")
	moveCard(b, r, card, card, "review", 5, sha2, "")
	moveCard(b, r, "coordinator", card, "done", 6, "", "accepted after fix")
	b.act(r, "coordinator", "", "close", RequestInput{Revision: sha2, Verification: "verified", Summary: "ok"})

	stampRequest(t, b.Store, r, 0, secPtr(5), secPtr(70))
	stampCard(t, b.Store, card, 5)
	stampTransitions(t, b.Store, card, 10, 20, 30, 40, 50, 60)

	assertDoneReworkBeforeAndWindow(t, b, r, card)
	assertDoneReworkFullWindow(t, b, r, card)
}

func assertDoneReworkBeforeAndWindow(t *testing.T, b workBoard, r, card string) {
	t.Helper()
	beforeReopen, err := b.CardMetrics(t.Context(), CardMetricsQuery{
		CardID: card, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(40), AsOf: tsAt(80)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if beforeReopen.Quality.LifetimeReworkReturns != 0 || beforeReopen.Quality.ReworkReturns != 0 {
		t.Fatalf("expected 0 reworks before T=40, got %+v", beforeReopen.Quality)
	}
	assertBoolPtr(t, "beforeReopen.FirstPassAccepted", beforeReopen.Quality.FirstPassAccepted, true, true)

	reopenWin := MetricsPeriod{From: tsPtr(35), To: tsPtr(45), AsOf: tsAt(80)}
	pWin, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: reopenWin})
	if err != nil {
		t.Fatal(err)
	}
	rWin, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: reopenWin})
	if err != nil {
		t.Fatal(err)
	}
	cWin, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: card, Period: reopenWin})
	if err != nil {
		t.Fatal(err)
	}
	if pWin.Quality.ReworkReturns != 1 || pWin.Quality.ReviewReturns != 0 ||
		rWin.Quality.ReworkReturns != 1 || rWin.Quality.ReviewReturns != 0 ||
		cWin.Quality.ReworkReturns != 1 || cWin.Quality.ReviewReturns != 0 ||
		cWin.Quality.LifetimeReworkReturns != 1 {
		t.Fatalf("expected rework_returns=1 and review_returns=0 in [35,45): proj=%+v req=%+v card=%+v", pWin.Quality, rWin.Quality, cWin.Quality)
	}
}

func assertDoneReworkFullWindow(t *testing.T, b workBoard, r, card string) {
	t.Helper()
	fullWin := MetricsPeriod{From: tsPtr(0), To: tsPtr(80), AsOf: tsAt(80)}
	pFull, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: fullWin})
	if err != nil {
		t.Fatal(err)
	}
	rFull, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: fullWin})
	if err != nil {
		t.Fatal(err)
	}
	cFull, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: card, Period: fullWin})
	if err != nil {
		t.Fatal(err)
	}
	if pFull.Quality.ReworkReturns != 1 || pFull.Quality.ReviewReturns != 0 || pFull.Quality.FirstPassAcceptedCards != 0 ||
		pFull.Quality.CompletedReviewIterations != 2 || pFull.Quality.CompletedCards != 1 ||
		rFull.Quality.ReworkReturns != 1 || rFull.Quality.FirstPassAcceptedCards != 0 ||
		cFull.Quality.ReworkReturns != 1 || cFull.Quality.LifetimeReworkReturns != 1 || cFull.Quality.LifetimeReviewSubmissions != 2 {
		t.Fatalf("unexpected full quality after done rework: proj=%+v req=%+v card=%+v", pFull.Quality, rFull.Quality, cFull.Quality)
	}
	assertBoolPtr(t, "cFull.FirstPassAccepted", cFull.Quality.FirstPassAccepted, false, true)
}

func runConsultationExchange(t *testing.T, b workBoard, r, cardID string, coordMsgSec, devClaimSec, devPromptSec, devReplySec, devEndSec int64) {
	t.Helper()
	coord := b.start(r, "coordinator")
	qMsg := b.act(r, "coordinator", "", "message", RequestInput{Recipient: cardID, Text: "consult question"})
	stampMessage(t, b.Store, qMsg, coordMsgSec)
	b.end(coord)
	stampTurnTimes(t, b.Store, coord.Claim, coordMsgSec-1, secPtr(coordMsgSec), secPtr(coordMsgSec), nil, nil)

	dev := b.start(r, cardID)
	rMsg := b.act(r, cardID, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "consult advice"})
	stampMessage(t, b.Store, rMsg, devReplySec)
	b.end(dev)
	stampTurnTimes(t, b.Store, dev.Claim, devClaimSec, secPtr(devPromptSec), secPtr(devEndSec), nil, nil)
}

func TestMetricsConsultationQueuedSinceAndDirectedTurnPreservation(t *testing.T) {
	// Case 1: approve-card + directed message must report QueuedSince at approval time (T30),
	// never backdating to card creation (T10) or consultation end (T20).
	b1 := board(t)
	r1 := b1.create()
	coord := b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", "", "start", RequestInput{})
	stampRequest(t, b1.Store, r1, 0, secPtr(5), nil)
	c1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "Consult 1", Consultation: true})
	stampCard(t, b1.Store, c1, 10)
	q1 := b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: c1, Text: "question"})
	stampMessage(t, b1.Store, q1, 12)
	b1.end(coord)
	stampTurnTimes(t, b1.Store, coord.Claim, 1, secPtr(2), secPtr(13), nil, nil)

	dev := b1.start(r1, c1)
	r1Msg := b1.act(r1, c1, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "reply"})
	stampMessage(t, b1.Store, r1Msg, 18)
	b1.end(dev)
	stampTurnTimes(t, b1.Store, dev.Claim, 15, secPtr(16), secPtr(20), nil, nil)

	coord = b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", c1, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "approved"})
	stampTransitions(t, b1.Store, c1, 30)
	m1 := b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: c1, Text: "start revised work"})
	stampMessage(t, b1.Store, m1, 35)
	b1.end(coord)
	stampTurnTimes(t, b1.Store, coord.Claim, 25, secPtr(26), secPtr(36), nil, nil)

	rm1, err := b1.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r1, Period: MetricsPeriod{AsOf: tsAt(40)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm1.Live.Queued) != 1 || rm1.Live.Queued[0].Participant != c1 {
		t.Fatalf("expected c1 queued, got %+v", rm1.Live.Queued)
	}
	assertQueuedAt(t, "approve+directed", rm1.Live.Queued[0], 30)

	// Case 2: approved card with unfinished dep runs a directed turn (leaving Consumed=0);
	// once the dep finishes, the unconsumed planned->planned approval wake MUST survive.
	b2 := board(t)
	r2 := b2.create()
	coord2 := b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "start", RequestInput{})
	stampRequest(t, b2.Store, r2, 0, secPtr(5), nil)
	d0 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "Dep 0"})
	c2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "Consult 2", Consultation: true})
	stampCard(t, b2.Store, d0, 10)
	stampCard(t, b2.Store, c2, 10)
	q2 := b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: c2, Text: "question"})
	stampMessage(t, b2.Store, q2, 12)
	b2.end(coord2)
	stampTurnTimes(t, b2.Store, coord2.Claim, 1, secPtr(2), secPtr(13), nil, nil)

	dev2 := b2.start(r2, c2)
	r2Msg := b2.act(r2, c2, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "reply"})
	stampMessage(t, b2.Store, r2Msg, 18)
	b2.end(dev2)
	stampTurnTimes(t, b2.Store, dev2.Claim, 15, secPtr(16), secPtr(20), nil, nil)

	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", c2, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "depends on d0", DependsOn: []string{d0}})
	stampTransitions(t, b2.Store, c2, 30)
	dirBeforeDep := b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: c2, Text: "clarify while dep open"})
	stampMessage(t, b2.Store, dirBeforeDep, 34)
	b2.end(coord2)
	stampTurnTimes(t, b2.Store, coord2.Claim, 25, secPtr(26), secPtr(35), nil, nil)

	// Directed turn runs while d0 is unfinished -> consumed stays 0, consumedAt becomes T36 > T30.
	dev2 = b2.start(r2, c2)
	ackMsg := b2.act(r2, c2, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "waiting on d0"})
	stampMessage(t, b2.Store, ackMsg, 37)
	b2.end(dev2)
	stampTurnTimes(t, b2.Store, dev2.Claim, 35, secPtr(36), secPtr(38), nil, nil)

	// Consume coordinator wake from ackMsg, then finish d0 at T50.
	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "noted"})
	b2.end(coord2)
	stampTurnTimes(t, b2.Store, coord2.Claim, 39, secPtr(40), secPtr(41), nil, nil)

	d0Turn := b2.start(r2, d0)
	b2.act(r2, d0, d0, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b2.act(r2, d0, d0, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b2.end(d0Turn)
	stampTurnTimes(t, b2.Store, d0Turn.Claim, 42, secPtr(43), secPtr(46), nil, nil)

	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", d0, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "d0 done"})
	stampTransitions(t, b2.Store, d0, 44, 45, 50)
	dirAfterDep := b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: c2, Text: "d0 is ready"})
	stampMessage(t, b2.Store, dirAfterDep, 55)
	b2.end(coord2)
	stampTurnTimes(t, b2.Store, coord2.Claim, 48, secPtr(49), secPtr(56), nil, nil)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: tsAt(60)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != c2 || rm2.Live.Queued[0].QueuedSince == nil || *rm2.Live.Queued[0].QueuedSince != tsStr(50) {
		t.Fatalf("expected unconsumed planned->planned approval wake preserved at T50, got %+v", rm2.Live.Queued)
	}

	// Case 3: pending card with wake > consumed + directed message at T35 must use only dirSince (T35).
	b3 := board(t)
	r3 := b3.create()
	coord3 := b3.start(r3, "coordinator")
	b3.act(r3, "coordinator", "", "start", RequestInput{})
	stampRequest(t, b3.Store, r3, 0, secPtr(5), nil)
	c3 := b3.act(r3, "coordinator", "", "add-card", RequestInput{Title: "Pending directed", Consultation: true})
	stampCard(t, b3.Store, c3, 10)
	m3 := b3.act(r3, "coordinator", "", "message", RequestInput{Recipient: c3, Text: "consult now"})
	stampMessage(t, b3.Store, m3, 35)
	b3.end(coord3)
	stampTurnTimes(t, b3.Store, coord3.Claim, 1, secPtr(2), secPtr(36), nil, nil)
	if _, err := b3.db.ExecContext(t.Context(), `UPDATE acp_assignments SET wake=1,consumed=0 WHERE request_id=? AND participant=?`, r3, c3); err != nil {
		t.Fatal(err)
	}
	rm3, err := b3.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r3, Period: MetricsPeriod{AsOf: tsAt(40)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm3.Live.Queued) != 1 || rm3.Live.Queued[0].Participant != c3 {
		t.Fatalf("expected c3 queued, got %+v", rm3.Live.Queued)
	}
	assertQueuedAt(t, "pending+wake+directed", rm3.Live.Queued[0], 35)
}

func TestMetricsApproveCardDependsOnIntervalHistory(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	stampRequest(t, b.Store, r, 0, secPtr(5), nil)
	d0 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "d0"})
	dUnf := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dUnf"})
	dOld := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dOld"})
	dNew := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "dNew"})
	cAdd := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cAdd", Consultation: true})
	cRemove := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cRemove", DependsOn: []string{dUnf}, Consultation: true})
	cReplace := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "cReplace", DependsOn: []string{dOld}, Consultation: true})
	for _, id := range []string{d0, dUnf, dOld, dNew, cAdd, cRemove, cReplace} {
		stampCard(t, b.Store, id, 10)
	}
	qAdd := b.act(r, "coordinator", "", "message", RequestInput{Recipient: cAdd, Text: "consult cAdd"})
	stampMessage(t, b.Store, qAdd, 12)
	b.end(coord)
	stampTurnTimes(t, b.Store, coord.Claim, 1, secPtr(2), secPtr(12), nil, nil)

	// Complete consultation exchanges for all 3 cards.
	devAdd := b.start(r, cAdd)
	rAdd := b.act(r, cAdd, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "advice cAdd"})
	stampMessage(t, b.Store, rAdd, 15)
	b.end(devAdd)
	stampTurnTimes(t, b.Store, devAdd.Claim, 13, secPtr(14), secPtr(16), nil, nil)
	runConsultationExchange(t, b, r, cRemove, 17, 18, 19, 20, 21)
	runConsultationExchange(t, b, r, cReplace, 22, 23, 24, 25, 26)

	// Finish dOld at T25 before approvals at T40.
	b.act(r, dOld, dOld, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, dOld, dOld, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
	b.act(r, "coordinator", dOld, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "dOld done"})
	stampTransitions(t, b.Store, dOld, 20, 22, 25)

	// Approve all 3 cards at T40 with changed depends_on: []->[d0], [dUnf]->[], [dOld]->[dNew].
	b.act(r, "coordinator", cAdd, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "add d0", DependsOn: []string{d0}})
	b.act(r, "coordinator", cRemove, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "clear dUnf", DependsOn: []string{}})
	b.act(r, "coordinator", cReplace, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "swap dOld->dNew", DependsOn: []string{dNew}})
	stampTransitions(t, b.Store, cAdd, 40)
	stampTransitions(t, b.Store, cRemove, 40)
	stampTransitions(t, b.Store, cReplace, 40)

	// Live dependency waits at T50 (cAdd waiting since T40 => 10s, NOT 40s) and T55 (cReplace waiting since T40 => 15s, gap [25,40]).
	cAddLive, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cAdd, Period: MetricsPeriod{AsOf: tsAt(50)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cAdd@50", cAddLive.Live.DependencyWaiting, "planned", tsStr(10), secPtr(10000))

	cRepLive, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cReplace, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(55), AsOf: tsAt(55)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cReplace@55", cRepLive.Live.DependencyWaiting, "planned", tsStr(10), secPtr(15000))
	// Historical cReplace in [0,55): [10,25] (dOld) + [40,55] (dNew) = 30s dep wait; [25,40] = 15s queue.
	assertIntPtr(t, "cReplace.DepWait", cRepLive.Flow.DependencyWaitInPeriod.TotalMS, 30000, true)
	assertIntPtr(t, "cReplace.Queue", cRepLive.Flow.QueueTimeInPeriod.TotalMS, 15000, true)

	// Historical cAdd before approval [0,35): zero dep wait, 25s queue.
	cAddPre, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cAdd, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(35), AsOf: tsAt(50)}})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cAddPre.DepWait", cAddPre.Flow.DependencyWaitInPeriod.TotalMS, 0, true)
	assertIntPtr(t, "cAddPre.Queue", cAddPre.Flow.QueueTimeInPeriod.TotalMS, 25000, true)

	// Finish d0 at T60, move cAdd to development at T70 and cRemove to development at T60.
	b.act(r, d0, d0, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, d0, d0, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
	b.act(r, "coordinator", d0, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "d0 done"})
	stampTransitions(t, b.Store, d0, 50, 55, 60)
	b.act(r, cAdd, cAdd, "move", RequestInput{State: "development", ExpectedVersion: 2})
	stampTransitions(t, b.Store, cAdd, 40, 70)
	b.act(r, cRemove, cRemove, "move", RequestInput{State: "development", ExpectedVersion: 2})
	stampTransitions(t, b.Store, cRemove, 40, 60)

	// Historical cAdd in [0,80): [40,60] = 20s dep wait; [10,40] + [60,70] = 40s queue.
	cAddFull, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cAdd, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(80), AsOf: tsAt(80)}})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cAddFull.DepWait", cAddFull.Flow.DependencyWaitInPeriod.TotalMS, 20000, true)
	assertIntPtr(t, "cAddFull.Queue", cAddFull.Flow.QueueTimeInPeriod.TotalMS, 40000, true)

	// Historical cRemove in [0,70): [10,40] = 30s dep wait preserved; [40,60] = 20s queue.
	cRemFull, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cRemove, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(70), AsOf: tsAt(70)}})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cRemFull.DepWait", cRemFull.Flow.DependencyWaitInPeriod.TotalMS, 30000, true)
	assertIntPtr(t, "cRemFull.Queue", cRemFull.Flow.QueueTimeInPeriod.TotalMS, 20000, true)
}

func assertReviewFlowMetricsResults(t *testing.T, b workBoard, r, cA, cB, cC string) {
	t.Helper()
	period := MetricsPeriod{From: tsPtr(0), To: tsPtr(100), AsOf: tsAt(100)}
	repA, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cA, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cA.ReviewMS", repA.Flow.StageTime["review"].TotalMS, 75000, true)
	if repA.Quality.ReviewSubmissions != 3 || repA.Quality.ReviewReturns != 2 || repA.Quality.ReworkReturns != 2 {
		t.Fatalf("unexpected Card A quality: %+v", repA.Quality)
	}
	assertBoolPtr(t, "cA.FirstPassAccepted", repA.Quality.FirstPassAccepted, false, true)

	repB, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cB, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cB.PlannedMS", repB.Flow.StageTime["planned"].TotalMS, 50000, true)
	assertIntPtr(t, "cB.DepWaitMS", repB.Flow.DependencyWaitInPeriod.TotalMS, 25000, true)
	assertIntPtr(t, "cB.QueueMS", repB.Flow.QueueTimeInPeriod.TotalMS, 25000, true)
	assertIntPtr(t, "cB.ReviewMS", repB.Flow.StageTime["review"].TotalMS, 28000, true)
	if repB.Quality.ReviewSubmissions != 1 || repB.Quality.ReviewReturns != 0 || repB.Quality.ReworkReturns != 0 {
		t.Fatalf("unexpected Card B quality: %+v", repB.Quality)
	}
	assertBoolPtr(t, "cB.FirstPassAccepted", repB.Quality.FirstPassAccepted, true, true)

	repC, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cC, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertIntPtr(t, "cC.TestingMS", repC.Flow.StageTime["testing"].TotalMS, 65000, true)
	if repC.Quality.ReviewSubmissions != 2 || repC.Quality.ReviewReturns != 0 || repC.Quality.ReworkReturns != 1 {
		t.Fatalf("unexpected Card C quality: %+v", repC.Quality)
	}
	assertBoolPtr(t, "cC.FirstPassAccepted", repC.Quality.FirstPassAccepted, false, true)

	reqRep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	if reqRep.Quality.CompletedCards != 3 || reqRep.Quality.ReviewedCompletedCards != 3 ||
		reqRep.Quality.ReviewSubmissions != 6 || reqRep.Quality.ReviewReturns != 2 || reqRep.Quality.ReworkReturns != 3 ||
		reqRep.Quality.FirstPassAcceptedCards != 1 {
		t.Fatalf("unexpected aggregate review_flow quality: %+v", reqRep.Quality)
	}
}

// TestMetricsReviewFlowDependenciesRevocationStageTimeAndQuality verifies:
//   - Dependency wait intervals before and after revocation (both historical
//     DependencyWaitInPeriod/QueueTimeInPeriod and Live.DependencyWaiting).
//   - Continuous review stage duration across in-stage actions (rework,
//     resubmit, accept, dependency_invalidated) without stage-age reset.
//   - Review-flow quality counters: 2 returns from review + 2 resubmissions ->
//     3 submissions, 2 review returns, 2 rework returns, 1 completion;
//     rework from testing -> ReworkReturns=1, ReviewReturns=0;
//     dependency_invalidated, accept, and re-accept -> 0 counters.
//   - Unknown protocol fails closed (never queued).
func TestMetricsReviewFlowDependenciesRevocationStageTimeAndQuality(t *testing.T) {
	b := board(t)
	r := b.create()
	ca := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	cA := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Card A"})
	cB := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Card B", DependsOn: []string{cA}})
	cC := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Card C"})
	b.end(ca)

	shaA1 := strings.Repeat("a", 40)
	shaA2 := strings.Repeat("b", 40)
	shaA3 := strings.Repeat("c", 40)
	shaB1 := strings.Repeat("d", 40)
	shaC1 := strings.Repeat("e", 40)
	shaC2 := strings.Repeat("f", 40)

	b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA1})
	b.act(r, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accept 1"})
	b.act(r, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework 1"})

	stampRequest(t, b.Store, r, 0, secPtr(5), nil)
	stampCard(t, b.Store, cA, 5)
	stampCard(t, b.Store, cB, 10)
	stampCard(t, b.Store, cC, 10)
	stampTransitions(t, b.Store, cA, 10, 15, 20, 35)

	liveB42, err := b.CardMetrics(t.Context(), CardMetricsQuery{CardID: cB, Period: MetricsPeriod{AsOf: tsAt(42)}})
	if err != nil {
		t.Fatal(err)
	}
	assertSingleDepWait(t, "cB.depWait@42_after_revoke", liveB42.Live.DependencyWaiting, "planned", tsStr(10), secPtr(7000))

	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: shaA2})
	b.act(r, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "accept 2"})
	b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1})
	b.act(r, "coordinator", cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "B accept 1"})

	b.act(r, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 7, Reason: "rework 2"})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 8, Revision: shaA3})
	b.act(r, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 9, Reason: "accept 3"})
	b.act(r, "coordinator", cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "B re-accept"})

	b.act(r, cC, cC, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cC, cC, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaC1})
	b.act(r, "coordinator", cC, "move", RequestInput{State: "testing", ExpectedVersion: 3, Reason: "to testing"})
	b.act(r, "coordinator", cC, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "testing defect"})
	b.act(r, cC, cC, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: shaC2})
	b.act(r, "coordinator", cC, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "testing accepted"})

	b.act(r, "coordinator", "", "close", RequestInput{
		Revision: shaC2, Verification: "all verified", Summary: "closed all 3",
		CardVersions: []string{cA + "@10", cB + "@6", cC + "@7"},
	})
	stampRequest(t, b.Store, r, 0, secPtr(5), secPtr(90))
	stampTransitions(t, b.Store, cA, 10, 15, 20, 35, 45, 50, 70, 75, 80, 90)
	stampTransitions(t, b.Store, cB, 60, 62, 65, 70, 85, 90)
	stampTransitions(t, b.Store, cC, 15, 20, 25, 30, 40, 50, 90)

	assertReviewFlowMetricsResults(t, b, r, cA, cB, cC)

	rUnk := b.create()
	setStoreRequestProtocol(t, b.Store, rUnk, "future_v99")
	unkRep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: rUnk, Period: MetricsPeriod{AsOf: tsAt(100)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(unkRep.Live.Queued) != 0 {
		t.Fatalf("unknown protocol must never be queued in metrics: %+v", unkRep.Live.Queued)
	}
}

func assertLiveQueuedTiming(t *testing.T, label string, items []LiveQueuedItem, participant, wantReason, wantSince string, wantElapsedMS int64) {
	t.Helper()
	for _, it := range items {
		if it.Participant != participant {
			continue
		}
		if it.QueueReason != wantReason {
			t.Fatalf("%s: participant %s reason=%q want %q (%+v)", label, participant, it.QueueReason, wantReason, it)
		}
		if it.QueuedSince == nil || *it.QueuedSince != wantSince {
			t.Fatalf("%s: participant %s queued_since=%v want %q (%+v)", label, participant, it.QueuedSince, wantSince, it)
		}
		if it.ElapsedMS == nil || *it.ElapsedMS != wantElapsedMS {
			t.Fatalf("%s: participant %s elapsed_ms=%v want %d (%+v)", label, participant, it.ElapsedMS, wantElapsedMS, it)
		}
		return
	}
	t.Fatalf("%s: participant %s not found in Live.Queued: %+v", label, participant, items)
}

func stampReviewTimes(t *testing.T, s *Store, reviewID string, createdSec int64, finishedSec *int64) {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRowContext(t.Context(), "SELECT record FROM request_reviews WHERE id=?", reviewID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		t.Fatal(err)
	}
	rv.CreatedAt = tsStr(createdSec)
	if finishedSec != nil {
		rv.FinishedAt = tsStr(*finishedSec)
	} else {
		rv.FinishedAt = ""
	}
	updated, err := json.Marshal(rv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE request_reviews SET record=? WHERE id=?", string(updated), reviewID); err != nil {
		t.Fatal(err)
	}
}

// TestMetricsReviewFlowCoordinatorQueueTiming verifies that review_flow_v1
// coordinator queue timing excludes developer handoffs and dependency invalidations.
func TestMetricsReviewFlowCoordinatorQueueTiming(t *testing.T) {
	t.Run("AcceptUnblocksDependentThenDependentSubmits", func(t *testing.T) {
		b := board(t)
		r := b.create()
		c1 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "start", RequestInput{})
		cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
		cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
		b.end(c1)

		dA := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
		b.end(dA)

		// Coordinator accepts A at T12 (unblocking planned B) and ends turn at T13.
		c2 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok",
		})
		b.end(c2)

		// B runs and submits at T60 -> first real coordinator wake since T13.
		dB := b.start(r, cB)
		b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
		b.end(dB)

		stampRequest(t, b.Store, r, 0, secPtr(1), nil)
		stampCard(t, b.Store, cA, 1)
		stampCard(t, b.Store, cB, 1)
		stampTurnTimes(t, b.Store, c1.Claim, 0, secPtr(1), secPtr(2), nil, nil)
		stampTurnTimes(t, b.Store, dA.Claim, 3, secPtr(4), secPtr(9), nil, nil)
		stampTurnTimes(t, b.Store, c2.Claim, 10, secPtr(11), secPtr(13), nil, nil)
		stampTurnTimes(t, b.Store, dB.Claim, 14, secPtr(15), secPtr(60), nil, nil)
		stampTransitions(t, b.Store, cA, 5, 8, 12)
		stampTransitions(t, b.Store, cB, 20, 60)

		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(65)}})
		if err != nil {
			t.Fatal(err)
		}
		assertLiveQueuedTiming(t, "accept->B submit", rep.Live.Queued, domain.Coordinator, "ready_for_slot", tsStr(60), 5000)
	})

	t.Run("ReworkInvalidatesDependentThenPrerequisiteResubmits", func(t *testing.T) {
		b := board(t)
		r := b.create()
		c1 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "start", RequestInput{})
		cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
		cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
		b.end(c1)

		dA1 := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
		b.end(dA1)

		c2 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok",
		})
		b.end(c2)

		dB1 := b.start(r, cB)
		b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
		b.end(dB1)

		// Coordinator accepts B, then reworks A at T12 (invalidating B via dependency_invalidated) and ends turn at T13.
		c3 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cB, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "B ok",
		})
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix A",
		})
		b.end(c3)

		// A resubmits at T60 -> first real coordinator wake since T13.
		dA2 := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: strings.Repeat("c", 40),
		})
		b.end(dA2)

		stampRequest(t, b.Store, r, 0, secPtr(1), nil)
		stampCard(t, b.Store, cA, 1)
		stampCard(t, b.Store, cB, 1)
		stampTurnTimes(t, b.Store, c1.Claim, 0, secPtr(1), secPtr(2), nil, nil)
		stampTurnTimes(t, b.Store, dA1.Claim, 2, secPtr(3), secPtr(4), nil, nil)
		stampTurnTimes(t, b.Store, c2.Claim, 4, secPtr(5), secPtr(6), nil, nil)
		stampTurnTimes(t, b.Store, dB1.Claim, 6, secPtr(7), secPtr(9), nil, nil)
		stampTurnTimes(t, b.Store, c3.Claim, 10, secPtr(11), secPtr(13), nil, nil)
		stampTurnTimes(t, b.Store, dA2.Claim, 20, secPtr(25), secPtr(60), nil, nil)
		stampTransitions(t, b.Store, cA, 3, 4, 5, 12, 60)
		stampTransitions(t, b.Store, cB, 7, 8, 11, 12)

		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(65)}})
		if err != nil {
			t.Fatal(err)
		}
		assertLiveQueuedTiming(t, "dependency_invalidated->resubmit", rep.Live.Queued, domain.Coordinator, "ready_for_slot", tsStr(60), 5000)
	})
}

func TestMetricsReviewFlowBlockedFinalAcceptanceWaitsForReply(t *testing.T) {
	b := board(t)
	r := b.createReviewFlow()
	first := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	card := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	b.end(first)
	dev := b.start(r, card)
	b.act(r, card, card, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, card, card, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(dev)
	coord := b.start(r, domain.Coordinator)
	question := b.act(r, domain.Coordinator, "", "message", RequestInput{Recipient: card, Text: "follow up"})
	b.end(coord)
	failed := b.start(r, card)
	b.end(failed) // No handoff: the manual acceptance below cannot queue final closure.
	b.act(r, domain.Coordinator, card, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ready"})
	resume := b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: card, Text: "resume"})
	reply := b.start(r, card)
	answer := b.act(r, card, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "answer"})
	b.end(reply)

	stampRequest(t, b.Store, r, 0, secPtr(1), nil)
	stampCard(t, b.Store, card, 1)
	stampTransitions(t, b.Store, card, 5, 8, 25)
	stampMessage(t, b.Store, question, 12)
	stampMessage(t, b.Store, resume, 30)
	stampMessage(t, b.Store, answer, 55)
	stampTurnTimes(t, b.Store, first.Claim, 0, secPtr(1), secPtr(2), nil, nil)
	stampTurnTimes(t, b.Store, dev.Claim, 3, secPtr(4), secPtr(9), nil, nil)
	stampTurnTimes(t, b.Store, coord.Claim, 10, secPtr(11), secPtr(13), nil, nil)
	stampTurnTimes(t, b.Store, failed.Claim, 14, secPtr(15), secPtr(20), nil, secPtr(30))
	stampTurnTimes(t, b.Store, reply.Claim, 31, secPtr(32), secPtr(60), nil, nil)
	assertCoordinatorQueuedFiveSeconds(t, b, r, tsStr(60))
}

func TestMetricsReviewFlowRevokedAcceptanceDoesNotStartQueue(t *testing.T) {
	b := board(t)
	r := b.createReviewFlow()
	co := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	a := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	other := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B"})
	b.end(co)
	submitDirectCardToReview(b, r, a, strings.Repeat("a", 40))
	// B is ready for review too. Its presence alone cannot prove that
	// the coordinator handed off A or received a fresh wake at turn end.
	b.act(r, other, other, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, other, other, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("b", 40)})
	co = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ready"})
	b.act(r, domain.Coordinator, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix A"})
	b.end(co)
	dev := b.start(r, a)
	b.act(r, a, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: strings.Repeat("c", 40)})
	b.end(dev)

	tr := readStoreTransitions(t, b.Store, r, a)
	assertCoordinatorQueuedFiveSeconds(t, b, r, tr[len(tr)-1].CreatedAt)
}

func assertCoordinatorQueuedFiveSeconds(t *testing.T, b workBoard, r, submitted string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, submitted)
	if err != nil {
		t.Fatal(err)
	}
	period := MetricsPeriod{AsOf: at.Add(5 * time.Second)}
	req, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	project, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: period})
	if err != nil {
		t.Fatal(err)
	}
	assertLiveQueuedTiming(t, "request", req.Live.Queued, domain.Coordinator, "ready_for_slot", submitted, 5000)
	assertLiveQueuedTiming(t, "project", project.Live.Queued, domain.Coordinator, "ready_for_slot", submitted, 5000)
}

func TestMetricsReviewFlowQueueDuringAndAfterReview(t *testing.T) {
	rb := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	r := rb.startWithReadyWorkspace()
	cA := mustAddCardJSON(t, rb, r, "A")
	mustConsumeCoordinatorWake(t, rb.s, r)

	dA, err := rb.s.ClaimACP(t.Context(), rb.projectID)
	if err != nil || dA == nil || dA.Participant != cA.ID {
		t.Fatalf("claim dev A: %+v err=%v", dA, err)
	}
	if err := rb.s.StartACPPrompt(t.Context(), dA, uuid.NewV4().String(), "pk"); err != nil {
		t.Fatal(err)
	}
	shaA := strings.Repeat("a", 40)
	rb.mutate(r, cA.ID, cA.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	rb.mutate(r, cA.ID, cA.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA})
	if err := rb.s.FinishACP(t.Context(), dA, ""); err != nil {
		t.Fatal(err)
	}

	// Coordinator accepts last card at T12 and requests revmux at T12 in the same turn (ends at T13).
	c2, err := rb.s.ClaimACP(t.Context(), rb.projectID)
	if err != nil || c2 == nil || c2.Participant != domain.Coordinator {
		t.Fatalf("claim coord 2: %+v err=%v", c2, err)
	}
	if err := rb.s.StartACPPrompt(t.Context(), c2, uuid.NewV4().String(), "pk"); err != nil {
		t.Fatal(err)
	}
	rb.mutate(r, domain.Coordinator, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok",
	})
	rev := mustRequestReview(t, rb, r, shaA, "verified", "", []string{cA.ID + "@4"})
	if err := rb.s.FinishACP(t.Context(), c2, ""); err != nil {
		t.Fatal(err)
	}

	// An owner message can wake the developer, but ACP cannot dispatch
	// anyone on the request while the integrated review owns it.
	b := workBoard{t, rb.s, rb.projectID}
	msg := b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: cA.ID, Text: "follow up"})
	assertSuppressed := func(stage string) {
		t.Helper()
		report, err := rb.s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Live.Queued) != 0 || report.Live.Counts.QueuedAssignments != 0 {
			t.Errorf("%s review: expected no dispatchable assignments, got %+v", stage, report.Live.Queued)
		}
	}
	assertSuppressed("pending")
	claimed, err := rb.s.ClaimReview(t.Context(), rb.projectID, 3)
	if err != nil || claimed == nil {
		t.Fatalf("claim review: %+v err=%v", claimed, err)
	}
	assertSuppressed("running")
	exit0 := 0
	if _, err := rb.s.FinishReview(t.Context(), claimed, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}

	stampMessage(t, rb.s, msg, 15)
	stampRequest(t, rb.s, r, 0, secPtr(1), nil)
	stampCard(t, rb.s, cA.ID, 1)
	// Stamp initial coordinator turn (consumed by mustConsumeCoordinatorWake) before dA.
	var firstCoordClaim string
	if err := rb.s.db.QueryRowContext(t.Context(), "SELECT claim_id FROM acp_turns WHERE request_id=? AND participant='coordinator' ORDER BY rowid LIMIT 1", r).Scan(&firstCoordClaim); err != nil {
		t.Fatal(err)
	}
	stampTurnTimes(t, rb.s, firstCoordClaim, 0, secPtr(1), secPtr(2), nil, nil)
	stampTurnTimes(t, rb.s, dA.Claim, 3, secPtr(4), secPtr(9), nil, nil)
	stampTurnTimes(t, rb.s, c2.Claim, 10, secPtr(11), secPtr(13), nil, nil)
	stampTransitions(t, rb.s, cA.ID, 5, 8, 12)
	stampReviewTimes(t, rb.s, rev.ID, 12, secPtr(30))

	rep, err := rb.s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(35)}})
	if err != nil {
		t.Fatal(err)
	}
	assertLiveQueuedTiming(t, "revmux passed wakes coord", rep.Live.Queued, domain.Coordinator, "ready_for_slot", tsStr(30), 5000)
	assertAllViewsQueued(t, rb.s, rb.projectID, r, cA.ID, "message during review", "directed_message", secPtr(30), 35)

	// If the wake arrived after review, the later message sets the boundary.
	stampMessage(t, rb.s, msg, 32)
	assertAllViewsQueued(t, rb.s, rb.projectID, r, cA.ID, "message after review", "directed_message", secPtr(32), 35)
}

// TestMetricsReviewFlowRestoredDeveloperWakeQueueTiming verifies that when a
// dependent card B in review/rework_requested has already consumed its rework
// wake, re-accepting prerequisite A restores B's wake and provides the durable
// readiness boundary for both ordinary and directed developer queue timing.
func TestMetricsReviewFlowRestoredDeveloperWakeQueueTiming(t *testing.T) {
	setup := func(t *testing.T) (workBoard, string, string, string) {
		t.Helper()
		b := board(t)
		r := b.create()
		c1 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "start", RequestInput{})
		cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
		cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
		b.end(c1)

		// A accepted at T10.
		dA1 := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
		b.end(dA1)
		c2 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok",
		})
		b.end(c2)

		// B submits at T20.
		dB1 := b.start(r, cB)
		b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
		b.end(dB1)

		// Coordinator requests rework on B at T30.
		c3 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cB, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "fix B",
		})
		b.end(c3)

		// B consumes its rework wake at T35..T38 (asks coordinator, stays in rework_requested, idle wake==consumed).
		dB2 := b.start(r, cB)
		b.act(r, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "clarify B"})
		b.end(dB2)

		// Coordinator reworks A at T40.
		c4 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix A too",
		})
		b.end(c4)

		// A resubmits at T50; coordinator re-accepts A at T60 -> restores B's wake without any transition on B!
		dA2 := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: strings.Repeat("3", 40),
		})
		b.end(dA2)
		c5 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A re-accepted",
		})
		b.end(c5)

		stampRequest(t, b.Store, r, 0, secPtr(1), nil)
		stampCard(t, b.Store, cA, 1)
		stampCard(t, b.Store, cB, 1)
		stampTurnTimes(t, b.Store, c1.Claim, 0, secPtr(1), secPtr(2), nil, nil)
		stampTurnTimes(t, b.Store, dA1.Claim, 3, secPtr(4), secPtr(8), nil, nil)
		stampTurnTimes(t, b.Store, c2.Claim, 9, secPtr(10), secPtr(11), nil, nil)
		stampTurnTimes(t, b.Store, dB1.Claim, 12, secPtr(15), secPtr(20), nil, nil)
		stampTurnTimes(t, b.Store, c3.Claim, 25, secPtr(28), secPtr(31), nil, nil)
		stampTurnTimes(t, b.Store, dB2.Claim, 34, secPtr(35), secPtr(38), nil, nil)
		stampTurnTimes(t, b.Store, c4.Claim, 39, secPtr(40), secPtr(41), nil, nil)
		stampTurnTimes(t, b.Store, dA2.Claim, 45, secPtr(48), secPtr(50), nil, nil)
		stampTurnTimes(t, b.Store, c5.Claim, 55, secPtr(58), secPtr(61), nil, nil)
		stampTransitions(t, b.Store, cA, 5, 7, 10, 40, 50, 60)
		stampTransitions(t, b.Store, cB, 16, 20, 30, 40)
		return b, r, cA, cB
	}

	t.Run("OrdinaryRestoredWake", func(t *testing.T) {
		b, r, _, cB := setup(t)
		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(65)}})
		if err != nil {
			t.Fatal(err)
		}
		assertLiveQueuedTiming(t, "ordinary restored wake", rep.Live.Queued, cB, "ready_for_slot", tsStr(60), 5000)
	})

	t.Run("DirectedMessageAfterReacceptance", func(t *testing.T) {
		b, r, _, cB := setup(t)
		msgID := b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: cB, Text: "go ahead"})
		stampMessage(t, b.Store, msgID, 62)
		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(65)}})
		if err != nil {
			t.Fatal(err)
		}
		assertLiveQueuedTiming(t, "directed after reacceptance", rep.Live.Queued, cB, "directed_message", tsStr(60), 5000)
	})

	t.Run("DirectedMessageBeforeReacceptance", func(t *testing.T) {
		b, r, _, cB := setup(t)
		msgID := b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: cB, Text: "heads up"})
		stampMessage(t, b.Store, msgID, 58)
		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(65)}})
		if err != nil {
			t.Fatal(err)
		}
		assertLiveQueuedTiming(t, "directed before reacceptance", rep.Live.Queued, cB, "directed_message", tsStr(58), 7000)
	})
}

// Observable failure: without memoization in cardReviewFlowDepAcceptedAt and
// early consumed-timestamp filtering in earliestCoordinatorWorkWake, a 26-card
// dense accepted DAG would trigger 2^25 (~33.5M) recursive visits while holding
// SQLite's read transaction in RequestMetrics/ProjectMetrics.
func TestMetricsReviewFlowDenseDAGAndCycleRejection(t *testing.T) {
	t.Run("Dense26CardDAGMetricsFastAndAccurate", func(t *testing.T) {
		b := board(t)
		r := b.create()

		c1 := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "start", RequestInput{})
		const prereqCount = 25
		cardIDs := make([]string, 0, prereqCount+1)
		// Seed the first 24 accepted prerequisite cards and their transitions in
		// one transaction so setup stays fast while preserving the exact 26-card
		// dense DAG (2^25 paths) and transition timestamps.
		tx, err := b.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range prereqCount - 1 {
			id := uuid.NewV4().String()
			sha := fmt.Sprintf("%040x", i+1)
			deps := slices.Clone(cardIDs)
			pins := make([]domain.CardDependencyAcceptance, len(deps))
			for j, depID := range deps {
				pins[j] = domain.CardDependencyAcceptance{CardID: depID, Version: 4, Revision: fmt.Sprintf("%040x", j+1)}
			}
			base := int64(10 + i*3)
			card := domain.RequestCard{
				ID:           id,
				RequestID:    r,
				Title:        fmt.Sprintf("Dense-%02d", i),
				Developer:    id,
				DependsOn:    deps,
				State:        "review",
				ReviewStatus: domain.CardReviewStatusAccepted,
				ReviewRound:  1,
				Revision:     sha,
				Version:      4,
				Acceptance: &domain.CardAcceptance{
					Version:      4,
					Revision:     sha,
					Author:       domain.Coordinator,
					Reason:       "accepted",
					AcceptedAt:   tsStr(base + 2),
					Dependencies: pins,
				},
			}
			raw, err := json.Marshal(card)
			if err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(t.Context(), "INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)", id, r, string(raw), tsStr(1)); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			transitions := []domain.CardTransition{
				{CardID: id, From: "planned", To: "development", Action: domain.CardTransitionActionStart, Author: id, CreatedAt: tsStr(base)},
				{CardID: id, From: "development", To: "review", Action: domain.CardTransitionActionSubmit, Revision: sha, Author: id, CreatedAt: tsStr(base + 1)},
				{CardID: id, From: "review", To: "review", Action: domain.CardTransitionActionAccept, Revision: sha, Reason: "accepted", Author: domain.Coordinator, CreatedAt: tsStr(base + 2)},
			}
			for _, tr := range transitions {
				trRaw, err := json.Marshal(tr)
				if err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(t.Context(), "INSERT INTO request_transitions(request_id,card_id,record) VALUES(?,?,?)", r, id, string(trRaw)); err != nil {
					_ = tx.Rollback()
					t.Fatal(err)
				}
			}
			cardIDs = append(cardIDs, id)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for i := prereqCount - 1; i < prereqCount+1; i++ {
			deps := slices.Clone(cardIDs)
			id := b.act(r, domain.Coordinator, "", "add-card", RequestInput{
				Title:     fmt.Sprintf("Dense-%02d", i),
				DependsOn: deps,
			})
			cardIDs = append(cardIDs, id)
		}
		b.end(c1)

		// Card 24 submits, then coordinator claims a turn (consuming prior
		// submit wakes) and accepts card 24 so card 25 becomes runnable.
		prevID := cardIDs[prereqCount-1]
		b.act(r, prevID, prevID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, prevID, prevID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: fmt.Sprintf("%040x", prereqCount)})
		cMid := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, prevID, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted",
		})
		b.end(cMid)

		// Final card 25 submits and coordinator accepts it in a real turn ->
		// coordinator gets queued via accept-fallback across the dense 26-card DAG.
		lastID := cardIDs[prereqCount]
		dLast := b.start(r, lastID)
		b.act(r, lastID, lastID, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, lastID, lastID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: fmt.Sprintf("%040x", prereqCount+1)})
		b.end(dLast)

		cLast := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, lastID, "move", RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "final accepted",
		})
		b.end(cLast)

		stampRequest(t, b.Store, r, 0, secPtr(1), nil)
		stampCard(t, b.Store, prevID, 1)
		stampCard(t, b.Store, lastID, 1)
		stampTurnTimes(t, b.Store, c1.Claim, 0, secPtr(1), secPtr(2), nil, nil)
		stampTransitions(t, b.Store, prevID, 120, 122, 125)
		stampTurnTimes(t, b.Store, cMid.Claim, 123, secPtr(124), secPtr(126), nil, nil)
		stampTurnTimes(t, b.Store, dLast.Claim, 150, secPtr(152), secPtr(160), nil, nil)
		stampTransitions(t, b.Store, lastID, 154, 158, 200)
		stampTurnTimes(t, b.Store, cLast.Claim, 195, secPtr(196), secPtr(200), nil, nil)

		start := time.Now()
		reqRep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: tsAt(210)}})
		if err != nil {
			t.Fatal(err)
		}
		projRep, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: MetricsPeriod{AsOf: tsAt(210)}})
		if err != nil {
			t.Fatal(err)
		}
		// 10s allows for -race CPU contention while still failing immediately on
		// an unmemoized 33.5M-visit historical dependency walk.
		if elapsed := time.Since(start); elapsed > 10*time.Second {
			t.Fatalf("dense 26-card DAG RequestMetrics+ProjectMetrics took too long: %v", elapsed)
		}

		assertLiveQueuedTiming(t, "dense DAG RequestMetrics coord", reqRep.Live.Queued, domain.Coordinator, "ready_for_slot", tsStr(200), 10000)
		assertLiveQueuedTiming(t, "dense DAG ProjectMetrics coord", projRep.Live.Queued, domain.Coordinator, "ready_for_slot", tsStr(200), 10000)
	})

	t.Run("HistoricalDependencyCyclesRejected", func(t *testing.T) {
		evalAt := tsAt(100)
		mkAccepted := func(id string, deps []string, rowID int64) (loadedCard, []loadedTransition) {
			created := tsAt(1)
			return loadedCard{
				ID:           id,
				State:        "review",
				ReviewStatus: domain.CardReviewStatusAccepted,
				DependsOn:    deps,
				CreatedAt:    &created,
			}, []loadedTransition{
				{RowID: rowID, CardID: id, From: "development", To: "review", Action: domain.CardTransitionActionSubmit, CreatedAt: tsAt(10)},
				{RowID: rowID + 1, CardID: id, From: "review", To: "review", Action: domain.CardTransitionActionAccept, CreatedAt: tsAt(20)},
			}
		}

		buildDS := func(depsA, depsB, depsC []string) (loadedCard, metricsDataset) {
			cA, trA := mkAccepted("A", depsA, 1)
			cB, trB := mkAccepted("B", depsB, 3)
			cC, trC := mkAccepted("C", depsC, 5)
			created := tsAt(1)
			target := loadedCard{ID: "T", State: "planned", DependsOn: []string{"A"}, CreatedAt: &created}
			return target, metricsDataset{
				cardByID: map[string]loadedCard{"A": cA, "B": cB, "C": cC, "T": target},
				transitions: map[string][]loadedTransition{
					"A": trA, "B": trB, "C": trC,
				},
			}
		}

		// 1) Self-cycle: T -> A -> A.
		target, ds := buildDS([]string{"A"}, nil, nil)
		if cardReviewFlowDepsAcceptedAt(target, ds, 100, evalAt) {
			t.Fatal("expected self-cycle dependency to be rejected")
		}
		// 2) 2-node cycle: T -> A <-> B.
		target, ds = buildDS([]string{"B"}, []string{"A"}, nil)
		if cardReviewFlowDepsAcceptedAt(target, ds, 100, evalAt) {
			t.Fatal("expected 2-node dependency cycle to be rejected")
		}
		// 3) 3-node cycle: T -> A -> B -> C -> A.
		target, ds = buildDS([]string{"B"}, []string{"C"}, []string{"A"})
		if cardReviewFlowDepsAcceptedAt(target, ds, 100, evalAt) {
			t.Fatal("expected 3-node dependency cycle to be rejected")
		}
		// 4) Broken cycle: T -> A -> B -> C (no cycle) -> accepted.
		target, ds = buildDS([]string{"B"}, []string{"C"}, nil)
		if !cardReviewFlowDepsAcceptedAt(target, ds, 100, evalAt) {
			t.Fatal("expected acyclic accepted dependency chain to be accepted")
		}
	})
}

func insertMetricsSyntheticTurn(
	t *testing.T,
	s *Store,
	projectID, requestID, participant, role string,
	cardID *string,
	claimedSec int64,
	outcome string,
	failureKind *string,
	blocked bool,
	unblockedSec *int64,
) string {
	t.Helper()
	claimID := uuid.NewV4().String()
	blockedVal := 0
	if blocked {
		blockedVal = 1
	}
	var unblocked any
	if unblockedSec != nil {
		unblocked = tsStr(*unblockedSec)
	}
	var failure any
	if failureKind != nil {
		failure = *failureKind
	}
	mustExecStore(t, s, `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,outcome,failure_kind,handed_off,blocked,unblocked_at
) VALUES(?,?,?,?,?,?, 'closed','running', ?,?,?,?,?,1,?,?)`,
		claimID, projectID, requestID, participant, role, cardID,
		tsStr(claimedSec), tsStr(claimedSec), tsStr(claimedSec+1), outcome, failure, blockedVal, unblocked)
	return claimID
}

// Observable failure: metrics could omit server handoff fact messages, multiply
// turn/usage rows by joining fact markers on the wrong key, compute the owner
// unblock rate against blocked or open turns instead of completed turns, emit a
// non-null rate with zero completed turns, or attribute turns by fact-message
// time instead of turn claimed_at.
type reliabilityWant struct {
	totalTurns     int
	completedTurns int
	blockedTurns   int
	confirmed      int
	factMessages   int
	rateOK         bool
	rate           float64
}

func assertMetricsReliability(t *testing.T, label string, got ReliabilityMetrics, want reliabilityWant) {
	t.Helper()
	if got.TotalTurns != want.totalTurns || got.CompletedTurns != want.completedTurns ||
		got.BlockedTurns != want.blockedTurns || got.ConfirmedOwnerUnblocks != want.confirmed ||
		got.HandoffFactMessages != want.factMessages {
		t.Fatalf("%s: reliability=%+v want=%+v", label, got, want)
	}
	if want.rateOK {
		if got.OwnerUnblocksPer100CompletedTurns == nil ||
			math.Abs(*got.OwnerUnblocksPer100CompletedTurns-want.rate) > 1e-9 {
			t.Fatalf("%s: owner unblocks rate=%v want=%g", label, got.OwnerUnblocksPer100CompletedTurns, want.rate)
		}
		return
	}
	if got.OwnerUnblocksPer100CompletedTurns != nil {
		t.Fatalf("%s: want null owner unblocks rate, got %g", label, *got.OwnerUnblocksPer100CompletedTurns)
	}
}

func setupMetricsHandoffFactFixture(t *testing.T) (*handoffFactFixture, string, string) {
	t.Helper()
	f := newHandoffFactFixture(t)
	handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
	stampTurnTimes(t, f.s, f.claim.Claim, 100, secPtr(100), secPtr(105), nil, nil)

	var baseCoordClaim string
	err := f.s.db.QueryRowContext(t.Context(), `SELECT claim_id FROM acp_turns
 WHERE request_id=? AND role='coordinator' ORDER BY rowid LIMIT 1`, f.requestID).Scan(&baseCoordClaim)
	handoffNoErr(t, err)
	stampTurnTimes(t, f.s, baseCoordClaim, 5, secPtr(5), secPtr(6), nil, nil)

	for sec := int64(10); sec <= 26; sec++ {
		insertMetricsSyntheticTurn(t, f.s, f.projectID, f.requestID, domain.Coordinator, "coordinator", nil, sec, "completed", nil, false, nil)
	}
	blockedFailure := "no_handoff"
	insertMetricsSyntheticTurn(t, f.s, f.projectID, f.requestID, domain.Coordinator, "coordinator", nil, 30, "stalled", &blockedFailure, true, secPtr(40))

	cardID := f.cardID
	secondFactClaim := insertMetricsSyntheticTurn(t, f.s, f.projectID, f.requestID, cardID, "developer", &cardID, 60, "completed", nil, false, nil)
	secondMessageID := uuid.NewV4().String()
	secondMessage := domain.ChannelMessage{
		ID:        secondMessageID,
		RequestID: f.requestID,
		Author:    cardID,
		Recipient: domain.Coordinator,
		Text:      acpHandoffFactMessageText(cardID, strings.Repeat("e", 40)),
		CreatedAt: tsStr(60),
	}
	rawMessage, err := json.Marshal(secondMessage)
	handoffNoErr(t, err)
	mustExecStore(t, f.s, `INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)`, string(rawMessage), secondMessageID, f.requestID)
	secondReceiptKey := uuid.NewV4().String()
	mustExecStore(t, f.s, `INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'ACP','handoff_fact','fixture',200,'{}')`, secondReceiptKey)
	mustExecStore(t, f.s, `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`,
		secondFactClaim, f.requestID, cardID, secondMessageID, secondReceiptKey, strings.Repeat("d", 40), strings.Repeat("e", 40), tsStr(60))
	return f, secondFactClaim, secondReceiptKey
}

func assertMetricsHandoffFactProjectFull(t *testing.T, f *handoffFactFixture, secondClaim, secondReceiptKey string) {
	t.Helper()
	report, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(200), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "project full", report.Reliability, reliabilityWant{
		totalTurns: 21, completedTurns: 20, blockedTurns: 1, confirmed: 1, factMessages: 2, rateOK: true, rate: 5,
	})
	if report.Usage.ACPTurns != 21 {
		t.Fatalf("fact markers inflated usage turns: %+v", report.Usage)
	}
	if report.Usage.ModelCalls.Total != nil || report.Usage.Cost.ReportedTurns != 0 {
		t.Fatalf("fact markers invented model calls or cost: %+v", report.Usage)
	}
	raw, err := json.Marshal(report)
	handoffNoErr(t, err)
	serialized := string(raw)
	for _, private := range []string{
		f.claim.Claim, secondClaim, handoffFactReceiptKey(f), secondReceiptKey,
		"Server-side handoff recovery", "sess-",
	} {
		if strings.Contains(serialized, private) {
			t.Fatalf("metrics projection leaked private handoff data %q: %s", private, serialized)
		}
	}
}

func assertMetricsHandoffFactWindows(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	window, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(10), To: tsPtr(100), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	// Half-open [from, to): excludes the turn at 5 and the fact turn claimed at 100.
	assertMetricsReliability(t, "[10,100)", window.Reliability, reliabilityWant{
		totalTurns: 19, completedTurns: 18, blockedTurns: 1, confirmed: 1, factMessages: 1, rateOK: true, rate: 100.0 / 18.0,
	})

	noCompleted, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(30), To: tsPtr(60), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	// Only the blocked turn at from=30 is included; the fact turn at to=60 is excluded.
	assertMetricsReliability(t, "[30,60)", noCompleted.Reliability, reliabilityWant{
		totalTurns: 1, blockedTurns: 1, confirmed: 1, rateOK: false,
	})

	zeroRate, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(60), To: tsPtr(61), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "[60,61)", zeroRate.Reliability, reliabilityWant{
		totalTurns: 1, completedTurns: 1, factMessages: 1, rateOK: true, rate: 0,
	})

	atStart, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(100), To: tsPtr(101), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "[100,101)", atStart.Reliability, reliabilityWant{
		totalTurns: 1, completedTurns: 1, factMessages: 1, rateOK: true, rate: 0,
	})

	empty, err := f.s.ProjectMetrics(t.Context(), ProjectMetricsQuery{
		ProjectID: f.projectID, Period: MetricsPeriod{From: tsPtr(101), To: tsPtr(106), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "empty [101,106)", empty.Reliability, reliabilityWant{rateOK: false})
}

func assertMetricsHandoffFactScopes(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	requestFull, err := f.s.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: f.requestID, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(200), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "request full", requestFull.Reliability, reliabilityWant{
		totalTurns: 21, completedTurns: 20, blockedTurns: 1, confirmed: 1, factMessages: 2, rateOK: true, rate: 5,
	})

	cardID := f.cardID
	cardFull, err := f.s.CardMetrics(t.Context(), CardMetricsQuery{
		CardID: cardID, Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(200), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "card full", cardFull.Reliability, reliabilityWant{
		totalTurns: 2, completedTurns: 2, factMessages: 2, rateOK: true, rate: 0,
	})

	agents, err := f.s.AgentMetrics(t.Context(), AgentMetricsQuery{
		ProjectID: f.projectID, Role: "developer",
		Period: MetricsPeriod{From: tsPtr(0), To: tsPtr(200), AsOf: tsAt(210)},
	})
	handoffNoErr(t, err)
	assertMetricsReliability(t, "developer agents totals", agents.Totals.Reliability, reliabilityWant{
		totalTurns: 2, completedTurns: 2, factMessages: 2, rateOK: true, rate: 0,
	})
	var groupTurns, groupFacts int
	for _, grp := range agents.Groups {
		groupTurns += grp.Reliability.TotalTurns
		groupFacts += grp.Reliability.HandoffFactMessages
		if grp.Reliability.OwnerUnblocksPer100CompletedTurns == nil || *grp.Reliability.OwnerUnblocksPer100CompletedTurns != 0 {
			t.Fatalf("unexpected agent group owner unblock rate: %+v", grp.Reliability)
		}
	}
	if groupTurns != agents.Totals.Reliability.TotalTurns || groupFacts != agents.Totals.Reliability.HandoffFactMessages {
		t.Fatalf("agent groups turns=%d facts=%d disagree with totals %+v", groupTurns, groupFacts, agents.Totals.Reliability)
	}
}

// Observable failure: metrics could omit server handoff fact messages, multiply
// turn/usage rows by joining fact markers on the wrong key, compute the owner
// unblock rate against blocked or open turns instead of completed turns, emit a
// non-null rate with zero completed turns, or attribute turns by fact-message
// time instead of turn claimed_at.
func TestMetricsHandoffRecoveryFactMessagesAndOwnerUnblockRate(t *testing.T) {
	f, secondClaim, secondReceiptKey := setupMetricsHandoffFactFixture(t)
	assertMetricsHandoffFactProjectFull(t, f, secondClaim, secondReceiptKey)
	assertMetricsHandoffFactWindows(t, f)
	assertMetricsHandoffFactScopes(t, f)
}
