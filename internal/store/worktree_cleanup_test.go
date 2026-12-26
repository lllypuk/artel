package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Observable failures (Navigator #191, #193):
//  1. Active request_deliveries (state='in_progress') and delivery groups whose
//     unit only has publish_branch='succeeded' (not merge_target_branch='succeeded')
//     must block worktree cleanup; once merge_target_branch='succeeded' with no
//     in_progress/unknown deliveries, the group no longer blocks cleanup.
//  2. Revmux-only requests (no acceptance criteria) with a passed review report
//     result_readiness=ready_to_close; multi-card requests with criteria report
//     verification_readiness=ready_for_checks once all cards are accepted; active
//     developer turns block ready_to_close.
func TestWorktreeCleanupDeliveryBlockersAndProgressSummaryEdgeCases(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	projID := seedStoreCleanupTestProject(t, s)
	reqID := seedStoreCleanupDoneRequest(t, s, projID, dataDir)

	// 1. Active request_deliveries (in_progress) MUST block cleanup.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	delID := uuid.NewV4().String()
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_deliveries(
 id,request_id,project_id,idempotency_key,request_path,request_hash,action,
 verified_revision,base_revision,branch,state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		delID, reqID, projID, uuid.NewV4().String(), "/deliveries", "h1", "publish_branch",
		shaB, shaA, RequestWorkspaceBranchPrefix+reqID, "in_progress", 1, now, now); err != nil {
		t.Fatal(err)
	}
	cands, _, err := s.ListProjectWorkspacesForCleanup(ctx, projID, []string{reqID})
	if err != nil || len(cands) != 1 || !slices.Contains(cands[0].StoreReasons, "active_execution") {
		t.Fatalf("expected active_execution for in_progress request_delivery, got %+v err=%v", cands, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE request_deliveries SET state='succeeded' WHERE id=?", delID); err != nil {
		t.Fatal(err)
	}

	// 2. Delivery group with publish_branch='succeeded' (NOT merged) MUST block cleanup.
	groupID := uuid.NewV4().String()
	unitID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_groups(
 id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,
 source_project_root,source_repo_common_dir,decision_state,resolved_strategy,
 version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		groupID, projID, "request_list", "", "g", "single_pr", "main",
		"/tmp/repo", "/tmp/repo/.git", "fixed", "single_pr", 1, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position,depends_on_json,review_required) VALUES(?,?,?,?,0)`,
		groupID, reqID, 0, "[]"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_units(
 id,group_id,project_id,unit_key,merge_order,depends_on_units_json,target_branch,
 delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,
 version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		unitID, groupID, projID, "u1", 1, "[]", "main", "artel/delivery/"+groupID+"/u1",
		shaA, shaB, "assembled", "direct_request", 1, now, now); err != nil {
		t.Fatal(err)
	}
	pubUnitDelID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
 id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,
 target_branch,delivery_branch,base_revision,assembled_revision,state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		pubUnitDelID, groupID, unitID, projID, uuid.NewV4().String(), "/dg", "h2", "publish_branch",
		"main", "artel/delivery/"+groupID+"/u1", shaA, shaB, "succeeded", 1, now, now); err != nil {
		t.Fatal(err)
	}
	cands, _, err = s.ListProjectWorkspacesForCleanup(ctx, projID, []string{reqID})
	if err != nil || len(cands) != 1 || !slices.Contains(cands[0].StoreReasons, "referenced_by_delivery_group") {
		t.Fatalf("publish_branch alone must still block cleanup, got %+v err=%v", cands, err)
	}

	// Once merge_target_branch succeeds (and nothing is in_progress/unknown), cleanup is unblocked!
	mergeUnitDelID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
 id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,
 target_branch,delivery_branch,base_revision,assembled_revision,state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		mergeUnitDelID, groupID, unitID, projID, uuid.NewV4().String(), "/dg", "h3", "merge_target_branch",
		"main", "artel/delivery/"+groupID+"/u1", shaA, shaB, "succeeded", 1, now, now); err != nil {
		t.Fatal(err)
	}
	cands, _, err = s.ListProjectWorkspacesForCleanup(ctx, projID, []string{reqID})
	if err != nil || len(cands) != 1 || len(cands[0].StoreReasons) != 0 {
		t.Fatalf("merged delivery group must unblock cleanup, got %+v err=%v", cands, err)
	}
}

func seedStoreCleanupTestProject(t *testing.T, s *Store) string {
	t.Helper()
	ctx := t.Context()
	projID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	p := domain.Project{
		ID:         projID,
		Name:       "cleanup-store-test",
		RootPath:   filepath.Join(t.TempDir(), "repo"),
		ReviewMode: domain.ReviewModeCoordinator,
		Version:    1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	raw, _ := json.Marshal(p)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO projects(id,root_path,archived,record,review_mode) VALUES(?,?,0,?,?)",
		p.ID, p.RootPath, string(raw), string(p.ReviewMode)); err != nil {
		t.Fatal(err)
	}
	return projID
}

func seedStoreCleanupDoneRequest(t *testing.T, s *Store, projID, dataDir string) string {
	t.Helper()
	ctx := t.Context()
	reqID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	r := domain.Request{
		ID:              reqID,
		ProjectID:       projID,
		Goal:            "done request",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		State:           "done",
		Coordinator:     domain.Coordinator,
		Result: &domain.RequestResult{
			Revision:     shaB,
			Verification: "ok",
			Summary:      "done",
			Author:       domain.Coordinator,
			CreatedAt:    now,
		},
		CreatedAt: now,
	}
	raw, _ := json.Marshal(r)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO work_requests(id,project_id,record,started_at,review_required) VALUES(?,?,?,?,0)",
		r.ID, r.ProjectID, string(raw), now); err != nil {
		t.Fatal(err)
	}
	wtPath := filepath.Join(dataDir+".worktrees", reqID)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_workspaces(
 request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,
 cleaned_at,cleaned_target_branch,cleaned_target_revision,
 worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) VALUES(?,?,?,?,?,?,?,?,?,NULL,'','','1','2','1','3',?,?)`,
		reqID, "/tmp/repo", "/tmp/repo/.git", shaA, RequestWorkspaceBranchPrefix+reqID, wtPath,
		RequestWorkspaceReady, now, now, "/tmp/repo/.git/worktrees/w1", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	return reqID
}

// Observable failure (revmux 08 [1] + Navigator #215): an idle developer
// assignment with directed=1 blocks a claimed ACP coordinator in
// requireReviewFlowCloseReady, so Progress must report not_ready / not_ready_for_checks
// for claimed callers while leaving manual coordinator callers unaffected.
func TestDirectedIdleDeveloperBlocksClaimedCoordinatorProgressOnly(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	s, err := Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	projID := seedStoreCleanupTestProject(t, s)
	now := "2026-12-26T00:00:00Z"
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	shaA := strings.Repeat("a", 40)
	req := domain.Request{
		ID:              reqID,
		ProjectID:       projID,
		Goal:            "directed dev check",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
		State:           "in_progress",
		Coordinator:     domain.Coordinator,
		CreatedAt:       now,
	}
	reqRaw, _ := json.Marshal(req)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO work_requests(id,project_id,record,started_at,review_required) VALUES(?,?,?,?,0)",
		reqID, projID, string(reqRaw), now); err != nil {
		t.Fatal(err)
	}
	card := domain.RequestCard{
		ID: cardID, RequestID: reqID, Title: "c1", Developer: cardID,
		State: "review", ReviewStatus: domain.CardReviewStatusAccepted, Revision: shaA, Version: 4,
		Acceptance: &domain.CardAcceptance{Version: 4, Revision: shaA, Author: domain.Coordinator, Reason: "ok", AcceptedAt: now},
	}
	cardRaw, _ := json.Marshal(card)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO request_cards(id,request_id,record) VALUES(?,?,?)",
		cardID, reqID, string(cardRaw)); err != nil {
		t.Fatal(err)
	}
	claimID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO acp_assignments(
 request_id,participant,wake,consumed,directed,phase,claim
) VALUES(?,'coordinator',1,1,0,'running',?)`, reqID, claimID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO acp_assignments(
 request_id,participant,wake,consumed,directed,phase
) VALUES(?,?,1,0,1,'idle')`, reqID, cardID); err != nil {
		t.Fatal(err)
	}

	// Claimed ACP coordinator: directed=1 idle developer MUST block close readiness!
	rawClaimed, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqID, Claim: claimID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawClaimed.(domain.Request).Progress; p == nil || p.ResultReadiness != domain.ResultNotReady {
		t.Fatalf("claimed coordinator must see not_ready when idle developer has directed=1, got %+v", p)
	}

	// Manual coordinator (no Claim): NOT blocked by directed=1!
	rawManual, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawManual.(domain.Request).Progress; p == nil || p.ResultReadiness != domain.ResultReadyToClose {
		t.Fatalf("manual coordinator must remain ready_to_close when idle developer has directed=1, got %+v", p)
	}
}
