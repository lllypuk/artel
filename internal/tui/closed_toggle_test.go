package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func assertKanbanRewindAndOverviewToggle(t *testing.T, s *State, kt *KanbanTasksState, now time.Time) {
	t.Helper()
	kt.PageCursors = []string{""}
	kt.After = "2:10:0"
	kt.LoadedQueryKey = ""
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  kt.queryKey(0),
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: []store.KanbanTaskItem{}},
		FetchedAt: now,
	})
	if kt.After != "" || len(kt.PageCursors) != 0 || kt.queryMatchesLoaded(0) {
		t.Fatalf("emptied page 2 must rewind to page 1 and stay pending reload: after=%q cursors=%v", kt.After, kt.PageCursors)
	}

	_ = s.HandleKey(Key{Code: KeyEsc}, 8)
	if s.CurrentView().Kind != ViewMain || !s.ShowAllClosed {
		t.Fatalf("expected ViewMain with ShowAllClosed=true, got view=%v all=%v", s.CurrentView().Kind, s.ShowAllClosed)
	}
	mainAct := s.HandleKey(Key{Code: KeyRune, Rune: 'z'}, 8)
	if mainAct.Kind != ActionRefresh || s.ShowAllClosed {
		t.Fatalf("expected 'z' on ViewMain to toggle back to recent + ActionRefresh, got act=%+v all=%v", mainAct, s.ShowAllClosed)
	}
}

func TestClosedToggleKanbanAndOverviewReadOnlyStaleDropAnd80x8Hint(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true

	if s.closedFilterParam() != store.ClosedFilterRecent {
		t.Fatalf("expected default closed=recent, got %q", s.closedFilterParam())
	}

	act := s.openKanbanTasks("")
	if act.Kind != ActionFetchDetail || act.Closed != store.ClosedFilterRecent {
		t.Fatalf("expected ActionFetchDetail closed=recent, got %+v", act)
	}
	kt := s.CurrentView().KanbanTasks
	recentKey := kt.queryKey(0)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  recentKey,
		Report:    store.KanbanTasksReport{AsOf: now.Format(time.RFC3339Nano), Projects: sampleKanbanProjects(), Tasks: []store.KanbanTaskItem{}},
		FetchedAt: now,
	})
	if emptyFrame := Render(s, 80, 8, now); !strings.Contains(emptyFrame, "Закр.:7д") || !strings.Contains(emptyFrame, "z ") {
		t.Fatalf("empty 80x8 board must show 7d filter and z hint:\n%s", emptyFrame)
	}

	kt.After = "2:10:0"
	kt.PageCursors = []string{""}
	toggleAct := s.HandleKey(Key{Code: KeyRune, Rune: 'я'}, 8)
	if toggleAct.Kind != ActionFetchDetail || toggleAct.Closed != store.ClosedFilterAll || toggleAct.After != "" || len(kt.PageCursors) != 0 {
		t.Fatalf("expected 'я' to toggle closed=all and reset pagination, got act=%+v cursors=%v", toggleAct, kt.PageCursors)
	}
	allKey := kt.queryKey(0)
	if allKey == recentKey {
		t.Fatalf("queryKey must differentiate recent vs all: %q", allKey)
	}
	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: recentKey, Report: sampleKanbanTasksReport(now), FetchedAt: now})
	if kt.queryMatchesLoaded(0) {
		t.Fatal("late recent response polluted closed=all state")
	}

	s.ApplyKanbanTasks(KanbanTasksUpdate{QueryKey: allKey, Report: sampleKanbanTasksReport(now), FetchedAt: now})
	if allFrame := Render(s, 80, 8, now); !strings.Contains(allFrame, "Закр.:все") {
		t.Fatalf("80x8 board after toggle must show Закр.:все:\n%s", allFrame)
	}
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 8)
	if treeFrame := Render(s, 80, 8, now); !strings.Contains(treeFrame, "Закр.:все") {
		t.Fatalf("80x8 tree view must show Закр.:все:\n%s", treeFrame)
	}
	assertKanbanRewindAndOverviewToggle(t, s, kt, now)
}

type closedToggleCounters struct {
	posts, recentOv, allOv, recentKB, allKB atomic.Int32
}

func (c *closedToggleCounters) handler(now time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			c.posts.Add(1)
			http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
			return
		}
		closed := r.URL.Query().Get("closed")
		switch r.URL.Path {
		case "/v1/overview":
			switch closed {
			case store.ClosedFilterRecent:
				c.recentOv.Add(1)
			case store.ClosedFilterAll:
				c.allOv.Add(1)
			}
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf: now.Format(time.RFC3339Nano), Projects: []store.OverviewProject{},
				OpenRequests: []store.OverviewOpenRequest{}, QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests: []store.OverviewDoneRequest{}, OpenQuestions: []store.OverviewQuestion{}, Blockers: []store.OverviewBlocker{},
			})
		case "/v1/kanban/tasks":
			switch closed {
			case store.ClosedFilterRecent:
				c.recentKB.Add(1)
			case store.ClosedFilterAll:
				c.allKB.Add(1)
			}
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf: now.Format(time.RFC3339Nano), Projects: []store.KanbanProject{}, Tasks: []store.KanbanTaskItem{},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func drainOverviewAndDetail(t *testing.T, r *runner) {
	t.Helper()
	select {
	case res := <-r.overviewCh:
		if err := r.handleOverviewResult(res); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for overview")
	}
	select {
	case det := <-r.detailCh:
		if err := r.handleDetailResult(det); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for kanban")
	}
}

func TestRunnerClosedToggleZeroPostsAndPreservesOpenRequestAndWriteModal(t *testing.T) {
	now := time.Now().UTC()
	var cnt closedToggleCounters
	srv := localtest.NewServer(t, cnt.handler(now))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	st := NewState(srv.URL)
	st.openKanbanTasks("")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &runner{
		ctx:                ctx,
		client:             client,
		screen:             &recordingScreen{w: 80, h: 8},
		state:              st,
		overviewCh:         make(chan overviewResult, 4),
		detailCh:           make(chan detailResult, 4),
		filesCh:            make(chan requestFilesResult, 2),
		writeCh:            make(chan writeEvent, 2),
		wakeCh:             make(chan struct{}, 1),
		authErrCh:          make(chan struct{}, 1),
		detailFingerprints: make(map[string]string),
	}
	defer r.cancelOverviewFetch()
	defer r.cancelDetailFetch()

	r.startOverviewFetch()
	r.startDetailFetch(pendingDetailAction{action: st.CurrentView().KanbanTasks.fetchAction(0), force: true})
	drainOverviewAndDetail(t, r)

	if _, err := r.handleKeyEvent(Key{Code: KeyRune, Rune: 'z'}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleOverviewResult(overviewResult{epoch: 0, closedMode: store.ClosedFilterRecent}); err != nil {
		t.Fatal(err)
	}
	drainOverviewAndDetail(t, r)

	if cnt.posts.Load() != 0 {
		t.Fatalf("expected 0 POST requests on z toggle, got %d", cnt.posts.Load())
	}
	if cnt.recentOv.Load() < 1 || cnt.allOv.Load() < 1 || cnt.recentKB.Load() < 1 || cnt.allKB.Load() < 1 {
		t.Fatalf("expected both recent and all queries, got ov=(%d,%d) kb=(%d,%d)",
			cnt.recentOv.Load(), cnt.allOv.Load(), cnt.recentKB.Load(), cnt.allKB.Load())
	}

	st.Views = append(st.Views,
		ViewFrame{Kind: ViewRequest, Request: &RequestDetail{RequestID: kanbanReq1}},
		ViewFrame{Kind: ViewConfirmWrite, WriteModal: &WriteModalState{RequestID: kanbanReq1, RequestGoal: "locked-target"}},
	)
	st.ApplySnapshot(OverviewSnapshot{FetchedAt: now}, nil)
	if len(st.Views) < 3 || st.CurrentView().Kind != ViewConfirmWrite || st.CurrentView().WriteModal.RequestID != kanbanReq1 {
		t.Fatalf("refresh altered open ViewRequest/ViewConfirmWrite stack: %+v", st.Views)
	}
}

func TestOverviewClosedModeMismatchHidesStaleDoneUntilRefreshSucceeds(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ShowAllClosed = true
	s.DoneExpanded = true
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt:  now,
		ClosedMode: store.ClosedFilterAll,
		DoneRequests: []RequestRow{{
			Key: "req:old-10d", RequestID: kanbanReq1, ProjectName: "Alpha", Goal: "Old 10d task", State: "done",
		}},
	}, nil)
	if len(s.SelectableRows()) != 2 {
		t.Fatalf("expected toggle:done + old done row under closed=all, got %d", len(s.SelectableRows()))
	}

	// Switch all -> recent (7d); before fresh Overview arrives (or after 503 failure),
	// stale 10d done task MUST NOT appear or remain selectable under the 7d header (#633).
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'z'}, 24)
	if act.Kind != ActionRefresh || s.ShowAllClosed {
		t.Fatalf("expected toggle to recent + refresh, got act=%+v all=%v", act, s.ShowAllClosed)
	}
	s.ApplySnapshot(OverviewSnapshot{}, ErrUnavailable)
	if len(s.SelectableRows()) != 0 {
		t.Fatalf("stale closed=all DoneRequests must not be selectable after switching to recent + 503: %+v", s.SelectableRows())
	}
	pendingFrame := Render(s, 100, 16, now)
	if strings.Contains(pendingFrame, "Old 10d task") || !strings.Contains(pendingFrame, "обновление данных") {
		t.Fatalf("stale old done task leaked under 7d label:\n%s", pendingFrame)
	}

	// Once recent snapshot arrives empty, render explains 7d filter instead of claiming no requests exist at all.
	s.ApplySnapshot(OverviewSnapshot{FetchedAt: now.Add(time.Second), ClosedMode: store.ClosedFilterRecent}, nil)
	emptyRecentFrame := Render(s, 100, 16, now.Add(time.Second))
	if !strings.Contains(emptyRecentFrame, "7д") || !strings.Contains(emptyRecentFrame, "z") {
		t.Fatalf("empty recent overview must mention 7d filter and z toggle:\n%s", emptyRecentFrame)
	}
}
