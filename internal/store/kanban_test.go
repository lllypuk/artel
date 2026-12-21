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

func finishManagedRequestDone(t *testing.T, b *reviewStoreBoard, reqID string, epicVer *int64) string {
	t.Helper()
	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: epicVer})
	rev := strings.Repeat("a", 40)
	card := b.addDoneCardForVersion(reqID, rev, epicVer)
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{
		ExpectedEpicVersion: epicVer, Revision: rev, Verification: "go test", Summary: "done",
	})
	return card.ID
}

func seedResearchFailureGoal(t *testing.T, b *reviewStoreBoard) string {
	t.Helper()
	ctx := t.Context()
	goalID, _ := newEpicBrief(t, b)
	var projRoot string
	if err := b.s.db.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", b.projectID).Scan(&projRoot); err != nil {
		t.Fatal(err)
	}
	enqRes, err := b.s.EnqueueEpicResearch(ctx, domain.RequestOwner, goalID, uuid.NewV4().String(), EnqueueEpicResearchInput{
		ProjectID: b.projectID, ExpectedVersion: 0, ProjectRoot: projRoot, RepoCommonDir: projRoot + "/.git",
		BaseSHA: strings.Repeat("1", 40), Binding: EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("2", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var attempt domain.EpicResearchAttempt
	if err := json.Unmarshal(enqRes.Body, &attempt); err != nil {
		t.Fatal(err)
	}
	repQueued, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gotQueued := findKanbanGoal(t, repQueued.Goals, goalID)
	if gotQueued.Stage != "research" || gotQueued.Research == nil || gotQueued.Research.State != domain.EpicResearchQueued || !gotQueued.Research.Current {
		t.Fatalf("expected active queued research stage, got %+v", gotQueued)
	}
	if _, err := b.s.db.ExecContext(ctx, "UPDATE background_operations SET state='failed', reason_code='adapter_timeout' WHERE id=?", attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(ctx, "UPDATE epic_research_attempts SET active=0 WHERE operation_id=?", attempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	return goalID
}

func seedDecidedGoal(t *testing.T, b *reviewStoreBoard, decision *domain.EpicGoalDecisionKind, comment string) (string, ReviseEpicGoalVersionInput, map[string]string) {
	t.Helper()
	id, in := newEpicBrief(t, b)
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, id, in)
	if decision == nil {
		return id, in, nil
	}
	dec := mustDecideEpicGoal(t, b.s, domain.RequestOwner, id, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Decision: *decision, Comment: comment,
	})
	workIDs := map[string]string{}
	for _, l := range dec.Requests {
		workIDs[l.DeliveryItemKey] = l.RequestID
	}
	return id, in, workIDs
}

func TestKanbanGoalsLifecycleAndCompletionRules(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()

	ideaRes, err := b.s.RequestEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
		ProjectID: b.projectID, Brief: "Idea without proposal",
	})
	if err != nil {
		t.Fatal(err)
	}
	var ideaGoal domain.EpicGoal
	if err := json.Unmarshal(ideaRes.Body, &ideaGoal); err != nil {
		t.Fatal(err)
	}
	resFailGoal := seedResearchFailureGoal(t, b)
	awaitID, _, _ := seedDecidedGoal(t, b, nil, "")
	chgKind := domain.EpicGoalDecisionChangesRequested
	chgID, _, _ := seedDecidedGoal(t, b, &chgKind, "Split scope")
	defKind := domain.EpicGoalDecisionDeferred
	defID, _, _ := seedDecidedGoal(t, b, &defKind, "")
	rejKind := domain.EpicGoalDecisionRejected
	rejID, _, _ := seedDecidedGoal(t, b, &rejKind, "")
	appKind := domain.EpicGoalDecisionApproved
	activeID, activeIn, workIDs := seedDecidedGoal(t, b, &appKind, "")

	repV1, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	assertGoalStagesSnapshot(t, repV1.Goals, ideaGoal.ID, resFailGoal, awaitID, chgID, defID, rejID, activeID)
	gV1 := findKanbanGoal(t, repV1.Goals, activeID)
	wB1 := findKanbanGoalWork(t, gV1.Works, "feature-b")
	if wB1.Suspended || wB1.WaitReason != "epic_dependency" || len(wB1.UnfinishedDependencies) != 1 || wB1.UnfinishedDependencies[0] != "feature-a" {
		t.Fatalf("expected epic_dependency on feature-b before revision, got %+v", wB1)
	}

	verifyPartialRevisionAndCompletion(t, b, activeID, activeIn, workIDs)
	verifyIncompleteStaleAndExternalCompletion(t, b, activeID, activeIn, workIDs["feature-b"])
	verifyArchivedProjectExcludedFromGoals(t, b)
}

func verifyPartialRevisionAndCompletion(t *testing.T, b *reviewStoreBoard, activeID string, activeIn ReviseEpicGoalVersionInput, workIDs map[string]string) {
	t.Helper()
	ctx := t.Context()
	// Propose v2 changing ONLY feature-b summary (unapproved): feature-a stays on v1, feature-b is version_suspended.
	v2In := activeIn
	v2In.ExpectedVersion = 1
	v2In.DeliveryScope = append([]domain.EpicGoalDeliveryItem(nil), activeIn.DeliveryScope...)
	v2In.DeliveryScope[1].Summary = "Updated audit summary for v2"
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, activeID, v2In)

	repV2Pending, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gV2Pending := findKanbanGoal(t, repV2Pending.Goals, activeID)
	if gV2Pending.Stage != "awaiting_decision" || gV2Pending.CurrentVersion != 2 || gV2Pending.ApprovedVersion != 1 {
		t.Fatalf("expected awaiting_decision v2 with approved v1, got %+v", gV2Pending)
	}
	wA := findKanbanGoalWork(t, gV2Pending.Works, "feature-a")
	wB := findKanbanGoalWork(t, gV2Pending.Works, "feature-b")
	if wA.EffectiveVersion != 1 || wA.Suspended {
		t.Fatalf("unaffected feature-a must continue v1 during v2 review, got %+v", wA)
	}
	if !wB.Suspended || wB.EffectiveVersion != 0 || wB.WaitReason != "version_suspended" {
		t.Fatalf("affected feature-b must be version_suspended (distinct from epic_dependency), got %+v", wB)
	}
	if gV2Pending.WorksSummary.Suspended != 1 || gV2Pending.WorksSummary.WaitingDependencies != 0 {
		t.Fatalf("suspended and waiting_dependencies must be distinct in summary, got %+v", gV2Pending.WorksSummary)
	}

	// Finish feature-a on v1, approve v2, finish feature-b on v2 -> complete unverified notice.
	finishManagedRequestDone(t, b, workIDs["feature-a"], int64Ptr(1))
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, activeID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})
	finishManagedRequestDone(t, b, workIDs["feature-b"], int64Ptr(2))

	repDone, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gDone := findKanbanGoal(t, repDone.Goals, activeID)
	if gDone.Stage != "works_completed" || !gDone.WorksSummary.AllWorksCompleted || gDone.WorksSummary.AcceptanceConfirmed ||
		gDone.CompletionNotice != KanbanWorksCompletedNotice {
		t.Fatalf("expected unverified works_completed notice for fresh v1+v2 composition, got %+v", gDone)
	}
}

func verifyArchivedProjectExcludedFromGoals(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	ctx := t.Context()
	archProj := createKanbanTestProject(t, b.s, "ArchivedProj", t.TempDir(), false)
	archRes, err := b.s.RequestEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{ProjectID: archProj, Brief: "Archived brief"})
	if err != nil {
		t.Fatal(err)
	}
	var archGoal domain.EpicGoal
	_ = json.Unmarshal(archRes.Body, &archGoal)
	if _, err := b.s.db.ExecContext(ctx, "UPDATE projects SET archived=1 WHERE id=?", archProj); err != nil {
		t.Fatal(err)
	}
	repAll, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range repAll.Goals {
		if g.ID == archGoal.ID || g.ProjectID == archProj {
			t.Fatalf("archived project goal leaked: %+v", g)
		}
	}
}

func assertGoalStagesSnapshot(t *testing.T, goals []KanbanGoalItem, ideaID, failID, awaitID, chgID, defID, rejID, activeID string) {
	t.Helper()
	checks := map[string]string{
		ideaID:   "idea",
		failID:   "research",
		awaitID:  "awaiting_decision",
		chgID:    "changes_requested",
		defID:    "deferred",
		rejID:    "rejected",
		activeID: "in_progress",
	}
	for id, want := range checks {
		g := findKanbanGoal(t, goals, id)
		if g.Stage != want {
			t.Fatalf("goal %s stage=%q, want %q (%+v)", id, g.Stage, want, g)
		}
		if g.WorksSummary.AllWorksCompleted || g.WorksSummary.AcceptanceConfirmed || g.CompletionNotice != "" {
			t.Fatalf("goal %s must not be marked completed/accepted: %+v", id, g)
		}
	}
	failG := findKanbanGoal(t, goals, failID)
	if failG.Research == nil || failG.Research.State != domain.EpicResearchFailed || failG.Research.ReasonCode != "adapter_timeout" {
		t.Fatalf("expected failed research details, got %+v", failG.Research)
	}
}

func verifyIncompleteStaleAndExternalCompletion(t *testing.T, b *reviewStoreBoard, completedGoalID string, baseIn ReviseEpicGoalVersionInput, workBID string) {
	t.Helper()
	ctx := t.Context()

	// Stale result: revise completedGoalID to v3 affecting feature-b and approve v3 while feature-b still has v2 result.
	v3In := baseIn
	v3In.ExpectedVersion = 2
	v3In.DeliveryScope = append([]domain.EpicGoalDeliveryItem(nil), baseIn.DeliveryScope...)
	v3In.DeliveryScope[1].Summary = "Updated audit summary for v3"
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, completedGoalID, v3In)
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, completedGoalID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 3, Decision: domain.EpicGoalDecisionApproved,
	})
	repStale, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gStale := findKanbanGoal(t, repStale.Goals, completedGoalID)
	if gStale.Stage != "in_progress" || gStale.WorksSummary.AllWorksCompleted || gStale.WorksSummary.StaleDone != 1 || gStale.CompletionNotice != "" {
		t.Fatalf("stale result on v3 must clear works_completed (workB=%s): %+v", workBID, gStale)
	}

	// closed_external on one work item must NOT qualify as works_completed.
	appKind := domain.EpicGoalDecisionApproved
	extID, _, extMap := seedDecidedGoal(t, b, &appKind, "")
	finishManagedRequestDone(t, b, extMap["feature-a"], int64Ptr(1))
	if _, err := b.s.db.ExecContext(ctx,
		`UPDATE work_requests SET record=json_set(record,'$.state','closed_external') WHERE id=?`, extMap["feature-b"]); err != nil {
		t.Fatal(err)
	}
	repExt, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gExt := findKanbanGoal(t, repExt.Goals, extID)
	if gExt.Stage == "works_completed" || gExt.WorksSummary.AllWorksCompleted || gExt.WorksSummary.ClosedExternal != 1 || gExt.CompletionNotice != "" {
		t.Fatalf("closed_external work must never set works_completed: %+v", gExt)
	}

	// Incomplete composition (legacy goal with 2 scope items, only 1 linked & done).
	rOnly := createKanbanRequest(t, b, "Only one item")
	legacyIn := sampleEpicGoalInput(b.projectID)
	legacyIn.Requests = []EpicGoalRequestBinding{{RequestID: rOnly, DeliveryItemKey: "feature-a"}}
	legRes, err := b.s.CreateEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), legacyIn)
	if err != nil {
		t.Fatal(err)
	}
	var legView domain.EpicGoalView
	_ = json.Unmarshal(legRes.Body, &legView)
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, legView.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	finishManagedRequestDone(t, b, rOnly, nil)
	repInc, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gInc := findKanbanGoal(t, repInc.Goals, legView.Goal.ID)
	if gInc.Stage == "works_completed" || gInc.WorksSummary.AllWorksCompleted || gInc.WorksSummary.ScopeTotal != 2 || gInc.WorksSummary.LinkedTotal != 1 {
		t.Fatalf("incomplete scope must not set works_completed: %+v", gInc)
	}
}

type kanbanStageSpec struct {
	raw       string
	wantBoard string
	wantDet   string
	unknown   bool
}

var kanbanCardStageMatrix = []kanbanStageSpec{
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

	rep, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	assertStageMatrixAndActivity(t, rep.Tasks, devClaim, cardIDs, coordCard.ID, coordClaim, extCard.ID)
	assertSingleCardlessTask(t, rep.Tasks, reqTodo, "waiting", "todo", false, false)
	assertSingleCardlessTask(t, rep.Tasks, reqCardlessRev, "review", "request_review", false, false)
	assertSingleCardlessTask(t, rep.Tasks, reqExt, "closed_external", "closed_external", true, false)
	assertSingleCardlessTask(t, rep.Tasks, reqUnk, "unknown", "mystery_state", false, true)
	verifyEpicAndCrossProjectIsolation(t, b, now)
}

func assertStageMatrixAndActivity(t *testing.T, tasks []KanbanTaskItem, devClaim string, cardIDs map[string]string, coordCardID, coordClaim, extCardID string) {
	t.Helper()
	for _, cs := range kanbanCardStageMatrix {
		item := findKanbanTask(t, tasks, "card:"+cardIDs[cs.raw])
		if item.BoardStage != cs.wantBoard || item.StageDetail != cs.wantDet || item.UnknownStage != cs.unknown {
			t.Fatalf("card %s stage=(%q,%q,unk=%v), want (%q,%q,unk=%v)", cs.raw, item.BoardStage, item.StageDetail, item.UnknownStage, cs.wantBoard, cs.wantDet, cs.unknown)
		}
		if item.ActiveReview == nil || !item.RequestBlocked || item.GoalID != nil {
			t.Fatalf("card %s expected request review/blocker without goal link, got %+v", cs.raw, item)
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

func verifyEpicAndCrossProjectIsolation(t *testing.T, b *reviewStoreBoard, now time.Time) {
	t.Helper()
	ctx := t.Context()
	appKind := domain.EpicGoalDecisionApproved
	goalID, _, epicMap := seedDecidedGoal(t, b, &appKind, "")
	standaloneSameKey := createKanbanRequest(t, b, "Same epic key standalone")
	if _, err := b.s.db.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.epic_key',?) WHERE id=?`, "epic-16", standaloneSameKey); err != nil {
		t.Fatal(err)
	}
	p2 := createKanbanTestProject(t, b.s, "Project Two", t.TempDir(), false)
	p2GoalRes, err := b.s.RequestEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
		ProjectID: p2, Brief: "Revoke live access", EpicKey: "epic-16",
	})
	if err != nil {
		t.Fatal(err)
	}
	var p2Goal domain.EpicGoal
	_ = json.Unmarshal(p2GoalRes.Body, &p2Goal)

	repAllP1, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	sameKeyTask := findKanbanTask(t, repAllP1.Tasks, "req:"+standaloneSameKey)
	if sameKeyTask.GoalID != nil {
		t.Fatalf("standalone request with matching epic_key must NOT link to goal: %+v", sameKeyTask)
	}
	repGoal, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{GoalID: goalID, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	if len(repGoal.Tasks) != 2 {
		t.Fatalf("goal_id filter should return only the 2 explicitly linked works, got %d", len(repGoal.Tasks))
	}
	epicB := findKanbanTask(t, repGoal.Tasks, "req:"+epicMap["feature-b"])
	if epicB.GoalID == nil || *epicB.GoalID != goalID || epicB.WaitReason != "epic_dependency" ||
		len(epicB.EpicDependencies) != 1 || epicB.EpicDependencies[0].DeliveryItemKey != "feature-a" || epicB.EpicDependencies[0].Satisfied ||
		len(epicB.CardDependencies) != 0 {
		t.Fatalf("expected cross-work epic_dependency on feature-b, got %+v", epicB)
	}
	repP2Goal, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{GoalID: p2Goal.ID, AsOf: now})
	if err != nil || len(repP2Goal.Tasks) != 0 {
		t.Fatalf("expected empty tasks for unrelated project goal, got %d err=%v", len(repP2Goal.Tasks), err)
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

func walkKanbanGoalPages(t *testing.T, s *Store, q KanbanGoalsQuery) (seen map[string]bool, pages int) {
	t.Helper()
	seen = make(map[string]bool)
	for {
		rep, err := s.KanbanGoals(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		for _, g := range rep.Goals {
			if q.ProjectID != "" && g.ProjectID != q.ProjectID {
				t.Fatalf("wrong project in filtered goals: %s", g.ProjectID)
			}
			if seen[g.ID] {
				t.Fatalf("duplicate goal across pages: %s", g.ID)
			}
			seen[g.ID] = true
		}
		if !rep.Truncated {
			if rep.NextAfter != "" {
				t.Fatalf("unexpected next_after on final page: %q", rep.NextAfter)
			}
			return seen, pages
		}
		q.After = rep.NextAfter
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
	ctx := t.Context()
	p2 := createKanbanTestProject(t, b.s, "Second Project", t.TempDir(), false)

	for i := range 5 {
		if _, err := b.s.RequestEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
			ProjectID: b.projectID, Brief: "Goal P1 " + string(rune('A'+i)),
		}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if _, err := b.s.RequestEpicGoal(ctx, domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
			ProjectID: p2, Brief: "Goal P2",
		}); err != nil {
			t.Fatal(err)
		}
	}

	seenGoals, pages := walkKanbanGoalPages(t, b.s, KanbanGoalsQuery{ProjectID: b.projectID, Limit: 2})
	if pages != 3 || len(seenGoals) != 5 {
		t.Fatalf("goals pagination mismatch: pages=%d seen=%d want=5", pages, len(seenGoals))
	}
	seenBudgetGoals, _ := walkKanbanGoalPages(t, b.s, KanbanGoalsQuery{ProjectID: b.projectID, Limit: 50, maxBytes: 700})
	if len(seenBudgetGoals) != 5 {
		t.Fatalf("byte-budget goals pagination lost items: got=%d want=5", len(seenBudgetGoals))
	}

	reqClosed := createKanbanRequest(t, b, "Closed tier2")
	finishManagedRequestDone(t, b, reqClosed, nil)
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

func seedBlockedAndAskedExternallyClosedWork(t *testing.T, b *reviewStoreBoard) (goalID, reqA string) {
	t.Helper()
	ctx := t.Context()
	approved := domain.EpicGoalDecisionApproved
	goalID, _, workIDs := seedDecidedGoal(t, b, &approved, "go")
	reqA = workIDs["feature-a"]
	ver1 := int64(1)
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.RequestID != reqA {
		t.Fatalf("claim reqA: claim=%+v err=%v", claim, err)
	}
	if err := b.s.StartACPPrompt(ctx, claim, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatalf("start prompt reqA: %v", err)
	}
	b.mutate(reqA, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: &ver1})
	if err := b.s.FinishACP(ctx, claim, "manual follow-up needed"); err != nil {
		t.Fatalf("block reqA: %v", err)
	}
	b.mutate(reqA, domain.Coordinator, "", "ask", RequestInput{
		ExpectedEpicVersion: &ver1,
		Question:            "Which option?",
		Scope:               "scope",
		Options:             []string{"A", "B"},
		Recommendation:      "A",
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
	return goalID, reqA
}

func TestKanbanExternalClosureSuppressesLiveAttention(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()
	goalID, reqA := seedBlockedAndAskedExternallyClosedWork(t, b)

	gRep, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	gotGoal := findKanbanGoal(t, gRep.Goals, goalID)
	if gotGoal.WorksSummary.Blocked != 0 || gotGoal.WorksSummary.OpenQuestions != 0 || gotGoal.WorksSummary.ClosedExternal != 1 {
		t.Fatalf("closed_external leaked live blocker/question into Upstream summary: %+v", gotGoal.WorksSummary)
	}
	gotWork := findKanbanGoalWork(t, gotGoal.Works, "feature-a")
	if !gotWork.ClosedExternal || gotWork.ActiveBlockers != 0 || gotWork.OpenQuestions != 0 || gotWork.Running != nil {
		t.Fatalf("closed_external leaked live state into Upstream work: %+v", gotWork)
	}

	tRep, err := b.s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: b.projectID, GoalID: goalID})
	if err != nil {
		t.Fatal(err)
	}
	gotTask := findKanbanTask(t, tRep.Tasks, "req:"+reqA)
	if !gotTask.ClosedExternal || gotTask.BoardStage != domain.RequestClosedExternal ||
		gotTask.Blocked != nil || gotTask.RequestBlocked || gotTask.OpenQuestions != 0 || gotTask.Queued != nil {
		t.Fatalf("closed_external leaked live blocker/question into Downstream task: %+v", gotTask)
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

func TestKanbanObsoleteActiveResearchDoesNotHideProposal(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()

	obsGoalID, propIn := newEpicBrief(t, b)
	var projRoot string
	if err := b.s.db.QueryRowContext(ctx, "SELECT root_path FROM projects WHERE id=?", b.projectID).Scan(&projRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.EnqueueEpicResearch(ctx, domain.RequestOwner, obsGoalID, uuid.NewV4().String(), EnqueueEpicResearchInput{
		ProjectID: b.projectID, ExpectedVersion: 0, ProjectRoot: projRoot, RepoCommonDir: projRoot + "/.git",
		BaseSHA: strings.Repeat("1", 40), Binding: EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("2", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, obsGoalID, propIn)

	gRep, err := b.s.KanbanGoals(ctx, KanbanGoalsQuery{ProjectID: b.projectID})
	if err != nil {
		t.Fatal(err)
	}
	obsGoal := findKanbanGoal(t, gRep.Goals, obsGoalID)
	if obsGoal.Stage != "awaiting_decision" || obsGoal.CurrentVersion != 1 {
		t.Fatalf("obsolete active research hid proposal awaiting decision: stage=%q ver=%d", obsGoal.Stage, obsGoal.CurrentVersion)
	}
	if obsGoal.Research == nil || obsGoal.Research.Current {
		t.Fatalf("obsolete active research must stay in history with Current=false, got %+v", obsGoal.Research)
	}
}

func findKanbanGoal(t *testing.T, goals []KanbanGoalItem, id string) KanbanGoalItem {
	t.Helper()
	for _, g := range goals {
		if g.ID == id {
			return g
		}
	}
	t.Fatalf("goal %s not found in %+v", id, goals)
	return KanbanGoalItem{}
}

func findKanbanGoalWork(t *testing.T, works []KanbanGoalWork, key string) KanbanGoalWork {
	t.Helper()
	for _, w := range works {
		if w.DeliveryItemKey == key {
			return w
		}
	}
	t.Fatalf("work %s not found in %+v", key, works)
	return KanbanGoalWork{}
}

func findKanbanTask(t *testing.T, tasks []KanbanTaskItem, id string) KanbanTaskItem {
	t.Helper()
	for _, item := range tasks {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("task %s not found in %d items", id, len(tasks))
	return KanbanTaskItem{}
}
