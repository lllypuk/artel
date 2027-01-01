package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func dumpTableRows(t *testing.T, db *sql.DB, query string) []byte {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Fatalf("dump query %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var all [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		all = append(all, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func seedLegacyV49Tables(t *testing.T, s *Store, projectID string) (legacyReceiptKey string) {
	t.Helper()
	taskID := uuid.NewV4().String()
	obsID := uuid.NewV4().String()
	delBindID := uuid.NewV4().String()
	msgID := uuid.NewV4().String()
	qID := uuid.NewV4().String()
	resID := uuid.NewV4().String()
	revID := uuid.NewV4().String()
	legacyReceiptKey = uuid.NewV4().String()

	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO tasks(id,project_id,state,record) VALUES(?,?,'queued',?)`,
			[]any{taskID, projectID, `{"id":"` + taskID + `","project_id":"` + projectID + `","title":"Legacy task","state":"queued","version":2}`},
		},
		{
			`INSERT INTO queue_entries(project_id,position,task_id) VALUES(?,0,?)`,
			[]any{projectID, taskID},
		},
		{
			`INSERT INTO observers(id,verifier,record) VALUES(?,?,?)`,
			[]any{obsID, strings.Repeat("1", 64), `{"ID":"` + obsID + `","Label":"Legacy obs","Version":1}`},
		},
		{
			`INSERT INTO delivery_bindings(id,verifier,record) VALUES(?,?,?)`,
			[]any{delBindID, strings.Repeat("2", 64), `{"id":"` + delBindID + `","status":"active"}`},
		},
		{
			`INSERT INTO delivery_messages(id,task_id,binding_id,receipt_key,blocked,block_reason,record) VALUES(?,?,?,?,0,NULL,?)`,
			[]any{msgID, taskID, delBindID, uuid.NewV4().String(), `{"id":"` + msgID + `","status":"stored","text":"keep me"}`},
		},
		{
			`INSERT INTO owner_questions(id,task_id,binding_id,status,record) VALUES(?,?,?,'open',?)`,
			[]any{qID, taskID, delBindID, `{"id":"` + qID + `","status":"open","text":"legacy question"}`},
		},
		{
			`INSERT INTO task_results(id,task_id,repo,base_sha,head_sha,record) VALUES(?,?,'/legacy/repo',?,?,?)`,
			[]any{resID, taskID, strings.Repeat("a", 40), strings.Repeat("b", 40), `{"id":"` + resID + `","task_id":"` + taskID + `"}`},
		},
		{
			`INSERT INTO current_task_results(task_id,result_id) VALUES(?,?)`,
			[]any{taskID, resID},
		},
		{
			`INSERT INTO task_reviews(id,task_id,result_id,repo,revmux_task,run,payload_hash,record) VALUES(?,?,?,'/legacy/repo','t1','r1','h1',?)`,
			[]any{revID, taskID, resID, `{"id":"` + revID + `"}`},
		},
		{
			`INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'POST','/v1/tasks/legacy','deadbeef',201,'{"legacy":true}')`,
			[]any{legacyReceiptKey},
		},
	} {
		if _, err := s.db.ExecContext(t.Context(), stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed legacy table (%s): %v", stmt.sql, err)
		}
	}
	return legacyReceiptKey
}

func legacyPreservationQueries(legacyReceiptKey, existingReqID, existingCardID string) map[string]string {
	return map[string]string{
		"tasks":                `SELECT id,project_id,state,record FROM tasks ORDER BY id`,
		"queue_entries":        `SELECT project_id,position,task_id FROM queue_entries ORDER BY project_id,position`,
		"observers":            `SELECT id,verifier,record FROM observers ORDER BY id`,
		"delivery_bindings":    `SELECT id,verifier,record FROM delivery_bindings ORDER BY id`,
		"delivery_messages":    `SELECT seq,id,task_id,binding_id,receipt_key,blocked,coalesce(block_reason,''),record FROM delivery_messages ORDER BY seq`,
		"owner_questions":      `SELECT seq,id,task_id,binding_id,status,coalesce(answer_message_id,''),record FROM owner_questions ORDER BY seq`,
		"task_results":         `SELECT id,task_id,repo,base_sha,head_sha,record FROM task_results ORDER BY id`,
		"current_task_results": `SELECT task_id,result_id FROM current_task_results ORDER BY task_id`,
		"task_reviews":         `SELECT id,task_id,result_id,repo,revmux_task,run,payload_hash,record FROM task_reviews ORDER BY id`,
		"legacy_receipt":       `SELECT key,method,path,payload_hash,status,body FROM mutation_receipts WHERE key='` + legacyReceiptKey + `'`,
		"existing_numbers":     `SELECT short_id,coalesce(request_id,''),coalesce(card_id,'') FROM request_numbers WHERE request_id='` + existingReqID + `' OR card_id='` + existingCardID + `' ORDER BY short_id`,
	}
}

func assertLegacyV49ReopenedIntact(t *testing.T, path, wantInstanceID string, queries map[string]string, beforeDumps map[string][]byte, existingReqID, existingCardID, newReqID string) {
	t.Helper()
	s3, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("final reopen: %v", err)
	}
	defer func() { _ = s3.Close() }()
	afterSnap, err := s3.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if afterSnap.InstanceID != wantInstanceID {
		t.Fatalf("instance_id drifted: %s -> %s", wantInstanceID, afterSnap.InstanceID)
	}
	if len(afterSnap.Projects) != 1 || afterSnap.Projects[0].Name != "Renamed after prune" {
		t.Fatalf("unexpected project state after reopen: %+v", afterSnap.Projects)
	}
	for name, q := range queries {
		after := dumpTableRows(t, s3.db, q)
		if !bytes.Equal(beforeDumps[name], after) {
			t.Fatalf("historical table %s mutated!\nbefore=%s\nafter =%s", name, beforeDumps[name], after)
		}
	}
	var newShortID, maxOldShortID int64
	if err := s3.db.QueryRowContext(t.Context(), `SELECT short_id FROM request_numbers WHERE request_id=?`, newReqID).Scan(&newShortID); err != nil {
		t.Fatal(err)
	}
	if err := s3.db.QueryRowContext(t.Context(), `SELECT max(short_id) FROM request_numbers WHERE request_id=? OR card_id=?`, existingReqID, existingCardID).Scan(&maxOldShortID); err != nil {
		t.Fatal(err)
	}
	if newShortID <= maxOldShortID {
		t.Fatalf("expected new request short_id > %d, got %d", maxOldShortID, newShortID)
	}
}

// Observable failure: removing legacy task/observer/delivery CRUD while keeping
// historical SQLite tables could accidentally wipe historical rows (e.g. via
// persist() DELETE FROM queue_entries or UPDATE tasks), drift instance_id or
// request_numbers, or break opening/mutating an existing v49 database.
func TestLegacyV49PreservationAcrossProjectPatchAndACPCreate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-v49.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "repo"))
	existingReq := mustCreateWorkRequest(t, s, p.ID, "Pre-existing ACP request")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: existingReq.ID,
	}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: existingReq.ID,
	}, uuid.NewV4().String(), RequestInput{Title: "Pre-existing card"})
	if err != nil {
		t.Fatal(err)
	}
	var existingCard domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &existingCard); err != nil {
		t.Fatal(err)
	}

	legacyReceiptKey := seedLegacyV49Tables(t, s, p.ID)
	beforeSnap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	queries := legacyPreservationQueries(legacyReceiptKey, existingReq.ID, existingCard.ID)
	beforeDumps := make(map[string][]byte, len(queries))
	for name, q := range queries {
		beforeDumps[name] = dumpTableRows(t, s.db, q)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen legacy v49 database: %v", err)
	}
	if _, err := s2.Apply(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "PATCH", Path: "/v1/projects/" + p.ID, Hash: "h1"}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects[0].Name = "Renamed after prune"
		snap.Projects[0].Version++
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "project.edit", ProjectID: p.ID, Timestamp: "2026-12-31T10:00:00Z", Changes: []Change{}}, nil
	}); err != nil {
		t.Fatalf("patch project on legacy v49 db: %v", err)
	}
	createKey := uuid.NewV4().String()
	createInput := RequestInput{ProjectID: p.ID, Goal: "Fresh ACP request after prune"}
	createTarget := RequestTarget{Action: "create", Actor: domain.RequestOwner}
	res1, err := s2.MutateRequest(t.Context(), createTarget, createKey, createInput)
	if err != nil {
		t.Fatalf("create ACP request: %v", err)
	}
	res2, err := s2.MutateRequest(t.Context(), createTarget, createKey, createInput)
	if err != nil || !bytes.Equal(res1.Body, res2.Body) {
		t.Fatalf("replay ACP create: err=%v equal=%v", err, bytes.Equal(res1.Body, res2.Body))
	}
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}

	var newReq domain.Request
	if err := json.Unmarshal(res1.Body, &newReq); err != nil {
		t.Fatal(err)
	}
	assertLegacyV49ReopenedIntact(t, path, beforeSnap.InstanceID, queries, beforeDumps, existingReq.ID, existingCard.ID, newReq.ID)
}

type legacyDeliveryFixture struct {
	project      domain.Project
	doneReq      domain.Request
	doneRev      string
	blockedTodo  domain.Request
	mtAssembling string
	mtBlocked    string
	dgID         string
}

func closeLegacyWorkRequest(t *testing.T, s *Store, proj domain.Project, req domain.Request, rev string, now time.Time) {
	t.Helper()
	ctx := t.Context()
	must := func(target RequestTarget, in RequestInput) Result {
		res, err := s.MutateRequest(ctx, target, uuid.NewV4().String(), in)
		if err != nil {
			t.Fatalf("mutate %s: %v", target.Action, err)
		}
		return res
	}
	must(RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{})
	cardRes := must(RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{Title: "c1"})
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	must(RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "development", ExpectedVersion: 1})
	must(RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	must(RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, RequestInput{State: "review", ExpectedVersion: 3, ReviewAction: domain.CardReviewActionAccept, Reason: "lgtm"})
	s.acpClock = func() time.Time { return now }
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
	must(RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{Revision: rev, Verification: "ok", Summary: "done"})
}

func seedLegacyUnfinishedDeliveryFixture(t *testing.T, s *Store, now time.Time) legacyDeliveryFixture {
	t.Helper()
	ctx := t.Context()
	nowStr := now.Format(time.RFC3339Nano)
	p, _ := seedAt(t, s, filepath.Join(t.TempDir(), "legacy-deliv-repo"))
	doneRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:        p.ID,
		Goal:             "Legacy done request in assembling MR + unknown DG",
		ProtocolVersion:  domain.RequestProtocolReviewFlow,
		FlowTargetBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	var doneReq domain.Request
	if err := json.Unmarshal(doneRes.Body, &doneReq); err != nil {
		t.Fatal(err)
	}
	doneRev := strings.Repeat("a", 40)
	closeLegacyWorkRequest(t, s, p, doneReq, doneRev, now)

	blockedTodo := mustCreateWorkRequest(t, s, p.ID, "Legacy todo request waiting on unmerged MR")
	mtAssembling := uuid.NewV4().String()
	mtBlocked := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,source_request_revision,state,depends_on_json,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,'assembling','[]',?,?,?),(?,?,?,?,?,?,?,?,'waiting_dependency',?,?,?,?)`,
		mtAssembling, p.ID, "repo-k", "main", doneReq.ID, doneReq.ID, "artel/mr/"+mtAssembling, doneRev, nowStr, nowStr, nowStr,
		mtBlocked, p.ID, "repo-k", "main", blockedTodo.ID, blockedTodo.ID, "artel/mr/"+mtBlocked, "", `["`+mtAssembling+`"]`, nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed merge_train_items: %v", err)
	}

	dgID := uuid.NewV4().String()
	unitID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_groups(
		id,project_id,selection_kind,requested_mode,target_branch,decision_state,resolved_strategy,created_at,updated_at
	) VALUES(?,?,'request_list','single_pr','main','fixed','single_pr',?,?)`, dgID, p.ID, nowStr, nowStr); err != nil {
		t.Fatalf("seed delivery_groups: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position,depends_on_json,review_required) VALUES(?,?,0,'[]',0)`, dgID, doneReq.ID); err != nil {
		t.Fatalf("seed delivery_group_members: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_units(
		id,group_id,project_id,unit_key,merge_order,depends_on_units_json,target_branch,delivery_branch,base_revision,assembled_revision,assembly_state,assembly_kind,created_at,updated_at
	) VALUES(?,?,?,'u1',1,'[]','main','artel/dg/u1',?,?,'assembled','direct_request',?,?)`,
		unitID, dgID, p.ID, strings.Repeat("1", 40), doneRev, nowStr, nowStr); err != nil {
		t.Fatalf("seed delivery_units: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_members(
		unit_id,group_id,request_id,position,source_base_revision,source_verified_revision,source_branch,source_review_required,source_review_id
	) VALUES(?,?,?,0,?,?,?,0,'')`,
		unitID, dgID, doneReq.ID, strings.Repeat("0", 40), doneRev, "artel/request/"+doneReq.ID); err != nil {
		t.Fatalf("seed delivery_unit_members: %v", err)
	}
	// Seed BOTH a linked historical succeeded merge_target_branch delivery and an
	// unfinished unknown release delivery so restoring the removed delivery_groups
	// Kanban query would fail immediately while still proving unknown rows survive intact.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_unit_deliveries(
		id,group_id,unit_id,project_id,idempotency_key,request_path,request_hash,action,target_branch,delivery_branch,base_revision,assembled_revision,state,version,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?),(?,?,?,?,?,?,?,?,?,?,?,?,?,1,?,?)`,
		uuid.NewV4().String(), dgID, unitID, p.ID, uuid.NewV4().String(), "/dg", "h-ok", "merge_target_branch",
		"main", "artel/dg/u1", strings.Repeat("1", 40), doneRev, "succeeded", nowStr, nowStr,
		uuid.NewV4().String(), dgID, unitID, p.ID, uuid.NewV4().String(), "/dg", "h-unk", "release",
		"main", "artel/dg/u1", strings.Repeat("1", 40), doneRev, "unknown", nowStr, nowStr); err != nil {
		t.Fatalf("seed delivery_unit_deliveries: %v", err)
	}
	return legacyDeliveryFixture{
		project:      p,
		doneReq:      doneReq,
		doneRev:      doneRev,
		blockedTodo:  blockedTodo,
		mtAssembling: mtAssembling,
		mtBlocked:    mtBlocked,
		dgID:         dgID,
	}
}

func assertLegacyFrozenNotQueuedInProjections(t *testing.T, s *Store, fix legacyDeliveryFixture, now time.Time) {
	t.Helper()
	ctx := t.Context()
	// Frozen legacy todo requests must NOT appear in Overview.QueuedRequests
	// or have Overview.Queued set, nor appear as ready_for_slot in Kanban/Metrics.
	ov, err := s.Overview(ctx, OverviewQuery{AsOf: now, Closed: ClosedFilterRecent})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	for _, r := range ov.QueuedRequests {
		if r.ID == fix.blockedTodo.ID {
			t.Fatalf("frozen legacy todo request must be excluded from Overview.QueuedRequests: %+v", r)
		}
	}
	for _, r := range ov.OpenRequests {
		if r.ID == fix.blockedTodo.ID && r.Queued != nil {
			t.Fatalf("frozen legacy todo request must not have Overview.Queued set: %+v", r.Queued)
		}
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: fix.project.ID, Closed: ClosedFilterRecent, Limit: 50, AsOf: now})
	if err != nil {
		t.Fatalf("KanbanTasks: %v", err)
	}
	for _, it := range kb.Tasks {
		if it.RequestID == fix.blockedTodo.ID && (it.Queued != nil || it.WaitReason == "ready_for_slot") {
			t.Fatalf("frozen legacy todo request must not appear ready_for_slot in KanbanTasks: queued=%+v wait=%q", it.Queued, it.WaitReason)
		}
	}
	rm, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: fix.blockedTodo.ID, Period: MetricsPeriod{AsOf: now}})
	if err != nil {
		t.Fatalf("RequestMetrics: %v", err)
	}
	if len(rm.Live.Queued) != 0 {
		t.Fatalf("frozen legacy todo request must not appear in RequestMetrics.Live.Queued: %+v", rm.Live.Queued)
	}
}

func assertLegacyBlockedTodoCannotStart(t *testing.T, s *Store, fix legacyDeliveryFixture) {
	t.Helper()
	assertLegacyTodoBlockedEverywhere(t, s, fix.project, fix.blockedTodo.ID, "unmerged merge_train dependency")

	// Also verify fail-closed when ALL legacy merge_train predecessors are already
	// 'merged' and no workspace exists yet (removing merge-train ancestry resolution
	// must never allow starting the legacy todo request on the wrong base commit).
	ctx := t.Context()
	mergedDepTodo := mustCreateWorkRequest(t, s, fix.project.ID, "Legacy todo waiting on already-merged MR predecessors")
	nowStr := "2026-12-31T12:00:00Z"
	predReq1, predReq2 := uuid.NewV4().String(), uuid.NewV4().String()
	for _, rid := range []string{predReq1, predReq2} {
		raw, _ := json.Marshal(domain.Request{ID: rid, ProjectID: fix.project.ID, Goal: "merged pred", State: "done", Coordinator: domain.Coordinator, CreatedAt: nowStr})
		if _, err := s.db.ExecContext(ctx, "INSERT INTO work_requests(id,project_id,record) VALUES(?,?,?)", rid, fix.project.ID, string(raw)); err != nil {
			t.Fatalf("seed pred work_request: %v", err)
		}
	}
	pred1, pred2, depItem := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,state,depends_on_json,merged_revision,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,'merged','[]',?,?,?,?),(?,?,?,?,?,?,?,'merged','[]',?,?,?,?),(?,?,?,?,?,?,?,'queued',?,'',?,?,?)`,
		pred1, fix.project.ID, "repo-m", "main", predReq1, predReq1, "artel/mr/"+pred1, strings.Repeat("d", 40), nowStr, nowStr, nowStr,
		pred2, fix.project.ID, "repo-m", "main", predReq2, predReq2, "artel/mr/"+pred2, strings.Repeat("e", 40), nowStr, nowStr, nowStr,
		depItem, fix.project.ID, "repo-m", "main", mergedDepTodo.ID, mergedDepTodo.ID, "artel/mr/"+depItem, `["`+pred1+`","`+pred2+`"]`, nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed merged-predecessor merge_train_items: %v", err)
	}
	assertLegacyTodoBlockedEverywhere(t, s, fix.project, mergedDepTodo.ID, "already-merged merge_train predecessors without workspace")
}

func assertLegacyTodoBlockedEverywhere(t *testing.T, s *Store, proj domain.Project, reqID, label string) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{}); !domainErrCode(err, "conflict") || !strings.Contains(err.Error(), "permanently frozen") {
		t.Fatalf("legacy todo request (%s) must fail closed on start with permanently-frozen conflict, got %v", label, err)
	}
	if _, _, err := s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  strings.Repeat("2", 40),
		Branch:        RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  filepath.Join(s.DataDir(), "worktrees", reqID),
		State:         RequestWorkspaceBinding,
	}); !domainErrCode(err, "conflict") || !strings.Contains(err.Error(), "permanently frozen") {
		t.Fatalf("legacy todo request (%s) must fail closed on PinRequestWorkspace with permanently-frozen conflict, got %v", label, err)
	}
	claimed, err := s.ClaimACP(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ClaimACP (%s): %v", label, err)
	}
	if claimed != nil {
		t.Fatalf("legacy todo request (%s) must not wake via ClaimACP, got %+v", label, claimed)
	}
}

func assertLegacyFrozenDirectAndBindingNonDeadlock(t *testing.T, s *Store, fix legacyDeliveryFixture, now time.Time) {
	t.Helper()
	ctx := t.Context()
	// Frozen legacy merge_train_items-dependent todo requests (including
	// direct-mode frozen todo requests) must NOT deadlock HasOpenAutonomousWork /
	// update-binding on fix.project, nor spin ListDirectRequests.
	if openWork, err := s.HasOpenAutonomousWork(ctx, fix.project.ID); err != nil || openWork {
		t.Fatalf("frozen legacy merge_train todo requests must not deadlock HasOpenAutonomousWork/update-binding on fix.project: open=%v err=%v", openWork, err)
	}
	dirRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:     fix.project.ID,
		Goal:          "Legacy direct-mode todo waiting on merge_train dependency",
		ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatalf("create direct frozen todo: %v", err)
	}
	var directFrozen domain.Request
	if err := json.Unmarshal(dirRes.Body, &directFrozen); err != nil {
		t.Fatal(err)
	}
	nowStr := now.Format(time.RFC3339Nano)
	mtDirectBlocked := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,state,depends_on_json,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,'waiting_dependency',?,?,?,?)`,
		mtDirectBlocked, fix.project.ID, "repo-k", "main", directFrozen.ID, directFrozen.ID,
		"artel/mr/"+mtDirectBlocked, `["`+fix.mtAssembling+`"]`, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed direct merge_train_items: %v", err)
	}
	if directStates, err := s.ListDirectRequests(ctx, fix.project.ID); err != nil || len(directStates) != 0 {
		t.Fatalf("frozen legacy direct todo request must be excluded from ListDirectRequests: states=%+v err=%v", directStates, err)
	}
	if _, started, err := s.StartDirectRequest(ctx, directFrozen.ID); err != nil || started {
		t.Fatalf("frozen legacy direct todo request must fail closed on StartDirectRequest: started=%v err=%v", started, err)
	}
	if openWork, err := s.HasOpenAutonomousWork(ctx, fix.project.ID); err != nil || openWork {
		t.Fatalf("frozen legacy direct todo request must not deadlock HasOpenAutonomousWork/update-binding: open=%v err=%v", openWork, err)
	}
}

func assertLegacyDeliveryStageAndNonDeadlock(t *testing.T, s *Store, fix legacyDeliveryFixture, now time.Time) {
	t.Helper()
	ctx := t.Context()
	nowStr := now.Format(time.RFC3339Nano)
	assertLegacyFrozenDirectAndBindingNonDeadlock(t, s, fix, now)

	// Fresh project with only an unfinished legacy merge_train_items row (state='assembling') must NOT block HasOpenAutonomousWork.
	pFree, _ := seedAt(t, s, filepath.Join(t.TempDir(), "legacy-free-repo"))
	doneFree := mustCreateWorkRequest(t, s, pFree.ID, "Done request with legacy assembling MR")
	closeLegacyWorkRequest(t, s, pFree, doneFree, strings.Repeat("b", 40), now)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,state,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,'assembling',?,?,?)`,
		uuid.NewV4().String(), pFree.ID, "repo-free", "main", doneFree.ID, doneFree.ID, "artel/mr/free", nowStr, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	openWork, err := s.HasOpenAutonomousWork(ctx, pFree.ID)
	if err != nil || openWork {
		t.Fatalf("legacy assembling merge_train_items must not deadlock HasOpenAutonomousWork/update-binding: open=%v err=%v", openWork, err)
	}

	// 2. Unfinished assembling merge_train_items must NOT consume project execution slots (max_concurrent=1),
	// while a real unblocked open request still triggers HasOpenAutonomousWork == true.
	freshReq := mustCreateWorkRequest(t, s, fix.project.ID, "Fresh request alongside legacy assembling MR")
	if openWork, err := s.HasOpenAutonomousWork(ctx, fix.project.ID); err != nil || !openWork {
		t.Fatalf("ordinary unblocked open request must still report HasOpenAutonomousWork=true: open=%v err=%v", openWork, err)
	}
	work, err := s.ClaimProjectWork(ctx, fix.project.ID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.RequestID != freshReq.ID {
		t.Fatalf("expected fresh request %s claimed despite legacy assembling merge_train_items, got work=%+v err=%v", freshReq.ID, work, err)
	}
	assertLegacyFlowConfirmDeliveryStage(t, s, fix, now)
}

func assertLegacyFlowConfirmDeliveryStage(t *testing.T, s *Store, fix legacyDeliveryFixture, now time.Time) {
	t.Helper()
	ctx := t.Context()
	// Also verify a completed request with a historical merged merge_train_items
	// row stays non-delivered on Kanban until owner flow confirmation.
	doneMerged := mustCreateWorkRequest(t, s, fix.project.ID, "Done request with legacy merged MR")
	doneMergedRev := strings.Repeat("f", 40)
	closeLegacyWorkRequest(t, s, fix.project, doneMerged, doneMergedRev, now)
	nowStr := now.Format(time.RFC3339Nano)
	mtMergedID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,source_request_revision,merged_revision,state,depends_on_json,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,?,?,'merged','[]',?,?,?)`,
		mtMergedID, fix.project.ID, "repo-k", "main", doneMerged.ID, doneMerged.ID,
		"artel/mr/"+mtMergedID, doneMergedRev, strings.Repeat("9", 40), nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed merged merge_train_items: %v", err)
	}

	// 3. Linked historical succeeded delivery_unit_deliveries and merged
	// merge_train_items MUST NOT mark done requests delivered; only flow_units owner_confirm_done does.
	kbBefore, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: fix.project.ID, Closed: ClosedFilterRecent, Limit: 50, AsOf: now})
	if err != nil {
		t.Fatalf("KanbanTasks before confirm: %v", err)
	}
	for _, it := range kbBefore.Tasks {
		if (it.RequestID == fix.doneReq.ID || it.RequestID == doneMerged.ID) && it.DeliveryStage == domain.KanbanDeliveryStageDelivered {
			t.Fatalf("legacy delivery_unit_deliveries / merge_train_items must not mark done request delivered: %+v", it)
		}
	}
	var unitID string
	if err := s.db.QueryRowContext(ctx, "SELECT id FROM flow_units WHERE current_request_id=?", fix.doneReq.ID).Scan(&unitID); err != nil {
		t.Fatalf("lookup flow unit for doneReq: %v", err)
	}
	if _, err := s.ConfirmFlowDelivery(ctx, unitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID:      fix.doneReq.ID,
		Revision:       fix.doneRev,
		DeliveredAt:    now.Format(time.RFC3339Nano),
		TargetBranch:   "main",
		TargetRevision: strings.Repeat("c", 40),
	}); err != nil {
		t.Fatalf("ConfirmFlowDelivery: %v", err)
	}
	kbAfter, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: fix.project.ID, Closed: ClosedFilterRecent, Limit: 50, AsOf: now})
	if err != nil {
		t.Fatalf("KanbanTasks after confirm: %v", err)
	}
	foundDelivered := false
	for _, it := range kbAfter.Tasks {
		if it.RequestID == fix.doneReq.ID && it.DeliveryStage == domain.KanbanDeliveryStageDelivered {
			foundDelivered = true
		}
	}
	if !foundDelivered {
		t.Fatalf("expected doneReq %s delivery_stage=delivered after flow confirm", fix.doneReq.ID)
	}
}

// TestLegacyV49UnfinishedMergeTrainAndDeliveryGroupsPolicy verifies the
// explicit non-destructive policy for existing v49 databases containing
// unfinished merge_train_items and delivery_groups rows after pruning both
// contours: rows remain intact on disk, dependent todo requests fail closed
// rather than starting on the wrong base, legacy assembling/verifying items do
// not deadlock active slots or update-binding, and delivery_stage=delivered
// relies strictly on flow_units owner_confirm_done.
func TestLegacyV49UnfinishedMergeTrainAndDeliveryGroupsPolicy(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "legacy-mt-dg-v49.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.acpClock = func() time.Time { return now }
	fix := seedLegacyUnfinishedDeliveryFixture(t, s, now)
	beforeMT := dumpTableRows(t, s.db, "SELECT id,state,depends_on_json FROM merge_train_items ORDER BY id")
	beforeDG := dumpTableRows(t, s.db, "SELECT id,decision_state,source_project_root,source_repo_common_dir FROM delivery_groups ORDER BY id")
	beforeDGM := dumpTableRows(t, s.db, "SELECT group_id,request_id,review_required FROM delivery_group_members ORDER BY group_id,request_id")
	beforeDUD := dumpTableRows(t, s.db, "SELECT unit_id,action,state FROM delivery_unit_deliveries ORDER BY id")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen v49 db with unfinished merge_train/delivery_groups: %v", err)
	}
	defer func() { _ = s2.Close() }()
	s2.acpClock = func() time.Time { return now }
	if err := s2.RecoverACP(t.Context()); err != nil {
		t.Fatalf("RecoverACP on v49 db with unfinished merge_train/delivery_groups: %v", err)
	}
	assertLegacyBlockedTodoCannotStart(t, s2, fix)
	assertLegacyFrozenNotQueuedInProjections(t, s2, fix, now)
	assertLegacyDeliveryStageAndNonDeadlock(t, s2, fix, now)

	// Historical rows must survive reopen, RecoverACP, and live operations untouched.
	afterMT := dumpTableRows(t, s2.db, "SELECT id,state,depends_on_json FROM merge_train_items WHERE id IN ('"+fix.mtAssembling+"','"+fix.mtBlocked+"') ORDER BY id")
	afterDG := dumpTableRows(t, s2.db, "SELECT id,decision_state,source_project_root,source_repo_common_dir FROM delivery_groups ORDER BY id")
	afterDGM := dumpTableRows(t, s2.db, "SELECT group_id,request_id,review_required FROM delivery_group_members ORDER BY group_id,request_id")
	afterDUD := dumpTableRows(t, s2.db, "SELECT unit_id,action,state FROM delivery_unit_deliveries ORDER BY id")
	if !bytes.Equal(beforeMT, afterMT) {
		t.Fatalf("legacy merge_train_items mutated:\nbefore=%s\nafter=%s", beforeMT, afterMT)
	}
	if !bytes.Equal(beforeDG, afterDG) {
		t.Fatalf("legacy delivery_groups mutated:\nbefore=%s\nafter=%s", beforeDG, afterDG)
	}
	if !bytes.Equal(beforeDGM, afterDGM) {
		t.Fatalf("legacy delivery_group_members mutated:\nbefore=%s\nafter=%s", beforeDGM, afterDGM)
	}
	if !bytes.Equal(beforeDUD, afterDUD) {
		t.Fatalf("legacy delivery_unit_deliveries mutated:\nbefore=%s\nafter=%s", beforeDUD, afterDUD)
	}
}

// TestLegacyFrozenResearchOverviewAndPeerCapacityPolicy verifies that
// permanently frozen legacy merge-train todo requests:
//  1. cannot be claimed by request_research scheduling or re-enqueued via retry,
//     and do not deadlock HasOpenAutonomousWork while queued (active setup/running
//     operations remain protected);
//  2. do not displace older runnable requests in Overview(QueueLimit=1);
//  3. do not constrain sibling project capacity on a shared former repository root.
func TestLegacyFrozenResearchOverviewAndPeerCapacityPolicy(t *testing.T) {
	now := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339Nano)
	s := openTest(t)
	s.acpClock = func() time.Time { return now }
	ctx := t.Context()

	sharedRoot := filepath.Join(t.TempDir(), "shared-repo")
	projB, _ := seedAt(t, s, sharedRoot)
	predReq := mustCreateWorkRequest(t, s, projB.ID, "Legacy predecessor on projB")
	closeLegacyWorkRequest(t, s, projB, predReq, strings.Repeat("a", 40), now)

	// Older runnable request on projB vs newer frozen plan-approval request with queued research.
	runnableOlder := mustCreateWorkRequest(t, s, projB.ID, "Older runnable todo")
	frozenResearch := mustCreatePlanApprovalRequest(t, s, projB.ID, "Newer frozen plan-approval todo")
	mtPred, mtFrozen := uuid.NewV4().String(), uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO merge_train_items(
		id,project_id,repo_queue_key,target_branch,initial_request_id,current_request_id,
		delivery_branch,state,depends_on_json,enqueued_at,created_at,updated_at
	) VALUES(?,?,?,?,?,?,?,'assembling','[]',?,?,?),(?,?,?,?,?,?,?,'waiting_dependency',?,?,?,?)`,
		mtPred, projB.ID, "repo-s", "main", predReq.ID, predReq.ID, "artel/mr/"+mtPred, nowStr, nowStr, nowStr,
		mtFrozen, projB.ID, "repo-s", "main", frozenResearch.ID, frozenResearch.ID, "artel/mr/"+mtFrozen, `["`+mtPred+`"]`, nowStr, nowStr, nowStr,
	); err != nil {
		t.Fatalf("seed merge_train_items: %v", err)
	}

	// Overview(QueueLimit=1) must return runnableOlder, not the newer frozen request.
	ov, err := s.Overview(ctx, OverviewQuery{AsOf: now, QueueLimit: 1, Closed: ClosedFilterRecent})
	if err != nil {
		t.Fatalf("Overview(QueueLimit=1): %v", err)
	}
	if len(ov.QueuedRequests) != 1 || ov.QueuedRequests[0].ID != runnableOlder.ID {
		t.Fatalf("expected Overview(QueueLimit=1) to return only runnableOlder %s, got %+v", runnableOlder.ID, ov.QueuedRequests)
	}

	// Close runnableOlder so projB has ONLY frozenResearch (with queued request_research).
	closeLegacyWorkRequest(t, s, projB, runnableOlder, strings.Repeat("b", 40), now)
	if work, err := s.ClaimProjectWork(ctx, projB.ID, ProjectWorkClaimOptions{MaxConcurrent: 4}); err != nil || work != nil {
		t.Fatalf("frozen legacy todo request_research must not be claimed, got work=%+v err=%v", work, err)
	}
	if openWork, err := s.HasOpenAutonomousWork(ctx, projB.ID); err != nil || openWork {
		t.Fatalf("queued request_research for frozen legacy todo must not deadlock HasOpenAutonomousWork: open=%v err=%v", openWork, err)
	}
	// Active running background_operation must still block HasOpenAutonomousWork.
	if _, err := s.db.ExecContext(ctx, "UPDATE background_operations SET state='running' WHERE project_id=?", projB.ID); err != nil {
		t.Fatal(err)
	}
	if openWork, err := s.HasOpenAutonomousWork(ctx, projB.ID); err != nil || !openWork {
		t.Fatalf("active running background_operation must still block HasOpenAutonomousWork: open=%v err=%v", openWork, err)
	}
	// Mark research_blocked and confirm RetryRequestResearch rejects frozen todo.
	if _, err := s.db.ExecContext(ctx, "UPDATE background_operations SET state='failed' WHERE project_id=?", projB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE request_research_attempts SET active=0 WHERE request_id=?", frozenResearch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.plan_approval.status','research_blocked') WHERE id=?`, frozenResearch.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRequestResearch(ctx, frozenResearch.ID, uuid.NewV4().String(), RetryRequestResearchInput{Note: "retry"}); !domainErrCode(err, "conflict") || !strings.Contains(err.Error(), "permanently frozen") {
		t.Fatalf("RetryRequestResearch on frozen legacy todo must fail closed with conflict, got %v", err)
	}
	assertFrozenPeerDoesNotCapSiblingRepo(t, s, projB, sharedRoot)
}

func assertFrozenPeerDoesNotCapSiblingRepo(t *testing.T, s *Store, projB domain.Project, sharedRoot string) {
	t.Helper()
	ctx := t.Context()
	// Move projB's root away while leaving frozenResearch's unpinned queue workspace at sharedRoot,
	// then register projA on sharedRoot. With projB max_concurrent=1 and projA max_concurrent=2,
	// projA must still get 2 concurrent slots on sharedRoot.
	otherRoot := filepath.Join(t.TempDir(), "moved-projB")
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET root_path=?, record=json_set(record,'$.root_path',?) WHERE id=?`, otherRoot, otherRoot, projB.ID); err != nil {
		t.Fatal(err)
	}
	projA, _ := seedAt(t, s, sharedRoot)
	reqA1 := mustCreateWorkRequest(t, s, projA.ID, "projA req 1")
	reqA2 := mustCreateWorkRequest(t, s, projA.ID, "projA req 2")
	opts := ProjectWorkClaimOptions{
		MaxConcurrent: 2,
		ProjectLimits: map[string]int{projA.ID: 2, projB.ID: 1},
		ProjectRepoDirs: map[string]string{
			projA.ID: filepath.Join(sharedRoot, ".git"),
			projB.ID: filepath.Join(otherRoot, ".git"),
		},
		WorkspaceRepoDirs: map[string]string{
			sharedRoot: filepath.Join(sharedRoot, ".git"),
			otherRoot:  filepath.Join(otherRoot, ".git"),
		},
	}
	w1, err := s.ClaimProjectWork(ctx, projA.ID, opts)
	if err != nil || w1 == nil || w1.Assignment == nil || w1.Assignment.RequestID != reqA1.ID {
		t.Fatalf("first projA claim failed: w1=%+v err=%v", w1, err)
	}
	w2, err := s.ClaimProjectWork(ctx, projA.ID, opts)
	if err != nil || w2 == nil || w2.Assignment == nil || w2.Assignment.RequestID != reqA2.ID {
		t.Fatalf("frozen legacy todo on moved projB must not cap projA sibling capacity to 1: w2=%+v err=%v", w2, err)
	}
}

// TestRequestPinnedBasePrefersPersistedWorkspaceForPlanReapproval verifies
// that RequestPinnedBase returns the persisted request_workspaces base_revision
// for an already-bound request (so plan reapproval on an in_progress legacy
// dependent request researches the predecessor-aware workspace base rather than
// the older creation-time pin), while still prioritizing continuation pins and
// falling back to creation-time pins before workspace binding.
func TestRequestPinnedBasePrefersPersistedWorkspaceForPlanReapproval(t *testing.T) {
	now := time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC)
	s := openTest(t)
	s.acpClock = func() time.Time { return now }
	ctx := t.Context()

	root := filepath.Join(t.TempDir(), "repo-reapprove")
	proj, _ := seedAt(t, s, root)
	commonDir := filepath.Join(root, ".git")
	revA := strings.Repeat("a", 40)
	revB := strings.Repeat("b", 40)

	res, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    proj.ID,
		Goal:         "Legacy dependent request started on merged predecessor base",
		ExpectedHead: revA,
	}, &RequestCommitGuard{
		VerifiedCreateBase: &VerifiedCreateBase{
			ProjectID:     proj.ID,
			ProjectRoot:   proj.RootPath,
			BaseRevision:  revA,
			RepoCommonDir: commonDir,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	// Before workspace binding, creation-time pin A is returned.
	gotRev, gotDir, pinned, err := s.RequestPinnedBase(ctx, req.ID)
	if err != nil || !pinned || gotRev != revA || gotDir != commonDir {
		t.Fatalf("before bind: got (%q,%q,%v,%v), want (%q,%q,true,nil)", gotRev, gotDir, pinned, err, revA, commonDir)
	}
	// Once bound on predecessor-merged base B, RequestPinnedBase returns B.
	if _, _, err := s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: commonDir,
		BaseRevision:  revB,
		Branch:        RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath:  filepath.Join(t.TempDir(), "wt-reapprove"),
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatal(err)
	}
	gotRev, gotDir, pinned, err = s.RequestPinnedBase(ctx, req.ID)
	if err != nil || !pinned || gotRev != revB || gotDir != commonDir {
		t.Fatalf("after bind: got (%q,%q,%v,%v), want (%q,%q,true,nil)", gotRev, gotDir, pinned, err, revB, commonDir)
	}
}
