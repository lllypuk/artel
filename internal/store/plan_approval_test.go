package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustCreatePlanApprovalRequest(t *testing.T, s *Store, projectID, goal string) domain.Request {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:           projectID,
		Goal:                goal,
		ProtocolVersion:     domain.RequestProtocolReviewFlow,
		RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func mustClaimAndCompleteResearch(t *testing.T, s *Store, projectID, rev, text string) (*ClaimedRequestResearch, domain.RequestProposal) {
	t.Helper()
	ctx := t.Context()
	work, err := s.ClaimProjectWork(ctx, projectID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || work == nil || work.RequestResearch == nil || work.Assignment != nil {
		t.Fatalf("expected request_research claim, got work=%+v err=%v", work, err)
	}
	op := work.RequestResearch
	if err := s.StartRequestResearchPrompt(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git", nil); err != nil {
		t.Fatalf("StartRequestResearchPrompt failed: %v", err)
	}
	prop, err := s.CompleteRequestResearch(ctx, op.OperationID, op.Claim, rev, "/tmp/repo.git", text)
	if err != nil {
		t.Fatalf("CompleteRequestResearch failed: %v", err)
	}
	return op, prop
}

func TestMigrateV40ToV41PlanApproval(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v40.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateProject(t, s, "v40-proj")
	req := mustCreateWorkRequest(t, s, proj.ID, "Existing request before v41")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(7,?,?,?,'request_closed_external',?,?)`,
		uuid.NewV4().String(), req.ID, proj.ID, now, `{"kind":"request_closed_external"}`,
	); err != nil {
		t.Fatal(err)
	}
	// Simulate a real v40 database: restore the v40 request_events CHECK constraint
	// (which does NOT allow plan_* kinds), preserve sqlite_sequence=42, drop v41 tables,
	// and rewind user_version=40.
	if _, err := s.db.ExecContext(ctx, "UPDATE sqlite_sequence SET seq=42 WHERE name='request_events'"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE request_research_attempts",
		"DROP TABLE request_plan_proposals",
		"DROP INDEX IF EXISTS work_requests_done_row",
		`CREATE INDEX work_requests_done_row ON work_requests((json_extract(record,'$.state') IN ('done','closed_external'))) WHERE json_extract(record,'$.state') IN ('done','closed_external')`,
		"ALTER TABLE request_events RENAME TO request_events_tmp_v41",
		`CREATE TABLE request_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 event_id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id) ON DELETE CASCADE,
 project_id TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('decision_requested','decision_answered','work_blocked','request_completed','request_closed_external','card_done')),
 occurred_at TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record))
)`,
		`INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_tmp_v41`,
		"DELETE FROM sqlite_sequence WHERE name='request_events'",
		"INSERT INTO sqlite_sequence(name,seq) VALUES('request_events',42)",
		"DROP TABLE request_events_tmp_v41",
		"PRAGMA user_version=40",
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("downgrade step %q: %v", stmt, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v40->v41 failed: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	assertV41UpgradedSchema(t, reopened, proj.ID, req.ID)

	futureVersion := schemaVersion + 1
	if _, err := reopened.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", futureVersion)); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, dbPath); err == nil {
		t.Fatalf("expected Open to fail closed on future schema version %d", futureVersion)
	}
}

func assertV41UpgradedSchema(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("user_version=%d err=%v, want %d", version, err, schemaVersion)
	}
	var seq int64
	if err := s.db.QueryRowContext(ctx, "SELECT seq FROM request_events WHERE request_id=?", reqID).Scan(&seq); err != nil || seq != 7 {
		t.Fatalf("preserved event seq=%d err=%v, want 7", seq, err)
	}
	var seqCounter int64
	if err := s.db.QueryRowContext(ctx, "SELECT seq FROM sqlite_sequence WHERE name='request_events'").Scan(&seqCounter); err != nil || seqCounter != 42 {
		t.Fatalf("sqlite_sequence=%d err=%v, want 42 (preserved high-water)", seqCounter, err)
	}
	var idxSQL string
	if err := s.db.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='index' AND name='work_requests_done_row'").Scan(&idxSQL); err != nil || !strings.Contains(idxSQL, "'rejected'") {
		t.Fatalf("work_requests_done_row missing 'rejected': %q err=%v", idxSQL, err)
	}
	// Verify migrated request_events accepts plan_* events and continues at seq=43.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(?,?,?,'plan_proposal_ready',?,?)`,
		uuid.NewV4().String(), reqID, projID, time.Now().UTC().Format(time.RFC3339Nano), `{"proposal_version":1}`,
	); err != nil {
		t.Fatalf("migrated request_events rejected plan_proposal_ready: %v", err)
	}
	var newSeq int64
	if err := s.db.QueryRowContext(ctx, "SELECT seq FROM request_events WHERE kind='plan_proposal_ready'").Scan(&newSeq); err != nil || newSeq != 43 {
		t.Fatalf("new plan event seq=%d err=%v, want 43", newSeq, err)
	}
}

func TestPlanApprovalLifecycleAndWriteBarriers(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "plan.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	proj := mustCreateProject(t, s, "plan-proj")
	rev1 := strings.Repeat("a", 40)
	rev2 := strings.Repeat("b", 40)

	plainReq := mustCreateWorkRequest(t, s, proj.ID, "Plain request")
	if plainReq.PlanApproval != nil {
		t.Fatalf("expected nil plan_approval by default, got %+v", plainReq.PlanApproval)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?", plainReq.ID); err != nil {
		t.Fatal(err)
	}

	req := mustCreatePlanApprovalRequest(t, s, proj.ID, "Add plan approval gate")
	if req.PlanApproval == nil || !req.PlanApproval.Required || req.PlanApproval.Status != domain.PlanApprovalPendingProposal {
		t.Fatalf("unexpected initial plan_approval: %+v", req.PlanApproval)
	}

	assertPreApprovalWriteBarriers(t, s, req.ID, rev1)
	op1, prop1 := mustClaimAndCompleteResearch(t, s, proj.ID, rev1, "Proposal v1: scope + tests")
	if op1.RequestID != req.ID || prop1.Version != 1 {
		t.Fatalf("unexpected v1 research: op=%+v prop=%+v", op1, prop1)
	}
	if _, err := s.CompleteRequestResearch(ctx, op1.OperationID, op1.Claim, rev1, "/tmp/repo.git", "Stale write"); err == nil {
		t.Fatal("expected late duplicate CompleteRequestResearch to fail")
	}
	if nextWork, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 4}); err != nil || nextWork != nil {
		t.Fatalf("expected no claimable work while awaiting_approval, got %+v err=%v", nextWork, err)
	}

	approveKey, approveBody := assertReviseAndApproveCycle(t, s, proj.ID, req.ID, rev2)
	assertReopenFencingAndRestartRetry(t, s, proj.ID, req.ID, approveKey, approveBody)
}

func assertPreApprovalWriteBarriers(t *testing.T, s *Store, reqID, rev1 string) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.PrepareRequestMutationWithPolicy(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{}, nil); !isConflict(err) {
		t.Fatalf("expected 409 on PrepareRequestMutationWithPolicy(start), got %v", err)
	}
	for _, tc := range []struct {
		action string
		in     RequestInput
	}{
		{"start", RequestInput{}},
		{"add-card", RequestInput{Title: "Card 1"}},
		{"close", RequestInput{Revision: rev1, Verification: "ok", Summary: "done"}},
	} {
		if _, err := s.MutateRequest(ctx, RequestTarget{Action: tc.action, Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), tc.in); !isConflict(err) {
			t.Fatalf("expected 409 on %s before approval, got %v", tc.action, err)
		}
	}
	if _, err := s.SaveRequestPlan(ctx, RequestTarget{Action: "save-plan", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0, Text: "premature plan", CardIDs: []string{uuid.NewV4().String()},
	}); !isConflict(err) {
		t.Fatalf("expected 409 on SaveRequestPlan before approval, got %v", err)
	}
}

func assertReviseAndApproveCycle(t *testing.T, s *Store, projID, reqID, rev2 string) (string, []byte) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.DecideRequestPlan(ctx, reqID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 99, Decision: domain.PlanDecisionApprove,
	}); !isConflict(err) {
		t.Fatalf("expected 409 for stale expected_version, got %v", err)
	}
	if _, err := s.DecideRequestPlan(ctx, reqID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionRevise, Note: "   ",
	}); err == nil {
		t.Fatal("expected validation error for blank revise note")
	}
	if _, err := s.DecideRequestPlan(ctx, reqID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionRevise, Note: "Add rollback section",
	}); err != nil {
		t.Fatalf("DecideRequestPlan(revise) failed: %v", err)
	}
	op2, prop2 := mustClaimAndCompleteResearch(t, s, projID, rev2, "Proposal v2: scope + rollback + tests")
	if op2.ExpectedVersion != 1 || op2.RevisionNote != "Add rollback section" || !strings.Contains(op2.PreviousProposal, "Proposal v1") || prop2.Version != 2 {
		t.Fatalf("unexpected v2 research handoff: op=%+v prop=%+v", op2, prop2)
	}

	approveKey := uuid.NewV4().String()
	approveRes, err := s.DecideRequestPlan(ctx, reqID, approveKey, PlanDecisionInput{
		ExpectedVersion: 2, Decision: domain.PlanDecisionApprove, Note: "Ship it",
	})
	if err != nil {
		t.Fatalf("DecideRequestPlan(approve) failed: %v", err)
	}
	approvedProp, ok, err := s.ApprovedRequestProposal(ctx, reqID)
	if err != nil || !ok || approvedProp.Version != 2 || approvedProp.BaseRevision != rev2 {
		t.Fatalf("ApprovedRequestProposal failed: ok=%v prop=%+v err=%v", ok, approvedProp, err)
	}
	return approveKey, approveRes.Body
}

func assertReopenFencingAndRestartRetry(t *testing.T, s *Store, projID, reqID, approveKey string, approveBody []byte) {
	t.Helper()
	ctx := t.Context()
	coordWork, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || coordWork == nil || coordWork.Assignment == nil || coordWork.Assignment.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claim after approval, got %+v err=%v", coordWork, err)
	}
	if _, err := s.ReopenRequestPlanApproval(ctx, reqID, uuid.NewV4().String(), ReopenPlanApprovalInput{Note: "Scope changed mid-turn"}); !isConflict(err) {
		t.Fatalf("expected 409 on ReopenRequestPlanApproval while coordinator active, got %v", err)
	}
	if err := s.FinishACP(ctx, coordWork.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReopenRequestPlanApproval(ctx, reqID, uuid.NewV4().String(), ReopenPlanApprovalInput{Note: "Outcome changed"}); err != nil {
		t.Fatalf("ReopenRequestPlanApproval failed: %v", err)
	}

	// Reopened request must NOT appear as ready_for_slot in overview or live metrics.
	ovPending, err := s.Overview(ctx, OverviewQuery{OpenLimit: 10, QueueLimit: 10})
	if err != nil || len(ovPending.QueuedRequests) != 1 || ovPending.QueuedRequests[0].Queued != nil {
		t.Fatalf("expected reopened request not queued-for-slot in overview, got open=%+v queued=%+v err=%v", ovPending.OpenRequests, ovPending.QueuedRequests, err)
	}
	metPending, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID})
	if err != nil || len(metPending.Live.Queued) != 0 {
		t.Fatalf("expected reopened request not queued in live metrics, got %+v err=%v", metPending.Live.Queued, err)
	}

	var wakeBefore, wakeAfter int64
	if err := s.db.QueryRowContext(ctx, "SELECT wake FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&wakeBefore); err != nil {
		t.Fatal(err)
	}
	replayRes, err := s.DecideRequestPlan(ctx, reqID, approveKey, PlanDecisionInput{
		ExpectedVersion: 2, Decision: domain.PlanDecisionApprove, Note: "Ship it",
	})
	if err != nil || string(replayRes.Body) != string(approveBody) {
		t.Fatalf("expected idempotent replay of old approve receipt, err=%v", err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT wake FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&wakeAfter); err != nil {
		t.Fatal(err)
	}
	if wakeAfter != wakeBefore {
		t.Fatalf("old approve receipt replay mutated coordinator wake: %d -> %d", wakeBefore, wakeAfter)
	}
	assertRestartRecoveryAndResearchRetry(t, s, projID, reqID)
}

func assertRestartRecoveryAndResearchRetry(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	work3, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || work3 == nil || work3.RequestResearch == nil {
		t.Fatalf("expected v3 research claim after reopen, got %+v err=%v", work3, err)
	}
	if err := s.RecoverBackgroundOperations(ctx); err != nil {
		t.Fatal(err)
	}
	listAfterRestart, err := s.ListRequestProposals(ctx, RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
	if err != nil || listAfterRestart.PlanApproval.Status != domain.PlanApprovalResearchBlocked || listAfterRestart.PlanApproval.BlockReasonCode != "daemon_restart" {
		t.Fatalf("expected research_blocked(daemon_restart), got %+v err=%v", listAfterRestart.PlanApproval, err)
	}
	// Bounded proposal filter checks: latest and explicit version.
	latestList, err := s.ListRequestProposals(ctx, RequestTarget{RequestID: reqID, Actor: domain.RequestOwner}, RequestProposalListOptions{Latest: true})
	if err != nil || len(latestList.Proposals) != 1 || latestList.Proposals[0].Version != 2 {
		t.Fatalf("unexpected latest proposal list: %+v err=%v", latestList, err)
	}
	v1List, err := s.ListRequestProposals(ctx, RequestTarget{RequestID: reqID, Actor: domain.RequestOwner}, RequestProposalListOptions{Version: 1})
	if err != nil || len(v1List.Proposals) != 1 || v1List.Proposals[0].Version != 1 {
		t.Fatalf("unexpected v1 proposal list: %+v err=%v", v1List, err)
	}
	if _, err := s.RetryRequestResearch(ctx, reqID, uuid.NewV4().String(), RetryRequestResearchInput{Note: "Retry after restart"}); err != nil {
		t.Fatalf("RetryRequestResearch failed: %v", err)
	}
}

func TestPlanApprovalRejectCancelsOpenFlowAndPreservesPreCancelledFlow(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "reject.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	proj := mustCreateProject(t, s, "reject-proj")
	rev := strings.Repeat("c", 40)

	createReadyProposal := func(goal string) domain.Request {
		res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
			ProjectID: proj.ID, Goal: goal, FlowTargetBranch: "main", FlowTimezone: "UTC", RequirePlanApproval: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var req domain.Request
		if err := json.Unmarshal(res.Body, &req); err != nil {
			t.Fatal(err)
		}
		mustClaimAndCompleteResearch(t, s, proj.ID, rev, "Proposal for "+goal)
		return req
	}

	// Case 1: reject on a revmux project latches review_required=true in SQL and fresh read,
	// cancels linked open flow_unit, and updates read projections cleanly.
	if _, err := s.db.ExecContext(ctx, "UPDATE projects SET review_mode='revmux' WHERE id=?", proj.ID); err != nil {
		t.Fatal(err)
	}
	req1 := createReadyProposal("Reject cancels open flow")
	res1, err := s.DecideRequestPlan(ctx, req1.ID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionReject, Note: "Out of scope",
	})
	if err != nil {
		t.Fatalf("reject req1 failed: %v", err)
	}
	var out1 domain.RequestPlanDecisionResult
	if err := json.Unmarshal(res1.Body, &out1); err != nil {
		t.Fatal(err)
	}
	if out1.Request.State != domain.RequestPlanRejected || out1.Request.PlanApproval.Status != domain.PlanApprovalRejected {
		t.Fatalf("unexpected rejected request: %+v", out1.Request)
	}
	assertFlowUnitCancelled(t, s, req1.FlowUnitID, "Out of scope", "")
	assertRejectedReadProjections(t, s, proj.ID, req1.ID)

	// Case 2 (#295): pre-cancelled flow_unit does not block reject and retains prior cancel metadata.
	req2 := createReadyProposal("Reject after pre-cancelled flow")
	if _, err := s.CancelFlowUnit(ctx, req2.FlowUnitID, uuid.NewV4().String(), CancelFlowUnitInput{RequestID: req2.ID, Reason: "Owner cancelled flow first"}); err != nil {
		t.Fatalf("CancelFlowUnit failed: %v", err)
	}
	var priorCancelledAt string
	if err := s.db.QueryRowContext(ctx, "SELECT coalesce(cancelled_at,'') FROM flow_units WHERE id=?", req2.FlowUnitID).Scan(&priorCancelledAt); err != nil || priorCancelledAt == "" {
		t.Fatalf("expected prior cancelled_at, got %q err=%v", priorCancelledAt, err)
	}
	if _, err := s.DecideRequestPlan(ctx, req2.ID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionReject, Note: "Rejecting proposal too",
	}); err != nil {
		t.Fatalf("reject on pre-cancelled flow_unit failed (#295): %v", err)
	}
	assertFlowUnitCancelled(t, s, req2.FlowUnitID, "Owner cancelled flow first", priorCancelledAt)
}

func assertFlowUnitCancelled(t *testing.T, s *Store, unitID, wantReason, wantAt string) {
	t.Helper()
	var outcome, reason, cancelledAt string
	if err := s.db.QueryRowContext(t.Context(), "SELECT outcome, coalesce(cancelled_reason,''), coalesce(cancelled_at,'') FROM flow_units WHERE id=?", unitID).Scan(&outcome, &reason, &cancelledAt); err != nil {
		t.Fatal(err)
	}
	if outcome != string(domain.FlowOutcomeCancelled) || reason != wantReason || (wantAt != "" && cancelledAt != wantAt) {
		t.Fatalf("unexpected flow_unit state: outcome=%q reason=%q at=%q", outcome, reason, cancelledAt)
	}
}

func assertRejectedReadProjections(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	ov, err := s.Overview(ctx, OverviewQuery{DoneLimit: 10})
	if err != nil || len(ov.OpenRequests) != 0 || len(ov.DoneRequests) != 1 || ov.DoneRequests[0].State != domain.RequestPlanRejected {
		t.Fatalf("unexpected overview for rejected request: ov=%+v err=%v", ov, err)
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, Limit: 10})
	if err != nil || len(kb.Tasks) != 1 || kb.Tasks[0].BoardStage != domain.RequestPlanRejected {
		t.Fatalf("unexpected kanban for rejected request: kb=%+v err=%v", kb, err)
	}
	met, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID})
	if err != nil || met.Flow.State != domain.RequestPlanRejected || met.Flow.CompletedAt != nil || met.Flow.OpenElapsedMS != nil ||
		met.Flow.QueueTimeInPeriodMS == nil || met.Flow.QueueTimeTotalMS == nil {
		t.Fatalf("unexpected metrics for rejected request: flow=%+v err=%v", met.Flow, err)
	}
	// Verify SQL review_required column and fresh request read both report review_required=true.
	var colReviewReq bool
	if err := s.db.QueryRowContext(ctx, "SELECT review_required FROM work_requests WHERE id=?", reqID).Scan(&colReviewReq); err != nil || !colReviewReq {
		t.Fatalf("expected latched review_required=true in SQL column, got %v err=%v", colReviewReq, err)
	}
	showRaw, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	freshReq, ok := showRaw.(domain.Request)
	if !ok || !freshReq.ReviewRequired {
		t.Fatalf("expected fresh request read review_required=true, got %#v", showRaw)
	}
	if err := s.verifyNoOpenAutonomousWorkForTest(ctx, projID); err != nil {
		t.Fatalf("rejected request must not block attach/open-work check: %v", err)
	}
}

func (s *Store) verifyNoOpenAutonomousWorkForTest(ctx context.Context, projectID string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return ensureNoOpenAutonomousWorkTx(ctx, tx, projectID)
}

func isConflict(err error) bool {
	var de *domain.Error
	return errors.As(err, &de) && de.Code == "conflict"
}

func assertFlowPlanBlockedAndRetryAction(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	wFail, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || wFail == nil || wFail.RequestResearch == nil {
		t.Fatalf("expected research claim, got %+v err=%v", wFail, err)
	}
	if err := s.FailRequestResearch(ctx, wFail.RequestResearch.OperationID, wFail.RequestResearch.Claim, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_policy_invalid"); err != nil {
		t.Fatal(err)
	}
	flowBlocked, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, List: FlowListAll, Limit: 10})
	if err != nil || flowBlocked.List == nil || len(flowBlocked.List.Items) != 1 || flowBlocked.List.Items[0].RequiredAction != "retry_or_reject_plan" {
		t.Fatalf("expected required_action=retry_or_reject_plan while blocked, got %+v err=%v", flowBlocked.List, err)
	}
	if _, err := s.RetryRequestResearch(ctx, reqID, uuid.NewV4().String(), RetryRequestResearchInput{Note: "Fixed policy"}); err != nil {
		t.Fatal(err)
	}
	flowRetrying, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: projID, List: FlowListAll, Limit: 10})
	if err != nil || flowRetrying.List == nil || len(flowRetrying.List.Items) != 1 || flowRetrying.List.Items[0].RequiredAction != "" || flowRetrying.SnapshotID == flowBlocked.SnapshotID {
		t.Fatalf("expected pending research (empty action) and refreshed snapshot after retry, got %+v snap=%q prev=%q err=%v", flowRetrying.List, flowRetrying.SnapshotID, flowBlocked.SnapshotID, err)
	}
}

func TestPlanApprovalFlowRequiredActionAndAutonomyIntervention(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "flow-plan.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	proj := mustCreateProject(t, s, "flow-plan-proj")
	rev := strings.Repeat("e", 40)
	req := mustCreatePlanApprovalRequest(t, s, proj.ID, "Gated flow autonomy test")
	assertFlowPlanBlockedAndRetryAction(t, s, proj.ID, req.ID)

	// While awaiting_approval, flow required_action must recommend decide_plan (not start_request).
	mustClaimAndCompleteResearch(t, s, proj.ID, rev, "Proposal v1")
	flowBefore, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: proj.ID, List: FlowListAll, Limit: 10})
	if err != nil || flowBefore.List == nil || len(flowBefore.List.Items) != 1 || flowBefore.List.Items[0].RequiredAction != "decide_plan" {
		t.Fatalf("expected required_action=decide_plan while awaiting_approval, got %+v err=%v", flowBefore.List, err)
	}

	// Approve, start, complete via close -> must count as accepted_with_intervention (not autonomous_accepted).
	if _, err := s.DecideRequestPlan(ctx, req.ID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionApprove,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "Implement approved plan"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		actor, state, reviewAction, rev, reason string
		ver                                     int64
	}{
		{card.ID, "development", "", "", "", 1},
		{card.ID, "review", "", rev, "", 2},
		{domain.Coordinator, "review", domain.CardReviewActionAccept, "", "Matches approved plan", 3},
	} {
		if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: step.actor, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
			State: step.state, ExpectedVersion: step.ver, Revision: step.rev, ReviewAction: step.reviewAction, Reason: step.reason,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: "ok", Summary: "done",
	}); err != nil {
		t.Fatal(err)
	}
	flowAfter, err := s.ProjectFlowMetrics(ctx, ProjectFlowMetricsQuery{ProjectID: proj.ID})
	if err != nil {
		t.Fatal(err)
	}
	if flowAfter.Summary.Autonomy.AcceptedWithIntervention != 1 || flowAfter.Summary.Autonomy.AutonomousAccepted != 0 {
		t.Fatalf("plan-approved completion must count as accepted_with_intervention, got %+v", flowAfter.Summary.Autonomy)
	}
}

func mustFailResearchAndReadBlockID(t *testing.T, s *Store, projID, reqID, reasonCode string) string {
	t.Helper()
	ctx := t.Context()
	claim, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || claim == nil || claim.RequestResearch == nil {
		t.Fatalf("claim (%s): %+v err=%v", reasonCode, claim, err)
	}
	if err := s.FailRequestResearch(ctx, claim.RequestResearch.OperationID, claim.RequestResearch.Claim,
		domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, reasonCode); err != nil {
		t.Fatal(err)
	}
	val, err := s.ReadRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	blockID := val.(domain.Request).PlanApproval.BlockID
	if blockID == "" {
		t.Fatalf("expected non-empty BlockID after %s", reasonCode)
	}
	return blockID
}

func TestRetryRequestResearchFencesConcurrentBlockIdentityAndReceiptLookup(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "retry-fence.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	proj := mustCreateProject(t, s, "retry-fence-proj")
	req := mustCreatePlanApprovalRequest(t, s, proj.ID, "Retry ABA fence")

	// First research failure -> research_blocked with BlockID B1 at version 0.
	b1 := mustFailResearchAndReadBlockID(t, s, proj.ID, req.ID, "first_failure")

	// Another client retries B1 and that attempt fails too -> new BlockID B2 at the same version 0.
	retry1Key := uuid.NewV4().String()
	statusBefore, err := s.LookupMutationReceiptStatus(ctx, retry1Key)
	if err != nil || statusBefore.Found {
		t.Fatalf("expected receipt not found before commit, got %+v err=%v", statusBefore, err)
	}
	zero := int64(0)
	if _, err := s.RetryRequestResearch(ctx, req.ID, retry1Key, RetryRequestResearchInput{
		ExpectedVersion: &zero,
		ExpectedBlockID: b1,
	}); err != nil {
		t.Fatalf("retry B1 failed: %v", err)
	}
	statusAfter, err := s.LookupMutationReceiptStatus(ctx, retry1Key)
	if err != nil || !statusAfter.Found || statusAfter.Method != "POST" || statusAfter.Status != 200 || statusAfter.Path != "/acp/v1/requests/"+req.ID+"/research-retry" {
		t.Fatalf("expected committed receipt metadata, got %+v err=%v", statusAfter, err)
	}
	b2 := mustFailResearchAndReadBlockID(t, s, proj.ID, req.ID, "second_failure")
	if b2 == b1 {
		t.Fatalf("expected distinct BlockID after second block, b1=%q b2=%q", b1, b2)
	}

	// Stale TUI confirmation referencing B1 must fail with 409 Conflict and NOT enqueue a new attempt.
	if _, err := s.RetryRequestResearch(ctx, req.ID, uuid.NewV4().String(), RetryRequestResearchInput{
		ExpectedVersion: &zero,
		ExpectedBlockID: b1,
	}); !isConflict(err) {
		t.Fatalf("expected 409 conflict for stale ExpectedBlockID, got %v", err)
	}
	claimNone, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || claimNone != nil {
		t.Fatalf("stale retry must not enqueue research, got %+v err=%v", claimNone, err)
	}

	// Fresh confirmation referencing B2 succeeds.
	if _, err := s.RetryRequestResearch(ctx, req.ID, uuid.NewV4().String(), RetryRequestResearchInput{
		ExpectedVersion: &zero,
		ExpectedBlockID: b2,
	}); err != nil {
		t.Fatalf("retry with fresh B2 failed: %v", err)
	}
}
