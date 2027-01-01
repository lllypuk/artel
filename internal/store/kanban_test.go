package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func createKanbanTestProject(t *testing.T, s *Store, name, rootPath string, archived bool) string {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	id := uuid.NewV4().String()
	proj := domain.Project{
		ID: id, Name: name, RootPath: rootPath, Archived: archived,
		ReviewMode: domain.ReviewModeCoordinator, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
	raw, err := json.Marshal(proj)
	if err != nil {
		t.Fatal(err)
	}
	archInt := 0
	if archived {
		archInt = 1
	}
	if _, err := s.db.ExecContext(t.Context(),
		`INSERT INTO projects(id,root_path,archived,review_mode,record) VALUES(?,?,?,?,?)`,
		id, rootPath, archInt, string(domain.ReviewModeCoordinator), string(raw)); err != nil {
		t.Fatal(err)
	}
	return id
}

func createKanbanRequest(t *testing.T, b *reviewStoreBoard, goal string) string {
	t.Helper()
	res := b.mutate("", domain.RequestOwner, "", "create", RequestInput{ProjectID: b.projectID, Goal: goal})
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func finishKanbanRequestDone(t *testing.T, b *reviewStoreBoard, reqID string) string {
	t.Helper()
	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{})
	rev := strings.Repeat("a", 40)
	card := b.addDoneCard(reqID, rev)
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{
		Revision: rev, Verification: "go test", Summary: "done",
	})
	return card.ID
}

func findKanbanTask(t *testing.T, tasks []KanbanTaskItem, id string) KanbanTaskItem {
	t.Helper()
	for _, item := range tasks {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("kanban task %s not found in %d items", id, len(tasks))
	return KanbanTaskItem{}
}

var kanbanCardStageMatrix = []struct {
	raw       string
	wantBoard string
	wantDet   string
	unknown   bool
}{
	{"planned", "waiting", "planned", false},
	{"development", "development", "development", false},
	{"review", "review", "review", false},
	{"testing", "testing", "testing", false},
	{"pull_request", "delivery", "pull_request", false},
	{"release", "delivery", "release", false},
	{"done", "done", "done", false},
	{"custom_legacy", "unknown", "custom_legacy", true},
}

func seedStageMatrixRequest(t *testing.T, b *reviewStoreBoard, now time.Time) (reqID, devClaim string, cardIDs map[string]string) {
	t.Helper()
	ctx := t.Context()
	reqID = createKanbanRequest(t, b, "Stage matrix request")
	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{})
	cardIDs = make(map[string]string, len(kanbanCardStageMatrix))
	for _, cs := range kanbanCardStageMatrix {
		cid := b.addCard(reqID, "Card "+cs.raw).ID
		cardIDs[cs.raw] = cid
		if cs.raw != "planned" {
			if _, err := b.s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.state',?) WHERE id=?`, cs.raw, cid); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := b.s.db.ExecContext(ctx,
		`UPDATE request_cards SET record=json_set(record,'$.depends_on',json(?)) WHERE id=?`,
		`["`+cardIDs["development"]+`"]`, cardIDs["planned"]); err != nil {
		t.Fatal(err)
	}
	insertKanbanReview(t, b.s, reqID, "t1", "run1", domain.RequestReviewRunning, now.Add(-5*time.Second))
	if _, err := b.s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?`, reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	devClaim = uuid.NewV4().String()
	obsAt := now.Add(-3 * time.Second).Format(time.RFC3339Nano)
	claimedAt := now.Add(-10 * time.Second).Format(time.RFC3339Nano)
	if _, err := b.s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running', claim=? WHERE request_id=? AND participant=?`, devClaim, reqID, cardIDs["development"]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,adapter,configured_model,activity_kind,activity_status,activity_observed_at)
		 VALUES(?,?,?,?,?,'open','running',?,?,?,?,?,?)`,
		devClaim, b.projectID, reqID, cardIDs["development"], "developer", claimedAt, "codex", "gpt-5", "edit", "in_progress", obsAt); err != nil {
		t.Fatal(err)
	}
	// Stale closed turn for planned card and mismatched-participant open turn for testing card (neither may attach activity).
	if _, err := b.s.db.ExecContext(ctx,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,ended_at,outcome,activity_kind,activity_status,activity_observed_at)
		 VALUES(?,?,?,?,?,'closed','running',?,?,'completed',?,?,?)`,
		uuid.NewV4().String(), b.projectID, reqID, cardIDs["planned"], "developer", claimedAt, obsAt, "execute", "completed", obsAt); err != nil {
		t.Fatal(err)
	}
	testClaim := uuid.NewV4().String()
	if _, err := b.s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running', claim=? WHERE request_id=? AND participant=?`, testClaim, reqID, cardIDs["testing"]); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,activity_kind,activity_status,activity_observed_at)
		 VALUES(?,?,?,?,?,'open','running',?,?,?,?)`,
		testClaim, b.projectID, reqID, cardIDs["review"], "developer", claimedAt, "search", "in_progress", obsAt); err != nil {
		t.Fatal(err)
	}
	return reqID, devClaim, cardIDs
}

func insertKanbanReview(t *testing.T, s *Store, reqID, taskName, runName string, state domain.RequestReviewState, createdAt time.Time) {
	t.Helper()
	revID := uuid.NewV4().String()
	revSHA := strings.Repeat("b", 40)
	revRec, _ := json.Marshal(domain.RequestReview{
		ID: revID, RequestID: reqID, Round: 1, Profile: "hybrid",
		State: state, CreatedAt: createdAt.Format(time.RFC3339Nano),
	})
	claim := ""
	if state == domain.RequestReviewRunning {
		claim = uuid.NewV4().String()
	}
	if _, err := s.db.ExecContext(t.Context(),
		`INSERT INTO request_reviews(id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,record)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		revID, reqID, 1, 1, taskName, runName, "hybrid", string(state), revSHA, revSHA, "[]", "go test", "", claim, string(revRec)); err != nil {
		t.Fatal(err)
	}
}

func TestKanbanTasksStageMappingDependenciesAndActivityBinding(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	ctx := t.Context()
	now := time.Date(2026, 12, 20, 12, 0, 10, 0, time.UTC)

	_, devClaim, cardIDs := seedStageMatrixRequest(t, b, now)
	reqTodo := createKanbanRequest(t, b, "Cardless todo")
	reqCardlessRev := createKanbanRequest(t, b, "Cardless active review")
	b.mutate(reqCardlessRev, domain.Coordinator, "", "start", RequestInput{})
	insertKanbanReview(t, b.s, reqCardlessRev, "t2", "run2", domain.RequestReviewPending, now.Add(-10*time.Second))

	reqExt := createKanbanRequest(t, b, "Externally closed cardless")
	if _, err := b.s.db.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.state','closed_external') WHERE id=?`, reqExt); err != nil {
		t.Fatal(err)
	}
	reqExtWithCard := createKanbanRequest(t, b, "Externally closed with card")
	b.mutate(reqExtWithCard, domain.Coordinator, "", "start", RequestInput{})
	extCard := b.addCard(reqExtWithCard, "Card on external close")
	if _, err := b.s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.state','development') WHERE id=?`, extCard.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.state','closed_external') WHERE id=?`, reqExtWithCard); err != nil {
		t.Fatal(err)
	}
	reqUnk := createKanbanRequest(t, b, "Unknown state request")
	if _, err := b.s.db.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.state','mystery_state') WHERE id=?`, reqUnk); err != nil {
		t.Fatal(err)
	}

	// Coordinator running on a request with a review card: coordinator appears only in RequestRunning, never on developer Running.
	reqCoordRun := createKanbanRequest(t, b, "Coordinator running while card in review")
	b.mutate(reqCoordRun, domain.Coordinator, "", "start", RequestInput{})
	coordCard := b.addCard(reqCoordRun, "Card in review")
	if _, err := b.s.db.ExecContext(ctx, `UPDATE request_cards SET record=json_set(record,'$.state','review') WHERE id=?`, coordCard.ID); err != nil {
		t.Fatal(err)
	}
	coordClaim := uuid.NewV4().String()
	if _, err := b.s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running', claim=? WHERE request_id=? AND participant=?`, coordClaim, reqCoordRun, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx,
		`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,activity_kind,activity_status,activity_observed_at)
		 VALUES(?,?,?,?,?,'open','running',?,?,?,?)`,
		coordClaim, b.projectID, reqCoordRun, domain.Coordinator, domain.Coordinator,
		now.Add(-8*time.Second).Format(time.RFC3339Nano), "read", "in_progress", now.Add(-2*time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// Project filter isolates active projects and excludes archived projects.
	p2 := createKanbanTestProject(t, b.s, "Project Two", t.TempDir(), false)
	createKanbanTestProject(t, b.s, "Archived Project", t.TempDir(), true)
	reqP2 := mustCreateWorkRequest(t, b.s, p2, "Other project request")

	rep, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range rep.Tasks {
		if item.ProjectID != b.projectID || item.RequestID == reqP2.ID {
			t.Fatalf("project filter leaked cross-project item: %+v", item)
		}
	}
	assertStageMatrixAndActivity(t, rep.Tasks, devClaim, cardIDs, coordCard.ID, coordClaim, extCard.ID)
	assertSingleCardlessTask(t, rep.Tasks, reqTodo, "waiting", "todo", false, false)
	assertSingleCardlessTask(t, rep.Tasks, reqCardlessRev, "review", "request_review", false, false)
	assertSingleCardlessTask(t, rep.Tasks, reqExt, "closed_external", "closed_external", true, false)
	assertSingleCardlessTask(t, rep.Tasks, reqUnk, "unknown", "mystery_state", false, true)
}

func assertStageMatrixAndActivity(t *testing.T, tasks []KanbanTaskItem, devClaim string, cardIDs map[string]string, coordCardID, coordClaim, extCardID string) {
	t.Helper()
	for _, cs := range kanbanCardStageMatrix {
		item := findKanbanTask(t, tasks, "card:"+cardIDs[cs.raw])
		if item.BoardStage != cs.wantBoard || item.StageDetail != cs.wantDet || item.UnknownStage != cs.unknown {
			t.Fatalf("card %s stage=(%q,%q,unk=%v), want (%q,%q,unk=%v)", cs.raw, item.BoardStage, item.StageDetail, item.UnknownStage, cs.wantBoard, cs.wantDet, cs.unknown)
		}
		if item.ActiveReview == nil || !item.RequestBlocked {
			t.Fatalf("card %s expected request review/blocker, got %+v", cs.raw, item)
		}
	}
	assertKanbanActivityBinding(t, tasks, devClaim, cardIDs, coordCardID, coordClaim, extCardID)
}

func assertKanbanActivityBinding(t *testing.T, tasks []KanbanTaskItem, devClaim string, cardIDs map[string]string, coordCardID, coordClaim, extCardID string) {
	t.Helper()
	devTask := findKanbanTask(t, tasks, "card:"+cardIDs["development"])
	if devTask.Running == nil || devTask.Running.ClaimID != devClaim || devTask.Running.LastActivity == nil ||
		devTask.Running.LastActivity.Kind != "edit" || devTask.Running.LastActivity.Status != "in_progress" || devTask.Running.LastActivity.AgeMS != 3000 {
		t.Fatalf("expected 3A activity on matched development turn, got %+v", devTask.Running)
	}
	plannedTask := findKanbanTask(t, tasks, "card:"+cardIDs["planned"])
	if plannedTask.Running != nil || plannedTask.WaitReason != "card_dependency" ||
		len(plannedTask.CardDependencies) != 1 || plannedTask.CardDependencies[0].Satisfied {
		t.Fatalf("expected planned card to have unsatisfied card_dependency and no stale running activity, got %+v", plannedTask)
	}
	testingTask := findKanbanTask(t, tasks, "card:"+cardIDs["testing"])
	if testingTask.Running == nil || testingTask.Running.LastActivity != nil {
		t.Fatalf("mismatched turn participant must NOT attach 3A activity: %+v", testingTask.Running)
	}
	assertCoordAndExternalCards(t, tasks, coordCardID, coordClaim, extCardID)
}

func assertCoordAndExternalCards(t *testing.T, tasks []KanbanTaskItem, coordCardID, coordClaim, extCardID string) {
	t.Helper()
	coordCardTask := findKanbanTask(t, tasks, "card:"+coordCardID)
	if coordCardTask.Running != nil || coordCardTask.RequestRunning == nil ||
		coordCardTask.RequestRunning.ClaimID != coordClaim || coordCardTask.RequestRunning.LastActivity == nil ||
		coordCardTask.RequestRunning.LastActivity.Kind != "read" || coordCardTask.RequestRunning.LastActivity.AgeMS != 2000 {
		t.Fatalf("expected coordinator turn in RequestRunning only, got running=%+v reqRunning=%+v", coordCardTask.Running, coordCardTask.RequestRunning)
	}
	extCardTask := findKanbanTask(t, tasks, "card:"+extCardID)
	if extCardTask.BoardStage != domain.RequestClosedExternal || !extCardTask.ClosedExternal || extCardTask.StageDetail != "development" {
		t.Fatalf("card on closed_external request must be marked closed_external preserving card stage: %+v", extCardTask)
	}
}

func assertSingleCardlessTask(t *testing.T, tasks []KanbanTaskItem, reqID, wantBoard, wantDet string, closedExt, unk bool) {
	t.Helper()
	count := 0
	var got KanbanTaskItem
	for _, item := range tasks {
		if item.RequestID == reqID {
			count++
			got = item
		}
	}
	if count != 1 || got.Kind != "request" || got.CardID != nil ||
		got.BoardStage != wantBoard || got.StageDetail != wantDet ||
		got.ClosedExternal != closedExt || got.UnknownStage != unk {
		t.Fatalf("cardless request %s: count=%d got=(kind=%s stage=%s/%s ext=%v unk=%v)",
			reqID, count, got.Kind, got.BoardStage, got.StageDetail, got.ClosedExternal, got.UnknownStage)
	}
}

func walkKanbanTaskPages(t *testing.T, s *Store, q KanbanTasksQuery) (seen map[string]bool, order []string) {
	t.Helper()
	seen = make(map[string]bool)
	for {
		rep, err := s.KanbanTasks(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range rep.Tasks {
			if seen[item.ID] {
				t.Fatalf("duplicate task across pages: %s", item.ID)
			}
			seen[item.ID] = true
			order = append(order, item.RequestID+":"+item.Kind)
		}
		if !rep.Truncated {
			return seen, order
		}
		q.After = rep.NextAfter
	}
}

func TestKanbanPaginationBoundariesFiltersAndByteBudget(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	p2 := createKanbanTestProject(t, b.s, "Second Project", t.TempDir(), false)
	mustCreateWorkRequest(t, b.s, p2, "Other project request")

	reqClosed := createKanbanRequest(t, b, "Closed tier2")
	finishKanbanRequestDone(t, b, reqClosed)
	reqCardless := createKanbanRequest(t, b, "Cardless open")
	reqMulti := createKanbanRequest(t, b, "Multi card open")
	b.mutate(reqMulti, domain.Coordinator, "", "start", RequestInput{})
	for i := range 4 {
		b.addCard(reqMulti, "Card "+string(rune('1'+i)))
	}

	seenTasks, order := walkKanbanTaskPages(t, b.s, KanbanTasksQuery{ProjectID: b.projectID, Limit: 2})
	if len(seenTasks) != 6 || order[len(order)-1] != reqClosed+":card" || !seenTasks["req:"+reqCardless] {
		t.Fatalf("tasks pagination mismatch across multi-card/cardless/tier2: seen=%d order=%v", len(seenTasks), order)
	}
	seenBudgetTasks, _ := walkKanbanTaskPages(t, b.s, KanbanTasksQuery{ProjectID: b.projectID, Limit: 50, maxBytes: 1200})
	if len(seenBudgetTasks) != 6 {
		t.Fatalf("byte-budget tasks pagination lost items: got=%d want=6", len(seenBudgetTasks))
	}
}

func seedBlockedAndAskedExternallyClosedWork(t *testing.T, b *reviewStoreBoard) string {
	t.Helper()
	ctx := t.Context()
	reqA := createKanbanRequest(t, b, "Externally closed live attention check")
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.RequestID != reqA {
		t.Fatalf("claim reqA: claim=%+v err=%v", claim, err)
	}
	if err := b.s.StartACPPrompt(ctx, claim, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatalf("start prompt reqA: %v", err)
	}
	b.mutate(reqA, domain.Coordinator, "", "start", RequestInput{})
	if err := b.s.FinishACP(ctx, claim, "manual follow-up needed"); err != nil {
		t.Fatalf("block reqA: %v", err)
	}
	b.mutate(reqA, domain.Coordinator, "", "ask", RequestInput{
		Question:       "Which option?",
		Scope:          "scope",
		Options:        []string{"A", "B"},
		Recommendation: "A",
	})
	blockEventID := latestWorkBlockedEventID(t, b.s, reqA)
	rev := strings.Repeat("c", 40)
	if _, err := b.s.RecordExternalCompletion(ctx, reqA, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: rev}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.CloseExternalRequest(ctx, reqA, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "Closed outside Artel", Revision: rev, BlockEventID: blockEventID,
	}); err != nil {
		t.Fatal(err)
	}
	return reqA
}

func TestKanbanExternalClosureSuppressesLiveAttention(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()
	reqA := seedBlockedAndAskedExternallyClosedWork(t, b)

	tRep, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gotTask := findKanbanTask(t, tRep.Tasks, "req:"+reqA)
	if !gotTask.ClosedExternal || gotTask.BoardStage != domain.RequestClosedExternal ||
		gotTask.Blocked != nil || gotTask.RequestBlocked || gotTask.OpenQuestions != 0 || gotTask.Queued != nil {
		t.Fatalf("closed_external leaked live blocker/question into Kanban task: %+v", gotTask)
	}
}

func latestWorkBlockedEventID(t *testing.T, s *Store, reqID string) string {
	t.Helper()
	events, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events.Events) - 1; i >= 0; i-- {
		if events.Events[i].Kind == domain.RequestEventWorkBlocked {
			return events.Events[i].EventID
		}
	}
	t.Fatalf("missing work_blocked event for %s: %+v", reqID, events.Events)
	return ""
}

func assertOverviewKanbanMetricsQueuedParity(t *testing.T, s *Store, projectID, reqID, cardID string, wantCardQueued bool, label string) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	ov, err := s.Overview(ctx, OverviewQuery{AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projectID, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	rm, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: now}})
	if err != nil {
		t.Fatal(err)
	}
	item := findKanbanTask(t, kb.Tasks, "card:"+cardID)
	gotKB := item.Queued != nil
	gotMetrics := false
	for _, q := range rm.Live.Queued {
		if q.Participant == cardID {
			gotMetrics = true
		}
	}
	if gotKB != wantCardQueued || gotMetrics != wantCardQueued {
		t.Fatalf("%s: queued parity mismatch kanban=%v metrics=%v want=%v (kanban=%+v metrics.queued=%+v)",
			label, gotKB, gotMetrics, wantCardQueued, item.Queued, rm.Live.Queued)
	}
	// When card is queued and request has no coordinator queued ahead of it, overview also agrees.
	for _, open := range ov.OpenRequests {
		if open.ID == reqID {
			if wantCardQueued && open.Queued == nil && open.Running == nil && open.ActiveReview == nil && open.ActiveBlockers == 0 {
				t.Fatalf("%s: overview open request missed queued work: %+v", label, open)
			}
			if !wantCardQueued && open.Queued != nil && open.Queued.Participant == cardID {
				t.Fatalf("%s: overview erroneously queued %s: %+v", label, cardID, open.Queued)
			}
		}
	}
}

func mustAddCardJSON(t *testing.T, b *reviewStoreBoard, reqID, title string, deps ...string) domain.RequestCard {
	t.Helper()
	var c domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: title, DependsOn: deps}).Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func mustConsumeCoordinatorWake(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), `UPDATE acp_assignments SET consumed=wake WHERE request_id=? AND participant='coordinator'`, reqID); err != nil {
		t.Fatal(err)
	}
}

func mustKanbanTask(t *testing.T, s *Store, projectID, cardID string) KanbanTaskItem {
	t.Helper()
	kb, err := s.KanbanTasks(t.Context(), KanbanTasksQuery{ProjectID: projectID})
	if err != nil {
		t.Fatal(err)
	}
	return findKanbanTask(t, kb.Tasks, "card:"+cardID)
}

func assertReviewFlowSteps1To4(t *testing.T, b *reviewStoreBoard, reqID string, cA, cB domain.RequestCard) (shaA2 string) {
	t.Helper()
	// Step 1: A planned, B waiting on unaccepted A.
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqID, cA.ID, true, "A planned")
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqID, cB.ID, false, "B waiting on A")
	taskB1 := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if taskB1.WaitReason != "card_dependency" || len(taskB1.CardDependencies) != 1 || taskB1.CardDependencies[0].Satisfied ||
		taskB1.ResponsibleRole != "developer" || taskB1.Running != nil {
		t.Fatalf("unexpected B waiting state: %+v", taskB1)
	}

	// Step 2: A submits shaA1 -> pending_review r1, coordinator responsible, NOT observed activity.
	shaA1 := strings.Repeat("a", 40)
	b.mutate(reqID, cA.ID, cA.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, cA.ID, cA.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA1})
	mustConsumeCoordinatorWake(t, b.s, reqID)
	taskA2 := mustKanbanTask(t, b.s, b.projectID, cA.ID)
	if taskA2.CardReviewStatus != domain.CardReviewStatusPendingReview || taskA2.CardReviewRound != 1 ||
		taskA2.CardRevision != shaA1 || taskA2.ResponsibleRole != domain.Coordinator || taskA2.Running != nil {
		t.Fatalf("unexpected A pending_review state: %+v", taskA2)
	}
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqID, cB.ID, false, "B still blocked before A accept")

	// Step 3: A rework_requested -> developer queued in review stage.
	b.mutate(reqID, domain.Coordinator, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "fix edge case",
	})
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqID, cA.ID, true, "A rework queued")
	taskA3 := mustKanbanTask(t, b.s, b.projectID, cA.ID)
	if taskA3.CardReviewStatus != domain.CardReviewStatusReworkRequested || taskA3.CardReviewRound != 1 ||
		taskA3.CardRevision != "" || taskA3.ResponsibleRole != "developer" || taskA3.ResponsibleActor != cA.ID {
		t.Fatalf("unexpected A rework_requested state: %+v", taskA3)
	}

	// Step 4: A resubmits shaA2 (round 2) and is accepted -> B dependency satisfied & queued.
	shaA2 = strings.Repeat("b", 40)
	b.mutate(reqID, cA.ID, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 4, Revision: shaA2,
	})
	b.mutate(reqID, domain.Coordinator, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "accepted r2",
	})
	mustConsumeCoordinatorWake(t, b.s, reqID)
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqID, cB.ID, true, "B unlocked after A accept")
	taskB4 := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if len(taskB4.CardDependencies) != 1 || !taskB4.CardDependencies[0].Satisfied ||
		taskB4.CardDependencies[0].CardReviewStatus != domain.CardReviewStatusAccepted {
		t.Fatalf("expected satisfied dependency on A: %+v", taskB4.CardDependencies)
	}
	return shaA2
}

func assertReviewFlowSteps5To7(t *testing.T, b *reviewStoreBoard, reqID string, cA, cB domain.RequestCard, shaA2 string) {
	t.Helper()
	// Step 5: B completes and is accepted; integrated revmux review runs on distinct integrated SHA.
	shaB1 := strings.Repeat("c", 40)
	tipSHA := strings.Repeat("d", 40)
	b.mutate(reqID, cB.ID, cB.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, cB.ID, cB.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1})
	b.mutate(reqID, domain.Coordinator, cB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "B accepted",
	})
	mustRequestReview(t, b, reqID, tipSHA, "integrated", "", []string{cA.ID + "@6", cB.ID + "@4"})
	taskA5 := mustKanbanTask(t, b.s, b.projectID, cA.ID)
	taskB5 := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if taskA5.ActiveReview == nil || taskA5.ActiveReview.Revision != tipSHA || taskA5.CardRevision != shaA2 ||
		taskB5.CardRevision != shaB1 || taskA5.ActiveReview.Revision == taskA5.CardRevision {
		t.Fatalf("expected distinct card vs integrated review SHA: A=%+v B=%+v", taskA5, taskB5)
	}

	// Step 6: Integrated review fails -> A reworked -> B invalidated (card_dependency until A re-accepted, then reverify_required).
	exit1 := 1
	mustClaimAndFinishReview(t, b, 3, ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1})
	b.mutate(reqID, domain.Coordinator, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 6, Reason: "revmux finding",
	})
	taskB6 := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if taskB6.CardReviewStatus != domain.CardReviewStatusReverifyRequired || taskB6.WaitReason != "card_dependency" ||
		taskB6.CardDependencies[0].Satisfied || taskB6.CardRevision != shaB1 {
		t.Fatalf("expected B reverify_required waiting on A: %+v", taskB6)
	}

	shaA3 := strings.Repeat("e", 40)
	b.mutate(reqID, cA.ID, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 7, Revision: shaA3,
	})
	b.mutate(reqID, domain.Coordinator, cA.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 8, Reason: "A re-accepted",
	})
	taskB7 := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if taskB7.CardReviewStatus != domain.CardReviewStatusReverifyRequired || taskB7.WaitReason != "reverify_required" ||
		!taskB7.CardDependencies[0].Satisfied || taskB7.ResponsibleRole != domain.Coordinator {
		t.Fatalf("expected B ready for coordinator reverify: %+v", taskB7)
	}

	// Step 7: Re-accept B, pass integrated review, close -> single completion.
	b.mutate(reqID, domain.Coordinator, cB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "B re-accepted",
	})
	tipSHA2 := strings.Repeat("f", 40)
	mustRequestReview(t, b, reqID, tipSHA2, "re-verified", "", []string{cA.ID + "@9", cB.ID + "@6"})
	exit0 := 0
	mustClaimAndFinishReview(t, b, 3, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true, Sources: cleanSources(),
	})
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{
		Revision: tipSHA2, Verification: "all green", Summary: "done",
		CardVersions: []string{cA.ID + "@9", cB.ID + "@6"},
	})
	assertReviewFlowClosedKanbanTasks(t, b, cA, cB, tipSHA2)
}

func assertReviewFlowClosedKanbanTasks(t *testing.T, b *reviewStoreBoard, cA, cB domain.RequestCard, tipSHA2 string) {
	t.Helper()
	taskADone := mustKanbanTask(t, b.s, b.projectID, cA.ID)
	if taskADone.BoardStage != "done" || taskADone.RequestState != "done" || taskADone.CardVersion != 10 ||
		taskADone.LatestReview == nil || taskADone.LatestReview.Revision != tipSHA2 {
		t.Fatalf("unexpected closed Kanban task A: %+v", taskADone)
	}
	taskBDone := mustKanbanTask(t, b.s, b.projectID, cB.ID)
	if taskBDone.BoardStage != "done" || taskBDone.RequestState != "done" || taskBDone.CardVersion != 7 ||
		taskBDone.WaitReason != "" || len(taskBDone.CardDependencies) != 1 || !taskBDone.CardDependencies[0].Satisfied ||
		taskBDone.CardDependencies[0].CardStage != "done" {
		t.Fatalf("expected completed dependent B to have satisfied finalized dependency and no wait reason: %+v", taskBDone)
	}
}

// TestReviewFlowKanbanOverviewAndCLIAgreement verifies end-to-end agreement
// across CLI/store state, Overview, Kanban, and RequestMetrics for
// review_flow_v1 (A->B dependency readiness, rework, reverify_required,
// integrated revmux revision vs card revision, stale SHA, erroneous open turn
// after assignment change, closed_external, and unknown protocol fail-closed).
func TestReviewFlowKanbanOverviewAndCLIAgreement(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	cA := mustAddCardJSON(t, b, reqID, "Card A")
	cB := mustAddCardJSON(t, b, reqID, "Card B", cA.ID)
	mustConsumeCoordinatorWake(t, b.s, reqID)

	shaA2 := assertReviewFlowSteps1To4(t, b, reqID, cA, cB)
	assertReviewFlowSteps5To7(t, b, reqID, cA, cB, shaA2)
	assertStaleSHAFailsClosed(t, b)
	assertMismatchedTurnActivityFailsClosed(t, b)
	assertUnknownProtocolFailsClosed(t, b)
}

func assertStaleSHAFailsClosed(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	reqStale := b.startWithReadyWorkspace()
	sA := mustAddCardJSON(t, b, reqStale, "Stale A")
	sB := mustAddCardJSON(t, b, reqStale, "Stale B", sA.ID)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	b.mutate(reqStale, sA.ID, sA.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqStale, sA.ID, sA.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.mutate(reqStale, domain.Coordinator, sA.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	if _, err := b.s.db.ExecContext(t.Context(), `UPDATE request_cards SET record=json_set(record,'$.acceptance.revision',?) WHERE id=?`, sha2, sA.ID); err != nil {
		t.Fatal(err)
	}
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqStale, sB.ID, false, "stale acceptance SHA blocks B")
	if tb := mustKanbanTask(t, b.s, b.projectID, sB.ID); tb.CardDependencies[0].Satisfied || tb.WaitReason != "card_dependency" {
		t.Fatalf("stale SHA must mark dependency unsatisfied: %+v", tb)
	}
}

func assertMismatchedTurnActivityFailsClosed(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	ctx := t.Context()
	reqAct := b.startWithReadyWorkspace()
	actCard := mustAddCardJSON(t, b, reqAct, "Activity card")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	liveClaim := uuid.NewV4().String()
	staleClaim := uuid.NewV4().String()
	if _, err := b.s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running', claim=? WHERE request_id=? AND participant=?`, liveClaim, reqAct, actCard.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx, `INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,adapter,activity_kind,activity_status,activity_observed_at)
 VALUES(?,?,?,?,?,?, 'open','running',?,'codex','execute','in_progress',?)`,
		staleClaim, b.projectID, reqAct, actCard.ID, "developer", actCard.ID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx, `INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,adapter,activity_kind,activity_status,activity_observed_at)
 VALUES(?,?,?,?,?,NULL,'open','running',?,'codex','edit','in_progress',?)`,
		liveClaim, b.projectID, reqAct, domain.Coordinator, "coordinator", now, now); err != nil {
		t.Fatal(err)
	}
	if ta := mustKanbanTask(t, b.s, b.projectID, actCard.ID); ta.Running == nil || ta.Running.LastActivity != nil || ta.Running.Adapter != nil {
		t.Fatalf("mismatched open turn leaked into Kanban running: %+v", ta.Running)
	}
	ovAct, err := b.s.Overview(ctx, OverviewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ovAct.OpenRequests {
		if r.ID == reqAct && (r.Running == nil || r.Running.LastActivity != nil || r.Running.Adapter != nil) {
			t.Fatalf("mismatched open turn leaked into Overview running: %+v", r.Running)
		}
	}
}

func assertUnknownProtocolFailsClosed(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	reqUnk := b.startWithReadyWorkspace()
	uA := mustAddCardJSON(t, b, reqUnk, "Unk A")
	uB := mustAddCardJSON(t, b, reqUnk, "Unk B", uA.ID)
	setStoreRequestProtocol(t, b.s, reqUnk, "review_flow_v99")
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqUnk, uA.ID, false, "unknown protocol A not queued")
	assertOverviewKanbanMetricsQueuedParity(t, b.s, b.projectID, reqUnk, uB.ID, false, "unknown protocol B not queued")
	tuA := mustKanbanTask(t, b.s, b.projectID, uA.ID)
	tuB := mustKanbanTask(t, b.s, b.projectID, uB.ID)
	if !tuA.UnknownProtocol || tuA.ProtocolVersion != "review_flow_v99" || tuA.WaitReason != "unsupported_protocol" ||
		tuA.Queued != nil || tuA.ResponsibleRole != "" || tuB.CardDependencies[0].Satisfied {
		t.Fatalf("unknown protocol failed to fail closed in Kanban: A=%+v B=%+v", tuA, tuB)
	}
}

// Observable failure: KanbanTasks must batch-load external_completion_recorded
// and external_completion_revision (without Git calls) both while an open
// request awaits close-external and after it is closed_external.
func TestKanbanBatchLoadsExternalCompletionStatus(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()
	reqID := createKanbanRequest(t, b, "External completion awaiting close")
	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{})
	rev := strings.Repeat("d", 40)
	if _, err := b.s.RecordExternalCompletion(ctx, reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: rev}); err != nil {
		t.Fatal(err)
	}

	rep, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	got := findKanbanTask(t, rep.Tasks, "req:"+reqID)
	if !got.ExternalCompletionRecorded || got.ExternalCompletionRevision != rev || got.ClosedExternal {
		t.Fatalf("expected ExternalCompletionRecorded=true with rev=%s on open request, got %+v", rev, got)
	}
}
