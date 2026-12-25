package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func openFlowTestStore(t *testing.T, clock *time.Time) (*Store, domain.Project) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flow.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if clock != nil {
		s.SetACPClock(func() time.Time { return *clock })
	}
	p := mustCreateProject(t, s, "flow-proj")
	return s, p
}

func mustCreateFlowRequest(t *testing.T, s *Store, in RequestInput) (domain.Request, string, []byte) {
	t.Helper()
	key := uuid.NewV4().String()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, key, in)
	if err != nil {
		t.Fatalf("create request failed: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req, key, res.Body
}

func mustLoadFlowUnit(t *testing.T, s *Store, unitID string) domain.FlowUnit {
	t.Helper()
	u, found, err := s.FlowUnit(t.Context(), unitID)
	if err != nil || !found {
		t.Fatalf("load unit %s failed: found=%v err=%v", unitID, found, err)
	}
	return u
}

// Observable failure: cards inside one request or two deliverables sharing a
// delivery_goal_id could collapse/split flow units incorrectly, arrival could
// prematurely count as WIP commitment, or replaying start could shift committed_at.
func TestFlowUnitCreationArrivalCommitmentAndReplay(t *testing.T) {
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	s, p := openFlowTestStore(t, &now)

	goalID := "goal-shared-1"
	in1 := RequestInput{
		ProjectID:        p.ID,
		Goal:             "Deliver feature A",
		DeliveryGoalID:   goalID,
		FlowTargetBranch: "main",
		FlowTimezone:     "Asia/Yekaterinburg",
	}
	req1, createKey1, createBody1 := mustCreateFlowRequest(t, s, in1)
	if req1.FlowUnitID == "" {
		t.Fatal("expected non-empty flow_unit_id on created request")
	}
	replayCreate, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey1, in1)
	if err != nil || string(replayCreate.Body) != string(createBody1) {
		t.Fatalf("create replay mismatch: err=%v body=%s", err, replayCreate.Body)
	}

	now = now.Add(5 * time.Minute)
	req2, _, _ := mustCreateFlowRequest(t, s, RequestInput{
		ProjectID:      p.ID,
		Goal:           "Deliver feature B",
		DeliveryGoalID: goalID,
	})
	if req2.FlowUnitID == "" || req2.FlowUnitID == req1.FlowUnitID {
		t.Fatalf("expected distinct flow_unit_id for second deliverable, got %q vs %q", req2.FlowUnitID, req1.FlowUnitID)
	}

	u1 := mustLoadFlowUnit(t, s, req1.FlowUnitID)
	if u1.Boundary != domain.FlowBoundaryTargetBranch || u1.TargetBranch != "main" || u1.Timezone != "Asia/Yekaterinburg" {
		t.Fatalf("unexpected unit1 metadata: %+v", u1)
	}
	if u1.ArrivedAt != "2026-12-25T09:00:00Z" || u1.CommittedAt != nil {
		t.Fatalf("arrival without start must not commit: arrived=%q committed=%v", u1.ArrivedAt, u1.CommittedAt)
	}

	u2 := mustLoadFlowUnit(t, s, req2.FlowUnitID)
	if u2.Boundary != domain.FlowBoundaryLocalAcceptance || u2.TargetBranch != "" || u2.Timezone != "Asia/Yekaterinburg" {
		t.Fatalf("unexpected unit2 metadata: %+v", u2)
	}

	assertFlowFirstStartAndCards(t, s, p.ID, req1.ID, &now)
}

func assertFlowFirstStartAndCards(t *testing.T, s *Store, projectID, reqID string, now *time.Time) {
	t.Helper()
	*now = time.Date(2026, 12, 25, 9, 10, 0, 0, time.UTC)
	startKey := uuid.NewV4().String()
	startTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}
	startRes, err := s.MutateRequest(t.Context(), startTarget, startKey, RequestInput{})
	if err != nil {
		t.Fatalf("start req failed: %v", err)
	}
	*now = time.Date(2026, 12, 25, 9, 25, 0, 0, time.UTC)
	startReplay, err := s.MutateRequest(t.Context(), startTarget, startKey, RequestInput{})
	if err != nil || string(startReplay.Body) != string(startRes.Body) {
		t.Fatalf("start replay failed: err=%v", err)
	}
	for _, title := range []string{"Card 1", "Card 2"} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: title}); err != nil {
			t.Fatalf("add-card %q failed: %v", title, err)
		}
	}
	uAfter, found, err := s.FlowUnitForRequest(t.Context(), reqID)
	if err != nil || !found {
		t.Fatalf("reload unit failed: found=%v err=%v", found, err)
	}
	if uAfter.CommittedAt == nil || *uAfter.CommittedAt != "2026-12-25T09:10:00Z" {
		t.Fatalf("expected committed_at=09:10:00Z, got %v", uAfter.CommittedAt)
	}
	var unitCount int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM flow_units WHERE project_id=?", projectID).Scan(&unitCount); err != nil || unitCount != 2 {
		t.Fatalf("expected 2 flow units total, got %d err=%v", unitCount, err)
	}
}

func TestFlowCreateValidationTimezoneAndBranch(t *testing.T) {
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	s, p := openFlowTestStore(t, &now)

	// Invalid timezone and branch are rejected without creating work_requests or calendar rows.
	badInputs := []struct {
		name string
		in   RequestInput
	}{
		{"invalid_tz_local", RequestInput{ProjectID: p.ID, Goal: "bad tz", FlowTimezone: "Local"}},
		{"invalid_tz_unknown", RequestInput{ProjectID: p.ID, Goal: "bad tz", FlowTimezone: "Mars/Olympus"}},
		{"invalid_tz_spaces", RequestInput{ProjectID: p.ID, Goal: "bad tz", FlowTimezone: " UTC "}},
		{"invalid_branch", RequestInput{ProjectID: p.ID, Goal: "bad branch", FlowTargetBranch: "../main"}},
		{"invalid_branch_lock", RequestInput{ProjectID: p.ID, Goal: "bad branch", FlowTargetBranch: "main.lock"}},
	}
	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), tc.in)
			if err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
			var domErr *domain.Error
			if !asDomainError(err, &domErr) || domErr.Code != "invalid_request" {
				t.Fatalf("%s: expected invalid_request error, got %v", tc.name, err)
			}
		})
	}
	if _, found, err := s.FlowProjectCalendar(t.Context(), p.ID); err != nil || found {
		t.Fatalf("failed creates must not persist calendar: found=%v err=%v", found, err)
	}

	// Default timezone becomes UTC on first unit; conflicting timezone on second unit returns 409 conflict.
	req1, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "first default tz"})
	cal, found, err := s.FlowProjectCalendar(t.Context(), p.ID)
	if err != nil || !found || cal.Timezone != "UTC" {
		t.Fatalf("expected default UTC calendar, got found=%v cal=%+v err=%v", found, cal, err)
	}
	_, err = s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    p.ID,
		Goal:         "conflicting tz",
		FlowTimezone: "Europe/Berlin",
	})
	var domErr *domain.Error
	if !asDomainError(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("expected conflict on mismatched project timezone, got %v", err)
	}
	// Matching explicit UTC succeeds.
	req2, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "matching utc", FlowTimezone: "UTC"})
	if req2.FlowUnitID == "" || req2.FlowUnitID == req1.FlowUnitID {
		t.Fatalf("expected new unit for second request, got %q", req2.FlowUnitID)
	}
}

func TestFlowV37MigrationRollbackAndHistoricalUnlinkedRequests(t *testing.T) {
	t.Run("v36-upgrade-keeps-historical-requests-unlinked", testFlowV36UpgradeUnlinked)
	t.Run("v37-failed-ddl-rolls-back-version", testFlowV37FailedDDLRollback)
	t.Run("rejects-corrupt-v37-and-future-version", testFlowV37RejectsCorruptAndFuture)
}

func testFlowV36UpgradeUnlinked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v36-to-v37.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "v36-proj")
	req := mustCreateWorkRequest(t, s, p.ID, "Historical v36 open request")
	mustExecStore(t, s, `DELETE FROM flow_checks; DELETE FROM flow_attempts; DELETE FROM flow_units; DELETE FROM flow_project_calendars;
		UPDATE work_requests SET record=json_remove(record,'$.flow_unit_id') WHERE id=?;
		DROP TABLE flow_checks; DROP TABLE flow_attempts; DROP TABLE flow_units; DROP TABLE flow_project_calendars;
		PRAGMA user_version=36;`, req.ID)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("v36->v37 upgrade failed: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver, units int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 37 {
		t.Fatalf("expected user_version=37, got %d err=%v", ver, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT count(*) FROM flow_units").Scan(&units); err != nil || units != 0 {
		t.Fatalf("expected 0 backfilled flow_units, got %d err=%v", units, err)
	}
	if _, err := upgraded.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("starting historical unlinked request failed: %v", err)
	}
	if _, found, err := upgraded.FlowUnitForRequest(t.Context(), req.ID); err != nil || found {
		t.Fatalf("historical request must stay unlinked: found=%v err=%v", found, err)
	}
	newReq, _, _ := mustCreateFlowRequest(t, upgraded, RequestInput{ProjectID: p.ID, Goal: "Post-v37 request"})
	if _, found, err := upgraded.FlowUnitForRequest(t.Context(), newReq.ID); err != nil || !found {
		t.Fatalf("new request must create flow unit: found=%v err=%v", found, err)
	}
}

func testFlowV37FailedDDLRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v37-rollback.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "v37-rb")
	req := mustCreateWorkRequest(t, s, p.ID, "Keep intact")
	mustExecStore(t, s, `DROP TABLE flow_checks; DROP TABLE flow_attempts; DROP TABLE flow_units; DROP TABLE flow_project_calendars; PRAGMA user_version=36;`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	orig := flowSchema
	flowSchema = orig + "\nCREATE TABLE broken_syntax ("
	t.Cleanup(func() { flowSchema = orig })

	if bad, err := Open(t.Context(), path); err == nil {
		_ = bad.Close()
		t.Fatal("expected corrupt v37 DDL to fail")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ver, reqCount int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 36 {
		t.Fatalf("expected rolled-back version=36, got %d err=%v", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM work_requests WHERE id=?", req.ID).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("expected preserved request row, got %d err=%v", reqCount, err)
	}
}

func testFlowV37RejectsCorruptAndFuture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v37-corrupt.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	mustExecStore(t, s, "DROP TABLE flow_checks;")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), path); err == nil {
		_ = bad.Close()
		t.Fatal("expected missing v37 table to fail closed")
	}

	futurePath := filepath.Join(t.TempDir(), "v38-future.sqlite")
	fs, err := Open(t.Context(), futurePath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecStore(t, fs, "PRAGMA user_version=38;")
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), futurePath); err == nil {
		_ = bad.Close()
		t.Fatal("expected future user_version=38 to fail closed")
	}
}

func asDomainError(err error, target **domain.Error) bool {
	return errors.As(err, target)
}
