package store

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// TestViewRequestResearchSlotSnapshots provides the terminal acceptance test
// with actual projections from a temporary SQLite database.
func TestViewRequestResearchSlotSnapshots(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	ctx := t.Context()
	now := time.Now().UTC()
	b.s.SetACPClock(func() time.Time { return now })
	opts := ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true}
	goalID, _ := newEpicBrief(t, b)
	mustEnqueueEpicResearch(t, b.s, goalID, "", sampleResearchInput(b.projectID, "/test-review", strings.Repeat("e", 40), 0))
	research := mustClaimResearchWork(t, b.s, b.projectID, opts, goalID)
	reqID := createStoreRequest(t, b.s, b.projectID, "Запрос при занятом слоте")
	now = time.Now().UTC()
	mustClaimNoWork(t, b.s, b.projectID, opts, "research in setup holds the last slot")
	logViewRequestSnapshot(t, b.s, reqID, now, "ready", "", "ready_for_slot")

	// Newer requests in a separate active project fill the same bounded
	// overview without competing for the research project's slot.
	otherProject := addStoreProject(t, b.s, t.TempDir(), domain.ReviewModeCoordinator)
	at := now.Format(time.RFC3339Nano)
	seedOverviewTodoRequests(t, b.s, otherProject, at, DefaultOverviewQueueLimit-1)
	logViewRequestSnapshot(t, b.s, reqID, now, "ready-50", "", "ready_for_slot")
	seedOverviewTodoRequests(t, b.s, otherProject, at, 1)
	seedOverviewDoneRequests(t, b.s, otherProject, at, DefaultOverviewDoneLimit+1)
	mustClaimNoWork(t, b.s, b.projectID, opts, "research still holds the slot after queue truncation")
	logViewRequestSnapshot(t, b.s, reqID, now, "ready-51", "", "ready_for_slot")

	if err := b.s.FinishEpicResearch(ctx, research, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "fixture"); err != nil {
		t.Fatal(err)
	}
	first := mustClaimACPWork(t, b.s, b.projectID, opts, reqID, domain.Coordinator)
	if err := b.s.FinishACPWithObservation(ctx, first, "fixture", ACPTurnFinish{FailureKind: "init", SetupRetryable: true}); err != nil {
		t.Fatal(err)
	}
	mustClaimNoWork(t, b.s, b.projectID, opts, "setup retry deadline is in the future")
	logViewRequestSnapshot(t, b.s, reqID, now, "backoff", "", "setup_retry_backoff")

	now = now.Add(3 * time.Second)
	second := mustClaimACPWork(t, b.s, b.projectID, opts, reqID, domain.Coordinator)
	if second.Claim == first.Claim {
		t.Fatal("retry reused claim")
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "setup", second.Claim, "")
	if err := b.s.StartACPPrompt(ctx, second, "local-test", "fixture"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(4 * time.Second)
	fact := domain.ACPActivity{Kind: "execute", Status: "in_progress"}
	if ok, err := b.s.RecordACPActivity(ctx, second, fact, now.Add(-3*time.Second)); !ok || err != nil {
		t.Fatalf("record activity: %v %v", ok, err)
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "running", second.Claim, "")

	if err := b.s.FinishACP(ctx, second, ""); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Next attempt"})
	third := mustClaimACPWork(t, b.s, b.projectID, opts, reqID, domain.Coordinator)
	if third.Claim == second.Claim {
		t.Fatal("new turn reused claim")
	}
	if err := b.s.StartACPPrompt(ctx, third, "local-test", "fixture"); err != nil {
		t.Fatal(err)
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "new-running", third.Claim, "")

	b.mutate(reqID, domain.Coordinator, "", "start", RequestInput{})
	card := b.addCard(reqID, "Разработка")
	seedOverviewInProgressRequests(t, b.s, otherProject, at, DefaultOverviewOpenLimit)
	fact = domain.ACPActivity{Kind: "read", Status: "completed"}
	if ok, err := b.s.RecordACPActivity(ctx, third, fact, now); !ok || err != nil {
		t.Fatalf("record activity before open-list truncation: %v %v", ok, err)
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "open-priority", third.Claim, "")
	if err := b.s.FinishACP(ctx, third, ""); err != nil {
		t.Fatal(err)
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "open-truncated", "", "ready_for_slot")
	developer := mustClaimACPWork(t, b.s, b.projectID, opts, reqID, card.ID)
	if err := b.s.StartACPPrompt(ctx, developer, "local-test", "fixture"); err != nil {
		t.Fatal(err)
	}
	logViewRequestSnapshot(t, b.s, reqID, now, "developer", developer.Claim, "")
}

func logViewRequestSnapshot(t *testing.T, s *Store, reqID string, now time.Time, step, claim, queue string) {
	t.Helper()
	ctx := t.Context()
	view, err := s.Overview(ctx, OverviewQuery{AsOf: now, DoneLimit: DefaultOverviewDoneLimit})
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: now}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	row := viewRequestFixtureRow(t, view, reqID, step)
	if queue != "" {
		if len(metrics.Live.Queued) != 1 || metrics.Live.Queued[0].QueueReason != queue ||
			(row != nil && (row.Queued == nil || row.Queued.QueueReason != queue)) {
			t.Fatalf("%s queue disagrees: overview %+v, metrics %+v", step, row, metrics.Live.Queued)
		}
		assertViewRequestRetry(t, metrics.Live.Queued[0], now)
	} else {
		turn := row.Running
		wantFact := step == "running" || step == "open-priority"
		if turn == nil || turn.ClaimID != claim || len(metrics.Live.Running) != 1 || metrics.Live.Running[0].ClaimID != claim ||
			metrics.Live.Running[0].TurnPhase != turn.TurnPhase || (turn.LastActivity != nil) != wantFact {
			t.Fatalf("%s running disagrees: overview %+v, metrics %+v", step, turn, metrics.Live.Running)
		}
	}
	if os.Getenv("ARTEL_TUI_SLOT_SNAPSHOTS") == "" {
		return
	}
	cards, err := s.ReadRequest(ctx, RequestTarget{Action: "cards", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(struct {
		Step     string               `json:"step"`
		Overview OverviewReport       `json:"overview"`
		Metrics  RequestMetricsReport `json:"metrics"`
		Request  any                  `json:"request"`
		Cards    any                  `json:"cards"`
	}{step, view, metrics, req, cards})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("view-request-snapshot %s", snapshot)
}

func viewRequestFixtureRow(t *testing.T, view OverviewReport, reqID, step string) *OverviewOpenRequest {
	t.Helper()
	rows := slices.Concat(view.OpenRequests, view.QueuedRequests)
	index := slices.IndexFunc(rows, func(row OverviewOpenRequest) bool { return row.ID == reqID })
	switch step {
	case "open-truncated":
		if index >= 0 || !view.OpenTruncated || view.ActiveTruncated || len(view.OpenRequests) != DefaultOverviewOpenLimit {
			t.Fatalf("expected request outside the ordinary in-progress tier, index=%d open=%d openTruncated=%v activeTruncated=%v",
				index, len(view.OpenRequests), view.OpenTruncated, view.ActiveTruncated)
		}
		return nil
	case "open-priority", "developer":
		if !view.OpenTruncated || view.ActiveTruncated {
			t.Fatal("expected complete priority tiers and a truncated ordinary in-progress tier")
		}
	case "ready-51", "backoff":
		if index >= 0 || !view.QueuedTruncated || !view.DoneTruncated || len(view.QueuedRequests) != DefaultOverviewQueueLimit {
			t.Fatalf("%s: expected oldest request outside the bounded queue, index=%d queued=%d queueTruncated=%v doneTruncated=%v",
				step, index, len(view.QueuedRequests), view.QueuedTruncated, view.DoneTruncated)
		}
		return nil
	case "ready-50":
		if view.QueuedTruncated || len(view.QueuedRequests) != DefaultOverviewQueueLimit ||
			view.QueuedRequests[DefaultOverviewQueueLimit-1].ID != reqID {
			t.Fatal("expected oldest request as the 50th row in the queue")
		}
	}
	if index < 0 {
		t.Fatalf("%s: missing overview row for %s", step, reqID)
	}
	return &rows[index]
}

func assertViewRequestRetry(t *testing.T, queue LiveQueuedItem, now time.Time) {
	t.Helper()
	if queue.QueueReason != "setup_retry_backoff" {
		return
	}
	if queue.RetryAfter == nil {
		t.Fatal("retry timestamp missing")
	}
	retry, err := time.Parse(time.RFC3339Nano, *queue.RetryAfter)
	if err != nil || !retry.After(now) {
		t.Fatalf("retry timestamp %q must be in the future: %v", *queue.RetryAfter, err)
	}
}
