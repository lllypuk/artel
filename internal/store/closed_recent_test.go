package store

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func insertClosedRequestFixture(t *testing.T, s *Store, projID, state, goal, createdAt, closedAt string) string {
	t.Helper()
	ctx := t.Context()
	id := uuid.NewV4().String()
	rev := strings.Repeat("a", 40)
	req := domain.Request{
		ID: id, ProjectID: projID, Goal: goal, State: state,
		Coordinator: domain.Coordinator, ProtocolVersion: domain.RequestProtocolReviewFlow,
		CreatedAt: createdAt,
	}
	switch state {
	case "done":
		req.Result = &domain.RequestResult{Revision: rev, Verification: "ok", Summary: "done", Author: domain.Coordinator, CreatedAt: closedAt}
	case domain.RequestClosedExternal:
		req.ExternalClosure = &domain.ExternalRequestClosure{RequestID: id, Reason: "ext", ClosedAt: closedAt, Revision: rev, BlockEventID: uuid.NewV4().String()}
	case domain.RequestPlanRejected:
		req.PlanApproval = &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalRejected, RejectedAt: closedAt}
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO work_requests(id,project_id,record,execution_mode,closed_at) VALUES(?,?,?,'coordinator',?)`,
		id, projID, string(raw), normalizeClosedAtUTC(closedAt)); err != nil {
		t.Fatalf("insert closed fixture %s: %v", goal, err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_numbers(request_id) VALUES(?)`, id); err != nil {
		t.Fatalf("insert request_number %s: %v", goal, err)
	}
	return id
}

func TestClosedRecentBoundariesAllTerminalStatesAndBeforeLimit(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "closed-recent-bounds")

	asOf := time.Date(2026, 12, 29, 12, 0, 0, 500000000, time.UTC)
	cutoff := asOf.Add(-168 * time.Hour)
	createdOld := asOf.Add(-30 * 24 * time.Hour).Format(time.RFC3339Nano)

	// Freshly closed (168h - 1ns): MUST stay visible for all 3 terminal states, even if created 30 days ago.
	freshTS := cutoff.Add(time.Nanosecond).Format(time.RFC3339Nano)
	idFreshDone := insertClosedRequestFixture(t, s, proj.ID, "done", "fresh-done", createdOld, freshTS)
	idFreshExt := insertClosedRequestFixture(t, s, proj.ID, domain.RequestClosedExternal, "fresh-ext", createdOld, freshTS)
	idFreshRej := insertClosedRequestFixture(t, s, proj.ID, domain.RequestPlanRejected, "fresh-rej", createdOld, freshTS)
	// Unknown closed_at == "": MUST stay visible (fail-open).
	idUnknownTS := insertClosedRequestFixture(t, s, proj.ID, "done", "unknown-ts", createdOld, "")

	// Open parent with a done card: tier 1 MUST NEVER be filtered.
	openRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "open parent with done card",
	})
	if err != nil {
		t.Fatal(err)
	}
	var openReq domain.Request
	_ = json.Unmarshal(openRes.Body, &openReq)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: openReq.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: openReq.ID}, uuid.NewV4().String(), RequestInput{Title: "done-subcard"})
	if err != nil {
		t.Fatal(err)
	}
	var doneCard domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &doneCard)
	if _, err := s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.state','done') WHERE id=?`, doneCard.ID); err != nil {
		t.Fatal(err)
	}

	// Exact 168h and 168h + 1ns MUST be hidden across all 3 terminal states.
	exactTS := cutoff.Format(time.RFC3339Nano)
	olderTS := cutoff.Add(-time.Nanosecond).Format(time.RFC3339Nano)
	idExactDone := insertClosedRequestFixture(t, s, proj.ID, "done", "exact-168h-done", createdOld, exactTS)
	idOlderExt := insertClosedRequestFixture(t, s, proj.ID, domain.RequestClosedExternal, "older-ext", createdOld, olderTS)
	idOlderRej := insertClosedRequestFixture(t, s, proj.ID, domain.RequestPlanRejected, "older-rej", createdOld, olderTS)

	// Insert 100 old closed requests AFTER the fresh ones (higher rowid -> scanned first in ORDER BY rowid DESC).
	// Filtering MUST happen before LIMIT+1 so fresh items still land on page 1!
	tenDaysAgo := asOf.Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	for i := 0; i < 100; i++ {
		insertClosedRequestFixture(t, s, proj.ID, "done", "ancient-noise", createdOld, tenDaysAgo)
	}

	assertClosedRecentBoundaryResults(t, s, proj.ID, asOf, []string{openReq.ID, idFreshDone, idFreshExt, idFreshRej, idUnknownTS}, []string{idExactDone, idOlderExt, idOlderRej}, idExactDone)
}

func assertClosedRecentBoundaryResults(t *testing.T, s *Store, projID string, asOf time.Time, wantVisible, wantHidden []string, checkShowID string) {
	t.Helper()
	ctx := t.Context()
	kbRecent, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, Limit: 10, Closed: ClosedFilterRecent, AsOf: asOf})
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]string, 0, len(kbRecent.Tasks))
	for _, it := range kbRecent.Tasks {
		gotIDs = append(gotIDs, it.RequestID)
	}
	for _, want := range wantVisible {
		if !slices.Contains(gotIDs, want) {
			t.Fatalf("kanban recent missing expected request %s; got=%v", want, gotIDs)
		}
	}
	for _, hidden := range wantHidden {
		if slices.Contains(gotIDs, hidden) {
			t.Fatalf("kanban recent must hide %s; got=%v", hidden, gotIDs)
		}
	}
	if kbRecent.Truncated {
		t.Fatalf("kanban recent must not truncate when only 5 visible items exist; got %+v", kbRecent)
	}

	ovRecent, err := s.Overview(ctx, OverviewQuery{DoneLimit: 10, Closed: ClosedFilterRecent, AsOf: asOf})
	if err != nil {
		t.Fatal(err)
	}
	if len(ovRecent.DoneRequests) != 4 || ovRecent.DoneTruncated {
		t.Fatalf("overview recent expected 4 visible done requests (no truncation), got len=%d trunc=%v", len(ovRecent.DoneRequests), ovRecent.DoneTruncated)
	}

	ovAll, err := s.Overview(ctx, OverviewQuery{DoneLimit: 50, AsOf: asOf})
	if err != nil || len(ovAll.DoneRequests) != 50 || !ovAll.DoneTruncated {
		t.Fatalf("overview default/all expected 50 truncated done requests, got len=%d trunc=%v err=%v", len(ovAll.DoneRequests), ovAll.DoneTruncated, err)
	}
	totalListed := 0
	var after int64
	for {
		listVal, err := s.ReadRequest(ctx, RequestTarget{Action: "list", Actor: domain.RequestOwner}, RequestQuery{ProjectID: projID, Limit: 50, After: after})
		if err != nil {
			t.Fatalf("requests list page after=%d: %v", after, err)
		}
		pg := listVal.(RequestPage)
		totalListed += len(pg.Items)
		if pg.NextAfter == 0 {
			break
		}
		after = pg.NextAfter
	}
	if totalListed < 107 {
		t.Fatalf("requests list must never hide old closed requests, got total=%d", totalListed)
	}
	if _, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: checkShowID}, RequestQuery{}); err != nil {
		t.Fatalf("requests show must still return old closed request: %v", err)
	}
}

func assertVisibleInKanbanAndOverview(t *testing.T, s *Store, projID, reqID string, asOf time.Time, wantVisible bool, label string) {
	t.Helper()
	ctx := t.Context()
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, Limit: 50, Closed: ClosedFilterRecent, AsOf: asOf})
	if err != nil {
		t.Fatal(err)
	}
	kbCount := 0
	for _, it := range kb.Tasks {
		if it.RequestID == reqID {
			kbCount++
		}
	}
	if wantVisible && kbCount != 1 {
		t.Fatalf("%s: expected 1 kanban row (no duplicates), got %d", label, kbCount)
	}
	if !wantVisible && kbCount != 0 {
		t.Fatalf("%s: expected hidden in kanban, got %d rows", label, kbCount)
	}
	ov, err := s.Overview(ctx, OverviewQuery{DoneLimit: 50, Closed: ClosedFilterRecent, AsOf: asOf})
	if err != nil {
		t.Fatal(err)
	}
	ovHas := slices.ContainsFunc(ov.DoneRequests, func(r OverviewDoneRequest) bool { return r.ID == reqID })
	if ovHas != wantVisible {
		t.Fatalf("%s: overview visible=%v want %v", label, ovHas, wantVisible)
	}
}

func TestClosedRecentKeepsActiveMergeTrainAndDeliveryGroupRequests(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "closed-recent-delivery")
	asOf := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTS := asOf.Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)

	// 1. Old done request attached as ancestor in merge_train_revisions after attach-fix.
	idOldAncestor := insertClosedRequestFixture(t, s, proj.ID, "done", "old-mt-ancestor", oldTS, oldTS)
	idOldFix := insertClosedRequestFixture(t, s, proj.ID, "done", "old-mt-fix", oldTS, oldTS)
	mtID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
 id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,revision_seq,state,delivery_branch,enqueued_at,created_at,updated_at
) VALUES(?,?,?,?,?,?,2,'needs_decision','artel/mt/1',?,?,?)`,
		mtID, proj.ID, "repo-1", "main", idOldAncestor, idOldFix, oldTS, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_revisions(item_id,request_id,revision_seq,attached_at) VALUES(?,?,1,?),(?,?,2,?)`,
		mtID, idOldAncestor, oldTS, mtID, idOldFix, oldTS); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idOldAncestor, asOf, true, "merge-train ancestor while needs_decision")
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idOldFix, asOf, true, "merge-train current while needs_decision")

	// Transition merge_train item to merged -> both old requests disappear immediately without re-closing Request.
	if _, err := s.db.ExecContext(ctx, `UPDATE merge_train_items SET state='merged' WHERE id=?`, mtID); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idOldAncestor, asOf, false, "merge-train ancestor after merged")
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idOldFix, asOf, false, "merge-train current after merged")

	// 2. Old done request in delivery_groups: awaiting_decision (no units yet) -> pending unit -> unknown alongside succeeded -> completed.
	idDG := insertClosedRequestFixture(t, s, proj.ID, "done", "old-dg-member", oldTS, oldTS)
	dgID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_groups(
 id,project_id,selection_kind,requested_mode,target_branch,decision_state,created_at,updated_at
) VALUES(?,?,'request_list','auto','main','awaiting_decision',?,?)`, dgID, proj.ID, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position) VALUES(?,?,0)`, dgID, idDG); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idDG, asOf, true, "delivery group awaiting_decision without units")

	// Decide group + add 2 units: u1 has publish_branch succeeded + create_pull_request unknown; u2 has no delivery yet.
	u1, u2 := uuid.NewV4().String(), uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `UPDATE delivery_groups SET decision_state='decided', resolved_strategy='partitioned' WHERE id=?`, dgID); err != nil {
		t.Fatal(err)
	}
	for idx, uid := range []string{u1, u2} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_units(id,group_id,project_id,unit_key,merge_order,target_branch,created_at,updated_at) VALUES(?,?,?,?,?,'main',?,?)`,
			uid, dgID, proj.ID, "u"+string(rune('1'+idx)), idx+1, oldTS, oldTS); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
 id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,target_branch,delivery_branch,base_revision,assembled_revision,state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?),(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
		uuid.NewV4().String(), dgID, u1, proj.ID, uuid.NewV4().String(), "/d1", "h1", "publish_branch", "main", "b1", strings.Repeat("1", 40), strings.Repeat("2", 40), "succeeded", oldTS, oldTS,
		uuid.NewV4().String(), dgID, u1, proj.ID, uuid.NewV4().String(), "/d2", "h2", "create_pull_request", "main", "b1", strings.Repeat("1", 40), strings.Repeat("2", 40), "unknown", oldTS, oldTS,
	); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idDG, asOf, true, "delivery group with u1 unknown and u2 pending")

	// Mark u2 succeeded while u1 still has unknown -> MUST stay visible!
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
 id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,target_branch,delivery_branch,base_revision,assembled_revision,state,version,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
		uuid.NewV4().String(), dgID, u2, proj.ID, uuid.NewV4().String(), "/d3", "h3", "publish_branch", "main", "b2", strings.Repeat("1", 40), strings.Repeat("3", 40), "succeeded", oldTS, oldTS,
	); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idDG, asOf, true, "delivery group u1 unknown must not be masked by succeeded action")

	// Resolve u1 unknown -> not_applied (all units now have succeeded and none unknown/in_progress) -> hidden!
	if _, err := s.db.ExecContext(ctx, `UPDATE delivery_unit_deliveries SET state='not_applied' WHERE unit_id=? AND state='unknown'`, u1); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idDG, asOf, false, "delivery group fully completed")

	// Second active group on the same request keeps it visible even when the first group is completed.
	dg2 := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_groups(
 id,project_id,selection_kind,requested_mode,target_branch,decision_state,created_at,updated_at
) VALUES(?,?,'request_list','single_pr','main','fixed',?,?)`, dg2, proj.ID, oldTS, oldTS); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position) VALUES(?,?,0)`, dg2, idDG); err != nil {
		t.Fatal(err)
	}
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idDG, asOf, true, "second active delivery group keeps done request visible")

	// Verify EXPLAIN QUERY PLAN for closed=recent Overview has no CORRELATED SCALAR SUBQUERY (#634).
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	pred, predArgs, err := recentClosedRequestPredicateTx(ctx, tx, asOf)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G202 -- pred is built from fixed SQL constants and placeholders in recentClosedRequestPredicateTx.
	planRows, err := tx.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT r.record FROM work_requests r
		CROSS JOIN projects p ON p.id=r.project_id
		WHERE (json_extract(r.record,'$.state') IN ('done','closed_external','rejected'))=1
		  AND json_extract(r.record,'$.state') IN ('done','closed_external','rejected')
		  AND p.archived=0 AND `+pred+`
		ORDER BY r.rowid DESC LIMIT 51`, predArgs...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = planRows.Close() }()
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToUpper(detail), "CORRELATED") {
			t.Fatalf("closed=recent query plan must avoid correlated per-row subqueries: %s", detail)
		}
	}
}
