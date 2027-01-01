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
		ProjectID: proj.ID, Goal: "open parent with done card", ProtocolVersion: domain.RequestProtocolReviewFlow,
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

func TestClosedRecentQueryPlanNotCorrelated(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "closed-recent-plan")
	asOf := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldTS := asOf.Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	idOld := insertClosedRequestFixture(t, s, proj.ID, "done", "old-done", oldTS, oldTS)
	assertVisibleInKanbanAndOverview(t, s, proj.ID, idOld, asOf, false, "old done request hidden under closed=recent")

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
