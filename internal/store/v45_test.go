package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedV44FixtureForV45Test(t *testing.T, dbPath string) (orderedIDs []string, wantClosed map[string]string) {
	t.Helper()
	ctx := t.Context()
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("fresh DB user_version=%d want %d err=%v", ver, schemaVersion, err)
	}
	pActive := mustCreateProject(t, s, "v45-active")
	pArchived := mustCreateProject(t, s, "v45-archived")
	rev := strings.Repeat("a", 40)

	rDone := domain.Request{
		ID: uuid.NewV4().String(), ProjectID: pActive.ID, Goal: "done with offset",
		State: "done", Coordinator: domain.Coordinator, CreatedAt: "2026-12-01T10:00:00Z",
		Result: &domain.RequestResult{Revision: rev, Verification: "ok", Summary: "done", Author: domain.Coordinator, CreatedAt: "2026-12-10T15:30:05.5+03:00"},
	}
	rExt := domain.Request{
		ID: uuid.NewV4().String(), ProjectID: pArchived.ID, Goal: "archived closed external",
		State: domain.RequestClosedExternal, Coordinator: domain.Coordinator, CreatedAt: "2026-12-02T10:00:00Z",
		ExternalClosure: &domain.ExternalRequestClosure{Reason: "ext", ClosedAt: "2026-12-11T08:09:10.123456Z", Revision: rev, BlockEventID: uuid.NewV4().String()},
	}
	rExt.ExternalClosure.RequestID = rExt.ID
	rRej := domain.Request{
		ID: uuid.NewV4().String(), ProjectID: pActive.ID, Goal: "plan rejected",
		State: domain.RequestPlanRejected, Coordinator: domain.Coordinator, CreatedAt: "2026-12-03T10:00:00Z",
		PlanApproval: &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalRejected, RejectedAt: "2026-12-12T00:00:01Z"},
	}
	rBadTS := domain.Request{
		ID: uuid.NewV4().String(), ProjectID: pActive.ID, Goal: "done with invalid timestamp",
		State: "done", Coordinator: domain.Coordinator, CreatedAt: "2026-12-04T10:00:00Z",
		Result: &domain.RequestResult{Revision: rev, Verification: "ok", Summary: "done", Author: domain.Coordinator, CreatedAt: "not-a-timestamp"},
	}
	for _, r := range []domain.Request{rDone, rExt, rRej, rBadTS} {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO work_requests(id,project_id,record,execution_mode) VALUES(?,?,?,'coordinator')`, r.ID, r.ProjectID, string(raw)); err != nil {
			t.Fatalf("insert fixture request %s: %v", r.Goal, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET archived=1 WHERE id=?`, pArchived.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE request_numbers;
DROP TABLE request_block_resolutions;
ALTER TABLE work_requests DROP COLUMN closed_at;
DELETE FROM sqlite_sequence WHERE name='request_numbers';
PRAGMA user_version=44;`); err != nil {
		t.Fatalf("prepare v44 fixture: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return []string{rDone.ID, rExt.ID, rRej.ID, rBadTS.ID}, map[string]string{
		rDone.ID:  "2026-12-10T12:30:05.500000000Z",
		rExt.ID:   "2026-12-11T08:09:10.123456000Z",
		rRej.ID:   "2026-12-12T00:00:01.000000000Z",
		rBadTS.ID: "",
	}
}

func assertV45BackfilledRows(t *testing.T, s *Store, orderedIDs []string, wantClosed map[string]string) {
	t.Helper()
	ctx := t.Context()
	for idx, id := range orderedIDs {
		var shortID int64
		var closedAt, recRaw string
		if err := s.db.QueryRowContext(ctx, `SELECT rn.short_id, r.closed_at, r.record
 FROM work_requests r JOIN request_numbers rn ON rn.request_id=r.id WHERE r.id=?`, id).Scan(&shortID, &closedAt, &recRaw); err != nil {
			t.Fatalf("load migrated request %s: %v", id, err)
		}
		if shortID != int64(idx+1) {
			t.Fatalf("request %s short_id=%d want %d", id, shortID, idx+1)
		}
		if closedAt != wantClosed[id] {
			t.Fatalf("request %s closed_at=%q want %q", id, closedAt, wantClosed[id])
		}
		if strings.Contains(recRaw, `"short_id"`) {
			t.Fatalf("work_requests.record must not persist short_id: %s", recRaw)
		}
	}
}

func assertV45ReopenVacuumAndFutureRejection(t *testing.T, dbPath string, wantSeq int64) {
	t.Helper()
	ctx := t.Context()
	for i := 0; i < 2; i++ {
		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen %d: %v", i, err)
		}
		if i == 0 {
			if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
				t.Fatalf("VACUUM: %v", err)
			}
		}
		var seqAfter int64
		if err := s.db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='request_numbers'`).Scan(&seqAfter); err != nil {
			t.Fatal(err)
		}
		if seqAfter != wantSeq {
			t.Fatalf("reopen %d drifted sqlite_sequence from %d to %d", i, wantSeq, seqAfter)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(ctx, dbPath); err == nil {
		t.Fatalf("expected Open to reject future schema version %d", schemaVersion+1)
	}
}

func assertV45MigrationRollback(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	badPath := filepath.Join(t.TempDir(), "v45-rollback.sqlite")
	sb, err := Open(ctx, badPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sb.db.ExecContext(ctx, `
DROP TABLE request_numbers;
DROP TABLE request_block_resolutions;
ALTER TABLE work_requests DROP COLUMN closed_at;
CREATE TABLE request_numbers(bad_col TEXT);
PRAGMA user_version=44;`); err != nil {
		t.Fatal(err)
	}
	_ = sb.Close()
	if _, err := Open(ctx, badPath); err == nil {
		t.Fatal("expected migration failure on corrupted request_numbers table")
	}
	sbCheck, err := Open(ctx, filepath.Join(t.TempDir(), "probe.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sbCheck.Close() }()
	if _, err := sbCheck.db.ExecContext(ctx, `ATTACH DATABASE ? AS rolled`, badPath); err != nil {
		t.Fatal(err)
	}
	var rolledVer int
	if err := sbCheck.db.QueryRowContext(ctx, `PRAGMA rolled.user_version`).Scan(&rolledVer); err != nil || rolledVer != 44 {
		t.Fatalf("expected rolled-back user_version=44, got %d err=%v", rolledVer, err)
	}
	var hasClosedAtCol int
	if err := sbCheck.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('work_requests', 'rolled') WHERE name='closed_at'`).Scan(&hasClosedAtCol); err != nil || hasClosedAtCol != 0 {
		t.Fatalf("expected closed_at rolled back from work_requests, got count=%d err=%v", hasClosedAtCol, err)
	}
	var hasResTable int
	if err := sbCheck.db.QueryRowContext(ctx, `SELECT count(*) FROM rolled.sqlite_schema WHERE type='table' AND name='request_block_resolutions'`).Scan(&hasResTable); err != nil || hasResTable != 0 {
		t.Fatalf("expected request_block_resolutions rolled back, got count=%d err=%v", hasResTable, err)
	}
}

func TestV45MigrationBackfillReopenVacuumAndFailureRollback(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v45-migrate.sqlite")
	orderedIDs, wantClosed := seedV44FixtureForV45Test(t, dbPath)

	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v44->v45 failed: %v", err)
	}
	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded user_version=%d want %d err=%v", ver, schemaVersion, err)
	}
	fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check failed after v45 upgrade")
	}
	_ = fkRows.Close()

	assertV45BackfilledRows(t, s, orderedIDs, wantClosed)
	var seqBefore int64
	if err := s.db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='request_numbers'`).Scan(&seqBefore); err != nil || seqBefore != 4 {
		t.Fatalf("sqlite_sequence(request_numbers)=%d want 4 err=%v", seqBefore, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertV45ReopenVacuumAndFutureRejection(t, dbPath, seqBefore)
	assertV45MigrationRollback(t)
}

func runConcurrentCreatesV45(t *testing.T, s *Store, p1ID, p2ID string) []domain.Request {
	t.Helper()
	ctx := t.Context()
	const nConcurrent = 6
	var wg sync.WaitGroup
	ids := make([]domain.Request, nConcurrent)
	errs := make([]error, nConcurrent)
	for i := 0; i < nConcurrent; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			projID := p1ID
			if idx%2 == 1 {
				projID = p2ID
			}
			res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
				ProjectID: projID, Goal: "concurrent goal",
			})
			if err != nil {
				errs[idx] = err
				return
			}
			errs[idx] = json.Unmarshal(res.Body, &ids[idx])
		}(i)
	}
	wg.Wait()
	seen := map[int64]bool{}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent create %d: %v", i, err)
		}
		if ids[i].ShortID <= 0 || seen[ids[i].ShortID] {
			t.Fatalf("duplicate or non-positive short_id=%d", ids[i].ShortID)
		}
		seen[ids[i].ShortID] = true
	}
	return ids
}

func assertShortIDProjectionsV45(t *testing.T, s *Store, projID string, req domain.Request, asOf time.Time) {
	t.Helper()
	ctx := t.Context()
	lookup, err := s.LookupRequestByNumber(ctx, req.ShortID)
	if err != nil || lookup.RequestID != req.ID || lookup.ProjectID != projID || lookup.State != "todo" || lookup.ShortID != req.ShortID {
		t.Fatalf("LookupRequestByNumber(%d)=%+v err=%v", req.ShortID, lookup, err)
	}
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil || showVal.(domain.Request).ShortID != req.ShortID {
		t.Fatalf("show short_id mismatch: val=%+v err=%v", showVal, err)
	}
	listVal, err := s.ReadRequest(ctx, RequestTarget{Action: "list", Actor: domain.RequestOwner}, RequestQuery{ProjectID: projID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	foundList := false
	for _, raw := range listVal.(RequestPage).Items {
		var r domain.Request
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		if r.ID == req.ID && r.ShortID == req.ShortID {
			foundList = true
		}
	}
	if !foundList {
		t.Fatalf("request %s short_id=%d missing in list", req.ID, req.ShortID)
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, Limit: 50, AsOf: asOf})
	if err != nil || !slices.ContainsFunc(kb.Tasks, func(it KanbanTaskItem) bool { return it.RequestID == req.ID && it.RequestShortID == req.ShortID }) {
		t.Fatalf("request %s short_id=%d missing in kanban err=%v", req.ID, req.ShortID, err)
	}
	ov, err := s.Overview(ctx, OverviewQuery{AsOf: asOf})
	if err != nil || !slices.ContainsFunc(append(ov.OpenRequests, ov.QueuedRequests...), func(r OverviewOpenRequest) bool { return r.ID == req.ID && r.ShortID == req.ShortID }) {
		t.Fatalf("request %s short_id=%d missing in overview err=%v", req.ID, req.ShortID, err)
	}
}

func completeCloseAndFollowUpV45(t *testing.T, s *Store, proj domain.Project, req domain.Request, rev string, tClose time.Time) {
	t.Helper()
	ctx := t.Context()
	mustMutate := func(target RequestTarget, in RequestInput) Result {
		res, err := s.MutateRequest(ctx, target, uuid.NewV4().String(), in)
		if err != nil {
			t.Fatalf("mutate %s: %v", target.Action, err)
		}
		return res
	}
	mustMutate(RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{})
	cardRes := mustMutate(RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{Title: "c1"})
	var card domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &card)
	if card.ShortID != req.ShortID+1 {
		t.Fatalf("card short_id=%d want %d", card.ShortID, req.ShortID+1)
	}
	mustMutate(RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "development", ExpectedVersion: 1})
	mustMutate(RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	mustMutate(RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "review", ExpectedVersion: 3, ReviewAction: domain.CardReviewActionAccept, Reason: "lgtm"})

	s.acpClock = func() time.Time { return tClose }
	ws := RequestWorkspace{
		RequestID: req.ID, ProjectRoot: proj.RootPath, RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision: strings.Repeat("0", 40), Branch: "artel/request/" + req.ID,
		WorktreePath: filepath.Join(t.TempDir(), "wt"), State: RequestWorkspaceBinding,
	}
	if _, _, err := s.PinRequestWorkspace(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3", AdminGitDir: "/tmp/git/wt", AdminMarker: uuid.NewV4().String()}); err != nil {
		t.Fatal(err)
	}
	mustMutate(RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{Revision: rev, Verification: "ok", Summary: "done"})

	var closedAt, recRaw string
	if err := s.db.QueryRowContext(ctx, `SELECT closed_at, record FROM work_requests WHERE id=?`, req.ID).Scan(&closedAt, &recRaw); err != nil {
		t.Fatal(err)
	}
	if closedAt != tClose.UTC().Format(closedAtUTCFormat) {
		t.Fatalf("close closed_at=%q want %q", closedAt, tClose.UTC().Format(closedAtUTCFormat))
	}
	if strings.Contains(recRaw, `"short_id"`) {
		t.Fatalf("work_requests.record must never store short_id: %s", recRaw)
	}
	fuRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Goal: "follow up goal",
	}, &RequestCommitGuard{
		VerifiedFollowUpParent: &VerifiedFollowUpParent{
			ParentRequestID: req.ID, ProjectID: proj.ID, ProjectRoot: proj.RootPath, RepoCommonDir: ws.RepoCommonDir, ResultRevision: rev, BaseRevision: ws.BaseRevision,
		},
	})
	if err != nil {
		t.Fatalf("follow-up: %v", err)
	}
	var fu domain.FollowUpCreateResult
	if err := json.Unmarshal(fuRes.Body, &fu); err != nil || fu.Request.ShortID != card.ShortID+1 {
		t.Fatalf("follow-up short_id=%d want %d err=%v", fu.Request.ShortID, card.ShortID+1, err)
	}
}

func assertRejectAndExternalClosedAtV45(t *testing.T, s *Store, reqExt domain.Request, rev string, t0 time.Time) {
	t.Helper()
	ctx := t.Context()
	tRej := t0.Add(7 * time.Minute)
	s.acpClock = func() time.Time { return tRej }
	pRej := mustCreateProject(t, s, "v45-proj-rej")
	reqRej := mustCreatePlanApprovalRequest(t, s, pRej.ID, "reject me")
	mustClaimAndCompleteResearch(t, s, pRej.ID, rev, "plan v1")
	if _, err := s.DecideRequestPlan(ctx, reqRej.ID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionReject, Note: "nope",
	}); err != nil {
		t.Fatalf("reject plan: %v", err)
	}
	var rejClosedAt string
	if err := s.db.QueryRowContext(ctx, `SELECT closed_at FROM work_requests WHERE id=?`, reqRej.ID).Scan(&rejClosedAt); err != nil || rejClosedAt != tRej.UTC().Format(closedAtUTCFormat) {
		t.Fatalf("reject closed_at=%q want %q err=%v", rejClosedAt, tRej.UTC().Format(closedAtUTCFormat), err)
	}

	tExt := t0.Add(9 * time.Minute)
	s.acpClock = func() time.Time { return tExt }
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqExt.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	blkEv := uuid.NewV4().String()
	if err := insertACPBlockFixtureV071(t, s, reqExt.ID, reqExt.ProjectID, domain.Coordinator, blkEv, t0.Add(8*time.Minute)); err != nil {
		t.Fatal(err)
	}
	srcHuman := string(domain.ExternalAssistanceHuman)
	if _, err := s.RecordExternalCompletion(ctx, reqExt.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: rev, AssistanceSource: &srcHuman,
	}); err != nil {
		t.Fatalf("RecordExternalCompletion: %v", err)
	}
	if _, err := s.CloseExternalRequest(ctx, reqExt.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Revision: rev, Reason: "external merge", BlockEventID: blkEv,
	}); err != nil {
		t.Fatalf("CloseExternalRequest: %v", err)
	}
	var extClosedAt string
	if err := s.db.QueryRowContext(ctx, `SELECT closed_at FROM work_requests WHERE id=?`, reqExt.ID).Scan(&extClosedAt); err != nil || extClosedAt != tExt.UTC().Format(closedAtUTCFormat) {
		t.Fatalf("closed_external closed_at=%q want %q err=%v", extClosedAt, tExt.UTC().Format(closedAtUTCFormat), err)
	}
}

func TestV45ShortIDCreateFollowUpConcurrencyReplayAndTerminalClosedAt(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	p1 := mustCreateProject(t, s, "v45-proj-1")
	p2 := mustCreateProject(t, s, "v45-proj-2")
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 123456789, time.UTC)
	s.acpClock = func() time.Time { return t0 }

	ids := runConcurrentCreatesV45(t, s, p1.ID, p2.ID)

	createKey := uuid.NewV4().String()
	createIn := RequestInput{ProjectID: p1.ID, Goal: "replay create"}
	res1, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, createIn)
	if err != nil {
		t.Fatal(err)
	}
	var req1 domain.Request
	if err := json.Unmarshal(res1.Body, &req1); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PrepareRequestMutationWithPolicies(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, createIn, nil, nil)
	if err != nil || plan.Replay == nil || plan.NeedsWorkspaceOp {
		t.Fatalf("expected replay before Git, got plan=%+v err=%v", plan, err)
	}
	var req1Replay domain.Request
	if err := json.Unmarshal(plan.Replay.Body, &req1Replay); err != nil || req1Replay.ID != req1.ID || req1Replay.ShortID != req1.ShortID {
		t.Fatalf("replay mismatch: got %+v want %+v err=%v", req1Replay, req1, err)
	}

	assertShortIDProjectionsV45(t, s, p1.ID, req1, t0)
	rev := strings.Repeat("b", 40)
	completeCloseAndFollowUpV45(t, s, p1, req1, rev, t0.Add(5*time.Minute))
	assertRejectAndExternalClosedAtV45(t, s, ids[0], rev, t0)
}

func flowHasBlockedWaitReason(t *testing.T, s *Store, projID string, from, to *time.Time, asOf time.Time) bool {
	t.Helper()
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: from, To: to, AsOf: asOf, List: FlowListAll, Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rep.List != nil && len(rep.List.Items) > 0 && slices.Contains(rep.List.Items[0].WaitReasons, "blocked")
}

func assertBlockResolutionCountV45(t *testing.T, s *Store, reqID string, want int) {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM request_block_resolutions WHERE request_id=?`, reqID).Scan(&n); err != nil || n != want {
		t.Fatalf("request_block_resolutions count=%d want %d err=%v", n, want, err)
	}
}

func TestV45BlockResolutionsFixFlow583(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	rev1 := strings.Repeat("c", 40)
	proj := mustCreateProject(t, s, "v45-flow-583")
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	s.acpClock = func() time.Time { return t0 }
	req, card := setupSubmittedCardForTechOpTest(t, s, proj, rev1)

	// 1. Tech-op unavailable at 10:02 blocks participant (block A).
	s.acpClock = func() time.Time { return t0.Add(1 * time.Minute) }
	op1 := mustCreateTechOpV44(t, s, req.ID, card.ID, card.Version, rev1, domain.TechOpKindCandidateCheck, TechOpPolicy{})
	cOp1 := mustClaimTechOpV44(t, s, proj.ID, op1.ID, 1)
	s.acpClock = func() time.Time { return t0.Add(2 * time.Minute) }
	if _, err := s.FinishTechOp(ctx, op1.ID, cOp1.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusUnavailable, ErrorCode: "check_failed", Summary: "boom",
	}); err != nil {
		t.Fatal(err)
	}
	if !flowHasBlockedWaitReason(t, s, proj.ID, nil, nil, t0.Add(3*time.Minute)) {
		t.Fatal("expected Flow 'blocked' while block A active")
	}

	// 2. Owner retries op1 at 10:05 (+ replay) -> clears block A cleanly without affecting historical [10:00, 10:04).
	s.acpClock = func() time.Time { return t0.Add(5 * time.Minute) }
	retryKey := uuid.NewV4().String()
	for i := 0; i < 2; i++ {
		if _, err := s.RetryRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}, retryKey, op1.ID, TechOpPolicy{}); err != nil {
			t.Fatalf("RetryRequestTechOp attempt %d: %v", i, err)
		}
	}
	assertBlockResolutionCountV45(t, s, req.ID, 1)
	t1004, t1006 := t0.Add(4*time.Minute), t0.Add(6*time.Minute)
	if flowHasBlockedWaitReason(t, s, proj.ID, nil, nil, t1006) {
		t.Fatal("#583 regression: expected no 'blocked' reason after owner retry")
	}
	if !flowHasBlockedWaitReason(t, s, proj.ID, &t0, &t1004, t1006) {
		t.Fatal("historical window [10:00,10:04) must still observe block A")
	}

	// 3. Second block B on the SAME participant (coordinator, which op1 blocked!) at 10:07 must NOT be masked by A's resolution.
	evB := uuid.NewV4().String()
	if err := insertACPBlockFixtureV071(t, s, req.ID, proj.ID, domain.Coordinator, evB, t0.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE request_tech_ops SET status='superseded' WHERE request_id=? AND status='queued'`, req.ID); err != nil {
		t.Fatal(err)
	}
	if !flowHasBlockedWaitReason(t, s, proj.ID, nil, nil, t0.Add(8*time.Minute)) {
		t.Fatal("expected Flow 'blocked' when second block B opens on same participant (coordinator)")
	}

	// 4. SwitchRequestExecutor unblocks coordinator (block B) at 10:09; resetOnly on idle developer card adds no resolution.
	s.acpClock = func() time.Time { return t0.Add(9 * time.Minute) }
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Profile: "coord-v2", Role: "coordinator", ExpectedBlockEventID: evB,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "coord-v2", Version: strings.Repeat("d", 64)}, nil
	}); err != nil {
		t.Fatalf("SwitchRequestExecutor unblock coordinator B: %v", err)
	}
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Profile: "dev-v2", CardID: card.ID,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "dev-v2", Version: strings.Repeat("e", 64)}, nil
	}); err != nil {
		t.Fatalf("SwitchRequestExecutor resetOnly developer card: %v", err)
	}
	assertBlockResolutionCountV45(t, s, req.ID, 2)
	t1010 := t0.Add(10 * time.Minute)
	if flowHasBlockedWaitReason(t, s, proj.ID, nil, nil, t1010) {
		t.Fatal("expected no 'blocked' reason after switch-executor resolved coordinator block B")
	}
	rep, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: req.ID, Period: MetricsPeriod{AsOf: t1010}})
	if err != nil || rep.Operations.Interventions.OwnerUnblocks != 2 {
		t.Fatalf("OwnerUnblocks=%d want 2 err=%v", rep.Operations.Interventions.OwnerUnblocks, err)
	}
}

func TestKanbanDeliveryStageVerificationAndAttachFixSuperseded(t *testing.T) {
	ctx := t.Context()
	revPass := &OverviewReview{State: domain.RequestReviewPassed, GatingCount: 0, Revision: strings.Repeat("a", 40)}
	baseReq := domain.Request{
		State:          "done",
		ReviewRequired: true,
		Result:         &domain.RequestResult{Revision: strings.Repeat("a", 40)},
	}
	// 1. No configured acceptance checks -> MUST stay local, NEVER verified.
	if got := resolveKanbanDoneDeliveryStage(baseReq, revPass, false); got != domain.KanbanDeliveryStageLocal {
		t.Fatalf("done without configured acceptance checks got %q, want local", got)
	}
	// 2. Waived check -> MUST stay local.
	waivedReq := baseReq
	waivedReq.Result = &domain.RequestResult{
		Revision:         baseReq.Result.Revision,
		AcceptanceChecks: []domain.AcceptanceCheckOutcome{{CheckID: "test", Status: "waived"}},
	}
	if got := resolveKanbanDoneDeliveryStage(waivedReq, revPass, false); got != domain.KanbanDeliveryStageLocal {
		t.Fatalf("done with waived check got %q, want local", got)
	}
	// 3. Configured passing acceptance check + passing revmux -> verified.
	okReq := baseReq
	okReq.Result = &domain.RequestResult{
		Revision:         baseReq.Result.Revision,
		AcceptanceChecks: []domain.AcceptanceCheckOutcome{{CheckID: "test", Status: string(domain.AcceptanceCheckPassed)}},
	}
	if got := resolveKanbanDoneDeliveryStage(okReq, revPass, false); got != domain.KanbanDeliveryStageVerified {
		t.Fatalf("done with passing revmux + configured passing check got %q, want verified", got)
	}

	// 4. Store-level merge_train attach-fix: unrelated B replaces A and merges -> B is delivered, superseded A is NOT delivered.
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "deliv-stage-mt")
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s.acpClock = func() time.Time { return now }
	mkDone := func(goal, rev string) domain.Request {
		res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{ProjectID: proj.ID, Goal: goal})
		if err != nil {
			t.Fatal(err)
		}
		var r domain.Request
		_ = json.Unmarshal(res.Body, &r)
		completeCloseAndFollowUpV45(t, s, proj, r, rev, now)
		return r
	}
	reqA := mkDone("superseded A", strings.Repeat("1", 40))
	reqB := mkDone("replacement B", strings.Repeat("2", 40))

	// Local close alone MUST NOT mark either request delivered (even though flow_units has local_close).
	kbBefore, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: proj.ID, Closed: "all", Limit: 50, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range kbBefore.Tasks {
		if (it.RequestID == reqA.ID || it.RequestID == reqB.ID) && it.DeliveryStage == domain.KanbanDeliveryStageDelivered {
			t.Fatalf("local_close request %s falsely labeled delivered: %+v", it.RequestID, it)
		}
	}

	// Insert merged merge_train_items where initial_request_id=A, current_request_id=B (unrelated attach-fix),
	// and merge_train_revisions contains historical A!
	mtID := uuid.NewV4().String()
	nowStr := now.Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,source_request_revision,state,merged_revision,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,'merged',?,?,?,?)`,
		mtID, proj.ID, "repo:key", "main", reqA.ID, reqB.ID, "artel/mr/"+mtID, strings.Repeat("2", 40), strings.Repeat("9", 40), nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_revisions(
		item_id,request_id,revision_seq,attached_at
	) VALUES(?, ?, 1, ?)`,
		mtID, reqA.ID, nowStr,
	); err != nil {
		t.Fatal(err)
	}

	kbAfter, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: proj.ID, Closed: "all", Limit: 50, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	stageByReq := map[string]string{}
	for _, it := range kbAfter.Tasks {
		stageByReq[it.RequestID] = it.DeliveryStage
	}
	if stageByReq[reqB.ID] != domain.KanbanDeliveryStageDelivered {
		t.Fatalf("merged current_request_id B expected delivered, got %q", stageByReq[reqB.ID])
	}
	if stageByReq[reqA.ID] == domain.KanbanDeliveryStageDelivered {
		t.Fatalf("superseded initial_request_id A must NOT be labeled delivered, got %q", stageByReq[reqA.ID])
	}
	assertDeliveryStageOwnerAndNonOwnerRead(t, s, reqB.ID)
	assertUnattachedContinuationAncestorNotDelivered(t, s, proj, now, mkDone)
}

func assertUnattachedContinuationAncestorNotDelivered(t *testing.T, s *Store, proj domain.Project, now time.Time, mkDone func(goal, rev string) domain.Request) {
	t.Helper()
	ctx := t.Context()
	nowStr := now.Format(time.RFC3339Nano)
	revC := strings.Repeat("4", 40)
	revD := strings.Repeat("5", 40)
	reqC := mkDone("unattached parent C", revC)
	fuRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqC.ID}, uuid.NewV4().String(), RequestInput{Goal: "follow-up D"}, &RequestCommitGuard{
		VerifiedFollowUpParent: &VerifiedFollowUpParent{
			ParentRequestID: reqC.ID, ProjectID: proj.ID, ProjectRoot: proj.RootPath,
			RepoCommonDir: filepath.Join(proj.RootPath, ".git"), ResultRevision: revC, BaseRevision: strings.Repeat("0", 40),
		},
	})
	if err != nil {
		t.Fatalf("follow-up D failed: %v", err)
	}
	var fuD domain.FollowUpCreateResult
	_ = json.Unmarshal(fuRes.Body, &fuD)
	completeCloseAndFollowUpV45(t, s, proj, fuD.Request, revD, now)
	mtD := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,source_request_revision,state,merged_revision,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,'merged',?,?,?,?)`,
		mtD, proj.ID, "repo:key", "main", fuD.Request.ID, fuD.Request.ID, "artel/mr/"+mtD, revD, strings.Repeat("8", 40), nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatal(err)
	}
	kbCD, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: proj.ID, Closed: "all", Limit: 50, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	stageCD := map[string]string{}
	for _, it := range kbCD.Tasks {
		stageCD[it.RequestID] = it.DeliveryStage
	}
	if stageCD[fuD.Request.ID] != domain.KanbanDeliveryStageDelivered || stageCD[reqC.ID] == domain.KanbanDeliveryStageDelivered {
		t.Fatalf("unattached continuation ancestor C must stay non-delivered when only D merged: C=%q D=%q", stageCD[reqC.ID], stageCD[fuD.Request.ID])
	}
}

func assertDeliveryStageOwnerAndNonOwnerRead(t *testing.T, s *Store, reqID string) {
	t.Helper()
	ctx := t.Context()
	showB, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil || showB.(domain.Request).DeliveryStage != domain.KanbanDeliveryStageDelivered {
		t.Fatalf("ReadRequest(show) owner delivery_stage for B=%q want delivered err=%v", showB.(domain.Request).DeliveryStage, err)
	}
	showBCoord, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatalf("ReadRequest(show) coordinator failed: %v", err)
	}
	coordJSON, _ := json.Marshal(showBCoord)
	if showBCoord.(domain.Request).DeliveryStage != "" || strings.Contains(string(coordJSON), "delivery_stage") {
		t.Fatalf("non-owner ReadRequest(show) leaked delivery_stage: %s", string(coordJSON))
	}
}
