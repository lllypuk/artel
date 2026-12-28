package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func sampleMergeTrainQueue(projID, groupID, item1, item2, item3, req1, req2, req3 string) domain.MergeTrainQueueView {
	return domain.MergeTrainQueueView{
		AsOf:                           "2026-12-27T12:00:00Z",
		ProjectID:                      projID,
		TargetBranch:                   "main",
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           domain.RuntimeDeliveryScopeLocal,
		Items: []domain.MergeTrainItem{
			{
				ID:               item1,
				ProjectID:        projID,
				TargetBranch:     "main",
				DeliveryGroupID:  groupID,
				CurrentRequestID: req1,
				RevisionSeq:      1,
				DeliveryBranch:   domain.MergeTrainBranchName(item1),
				State:            domain.MergeTrainStateMerged,
				MRIID:            "!41",
				MRURL:            "https://git.example/mr/41",
				MRState:          domain.MergeTrainMRStateMerged,
				BaseRevision:     "aaaa1111bbbb2222cccc3333dddd4444eeee5555",
				MergedRevision:   "ffff9999eeee8888dddd7777cccc6666bbbb5555",
				ChecksPassed:     true,
				ReviewPassed:     true,
				CIStatus:         domain.MergeTrainCIPassed,
			},
			{
				ID:               item2,
				ProjectID:        projID,
				TargetBranch:     "main",
				DeliveryGroupID:  groupID,
				CurrentRequestID: req2,
				RevisionSeq:      2,
				DeliveryBranch:   domain.MergeTrainBranchName(item2),
				State:            domain.MergeTrainStateVerifying,
				StaleReason:      domain.MergeTrainReasonBaseDrifted,
				CandidateGen:     2,
				QueuePosition:    1,
				MRIID:            "!42",
				MRURL:            "https://git.example/mr/42",
				MRState:          domain.MergeTrainMRStateOpen,
				BaseRevision:     "ffff9999eeee8888dddd7777cccc6666bbbb5555",
				ChecksPassed:     false,
				ReviewRequired:   true,
				CIStatus:         domain.MergeTrainCIPending,
			},
			{
				ID:               item3,
				ProjectID:        projID,
				TargetBranch:     "main",
				DeliveryGroupID:  groupID,
				CurrentRequestID: req3,
				RevisionSeq:      1,
				DeliveryBranch:   domain.MergeTrainBranchName(item3),
				State:            domain.MergeTrainStateWaitingDependency,
				QueuePosition:    2,
				BlockedByItemID:  item2,
				BlockedByMRIID:   "!42",
			},
		},
		Plans: []domain.MergeTrainPlanProgress{
			{
				GroupID:          groupID,
				TotalTasks:       3,
				MergedTasks:      2,
				RemainingTasks:   1,
				FinalCheckPassed: false,
				PlanAccepted:     false,
			},
		},
	}
}

func TestKanbanMergeTrainIndicatorsAndPreview(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 5, 0, 0, time.UTC)
	st := NewState("https://127.0.0.1:8443")
	st.Secret = "super-secret-token"
	st.Status = StatusFresh
	st.HasSnapshot = true

	projID := uuid.NewV4().String()
	req1 := uuid.NewV4().String()
	req2 := uuid.NewV4().String()
	req3 := uuid.NewV4().String()

	act := st.openKanbanTasks("")
	if act.View != ViewKanbanTasks {
		t.Fatalf("expected ViewKanbanTasks, got %v", act.View)
	}
	st.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  st.CurrentView().KanbanTasks.queryKey(0),
		FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339),
			Projects: []store.KanbanProject{
				{ID: projID, Name: "artel"},
			},
			Tasks: []store.KanbanTaskItem{
				{
					ID:           req1,
					Kind:         "request",
					ProjectID:    projID,
					ProjectName:  "artel",
					RequestID:    req1,
					RequestGoal:  "Задача 1",
					RequestState: "done",
					Title:        "Задача 1",
					BoardStage:   "delivery",
					MergeTrain: &domain.KanbanMergeTrainSummary{
						ItemID:        uuid.NewV4().String(),
						State:         domain.MergeTrainStateVerifying,
						TargetBranch:  "main",
						QueuePosition: 1,
						MRIID:         "!42",
						MRURL:         "https://git.example/mr/42?token=super-secret-token",
						BaseRevision:  "1234567890abcdef1234567890abcdef12345678",
						CIStatus:      domain.MergeTrainCIPending,
						Label:         "!42 · проверяем на новом main",
					},
				},
				{
					ID:           req2,
					Kind:         "request",
					ProjectID:    projID,
					ProjectName:  "artel",
					RequestID:    req2,
					RequestGoal:  "Задача 2",
					RequestState: "done",
					Title:        "Задача 2",
					BoardStage:   "delivery",
					MergeTrain: &domain.KanbanMergeTrainSummary{
						ItemID:         uuid.NewV4().String(),
						State:          domain.MergeTrainStateWaitingDependency,
						TargetBranch:   "main",
						QueuePosition:  2,
						BlockedByMRIID: "!42",
						Label:          "ждёт !42",
					},
				},
				{
					ID:           req3,
					Kind:         "request",
					ProjectID:    projID,
					ProjectName:  "artel",
					RequestID:    req3,
					RequestGoal:  "Задача 3",
					RequestState: "done",
					Title:        "Задача 3",
					BoardStage:   "delivery",
					MergeTrain: &domain.KanbanMergeTrainSummary{
						ItemID:       uuid.NewV4().String(),
						State:        domain.MergeTrainStateAwaitingManualMerge,
						TargetBranch: "main",
						MRIID:        "!43",
						Label:        "!43 · требуется ручное слияние",
					},
				},
			},
		},
	})

	screen := strings.Join(RenderPlainLines(st, 160, 40, now), "\n")
	for _, want := range []string{
		"!42 · проверяем на новом main",
		"ждёт !42",
		"!43 · требуется ручное",
		"поз. #1",
		"база: 12345678",
		"CI: идёт",
		"m очередь MR",
	} {
		if !strings.Contains(screen, want) {
			t.Fatalf("kanban screen missing %q:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "super-secret-token") {
		t.Fatalf("kanban screen leaked secret token:\n%s", screen)
	}

	// Moving selection to task 3 renders the full manual-merge label in the preview line.
	st.HandleKey(Key{Code: KeyDown}, 40)
	st.HandleKey(Key{Code: KeyDown}, 40)
	screen3 := strings.Join(RenderPlainLines(st, 160, 40, now), "\n")
	if !strings.Contains(screen3, "!43 · требуется ручное слияние") {
		t.Fatalf("task 3 preview missing full manual-merge label:\n%s", screen3)
	}

	// Pressing 'm' from Kanban opens ViewMergeTrain scoped to current project filter.
	openAct := st.HandleKey(Key{Code: KeyRune, Rune: 'm'}, 40)
	if openAct.Kind != ActionFetchDetail || openAct.View != ViewMergeTrain {
		t.Fatalf("expected ActionFetchDetail for ViewMergeTrain, got %+v", openAct)
	}
	if st.CurrentView().Kind != ViewMergeTrain {
		t.Fatalf("expected active view ViewMergeTrain, got %v", st.CurrentView().Kind)
	}
}

func TestMergeTrainViewQueueDetailAndNavigation(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 5, 0, 0, time.UTC)
	projID := uuid.NewV4().String()
	groupID := uuid.NewV4().String()
	item1, item2, item3 := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	req1, req2, req3 := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()

	st := NewState("https://127.0.0.1:8443")
	st.Status = StatusFresh
	st.HasSnapshot = true
	st.Snapshot = OverviewSnapshot{
		FetchedAt: now,
		Projects:  []ProjectOverview{{ID: projID, Name: "artel"}},
	}

	act := st.HandleKey(Key{Code: KeyRune, Rune: 'm'}, 40)
	if act.Kind != ActionFetchDetail || act.View != ViewMergeTrain || act.MergeTrainParams == nil {
		t.Fatalf("expected ViewMergeTrain fetch action, got %+v", act)
	}

	q := sampleMergeTrainQueue(projID, groupID, item1, item2, item3, req1, req2, req3)
	st.ApplyMergeTrain(MergeTrainUpdate{
		QueryKey:  mergeTrainParamsKey(*act.MergeTrainParams),
		Mode:      MergeTrainModeQueue,
		Queue:     &q,
		FetchedAt: now,
	})

	queueScreen := strings.Join(RenderPlainLines(st, 140, 40, now), "\n")
	for _, want := range []string{
		"ОЧЕРЕДЬ MR",
		"внешняя поставка выключена",
		"2 из 3 в main · план не принят",
		"в main · !41",
		"!42 · проверяем на новом main",
		"ждёт !42",
	} {
		if !strings.Contains(queueScreen, want) {
			t.Fatalf("queue screen missing %q:\n%s", want, queueScreen)
		}
	}

	// Move to second item (!42) and press Enter to open item detail.
	st.HandleKey(Key{Code: KeyDown}, 40)
	detAct := st.HandleKey(Key{Code: KeyEnter}, 40)
	if detAct.Kind != ActionFetchDetail || detAct.View != ViewMergeTrain || detAct.MergeTrainParams == nil || detAct.MergeTrainParams.Mode != MergeTrainModeItem || detAct.MergeTrainParams.ItemID != item2 {
		t.Fatalf("expected item detail fetch for %s, got %+v", item2, detAct)
	}

	itemDetail := domain.MergeTrainItemDetail{
		Item: domain.MergeTrainItem{
			ID:                             item2,
			ProjectID:                      projID,
			TargetBranch:                   "main",
			CurrentRequestID:               req2,
			RevisionSeq:                    2,
			DeliveryBranch:                 domain.MergeTrainBranchName(item2),
			State:                          domain.MergeTrainStateReconcileRequired,
			CandidateGen:                   2,
			BaseRevision:                   "ffff9999eeee8888dddd7777cccc6666bbbb5555",
			SourceRequestRevision:          "1111222233334444555566667777888899990000",
			AssembledRevision:              "abcdef1234567890abcdef1234567890abcdef12",
			MRIID:                          "!42",
			MRURL:                          "https://git.example/mr/42",
			MRState:                        domain.MergeTrainMRStateOpen,
			ChecksPassed:                   true,
			ReviewRequired:                 true,
			ReviewPassed:                   true,
			EpicCheckRequired:              true,
			PlanFinalCheckProfile:          "epic-final",
			EpicCheckPassed:                true,
			EpicReviewPassed:               false,
			CIStatus:                       domain.MergeTrainCIPassed,
			CIBaseRevision:                 "ffff9999eeee8888dddd7777cccc6666bbbb5555",
			CIHeadRevision:                 "abcdef1234567890abcdef1234567890abcdef12",
			Timings:                        domain.MergeTrainTimings{DevMS: 120000, LocalChecksMS: 30000, ReviewMS: 45000, CIMS: 90000, QueueWaitMS: 15000},
			EffectivePermissions:           domain.DeliveryPermissions{PublishBranch: true, CreatePullRequest: true, MergeTargetBranch: true},
			RuntimeExternalDeliveryEnabled: true,
			RuntimeDeliveryScope:           "external_target",
		},
		Attempts: []domain.MergeTrainAttempt{
			{
				ID:                uuid.NewV4().String(),
				ItemID:            item2,
				AttemptNumber:     1,
				CandidateGen:      1,
				BaseRevision:      "aaaa1111bbbb2222cccc3333dddd4444eeee5555",
				AssembledRevision: "0000111122223333444455556666777788889999",
				Outcome:           domain.MergeTrainAttemptStale,
				InvalidatedReason: domain.MergeTrainReasonBaseDrifted,
			},
		},
		Intents: []domain.MergeTrainIntent{
			{
				ID:                   uuid.NewV4().String(),
				ItemID:               item2,
				Action:               domain.MergeTrainIntentMergeMR,
				CandidateGen:         2,
				State:                domain.RevisionDeliveryStateUnknown,
				ExpectedBaseRevision: "ffff9999eeee8888dddd7777cccc6666bbbb5555",
				ExpectedHeadRevision: "abcdef1234567890abcdef1234567890abcdef12",
				MRIID:                "!42",
				UnknownReason:        "merge_rpc_timeout",
			},
		},
		Revisions: []domain.MergeTrainRevisionLink{
			{ItemID: item2, RequestID: req1, RevisionSeq: 1, AttachedAt: "2026-12-27T11:00:00Z"},
			{ItemID: item2, RequestID: req2, RevisionSeq: 2, AttachedAt: "2026-12-27T11:30:00Z"},
		},
		PlanProgress: &domain.MergeTrainPlanProgress{
			GroupID:          groupID,
			TotalTasks:       3,
			MergedTasks:      3,
			RemainingTasks:   0,
			FinalCheckPassed: true,
			PlanAccepted:     true,
		},
		Recovery: &domain.MergeTrainRecoveryGuide{
			IntentID:           uuid.NewV4().String(),
			Action:             domain.MergeTrainIntentMergeMR,
			UnknownReason:      "merge_rpc_timeout",
			VerifyBranch:       domain.MergeTrainBranchName(item2),
			VerifyBaseRevision: "ffff9999eeee8888dddd7777cccc6666bbbb5555",
			VerifyHeadRevision: "abcdef1234567890abcdef1234567890abcdef12",
			FreezesQueue:       true,
			ResolutionHint:     "run merge-train reconcile",
		},
	}
	st.ApplyMergeTrain(MergeTrainUpdate{
		QueryKey:  mergeTrainParamsKey(*detAct.MergeTrainParams),
		Mode:      MergeTrainModeItem,
		Detail:    &itemDetail,
		FetchedAt: now,
	})

	detailScreen := strings.Join(RenderPlainLines(st, 150, 60, now), "\n")
	for _, want := range []string{
		"ДЕТАЛИ ЭЛЕМЕНТА ОЧЕРЕДИ MR",
		"!42 [open]",
		"3 из 3 в main · план принят",
		"Сквозная проверка плана (epic-final)",
		"Разработка: 2м 00с",
		"Лок. проверки: 30с",
		"Ревью: 45с",
		"CI: 1м 30с",
		"Ожидание очереди: 15с",
		"ТРЕБУЕТСЯ СВЕРКА ВНЕШНЕГО ИСХОДА",
		"merge_rpc_timeout",
		"base_drifted",
		"Ревизии задачи в этом MR (2)",
	} {
		if !strings.Contains(detailScreen, want) {
			t.Fatalf("detail screen missing %q:\n%s", want, detailScreen)
		}
	}

	// Esc returns to queue mode; second Esc pops back to ViewMain.
	backAct := st.HandleKey(Key{Code: KeyEsc}, 40)
	if backAct.Kind != ActionFetchDetail || backAct.MergeTrainParams == nil || backAct.MergeTrainParams.Mode != MergeTrainModeQueue {
		t.Fatalf("expected Esc to return to queue mode, got %+v", backAct)
	}
	st.HandleKey(Key{Code: KeyEsc}, 40)
	if st.CurrentView().Kind != ViewMain {
		t.Fatalf("expected second Esc to return to ViewMain, got %v", st.CurrentView().Kind)
	}
}

func TestClientMergeTrainReadOnlyHTTP(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	projName := "artel"
	projRoot := t.TempDir()
	projRes, err := app.New(db).Execute(ctx, uuid.NewV4().String(), http.MethodPost, "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &projRoot,
	})
	if err != nil || projRes.Status != http.StatusCreated {
		t.Fatalf("create project failed: %+v err=%v", projRes, err)
	}
	snap, err := db.Snapshot(ctx)
	if err != nil || len(snap.Projects) != 1 {
		t.Fatalf("snapshot projects: %v", err)
	}
	projID := snap.Projects[0].ID

	reqRes, err := db.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "Task 1",
	})
	if err != nil {
		t.Fatalf("MutateRequest: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	reqID := req.ID

	enqRes, err := db.EnqueueMergeTrainItem(ctx, uuid.NewV4().String(), store.EnqueueMergeTrainItemInput{
		Actor:        domain.RequestOwner,
		ProjectID:    projID,
		RepoQueueKey: domain.CanonicalRepoQueueKey("local:artel"),
		TargetBranch: "main",
		RequestID:    reqID,
	})
	if err != nil {
		t.Fatalf("EnqueueMergeTrainItem: %v", err)
	}
	var enqPayload struct {
		Item domain.MergeTrainItem `json:"item"`
	}
	if err := json.Unmarshal(enqRes.Body, &enqPayload); err != nil {
		t.Fatalf("unmarshal merge train item: %v", err)
	}
	item := enqPayload.Item
	if item.ID == "" {
		t.Fatalf("expected non-empty item id from %s", string(enqRes.Body))
	}

	mtSvc := app.NewMergeTrainService(db, nil)
	token := strings.Repeat("b", 64)
	var handler http.Handler
	var nonGet atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			nonGet.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	handler = api.Protect(token, host, api.New(ctx, db, api.WithMergeTrain(mtSvc)))

	client, err := NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Drive 'm' and 'Enter' through the live TUI Run loop against the recording
	// HTTP server so both queue list and item detail load end-to-end strictly via GET.
	screen := &fakeScreen{w: 140, h: 40}
	keys := make(chan Key, 8)
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(runCtx, client, screen, keys, nil, RunConfig{RefreshInterval: time.Hour})
	}()

	waitForFrame := func(needle string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(screen.lastFrame(), needle) {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for TUI frame containing %q; last frame:\n%s", needle, screen.lastFrame())
	}

	waitForFrame("artel")
	keys <- Key{Code: KeyRune, Rune: 'm'}
	waitForFrame("ОЧЕРЕДЬ MR")
	waitForFrame(ShortID(item.ID))

	keys <- Key{Code: KeyEnter}
	waitForFrame("ДЕТАЛИ ЭЛЕМЕНТА ОЧЕРЕДИ MR")
	waitForFrame(ShortID(reqID))

	keys <- Key{Code: KeyRune, Rune: 'q'}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := nonGet.Load(); got != 0 {
		t.Fatalf("expected strictly read-only GET calls across live TUI run, observed %d non-GET requests", got)
	}
}
