package tui

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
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
	if m.TargetBlockEventID != evA || m.Stage != WriteStageConflict {
		t.Fatalf("409 conflict reload must not silently adopt new block B (%s): stage=%v target=%q", evB, m.Stage, m.TargetBlockEventID)
	}
}

func TestKanbanWriteFollowUpStrictDone(t *testing.T) {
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
	_ = s.HandleKey(Key{Code: KeyEnter}, 24)
	fuSub := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 24)
	if fuSub.Kind != ActionSubmitWrite || fm.FrozenNote != "Поправь краевой случай" || fm.FrozenPath != "/acp/v1/requests/"+kanbanReq2+"/follow-up" {
		t.Fatalf("follow-up submit mismatch: act=%+v fm=%+v", fuSub, fm)
	}
}
