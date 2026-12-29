package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func TestKanbanDiffHotkeyReadOnlyAndScopeToggle(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	s.WriteEnabled = false
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{{
				ID: "req:" + kanbanReq1, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
				RequestID: kanbanReq1, RequestShortID: 42, RequestGoal: "Diff test", RequestState: "done",
				Title: "Diff test", BoardStage: "done", StageDetail: "done",
			}},
		},
	})

	// Read-only mode: 'w', 's', 'a' MUST be complete no-ops.
	for _, r := range []rune{'w', 's', 'a'} {
		if act := s.HandleKey(Key{Code: KeyRune, Rune: r}, 24); act.Kind != ActionNone || s.CurrentView().Kind != ViewKanbanTasks {
			t.Fatalf("read-only %q must be no-op, got act=%+v view=%v", r, act, s.CurrentView().Kind)
		}
	}

	// 'd' opens read-only ViewRequestDiff with scope=local.
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewRequestDiff || act.RequestID != kanbanReq1 || act.DiffScope != "local" {
		t.Fatalf("expected ViewRequestDiff local fetch, got %+v", act)
	}
	s.ApplyRequestDiff(RequestDiffUpdate{
		RequestID: kanbanReq1, Scope: "local",
		Patch: domain.RequestDiffPatch{
			RequestID: kanbanReq1, ProjectID: kanbanProjA, Scope: "local",
			Range: "aaa..bbb", Available: true, Patch: "+hello diff\n", ChangedFiles: 1,
		},
	})
	diffFrame := Render(s, 100, 20, now)
	if !strings.Contains(diffFrame, "#42") || !strings.Contains(diffFrame, "+hello diff") {
		t.Fatalf("diff view missing #42 or patch content:\n%s", diffFrame)
	}

	// 'c' toggles local -> chain.
	chainAct := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 20)
	if chainAct.Kind != ActionFetchDetail || chainAct.View != ViewRequestDiff || chainAct.DiffScope != "chain" {
		t.Fatalf("expected 'c' to toggle diff scope to chain, got %+v", chainAct)
	}
}

func newWriteKanbanHotkeyTestState(now time.Time) *State {
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	s.WriteEnabled = true
	_ = s.openKanbanTasks("")
	kt := s.CurrentView().KanbanTasks
	c1, c2 := kanbanCard1, kanbanCard2
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(0), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(),
			Tasks: []store.KanbanTaskItem{
				{
					ID: "card:" + c1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestShortID: 1, RequestGoal: "Open multi-card", RequestState: "in_progress",
					CardID: &c1, Title: "Card 1", BoardStage: "development", StageDetail: "development",
				},
				{
					ID: "card:" + c2, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq1, RequestShortID: 1, RequestGoal: "Open multi-card", RequestState: "in_progress",
					CardID: &c2, Title: "Card 2", BoardStage: "development", StageDetail: "development",
				},
				{
					ID: "req:" + kanbanReq2, Kind: "request", ProjectID: kanbanProjA, ProjectName: "Alpha",
					RequestID: kanbanReq2, RequestShortID: 2, RequestGoal: "Done task", RequestState: "done",
					Title: "Done task", BoardStage: "done", StageDetail: "done",
				},
			},
		},
	})
	return s
}

func TestKanbanWriteTreeParentNoSwitchPrimaryTaskAndSwitch409NoOverwrite(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := newWriteKanbanHotkeyTestState(now)
	c1 := kanbanCard1

	// Switch to tree view (Запросы -> Карточки); toggle keeps child card c1 selected,
	// so KeyUp selects the parent request row req:kanbanReq1.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 24)
	_ = s.HandleKey(Key{Code: KeyUp}, 24)

	// 'w' on open request -> NO-OP (0 POST).
	if act := s.HandleKey(Key{Code: KeyRune, Rune: 'w'}, 24); act.Kind != ActionNone || s.CurrentView().Kind != ViewKanbanTasks {
		t.Fatalf("'w' on open request must be no-op, got %+v", act)
	}
	// 's' on parent request row in tree -> NO-OP (must NOT mutate PrimaryTask!).
	if act := s.HandleKey(Key{Code: KeyRune, Rune: 's'}, 24); act.Kind != ActionNone || s.CurrentView().Kind != ViewKanbanTasks {
		t.Fatalf("'s' on tree parent request row must NOT switch PrimaryTask, got %+v", act)
	}

	// Move down to concrete child card c1 -> 's' opens WriteKindSwitchExecutor targeting c1 with frozen block_event_id.
	_ = s.HandleKey(Key{Code: KeyDown}, 24)
	swAct := s.HandleKey(Key{Code: KeyRune, Rune: 's'}, 24)
	if swAct.Kind != ActionLoadWriteTarget || s.CurrentView().Kind != ViewConfirmWrite {
		t.Fatalf("expected 's' on concrete card to open WriteConfirm modal, got act=%+v view=%v", swAct, s.CurrentView().Kind)
	}
	m := s.CurrentView().WriteModal
	if m.Kind != WriteKindSwitchExecutor || m.TargetCardID != c1 {
		t.Fatalf("unexpected switch modal target: kind=%v card=%q", m.Kind, m.TargetCardID)
	}
	evA := uuid.NewV4().String()
	evB := uuid.NewV4().String()
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: m.OpSeq, LoadGen: m.LoadGen, RequestState: "in_progress",
		Profiles:           []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
		ActiveBlockEventID: evA,
	})
	if m.Stage != WriteStageSelect || m.TargetBlockEventID != evA {
		t.Fatalf("expected WriteStageSelect with block_event_id=%s, got stage=%v ev=%q", evA, m.Stage, m.TargetBlockEventID)
	}
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	subAct := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 24)
	if subAct.Kind != ActionSubmitWrite || m.FrozenBlockEventID != evA || m.FrozenCardID != c1 || m.FrozenProfile != "dev-alt" || m.FrozenProfileDigest != strings.Repeat("b", 64) {
		t.Fatalf("switch submit did not freeze exact target/block/digest: act=%+v m=%+v", subAct, m)
	}
	assertSwitch409ConflictRecovery(t, s, m, evA, evB)
}

func assertSwitch409ConflictRecovery(t *testing.T, s *State, m *WriteModalState, evA, evB string) {
	t.Helper()
	// Simulate 409 conflict when block changed A -> B: reload MUST NOT silently overwrite TargetBlockEventID to B!
	s.ApplyWriteSubmitResult(WriteSubmitResult{
		OpSeq: m.OpSeq,
		Err:   &WriteHTTPStatusError{StatusCode: 409, Code: "conflict", Message: "expected_block_event_id mismatch"},
	})
	if m.Stage != WriteStageConflict {
		t.Fatalf("expected WriteStageConflict on 409, got %v", m.Stage)
	}
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: m.OpSeq, LoadGen: m.LoadGen, RequestState: "in_progress",
		Profiles:           []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
		ActiveBlockEventID: evB,
	})
	if m.TargetBlockEventID != evA || m.Stage != WriteStageConflict || !m.SwitchBlockChanged {
		t.Fatalf("409 conflict reload must not silently adopt new block B (%s): stage=%v target=%q changed=%v", evB, m.Stage, m.TargetBlockEventID, m.SwitchBlockChanged)
	}
	// Pressing Enter when block changed A->B MUST NOT return to selection.
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone || m.Stage != WriteStageConflict {
		t.Fatalf("Enter on changed block A->B must stay in WriteStageConflict: act=%+v stage=%v", act, m.Stage)
	}
	// If instead reload confirms the SAME block evA, Enter returns to profile selection.
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: m.OpSeq, LoadGen: m.LoadGen, RequestState: "in_progress",
		Profiles:           []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
		ActiveBlockEventID: evA,
	})
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone || m.Stage != WriteStageSelect {
		t.Fatalf("Enter on unchanged block evA must return to WriteStageSelect: act=%+v stage=%v", act, m.Stage)
	}
}

func TestKanbanWriteFollowUpAndSwitchReceiptReconciliation(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := newWriteKanbanHotkeyTestState(now)

	fuAct := s.openWriteModalForFollowUp(kanbanReq2, "Alpha", "Done task")
	if fuAct.Kind != ActionLoadWriteTarget || s.CurrentView().Kind != ViewConfirmWrite {
		t.Fatalf("expected follow-up modal load, got %+v", fuAct)
	}
	fm := s.CurrentView().WriteModal
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: fm.OpSeq, LoadGen: fm.LoadGen, RequestState: "done",
		RequestResult: &domain.RequestResult{Revision: strings.Repeat("c", 40)},
	})
	if fm.Stage != WriteStageSelect || !fm.EditingNote {
		t.Fatalf("expected WriteStageSelect with EditingNote=true for follow-up, got stage=%v edit=%v", fm.Stage, fm.EditingNote)
	}
	fm.Note = "Поправь краевой случай"
	fm.EditingNote = false
	// Footer rendering MUST NOT mutate FrozenPath before confirmation.
	footer := formatWriteModalFooter(fm, 100)
	if !strings.Contains(footer, "Enter") || fm.FrozenPath != "" {
		t.Fatalf("footer mutated FrozenPath or blank: footer=%q path=%q", footer, fm.FrozenPath)
	}
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	fuSub := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 24)
	if fuSub.Kind != ActionSubmitWrite || fm.FrozenMethod != "ACP" || fm.FrozenPath != "follow-up" || fm.FrozenNote != "Поправь краевой случай" {
		t.Fatalf("follow-up submit must freeze ACP/follow-up receipt identity: act=%+v fm=%+v", fuSub, fm)
	}
	// Follow-up HTTP 409 preserves WriteStageConflict + server diagnostic until explicit Enter!
	s.ApplyWriteSubmitResult(WriteSubmitResult{
		OpSeq: fm.OpSeq,
		Err:   &WriteHTTPStatusError{StatusCode: 409, Code: "conflict", Message: "chain depth limit reached"},
	})
	if fm.Stage != WriteStageConflict {
		t.Fatalf("expected WriteStageConflict on follow-up 409, got %v", fm.Stage)
	}
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: fm.OpSeq, LoadGen: fm.LoadGen, RequestState: "done",
		RequestResult: &domain.RequestResult{Revision: strings.Repeat("c", 40)},
	})
	if fm.Stage != WriteStageConflict || !strings.Contains(fm.ErrorMessage, "chain depth limit") {
		t.Fatalf("follow-up 409 reload must preserve WriteStageConflict and server error: stage=%v err=%q", fm.Stage, fm.ErrorMessage)
	}
	if act := s.HandleKey(Key{Code: KeyEnter}, 24); act.Kind != ActionNone || fm.Stage != WriteStageSelect {
		t.Fatalf("Enter after follow-up conflict review must return to WriteStageSelect: act=%+v stage=%v", act, fm.Stage)
	}
	// Lost response -> store-shaped ACP/follow-up receipt confirms success without re-POSTing.
	fm.EditingNote = false
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 24)
	s.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: fm.OpSeq, Err: context.DeadlineExceeded})
	if fm.Stage != WriteStageUncertain {
		t.Fatalf("expected WriteStageUncertain on lost response, got %v", fm.Stage)
	}
	s.ApplyWriteReceiptResult(WriteReceiptResult{
		OpSeq: fm.OpSeq,
		Receipt: store.MutationReceiptStatus{
			Key: fm.IdempotencyKey, Found: true, Method: "ACP", Path: "follow-up", Status: 201,
		},
	})
	if fm.Stage != WriteStageDone {
		t.Fatalf("store-shaped ACP/follow-up receipt must reconcile to WriteStageDone, got %v (err=%q)", fm.Stage, fm.ErrorMessage)
	}
	_ = s.HandleKey(Key{Code: KeyEsc}, 24)

	assertSwitchExecutorReceiptReconciliation(t, s)
}

func assertSwitchExecutorReceiptReconciliation(t *testing.T, s *State) {
	t.Helper()
	// Switch-executor lost response -> store-shaped ACP/switch-executor receipt confirms WriteStageDone without extra POST.
	c1 := kanbanCard1
	swAct := s.openWriteModalForSwitchExecutor(store.KanbanTaskItem{
		ID: "card:" + c1, Kind: "card", ProjectID: kanbanProjA, ProjectName: "Alpha",
		RequestID: kanbanReq1, RequestGoal: "Open", RequestState: "in_progress", CardID: &c1,
	})
	if swAct.Kind != ActionLoadWriteTarget {
		t.Fatalf("expected switch modal load, got %+v", swAct)
	}
	sm := s.CurrentView().WriteModal
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: sm.OpSeq, LoadGen: sm.LoadGen, RequestState: "in_progress",
		Profiles: []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
	})
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	swSub := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 24)
	if swSub.Kind != ActionSubmitWrite || sm.FrozenMethod != "ACP" || sm.FrozenPath != "switch-executor" {
		t.Fatalf("switch submit must freeze ACP/switch-executor receipt identity: act=%+v sm=%+v", swSub, sm)
	}
	s.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: sm.OpSeq, Err: context.DeadlineExceeded})
	s.ApplyWriteReceiptResult(WriteReceiptResult{
		OpSeq: sm.OpSeq,
		Receipt: store.MutationReceiptStatus{
			Key: sm.IdempotencyKey, Found: true, Method: "ACP", Path: "switch-executor", Status: 200,
		},
	})
	if sm.Stage != WriteStageDone {
		t.Fatalf("store-shaped ACP/switch-executor receipt must reconcile to WriteStageDone, got %v (err=%q)", sm.Stage, sm.ErrorMessage)
	}
}

func TestRunnerSwitchBlockLookupAndDiffSurvivesOverviewRefresh(t *testing.T) {
	c1 := kanbanCard1
	evA := uuid.NewV4().String()
	diffGate := make(chan struct{})
	var diffHits atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(app.ACPProfileCatalogResponse{
				ACPConfigLoaded: true,
				Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-alt", Version: strings.Repeat("b", 64)}},
			})
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:           time.Now().UTC().Format(time.RFC3339Nano),
				Projects:       []store.OverviewProject{},
				OpenRequests:   []store.OverviewOpenRequest{},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers: []store.OverviewBlocker{{
					ProjectID: kanbanProjA, RequestID: kanbanReq1, Participant: c1,
					BlockSource: domain.RequestBlockSourceACP,
				}},
			})
		case "/acp/v1/events":
			_ = json.NewEncoder(w).Encode(store.RequestEventPage{
				Events: []domain.RequestEvent{{
					Seq: 1, EventID: evA, RequestID: kanbanReq1, ProjectID: kanbanProjA,
					Kind: domain.RequestEventWorkBlocked, Participant: c1, BlockSource: domain.RequestBlockSourceACP,
				}},
				NextAfter: 1,
				HasMore:   false,
			})
		case "/v1/requests/" + kanbanReq1 + "/diff":
			diffHits.Add(1)
			<-diffGate
			_ = json.NewEncoder(w).Encode(domain.RequestDiffPatch{
				RequestID: kanbanReq1, ProjectID: kanbanProjA, Scope: "local",
				Range: "a..b", Available: true, Patch: "+survived overview refresh\n", ChangedFiles: 1,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl, err := NewClientWithOptions(localtest.Daemon(t, srv.URL), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", true)
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{
		ctx:      t.Context(),
		client:   cl,
		screen:   &recordingScreen{w: 100, h: 24},
		state:    NewState(srv.URL),
		detailCh: make(chan detailResult, 4),
	}
	r.state.Status = StatusFresh
	r.state.HasSnapshot = true
	r.state.WriteEnabled = true

	// 1. Real store.RequestEventPage block lookup resolves evA accurately.
	res := r.loadFollowUpOrSwitchTarget(t.Context(), 1, 1, WriteModalState{
		Kind: WriteKindSwitchExecutor, RequestID: kanbanReq1, TargetCardID: c1,
	}, domain.Request{ID: kanbanReq1, ProjectID: kanbanProjA, State: "in_progress"})
	if res.Err != nil || res.ActiveBlockEventID != evA {
		t.Fatalf("runner switch block lookup failed on real RequestEventPage: ev=%q want %q err=%v", res.ActiveBlockEventID, evA, res.Err)
	}

	// 2. Open ViewRequestDiff -> start fetch -> overview refresh runs -> in-flight diff MUST NOT be cancelled!
	act := r.state.openRequestDiff(kanbanReq1, 1, "Alpha")
	r.startDetailFetch(pendingDetailAction{action: act})
	r.refreshOpenDetail(false) // simulates overview poll completion while diff is in flight
	close(diffGate)
	det := <-r.detailCh
	if err := r.handleDetailResult(det); err != nil {
		t.Fatalf("handleDetailResult 1: %v", err)
	}
	if !r.state.CurrentView().RequestDiff.Loaded || !strings.Contains(r.state.CurrentView().RequestDiff.Patch.Patch, "+survived overview refresh") {
		t.Fatalf("diff fetch did not survive overview refresh: %+v", r.state.CurrentView().RequestDiff)
	}
	if diffHits.Load() != 1 {
		t.Fatalf("expected exactly 1 diff fetch during non-manual overview refresh, got %d", diffHits.Load())
	}
	// Manual refresh 'r' triggers a fresh diff fetch.
	r.refreshOpenDetail(true)
	det2 := <-r.detailCh
	if err := r.handleDetailResult(det2); err != nil {
		t.Fatalf("handleDetailResult 2: %v", err)
	}
	if diffHits.Load() != 2 {
		t.Fatalf("manual refresh on ViewRequestDiff must re-fetch diff: hits=%d", diffHits.Load())
	}
}
