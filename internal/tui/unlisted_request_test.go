package tui

import (
	"strings"
	"testing"
	"time"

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
