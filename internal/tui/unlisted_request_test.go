package tui

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestViewRequestUnlistedInProgressQueues(t *testing.T) {
	now := time.Now()
	s, d := unlistedInProgressFixture(now)
	q := &d.Metrics.Live.Queued[0]
	assertUnlistedLiveText(t, s, d, now, "разраб · Разработка · Готово к запуску")

	d.Cards[0].DependsOn = []string{"dep1"}
	d.Cards = append(d.Cards, domain.RequestCard{ID: "dep1", RequestID: "r1", State: "development"})
	d.Metrics.Live.DependencyWaiting = []store.LiveDependencyWaitItem{{
		ProjectID: "p1", RequestID: "r1", CardID: "card-a", Stage: "development", UnfinishedDependencies: []string{"dep1"},
	}}
	assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
	q.QueueReason = "directed_message"
	assertUnlistedLiveText(t, s, d, now, "Адресованное сообщение ожидает запуска", "Карточка card-a ждёт dep1")

	retry := now.Add(2 * time.Second)
	q.QueueReason = "setup_retry_backoff"
	q.RetryAfter = strPtr(retry.UTC().Format(time.RFC3339Nano))
	assertUnlistedLiveText(t, s, d, now, "повтор после "+*q.RetryAfter, "Карточка card-a ждёт dep1")
	r := runner{state: s}
	if next := r.nextRequestQueueRefresh(d, now, now.Add(10*time.Second)); !next.Equal(retry) {
		t.Fatalf("next refresh = %v, want %v", next, retry)
	}
	if !r.requestLivePoll(d) || r.canRefreshRequestMetricsAlone(d) {
		t.Fatal("omitted in_progress request needs periodic paired reads")
	}
	assertUnlistedLiveText(t, s, d, retry, "ожидается обновление")

	d.Cards[1].State = "done"
	assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
}

func TestViewRequestUnlistedInProgressNeedsPriorityCoverage(t *testing.T) {
	now := time.Now()
	s, d := unlistedInProgressFixture(now)
	d.Metrics.Live.Queued = nil
	d.Metrics.Live.Running = []store.LiveRunningItem{{
		ProjectID: "p1", RequestID: "r1", Participant: "card-a", Role: "developer", RequestState: "in_progress",
		CardID: strPtr("card-a"), CardStage: strPtr("development"), ClaimID: "claim-a", TurnPhase: "running",
	}}
	assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")

	s.Views = append(s.Views, ViewFrame{Kind: ViewRequest, Request: d})
	partial := s.Snapshot
	partial.ActiveTruncated = true
	s.ApplySnapshot(partial, nil)
	assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
	d.metricsOverview = requestLiveKey(partial, d.RequestID)
	assertUnlistedLiveText(t, s, d, now, "разраб · Разработка · ход запущен")

	first := d.Metrics.Live.Running[0]
	for _, invalid := range []struct {
		name   string
		change func(*store.LiveRunningItem)
	}{
		{"missing claim", func(turn *store.LiveRunningItem) { turn.ClaimID = "" }},
		{"old phase", func(turn *store.LiveRunningItem) { turn.TurnPhase = "ended" }},
		{"wrong role", func(turn *store.LiveRunningItem) { turn.Role = domain.Coordinator }},
		{"wrong stage", func(turn *store.LiveRunningItem) { turn.CardStage = strPtr("planned") }},
		{"wrong card", func(turn *store.LiveRunningItem) { turn.CardID = strPtr("card-b") }},
		{"wrong request", func(turn *store.LiveRunningItem) { turn.RequestID = "r2" }},
		{"wrong project", func(turn *store.LiveRunningItem) { turn.ProjectID = "p2" }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			turn := first
			invalid.change(&turn)
			d.Metrics.Live.Running[0] = turn
			assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
		})
	}
	first.ClaimID, first.TurnPhase = "claim-b", "setup"
	d.Metrics.Live.Running[0] = first
	assertUnlistedLiveText(t, s, d, now, "разраб · Разработка · подготовка")
}

func TestViewRequestUnlistedInProgressNeedsCurrentDetails(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(*State, *RequestDetail)
	}{
		{"complete open list and truncated history", func(s *State, _ *RequestDetail) { s.Snapshot.OpenTruncated = false }},
		{"archived project", func(s *State, _ *RequestDetail) { s.Snapshot.Projects = nil }},
		{"disconnected", func(s *State, _ *RequestDetail) { s.Status = StatusDisconnected }},
		{"stale context", func(_ *State, d *RequestDetail) { d.metricsOverview = "" }},
		{"other selection", func(_ *State, d *RequestDetail) { d.Metrics.RequestID = "r2" }},
		{"state conflict", func(_ *State, d *RequestDetail) { d.Request.State = "todo" }},
		{"unconfirmed card", func(_ *State, d *RequestDetail) { d.CardsFailed = true }},
		{"unconfirmed review", func(_ *State, d *RequestDetail) { d.ReviewsFailed = true }},
		{"unconfirmed metrics", func(_ *State, d *RequestDetail) { d.MetricsFailed = true }},
		{"stale card stage", func(_ *State, d *RequestDetail) { d.Cards[0].State = "done" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, d := unlistedInProgressFixture(now)
			tc.change(s, d)
			assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
		})
	}

	s, d := unlistedInProgressFixture(now)
	d.CardsFailed = true
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequest, Request: d})
	childOnly := *d
	childOnly.CardsFailed = false
	childOnly.metricsStartedAt = time.Time{}
	s.ApplyRequestDetail(childOnly)
	assertUnlistedLiveText(t, s, s.Views[len(s.Views)-1].Request, now, "Состояние уточняется")
	childOnly.metricsStartedAt = now
	s.ApplyRequestDetail(childOnly)
	assertUnlistedLiveText(t, s, s.Views[len(s.Views)-1].Request, now, "Готово к запуску")
}

func unlistedInProgressFixture(now time.Time) (*State, *RequestDetail) {
	s := NewState("test")
	s.Status = StatusFresh
	s.Snapshot = OverviewSnapshot{
		FetchedAt: now, OpenTruncated: true, QueuedTruncated: true, DoneTruncated: true,
		Projects: []ProjectOverview{{ID: "p1"}},
	}
	d := &RequestDetail{
		Loaded: true, RequestID: "r1", Request: &domain.Request{ID: "r1", ProjectID: "p1", State: "in_progress"},
		Cards: []domain.RequestCard{{ID: "card-a", RequestID: "r1", State: "development", Title: "Разработка"}},
		Metrics: &store.RequestMetricsReport{
			RequestID: "r1", ProjectID: "p1", Window: store.MetricsWindow{AsOf: now.UTC().Format(time.RFC3339Nano)},
			Flow: store.RequestFlow{State: "in_progress"}, Live: store.LiveMetrics{Queued: []store.LiveQueuedItem{{
				ProjectID: "p1", RequestID: "r1", Participant: "card-a", Role: "developer", RequestState: "in_progress",
				CardID: strPtr("card-a"), CardStage: strPtr("development"), QueueReason: "ready_for_slot",
			}}},
		},
		metricsOverview: requestLiveKey(s.Snapshot, "r1"), metricsStartedAt: now,
	}
	return s, d
}

func assertUnlistedLiveText(t *testing.T, s *State, d *RequestDetail, now time.Time, expected ...string) {
	t.Helper()
	lines := appendRequestLiveLines(nil, s, d, 140, now)
	var rendered strings.Builder
	for _, line := range lines {
		rendered.WriteString(line.text + "\n")
	}
	text := rendered.String()
	for _, want := range expected {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "Последнее действие") ||
		(expected[0] == "Состояние уточняется" && len(lines) != 3) {
		t.Fatalf("unexpected unverified details:\n%s", text)
	}
}

type unlistedTransitionFixture struct {
	phase       atomic.Int32 // 0=todo(queued), 1=todo(idle), 2=in_progress(dev queued), 3=in_progress(idle), 4=mixed(req=in_progress,metrics=closed_external), 5=closed_external
	requestHits atomic.Int32
	metricsHits atomic.Int32
	cardsHits   atomic.Int32
}

func (f *unlistedTransitionFixture) serve(w http.ResponseWriter, r *http.Request) {
	enc := json.NewEncoder(w)
	phase := f.phase.Load()
	asOf := questionSnapshotTime
	switch r.URL.Path {
	case "/acp/v1/requests/" + testLiveReqID:
		f.requestHits.Add(1)
		req := domain.Request{ID: testLiveReqID, ProjectID: testProjID, Goal: "Скрытый запрос", State: "todo"}
		switch phase {
		case 2, 3, 4:
			req.State = "in_progress"
		case 5:
			req.State = domain.RequestClosedExternal
			req.ExternalClosure = &domain.ExternalRequestClosure{
				RequestID: testLiveReqID, ClosedAt: asOf, Revision: strings.Repeat("a", 40), Reason: "Готово вне Artel",
			}
		}
		_ = enc.Encode(req)
	case "/acp/v1/requests/" + testLiveReqID + "/cards":
		f.cardsHits.Add(1)
		items := []domain.RequestCard{}
		if phase >= 2 {
			items = append(items, domain.RequestCard{
				ID: "card-a", RequestID: testLiveReqID, State: "development", Title: "Разработка",
			})
		}
		_ = enc.Encode(map[string]any{"items": items, "next_after": 0})
	case "/v1/stats/requests/" + testLiveReqID:
		f.metricsHits.Add(1)
		rep := store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID,
			Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "todo"},
		}
		switch phase {
		case 0:
			rep.Live.Queued = []store.LiveQueuedItem{{
				ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "todo",
				Participant: domain.Coordinator, Role: domain.Coordinator, QueueReason: "ready_for_slot",
			}}
		case 1:
			// Idle todo without queued items.
		case 2:
			rep.Flow.State = "in_progress"
			cardID := "card-a"
			stage := "development"
			rep.Live.Queued = []store.LiveQueuedItem{{
				ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "in_progress",
				Participant: cardID, Role: "developer", CardID: &cardID, CardStage: &stage,
				QueueReason: "ready_for_slot",
			}}
		case 3:
			rep.Flow.State = "in_progress"
		case 4, 5:
			rep.Flow.State = domain.RequestClosedExternal
			closedAt := asOf
			rep.Flow.ExternalClosedAt = &closedAt
		}
		_ = enc.Encode(rep)
	default:
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

func newUnlistedTransitionRunner(t *testing.T, fx *unlistedTransitionFixture, reportLiveInterval time.Duration) *runner {
	t.Helper()
	srv := localtest.NewServer(t, http.HandlerFunc(fx.serve))
	t.Cleanup(srv.Close)
	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	s := NewState(srv.URL)
	s.Views = append(s.Views, ViewFrame{Kind: ViewRequest, Request: &RequestDetail{RequestID: testLiveReqID}})
	return &runner{
		ctx: t.Context(), state: s, client: client, screen: &recordingScreen{w: 120, h: 34},
		detailCh: make(chan detailResult, 2), detailFingerprints: map[string]string{},
		requestLiveAfter: map[string]time.Time{}, reportLiveInterval: reportLiveInterval,
	}
}

func TestRunnerUnlistedTodoToInProgressAcrossHelpReconnectAndLateResponse(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initialPhase int32
	}{
		{name: "cached queued todo", initialPhase: 0},
		{name: "cached idle todo without queued work", initialPhase: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := &unlistedTransitionFixture{}
			fx.phase.Store(tc.initialPhase)
			// Use a long periodic interval to confirm returning from Help triggers an
			// immediate paired refresh when overview truncation context changed.
			r := newUnlistedTransitionRunner(t, fx, time.Hour)
			ready51 := OverviewSnapshot{
				FetchedAt: time.Now(), QueuedTruncated: true, DoneTruncated: true,
				Projects: []ProjectOverview{{ID: testProjID, Name: "Проект"}},
			}
			applyClosingHistoryOverview(t, r, overviewResult{snap: ready51})
			applyCompletionRead(t, r)
			if cur := r.state.CurrentView().Request; cur == nil || cur.Request == nil || cur.Request.State != "todo" {
				t.Fatalf("expected initial unlisted todo detail, got %+v", cur)
			}

			// Start an in-flight read and capture a pre-transition response before opening Help.
			r.refreshOpenRequestDetail(r.state.CurrentView().Request, true)
			late := takeClosingHistoryResponse(t, r)
			reconnectKey(t, r, Key{Code: KeyRune, Rune: '?'})

			// Request moves todo -> in_progress (201st open request); QueuedTruncated clears, OpenTruncated sets.
			fx.phase.Store(2)
			openTrunc := OverviewSnapshot{
				FetchedAt: time.Now(), OpenTruncated: true, DoneTruncated: true,
				Projects: []ProjectOverview{{ID: testProjID, Name: "Проект"}},
			}
			reqHitsBeforeHelp := fx.requestHits.Load()
			applyClosingHistoryOverview(t, r, overviewResult{snap: openTrunc})
			if r.detailInFlight || fx.requestHits.Load() != reqHitsBeforeHelp {
				t.Fatal("hidden request was fetched while Help was open")
			}
			// Late pre-transition response must be rejected after overview context changed.
			if err := r.handleDetailResult(late); err != nil {
				t.Fatal(err)
			}

			// Returning from Help must fetch BOTH detail and metrics (not metrics-only).
			reqHits := fx.requestHits.Load()
			cardHits := fx.cardsHits.Load()
			metricHits := fx.metricsHits.Load()
			reconnectKey(t, r, Key{Code: KeyEsc})
			applyCompletionRead(t, r)
			if fx.requestHits.Load() <= reqHits || fx.cardsHits.Load() <= cardHits || fx.metricsHits.Load() <= metricHits {
				t.Fatalf("expected paired detail+metrics refresh on return from Help; hits req=%d->%d cards=%d->%d metrics=%d->%d",
					reqHits, fx.requestHits.Load(), cardHits, fx.cardsHits.Load(), metricHits, fx.metricsHits.Load())
			}
			frame := strings.Join(RenderPlainLines(r.state, 120, 34, time.Now()), "\n")
			if !strings.Contains(frame, "Состояние: в работе") ||
				!strings.Contains(frame, "разраб · Разработка · Готово к запуску") ||
				strings.Contains(frame, "Состояние уточняется") {
				t.Fatalf("stale todo state persisted after Help return:\n%s", frame)
			}

			// Disconnect + reconnect with a late pre-disconnect response also refreshes via paired read.
			r.refreshOpenRequestDetail(r.state.CurrentView().Request, true)
			lateOffline := takeClosingHistoryResponse(t, r)
			applyClosingHistoryOverview(t, r, overviewResult{err: errors.New("connection dropped")})
			if err := r.handleDetailResult(lateOffline); err != nil {
				t.Fatal(err)
			}
			reqHits = fx.requestHits.Load()
			applyClosingHistoryOverview(t, r, overviewResult{snap: openTrunc})
			applyCompletionRead(t, r)
			if fx.requestHits.Load() <= reqHits {
				t.Fatal("expected paired detail+metrics refresh on reconnect for unlisted in_progress request")
			}
			frame = strings.Join(RenderPlainLines(r.state, 120, 34, time.Now()), "\n")
			if !strings.Contains(frame, "разраб · Разработка · Готово к запуску") || strings.Contains(frame, "Состояние уточняется") {
				t.Fatalf("unlisted in_progress did not recover after reconnect:\n%s", frame)
			}
		})
	}
}

func TestRunnerUnlistedInProgressToClosedExternalStopsPollingWhenSettled(t *testing.T) {
	fx := &unlistedTransitionFixture{}
	fx.phase.Store(3) // idle in_progress without queued/running items
	r := newUnlistedTransitionRunner(t, fx, 0)
	openTrunc := OverviewSnapshot{
		FetchedAt: time.Now(), OpenTruncated: true, DoneTruncated: true,
		Projects: []ProjectOverview{{ID: testProjID, Name: "Проект"}},
	}
	applyClosingHistoryOverview(t, r, overviewResult{snap: openTrunc})
	applyCompletionRead(t, r)

	// Capture an in-flight response before external closure.
	r.refreshOpenRequestDetail(r.state.CurrentView().Request, true)
	late := takeClosingHistoryResponse(t, r)

	// Closing the 201st open request externally clears OpenTruncated while DoneTruncated stays true.
	// First return mixed detail(in_progress) + metrics(closed_external) to prove polling stays active
	// and never switches to metrics-only on a state mismatch.
	fx.phase.Store(4)
	doneOnlyTrunc := OverviewSnapshot{
		FetchedAt: time.Now(), DoneTruncated: true,
		Projects: []ProjectOverview{{ID: testProjID, Name: "Проект"}},
	}
	applyClosingHistoryOverview(t, r, overviewResult{snap: doneOnlyTrunc})
	applyCompletionRead(t, r)
	cur := r.state.CurrentView().Request
	if !r.requestLivePoll(cur) || r.canRefreshRequestMetricsAlone(cur) {
		t.Fatalf("expected paired polling to stay active on unlisted closed_external mismatch; livePoll=%v metricsAlone=%v",
			r.requestLivePoll(cur), r.canRefreshRequestMetricsAlone(cur))
	}

	// Now detail and metrics both settle at closed_external.
	fx.phase.Store(5)
	reqHits := fx.requestHits.Load()
	metricHits := fx.metricsHits.Load()
	applyClosingHistoryOverview(t, r, overviewResult{snap: doneOnlyTrunc})
	applyCompletionRead(t, r)
	if err := r.handleDetailResult(late); err != nil {
		t.Fatal(err)
	}
	if fx.requestHits.Load() <= reqHits || fx.metricsHits.Load() <= metricHits {
		t.Fatalf("expected paired refresh to reconcile closed_external; hits req=%d->%d metrics=%d->%d",
			reqHits, fx.requestHits.Load(), metricHits, fx.metricsHits.Load())
	}
	frame := strings.Join(RenderPlainLines(r.state, 120, 34, time.Now()), "\n")
	if !strings.Contains(frame, "Состояние: закрыт владельцем после внешнего завершения") ||
		strings.Contains(frame, "Состояние: в работе") ||
		strings.Contains(frame, "Состояние уточняется") {
		t.Fatalf("expected settled closed_external detail without stale work state:\n%s", frame)
	}

	// Once settled at closed_external, subsequent overview ticks (even if another
	// project toggles OpenTruncated) must NOT poll again.
	cur = r.state.CurrentView().Request
	if r.requestLivePoll(cur) {
		t.Fatal("settled unlisted closed_external request must stop live polling")
	}
	settledReqHits := fx.requestHits.Load()
	settledMetricHits := fx.metricsHits.Load()
	applyClosingHistoryOverview(t, r, overviewResult{snap: doneOnlyTrunc})
	applyClosingHistoryOverview(t, r, overviewResult{snap: openTrunc})
	if r.detailInFlight || fx.requestHits.Load() != settledReqHits || fx.metricsHits.Load() != settledMetricHits {
		t.Fatalf("settled closed_external continued polling: inFlight=%v req=%d->%d metrics=%d->%d",
			r.detailInFlight, settledReqHits, fx.requestHits.Load(), settledMetricHits, fx.metricsHits.Load())
	}

	// Settled unlisted done (no open turns) also stops polling, while an unlisted done with an open
	// closing turn and unchanged overview context may still refresh metrics alone.
	doneSettled := &RequestDetail{
		Loaded: true, RequestID: testDoneReqID,
		Request: &domain.Request{ID: testDoneReqID, ProjectID: testProjID, State: "done"},
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID,
			Window: store.MetricsWindow{AsOf: questionSnapshotTime},
			Flow:   store.RequestFlow{State: "done"},
		},
		metricsOverview: requestLiveKey(r.state.Snapshot, testDoneReqID),
	}
	if r.requestLivePoll(doneSettled) {
		t.Fatal("settled unlisted done request must stop live polling")
	}
	doneSettled.Metrics.Effort.Total.OpenTurns = 1
	if !r.requestLivePoll(doneSettled) || !r.canRefreshRequestMetricsAlone(doneSettled) {
		t.Fatal("unlisted done request with open closing turn and unchanged overview context should allow metrics-only poll")
	}
	doneSettled.metricsOverview = ""
	if r.canRefreshRequestMetricsAlone(doneSettled) {
		t.Fatal("invalidated overview context on unlisted done request must require paired detail+metrics refresh")
	}
}

// Observable failure: when an in_progress review_flow_v1 request is omitted by
// overview truncation, done-only dependency checks in unlisted_request.go reject
// valid ready_for_slot queued dependents whose prerequisites are accepted in
// review/testing (suppressing all live status), accept stale dependency waits
// for already-accepted prerequisites, or misclassify rework_requested cards.
// Coverage gap: existing unlisted_request_test.go only exercises legacy
// (protocol_version == "") done-based prerequisites.
func TestViewRequestUnlistedInProgressReviewFlowDependenciesAndStages(t *testing.T) {
	now := time.Now()
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	acceptedAt := now.Add(-2 * time.Minute).UTC().Format(time.RFC3339Nano)

	makeFixture := func(proto string) (*State, *RequestDetail) {
		s, d := unlistedInProgressFixture(now)
		d.Request.ProtocolVersion = proto
		d.Cards = []domain.RequestCard{
			{
				ID: "card-a", RequestID: "r1", State: "development", Title: "Зависимая",
				DependsOn: []string{"dep1"},
			},
			{
				ID: "dep1", RequestID: "r1", State: "review", Title: "Предпосылка",
				ReviewStatus: domain.CardReviewStatusAccepted, Revision: shaA, Version: 4,
				Acceptance: &domain.CardAcceptance{
					Version: 4, Revision: shaA, Author: domain.Coordinator, AcceptedAt: acceptedAt,
				},
			},
		}
		return s, d
	}

	t.Run("review_flow_queued_dependent_ready_when_dep_accepted_in_review", func(t *testing.T) {
		s, d := makeFixture(domain.RequestProtocolReviewFlow)
		assertUnlistedLiveText(t, s, d, now, "разраб · Зависимая · Готово к запуску")

		// Transitive chain card-a -> dep1 -> dep0 with matching pins is also ready.
		d.Cards[1].DependsOn = []string{"dep0"}
		d.Cards[1].Acceptance.Dependencies = []domain.CardDependencyAcceptance{{CardID: "dep0", Version: 3, Revision: shaB}}
		d.Cards = append(d.Cards, domain.RequestCard{
			ID: "dep0", RequestID: "r1", State: "testing", Title: "База",
			ReviewStatus: domain.CardReviewStatusAccepted, Revision: shaB, Version: 3,
			Acceptance: &domain.CardAcceptance{
				Version: 3, Revision: shaB, Author: domain.Coordinator, AcceptedAt: acceptedAt,
			},
		})
		assertUnlistedLiveText(t, s, d, now, "разраб · Зависимая · Готово к запуску")

		// Mismatched transitive pin invalidates readiness -> rejected!
		d.Cards[1].Acceptance.Dependencies[0].Version = 2
		assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")
	})

	t.Run("review_flow_stale_dependency_wait_rejected_when_dep_accepted", func(t *testing.T) {
		s, d := makeFixture(domain.RequestProtocolReviewFlow)
		d.Metrics.Live.Queued = nil
		d.Metrics.Live.DependencyWaiting = []store.LiveDependencyWaitItem{{
			ProjectID: "p1", RequestID: "r1", CardID: "card-a", Stage: "development",
			UnfinishedDependencies: []string{"dep1"},
		}}
		// dep1 is validly accepted in review -> stale dependency wait MUST be rejected.
		assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")

		// Once dep1 loses acceptance (e.g. awaiting_review), wait entry is valid and rendered.
		d.Cards[1].ReviewStatus = domain.CardReviewStatusPendingReview
		d.Cards[1].Acceptance = nil
		assertUnlistedLiveText(t, s, d, now, "Карточка card-a ждёт dep1")
	})

	t.Run("review_flow_rework_requested_stage_with_ready_vs_unready_deps", func(t *testing.T) {
		s, d := makeFixture(domain.RequestProtocolReviewFlow)
		d.Cards[0].State = "testing"
		d.Cards[0].ReviewStatus = domain.CardReviewStatusReworkRequested
		d.Metrics.Live.Queued[0].CardStage = strPtr("testing")
		assertUnlistedLiveText(t, s, d, now, "разраб · Зависимая · Готово к запуску")

		// Unready dependency rejects ready_for_slot on rework_requested card.
		d.Cards[1].ReviewStatus = domain.CardReviewStatusReworkRequested
		d.Cards[1].Acceptance = nil
		assertUnlistedLiveText(t, s, d, now, "Состояние уточняется")

		// Non-rework review stage (awaiting_review / accepted) is not runnable for ready_for_slot.
		s2, d2 := makeFixture(domain.RequestProtocolReviewFlow)
		d2.Cards[0].State = "review"
		d2.Cards[0].ReviewStatus = domain.CardReviewStatusPendingReview
		d2.Metrics.Live.Queued[0].CardStage = strPtr("review")
		assertUnlistedLiveText(t, s2, d2, now, "Состояние уточняется")

		// Consultation-pending planned card is not runnable for ready_for_slot.
		s3, d3 := makeFixture(domain.RequestProtocolReviewFlow)
		d3.Cards[0].State = "planned"
		d3.Cards[0].Consultation = domain.CardConsultationPending
		d3.Metrics.Live.Queued[0].CardStage = strPtr("planned")
		assertUnlistedLiveText(t, s3, d3, now, "Состояние уточняется")
	})

	t.Run("legacy_done_only_compatibility_and_unknown_protocol_fail_closed", func(t *testing.T) {
		// Legacy request: prerequisite accepted in review (not done) MUST NOT satisfy ready_for_slot!
		sLeg, dLeg := makeFixture(domain.RequestProtocolLegacy)
		assertUnlistedLiveText(t, sLeg, dLeg, now, "Состояние уточняется")

		// Legacy request: prerequisite in done DOES satisfy ready_for_slot!
		dLeg.Cards[1].State = "done"
		assertUnlistedLiveText(t, sLeg, dLeg, now, "разраб · Зависимая · Готово к запуску")

		// Legacy request: rework_requested in review is NOT runnable!
		dLeg.Cards[0].State = "review"
		dLeg.Cards[0].ReviewStatus = domain.CardReviewStatusReworkRequested
		dLeg.Metrics.Live.Queued[0].CardStage = strPtr("review")
		assertUnlistedLiveText(t, sLeg, dLeg, now, "Состояние уточняется")

		// Unknown protocol fails closed for queued assignments, while accepting dependency wait for all deps.
		sUnk, dUnk := makeFixture("review_flow_v99")
		assertUnlistedLiveText(t, sUnk, dUnk, now, "Состояние уточняется")
		dUnk.Metrics.Live.Queued = nil
		dUnk.Metrics.Live.DependencyWaiting = []store.LiveDependencyWaitItem{{
			ProjectID: "p1", RequestID: "r1", CardID: "card-a", Stage: "development",
			UnfinishedDependencies: []string{"dep1"},
		}}
		assertUnlistedLiveText(t, sUnk, dUnk, now, "Карточка card-a ждёт dep1")

		// Unknown protocol todo unlisted queue also fails closed.
		sTodo := NewState("test")
		sTodo.Status = StatusFresh
		sTodo.Snapshot = OverviewSnapshot{FetchedAt: now, QueuedTruncated: true, Projects: []ProjectOverview{{ID: "p1"}}}
		dTodo := &RequestDetail{
			Loaded: true, RequestID: "r1",
			Request: &domain.Request{ID: "r1", ProjectID: "p1", State: "todo", ProtocolVersion: "review_flow_v99"},
			Metrics: &store.RequestMetricsReport{
				RequestID: "r1", ProjectID: "p1", Window: store.MetricsWindow{AsOf: now.UTC().Format(time.RFC3339Nano)},
				Flow: store.RequestFlow{State: "todo"}, Live: store.LiveMetrics{Queued: []store.LiveQueuedItem{{
					ProjectID: "p1", RequestID: "r1", Participant: domain.Coordinator, Role: domain.Coordinator,
					RequestState: "todo", QueueReason: "ready_for_slot",
				}}},
			},
			metricsOverview: requestLiveKey(sTodo.Snapshot, "r1"), metricsStartedAt: now,
		}
		assertUnlistedLiveText(t, sTodo, dTodo, now, "Состояние уточняется")
	})
}
