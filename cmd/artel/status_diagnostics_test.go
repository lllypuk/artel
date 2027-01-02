package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func strPtr(s string) *string { return &s }

func TestStatusStopReasonDiagnosticsClassification(t *testing.T) {
	reqTechOp := uuid.NewV4().String()
	reqReview := uuid.NewV4().String()
	reqChecks := uuid.NewV4().String()
	reqOwnerQ := uuid.NewV4().String()
	reqACPDev := uuid.NewV4().String()
	reqAmbig := uuid.NewV4().String()
	cardTech := uuid.NewV4().String()
	cardDev := uuid.NewV4().String()

	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				// Tech-op unavailable recorded with BlockSource=acp on coordinator:
				// must point to tech-ops list, NEVER artel retry --agent!
				ID: "card:" + cardTech, Kind: "card", ProjectName: "demo",
				RequestID: reqTechOp, RequestShortID: 30, RequestGoal: "Check timeout",
				CardID: &cardTech, CardShortID: 31, Title: "Card A", BoardStage: "testing",
				RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "assignment_blocked",
				},
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID: uuid.NewV4().String(), Kind: domain.TechOpKindCandidateCheck,
					Status: domain.TechOpStatusUnavailable, ErrorCode: "check_timed_out",
				},
			},
			{
				ID: "req:" + reqReview, Kind: "request", ProjectName: "demo",
				RequestID: reqReview, RequestShortID: 32, RequestGoal: "Revmux failed",
				BoardStage: "review", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_degraded",
				},
			},
			{
				ID: "req:" + reqChecks, Kind: "request", ProjectName: "demo",
				RequestID: reqChecks, RequestShortID: 33, RequestGoal: "Acceptance failed",
				BoardStage: "testing", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceAcceptanceCheck, BlockerKind: "acceptance_check_failed",
				},
			},
			{
				ID: "req:" + reqOwnerQ, Kind: "request", ProjectName: "demo",
				RequestID: reqOwnerQ, RequestShortID: 34, RequestGoal: "Need decision",
				BoardStage: "waiting", OpenQuestions: 1,
			},
			{
				// Unambiguous developer ACP block on card #36 -> artel retry #36 --agent <профиль>
				ID: "card:" + cardDev, Kind: "card", ProjectName: "demo",
				RequestID: reqACPDev, RequestShortID: 35, RequestGoal: "Adapter timeout",
				CardID: &cardDev, CardShortID: 36, Title: "Card Dev", BoardStage: "development",
				RequestBlocked: true,
				Blocked: &store.KanbanBlocker{
					Participant: cardDev, Role: "developer", CardID: &cardDev, CardShortID: 36,
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "turn_timeout",
					FailureKind: strPtr("timeout"), Outcome: strPtr("timed_out"), TurnPhase: strPtr("running"),
				},
				RequestBlocker: &store.KanbanBlocker{
					Participant: cardDev, Role: "developer", CardID: &cardDev, CardShortID: 36,
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "turn_timeout",
					FailureKind: strPtr("timeout"), Outcome: strPtr("timed_out"), TurnPhase: strPtr("running"),
				},
			},
			{
				// Ambiguous assignment_blocked without turn failure -> read-only show, NEVER retry --agent
				ID: "req:" + reqAmbig, Kind: "request", ProjectName: "demo",
				RequestID: reqAmbig, RequestShortID: 37, RequestGoal: "Ambiguous block",
				BoardStage: "waiting", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "assignment_blocked",
				},
			},
		},
	}

	var out bytes.Buffer
	if code := printStatusText(&out, report, "все проекты", store.ClosedFilterRecent); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	text := out.String()
	for _, want := range []string{
		"проверка кандидата (unavailable, check_timed_out)",
		"artelctl requests tech-ops list --request " + reqTechOp,
		"финальное ревью (review_degraded)",
		"artelctl requests reviews --request " + reqReview,
		"приёмочные проверки (acceptance_check_failed)",
		"artelctl requests checks --request " + reqChecks,
		"открытый вопрос (1)",
		"artelctl requests decisions --request " + reqOwnerQ,
		"artel retry 36 --agent <профиль>",
		"artelctl requests show --request " + reqAmbig,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "artel retry #") {
		t.Fatalf("status retry suggestion must not include shell comment prefix #: %s", text)
	}
	// Ensure ONLY the explicitly unambiguous developer card #36 gets an artel retry hint.
	retryLines := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "artel retry") {
			retryLines++
			if !strings.Contains(line, "artel retry 36 --agent <профиль>") {
				t.Fatalf("unexpected retry suggestion for non-36 task: %s", line)
			}
		}
	}
	if retryLines == 0 {
		t.Fatalf("expected at least one retry hint for card 36:\n%s", text)
	}
}

func TestStatusDirectModeReviewAndAcceptanceBlockersAndConnPropagation(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoDir, baseHead := initTempGitRepoForArtelTest(t)
	ws := app.NewRequestWorkspaces(st, dataDir)
	name := "direct-diag"
	revmuxMode := domain.ReviewModeRevmux
	projRes, err := app.New(st).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &name, RootPath: &repoDir, ReviewMode: &revmuxMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateProjectACPBinding(t.Context(), store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach",
	}, domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		Version:               1,
		CanonicalRoot:         repoDir,
		RepoCommonDir:         filepath.Join(repoDir, ".git"),
		ObjectFormat:          "sha1",
		Developer:             domain.ProfileRef{Name: "dev", Version: strings.Repeat("a", 64)},
		Review:                &domain.ProfileRef{Name: "revmux", Version: strings.Repeat("b", 64)},
		MaxConcurrentRequests: 1,
	}); err != nil {
		t.Fatal(err)
	}

	revReqID := setupDirectBlockedReviewRequest(t, st, ws, proj.ID, repoDir, baseHead)
	accReqID := setupDirectBlockedAcceptanceRequest(t, st, ws, proj.ID, repoDir, baseHead)

	report, err := st.KanbanTasks(t.Context(), store.KanbanTasksQuery{AsOf: time.Now().UTC(), ProjectID: proj.ID})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	const ep = "https://127.0.0.1:17331"
	const tok = "/tmp/custom.token"
	printStatusTextWithConn(&out, report, "direct-diag", store.ClosedFilterRecent, ep, tok)
	text := out.String()
	for _, want := range []string{
		"остановка: финальное ревью (review_degraded)",
		"artelctl requests reviews --request " + revReqID + " --endpoint '" + ep + "' --token-file '" + tok + "'",
		"остановка: приёмочные проверки (",
		"artelctl requests checks --request " + accReqID + " --endpoint '" + ep + "' --token-file '" + tok + "'",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("direct status output missing %q:\n%s", want, text)
		}
	}
}

func setupDirectAcceptedCardForStatusTest(t *testing.T, st *store.Store, ws *app.RequestWorkspaces, repoDir, sha string, in store.RequestInput) (domain.Request, domain.RequestCard) {
	t.Helper()
	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.Prepare(t.Context(), req.ID, repoDir); err != nil {
		t.Fatal(err)
	}
	card, _, err := st.StartDirectRequest(t.Context(), req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: card.Version,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: card.Version + 1, Revision: sha,
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.DirectAcceptCard(t.Context(), req.ID, card.ID, card.Version+2, sha, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	card.Version += 3
	return req, card
}

func setupDirectBlockedReviewRequest(t *testing.T, st *store.Store, ws *app.RequestWorkspaces, projID, repoDir, baseHead string) string {
	t.Helper()
	revSHA := strings.Repeat("b", 40)
	revReq, revCard := setupDirectAcceptedCardForStatusTest(t, st, ws, repoDir, revSHA, store.RequestInput{
		ProjectID: projID, Goal: "Direct review gate failure", ExecutionMode: domain.ExecutionModeDirect, ExpectedHead: baseHead,
	})
	if _, _, err := st.DirectStartFinalReview(t.Context(), revReq.ID, revSHA, []domain.VerifiedCard{{CardID: revCard.ID, Version: revCard.Version, Revision: revSHA}}, store.ReviewPolicy{MaxRounds: 3}, nil); err != nil {
		t.Fatal(err)
	}
	claimedRev, err := st.ClaimReview(t.Context(), projID, 3)
	if err != nil || claimedRev == nil {
		t.Fatalf("ClaimReview: %+v err=%v", claimedRev, err)
	}
	if _, err := st.FinishReview(t.Context(), claimedRev, store.ReviewFinish{
		State: domain.RequestReviewDegraded, StopReason: "reviewer_degraded",
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	if err := st.DirectBlockRequest(t.Context(), revReq.ID, revCard.ID, revCard.Version, revSHA, domain.RequestBlockSourceReview, "revmux degraded"); err != nil {
		t.Fatal(err)
	}
	return revReq.ID
}

func setupDirectBlockedAcceptanceRequest(t *testing.T, st *store.Store, ws *app.RequestWorkspaces, projID, repoDir, baseHead string) string {
	t.Helper()
	accSHA := strings.Repeat("c", 40)
	accReq, accCard := setupDirectAcceptedCardForStatusTest(t, st, ws, repoDir, accSHA, store.RequestInput{
		ProjectID: projID, Goal: "Direct acceptance gate failure", ExecutionMode: domain.ExecutionModeDirect, ExpectedHead: baseHead,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}},
	})
	if rec, err := st.DirectRecordPreRunAcceptanceUnavailable(t.Context(), accReq.ID, accCard.ID, accCard.Version, accSHA, "unit", "profile unavailable"); err != nil || !rec {
		t.Fatalf("DirectRecordPreRunAcceptanceUnavailable: rec=%v err=%v", rec, err)
	}
	if err := st.DirectBlockRequest(t.Context(), accReq.ID, accCard.ID, accCard.Version, accSHA, domain.RequestBlockSourceAcceptanceCheck, "unit unavailable"); err != nil {
		t.Fatal(err)
	}
	return accReq.ID
}

func TestStatusSurfacesReviewStageLimitDiagnosticWithoutRetryAdvice(t *testing.T) {
	reqSyn := uuid.NewV4().String()
	synReason := "revmux synthesis failed (idle_timeout; find sources 4/4; limits: idle=120s[default], timeout=900s, max_rounds=3; next: adjust_limits_and_retry)"
	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "req:" + reqSyn, Kind: "request", ProjectName: "inspect",
				RequestID: reqSyn, RequestShortID: 88, RequestGoal: "INS-09a",
				BoardStage: "review", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_error",
					StopReason: &synReason,
				},
			},
		},
	}
	var out bytes.Buffer
	printStatusText(&out, report, "inspect", store.ClosedFilterRecent)
	text := out.String()
	for _, want := range []string{
		"остановка: финальное ревью (review_error) — revmux synthesis failed",
		"idle=120s[default]",
		"artelctl requests reviews --request " + reqSyn,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "artel retry") {
		t.Fatalf("review failure must never suggest artel retry --agent:\n%s", text)
	}
}

func TestStatusSurfacesReviewLimitBudgetAndContinueHint(t *testing.T) {
	reqLim := uuid.NewV4().String()
	limReason := "review round limit (5) reached with 2 gating finding(s); fix findings and review new revision"
	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "req:" + reqLim, Kind: "request", ProjectName: "inspect",
				RequestID: reqLim, RequestShortID: 88, RequestGoal: "INS-09a",
				BoardStage: "review", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_failed",
					StopReason: &limReason,
				},
			},
		},
	}
	var out bytes.Buffer
	printStatusText(&out, report, "inspect", store.ClosedFilterRecent)
	text := out.String()
	for _, want := range []string{
		"остановка: финальное ревью (review_failed) — review round limit (5) reached",
		"artelctl requests review-budget --request " + reqLim,
		"review-continue",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "artel retry") {
		t.Fatalf("review limit must never suggest artel retry --agent:\n%s", text)
	}
}

func TestStatusPrintsReviewBudgetPauseAndExhaustedWithoutBlock(t *testing.T) {
	reqPaused := uuid.NewV4().String()
	reqLocal := uuid.NewV4().String()
	reqExhausted := uuid.NewV4().String()
	reqRunningFinal := uuid.NewV4().String()
	reqPassedFinal := uuid.NewV4().String()
	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "req:" + reqPaused, Kind: "request", ProjectName: "inspect",
				RequestID: reqPaused, RequestShortID: 96, RequestGoal: "Paused review",
				BoardStage: "review", RequestBlocked: false,
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 6, EffectiveMaxRounds: 6, OwnerGrantsRemaining: 2,
					Exhausted: true, PauseMode: domain.ReviewPauseModePaused,
				},
			},
			{
				ID: "req:" + reqLocal, Kind: "request", ProjectName: "inspect",
				RequestID: reqLocal, RequestShortID: 97, RequestGoal: "Local rework review",
				BoardStage: "review", RequestBlocked: false,
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 6, EffectiveMaxRounds: 6, OwnerGrantsRemaining: 2,
					Exhausted: true, PauseMode: domain.ReviewPauseModeLocalRework,
				},
			},
			{
				ID: "req:" + reqExhausted, Kind: "request", ProjectName: "inspect",
				RequestID: reqExhausted, RequestShortID: 98, RequestGoal: "Unblocked exhausted",
				BoardStage: "review", RequestBlocked: false,
				LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewFailed},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					Exhausted: true,
				},
			},
			{
				ID: "req:" + reqRunningFinal, Kind: "request", ProjectName: "inspect",
				RequestID: reqRunningFinal, RequestShortID: 99, RequestGoal: "Final round running",
				BoardStage: "review", RequestBlocked: false,
				ActiveReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewRunning},
				LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewRunning},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					Exhausted: true,
				},
			},
			{
				ID: "req:" + reqPassedFinal, Kind: "request", ProjectName: "inspect",
				RequestID: reqPassedFinal, RequestShortID: 100, RequestGoal: "Final round passed awaiting close",
				BoardStage: "review", RequestBlocked: false,
				LatestReview: &store.OverviewReview{Round: 5, State: domain.RequestReviewPassed},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					Exhausted: true,
				},
			},
		},
	}
	var out bytes.Buffer
	printStatusText(&out, report, "inspect", store.ClosedFilterRecent)
	text := out.String()
	for _, want := range []string{
		"ревью 6/6 · на паузе · осталось грантов: 2 · ждёт владельца · бюджет: artelctl requests review-budget --request " + reqPaused,
		"ревью 6/6 · локальная доработка · осталось грантов: 2 · бюджет: artelctl requests review-budget --request " + reqLocal,
		"ревью 5/5 · лимит исчерпан · осталось грантов: 3 · бюджет и продолжение: artelctl requests review-budget --request " + reqExhausted,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{reqRunningFinal, reqPassedFinal} {
		if strings.Contains(text, "лимит исчерпан") && strings.Contains(text, forbidden) {
			t.Fatalf("status output must NOT print exhausted stop warning for active or passed final review %s:\n%s", forbidden, text)
		}
	}
}

// Observable failure: in task_result_v1, artel status must render per-card
// review budget exhaustion (with --card budget command), dependency wait reason,
// MR publication wait, and request-level X/Y task progress without falsely
// marking sibling cards as blocked by a request-wide review limit.
func TestStatusTaskResultPerCardBudgetDependencyAndProgressHints(t *testing.T) {
	reqID := uuid.NewV4().String()
	cardA := uuid.NewV4().String()
	cardB := uuid.NewV4().String()
	cardC := uuid.NewV4().String()
	cardM := uuid.NewV4().String()

	progress := &domain.RequestTaskProgress{
		Total: 4, Completed: 1, AcceptedLocally: 2, AwaitingPublication: 1, Remaining: 3,
	}
	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "card:" + cardA, Kind: "card", ProjectName: "demo",
				RequestID: reqID, RequestShortID: 101, RequestGoal: "Multi-deliverable task_result_v1",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardA, CardShortID: 102, Title: "Task A", BoardStage: "done",
				RequestTaskProgress: progress,
				CardResultState: &domain.CardResultState{
					CardID: cardA, AcceptedResultVersion: 1,
					AcceptanceState: domain.CardAcceptanceStateAccepted,
					DeliveryTarget:  domain.DeliveryTargetLocal,
				},
			},
			{
				ID: "card:" + cardB, Kind: "card", ProjectName: "demo",
				RequestID: reqID, RequestShortID: 101, RequestGoal: "Multi-deliverable task_result_v1",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardB, CardShortID: 103, Title: "Task B", BoardStage: "review",
				RequestTaskProgress: progress,
				Blocked: &store.KanbanBlocker{
					Participant: cardB, Role: "developer", CardID: &cardB, CardShortID: 103,
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_failed",
				},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
				},
			},
			{
				ID: "card:" + cardC, Kind: "card", ProjectName: "demo",
				RequestID: reqID, RequestShortID: 101, RequestGoal: "Multi-deliverable task_result_v1",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardC, CardShortID: 104, Title: "Task C", BoardStage: "planned",
				WaitReason:          "card_dependency",
				RequestTaskProgress: progress,
				CardDependencies: []store.KanbanCardDependency{
					{CardID: cardB, CardShortID: 103, Satisfied: false},
				},
			},
			{
				ID: "card:" + cardM, Kind: "card", ProjectName: "demo",
				RequestID: reqID, RequestShortID: 101, RequestGoal: "Multi-deliverable task_result_v1",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardM, CardShortID: 105, Title: "Task M", BoardStage: "delivery",
				RequestTaskProgress: progress,
				CardResultState: &domain.CardResultState{
					CardID: cardM, AcceptedResultVersion: 1,
					AcceptanceState:  domain.CardAcceptanceStateAccepted,
					DeliveryTarget:   domain.DeliveryTargetMR,
					PublicationState: domain.CardPublicationStateAwaitingPublishApproval,
				},
			},
		},
	}

	var out bytes.Buffer
	if code := printStatusText(&out, report, "demo", store.ClosedFilterRecent); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	text := out.String()
	for _, want := range []string{
		"(1/4)",
		"ревью задачи 5/5 · лимит исчерпан · осталось грантов: 3 · бюджет: artelctl requests review-budget --request " + reqID + " --card " + cardB,
		"ждёт зависимость: #103",
		"принято локально (v1) · публикация MR: awaiting_publish_approval",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
}

// Observable failure: artel status must show one shared request-level review
// wait block for accepted legacy review_flow_v1 requests (with external
// completion hint + addressee), concrete card #N repeat-stop/checking for
// task_result_v1 (never claiming acceptance pre-acceptance), and closed_external
// clearly as "закрыто внешне" (never "готово"/done).
func TestStatusHonestReviewLegacySharedVsTaskResultCardAndExternalStates(t *testing.T) {
	reqLegacy := uuid.NewV4().String()
	legC1 := uuid.NewV4().String()
	legC2 := uuid.NewV4().String()
	reqTR := uuid.NewV4().String()
	trStop := uuid.NewV4().String()
	trCheck := uuid.NewV4().String()
	reqClosedExt := uuid.NewV4().String()
	limReason := "review round limit (5) reached with 1 gating finding"

	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "card:" + legC1, Kind: "card", ProjectName: "demo",
				RequestID: reqLegacy, RequestShortID: 200, RequestGoal: "Legacy multi-card accepted",
				RequestState: "in_progress", ProtocolVersion: domain.RequestProtocolReviewFlow,
				CardID: &legC1, CardShortID: 201, Title: "Legacy A", BoardStage: "done",
				CardStage: strPtr("done"), CardReviewStatus: domain.CardReviewStatusAccepted,
				RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_failed",
					StopReason: &limReason,
				},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
				},
				ExternalCompletionRecorded: true,
				ExternalCompletionRevision: strings.Repeat("e", 40),
			},
			{
				ID: "card:" + legC2, Kind: "card", ProjectName: "demo",
				RequestID: reqLegacy, RequestShortID: 200, RequestGoal: "Legacy multi-card accepted",
				RequestState: "in_progress", ProtocolVersion: domain.RequestProtocolReviewFlow,
				CardID: &legC2, CardShortID: 202, Title: "Legacy B", BoardStage: "done",
				CardStage: strPtr("done"), CardReviewStatus: domain.CardReviewStatusAccepted,
				RequestBlocked:             true,
				ExternalCompletionRecorded: true,
				ExternalCompletionRevision: strings.Repeat("e", 40),
			},
			{
				ID: "card:" + trStop, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "MVP task_result_v1",
				RequestState: "in_progress", ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID: &trStop, CardShortID: 211, Title: "Stopped Task", BoardStage: "review",
				CardReviewStatus: domain.CardReviewStatusPendingReview,
				Blocked: &store.KanbanBlocker{
					Participant: trStop, Role: "developer", BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_failed",
				},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 2, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					RepeatStopActive: true, RepeatStopCause: "heuristic repeat: auth.go",
				},
			},
			{
				ID: "card:" + trCheck, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "MVP task_result_v1",
				RequestState: "in_progress", ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID: &trCheck, CardShortID: 212, Title: "Checking Task", BoardStage: "review",
				ActiveReview: &store.OverviewReview{ID: "rev-chk", Round: 1, State: domain.RequestReviewRunning},
			},
			{
				ID: "req:" + reqClosedExt, Kind: "request", ProjectName: "demo",
				RequestID: reqClosedExt, RequestShortID: 220, RequestGoal: "Closed externally",
				RequestState: domain.RequestClosedExternal, BoardStage: "closed_external",
				ClosedExternal: true, ExternalCompletionRecorded: true, ExternalCompletionRevision: strings.Repeat("f", 40),
			},
		},
	}

	var out bytes.Buffer
	if code := printStatusText(&out, report, "demo", store.ClosedFilterAll); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	text := out.String()
	for _, want := range []string{
		"внешний результат записан (eeeeeeee) · ждёт закрытия извне · адресат: владелец · artelctl requests close-external --request " + reqLegacy + " --revision " + strings.Repeat("e", 40) + " (--block-event-id <EVT> | --expected-review-id <REV>) --reason \"<причина>\"",
		"принято, ждёт решения по ревью · остановка: финальное ревью (review_failed)",
		"остановка ревью задачи #211 (2/5 · осталось раундов: 3 · повтор причины: heuristic repeat: auth.go) · не принята · адресат: владелец",
		"review-repeat-clear --strategy ...",
		"проверяется: ревью задачи #212 (r1) · адресат: система",
		"#220   [закрыто внешне  ]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	// Legacy review_flow_v1 must show ONE shared request-level review block, NOT duplicate per card.
	if got := strings.Count(text, "остановка: финальное ревью"); got != 1 {
		t.Fatalf("expected exactly 1 shared request-level review block for legacy request, got %d:\n%s", got, text)
	}
	// Stopped unaccepted task_result_v1 line must never claim acceptance.
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "остановка ревью задачи #211") && strings.Contains(line, "принято") {
			t.Fatalf("unaccepted task_result_v1 repeat-stop falsely claimed acceptance: %s", line)
		}
	}

	// Real Kanban field combinations: (a) failed candidate_review tech-op alongside active RepeatStop
	// must surface RepeatStop rather than generic tech-op failure, and (b) Exhausted=true alongside
	// a running or passed final round must NEVER claim "лимит исчерпан · адресат: владелец".
	cardCandStop := uuid.NewV4().String()
	cardRunFinal := uuid.NewV4().String()
	cardRunCandFinal := uuid.NewV4().String()
	cardRunChecks := uuid.NewV4().String()
	cardPassFinal := uuid.NewV4().String()
	comboReport := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "card:" + cardCandStop, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Real combos", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardCandStop, CardShortID: 213, Title: "Cand Repeat Stop", BoardStage: "review",
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID: uuid.NewV4().String(), Kind: domain.TechOpKindCandidateReview,
					Status: domain.TechOpStatusFailed, ErrorCode: "review_failed",
				},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 2, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					RepeatStopActive: true, RepeatStopCause: "heuristic repeat: auth.go",
				},
			},
			{
				ID: "card:" + cardRunFinal, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Real combos", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardRunFinal, CardShortID: 214, Title: "Running 5/5 Final", BoardStage: "review",
				ActiveReview: &store.OverviewReview{ID: "rev-5", Round: 5, State: domain.RequestReviewRunning},
				LatestReview: &store.OverviewReview{ID: "rev-5", Round: 5, State: domain.RequestReviewRunning},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
				},
			},
			{
				ID: "card:" + cardRunCandFinal, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Real combos", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardRunCandFinal, CardShortID: 216, Title: "Running 5/5 Cand Review", BoardStage: "review",
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID: uuid.NewV4().String(), Kind: domain.TechOpKindCandidateReview,
					Status: domain.TechOpStatusRunning, AttemptNo: 2, BudgetConsumed: true,
				},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
				},
			},
			{
				ID: "card:" + cardRunChecks, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Real combos", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardRunChecks, CardShortID: 217, Title: "Running Card Checks", BoardStage: "testing",
				StageDetail: "card_check", ActiveAcceptanceChecks: true,
			},
			{
				ID: "card:" + cardPassFinal, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Real combos", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardPassFinal, CardShortID: 215, Title: "Passed 5/5 Final", BoardStage: "review",
				LatestReview: &store.OverviewReview{ID: "rev-5p", Round: 5, State: domain.RequestReviewPassed},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
				},
			},
		},
	}
	var comboOut bytes.Buffer
	printStatusText(&comboOut, comboReport, "demo", store.ClosedFilterRecent)
	comboText := comboOut.String()
	if !strings.Contains(comboText, "остановка ревью задачи #213 (2/5 · осталось раундов: 3 · повтор причины: heuristic repeat: auth.go)") {
		t.Fatalf("failed candidate_review tech-op hid repeat-stop in status:\n%s", comboText)
	}
	if !strings.Contains(comboText, "проверяется: ревью задачи #214 (r5)") {
		t.Fatalf("running 5/5 card review must show проверяется, got:\n%s", comboText)
	}
	if !strings.Contains(comboText, "проверяется: ревью кандидата задачи #216 (a2)") {
		t.Fatalf("running 5/5 candidate_review must show проверяется, got:\n%s", comboText)
	}
	if !strings.Contains(comboText, "проверяется: приёмочные проверки задачи #217") {
		t.Fatalf("active card_check acceptance checks must show проверяется, got:\n%s", comboText)
	}
	if strings.Contains(comboText, "лимит исчерпан") {
		t.Fatalf("running or passed 5/5 review/candidate_review must NOT print лимит исчерпан:\n%s", comboText)
	}

	// Stale v1 pass (CurrentCandidatePassed=false) on resubmitted v2 (even on same SHA)
	// MUST surface exhausted-budget owner recovery guidance when no review block exists,
	// whereas optional review (ReviewRequired=false) without repeat-stop must NOT demand
	// an owner grant (while active repeat-stop in optional review STILL surfaces).
	cardStalePass := uuid.NewV4().String()
	cardOptExhausted := uuid.NewV4().String()
	cardOptRepeatStop := uuid.NewV4().String()
	passedFalse := false
	passedTrue := true
	reqFalse := false
	reqTrue := true
	staleReport := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				ID: "card:" + cardStalePass, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Stale pass", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardStalePass, CardShortID: 218, Title: "Resubmitted v2 Same SHA", BoardStage: "review",
				CardRevision: strings.Repeat("1", 40),
				LatestReview: &store.OverviewReview{ID: "rev-1", Round: 1, State: domain.RequestReviewPassed, Revision: strings.Repeat("1", 40)},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ReviewRequired: &reqTrue,
					ConsumedRounds: 1, EffectiveMaxRounds: 1, OwnerGrantsRemaining: 3, Exhausted: true,
					CurrentCandidatePassed: &passedFalse,
				},
			},
			{
				ID: "card:" + cardPassFinal, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Stale pass", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardPassFinal, CardShortID: 219, Title: "Passed Current v1", BoardStage: "review",
				CardRevision: strings.Repeat("2", 40),
				LatestReview: &store.OverviewReview{ID: "rev-2", Round: 1, State: domain.RequestReviewPassed, Revision: strings.Repeat("2", 40)},
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ReviewRequired: &reqTrue,
					ConsumedRounds: 1, EffectiveMaxRounds: 1, OwnerGrantsRemaining: 3, Exhausted: true,
					CurrentCandidatePassed: &passedTrue,
				},
			},
			{
				ID: "card:" + cardOptExhausted, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Stale pass", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardOptExhausted, CardShortID: 221, Title: "Optional Cand Review Passed", BoardStage: "review",
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ReviewRequired: &reqFalse,
					ConsumedRounds: 1, EffectiveMaxRounds: 1, OwnerGrantsRemaining: 3, Exhausted: true,
					CurrentCandidatePassed: &passedFalse,
				},
			},
			{
				ID: "card:" + cardOptRepeatStop, Kind: "card", ProjectName: "demo",
				RequestID: reqTR, RequestShortID: 210, RequestGoal: "Stale pass", RequestState: "in_progress",
				ProtocolVersion: domain.RequestProtocolTaskResult,
				CardID:          &cardOptRepeatStop, CardShortID: 222, Title: "Optional Repeat Stop", BoardStage: "review",
				ReviewBudget: &domain.KanbanReviewBudgetSummary{
					ReviewRequired: &reqFalse,
					ConsumedRounds: 2, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3,
					RepeatStopActive: true, RepeatStopCause: "heuristic repeat: opt.go",
				},
			},
		},
	}
	var staleOut bytes.Buffer
	printStatusText(&staleOut, staleReport, "demo", store.ClosedFilterRecent)
	staleText := staleOut.String()
	wantStale := "ревью задачи 1/1 · лимит исчерпан · осталось грантов: 3 · бюджет: artelctl requests review-budget --request " + reqTR + " --card " + cardStalePass + " · не принята · адресат: владелец"
	if !strings.Contains(staleText, wantStale) {
		t.Fatalf("stale v1 pass on v2 must show exhausted owner hint %q:\n%s", wantStale, staleText)
	}
	if strings.Contains(staleText, "--card "+cardPassFinal) {
		t.Fatalf("current passed v1 must NOT print exhausted owner hint:\n%s", staleText)
	}
	if strings.Contains(staleText, "--card "+cardOptExhausted) {
		t.Fatalf("optional review (review_required=false) without repeat-stop must NOT print exhausted owner hint:\n%s", staleText)
	}
	if !strings.Contains(staleText, "остановка ревью задачи #222 (2/5 · осталось раундов: 3 · повтор причины: heuristic repeat: opt.go)") {
		t.Fatalf("optional review with active repeat-stop MUST still surface repeat-stop hint:\n%s", staleText)
	}
	// Mandatory budget exhausted via failed candidate_review tech-op must surface explicit budget limit hint
	// (distinct from repeat-stop and generic tech-op stop).
	cardCandLimit := uuid.NewV4().String()
	limitReport := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{{
			ID: "card:" + cardCandLimit, Kind: "card", ProjectName: "demo",
			RequestID: reqTR, RequestShortID: 210, RequestGoal: "Limit vs Repeat", RequestState: "in_progress",
			ProtocolVersion: domain.RequestProtocolTaskResult,
			CardID:          &cardCandLimit, CardShortID: 223, Title: "Cand Limit Exhausted", BoardStage: "review",
			ActiveTechOp: &domain.KanbanTechOpSummary{
				ID: uuid.NewV4().String(), Kind: domain.TechOpKindCandidateReview,
				Status: domain.TechOpStatusFailed, ErrorCode: "review_failed",
			},
			ReviewBudget: &domain.KanbanReviewBudgetSummary{
				ReviewRequired: &reqTrue, ConsumedRounds: 5, EffectiveMaxRounds: 5, OwnerGrantsRemaining: 3, Exhausted: true,
			},
		}},
	}
	var limitOut bytes.Buffer
	printStatusText(&limitOut, limitReport, "demo", store.ClosedFilterRecent)
	if !strings.Contains(limitOut.String(), "ревью задачи 5/5 · лимит исчерпан") || strings.Contains(limitOut.String(), "повтор причины") {
		t.Fatalf("exhausted mandatory candidate_review must surface explicit budget limit distinct from repeat-stop:\n%s", limitOut.String())
	}
}
