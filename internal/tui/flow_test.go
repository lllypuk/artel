package tui

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func sampleFlowReport(projectID, unitWIP, unitWait, reqWIP, reqWait string) store.ProjectFlowMetricsReport {
	med := float64((60 * time.Minute).Milliseconds())
	minMS := (40 * time.Minute).Milliseconds()
	maxMS := (80 * time.Minute).Milliseconds()
	ageMS := (45 * time.Minute).Milliseconds()
	avgAge := float64(ageMS)
	waitStart := float64((10 * time.Minute).Milliseconds())
	committed := "2026-12-25T09:10:00Z"
	awaiting := "2026-12-25T09:40:00Z"
	nextCur := "cursor-page-2"

	return store.ProjectFlowMetricsReport{
		ProjectID:  projectID,
		SnapshotID: "snap-1",
		Window: store.FlowMetricsWindow{
			AsOf:     "2026-12-25T09:55:00Z",
			From:     "2026-12-01T00:00:00Z",
			To:       "2026-12-25T09:55:00Z",
			Timezone: "UTC",
			Bucket:   store.FlowBucketDay,
		},
		Summary: store.FlowSummary{
			Throughput: store.FlowBucketThroughput{Total: 2, LocalAcceptance: 1, TargetBranch: 1, ExternalAssisted: 1},
			LeadTime: store.FlowLeadTimeByBoundary{
				All: store.FlowLeadTimeDistribution{Count: 2, MedianMS: &med, MinMS: &minMS, MaxMS: &maxMS},
			},
			WIP:           2,
			StateCounts:   store.FlowCFDCounts{Incoming: 1, InProgress: 1, AwaitingDelivery: 1, Delivered: 2, Cancelled: 0, Total: 5},
			OpenWIPAgeMS:  store.DurationSummary{TotalCount: 2, KnownCount: 2, AvgMS: &avgAge},
			WaitToStartMS: store.DurationSummary{TotalCount: 4, KnownCount: 4, AvgMS: &waitStart},
			Waits: store.FlowWaitsBreakdown{
				DecisionWaitMS:             (10 * time.Minute).Milliseconds(),
				CheckWaitMS:                (15 * time.Minute).Milliseconds(),
				DecisionAndCheckCombinedMS: (20 * time.Minute).Milliseconds(),
				DecisionAndCheckOverlapMS:  (5 * time.Minute).Milliseconds(),
				HumanResponderWaitMS:       (10 * time.Minute).Milliseconds(),
			},
			Autonomy: store.FlowAutonomySummary{
				LinkedRequestsCreated: 4, AutonomousAccepted: 2,
				DeliveredUnitsInWindow: 2, ExternalAssistedDeliveredUnits: 1,
			},
		},
		Series: []store.FlowSeriesBucket{
			{
				Label:      "2026-12-25",
				Start:      "2026-12-25T00:00:00Z",
				End:        "2026-12-25T09:55:00Z",
				Throughput: store.FlowBucketThroughput{Total: 2, LocalAcceptance: 1, TargetBranch: 1},
				CFD:        store.FlowCFDCounts{Incoming: 1, InProgress: 1, AwaitingDelivery: 1, Delivered: 2, Total: 5},
			},
		},
		List: &store.FlowListPage{
			Kind:       store.FlowListWIP,
			Total:      2,
			Limit:      25,
			NextCursor: &nextCur,
			Items: []store.FlowUnitListItem{
				{
					UnitID:           unitWIP,
					State:            store.FlowUnitStateInProgress,
					Boundary:         domain.FlowBoundaryTargetBranch,
					TargetBranch:     "main",
					ArrivedAt:        "2026-12-25T09:00:00Z",
					CommittedAt:      &committed,
					AgeMS:            &ageMS,
					CurrentRequestID: reqWIP,
					AttemptsCount:    1,
					ActiveCardStages: []string{"development", "review"},
					WaitReasons:      []string{"owner_decision"},
					RequiredAction:   "answer_decision",
				},
				{
					UnitID:           unitWait,
					State:            store.FlowUnitStateAwaitingDelivery,
					Boundary:         domain.FlowBoundaryTargetBranch,
					TargetBranch:     "main",
					ArrivedAt:        "2026-12-25T08:00:00Z",
					CommittedAt:      &committed,
					AgeMS:            &ageMS,
					AwaitingSince:    &awaiting,
					CurrentRequestID: reqWait,
					AttemptsCount:    2,
					WaitReasons:      []string{"awaiting_delivery"},
					RequiredAction:   "confirm_delivery",
				},
			},
		},
		Unit: &store.FlowUnitHistory{
			Item: store.FlowUnitListItem{
				UnitID:           unitWIP,
				State:            store.FlowUnitStateInProgress,
				Boundary:         domain.FlowBoundaryTargetBranch,
				TargetBranch:     "main",
				ArrivedAt:        "2026-12-25T09:00:00Z",
				CommittedAt:      &committed,
				AgeMS:            &ageMS,
				CurrentRequestID: reqWIP,
				ActiveCardStages: []string{"development", "review"},
				WaitReasons:      []string{"owner_decision"},
				RequiredAction:   "answer_decision",
			},
			Attempts: []store.FlowAttemptHistory{
				{AttemptSeq: 1, RequestID: reqWIP, State: "in_progress", ReworkReturns: 1, UnblockCount: 0, ReviewRounds: 1},
			},
		},
	}
}

// Observable failure: TUI flow drill-down (main -> summary -> list -> unit ->
// request report -> back) could lose selection/filters, misrender parallel card
// stages, fail Russian/English keys, or jump into a foreign project's request.
func TestTUIFlowNavigationDrillDownParityAndForeignGuard(t *testing.T) {
	p1 := uuid.NewV4().String()
	p2 := uuid.NewV4().String()
	unitWIP := uuid.NewV4().String()
	unitWait := uuid.NewV4().String()
	reqWIP := uuid.NewV4().String()
	reqWait := uuid.NewV4().String()
	foreignReq := uuid.NewV4().String()

	st := NewState("http://127.0.0.1:7331")
	st.ApplySnapshot(OverviewSnapshot{
		Projects: []ProjectOverview{
			{ID: p1, Name: "Alpha"},
			{ID: p2, Name: "Beta"},
		},
		ActiveRequests: []RequestRow{
			{Key: "req:" + reqWIP, ProjectID: p1, ProjectName: "Alpha", RequestID: reqWIP, State: "in_progress"},
			{Key: "req:" + foreignReq, ProjectID: p2, ProjectName: "Beta", RequestID: foreignReq, State: "in_progress"},
		},
	}, nil)

	// Open Flow via Russian 'а' key.
	act := st.HandleKey(Key{Code: KeyRune, Rune: 'а'}, 20)
	if act.Kind != ActionFetchDetail || act.View != ViewFlow || act.FlowParams == nil || act.FlowParams.ProjectID != p1 {
		t.Fatalf("expected flow fetch for p1, got %+v", act)
	}
	rep := sampleFlowReport(p1, unitWIP, unitWait, reqWIP, reqWait)
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})

	// Summary screen matches exact server numbers (throughput=2, median=1h0m, WIP=2, overlap=5m).
	sumText := strings.Join(RenderPlainLines(st, 100, 30, time.Now()), "\n")
	for _, want := range []string{"Поставки: 2", "1h0m", "WIP: 2", "пересеч.5m", "CFD 1|1|1|2|0"} {
		if !strings.Contains(sumText, want) {
			t.Fatalf("summary missing %q:\n%s", want, sumText)
		}
	}

	// Switch to week bucket via Russian 'ц': old daily report must be cleared so daily series never renders under weekly heading.
	act = st.HandleKey(Key{Code: KeyRune, Rune: 'ц'}, 20)
	if act.FlowParams == nil || act.FlowParams.Bucket != store.FlowBucketWeek || st.CurrentView().Flow.Report != nil {
		t.Fatalf("expected week bucket with cleared daily report on 'ц', got act=%+v rep=%+v", act, st.CurrentView().Flow.Report)
	}
	act = st.HandleKey(Key{Code: KeyRune, Rune: 'd'}, 20)
	if act.FlowParams == nil || act.FlowParams.Bucket != store.FlowBucketDay {
		t.Fatalf("expected day bucket on 'd', got %+v", act)
	}
	// Opening Help ('?') while a flow fetch is in flight must still apply the arriving response to the underlying Flow frame.
	flowKey := st.CurrentView().Flow.ActiveQuery
	st.HandleKey(Key{Code: KeyRune, Rune: '?'}, 20)
	if st.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp on '?', got %s", st.CurrentView().Kind)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: flowKey, Report: rep})
	st.HandleKey(Key{Code: KeyEsc}, 20)
	if st.CurrentView().Kind != ViewFlow || st.CurrentView().Flow.Loading || st.CurrentView().Flow.Report == nil {
		t.Fatalf("closing Help must reveal loaded Flow report without stuck Loading: %+v", st.CurrentView().Flow)
	}

	assertTUIFlowDrillDownAndBack(t, st, rep, p1, unitWIP, reqWIP, foreignReq)
}

func assertTUIFlowDrillDownAndBack(t *testing.T, st *State, rep store.ProjectFlowMetricsReport, p1, unitWIP, reqWIP, foreignReq string) {
	t.Helper()
	// Enter opens WIP list using the same snapshot_id; verify single age + both parallel stages + awaiting_delivery date.
	act := st.HandleKey(Key{Code: KeyEnter}, 20)
	if act.FlowParams == nil || act.FlowParams.List != store.FlowListWIP || act.FlowParams.SnapshotID != "snap-1" {
		t.Fatalf("expected WIP list fetch pinned to snap-1, got %+v", act)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})
	listText := strings.Join(RenderPlainLines(st, 110, 24, time.Now()), "\n")
	for _, want := range []string{"возр:45m", "стад:development,review", "принят:2026-12-25T09:40"} {
		if !strings.Contains(listText, want) {
			t.Fatalf("WIP list missing %q:\n%s", want, listText)
		}
	}

	// Next page ('n') while pending blocks duplicate 'n' or 'Enter' until fresh page arrives.
	nextAct := st.HandleKey(Key{Code: KeyRune, Rune: 'n'}, 20)
	if nextAct.FlowParams == nil || nextAct.FlowParams.After != "cursor-page-2" {
		t.Fatalf("expected next cursor fetch, got %+v", nextAct)
	}
	if dupNext := st.HandleKey(Key{Code: KeyRune, Rune: 'n'}, 20); dupNext.Kind != ActionNone {
		t.Fatalf("duplicate 'n' while page fetch pending must be ignored, got %+v", dupNext)
	}
	if pendingEnter := st.HandleKey(Key{Code: KeyEnter}, 20); pendingEnter.Kind != ActionNone {
		t.Fatalf("Enter while page fetch pending must not open obsolete row, got %+v", pendingEnter)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})
	prevAct := st.HandleKey(Key{Code: KeyRune, Rune: 'b'}, 20)
	if prevAct.FlowParams == nil || prevAct.FlowParams.After != "" {
		t.Fatalf("expected back page fetch with empty cursor, got %+v", prevAct)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})

	// Enter unit history -> Enter existing RequestReport -> Esc back preserves SelectedUnitID.
	assertTUIFlowUnitAndBackPreservation(t, st, rep, p1, unitWIP, reqWIP, foreignReq)
}

func assertTUIFlowUnitAndBackPreservation(t *testing.T, st *State, rep store.ProjectFlowMetricsReport, p1, unitWIP, reqWIP, foreignReq string) {
	t.Helper()
	act := st.HandleKey(Key{Code: KeyEnter}, 20)
	if act.FlowParams == nil || act.FlowParams.UnitID != unitWIP {
		t.Fatalf("expected unit history fetch for %s, got %+v", unitWIP, act)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})
	reqAct := st.HandleKey(Key{Code: KeyEnter}, 20)
	if reqAct.View != ViewRequestReport || reqAct.RequestID != reqWIP {
		t.Fatalf("expected ViewRequestReport for %s, got %+v", reqWIP, reqAct)
	}
	st.HandleKey(Key{Code: KeyEsc}, 20)
	if cur := st.CurrentView(); cur.Kind != ViewFlow || cur.Flow.Mode != FlowModeUnit || cur.Flow.SelectedUnitID != unitWIP {
		t.Fatalf("Esc did not preserve flow unit state: %+v", cur)
	}
	st.HandleKey(Key{Code: KeyEsc}, 20)
	if cur := st.CurrentView(); cur.Kind != ViewFlow || cur.Flow.Mode != FlowModeList || cur.Flow.SelectedUnitID != unitWIP {
		t.Fatalf("Esc did not preserve flow list selection: %+v", cur)
	}
	if foreignAct := st.openFlowRequestReport(p1, foreignReq); foreignAct.Kind != ActionNone {
		t.Fatalf("foreign project request jump must be blocked, got %+v", foreignAct)
	}
}

// Observable failure: narrow terminals, empty projects, stale_snapshot, or
// out-of-order responses after switching projects could panic or mix project data.
func TestTUIFlowEdgeStatesNarrowEmptyStaleAndProjectSwitch(t *testing.T) {
	p1 := uuid.NewV4().String()
	p2 := uuid.NewV4().String()
	st := NewState("http://127.0.0.1:7331")
	st.ApplySnapshot(OverviewSnapshot{
		Projects: []ProjectOverview{{ID: p1, Name: "P1"}, {ID: p2, Name: "P2"}},
	}, nil)

	st.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 12)
	oldKey := st.CurrentView().Flow.ActiveQuery

	// Switch project to P2 before P1 response arrives -> late P1 response must be ignored!
	st.HandleKey(Key{Code: KeyRune, Rune: 'p'}, 12)
	st.ApplyFlow(FlowUpdate{QueryKey: oldKey, Report: store.ProjectFlowMetricsReport{ProjectID: p1, SnapshotID: "s1", Series: []store.FlowSeriesBucket{}}})
	if st.CurrentView().Flow.Report != nil {
		t.Fatal("stale response from previous project must be discarded")
	}

	// Empty project renders distinct no-data state cleanly on narrow 24x10 terminal.
	st.ApplyFlow(FlowUpdate{
		QueryKey: st.CurrentView().Flow.ActiveQuery,
		Report: store.ProjectFlowMetricsReport{
			ProjectID: p2, SnapshotID: "s2",
			Window: store.FlowMetricsWindow{AsOf: "2026-12-25T10:00:00Z", From: "2026-12-01T00:00:00Z", To: "2026-12-25T10:00:00Z", Timezone: "UTC", Bucket: "day"},
			Series: []store.FlowSeriesBucket{},
		},
	})
	narrow := RenderPlainLines(st, 24, 10, time.Now())
	if len(narrow) != 10 {
		t.Fatalf("expected 10 rendered lines on 24x10 terminal, got %d", len(narrow))
	}

	// Stale snapshot notice and error state are distinguished clearly, and stale navigation is blocked until manual refresh.
	st.CurrentView().Flow.Mode = FlowModeList
	st.CurrentView().Flow.ListKind = store.FlowListWIP
	st.CurrentView().Flow.CurrentCursor = "c-2"
	st.CurrentView().Flow.CursorStack = []string{""}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Err: ErrFlowStaleSnapshot})
	if !st.CurrentView().Flow.Stale || st.CurrentView().Flow.StaleNotice == "" || st.CurrentView().Flow.LoadError != "" || st.CurrentView().Flow.CurrentCursor != "" {
		t.Fatalf("expected stale state with cleared cursor and no load error: %+v", st.CurrentView().Flow)
	}
	if act := st.HandleKey(Key{Code: KeyEnter}, 12); act.Kind != ActionNone {
		t.Fatalf("stale list Enter must be blocked until refresh, got %+v", act)
	}
	if act := st.HandleKey(Key{Code: KeyRune, Rune: 'r'}, 12); act.Kind != ActionRefresh {
		t.Fatalf("expected ActionRefresh on 'r', got %+v", act)
	}
	refAct := st.CurrentView().Flow.prepareManualRefresh(st.CurrentView())
	if refAct.Kind != ActionFetchDetail || refAct.FlowParams == nil || refAct.FlowParams.SnapshotID != "" || refAct.FlowParams.List != "" {
		t.Fatalf("manual refresh after stale must reset to fresh summary: %+v", refAct)
	}
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Err: errors.New("connection lost")})
	if !strings.Contains(st.CurrentView().Flow.LoadError, "connection lost") {
		t.Fatalf("expected load error message, got %q", st.CurrentView().Flow.LoadError)
	}
}

// Observable failure: selecting a row below the visible portion of a full list
// page in a short terminal could leave the selection off-screen while Enter
// opens an unseen unit.
func TestTUIFlowListViewportScrollKeepsSelectionVisible(t *testing.T) {
	p1 := uuid.NewV4().String()
	st := NewState("http://127.0.0.1:7331")
	st.ApplySnapshot(OverviewSnapshot{Projects: []ProjectOverview{{ID: p1, Name: "ScrollProj"}}}, nil)

	items := make([]store.FlowUnitListItem, 25)
	for i := range items {
		items[i] = store.FlowUnitListItem{
			UnitID:           uuid.NewV4().String(),
			State:            store.FlowUnitStateInProgress,
			Boundary:         domain.FlowBoundaryLocalAcceptance,
			ArrivedAt:        "2026-12-25T09:00:00Z",
			CurrentRequestID: uuid.NewV4().String(),
		}
	}
	rep := store.ProjectFlowMetricsReport{
		ProjectID:  p1,
		SnapshotID: "snap-scroll",
		Window:     store.FlowMetricsWindow{AsOf: "2026-12-25T10:00:00Z", From: "2026-12-01T00:00:00Z", To: "2026-12-25T10:00:00Z", Timezone: "UTC", Bucket: "day"},
		Series:     []store.FlowSeriesBucket{},
		List:       &store.FlowListPage{Kind: store.FlowListWIP, Total: 25, Limit: 25, Items: items},
	}

	st.HandleKey(Key{Code: KeyRune, Rune: 'f'}, 12)
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})
	st.HandleKey(Key{Code: KeyEnter}, 12) // open WIP list
	st.ApplyFlow(FlowUpdate{QueryKey: st.CurrentView().Flow.ActiveQuery, Report: rep})

	// Move down to row 20 (well below a 12-line terminal viewport) and render.
	for range 20 {
		st.HandleKey(Key{Code: KeyDown}, 12)
	}
	frame := strings.Join(RenderPlainLines(st, 80, 12, time.Now()), "\n")
	wantPrefix := shortFlowID(items[20].UnitID)
	if !strings.Contains(frame, "> "+wantPrefix) {
		t.Fatalf("selected row 20 (%s) must scroll into view in 12-line terminal:\n%s", wantPrefix, frame)
	}
	act := st.HandleKey(Key{Code: KeyEnter}, 12)
	if act.FlowParams == nil || act.FlowParams.UnitID != items[20].UnitID {
		t.Fatalf("Enter must open scrolled-to row 20 (%s), got %+v", items[20].UnitID, act)
	}

	// Runner regression: opening ViewHelp while a pinned Flow fetch is in flight
	// must NOT cancel the matching in-flight Flow fetch on background refresh.
	r := &runner{
		state:          st,
		detailInFlight: true,
		detailTarget:   st.CurrentView().Flow.ActiveQuery,
		detailSeq:      7,
	}
	st.HandleKey(Key{Code: KeyRune, Rune: '?'}, 12)
	if st.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp, got %s", st.CurrentView().Kind)
	}
	r.refreshOpenDetail(false)
	if !r.detailInFlight || r.detailSeq != 7 {
		t.Fatalf("ViewHelp refresh cancelled matching in-flight Flow fetch: inFlight=%v seq=%d", r.detailInFlight, r.detailSeq)
	}
}

// Observable failure: TUI Client.GetProjectFlow could diverge from daemon HTTP
// JSON contract or fail to detect HTTP 409 stale_snapshot.
func TestTUIClientGetProjectFlowHTTPParityAndStaleSnapshot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tui-flow.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	token := strings.Repeat("a", 64)
	var handler http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(strings.TrimPrefix(srv.URL, "https://"), "http://")
	handler = api.Protect(token, host, api.New(t.Context(), s))

	projName := "TUI Flow"
	projRoot := t.TempDir()
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &projRoot,
	})
	if err != nil || projRes.Status != http.StatusCreated {
		t.Fatalf("create project failed: %+v err=%v", projRes, err)
	}
	snap, err := s.Snapshot(t.Context())
	if err != nil || len(snap.Projects) != 1 {
		t.Fatal(err)
	}
	projID := snap.Projects[0].ID
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "tui flow request", FlowTargetBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}

	client, err := NewClient(localtest.Daemon(t, srv.URL), token)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := client.GetProjectFlow(t.Context(), FlowFetchParams{ProjectID: projID, Bucket: store.FlowBucketDay})
	if err != nil {
		t.Fatalf("GetProjectFlow failed: %v", err)
	}
	if rep.ProjectID != projID || rep.Summary.StateCounts.Incoming != 1 {
		t.Fatalf("unexpected TUI flow report: %+v", rep)
	}

	// Mutating project creates stale snapshot -> client returns ErrFlowStaleSnapshot.
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "second request",
	}); err != nil {
		t.Fatal(err)
	}
	_, err = client.GetProjectFlow(t.Context(), FlowFetchParams{ProjectID: projID, SnapshotID: rep.SnapshotID, List: store.FlowListAll})
	if !errors.Is(err, ErrFlowStaleSnapshot) {
		t.Fatalf("expected ErrFlowStaleSnapshot, got %v", err)
	}
}
