package tui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestPartialStatsFailurePreservesBlockedTodoAndLocalCounts covers bugs+impl-1:
// when a project's request list succeeds while its stats fail, previously blocked
// todo requests and rescued active rows must stay in ActiveRequests marked Stale,
// local project question/blocker counts must be recounted, and selection must hold.
func TestPartialStatsFailurePreservesBlockedTodoAndLocalCounts(t *testing.T) {
	now := time.Date(2026, 12, 15, 23, 55, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")

	initial := OverviewSnapshot{
		FetchedAt: now,
		Projects: []ProjectOverview{
			{ID: "p-delta", Name: "Дельта", ActiveCount: 2, QuestionCount: 1, BlockerCount: 1},
		},
		Attention: []AttentionItem{
			{Key: "attn:question:d1", Kind: AttentionQuestion, ProjectID: "p-delta", ProjectName: "Дельта", RequestID: "r-deep"},
			{Key: "attn:blocker:r-todo:coordinator", Kind: AttentionBlocker, ProjectID: "p-delta", ProjectName: "Дельта", RequestID: "r-todo", Participant: "coordinator"},
		},
		ActiveRequests: []RequestRow{
			{Key: "req:r-todo", ProjectID: "p-delta", ProjectName: "Дельта", RequestID: "r-todo", Goal: "Blocked todo", State: "todo", DisplayState: "Заблокирован", ActiveBlockers: 1},
			{Key: "req:r-deep", ProjectID: "p-delta", ProjectName: "Дельта", RequestID: "r-deep", Goal: "Rescued past 400", State: "in_progress", DisplayState: "Ждёт ответа", OpenQuestions: 1},
		},
		TotalQuestions: 1,
		TotalBlockers:  1,
	}
	s.ApplySnapshot(initial, nil)
	s.SelectedKey = "req:r-todo"

	// Request list succeeded (only returning r-todo as plain todo, without r-deep past 400),
	// while ProjectMetrics failed (FailedProjectIDs has p-delta, RequestsFailedProjectIDs is empty).
	next := OverviewSnapshot{
		FetchedAt: now.Add(2 * time.Second),
		Projects: []ProjectOverview{
			{ID: "p-delta", Name: "Дельта", QueuedCount: 1, MetricsFailed: true},
		},
		QueuedRequests: []RequestRow{
			{Key: "req:r-todo", ProjectID: "p-delta", ProjectName: "Дельта", RequestID: "r-todo", Goal: "Blocked todo", State: "todo", DisplayState: "В очереди"},
		},
		AttentionUncertain:       true,
		IncompleteMetrics:        true,
		FailedProjectIDs:         map[string]bool{"p-delta": true},
		RequestsFailedProjectIDs: map[string]bool{},
		PartialWarnings:          []string{"Дельта: метрики/внимание недоступны"},
	}
	s.ApplySnapshot(next, nil)

	if s.SelectedKey != "req:r-todo" {
		t.Fatalf("selection jumped on partial stats failure: got %q", s.SelectedKey)
	}
	if len(s.Snapshot.QueuedRequests) != 0 {
		t.Fatalf("blocked todo must not be demoted to QueuedRequests: %+v", s.Snapshot.QueuedRequests)
	}
	if len(s.Snapshot.ActiveRequests) != 2 {
		t.Fatalf("expected both blocked todo and rescued active row retained, got %+v", s.Snapshot.ActiveRequests)
	}
	for _, r := range s.Snapshot.ActiveRequests {
		if !r.Stale {
			t.Fatalf("expected retained active row %s marked Stale", r.RequestID)
		}
	}
	p := s.Snapshot.Projects[0]
	if p.QuestionCount != 1 || p.BlockerCount != 1 || p.ActiveCount != 2 {
		t.Fatalf("local project counters were not recounted on stats-only failure: %+v", p)
	}
}

// TestOverviewPathNoFullStatsScanAndShowsActiveReview covers adversarial-1,
// adversarial-2, and adversarial-3: FetchOverview uses GET /v1/overview without
// calling full-history /v1/stats/projects/, surfaces active revmux reviews, and
// avoids guessing agents from historical turns.
func TestOverviewPathNoFullStatsScanAndShowsActiveReview(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		revReq  = "22222222-2222-4222-8222-222222222222"
		askReq  = "33333333-3333-4333-8333-333333333333"
		idleReq = "44444444-4444-4444-8444-444444444444"
		decID   = "55555555-5555-4555-8555-555555555555"
		revID   = "66666666-6666-4666-8666-666666666666"
	)
	var statsHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/stats/") {
			statsHits.Add(1)
			http.Error(w, "full stats scan should not run", http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/v1/overview" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		el := int64(45_000)
		_ = json.NewEncoder(w).Encode(store.OverviewReport{
			AsOf: "2026-12-15T20:00:00Z",
			Projects: []store.OverviewProject{
				{ID: projID, Name: "Проект", ReviewMode: domain.ReviewModeRevmux, OpenCount: 3, DoneCount: 500},
			},
			OpenRequests: []store.OverviewOpenRequest{
				{
					ID: revReq, ProjectID: projID, Goal: "На внешнем ревью", State: "in_progress",
					ReviewRequired: true, CreatedAt: "2026-12-15T19:59:00Z", ElapsedMS: &el,
					ActiveReview: &store.OverviewReview{
						ID: revID, Round: 2, Profile: "hybrid-final", State: domain.RequestReviewRunning, CreatedAt: "2026-12-15T19:59:30Z",
					},
				},
				{
					ID: askReq, ProjectID: projID, Goal: "Ждёт решения", State: "in_progress",
					CreatedAt: "2026-12-15T19:58:00Z", ElapsedMS: &el, OpenQuestions: 1,
				},
				{
					ID: idleReq, ProjectID: projID, Goal: "Без исполнителя", State: "in_progress",
					CreatedAt: "2026-12-15T19:57:00Z", ElapsedMS: &el,
				},
			},
			OpenQuestions: []store.OverviewQuestion{
				{
					DecisionID: decID, ProjectID: projID, RequestID: askReq, RequestGoal: "Ждёт решения",
					Author: domain.Coordinator, AuthorModel: nil, Question: "Выбор?", Scope: "UI",
					Options: []string{"A", "B"}, Recommendation: "A", CreatedAt: "2026-12-15T19:58:10Z", ElapsedMS: 10_000,
				},
			},
			DoneRequests:  []store.OverviewDoneRequest{},
			Blockers:      []store.OverviewBlocker{},
			DoneTruncated: true,
		})
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview: %v", err)
	}
	if statsHits.Load() != 0 {
		t.Fatalf("expected 0 /v1/stats calls when /v1/overview is available, got %d", statsHits.Load())
	}
	byID := make(map[string]RequestRow)
	for _, r := range snap.ActiveRequests {
		byID[r.RequestID] = r
	}
	if r := byID[revReq]; r.DisplayState != "Ревью: выполняется" || r.AgentLabel != "revmux · hybrid-final" {
		t.Fatalf("active review not surfaced properly: %+v", r)
	}
	if r := byID[askReq]; r.AgentLabel != "коорд" {
		t.Fatalf("question request should attribute author without guessing model: %+v", r)
	}
	if r := byID[idleReq]; r.AgentLabel != "н/д" {
		t.Fatalf("idle request should show н/д instead of historical agent: %+v", r)
	}
}

// TestBlockerChannelNoticeDoesNotOverrideNewerReviewLimit covers adversarial-4:
// an older coordinator ACP notice must never replace a newer review-limit block notice
// that does not contain the word "coordinator".
func TestBlockerChannelNoticeDoesNotOverrideNewerReviewLimit(t *testing.T) {
	msgs := []domain.ChannelMessage{
		{ID: "m1", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: stalled.", CreatedAt: "2026-12-15T19:00:00Z"},
		{ID: "m2", Author: "arteld", Recipient: "owner", Text: "Request review round 5 (rev-555) blocked: max review rounds reached.", CreatedAt: "2026-12-15T19:10:00Z"},
	}
	gotRev := latestArteldNotice(msgs, domain.Coordinator, "rev-555", domain.RequestBlockSourceReview, "2026-12-15T19:10:00Z", "")
	if !strings.Contains(gotRev, "max review rounds reached") {
		t.Fatalf("review blocker picked wrong notice: %q", gotRev)
	}
	gotACP := latestArteldNotice(msgs, domain.Coordinator, "", domain.RequestBlockSourceACP, "2026-12-15T19:10:00Z", "")
	if !strings.Contains(gotACP, "max review rounds reached") {
		t.Fatalf("newer review-block notice was overridden by older coordinator notice: %q", gotACP)
	}
}

// TestOptionDisambiguationAndPreWrapSecretRedaction covers adversarial-5 and adversarial-9:
// options differing only in whitespace/controls remain unambiguous, and a known owner
// token embedded in untrusted text is redacted BEFORE line wrapping or truncation.
func TestOptionDisambiguationAndPreWrapSecretRedaction(t *testing.T) {
	const synthSecret = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	s := NewState("http://127.0.0.1:7331")
	s.Secret = synthSecret
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAttention,
		Attention: &AttentionDetail{
			Item: AttentionItem{
				Key: "attn:question:d1", Kind: AttentionQuestion, ProjectName: "Альфа",
				RequestID: "r1", DecisionID: "d1", Author: "коорд",
			},
			Loaded: true,
			Decision: &domain.RequestDecision{
				ID:             "d1",
				RequestID:      "r1",
				Question:       "Утечка токена " + synthSecret + " в длинном тексте",
				Options:        []string{"foo bar", "foo  bar", "foo\tbar"},
				Recommendation: "foo  bar",
			},
		},
	})

	// Narrow width 36 forces hard wrapping right through the 64-char token if it weren't redacted first!
	lines := RenderPlainLines(s, 36, 30, time.Now())
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, synthSecret) || strings.Contains(joined, synthSecret[:16]) || strings.Contains(joined, synthSecret[48:]) {
		t.Fatalf("secret fragment leaked into wrapped output:\n%s", joined)
	}
	if !strings.Contains(joined, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] redaction marker:\n%s", joined)
	}
	wide := strings.Join(RenderPlainLines(s, 96, 30, time.Now()), "\n")
	if !strings.Contains(wide, `1. "foo bar"`) || !strings.Contains(wide, `2. "foo  bar" [рекомендовано]`) || !strings.Contains(wide, `3. "foo\tbar"`) {
		t.Fatalf("options differing by whitespace/tab were not disambiguated:\n%s", wide)
	}
}

// TestMinorRenderGuards covers tiny height < 8, narrow header status visibility,
// unavailable cards vs empty, and resolved question omitting CLI answer hint.
func TestMinorRenderGuards(t *testing.T) {
	now := time.Date(2026, 12, 15, 23, 55, 0, 0, time.UTC)
	s := NewState("http://127.0.0.1:7331")
	s.ApplySnapshot(makeSampleSnapshot(), nil)

	tiny := RenderPlainLines(s, 34, 5, now)
	if len(tiny) != 5 {
		t.Fatalf("expected exact 5 lines for height=5, got %d", len(tiny))
	}
	if !strings.Contains(tiny[0], "[Свежие") {
		t.Fatalf("status badge lost in narrow 34-col header: %q", tiny[0])
	}

	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID: "r-no-attn", ProjectName: "Альфа", Loaded: true, CardsFailed: true,
			Request: &domain.Request{ID: "r-no-attn", Goal: "Тест", State: "in_progress"},
		},
	})
	reqText := strings.Join(RenderPlainLines(s, 90, 24, now), "\n")
	if !strings.Contains(reqText, "Карточки: недоступны") || strings.Contains(reqText, "o вопрос/блок") {
		t.Fatalf("unexpected cards-failed / o-hint rendering:\n%s", reqText)
	}

	s.Views[len(s.Views)-1] = ViewFrame{
		Kind: ViewAttention,
		Attention: &AttentionDetail{
			Item:     AttentionItem{Key: "attn:q", Kind: AttentionQuestion, ProjectName: "Альфа", RequestID: "r1"},
			Loaded:   true,
			Resolved: true,
			Decision: &domain.RequestDecision{ID: "d1", RequestID: "r1", Question: "Q?", Options: []string{"A", "B"}, Recommendation: "A"},
		},
	}
	resText := strings.Join(RenderPlainLines(s, 90, 24, now), "\n")
	if strings.Contains(resText, "artelctl requests answer") {
		t.Fatalf("resolved question should not show CLI answer prompt:\n%s", resText)
	}
}

// TestMinorClientBackoffAndWriteError covers tail-wrap decision scan, page-size
// backoff on ErrResponseTooLarge, and screen.WriteFrame error handling.
func TestMinorClientBackoffAndWriteError(t *testing.T) {
	const reqID = "88888888-8888-4888-8888-888888888888"
	const targetDec = "99999999-9999-4999-8999-999999999999"
	var sawReducedLimit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		if lim > 25 && after == 0 {
			// Exceed maxResponseBytes to trigger limit halving on same cursor.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(make([]byte, maxResponseBytes+16))
			return
		}
		if lim <= 25 && after == 0 {
			sawReducedLimit.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if after > 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestDecision{}, "next_after": 0})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":      []domain.RequestDecision{{ID: targetDec, RequestID: reqID, Question: "Найден после обёртки"}},
			"next_after": 0,
		})
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.setDecisionScanAfter(reqID, 200)
	dec1, clipped1, err := client.FindDecisionBounded(context.Background(), reqID, targetDec)
	if err != nil || dec1 != nil || !clipped1 {
		t.Fatalf("tail-only check must wrap with clipped=true, got dec=%v clipped=%v err=%v", dec1, clipped1, err)
	}
	dec2, clipped2, err := client.FindDecisionBounded(context.Background(), reqID, targetDec)
	if err != nil || dec2 == nil || clipped2 || !sawReducedLimit.Load() {
		t.Fatalf("expected decision found after wrap + limit backoff, got dec=%v clipped=%v backoff=%v err=%v", dec2, clipped2, sawReducedLimit.Load(), err)
	}

	// WriteFrame error must terminate Run and still restore screen.
	failScr := &failingWriteScreen{w: 80, h: 24}
	err = Run(context.Background(), client, failScr, make(chan Key), nil, RunConfig{RefreshInterval: time.Second})
	if err == nil || !failScr.restored {
		t.Fatalf("expected WriteFrame error returned and screen restored, got err=%v restored=%v", err, failScr.restored)
	}
}

type failingWriteScreen struct {
	w, h     int
	restored bool
}

func (f *failingWriteScreen) Size() (int, int)        { return f.w, f.h }
func (f *failingWriteScreen) WriteFrame(string) error { return errors.New("broken tty") }
func (f *failingWriteScreen) Restore() error          { f.restored = true; return nil }
