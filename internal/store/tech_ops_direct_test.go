package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func openTestStoreV44(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustInsertReadyWorkspace(t *testing.T, s *Store, requestID, projectRoot, baseRev string) {
	t.Helper()
	now := "2026-12-28T15:00:00Z"
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO request_workspaces(
 request_id,project_root,repo_common_dir,worktree_path,branch,base_revision,state,
 created_at,ready_at,worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) VALUES(?,?,?,?,?,?,'ready',?,?,1,2,1,3,?,?)`,
		requestID, projectRoot, filepath.Join(projectRoot, ".git"), filepath.Join(projectRoot, ".wt-"+requestID), "artel/request/"+requestID, baseRev,
		now, now, filepath.Join(projectRoot, ".git", "worktrees", requestID), "marker-"+requestID,
	); err != nil {
		t.Fatalf("insert ready workspace: %v", err)
	}
}

func mustCreateProjectWithReviewMode(t *testing.T, s *Store, name string, mode domain.ReviewMode) domain.Project {
	t.Helper()
	p := mustCreateProject(t, s, name)
	if mode == domain.ReviewModeRevmux {
		if _, err := s.db.ExecContext(t.Context(), `UPDATE projects SET review_mode='revmux', record=json_set(record,'$.review_mode','revmux') WHERE id=?`, p.ID); err != nil {
			t.Fatalf("set review_mode=revmux: %v", err)
		}
		p.ReviewMode = mode
	}
	return p
}

func mustClaimTechOpV44(t *testing.T, s *Store, projID, wantOpID string, maxRounds int) *ClaimedTechOp {
	t.Helper()
	claimed, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{ReviewMaxRounds: maxRounds})
	if err != nil || claimed == nil || claimed.TechOp == nil || (wantOpID != "" && claimed.TechOp.Op.ID != wantOpID) {
		t.Fatalf("claim tech op %s: got %+v err=%v", wantOpID, claimed, err)
	}
	return claimed.TechOp
}

func mustCreateTechOpV44(t *testing.T, s *Store, reqID, cardID string, ver int64, rev string, kind domain.TechOpKind, policy TechOpPolicy) domain.RequestTechOp {
	t.Helper()
	res, err := s.CreateRequestTechOp(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: cardID, ExpectedVersion: ver, Revision: rev, Kind: kind,
	}, policy)
	if err != nil || res.Status != http.StatusAccepted {
		t.Fatalf("create tech op %s: status=%d err=%v", kind, res.Status, err)
	}
	var op domain.RequestTechOp
	if err := json.Unmarshal(res.Body, &op); err != nil {
		t.Fatal(err)
	}
	return op
}

func mustRetryTechOpV44(t *testing.T, s *Store, reqID, opID string, policy TechOpPolicy) domain.RequestTechOp {
	t.Helper()
	res, err := s.RetryRequestTechOp(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), opID, policy)
	if err != nil {
		t.Fatalf("retry tech op %s: %v", opID, err)
	}
	var op domain.RequestTechOp
	if err := json.Unmarshal(res.Body, &op); err != nil {
		t.Fatal(err)
	}
	return op
}

func TestMigrateV43ToV44OptionalCoordinatorAndFKIntegrity(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	proj := mustCreateProject(t, s, "v43-existing")
	coordVer, devVer, now := strings.Repeat("a", 64), strings.Repeat("b", 64), "2026-12-28T15:00:00Z"
	insertBindingSQL := `INSERT INTO project_acp_bindings(
 project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
) VALUES(?,1,?,?,'sha1',?,?,'dev',?,'','','','','','',1,?,?)`
	if _, err := s.db.ExecContext(ctx, insertBindingSQL, proj.ID, proj.RootPath, filepath.Join(proj.RootPath, ".git"), "coord", coordVer, devVer, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE request_tech_ops;
ALTER TABLE work_requests DROP COLUMN execution_mode;
CREATE TABLE project_acp_bindings_v43 (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 version INTEGER NOT NULL CHECK(version >= 1),
 canonical_root TEXT NOT NULL CHECK(canonical_root != ''),
 repo_common_dir TEXT NOT NULL CHECK(repo_common_dir != ''),
 object_format TEXT NOT NULL DEFAULT '' CHECK(object_format IN ('','sha1','sha256')),
 coordinator_profile TEXT NOT NULL CHECK(coordinator_profile != ''),
 coordinator_profile_version TEXT NOT NULL CHECK(length(coordinator_profile_version) = 64),
 developer_profile TEXT NOT NULL CHECK(developer_profile != ''),
 developer_profile_version TEXT NOT NULL CHECK(length(developer_profile_version) = 64),
 review_profile TEXT NOT NULL DEFAULT '',
 review_profile_version TEXT NOT NULL DEFAULT '' CHECK((review_profile = '' AND review_profile_version = '') OR (review_profile != '' AND length(review_profile_version) = 64)),
 research_profile TEXT NOT NULL DEFAULT '',
 research_profile_version TEXT NOT NULL DEFAULT '' CHECK((research_profile = '' AND research_profile_version = '') OR (research_profile != '' AND length(research_profile_version) = 64)),
 delivery_check_profile TEXT NOT NULL DEFAULT '',
 delivery_check_profile_version TEXT NOT NULL DEFAULT '' CHECK((delivery_check_profile = '' AND delivery_check_profile_version = '') OR (delivery_check_profile != '' AND length(delivery_check_profile_version) = 64)),
 max_concurrent_requests INTEGER NOT NULL DEFAULT 1 CHECK(max_concurrent_requests >= 1 AND max_concurrent_requests <= 8),
 created_at TEXT NOT NULL CHECK(created_at != ''),
 updated_at TEXT NOT NULL CHECK(updated_at != '')
);
INSERT INTO project_acp_bindings_v43 SELECT * FROM project_acp_bindings;
DROP TABLE project_acp_bindings;
ALTER TABLE project_acp_bindings_v43 RENAME TO project_acp_bindings;
CREATE INDEX project_acp_bindings_repo_common_dir ON project_acp_bindings(repo_common_dir);
PRAGMA user_version=43;`); err != nil {
		t.Fatalf("prepare v43 fixture: %v", err)
	}
	_ = s.Close()

	s, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v43->v44 failed: %v", err)
	}
	defer func() { _ = s.Close() }()
	assertV44SchemaAndBindings(t, s, proj.ID, coordVer, devVer, now, insertBindingSQL)
}

func assertV44SchemaAndBindings(t *testing.T, s *Store, projID, coordVer, devVer, now, insertBindingSQL string) {
	t.Helper()
	ctx := t.Context()
	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version=%d want %d err=%v", ver, schemaVersion, err)
	}
	fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fkRows.Close() }()
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check returned foreign key violation")
	}
	b, found, err := s.ProjectACPBinding(ctx, projID)
	if err != nil || !found || b.Coordinator.Name != "coord" || b.Coordinator.Version != coordVer {
		t.Fatalf("existing binding not preserved: found=%v b=%+v err=%v", found, b, err)
	}
	var idxName string
	if err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name='project_acp_bindings_repo_common_dir'`).Scan(&idxName); err != nil {
		t.Fatalf("missing index after rebuild: %v", err)
	}
	projDirect := mustCreateProject(t, s, "v44-direct-only")
	if _, err := s.db.ExecContext(ctx, insertBindingSQL, projDirect.ID, projDirect.RootPath, filepath.Join(projDirect.RootPath, ".git"), "", "", devVer, now, now); err != nil {
		t.Fatalf("direct-only binding insert failed: %v", err)
	}
	projBad := mustCreateProject(t, s, "v44-half-coord")
	if _, err := s.db.ExecContext(ctx, insertBindingSQL, projBad.ID, projBad.RootPath, filepath.Join(projBad.RootPath, ".git"), "coord", "", devVer, now, now); err == nil {
		t.Fatal("expected CHECK failure for non-empty coordinator_profile with empty version")
	}
}

func TestDirectModeReceiptHashCompatAndDirectOnlyCreateGuard(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "direct-only-guard")
	devVer, now := strings.Repeat("d", 64), "2026-12-28T15:10:00Z"

	legacyKey := uuid.NewV4().String()
	legacyIn := RequestInput{ProjectID: proj.ID, Goal: "legacy omitted mode"}
	res1, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, legacyKey, legacyIn)
	if err != nil {
		t.Fatal(err)
	}
	var legacyReq domain.Request
	_ = json.Unmarshal(res1.Body, &legacyReq)
	if legacyReq.EffectiveExecutionMode() != domain.ExecutionModeCoordinator {
		t.Fatalf("omitted execution_mode resolved to %q", legacyReq.EffectiveExecutionMode())
	}

	if _, err := s.db.ExecContext(ctx, `INSERT INTO project_acp_bindings(
 project_id,version,canonical_root,repo_common_dir,object_format,
 coordinator_profile,coordinator_profile_version,developer_profile,developer_profile_version,
 review_profile,review_profile_version,research_profile,research_profile_version,
 delivery_check_profile,delivery_check_profile_version,max_concurrent_requests,created_at,updated_at
) VALUES(?,1,?,?,'sha1','','','dev',?,'','','','','','',1,?,?)`,
		proj.ID, proj.RootPath, filepath.Join(proj.RootPath, ".git"), devVer, now, now,
	); err != nil {
		t.Fatal(err)
	}
	if replay, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, legacyKey, legacyIn); err != nil || string(replay.Body) != string(res1.Body) {
		t.Fatalf("expected legacy replay before direct-only binding check, err=%v", err)
	}

	var countBefore, countAfter int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM work_requests WHERE project_id=?`, proj.ID).Scan(&countBefore)
	for _, mode := range []string{"", domain.ExecutionModeCoordinator} {
		_, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
			ProjectID: proj.ID, Goal: "must fail closed", ExecutionMode: mode,
		})
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "conflict" {
			t.Fatalf("mode=%q expected 409 conflict, got %v", mode, err)
		}
	}
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM work_requests WHERE project_id=?`, proj.ID).Scan(&countAfter)
	if countAfter != countBefore {
		t.Fatalf("rejected coordinator create inserted row: before=%d after=%d", countBefore, countAfter)
	}
	resDirect, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "direct mode request", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var directReq domain.Request
	_ = json.Unmarshal(resDirect.Body, &directReq)
	if !directReq.IsDirectMode() {
		t.Fatalf("expected direct mode request, got %+v", directReq)
	}
}

func setupSubmittedCardForTechOpTest(t *testing.T, s *Store, proj domain.Project, candRev string) (domain.Request, domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	resCreate, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "verify tech op CAS and shared budget", ProtocolVersion: domain.RequestProtocolReviewFlow,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{{
			ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resCreate.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{})
	cardRes, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "work"})
	var card domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &card)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	subRes, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: candRev})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(subRes.Body, &card)
	return req, card
}

func TestTechOpLifecycleCASBudgetAndPreCloseSeparation(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProjectWithReviewMode(t, s, "tech-ops-proj", domain.ReviewModeRevmux)
	candRev := strings.Repeat("2", 40)
	req, card := setupSubmittedCardForTechOpTest(t, s, proj, candRev)
	policy := TechOpPolicy{MaxReviewRounds: 2, MaxAutoReworkAttempts: 3}

	op1 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, candRev, domain.TechOpKindCandidateReview, policy)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "try bypass",
	}); err == nil {
		t.Fatal("expected move to be fenced while tech op is queued")
	}

	claimed1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 2)
	fin1, err := s.FinishTechOp(ctx, op1.ID, claimed1.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusUnavailable, BudgetConsumed: false, Summary: "revmux binary missing", ErrorCode: "review_binary_unavailable", Policy: policy,
	})
	if err != nil || fin1.Status != domain.TechOpStatusUnavailable || fin1.BudgetConsumed {
		t.Fatalf("expected unavailable with budget_consumed=false, got %+v err=%v", fin1, err)
	}

	op2 := mustRetryTechOpV44(t, s, req.ID, op1.ID, policy)
	if _, err := s.FinishTechOp(ctx, op1.ID, claimed1.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Policy: policy}); err == nil {
		t.Fatal("stale claim finish on superseded op1 must be rejected")
	}
	claimed2 := mustClaimTechOpV44(t, s, proj.ID, op2.ID, 2)
	if err := s.MarkTechOpBudgetConsumed(ctx, op2.ID, claimed2.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if err := s.RecoverTechOps(ctx); err != nil {
		t.Fatal(err)
	}
	ops, err := s.ListRequestTechOps(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID})
	if err != nil || len(ops) != 2 || ops[1].Status != domain.TechOpStatusInterrupted || !ops[1].BudgetConsumed {
		t.Fatalf("expected op2 interrupted with budget_consumed=true, got %+v err=%v", ops, err)
	}

	op3 := mustRetryTechOpV44(t, s, req.ID, op2.ID, policy)
	claimed3 := mustClaimTechOpV44(t, s, proj.ID, op3.ID, 2)
	if err := s.MarkTechOpBudgetConsumed(ctx, op3.ID, claimed3.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, op3.ID, claimed3.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, BudgetConsumed: true, Summary: "candidate review passed", Policy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	assertSharedBudgetAndCloseSeparation(t, s, proj.ID, req.ID, card, candRev, policy)
}

func assertSharedBudgetAndCloseSeparation(t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, candRev string, policy TechOpPolicy) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: card.Version, Revision: candRev, Kind: domain.TechOpKindCandidateReview,
	}, policy); err == nil {
		t.Fatal("expected shared review round limit (2/2) to block 3rd candidate_review")
	}
	chkOp := mustCreateTechOpV44(t, s, reqID, card.ID, card.Version, candRev, domain.TechOpKindCandidateCheck, policy)
	claimedChk := mustClaimTechOpV44(t, s, projID, chkOp.ID, 2)
	if _, err := s.FinishTechOp(ctx, chkOp.ID, claimedChk.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, Summary: "candidate check passed", Policy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	accRes, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accepted",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(accRes.Body, &card)
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: candRev, Verification: "try final review over shared budget", CardVersions: []string{card.ID + "@4"},
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err == nil {
		t.Fatal("final request-review MUST fail closed when shared review budget (2/2) was exhausted by candidate_review")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: candRev, Verification: "tried bypass", Summary: "should fail", CardVersions: []string{card.ID + "@4"},
	}); err == nil {
		t.Fatal("close MUST fail when only candidate_check/candidate_review passed without final pre-close gates")
	}
	// With MaxRounds=3 (2 candidate_review rounds consumed, 1 remaining), final request-review is admitted with contiguous Round=1.
	revRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: candRev, Verification: "final review within shared budget 3", CardVersions: []string{card.ID + "@4"},
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 3}})
	if err != nil {
		t.Fatalf("expected final request-review within shared budget (2+1<=3) to succeed: %v", err)
	}
	var finalRev domain.RequestReview
	_ = json.Unmarshal(revRes.Body, &finalRev)
	if finalRev.Round != 1 {
		t.Fatalf("expected contiguous final review Round=1 despite 2 prior candidate_review rounds, got %d", finalRev.Round)
	}

	// Separately verify candidate_check=passed never bypasses validateCloseAcceptanceChecks even when review_required=false.
	projNoRev := mustCreateProject(t, s, "tech-ops-acc-only")
	reqAcc, cardAcc := setupSubmittedCardForTechOpTest(t, s, projNoRev, candRev)
	chkOnly := mustCreateTechOpV44(t, s, reqAcc.ID, cardAcc.ID, cardAcc.Version, candRev, domain.TechOpKindCandidateCheck, policy)
	claimedChkOnly := mustClaimTechOpV44(t, s, projNoRev.ID, chkOnly.ID, 2)
	if _, err := s.FinishTechOp(ctx, chkOnly.ID, claimedChkOnly.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, Summary: "candidate check passed", Policy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	accOnlyRes, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqAcc.ID, CardID: cardAcc.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardAcc.Version, Reason: "accepted",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(accOnlyRes.Body, &cardAcc)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqAcc.ID}, uuid.NewV4().String(), RequestInput{
		Revision: candRev, Verification: "tried acceptance bypass", Summary: "should fail", CardVersions: []string{cardAcc.ID + "@4"},
	}); err == nil || !strings.Contains(err.Error(), "acceptance") {
		t.Fatalf("close on review_required=false request with acceptance_criteria MUST fail specifically on acceptance checks even after candidate_check=passed, got %v", err)
	}
}

func TestDirectModeDeveloperRBACAndAskAllowed(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "direct-rbac")

	resDir, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "direct RBAC test", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var reqDir domain.Request
	_ = json.Unmarshal(resDir.Body, &reqDir)
	mustInsertReadyWorkspace(t, s, reqDir.ID, proj.RootPath, strings.Repeat("3", 40))

	card, started, err := s.StartDirectRequest(ctx, reqDir.ID)
	if err != nil || !started {
		t.Fatalf("StartDirectRequest: started=%v err=%v", started, err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "ask", Actor: card.ID, RequestID: reqDir.ID}, uuid.NewV4().String(), RequestInput{
		Question: "Choose format?", Scope: "output", Options: []string{"json", "text"}, Recommendation: "json",
	}); err != nil {
		t.Fatalf("direct developer ask must be allowed, got: %v", err)
	}
	if wBlocked, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{}); err != nil || wBlocked != nil {
		t.Fatalf("expected direct developer paused while owner decision is open, got %+v err=%v", wBlocked, err)
	}

	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: reqDir.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	subCardRes, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: reqDir.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: strings.Repeat("4", 40)})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(subCardRes.Body, &card)
	assertDirectForbiddenActions(t, s, proj.ID, proj.RootPath, reqDir.ID, card)
}

func assertDirectForbiddenActions(t *testing.T, s *Store, projID, projRoot, reqDirID string, card domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	for _, tc := range []struct {
		action, cardID string
		in             RequestInput
	}{
		{"add-card", "", RequestInput{Title: "extra"}},
		{"close", "", RequestInput{Revision: strings.Repeat("4", 40), Verification: "v", Summary: "s"}},
		{"request-review", "", RequestInput{Revision: strings.Repeat("4", 40), Verification: "v"}},
		{"run-checks", "", RequestInput{Revision: strings.Repeat("4", 40)}},
		{"move", card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "self-accept"}},
	} {
		_, err := s.MutateRequest(ctx, RequestTarget{Action: tc.action, Actor: card.ID, RequestID: reqDirID, CardID: tc.cardID}, uuid.NewV4().String(), tc.in)
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "forbidden" {
			t.Fatalf("direct developer %s must be forbidden, got %v", tc.action, err)
		}
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqDirID}, uuid.NewV4().String(), RequestInput{Title: "second card"}); err == nil {
		t.Fatal("external coordinator add-card on direct request must be denied")
	}
	if _, err := s.ReadRequest(ctx, RequestTarget{Action: "credential", Actor: domain.RequestOwner, RequestID: reqDirID}, RequestQuery{Participant: domain.Coordinator}); err == nil {
		t.Fatal("credential for coordinator on direct request must be rejected")
	}

	resCoord, _ := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projID, Goal: "coord RBAC test", ExecutionMode: domain.ExecutionModeCoordinator,
	})
	var reqCoord domain.Request
	_ = json.Unmarshal(resCoord.Body, &reqCoord)
	mustInsertReadyWorkspace(t, s, reqCoord.ID, projRoot, strings.Repeat("3", 40))
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqCoord.ID}, uuid.NewV4().String(), RequestInput{})
	cRes, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqCoord.ID}, uuid.NewV4().String(), RequestInput{Title: "coord-card"})
	var cCard domain.RequestCard
	_ = json.Unmarshal(cRes.Body, &cCard)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "ask", Actor: cCard.ID, RequestID: reqCoord.ID}, uuid.NewV4().String(), RequestInput{
		Question: "nope?", Scope: "s", Options: []string{"a", "b"}, Recommendation: "a",
	}); err == nil {
		t.Fatal("coordinator-mode developer must remain denied on ask")
	}
	var coordCount int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, reqDirID).Scan(&coordCount); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if coordCount != 0 {
		t.Fatalf("direct request must never create coordinator assignment, found %d", coordCount)
	}
}

func TestTechOpRetryBlockOwnershipAnd1CReverseRace(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "retry-block-and-1c-race")

	resCreate, _ := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{ProjectID: proj.ID, Goal: "verify fences", ProtocolVersion: domain.RequestProtocolReviewFlow})
	var req domain.Request
	_ = json.Unmarshal(resCreate.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{})
	resA, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "card A"})
	resB, _ := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "card B"})
	var cardA, cardB domain.RequestCard
	_ = json.Unmarshal(resA.Body, &cardA)
	_ = json.Unmarshal(resB.Body, &cardB)

	revA := strings.Repeat("a", 40)
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: cardA.ID, RequestID: req.ID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: cardA.ID, RequestID: req.ID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: 2, Revision: revA})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: cardB.ID, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})

	_, _ = s.db.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,phase,claim) VALUES(?,?,1,'running',?)
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='running', claim=excluded.claim`, req.ID, cardB.ID, uuid.NewV4().String())
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: cardA.ID, ExpectedVersion: 3, Revision: revA, Kind: domain.TechOpKindCandidateCheck,
	}, TechOpPolicy{}); err == nil {
		t.Fatal("expected tech op creation to fail closed while sibling developer card B is running")
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', claim='' WHERE request_id=? AND participant=?`, req.ID, cardB.ID)
	op1 := mustCreateTechOpV44(t, s, req.ID, cardA.ID, 3, revA, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	assertKanbanPerCardTechOpIsolation(t, s, proj.ID, cardA.ID, cardB.ID)

	claimB := uuid.NewV4().String()
	_, _ = s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running', claim=? WHERE request_id=? AND participant=?`, claimB, req.ID, cardB.ID)
	if _, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{Action: "submit-candidate", Actor: cardB.ID, RequestID: req.ID, CardID: cardB.ID, Claim: claimB}, uuid.NewV4().String(), 2, "must fail"); err == nil {
		t.Fatal("expected submit-candidate on card B to be fenced while tech op on card A is active")
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', claim='' WHERE request_id=? AND participant=?`, req.ID, cardB.ID)

	claimed1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 2)
	if _, err := s.FinishTechOp(ctx, op1.ID, claimed1.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusUnavailable, Summary: "check binary missing", ErrorCode: "check_unavailable",
	}); err != nil {
		t.Fatal(err)
	}
	assertStaleRetryPreservesNewerBlock(t, s, proj.ID, req.ID, op1.ID)
}

func assertKanbanPerCardTechOpIsolation(t *testing.T, s *Store, projID, cardAID, cardBID string) {
	t.Helper()
	kb, err := s.KanbanTasks(t.Context(), KanbanTasksQuery{ProjectID: projID})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range kb.Tasks {
		if item.CardID != nil && *item.CardID == cardAID && item.ActiveTechOp == nil {
			t.Fatal("expected card A to have ActiveTechOp on Kanban")
		}
		if item.CardID != nil && *item.CardID == cardBID && item.ActiveTechOp != nil {
			t.Fatalf("sibling card B must NOT inherit card A's ActiveTechOp: %+v", item.ActiveTechOp)
		}
	}
}

func assertStaleRetryPreservesNewerBlock(t *testing.T, s *Store, projID, reqID, opID string) {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID: uuid.NewV4().String(), Kind: domain.RequestEventWorkBlocked, RequestID: reqID, ProjectID: projID,
		OccurredAt: "2026-12-28T16:00:00Z", BlockSource: domain.RequestBlockSourceACP, Participant: domain.Coordinator,
	}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), opID, TechOpPolicy{}); err == nil {
		t.Fatal("retry of stale tech op MUST fail closed when a newer unrelated ACP block owns coordinator")
	}
	var coordPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, reqID).Scan(&coordPhase); err != nil || coordPhase != "blocked" {
		t.Fatalf("stale tech-op retry must preserve newer coordinator ACP block, got phase=%q err=%v", coordPhase, err)
	}
}

func TestDirectModeUTF8TruncationAndFollowUpInheritance(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "direct-utf8-followup")

	longGoal := strings.Repeat("a", 1023) + "я" + strings.Repeat("b", 8000)
	resCreate, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: longGoal, ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resCreate.Body, &req)
	rev1 := strings.Repeat("5", 40)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))

	card, started, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil || !started {
		t.Fatalf("StartDirectRequest on 1023+я goal failed: started=%v err=%v", started, err)
	}
	if len(card.Title) > 1024 || card.Title != strings.Repeat("a", 1023) {
		t.Fatalf("expected UTF-8-safe title truncation to 1023 bytes, got len=%d", len(card.Title))
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	if closed, err := s.DirectCloseRequest(ctx, req.ID, rev1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version + 3, Revision: rev1}}, "", "", nil, nil); err != nil || !closed {
		t.Fatalf("DirectCloseRequest on 9000-byte goal failed: closed=%v err=%v", closed, err)
	}

	fuRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Goal: "follow-up direct work"}, &RequestCommitGuard{
		VerifiedFollowUpParent: &VerifiedFollowUpParent{
			ParentRequestID: req.ID, ProjectID: proj.ID, ResultRevision: rev1, BaseRevision: strings.Repeat("1", 40),
			RepoCommonDir: filepath.Join(proj.RootPath, ".git"), ProjectRoot: proj.RootPath,
		},
	})
	if err != nil {
		t.Fatalf("direct follow-up failed: %v", err)
	}
	var fu domain.FollowUpCreateResult
	_ = json.Unmarshal(fuRes.Body, &fu)
	var colMode string
	if err := s.db.QueryRowContext(ctx, `SELECT execution_mode FROM work_requests WHERE id=?`, fu.Request.ID).Scan(&colMode); err != nil || !fu.Request.IsDirectMode() || colMode != domain.ExecutionModeDirect {
		t.Fatalf("follow-up child must inherit direct mode, got rec=%q col=%q err=%v", fu.Request.ExecutionMode, colMode, err)
	}
}

func TestDirectModeAcceptanceCheckHardBlockAndOwnerRecovery(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "direct-acc-hard-block")
	rev1 := strings.Repeat("7", 40)

	resCreate, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:     proj.ID,
		Goal:          "direct acceptance check recovery",
		ExecutionMode: domain.ExecutionModeDirect,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{{
			ID:      "integ_1",
			Kind:    domain.AcceptanceCheckKindIntegration,
			Source:  domain.AcceptanceCheckSourceTrustedVerifier,
			Profile: "ci",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resCreate.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	policy := &AcceptanceCheckPolicy{
		Profiles:       map[string]bool{"ci": true},
		ProfileDigests: map[string]string{"ci": strings.Repeat("c", 64)},
	}
	if _, queued, err := s.DirectStartAcceptanceChecks(ctx, req.ID, rev1, policy, nil); err != nil || !queued {
		t.Fatalf("DirectStartAcceptanceChecks: queued=%v err=%v", queued, err)
	}
	claimed, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || claimed == nil || claimed.AcceptanceCheck == nil {
		t.Fatalf("claim acceptance check: got %+v err=%v", claimed, err)
	}
	if _, err := s.FinishAcceptanceCheck(ctx, claimed.AcceptanceCheck, AcceptanceCheckFinish{
		State:   domain.AcceptanceCheckUnavailable,
		Summary: "missing test runner",
	}); err != nil {
		t.Fatal(err)
	}
	var coordCount int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, req.ID).Scan(&coordCount); err != nil || coordCount != 0 {
		t.Fatalf("direct-mode hard-block must never create coordinator assignment, count=%d err=%v", coordCount, err)
	}
	var cardPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&cardPhase); err != nil || cardPhase != "blocked" {
		t.Fatalf("expected direct card phase=blocked, got %q err=%v", cardPhase, err)
	}
	var evParticipant string
	if err := s.db.QueryRowContext(ctx, `SELECT coalesce(json_extract(record,'$.participant'),'') FROM request_events WHERE request_id=? AND kind='work_blocked' ORDER BY seq DESC LIMIT 1`, req.ID).Scan(&evParticipant); err != nil || evParticipant != card.ID {
		t.Fatalf("expected work_blocked participant=%s, got %q err=%v", card.ID, evParticipant, err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: rev1,
	}, &RequestCommitGuard{AcceptancePolicy: policy}); err != nil {
		t.Fatalf("owner run-checks retry on hard-blocked direct request failed: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&cardPhase); err != nil || cardPhase != "idle" {
		t.Fatalf("owner run-checks retry must unblock direct card, got phase=%q err=%v", cardPhase, err)
	}

	assertDirectWaiverAndRBAC(t, s, proj.ID, req.ID, card, rev1, policy)
}

func assertDirectWaiverAndRBAC(t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, rev1 string, policy *AcceptanceCheckPolicy) {
	t.Helper()
	ctx := t.Context()
	claimed2, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || claimed2 == nil || claimed2.AcceptanceCheck == nil {
		t.Fatalf("claim 2nd acceptance check: got %+v err=%v", claimed2, err)
	}
	if _, err := s.FinishAcceptanceCheck(ctx, claimed2.AcceptanceCheck, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "missing test runner again",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "integ_1"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: rev1, Scope: "staging", Reason: "verified manually on staging",
	}); err != nil {
		t.Fatalf("owner waive-check on direct request failed: %v", err)
	}
	var cardPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, reqID, card.ID).Scan(&cardPhase); err != nil || cardPhase != "idle" {
		t.Fatalf("owner waive-check must unblock direct card, got phase=%q err=%v", cardPhase, err)
	}
	if _, err := s.ReadRequest(ctx, RequestTarget{Action: "reviews", Actor: card.ID, RequestID: reqID}, RequestQuery{}); err == nil {
		t.Fatal("direct developer MUST NOT read raw review list over HTTP")
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: card.ID, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "hello coord",
	}); err == nil {
		t.Fatal("direct developer MUST NOT send messages to coordinator")
	}
	if closed, err := s.DirectCloseRequest(ctx, reqID, rev1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version + 3, Revision: rev1}}, "", "direct mode verified: acceptance_checks waived by owner", policy, nil); err != nil || !closed {
		t.Fatalf("direct close after owner waiver failed: closed=%v err=%v", closed, err)
	}
}

func TestDirectOwnerReviewRetryAndUnservicedTechOpReconcile(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProjectWithReviewMode(t, s, "direct-owner-retry", domain.ReviewModeRevmux)
	rev1 := strings.Repeat("8", 40)

	resCreate, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "direct owner review retry", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resCreate.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	verifiedCards := []domain.VerifiedCard{{CardID: card.ID, Version: card.Version + 3, Revision: rev1}}
	rv1, ok, err := s.DirectStartFinalReview(ctx, req.ID, rev1, verifiedCards, ReviewPolicy{MaxRounds: 3, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final"}, nil)
	if err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	claimedRV, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{ReviewMaxRounds: 3})
	if err != nil || claimedRV == nil || claimedRV.Review == nil {
		t.Fatalf("claim review: %+v err=%v", claimedRV, err)
	}
	if err := s.RecoverReviews(ctx); err != nil {
		t.Fatal(err)
	}
	assertDirectOwnerReviewRetryAndUnserviced(t, s, req.ID, card.ID, rv1.ID, rev1)
}

func assertDirectOwnerReviewRetryFlow583(t *testing.T, s *Store, reqID, cardID, rv1ID, rev1 string) {
	t.Helper()
	ctx := t.Context()
	revPolicy := &ReviewPolicy{MaxRounds: 3, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final"}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: rev1, Verification: "owner retry", CardVersions: []string{cardID + "@4"},
	}, &RequestCommitGuard{ReviewPolicy: revPolicy}); err == nil {
		t.Fatal("direct owner request-review without retry_of must fail closed")
	}
	var projID string
	if err := s.db.QueryRowContext(ctx, `SELECT project_id FROM work_requests WHERE id=?`, reqID).Scan(&projID); err != nil {
		t.Fatal(err)
	}
	if !flowHasBlockedWaitReason(t, s, projID, nil, nil, time.Now().UTC().Add(time.Minute)) {
		t.Fatal("expected Flow 'blocked' before direct-mode owner review retry")
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "request-review", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: rev1, Verification: "owner retry after restart", CardVersions: []string{cardID + "@4"}, RetryOf: rv1ID,
	}, &RequestCommitGuard{ReviewPolicy: revPolicy}); err != nil {
		t.Fatalf("direct owner request-review with retry_of failed: %v", err)
	}
	var cardPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, reqID, cardID).Scan(&cardPhase); err != nil || cardPhase != "idle" {
		t.Fatalf("direct owner review retry must release card block, got phase=%q err=%v", cardPhase, err)
	}
	assertBlockResolutionCountV45(t, s, reqID, 1)
	if flowHasBlockedWaitReason(t, s, projID, nil, nil, time.Now().UTC().Add(2*time.Minute)) {
		t.Fatal("#583 regression: Flow must not stay 'blocked' after direct-mode owner review retry")
	}
}

func assertDirectOwnerReviewRetryAndUnserviced(t *testing.T, s *Store, reqID, cardID, rv1ID, rev1 string) {
	t.Helper()
	ctx := t.Context()
	assertDirectOwnerReviewRetryFlow583(t, s, reqID, cardID, rv1ID, rev1)
	proj2 := mustCreateProject(t, s, "unserviced-tech-op")
	req2, card2 := setupSubmittedCardForTechOpTest(t, s, proj2, rev1)
	op := mustCreateTechOpV44(t, s, req2.ID, card2.ID, card2.Version, rev1, domain.TechOpKindCandidateReview, TechOpPolicy{MaxReviewRounds: 2})
	if err := s.ReconcileUnservicedTechOps(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	ops, err := s.ListRequestTechOps(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req2.ID})
	if err != nil || len(ops) != 1 || ops[0].ID != op.ID || ops[0].Status != domain.TechOpStatusUnavailable || ops[0].BudgetConsumed {
		t.Fatalf("expected unserviced queued tech op reconciled to unavailable (budget_consumed=false), got %+v err=%v", ops, err)
	}
	// switch-executor MUST NOT unblock a participant blocked by a technical operation (#472).
	verAlt := strings.Repeat("d", 64)
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req2.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Role:                 domain.ExecutorRoleCoordinator,
		Profile:              "coord-alt",
		Version:              verAlt,
		ExpectedBlockEventID: ops[0].BlockEventID,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "coord-alt", Version: verAlt}, nil
	}); err == nil {
		t.Fatal("switch-executor MUST NOT unblock a technical-operation block")
	}

	// Verify real persisted rework transition count ($.action/$.from/$.to) and NUL sanitization.
	reworkMsg := FormatReviewFindingsForRework(domain.RequestReview{
		Round: 1, GatingCount: 1,
		Findings: []domain.RequestReviewFinding{{Severity: "major", File: "a\x00.go", Line: 7, Title: "bad\x00nul", Body: "fix\x00it"}},
	})
	if strings.ContainsRune(reworkMsg, 0) {
		t.Fatalf("FormatReviewFindingsForRework must strip NUL bytes, got %q", reworkMsg)
	}
	proj3 := mustCreateProject(t, s, "direct-rework-count")
	r3Res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj3.ID, Goal: "rework counter check", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var r3 domain.Request
	_ = json.Unmarshal(r3Res.Body, &r3)
	mustInsertReadyWorkspace(t, s, r3.ID, proj3.RootPath, strings.Repeat("1", 40))
	c3, _, err := s.StartDirectRequest(ctx, r3.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: c3.ID, RequestID: r3.ID, CardID: c3.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: c3.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: c3.ID, RequestID: r3.ID, CardID: c3.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: c3.Version + 1, Revision: rev1})
	if ok, err := s.DirectReworkCard(ctx, r3.ID, c3.ID, c3.Version+2, reworkMsg); err != nil || !ok {
		t.Fatalf("DirectReworkCard failed: ok=%v err=%v", ok, err)
	}
	states, err := s.ListDirectRequests(ctx, proj3.ID)
	if err != nil || len(states) != 1 || states[0].ReworkCount != 1 {
		t.Fatalf("expected durable ReworkCount=1 after persisted DirectReworkCard, got %+v err=%v", states, err)
	}
}

func TestDirectPreRunAcceptanceUnavailableWaiverAndStaleBlockNoOp(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("9", 40)
	proj4 := mustCreateProject(t, s, "direct-prerun-unavail")
	r4Res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj4.ID, Goal: "prerun unavail", ExecutionMode: domain.ExecutionModeDirect,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{{
			ID: "missing_1", Kind: domain.AcceptanceCheckKindIntegration,
			Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "missing_prof",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var r4 domain.Request
	_ = json.Unmarshal(r4Res.Body, &r4)
	mustInsertReadyWorkspace(t, s, r4.ID, proj4.RootPath, strings.Repeat("1", 40))
	c4, _, err := s.StartDirectRequest(ctx, r4.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: c4.ID, RequestID: r4.ID, CardID: c4.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: c4.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: c4.ID, RequestID: r4.ID, CardID: c4.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: c4.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, r4.ID, c4.ID, c4.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard r4: ok=%v err=%v", ok, err)
	}
	if rec, err := s.DirectRecordPreRunAcceptanceUnavailable(ctx, r4.ID, c4.ID, c4.Version+3, rev1, "missing_prof", "profile missing"); err != nil || !rec {
		t.Fatalf("DirectRecordPreRunAcceptanceUnavailable: rec=%v err=%v", rec, err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: r4.ID, CheckID: "missing_1"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: rev1, Scope: "pilot", Reason: "waived missing profile",
	}); err != nil {
		t.Fatalf("waive-check after pre-run unavailable failed: %v", err)
	}
	// Stale escalation after waiver MUST be a no-op (card remains idle).
	if err := s.DirectBlockRequest(ctx, r4.ID, c4.ID, c4.Version+3, rev1, domain.RequestBlockSourceAcceptanceCheck, "stale block"); err != nil {
		t.Fatal(err)
	}
	var c4Phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, r4.ID, c4.ID).Scan(&c4Phase); err != nil || c4Phase != "idle" {
		t.Fatalf("expected direct card idle after waiver + stale block no-op, got phase=%q err=%v", c4Phase, err)
	}
	// Stale DirectReworkCardForGate after waiver MUST also be a no-op!
	if reworked, err := s.DirectReworkCardForGate(ctx, r4.ID, c4.ID, c4.Version+3, rev1, domain.RequestBlockSourceAcceptanceCheck, "stale rework"); err != nil || reworked {
		t.Fatalf("expected stale acceptance rework after waiver to be no-op, reworked=%v err=%v", reworked, err)
	}
}

func TestDirectMixedAcceptanceMissingProfileWaivedAllowsRemainingCheck(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("a", 40)
	proj := mustCreateProject(t, s, "direct-mixed-acc")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "mixed acceptance", ExecutionMode: domain.ExecutionModeDirect,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{
			{ID: "check_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "missing_a"},
			{ID: "check_b", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "valid_b"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	// 1. Pre-run unavailable for missing_a blocks card; waiving check_a releases card even while check_b is still missing!
	if rec, err := s.DirectRecordPreRunAcceptanceUnavailable(ctx, req.ID, card.ID, card.Version+3, rev1, "missing_a", "missing_a absent"); err != nil || !rec {
		t.Fatalf("DirectRecordPreRunAcceptanceUnavailable: rec=%v err=%v", rec, err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: req.ID, CheckID: "check_a"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: rev1, Scope: "pilot", Reason: "waived missing_a",
	}); err != nil {
		t.Fatalf("waive check_a failed: %v", err)
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&phase); err != nil || phase != "idle" {
		t.Fatalf("waiving check_a must release direct card block so check_b can run, got phase=%q err=%v", phase, err)
	}
	// 2. Repeated DirectRecordPreRunAcceptanceUnavailable for waived missing_a must be a no-op (no infinite loop!).
	if rec, err := s.DirectRecordPreRunAcceptanceUnavailable(ctx, req.ID, card.ID, card.Version+3, rev1, "missing_a", "missing_a absent"); err != nil || rec {
		t.Fatalf("DirectRecordPreRunAcceptanceUnavailable for already-waived missing_a must be no-op, rec=%v err=%v", rec, err)
	}
	// 3. DirectStartAcceptanceChecks with only valid_b configured queues ONLY check_b cleanly!
	policy := &AcceptanceCheckPolicy{Profiles: map[string]bool{"valid_b": true}, ProfileDigests: map[string]string{"valid_b": strings.Repeat("b", 64)}}
	runs, started, err := s.DirectStartAcceptanceChecks(ctx, req.ID, rev1, policy, nil)
	if err != nil || !started || len(runs) != 1 || runs[0].CheckID != "check_b" {
		t.Fatalf("expected DirectStartAcceptanceChecks to queue only check_b, started=%v runs=%+v err=%v", started, runs, err)
	}
	assertDirectAcceptanceHardBlockAndEmptyRunChecksFailClosed(t, s, proj.ID, req.ID, card, rev1)
}

func assertDirectAcceptanceHardBlockAndEmptyRunChecksFailClosed(t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, rev1 string) {
	t.Helper()
	ctx := t.Context()
	// 4. Hard-block check_b as unavailable (G2): stale DirectReworkCardForGate from G1 MUST be a no-op (#497).
	claimedB, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || claimedB == nil || claimedB.AcceptanceCheck == nil {
		t.Fatalf("claim check_b: %+v err=%v", claimedB, err)
	}
	if _, err := s.FinishAcceptanceCheck(ctx, claimedB.AcceptanceCheck, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "G2 runner down",
	}); err != nil {
		t.Fatal(err)
	}
	if reworked, err := s.DirectReworkCardForGate(ctx, reqID, card.ID, card.Version+3, rev1, domain.RequestBlockSourceAcceptanceCheck, "stale G1 rework"); err != nil || reworked {
		t.Fatalf("stale acceptance rework over hardBlock G2 must be no-op, reworked=%v err=%v", reworked, err)
	}
	// 5. After waiving check_b as well, run-checks with no remaining runnable specs must fail closed (never empty 200 receipt).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "check_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: rev1, Scope: "pilot", Reason: "waived check_b",
	}); err != nil {
		t.Fatal(err)
	}
	emptyPolicy := &AcceptanceCheckPolicy{Profiles: map[string]bool{}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: rev1,
	}, &RequestCommitGuard{AcceptancePolicy: emptyPolicy}); err == nil {
		t.Fatal("run-checks with all checks waived and no runnable profile MUST reject instead of persisting an empty receipt")
	}
}

func TestDirectAcceptedCardUnresolvedTechOpGuardAndSetupBackoff(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("c", 40)
	proj := mustCreateProject(t, s, "direct-accepted-techop")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "direct accepted unresolved review", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Verify HasSetupRetryBackoff tracks future setup_retry_after_ms on idle developer assignment.
	futureMS := s.acpNow().Add(time.Minute).UnixMilli()
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET setup_retry_after_ms=? WHERE request_id=? AND participant=?`, futureMS, req.ID, card.ID); err != nil {
		t.Fatal(err)
	}
	states, err := s.ListDirectRequests(ctx, proj.ID)
	if err != nil || len(states) != 1 || !states[0].HasSetupRetryBackoff {
		t.Fatalf("expected HasSetupRetryBackoff=true for future deadline, got %+v err=%v", states, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET setup_retry_after_ms=NULL WHERE request_id=? AND participant=?`, req.ID, card.ID); err != nil {
		t.Fatal(err)
	}
	// Advance card to accepted v4 and run a candidate_review that exhausts budget (1/1) with gating failure.
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	acceptedVer := card.Version + 3
	policy := TechOpPolicy{MaxReviewRounds: 1, MaxAutoReworkAttempts: 3}
	op := mustCreateTechOpV44(t, s, req.ID, card.ID, acceptedVer, rev1, domain.TechOpKindCandidateReview, policy)
	claimed := mustClaimTechOpV44(t, s, proj.ID, op.ID, 1)
	if err := s.MarkTechOpBudgetConsumed(ctx, op.ID, claimed.Op.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishTechOp(ctx, op.ID, claimed.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusFailed, BudgetConsumed: true, Summary: "gating defect on accepted card", Policy: policy,
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate owner directed reply clearing block without changing card version/revision.
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', directed=0 WHERE request_id=? AND participant=?`, req.ID, card.ID); err != nil {
		t.Fatal(err)
	}
	vc := []domain.VerifiedCard{{CardID: card.ID, Version: acceptedVer, Revision: rev1}}
	if closed, err := s.DirectCloseRequest(ctx, req.ID, rev1, vc, "", "try close over failed candidate_review", nil, nil); err != nil || closed {
		t.Fatalf("DirectCloseRequest MUST fail closed with unresolved candidate_review on accepted card, closed=%v err=%v", closed, err)
	}
	if restored, err := s.DirectRestoreTechOpBlock(ctx, req.ID, op.ID, acceptedVer, rev1); err != nil || !restored {
		t.Fatalf("DirectRestoreTechOpBlock on accepted card must restore block, restored=%v err=%v", restored, err)
	}
}

func TestDirectRestoreTechOpBlockNoOpsAfterNewerPassedRun(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("e", 40)
	proj := mustCreateProject(t, s, "direct-restore-newer-run")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "newer run supersedes stale restore", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatal(err)
	}
	ver := card.Version + 3
	op1 := mustCreateTechOpV44(t, s, req.ID, card.ID, ver, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	c1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 1)
	if _, err := s.FinishTechOp(ctx, op1.ID, c1.Op.Claim, TechOpFinish{Status: domain.TechOpStatusUnavailable, Summary: "temporary failure"}); err != nil {
		t.Fatal(err)
	}
	// Owner unblocks via message & developer replies, then a fresh run (not retry) passes.
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='idle', directed=0 WHERE request_id=? AND participant=?`, req.ID, card.ID); err != nil {
		t.Fatal(err)
	}
	op2 := mustCreateTechOpV44(t, s, req.ID, card.ID, ver, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	c2 := mustClaimTechOpV44(t, s, proj.ID, op2.ID, 1)
	if _, err := s.FinishTechOp(ctx, op2.ID, c2.Op.Claim, TechOpFinish{Status: domain.TechOpStatusPassed, Summary: "passed"}); err != nil {
		t.Fatal(err)
	}
	if restored, err := s.DirectRestoreTechOpBlock(ctx, req.ID, op1.ID, ver, rev1); err != nil || restored {
		t.Fatalf("stale DirectRestoreTechOpBlock(op1) MUST no-op after newer op2 passed, restored=%v err=%v", restored, err)
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&phase); err != nil || phase != "idle" {
		t.Fatalf("card must remain unblocked (idle), got phase=%q err=%v", phase, err)
	}
}

func TestDirectGuardedAcceptanceReworkRejectsStaleGroupAndOverLimit(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("d", 40)
	proj := mustCreateProject(t, s, "direct-guarded-rework")
	res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "guarded rework", ExecutionMode: domain.ExecutionModeDirect,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{
			{ID: "check_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "prof_a"},
			{ID: "check_b", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "prof_b"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	mustInsertReadyWorkspace(t, s, req.ID, proj.RootPath, strings.Repeat("1", 40))
	card, _, err := s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: card.Version})
	_, _ = s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: rev1})
	if ok, err := s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, rev1, nil); err != nil || !ok {
		t.Fatal(err)
	}
	policy := &AcceptanceCheckPolicy{
		Profiles:       map[string]bool{"prof_a": true, "prof_b": true},
		ProfileDigests: map[string]string{"prof_a": strings.Repeat("a", 64), "prof_b": strings.Repeat("b", 64)},
	}
	// Group G1: check_a fails, check_b passes.
	g1Runs, _, err := s.DirectStartAcceptanceChecks(ctx, req.ID, rev1, policy, nil)
	if err != nil || len(g1Runs) != 2 {
		t.Fatalf("start G1: %+v err=%v", g1Runs, err)
	}
	runG1A := finishAcceptancePair(t, s, proj.ID, "check_a", domain.AcceptanceCheckFailed, domain.AcceptanceCheckPassed)
	// Owner reruns checks -> Group G2: check_a passes, check_b fails.
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: rev1,
	}, &RequestCommitGuard{AcceptancePolicy: policy}); err != nil {
		t.Fatalf("owner rerun G2: %v", err)
	}
	runG2B := finishAcceptancePair(t, s, proj.ID, "check_b", domain.AcceptanceCheckFailed, domain.AcceptanceCheckPassed)
	// Stale rework carrying G1 failed run ID MUST be a no-op against G2.
	if reworked, err := s.DirectReworkCardForGateGuarded(ctx, req.ID, card.ID, card.Version+3, rev1, domain.RequestBlockSourceAcceptanceCheck, DirectGateReworkGuard{
		ExpectedAcceptanceRunIDs: []string{runG1A}, MaxAutoReworks: 5,
	}, "stale G1 check_a failed"); err != nil || reworked {
		t.Fatalf("expected stale G1 run ID rework to be no-op against G2, reworked=%v err=%v", reworked, err)
	}
	// Fresh G2 run ID but FailedAcceptanceAttempts(2) >= MaxAutoReworks(2) MUST also be a no-op inside write-tx.
	if reworked, err := s.DirectReworkCardForGateGuarded(ctx, req.ID, card.ID, card.Version+3, rev1, domain.RequestBlockSourceAcceptanceCheck, DirectGateReworkGuard{
		ExpectedAcceptanceRunIDs: []string{runG2B}, MaxAutoReworks: 2,
	}, "G2 check_b failed over cap"); err != nil || reworked {
		t.Fatalf("expected rework over MaxAutoReworks cap to be no-op inside tx, reworked=%v err=%v", reworked, err)
	}
}

func finishAcceptancePair(t *testing.T, s *Store, projID, targetCheck string, targetState, otherState domain.AcceptanceCheckRunState) string {
	t.Helper()
	ctx := t.Context()
	var targetRunID string
	for range 2 {
		c, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || c == nil || c.AcceptanceCheck == nil {
			t.Fatalf("claim acceptance check: %+v err=%v", c, err)
		}
		st := otherState
		if c.AcceptanceCheck.Run.CheckID == targetCheck {
			st = targetState
			targetRunID = c.AcceptanceCheck.Run.ID
		}
		if _, err := s.FinishAcceptanceCheck(ctx, c.AcceptanceCheck, AcceptanceCheckFinish{State: st, Summary: string(st)}); err != nil {
			t.Fatal(err)
		}
	}
	return targetRunID
}
