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
