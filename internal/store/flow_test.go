package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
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
	if in.ProtocolVersion == "" && in.ExecutionMode != domain.ExecutionModeDirect {
		in.ProtocolVersion = domain.RequestProtocolReviewFlow
	}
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
		ProtocolVersion:  domain.RequestProtocolReviewFlow,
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
		DROP TABLE acp_claim_receipts; DROP TABLE acp_turn_starts; DROP TABLE acp_handoff_fact_messages;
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
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("expected user_version=%d, got %d err=%v", schemaVersion, ver, err)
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
	mustExecStore(t, s, `DROP TABLE flow_checks; DROP TABLE flow_attempts; DROP TABLE flow_units; DROP TABLE flow_project_calendars;
		DROP TABLE acp_claim_receipts; DROP TABLE acp_turn_starts; DROP TABLE acp_handoff_fact_messages;
		PRAGMA user_version=36;`)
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

	futureVersion := schemaVersion + 1
	futurePath := filepath.Join(t.TempDir(), fmt.Sprintf("v%d-future.sqlite", futureVersion))
	fs, err := Open(t.Context(), futurePath)
	if err != nil {
		t.Fatal(err)
	}
	mustExecStore(t, fs, fmt.Sprintf("PRAGMA user_version=%d;", futureVersion))
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), futurePath); err == nil {
		_ = bad.Close()
		t.Fatalf("expected future user_version=%d to fail closed", futureVersion)
	}
}

func asDomainError(err error, target **domain.Error) bool {
	return errors.As(err, target)
}

func assertDomainCode(t *testing.T, err error, want string) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != want {
		t.Fatalf("expected domain error code=%q, got %v", want, err)
	}
}

func mustCompleteRequest(t *testing.T, s *Store, reqID, sha string, clock *time.Time, startAt, closeAt time.Time) {
	t.Helper()
	*clock = startAt
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start %s: %v", reqID, err)
	}
	resCard, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: "work"})
	if err != nil {
		t.Fatalf("add-card %s: %v", reqID, err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(resCard.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: card.ID, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 1, State: "development"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: card.ID, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 2, State: "review", Revision: sha}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 3, State: "review", ReviewAction: domain.CardReviewActionAccept, Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	*clock = closeAt
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{Revision: sha, Verification: "verified", Summary: "done"}); err != nil {
		t.Fatalf("close %s: %v", reqID, err)
	}
}

func mustBlockAndCloseExternal(t *testing.T, s *Store, projectID, reqID, sha string, clock *time.Time, startAt, closeAt time.Time) {
	t.Helper()
	b := workBoard{t, s, projectID}
	*clock = startAt
	claim := b.start(reqID, domain.Coordinator)
	b.act(reqID, domain.Coordinator, "", "start", RequestInput{})
	b.act(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "blocked card"})
	if err := b.FinishACP(t.Context(), claim, "manual follow-up needed"); err != nil {
		t.Fatal(err)
	}
	events, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil || len(events.Events) == 0 {
		t.Fatalf("expected work_blocked event: %+v err=%v", events, err)
	}
	var blockEventID string
	for _, ev := range events.Events {
		if ev.Kind == domain.RequestEventWorkBlocked {
			blockEventID = ev.EventID
		}
	}
	if blockEventID == "" {
		t.Fatalf("missing work_blocked event in %+v", events.Events)
	}
	*clock = closeAt
	src := string(domain.ExternalAssistanceHuman)
	if _, err := s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha, AssistanceSource: &src}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "finished externally", Revision: sha, BlockEventID: blockEventID,
	}); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: a second attempt could reset committed_at, local_acceptance
// could allow a second attempt after close, or target_branch confirm could double-deliver
// or lose idempotency across keys.
func TestFlowAttemptLinkingLocalAndTargetBranchDelivery(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	mergeSHA := strings.Repeat("c", 40)

	// Target-branch two-attempt flow matching acceptance criterion 3.
	r1, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "ship task", FlowTargetBranch: "main"})
	mustCompleteRequest(t, s, r1.ID, sha1, &now, base.Add(10*time.Minute), base.Add(40*time.Minute))

	uMid := mustLoadFlowUnit(t, s, r1.FlowUnitID)
	if uMid.Outcome != domain.FlowOutcomeOpen || uMid.CommittedAt == nil || *uMid.CommittedAt != "2026-12-25T09:10:00Z" {
		t.Fatalf("target_branch close must stay open awaiting delivery with preserved committed_at: %+v", uMid)
	}

	// Second attempt linked via previous request preserves unit and committed_at.
	now = base.Add(45 * time.Minute)
	r2, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "fix CI", FlowPreviousRequest: r1.ID})
	if r2.FlowUnitID != r1.FlowUnitID {
		t.Fatalf("continuation must keep unit ID: want %s got %s", r1.FlowUnitID, r2.FlowUnitID)
	}
	mustCompleteRequest(t, s, r2.ID, sha2, &now, base.Add(46*time.Minute), base.Add(55*time.Minute))

	// Confirm delivery with merge/squash SHA different from accepted SHA.
	now = base.Add(75 * time.Minute)
	confirmIn := ConfirmFlowDeliveryInput{
		RequestID:      r2.ID,
		Revision:       sha2,
		DeliveredAt:    base.Add(70 * time.Minute).Format(time.RFC3339Nano),
		TargetBranch:   "main",
		TargetRevision: mergeSHA,
	}
	confirmKey := uuid.NewV4().String()
	res1, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, confirmKey, confirmIn)
	if err != nil {
		t.Fatalf("confirm delivery failed: %v", err)
	}
	// Same key replay returns byte-exact receipt; new key with identical fact preserves recorded_at.
	now = base.Add(90 * time.Minute)
	resReplay, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, confirmKey, confirmIn)
	if err != nil || string(resReplay.Body) != string(res1.Body) {
		t.Fatalf("same-key confirm replay failed: err=%v", err)
	}
	resDup, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), confirmIn)
	if err != nil || string(resDup.Body) != string(res1.Body) {
		t.Fatalf("identical new-key confirm must not mutate recorded_at: err=%v\nfirst=%s\ndup=%s", err, res1.Body, resDup.Body)
	}
	// Conflicting target SHA fails 409.
	conflictIn := confirmIn
	conflictIn.TargetRevision = strings.Repeat("d", 40)
	_, err = s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), conflictIn)
	assertDomainCode(t, err, "conflict")

	assertConfirmedTargetBranchFinal(t, s, r1.FlowUnitID, r1.ID, sha2, mergeSHA)

	// Local acceptance closes atomically and forbids a second attempt.
	rLocal, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "local task"})
	mustCompleteRequest(t, s, rLocal.ID, sha1, &now, base.Add(100*time.Minute), base.Add(110*time.Minute))
	uLocal := mustLoadFlowUnit(t, s, rLocal.FlowUnitID)
	if uLocal.Outcome != domain.FlowOutcomeDelivered || uLocal.DeliverySource != domain.FlowDeliverySourceLocalClose {
		t.Fatalf("expected atomic local_close delivery, got %+v", uLocal)
	}
	_, err = s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: p.ID, Goal: "retry after local close", FlowPreviousRequest: rLocal.ID,
	})
	assertDomainCode(t, err, "conflict")
}

func assertConfirmedTargetBranchFinal(t *testing.T, s *Store, unitID, prevReqID, acceptedSHA, mergeSHA string) {
	t.Helper()
	uFinal := mustLoadFlowUnit(t, s, unitID)
	if uFinal.Outcome != domain.FlowOutcomeDelivered || uFinal.DeliverySource != domain.FlowDeliverySourceOwnerConfirmDone {
		t.Fatalf("unexpected delivery status: %+v", uFinal)
	}
	if uFinal.CommittedAt == nil || *uFinal.CommittedAt != "2026-12-25T09:10:00Z" ||
		uFinal.DeliveredTargetRevision != mergeSHA || uFinal.DeliveredRevision != acceptedSHA {
		t.Fatalf("unexpected delivery metadata: %+v", uFinal)
	}
	attempts, err := s.FlowAttempts(t.Context(), unitID)
	if err != nil || len(attempts) != 2 || attempts[1].PreviousRequestID == nil || *attempts[1].PreviousRequestID != prevReqID {
		t.Fatalf("unexpected attempts: %+v err=%v", attempts, err)
	}
}

func TestFlowExternalClosureLateMidnightConfirmAndCancel(t *testing.T) {
	base := time.Date(2026, 12, 24, 22, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	extSHA := strings.Repeat("e", 40)

	// External closure does not auto-deliver; delivery before midnight can be confirmed next day without rewriting ClosedAt.
	rExt, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "external finish", FlowTargetBranch: "main"})
	closedNextDay := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	mustBlockAndCloseExternal(t, s, p.ID, rExt.ID, extSHA, &now, base.Add(10*time.Minute), closedNextDay)

	uBefore := mustLoadFlowUnit(t, s, rExt.FlowUnitID)
	if uBefore.Outcome != domain.FlowOutcomeOpen {
		t.Fatalf("close-external must not auto-deliver unit: %+v", uBefore)
	}

	now = time.Date(2026, 12, 25, 9, 5, 0, 0, time.UTC)
	deliveredBeforeMidnight := time.Date(2026, 12, 24, 23, 45, 0, 0, time.UTC)
	if _, err := s.ConfirmFlowDelivery(t.Context(), rExt.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID:      rExt.ID,
		Revision:       extSHA,
		DeliveredAt:    deliveredBeforeMidnight.Format(time.RFC3339Nano),
		TargetBranch:   "main",
		TargetRevision: extSHA, // direct push same SHA
	}); err != nil {
		t.Fatalf("late midnight external confirm failed: %v", err)
	}
	uAfter := mustLoadFlowUnit(t, s, rExt.FlowUnitID)
	if uAfter.DeliverySource != domain.FlowDeliverySourceOwnerConfirmExternal ||
		uAfter.DeliveredAt == nil || *uAfter.DeliveredAt != "2026-12-24T23:45:00Z" ||
		uAfter.DeliveredRecordedAt == nil || *uAfter.DeliveredRecordedAt != "2026-12-25T09:05:00Z" {
		t.Fatalf("unexpected external delivered unit: %+v", uAfter)
	}
	shown, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: rExt.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if req := shown.(domain.Request); req.ExternalClosure == nil || req.ExternalClosure.ClosedAt != closedNextDay.Format(time.RFC3339Nano) {
		t.Fatalf("ExternalClosure.ClosedAt must not be rewritten: %+v", req.ExternalClosure)
	}

	// Cancel before start prevents later start/close from committing or delivering.
	rCancelPre, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "cancel before start"})
	resCancel, err := s.CancelFlowUnit(t.Context(), rCancelPre.FlowUnitID, uuid.NewV4().String(), CancelFlowUnitInput{
		RequestID: rCancelPre.ID, Reason: "dropped before start",
	})
	if err != nil {
		t.Fatalf("cancel before start failed: %v", err)
	}
	var cancelOut domain.FlowCancelResult
	if err := json.Unmarshal(resCancel.Body, &cancelOut); err != nil {
		t.Fatal(err)
	}
	if !cancelOut.RequestStillOpen || cancelOut.AccountingOnlyNote == "" || cancelOut.Unit.Outcome != domain.FlowOutcomeCancelled {
		t.Fatalf("unexpected cancel output: %+v", cancelOut)
	}
	mustCompleteRequest(t, s, rCancelPre.ID, extSHA, &now, now.Add(time.Minute), now.Add(2*time.Minute))
	uCancelled := mustLoadFlowUnit(t, s, rCancelPre.FlowUnitID)
	if uCancelled.Outcome != domain.FlowOutcomeCancelled || uCancelled.CommittedAt != nil || uCancelled.DeliveredAt != nil {
		t.Fatalf("cancelled unit must stay cancelled after subsequent start/close: %+v", uCancelled)
	}
}

func TestFlowExternalClosureCancelFlowAndReplay(t *testing.T) {
	base := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	extSHA := strings.Repeat("c", 40)

	assertDefaultCloseExternalFlowReplay(t, s, p.ID, &now, extSHA)
	assertAtomicCloseExternalCancelFlow(t, s, p.ID, &now, extSHA)
	assertCloseExternalCancelFlowRejectsInvalidStates(t, s, p.ID, &now, extSHA)
}

func prepareBlockedFlowRequestForExternalClose(t *testing.T, s *Store, projectID string, clock *time.Time, goal, extSHA string) (domain.Request, string) {
	t.Helper()
	b := workBoard{t, s, projectID}
	r, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: projectID, Goal: goal})
	*clock = clock.Add(time.Minute)
	claim := b.start(r.ID, domain.Coordinator)
	b.act(r.ID, domain.Coordinator, "", "start", RequestInput{})
	b.act(r.ID, domain.Coordinator, "", "add-card", RequestInput{Title: "blocked card"})
	*clock = clock.Add(time.Minute)
	if err := b.FinishACP(t.Context(), claim, "blocked for test"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordExternalCompletion(t.Context(), r.ID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: extSHA}); err != nil {
		t.Fatal(err)
	}
	events, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: r.ID})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events.Events) - 1; i >= 0; i-- {
		if events.Events[i].Kind == domain.RequestEventWorkBlocked {
			return r, events.Events[i].EventID
		}
	}
	t.Fatalf("missing work_blocked event in %+v", events.Events)
	return r, ""
}

func assertDefaultCloseExternalFlowReplay(t *testing.T, s *Store, projectID string, clock *time.Time, extSHA string) {
	t.Helper()
	rOpen, evOpen := prepareBlockedFlowRequestForExternalClose(t, s, projectID, clock, "default close external", extSHA)
	openKey := uuid.NewV4().String()
	openIn := CloseExternalRequestInput{Reason: "done externally", Revision: extSHA, BlockEventID: evOpen}
	openRes, err := s.CloseExternalRequest(t.Context(), rOpen.ID, openKey, openIn)
	if err != nil {
		t.Fatalf("default close-external failed: %v", err)
	}
	var openClosure domain.ExternalRequestClosure
	if err := json.Unmarshal(openRes.Body, &openClosure); err != nil {
		t.Fatal(err)
	}
	if openClosure.FlowUnitID != rOpen.FlowUnitID || openClosure.FlowCancelled || openClosure.FlowOutcomeAtClose != "open" {
		t.Fatalf("unexpected default closure flow fields: %+v", openClosure)
	}
	if u := mustLoadFlowUnit(t, s, rOpen.FlowUnitID); u.Outcome != domain.FlowOutcomeOpen {
		t.Fatalf("default close-external must keep flow unit open: %+v", u)
	}
	*clock = clock.Add(time.Minute)
	if _, err := s.ConfirmFlowDelivery(t.Context(), rOpen.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID:   rOpen.ID,
		Revision:    extSHA,
		DeliveredAt: clock.Format(time.RFC3339Nano),
	}); err != nil {
		t.Fatalf("confirm after default close-external failed: %v", err)
	}
	replayOpen, err := s.CloseExternalRequest(t.Context(), rOpen.ID, openKey, openIn)
	if err != nil || string(replayOpen.Body) != string(openRes.Body) {
		t.Fatalf("replay after confirm drifted: got %q want %q err=%v", replayOpen.Body, openRes.Body, err)
	}
	flipToCancel := openIn
	flipToCancel.CancelFlow = true
	_, err = s.CloseExternalRequest(t.Context(), rOpen.ID, openKey, flipToCancel)
	assertDomainErrorCode(t, err, "conflict")
}

func assertAtomicCloseExternalCancelFlow(t *testing.T, s *Store, projectID string, clock *time.Time, extSHA string) {
	t.Helper()
	rCancel, evCancel := prepareBlockedFlowRequestForExternalClose(t, s, projectID, clock, "atomic cancel flow", extSHA)
	cancelKey := uuid.NewV4().String()
	cancelIn := CloseExternalRequestInput{Reason: "  abandoned blocked work  ", Revision: extSHA, BlockEventID: evCancel, CancelFlow: true}
	cancelRes, err := s.CloseExternalRequest(t.Context(), rCancel.ID, cancelKey, cancelIn)
	if err != nil {
		t.Fatalf("close-external --cancel-flow failed: %v", err)
	}
	var cancelClosure domain.ExternalRequestClosure
	if err := json.Unmarshal(cancelRes.Body, &cancelClosure); err != nil {
		t.Fatal(err)
	}
	if cancelClosure.FlowUnitID != rCancel.FlowUnitID || !cancelClosure.FlowCancelled || cancelClosure.FlowOutcomeAtClose != "cancelled" {
		t.Fatalf("unexpected cancel-flow closure: %+v", cancelClosure)
	}
	uCancelled := mustLoadFlowUnit(t, s, rCancel.FlowUnitID)
	if uCancelled.Outcome != domain.FlowOutcomeCancelled || uCancelled.CancelledReason != "abandoned blocked work" ||
		uCancelled.CancelledRequestID == nil || *uCancelled.CancelledRequestID != rCancel.ID {
		t.Fatalf("expected cancelled flow unit with trimmed reason: %+v", uCancelled)
	}
	replayCancel, err := s.CloseExternalRequest(t.Context(), rCancel.ID, cancelKey, cancelIn)
	if err != nil || string(replayCancel.Body) != string(cancelRes.Body) {
		t.Fatalf("cancel-flow replay mismatch: got %q want %q err=%v", replayCancel.Body, cancelRes.Body, err)
	}
	flipToDefault := cancelIn
	flipToDefault.CancelFlow = false
	_, err = s.CloseExternalRequest(t.Context(), rCancel.ID, cancelKey, flipToDefault)
	assertDomainErrorCode(t, err, "conflict")

	flowRep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{ProjectID: projectID, Bucket: "day"})
	if err != nil {
		t.Fatalf("flow report failed: %v", err)
	}
	if flowRep.Summary.WIP != 0 || flowRep.Summary.StateCounts.Cancelled != 1 || flowRep.Summary.StateCounts.Delivered != 1 {
		t.Fatalf("unexpected flow summary after confirm + atomic cancel: wip=%d counts=%+v", flowRep.Summary.WIP, flowRep.Summary.StateCounts)
	}
}

func assertCloseExternalCancelFlowRejectsInvalidStates(t *testing.T, s *Store, projectID string, clock *time.Time, extSHA string) {
	t.Helper()
	rPreCancelled, evPre := prepareBlockedFlowRequestForExternalClose(t, s, projectID, clock, "already cancelled unit", extSHA)
	if _, err := s.CancelFlowUnit(t.Context(), rPreCancelled.FlowUnitID, uuid.NewV4().String(), CancelFlowUnitInput{
		RequestID: rPreCancelled.ID, Reason: "cancelled earlier",
	}); err != nil {
		t.Fatal(err)
	}
	_, err := s.CloseExternalRequest(t.Context(), rPreCancelled.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "try double cancel", Revision: extSHA, BlockEventID: evPre, CancelFlow: true,
	})
	assertDomainErrorCode(t, err, "conflict")
	shownPre, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: rPreCancelled.ID}, RequestQuery{})
	if err != nil || shownPre.(domain.Request).State != "in_progress" {
		t.Fatalf("rejected cancel-flow mutated request: %+v err=%v", shownPre, err)
	}
	if u := mustLoadFlowUnit(t, s, rPreCancelled.FlowUnitID); u.CancelledReason != "cancelled earlier" {
		t.Fatalf("rejected cancel-flow overwrote cancel reason: %+v", u)
	}

	rUnlinked, evUnlinked := prepareBlockedFlowRequestForExternalClose(t, s, projectID, clock, "unlinked request", extSHA)
	mustExecStore(t, s, "DELETE FROM flow_attempts WHERE request_id=?", rUnlinked.ID)
	_, err = s.CloseExternalRequest(t.Context(), rUnlinked.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "no flow unit", Revision: extSHA, BlockEventID: evUnlinked, CancelFlow: true,
	})
	assertDomainErrorCode(t, err, "conflict")
	shownUnlinked, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: rUnlinked.ID}, RequestQuery{})
	if err != nil || shownUnlinked.(domain.Request).State != "in_progress" {
		t.Fatalf("rejected unlinked cancel-flow mutated request: %+v err=%v", shownUnlinked, err)
	}
}

func TestFlowNegativeValidationsAndConcurrentOutcomeRace(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	other := mustCreateProject(t, s, "other-proj")
	sha := strings.Repeat("1", 40)

	rOpen, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "open target", FlowTargetBranch: "main"})
	// Cannot continue open request.
	_, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: p.ID, Goal: "parallel retry", FlowPreviousRequest: rOpen.ID,
	})
	assertDomainCode(t, err, "conflict")

	mustCompleteRequest(t, s, rOpen.ID, sha, &now, base.Add(10*time.Minute), base.Add(30*time.Minute))
	// Cross-project continuation rejected.
	_, err = s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: other.ID, Goal: "cross project", FlowPreviousRequest: rOpen.ID,
	})
	assertDomainCode(t, err, "conflict")

	// Wrong branch, early delivered_at (before close at 09:30), future delivered_at, mismatched SHA all rejected.
	now = base.Add(40 * time.Minute)
	badConfirms := []struct {
		name string
		in   ConfirmFlowDeliveryInput
		code string
	}{
		{"wrong_branch", ConfirmFlowDeliveryInput{RequestID: rOpen.ID, Revision: sha, DeliveredAt: base.Add(35 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "release", TargetRevision: sha}, "conflict"},
		{"before_acceptance", ConfirmFlowDeliveryInput{RequestID: rOpen.ID, Revision: sha, DeliveredAt: base.Add(25 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha}, "conflict"},
		{"future_time", ConfirmFlowDeliveryInput{RequestID: rOpen.ID, Revision: sha, DeliveredAt: base.Add(50 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha}, "invalid_request"},
		{"wrong_sha", ConfirmFlowDeliveryInput{RequestID: rOpen.ID, Revision: strings.Repeat("2", 40), DeliveredAt: base.Add(35 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha}, "conflict"},
	}
	for _, tc := range badConfirms {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.ConfirmFlowDelivery(t.Context(), rOpen.FlowUnitID, uuid.NewV4().String(), tc.in)
			assertDomainCode(t, err, tc.code)
		})
	}

	// Concurrent confirm vs cancel vs continuation on the same awaiting unit: exactly one wins.
	var wg sync.WaitGroup
	wins := make(chan string, 3)
	wg.Add(3)
	go func() {
		defer wg.Done()
		if _, err := s.ConfirmFlowDelivery(t.Context(), rOpen.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
			RequestID: rOpen.ID, Revision: sha, DeliveredAt: base.Add(35 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha,
		}); err == nil {
			wins <- "confirm"
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := s.CancelFlowUnit(t.Context(), rOpen.FlowUnitID, uuid.NewV4().String(), CancelFlowUnitInput{
			RequestID: rOpen.ID, Reason: "race cancel",
		}); err == nil {
			wins <- "cancel"
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
			ProjectID: p.ID, Goal: "race retry", FlowPreviousRequest: rOpen.ID,
		}); err == nil {
			wins <- "retry"
		}
	}()
	wg.Wait()
	close(wins)
	var winners []string
	for w := range wins {
		winners = append(winners, w)
	}
	if len(winners) != 1 {
		t.Fatalf("expected exactly one winner among confirm/cancel/retry race, got %v", winners)
	}
}
