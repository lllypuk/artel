package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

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
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			QueuedRequests: []store.OverviewOpenRequest{},
			AsOf:           "2026-12-15T20:00:00Z",
			Projects: []store.OverviewProject{
				{ID: projID, Name: "Проект", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 3},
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
					Author: domain.Coordinator, AuthorModel: nil, Question: "Выбор?",
					CreatedAt: "2026-12-15T19:58:10Z", ElapsedMS: 10_000,
				},
			},
			DoneRequests:  []store.OverviewDoneRequest{},
			Blockers:      []store.OverviewBlocker{},
			DoneTruncated: true,
		})
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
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

// TestBlockerChannelNoticeDoesNotOverrideNewerReviewLimit covers adversarial-4 and bugs+impl-1:
// an older coordinator ACP notice must not replace a newer review-limit block notice,
// while a newer coordinator ACP block after an older degraded review must not be replaced
// by the old review notice, and two blocked developers must never cross-contaminate.
func TestBlockerChannelNoticeDoesNotOverrideNewerReviewLimit(t *testing.T) {
	// Direction 1: old ACP block -> newer failed review block.
	msgsRevNewer := []domain.ChannelMessage{
		{ID: "m1", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: stalled.", CreatedAt: "2026-12-15T19:00:00Z"},
		{ID: "m2", Author: "arteld", Recipient: "owner", Text: "Request review round 5 (rev-555) blocked: max review rounds reached.", CreatedAt: "2026-12-15T19:10:00Z"},
	}
	gotRev := latestArteldNotice(msgsRevNewer, domain.Coordinator, "rev-555", domain.RequestBlockSourceReview, "2026-12-15T19:10:00Z", "")
	if !strings.Contains(gotRev, "max review rounds reached") {
		t.Fatalf("review blocker picked wrong notice: %q", gotRev)
	}
	gotUnknownRevNewer := latestArteldNotice(msgsRevNewer, domain.Coordinator, "", "", "2026-12-15T19:00:00Z", "")
	if !strings.Contains(gotUnknownRevNewer, "max review rounds reached") {
		t.Fatalf("unknown-source coordinator blocker should pick newer review notice: %q", gotUnknownRevNewer)
	}

	// Direction 2: old degraded review woke coordinator -> newer ACP turn blocked coordinator.
	msgsACPNewer := []domain.ChannelMessage{
		{ID: "m1", Author: "arteld", Recipient: "owner", Text: "Request review round 1 (rev-111) returned an incomplete report (degraded sources: peer). Close remains blocked; coordinator has been woken.", CreatedAt: "2026-12-15T19:00:00Z"},
		{ID: "m2", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: timeout.", CreatedAt: "2026-12-15T19:05:00Z"},
	}
	gotACP := latestArteldNotice(msgsACPNewer, domain.Coordinator, "", domain.RequestBlockSourceACP, "2026-12-15T19:05:00Z", "")
	if !strings.Contains(gotACP, "ACP assignment coordinator blocked: timeout") {
		t.Fatalf("newer ACP block was overridden by old degraded review: %q", gotACP)
	}

	// Two blocked developers: dev-1 must never receive dev-2's notice even if dev-2 is newer.
	const dev1 = "11111111-1111-4111-8111-111111111111"
	const dev2 = "22222222-2222-4222-8222-222222222222"
	msgsTwoDevs := []domain.ChannelMessage{
		{ID: "m1", Author: "arteld", Recipient: "owner", Text: "ACP assignment " + dev1 + " blocked: timeout.", CreatedAt: "2026-12-15T19:00:00Z"},
		{ID: "m2", Author: "arteld", Recipient: "owner", Text: "ACP assignment " + dev2 + " blocked: stalled.", CreatedAt: "2026-12-15T19:05:00Z"},
	}
	if n1 := latestArteldNotice(msgsTwoDevs, dev1, "", domain.RequestBlockSourceACP, "2026-12-15T19:00:00Z", ""); !strings.Contains(n1, dev1) || strings.Contains(n1, dev2) {
		t.Fatalf("dev1 got wrong notice: %q", n1)
	}
	// If dev-1 has no notice for its newer block time, must return "" rather than dev-2's notice.
	if nMissing := latestArteldNotice(msgsTwoDevs, dev1, "", domain.RequestBlockSourceACP, "2026-12-15T19:06:00Z", ""); nMissing != "" {
		t.Fatalf("dev1 without matching notice must not steal dev2 notice, got: %q", nMissing)
	}
}

// TestOptionDisambiguationAndPreWrapSecretRedaction covers adversarial-3/5/9:
// ALL options, recommendations, and recorded choices use a single unambiguous quoted
// format (injective via strconv.Unquote) so "yes " vs "\"yes \"" and whitespace/control
// variants never collide, quote semantics are explained, and secrets are redacted first.
func TestOptionDisambiguationAndPreWrapSecretRedaction(t *testing.T) {
	const synthSecret = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	opts := []string{"yes", "yes ", `"yes "`, "foo bar", "foo  bar", "foo\tbar", "a\\b", "foo\u00a0bar"}

	// Verify strict injectivity (zero collisions + exact strconv.Unquote recovery).
	seenFormatted := make(map[string]string, len(opts))
	for _, opt := range opts {
		formatted := FormatExactRepr(opt, synthSecret)
		if prev, dup := seenFormatted[formatted]; dup {
			t.Fatalf("collision between %q and %q -> %s", prev, opt, formatted)
		}
		seenFormatted[formatted] = opt
		recovered, err := strconv.Unquote(formatted)
		if err != nil || recovered != opt {
			t.Fatalf("FormatExactRepr(%q)=%s failed exact Unquote: got %q err=%v", opt, formatted, recovered, err)
		}
	}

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
				Options:        opts,
				Recommendation: "yes ",
				Choice:         `"yes "`,
			},
		},
	})

	// Narrow width 36 forces hard wrapping right through the 64-char token if it weren't redacted first!
	lines := RenderPlainLines(s, 36, 40, time.Now())
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, synthSecret) || strings.Contains(joined, synthSecret[:16]) || strings.Contains(joined, synthSecret[48:]) {
		t.Fatalf("secret fragment leaked into wrapped output:\n%s", joined)
	}
	if !strings.Contains(joined, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] redaction marker:\n%s", joined)
	}
	wide := strings.Join(RenderPlainLines(s, 110, 40, time.Now()), "\n")
	for _, want := range []string{
		`Отображение: внешние кавычки "…"`,
		`1. "yes"`,
		`2. "yes\x20" [рекомендовано]`,
		`3. "\"yes \""`,
		`4. "foo bar"`,
		`5. "foo\x20\x20bar"`,
		`6. "foo\tbar"`,
		`7. "a\\b"`,
		`8. "foo\u00a0bar"`,
	} {
		if !strings.Contains(wide, want) {
			t.Fatalf("expected %q in rendered question detail:\n%s", want, wide)
		}
	}
	recIdx := strings.Index(wide, "Рекомендация:")
	choiceIdx := strings.Index(wide, "Записанный выбор владельца:")
	if recIdx < 0 || choiceIdx < 0 || !strings.Contains(wide[recIdx:choiceIdx], `"yes\x20"`) || !strings.Contains(wide[choiceIdx:], `"\"yes \""`) {
		t.Fatalf("recommendation or recorded choice missing unified exact quoting:\n%s", wide)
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
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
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

// TestOverviewBackoffAndPaginationRecoverFromOversizedPayload verifies that
// GET /v1/overview payloads exceeding maxResponseBytes (4 MiB) do not cause a
// permanent "Связь потеряна" failure: FetchOverview halves limits and paginates
// via open_after until attention and bounded open items are merged.
func TestOverviewBackoffAndPaginationRecoverFromOversizedPayload(t *testing.T) {
	const (
		projID = "11111111-1111-4111-8111-111111111111"
		req1   = "22222222-2222-4222-8222-222222222222"
		req2   = "33333333-3333-4333-8333-333333333333"
		dec1   = "44444444-4444-4444-8444-444444444444"
		dec2   = "55555555-5555-4555-8555-555555555555"
	)
	var oversizedHits, page2Hits atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/overview" {
			http.NotFound(w, r)
			return
		}
		openLim, _ := strconv.Atoi(r.URL.Query().Get("open_limit"))
		after := r.URL.Query().Get("open_after")
		if openLim > 25 {
			oversizedHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(make([]byte, maxResponseBytes+16))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if after == "" {
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				QueuedRequests: []store.OverviewOpenRequest{},
				AsOf:           "2026-12-15T20:00:00Z",
				Projects: []store.OverviewProject{
					{ID: projID, Name: "Проект", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 2},
				},
				OpenRequests: []store.OverviewOpenRequest{
					{ID: req1, ProjectID: projID, Goal: "Первый вопрос", State: "in_progress", CreatedAt: "2026-12-15T19:00:00Z", OpenQuestions: 1},
				},
				OpenQuestions: []store.OverviewQuestion{
					{DecisionID: dec1, ProjectID: projID, RequestID: req1, RequestGoal: "Первый вопрос", Author: domain.Coordinator, Question: "Q1?", CreatedAt: "2026-12-15T19:01:00Z"},
				},
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
				OpenTruncated:      true,
				AttentionTruncated: true,
				OpenNextAfter:      "1:10",
			})
			return
		}
		if after == "1:10" {
			page2Hits.Add(1)
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				QueuedRequests: []store.OverviewOpenRequest{},
				AsOf:           "2026-12-15T20:00:01Z",
				Projects: []store.OverviewProject{
					{ID: projID, Name: "Проект", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 2},
				},
				OpenRequests: []store.OverviewOpenRequest{
					{ID: req2, ProjectID: projID, Goal: "Второй вопрос", State: "in_progress", CreatedAt: "2026-12-15T18:00:00Z", OpenQuestions: 1},
				},
				OpenQuestions: []store.OverviewQuestion{
					{DecisionID: dec2, ProjectID: projID, RequestID: req2, RequestGoal: "Второй вопрос", Author: domain.Coordinator, Question: "Q2?", CreatedAt: "2026-12-15T18:01:00Z"},
				},
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
				OpenTruncated:      false,
				AttentionTruncated: false,
			})
			return
		}
		http.Error(w, "unexpected cursor", http.StatusBadRequest)
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview should recover from >4 MiB via backoff+pagination, got: %v", err)
	}
	if oversizedHits.Load() == 0 || page2Hits.Load() != 1 {
		t.Fatalf("expected backoff and page 2 fetch, got oversized=%d page2=%d", oversizedHits.Load(), page2Hits.Load())
	}
	if snap.TotalQuestions != 2 || len(snap.ActiveRequests) != 2 || snap.AttentionUncertain {
		t.Fatalf("expected merged 2 questions and 2 active requests with AttentionUncertain=false, got q=%d active=%d uncertain=%v",
			snap.TotalQuestions, len(snap.ActiveRequests), snap.AttentionUncertain)
	}
}

// TestAttentionTruncatedSetsUncertainAndPreventsFalseResolved verifies that when
// AttentionTruncated is true in OverviewReport, the snapshot marks AttentionUncertain
// and syncOpenDetailsWithSnapshot does not falsely mark an open question Resolved.
func TestAttentionTruncatedSetsUncertainAndPreventsFalseResolved(t *testing.T) {
	c := &Client{token: testSecretToken}
	snap := c.snapshotFromOverviewReport(store.OverviewReport{
		AsOf: "2026-12-15T20:00:00Z",
		Projects: []store.OverviewProject{
			{ID: "p1", Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 5},
		},
		OpenRequests:       []store.OverviewOpenRequest{},
		DoneRequests:       []store.OverviewDoneRequest{},
		OpenQuestions:      []store.OverviewQuestion{},
		Blockers:           []store.OverviewBlocker{},
		OpenTruncated:      true,
		AttentionTruncated: true,
	})
	if !snap.AttentionUncertain || len(snap.PartialWarnings) == 0 {
		t.Fatalf("expected AttentionUncertain=true and warning when AttentionTruncated=true, got %+v", snap)
	}

	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAttention,
		Attention: &AttentionDetail{
			Item: AttentionItem{
				Key: "attn:question:d-older", Kind: AttentionQuestion,
				ProjectID: "p1", ProjectName: "Альфа", RequestID: "r-older", DecisionID: "d-older",
			},
			Loaded: true,
		},
	})
	s.ApplySnapshot(snap, nil)
	att := s.Views[len(s.Views)-1].Attention
	if att.Resolved || !att.Stale {
		t.Fatalf("truncated attention must keep open detail Stale=true and Resolved=false, got resolved=%v stale=%v", att.Resolved, att.Stale)
	}
}

type blockerFixtureScenario struct {
	reqID   string
	blocked []store.LiveBlockedItem
	cards   []domain.RequestCard
	reviews []domain.RequestReview
	channel []domain.ChannelMessage
}

func startBlockerDetailFixtureServer(t *testing.T, sc blockerFixtureScenario) *Client {
	t.Helper()
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/acp/v1/requests/" + sc.reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: sc.reqID, ProjectID: "11111111-1111-4111-8111-111111111111", Goal: "Blocker check", State: "in_progress"})
		case "/v1/stats/requests/" + sc.reqID:
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{Live: store.LiveMetrics{Blocked: sc.blocked}})
		case "/acp/v1/requests/" + sc.reqID + "/cards":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": sc.cards, "next_after": 0})
		case "/acp/v1/requests/" + sc.reqID + "/decisions":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestDecision{}, "next_after": 0})
		case "/acp/v1/requests/" + sc.reqID + "/reviews":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": sc.reviews, "next_after": 0})
		case "/acp/v1/requests/" + sc.reqID + "/channel":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": sc.channel, "next_after": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

// TestBlockerDetailAndRequestDetailCauseAttributionAndMultiDev covers bugs+impl-1:
// 1. Degraded review -> coordinator woken -> newer ACP block: both FetchAttentionDetail
// and FetchRequestDetail show the newer ACP notice (never the older degraded review).
// 2. Old ACP block -> newer failed review: both views link to the newer review notice.
// 3. Two blocked developers: each developer gets strictly its own ACP notice even when
// a newer review or newer other-developer notice exists in the channel.
func TestBlockerDetailAndRequestDetailCauseAttributionAndMultiDev(t *testing.T) {
	const (
		reqID  = "22222222-2222-4222-8222-222222222222"
		revID1 = "33333333-3333-4333-8333-333333333333"
		revID2 = "44444444-4444-4444-8444-444444444444"
		dev1   = "55555555-5555-4555-8555-555555555555"
		dev2   = "66666666-6666-4666-8666-666666666666"
	)
	strPtr := func(v string) *string { return &v }

	// Direction A: degraded review at 19:00 -> newer coordinator ACP timeout at 19:05.
	cA := startBlockerDetailFixtureServer(t, blockerFixtureScenario{
		reqID: reqID,
		blocked: []store.LiveBlockedItem{{
			RequestID: reqID, Participant: domain.Coordinator, Role: domain.Coordinator,
			BlockedSince: strPtr("2026-12-15T19:05:00Z"),
			Blocker:      store.LiveBlocker{Kind: "timeout", Outcome: strPtr("timeout"), TurnPhase: strPtr("running")},
		}},
		reviews: []domain.RequestReview{{
			ID: revID1, RequestID: reqID, Round: 1, Profile: "hybrid",
			State: domain.RequestReviewDegraded, CreatedAt: "2026-12-15T18:59:00Z", FinishedAt: "2026-12-15T19:00:00Z",
		}},
		channel: []domain.ChannelMessage{
			{ID: "m1", Author: "arteld", Recipient: "owner", Text: "Request review round 1 (" + revID1 + ") returned an incomplete report (degraded).", CreatedAt: "2026-12-15T19:00:00Z"},
			{ID: "m2", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: timeout.", CreatedAt: "2026-12-15T19:05:00Z"},
		},
	})
	attA := cA.FetchAttentionDetail(context.Background(), AttentionItem{
		Key: "attn:blocker:" + reqID + ":coordinator", Kind: AttentionBlocker, RequestID: reqID,
		Participant: domain.Coordinator, Role: "Координатор", BlockSource: domain.RequestBlockSourceACP, Since: "2026-12-15T19:05:00Z",
	})
	if !strings.Contains(attA.ChannelNotice, "ACP assignment coordinator blocked: timeout") {
		t.Fatalf("Direction A FetchAttentionDetail picked stale degraded review: %q", attA.ChannelNotice)
	}
	reqA := cA.FetchRequestDetail(context.Background(), reqID, "Альфа")
	if len(reqA.BlockerNotices) != 1 || !strings.Contains(reqA.BlockerNotices[0].Notice, "ACP assignment coordinator blocked: timeout") {
		t.Fatalf("Direction A FetchRequestDetail picked stale degraded review: %+v", reqA.BlockerNotices)
	}

	// Direction B: old coordinator ACP block at 19:00 -> newer failed review at 19:10 (even with unknown BlockSource).
	cB := startBlockerDetailFixtureServer(t, blockerFixtureScenario{
		reqID: reqID,
		blocked: []store.LiveBlockedItem{{
			RequestID: reqID, Participant: domain.Coordinator, Role: domain.Coordinator,
			BlockedSince: strPtr("2026-12-15T19:00:00Z"),
			Blocker:      store.LiveBlocker{Kind: "stalled", Outcome: strPtr("stalled"), TurnPhase: strPtr("running")},
		}},
		reviews: []domain.RequestReview{{
			ID: revID2, RequestID: reqID, Round: 5, Profile: "hybrid-final",
			State: domain.RequestReviewFailed, StopReason: "max review rounds reached",
			CreatedAt: "2026-12-15T19:09:00Z", FinishedAt: "2026-12-15T19:10:00Z",
		}},
		channel: []domain.ChannelMessage{
			{ID: "m1", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: stalled.", CreatedAt: "2026-12-15T19:00:00Z"},
			{ID: "m2", Author: "arteld", Recipient: "owner", Text: "Request review round 5 (" + revID2 + ") blocked: max review rounds reached.", CreatedAt: "2026-12-15T19:10:00Z"},
		},
	})
	attB := cB.FetchAttentionDetail(context.Background(), AttentionItem{
		Key: "attn:blocker:" + reqID + ":coordinator", Kind: AttentionBlocker, RequestID: reqID,
		Participant: domain.Coordinator, Role: "Координатор", BlockSource: "", Since: "2026-12-15T19:00:00Z",
	})
	if !strings.Contains(attB.ChannelNotice, "max review rounds reached") {
		t.Fatalf("Direction B FetchAttentionDetail missed newer failed review: %q", attB.ChannelNotice)
	}
	reqB := cB.FetchRequestDetail(context.Background(), reqID, "Альфа")
	if len(reqB.BlockerNotices) != 1 || !strings.Contains(reqB.BlockerNotices[0].Notice, "max review rounds reached") {
		t.Fatalf("Direction B FetchRequestDetail missed newer failed review: %+v", reqB.BlockerNotices)
	}

	// Multi-developer case: dev1 and dev2 both blocked, plus a failed review at 19:10.
	cDev := startBlockerDetailFixtureServer(t, blockerFixtureScenario{
		reqID: reqID,
		cards: []domain.RequestCard{
			{ID: dev1, RequestID: reqID, Title: "Карточка 1", State: "development"},
			{ID: dev2, RequestID: reqID, Title: "Карточка 2", State: "development"},
		},
		blocked: []store.LiveBlockedItem{
			{RequestID: reqID, Participant: dev1, Role: "developer", CardID: strPtr(dev1), BlockedSince: strPtr("2026-12-15T19:00:00Z"), Blocker: store.LiveBlocker{Kind: "timeout", Outcome: strPtr("timeout")}},
			{RequestID: reqID, Participant: dev2, Role: "developer", CardID: strPtr(dev2), BlockedSince: strPtr("2026-12-15T19:05:00Z"), Blocker: store.LiveBlocker{Kind: "stalled", Outcome: strPtr("stalled")}},
		},
		reviews: []domain.RequestReview{{
			ID: revID2, RequestID: reqID, Round: 2, Profile: "hybrid", State: domain.RequestReviewDegraded,
			CreatedAt: "2026-12-15T19:09:00Z", FinishedAt: "2026-12-15T19:10:00Z",
		}},
		channel: []domain.ChannelMessage{
			{ID: "m1", Author: "arteld", Recipient: "owner", Text: "ACP assignment " + dev1 + " blocked: timeout.", CreatedAt: "2026-12-15T19:00:00Z"},
			{ID: "m2", Author: "arteld", Recipient: "owner", Text: "ACP assignment " + dev2 + " blocked: stalled.", CreatedAt: "2026-12-15T19:05:00Z"},
			{ID: "m3", Author: "arteld", Recipient: "owner", Text: "Request review round 2 (" + revID2 + ") returned an incomplete report (degraded).", CreatedAt: "2026-12-15T19:10:00Z"},
		},
	})
	attDev1 := cDev.FetchAttentionDetail(context.Background(), AttentionItem{
		Key: "attn:blocker:" + reqID + ":" + dev1, Kind: AttentionBlocker, RequestID: reqID,
		Participant: dev1, Role: "Разработчик", BlockSource: "", Since: "2026-12-15T19:00:00Z",
	})
	if !strings.Contains(attDev1.ChannelNotice, dev1) || strings.Contains(attDev1.ChannelNotice, dev2) || strings.Contains(attDev1.ChannelNotice, revID2) {
		t.Fatalf("dev1 FetchAttentionDetail contaminated: %q", attDev1.ChannelNotice)
	}
	reqDev := cDev.FetchRequestDetail(context.Background(), reqID, "Альфа")
	if len(reqDev.BlockerNotices) != 2 || !strings.Contains(reqDev.BlockerNotices[0].Notice, dev1) || !strings.Contains(reqDev.BlockerNotices[1].Notice, dev2) {
		t.Fatalf("multi-developer FetchRequestDetail notices wrong: %+v", reqDev.BlockerNotices)
	}
}

// TestOverviewContinuesPastExactQuestionPageBoundaryForLiveExecutor covers adversarial-2:
// when page 1 has exactly DefaultOverviewOpenLimit (200) Tier-1 questions
// (open_truncated=true, attention_truncated=false, active_truncated=true),
// FetchOverview MUST still fetch page 2 so a live running agent is never hidden.
func TestOverviewContinuesPastExactQuestionPageBoundaryForLiveExecutor(t *testing.T) {
	const (
		projID = "11111111-1111-4111-8111-111111111111"
		runReq = "99999999-9999-4999-8999-999999999999"
	)
	page1Reqs := make([]store.OverviewOpenRequest, store.DefaultOverviewOpenLimit)
	page1Qs := make([]store.OverviewQuestion, store.DefaultOverviewOpenLimit)
	for i := range store.DefaultOverviewOpenLimit {
		rid := "00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(strconv.Itoa(i+1))) + strconv.Itoa(i+1)
		did := "10000000-0000-4000-8000-" + strings.Repeat("0", 12-len(strconv.Itoa(i+1))) + strconv.Itoa(i+1)
		page1Reqs[i] = store.OverviewOpenRequest{ID: rid, ProjectID: projID, Goal: "Q", State: "in_progress", CreatedAt: "2026-12-15T19:00:00Z", OpenQuestions: 1}
		page1Qs[i] = store.OverviewQuestion{DecisionID: did, ProjectID: projID, RequestID: rid, RequestGoal: "Q", Author: domain.Coordinator, Question: "?", CreatedAt: "2026-12-15T19:00:00Z"}
	}
	var page2Hits atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		after := r.URL.Query().Get("open_after")
		if after == "" {
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				QueuedRequests:     []store.OverviewOpenRequest{},
				AsOf:               "2026-12-15T20:00:00Z",
				Projects:           []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: store.DefaultOverviewOpenLimit + 1}},
				OpenRequests:       page1Reqs,
				OpenQuestions:      page1Qs,
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
				OpenTruncated:      true,
				AttentionTruncated: false,
				ActiveTruncated:    true,
				OpenNextAfter:      "1:50",
			})
			return
		}
		if after == "1:50" {
			page2Hits.Add(1)
			model := "gpt-6.2-astra"
			adapter := "codex"
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				QueuedRequests: []store.OverviewOpenRequest{},
				AsOf:           "2026-12-15T20:00:01Z",
				Projects:       []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: store.DefaultOverviewOpenLimit + 1}},
				OpenRequests: []store.OverviewOpenRequest{{
					ID: runReq, ProjectID: projID, Goal: "Работающий агент на 2-й странице", State: "in_progress", CreatedAt: "2026-12-15T18:00:00Z",
					Running: &store.OverviewRunning{Participant: domain.Coordinator, Role: domain.Coordinator, TurnPhase: "running", Adapter: &adapter, ConfiguredModel: &model},
				}},
				OpenQuestions:      []store.OverviewQuestion{},
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
				OpenTruncated:      false,
				AttentionTruncated: false,
				ActiveTruncated:    false,
			})
			return
		}
		http.Error(w, "unexpected cursor", http.StatusBadRequest)
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview: %v", err)
	}
	if page2Hits.Load() != 1 {
		t.Fatalf("expected page 2 fetch past exact 200-question boundary, got %d hits", page2Hits.Load())
	}
	foundRunner := false
	for _, r := range snap.ActiveRequests {
		if r.RequestID == runReq && r.DisplayState == "В работе" {
			foundRunner = true
			break
		}
	}
	if !foundRunner {
		t.Fatalf("live running agent on page 2 was hidden past exact 200-question boundary")
	}
}

// TestFormatBashArgExactBytesInRealBash covers adversarial-1:
// verifies by invoking actual bash that FormatBashArg passes the exact original bytes
// as a CLI argument for trailing/leading/repeated spaces, literal escape sequences
// (like "yes\x20"), quotes, backslashes, trailing newlines, shell metacharacters
// ($HOME, $(...), backticks, globs) without executing them, NBSP, dashes, and Cyrillic,
// while still redacting a known owner secret.
func TestFormatBashArgExactBytesInRealBash(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available in PATH")
	}
	cases := []string{
		"yes",
		"yes ",
		" yes",
		`yes\x20`,
		`yes\x20 `,
		`"yes "`,
		`"yes " `,
		"foo bar",
		"foo  bar",
		"foo\tbar",
		"line1\nline2\n",
		"it's $HOME $(echo PWNED) `echo PWNED` *",
		`a\b\n\t`,
		"foo\u00a0bar",
		"-n",
		"--help",
		"Компактный JSON",
	}
	for _, want := range cases {
		arg := FormatBashArg(want, "")
		// #nosec G204 -- Intentional bash evaluation of generated --choice=<arg> literal in isolated test.
		cmd := exec.CommandContext(t.Context(), bashPath, "-c", `printf -- '%s' --choice=`+arg)
		out, runErr := cmd.Output()
		if runErr != nil {
			t.Fatalf("bash failed for %q (arg=%s): %v", want, arg, runErr)
		}
		got, hasPrefix := strings.CutPrefix(string(out), "--choice=")
		if !hasPrefix || got != want {
			t.Fatalf("bash bytes mismatch for %q (arg=%s): got %x (%q), want %x (%q)", want, arg, []byte(got), got, []byte(want), want)
		}
	}

	const secret = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	redactedArg := FormatBashArg("prefix "+secret+" ", secret)
	if strings.Contains(redactedArg, secret) || !strings.Contains(redactedArg, "[СКРЫТО]") {
		t.Fatalf("FormatBashArg leaked secret: %q", redactedArg)
	}
}

// TestOverviewQuestionPaginationAndReservedQueuePast200Questions covers adversarial-2
// and adversarial-3 on the TUI client and renderer:
// 1. FetchOverview paginates question_after across pages and merges all open questions.
// 2. Reserved queued_requests stays visible even when 200 questions fill open_requests.
// 3. QueuedTruncated renders honest truncation labels and never false "ОЧЕРЕДЬ (0)" / "Очередь пуста.".
func TestOverviewQuestionPaginationAndReservedQueuePast200Questions(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		todoReq = "77777777-7777-4777-8777-777777777777"
		q2ID    = "88888888-8888-4888-8888-888888888888"
	)
	page1Reqs := make([]store.OverviewOpenRequest, store.DefaultOverviewOpenLimit)
	for i := range store.DefaultOverviewOpenLimit {
		rid := "00000000-0000-4000-8000-" + strings.Repeat("0", 12-len(strconv.Itoa(i+1))) + strconv.Itoa(i+1)
		page1Reqs[i] = store.OverviewOpenRequest{ID: rid, ProjectID: projID, Goal: "Q", State: "in_progress", CreatedAt: "2026-12-15T19:00:00Z", OpenQuestions: 1}
	}
	var qPage2Hits atomic.Int32
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		qAfter := r.URL.Query().Get("question_after")
		if qAfter == "" {
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:               "2026-12-15T20:00:00Z",
				Projects:           []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 201, OpenQuestionCount: 2}},
				OpenRequests:       page1Reqs,
				QueuedRequests:     []store.OverviewOpenRequest{{ID: todoReq, ProjectID: projID, Goal: "Задача в очереди за 200 вопросами", State: "todo", CreatedAt: "2026-12-15T18:00:00Z"}},
				DoneRequests:       []store.OverviewDoneRequest{{ID: "66666666-6666-4666-8666-666666666666", ProjectID: projID, Goal: "Готово", State: "done", CreatedAt: "2026-12-15T17:00:00Z"}},
				OpenQuestions:      []store.OverviewQuestion{{DecisionID: "55555555-5555-4555-8555-555555555555", ProjectID: projID, RequestID: page1Reqs[0].ID, RequestGoal: "Q", Author: domain.Coordinator, Question: "Q1?", CreatedAt: "2026-12-15T19:00:00Z"}},
				Blockers:           []store.OverviewBlocker{},
				TotalOpenQuestions: 2,
				QuestionsTruncated: true,
				QuestionNextAfter:  42,
				QueuedTruncated:    true,
			})
			return
		}
		if qAfter == "42" {
			qPage2Hits.Add(1)
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:               "2026-12-15T20:00:01Z",
				Projects:           []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 201, OpenQuestionCount: 2}},
				OpenRequests:       []store.OverviewOpenRequest{},
				QueuedRequests:     []store.OverviewOpenRequest{},
				DoneRequests:       []store.OverviewDoneRequest{},
				OpenQuestions:      []store.OverviewQuestion{{DecisionID: q2ID, ProjectID: projID, RequestID: page1Reqs[1].ID, RequestGoal: "Q", Author: domain.Coordinator, Question: "Q2?", CreatedAt: "2026-12-15T19:01:00Z"}},
				Blockers:           []store.OverviewBlocker{},
				TotalOpenQuestions: 2,
				QuestionsTruncated: false,
			})
			return
		}
		http.Error(w, "unexpected question_after", http.StatusBadRequest)
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview: %v", err)
	}
	if qPage2Hits.Load() != 1 || snap.TotalQuestions != 2 || len(snap.Attention) != 2 {
		t.Fatalf("expected question_after page 2 merged into 2 questions, got hits=%d total=%d attn=%d", qPage2Hits.Load(), snap.TotalQuestions, len(snap.Attention))
	}
	if len(snap.QueuedRequests) != 1 || snap.QueuedRequests[0].RequestID != todoReq || !snap.QueuedTruncated {
		t.Fatalf("reserved todo behind 200 questions lost: %+v trunc=%v", snap.QueuedRequests, snap.QueuedTruncated)
	}

	// Render with QueuedTruncated=true and 1 visible row -> must show "ОЧЕРЕДЬ (1+, показана часть)".
	s := NewState(srv.URL)
	s.ApplySnapshot(snap, nil)
	s.SelectedKey = "req:" + todoReq
	rendered := strings.Join(RenderPlainLines(s, 100, 30, time.Now()), "\n")
	if !strings.Contains(rendered, "ОЧЕРЕДЬ (1+, показана часть)") || !strings.Contains(rendered, "Задача в очереди за 200 вопросами") {
		t.Fatalf("expected truncated queue header and todo row:\n%s", rendered)
	}

	// Render with QueuedTruncated=true and 0 visible rows -> must NOT show false "ОЧЕРЕДЬ (0)" or "Очередь пуста.".
	snap.QueuedRequests = nil
	s.ApplySnapshot(snap, nil)
	s.SelectedKey = "toggle:done"
	renderedEmptyTrunc := strings.Join(RenderPlainLines(s, 100, 30, time.Now()), "\n")
	if strings.Contains(renderedEmptyTrunc, "ОЧЕРЕДЬ (0)") || strings.Contains(renderedEmptyTrunc, "Очередь пуста.") || !strings.Contains(renderedEmptyTrunc, "ОЧЕРЕДЬ (усечена)") {
		t.Fatalf("truncated empty queue showed false zero:\n%s", renderedEmptyTrunc)
	}
}

// TestOverviewPreviewBoundarySecretRedactionEndToEnd covers adversarial-2:
// when server overview previews truncate at 256 or 512 runes right across a
// 64-char owner token (leaving 4..63 chars + '…'), client ingestion and Render
// must redact the truncated prefix across goals, questions, card titles,
// blocker/review stop reasons, and completed requests with zero raw-output leaks.
func TestOverviewPreviewBoundarySecretRedactionEndToEnd(t *testing.T) {
	// Synthetic 64-hex test credential (not a real token).
	synthSecret := strings.Repeat("7f8e9d0c1b2a3948", 4)
	// First verify the 100% REAL store.Overview -> HTTP API -> Client.FetchOverview -> Render
	// path where Store.Overview truncates 193 chars + 64-char token at 256 runes (leaving 63 chars + '…')
	// and 449 chars + 64-char token at 512 runes!
	assertRealStoreOverviewBoundaryRedaction(t, synthSecret)

	// Also verify all overview preview field shapes across varying prefix lengths (4, 12, 30, 40, 63 chars).
	goal256Cut63 := strings.Repeat("A", 193) + synthSecret[:63] + "…"
	q256Cut12 := strings.Repeat("Q", 244) + synthSecret[:12] + "…"
	card256Cut4 := strings.Repeat("C", 252) + synthSecret[:4] + "…"
	stop256Cut40 := strings.Repeat("S", 216) + synthSecret[:40] + "…"
	goal512Cut63 := strings.Repeat("G", 449) + synthSecret[:63] + "…"
	done512Cut30 := strings.Repeat("D", 482) + synthSecret[:30] + "…"

	const (
		projID = "11111111-1111-4111-8111-111111111111"
		qReqID = "22222222-2222-4222-8222-222222222222"
		bReqID = "33333333-3333-4333-8333-333333333333"
		dReqID = "44444444-4444-4444-8444-444444444444"
		decID  = "55555555-5555-4555-8555-555555555555"
		cardID = "66666666-6666-4666-8666-666666666666"
		revID  = "77777777-7777-4777-8777-777777777777"
	)
	strPtr := func(v string) *string { return &v }
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(store.OverviewReport{
			AsOf:     "2026-12-15T20:00:00Z",
			Projects: []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 2, OpenQuestionCount: 1}},
			OpenRequests: []store.OverviewOpenRequest{
				{ID: qReqID, ProjectID: projID, Goal: goal512Cut63, State: "in_progress", CreatedAt: "2026-12-15T19:00:00Z", OpenQuestions: 1},
				{ID: bReqID, ProjectID: projID, Goal: goal512Cut63, State: "in_progress", CreatedAt: "2026-12-15T19:01:00Z", ActiveBlockers: 1},
			},
			QueuedRequests: []store.OverviewOpenRequest{},
			DoneRequests:   []store.OverviewDoneRequest{{ID: dReqID, ProjectID: projID, Goal: done512Cut30, State: "done", CreatedAt: "2026-12-15T18:00:00Z"}},
			OpenQuestions: []store.OverviewQuestion{{
				DecisionID: decID, ProjectID: projID, RequestID: qReqID, RequestGoal: goal256Cut63,
				Author: domain.Coordinator, Question: q256Cut12, CreatedAt: "2026-12-15T19:00:10Z",
			}},
			Blockers: []store.OverviewBlocker{{
				ProjectID: projID, RequestID: bReqID, RequestGoal: goal256Cut63,
				Participant: cardID, Role: "developer", CardID: strPtr(cardID), CardTitle: strPtr(card256Cut4),
				BlockSource: domain.RequestBlockSourceACP, BlockerKind: "timeout",
				StopReason: strPtr(stop256Cut40),
				Review: &store.OverviewReview{
					ID: revID, Round: 1, Profile: "hybrid", State: domain.RequestReviewFailed,
					StopReason: stop256Cut40, CreatedAt: "2026-12-15T19:01:00Z",
				},
			}},
			TotalOpenQuestions: 1,
		})
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), synthSecret)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("FetchOverview: %v", err)
	}

	assertNoTokenPrefix := func(label, raw string) {
		t.Helper()
		for _, n := range []int{4, 8, 12, 30, 40, 63, 64} {
			if strings.Contains(raw, synthSecret[:n]) {
				t.Fatalf("%s leaked %d-char secret prefix %q in:\n%s", label, n, synthSecret[:n], raw)
			}
		}
	}

	// Verify ingested snapshot fields themselves already replaced every truncated secret prefix.
	for _, a := range snap.Attention {
		assertNoTokenPrefix("attention.RequestGoal", a.RequestGoal)
		assertNoTokenPrefix("attention.QuestionPreview", a.QuestionPreview)
		assertNoTokenPrefix("attention.CardTitle", a.CardTitle)
		if a.Blocker != nil && a.Blocker.StopReason != nil {
			assertNoTokenPrefix("blocker.StopReason", *a.Blocker.StopReason)
		}
		if a.Review != nil {
			assertNoTokenPrefix("blocker.Review.StopReason", a.Review.StopReason)
		}
	}
	for _, r := range snap.ActiveRequests {
		assertNoTokenPrefix("active.Goal", r.Goal)
	}
	for _, d := range snap.DoneRequests {
		assertNoTokenPrefix("done.Goal", d.Goal)
	}

	// Verify raw ANSI Render output across main screen, question detail, and blocker detail!
	s := NewState(srv.URL)
	s.Secret = synthSecret
	s.DoneExpanded = true
	s.ApplySnapshot(snap, nil)

	rawMain := Render(s, 600, 40, time.Now())
	assertNoTokenPrefix("raw main Render", rawMain)
	if !strings.Contains(rawMain, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] marker in raw main Render")
	}

	// Open question detail -> raw Render must show [СКРЫТО] in goal with zero secret prefix.
	qItem := snap.Attention[0]
	s.Views = append(s.Views, ViewFrame{Kind: ViewAttention, Attention: &AttentionDetail{Item: qItem, Loaded: true}})
	rawQ := Render(s, 300, 40, time.Now())
	assertNoTokenPrefix("raw question detail Render", rawQ)
	if !strings.Contains(rawQ, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] marker in question detail Render")
	}

	// Open blocker detail -> raw Render must show [СКРЫТО] in goal/card/stop_reason with zero secret prefix.
	bItem := snap.Attention[1]
	s.Views[len(s.Views)-1] = ViewFrame{Kind: ViewAttention, Attention: &AttentionDetail{Item: bItem, Loaded: true}}
	rawB := Render(s, 300, 40, time.Now())
	assertNoTokenPrefix("raw blocker detail Render", rawB)
	if !strings.Contains(rawB, "[СКРЫТО]") {
		t.Fatalf("expected [СКРЫТО] marker in blocker detail Render")
	}
}

func assertRealStoreOverviewBoundaryRedaction(t *testing.T, synthTok string) {
	t.Helper()
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "real_redact.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	rawAPI := api.New(t.Context(), st)
	var srv *httptest.Server
	srv = localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.Protect(synthTok, strings.TrimPrefix(srv.URL, "https://"), rawAPI).ServeHTTP(w, r)
	}))
	defer srv.Close()

	postJSON := func(token, participant, path string, payload any) []byte {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", uuid.NewV4().String())
		if participant != "" {
			req.Header.Set("X-Artel-Participant", participant)
		}
		// #nosec G704 -- Local httptest.Server loopback URL in unit test.
		resp, err := localtest.Daemon(t, srv.URL).HTTPClient(5 * time.Second).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST %s -> HTTP %d", path, resp.StatusCode)
		}
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return out.Bytes()
	}

	repoDir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", "init"},
	} {
		// #nosec G204 -- Isolated local git init in t.TempDir() for unit test.
		c := exec.CommandContext(t.Context(), "git", args...)
		c.Dir = repoDir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	var proj struct{ ID string }
	_ = json.Unmarshal(postJSON(synthTok, "", "/v1/projects", map[string]any{"name": "Альфа", "root_path": repoDir}), &proj)
	var req256 struct{ ID string }
	_ = json.Unmarshal(postJSON(synthTok, "", "/acp/v1/requests", map[string]any{
		"project_id": proj.ID,
		"goal":       strings.Repeat("A", 193) + synthTok, // 256-rune preview in OverviewQuestion.RequestGoal slices at 63 chars!
	}), &req256)
	var req512 struct{ ID string }
	_ = json.Unmarshal(postJSON(synthTok, "", "/acp/v1/requests", map[string]any{
		"project_id": proj.ID,
		"goal":       strings.Repeat("B", 449) + synthTok, // 512-rune preview in OverviewOpenRequest.Goal slices at 63 chars!
	}), &req512)

	inst, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	grant := app.NewRequestCredential(synthTok, inst, req256.ID, domain.Coordinator)
	postJSON(grant.Token, domain.Coordinator, "/acp/v1/requests/"+req256.ID+"/start", map[string]any{})
	postJSON(grant.Token, domain.Coordinator, "/acp/v1/requests/"+req256.ID+"/decisions", map[string]any{
		"question":       strings.Repeat("Q", 193) + synthTok,
		"scope":          "UX",
		"options":        []string{"A", "B"},
		"recommendation": "A",
	})

	client, err := NewClient(localtest.Daemon(t, srv.URL), synthTok)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	snap, err := client.FetchOverview(context.Background())
	if err != nil {
		t.Fatalf("real Store.Overview FetchOverview: %v", err)
	}
	s := NewState(srv.URL)
	s.Secret = synthTok
	s.ApplySnapshot(snap, nil)

	rawMain := Render(s, 600, 40, time.Now())
	s.Views = append(s.Views, ViewFrame{Kind: ViewAttention, Attention: &AttentionDetail{Item: snap.Attention[0], Loaded: true}})
	rawQ := Render(s, 300, 40, time.Now())

	for _, out := range []string{rawMain, rawQ} {
		for _, n := range []int{4, 16, 63, 64} {
			if strings.Contains(out, synthTok[:n]) {
				t.Fatalf("real store overview leaked %d-char secret prefix:\n%s", n, out)
			}
		}
		if !strings.Contains(out, "[СКРЫТО]") {
			t.Fatalf("expected [СКРЫТО] marker in real store overview output:\n%s", out)
		}
	}
}

type recordingScreen struct {
	w, h  int
	mu    sync.Mutex
	frame string
}

func (s *recordingScreen) Size() (int, int) { return s.w, s.h }
func (s *recordingScreen) WriteFrame(frame string) error {
	s.mu.Lock()
	s.frame = frame
	s.mu.Unlock()
	return nil
}
func (s *recordingScreen) Restore() error { return nil }
func (s *recordingScreen) LastFrame() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame
}

// TestRunnerAutoRefreshAvoidsRepeatedRequestMetricsHistoryScans covers adversarial-1:
// verifies by counting real HTTP calls to /v1/stats/requests/{id} across multiple
// automatic overview ticks (with advancing as_of and ElapsedMS) that:
//  1. Open ViewAttention (blocker) does NOT repeat RequestMetrics on unchanged ticks,
//     while manual 'r' explicitly refreshes.
//  2. Open ViewRequest (active) does NOT repeat RequestMetrics on unchanged ticks,
//     refreshes once when material state changes (e.g. ACPTurns/CardsDone), and stops again.
//  3. Open ViewRequest (done) caches immutable completed details across ticks and re-opens,
//     only re-fetching on manual 'r'.
func TestRunnerAutoRefreshAvoidsRepeatedRequestMetricsHistoryScans(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		openReq = "22222222-2222-4222-8222-222222222222"
		doneReq = "33333333-3333-4333-8333-333333333333"
	)
	var (
		overviewHits    atomic.Int32
		openMetricsHits atomic.Int32
		doneMetricsHits atomic.Int32
		materialBump    atomic.Int32
		required        atomic.Bool
		cardVersion     atomic.Int64
	)
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			<-r.Context().Done()
			return
		case "/v1/overview":
			tick := int64(overviewHits.Add(1))
			turns := 1 + int(materialBump.Load())
			el := 10_000 + tick*1000 // advances every tick!
			since := "2026-12-15T19:00:00Z"
			asOf := time.Date(2026, 12, 15, 20, 0, int(tick%60), 0, time.UTC).Format(time.RFC3339Nano)
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:     asOf,
				Projects: []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 1}},
				OpenRequests: []store.OverviewOpenRequest{{
					ID: openReq, ProjectID: projID, Goal: "Активный с блокировкой", State: "in_progress",
					CreatedAt: since, ElapsedMS: &el, ActiveBlockers: 1, ReviewRequired: required.Load(), CardVersionSum: cardVersion.Load(),
					Usage: store.OverviewUsage{ACPTurns: turns, ActiveMS: &el},
				}},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests: []store.OverviewDoneRequest{{
					ID: doneReq, ProjectID: projID, Goal: "Завершённый запрос", State: "done", HasSummary: true, CreatedAt: "2026-12-15T18:00:00Z",
				}},
				OpenQuestions: []store.OverviewQuestion{},
				Blockers: []store.OverviewBlocker{{
					ProjectID: projID, RequestID: openReq, RequestGoal: "Активный с блокировкой",
					Participant: domain.Coordinator, Role: domain.Coordinator,
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "timeout",
					BlockedSince: &since, ElapsedMS: &el,
				}},
			})
		case "/v1/stats/requests/" + openReq:
			openMetricsHits.Add(1)
			since := "2026-12-15T19:00:00Z"
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
				Live: store.LiveMetrics{Blocked: []store.LiveBlockedItem{{
					RequestID: openReq, Participant: domain.Coordinator, Role: domain.Coordinator,
					BlockedSince: &since, Blocker: store.LiveBlocker{Kind: "timeout"},
				}}},
			})
		case "/v1/stats/requests/" + doneReq:
			doneMetricsHits.Add(1)
			_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{Flow: store.RequestFlow{State: "done"}})
		case "/acp/v1/requests/" + openReq:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: openReq, ProjectID: projID, Goal: "Активный с блокировкой", State: "in_progress", ReviewRequired: required.Load()})
		case "/acp/v1/requests/" + doneReq:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: doneReq, ProjectID: projID, Goal: "Завершённый запрос", State: "done",
				Result: &domain.RequestResult{Summary: "Готово", Revision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			})
		case "/acp/v1/requests/" + openReq + "/cards":
			stage := "review"
			if cardVersion.Load() > 0 {
				stage = "testing"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []domain.RequestCard{{ID: "c1", Title: "Открытая карточка", State: stage}}})
		case "/acp/v1/requests/" + doneReq + "/cards",
			"/acp/v1/requests/" + openReq + "/decisions", "/acp/v1/requests/" + doneReq + "/decisions",
			"/acp/v1/requests/" + openReq + "/reviews", "/acp/v1/requests/" + doneReq + "/reviews",
			"/acp/v1/requests/" + openReq + "/channel", "/acp/v1/requests/" + doneReq + "/channel":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 120, h: 40}
	waitUntil := func(label string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s (overview=%d openMetrics=%d doneMetrics=%d)\n%s",
			label, overviewHits.Load(), openMetricsHits.Load(), doneMetricsHits.Load(), screen.LastFrame())
	}

	keys := make(chan Key, 32)
	runDone := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		runDone <- Run(ctx, client, screen, keys, nil, RunConfig{RefreshInterval: 40 * time.Millisecond})
	}()

	// 1. Wait for initial overview, open blocker (top attention item) -> exactly 1 RequestMetrics call across >=4 ticks.
	waitUntil("initial overview", func() bool {
		return screenContainsAll(screen, "> [Блокировка] [Альфа]", "Активный с блокировкой", "ЗАВЕРШЁННЫЕ (1)")
	})
	keys <- Key{Code: KeyEnter}
	waitUntil("initial blocker metrics", func() bool {
		return hitsAndScreen(&openMetricsHits, 1, screen, "БЛОКИРОВКА")
	})
	baseOv := overviewHits.Load()
	waitUntil("4+ auto overview ticks while blocker open", func() bool { return overviewHits.Load() >= baseOv+4 })
	if got := openMetricsHits.Load(); got != 1 {
		t.Fatalf("blocker auto-refresh repeated RequestMetrics on unchanged ticks: got %d want 1", got)
	}

	// 2. Press Enter from blocker to open active RequestDetail -> +1 call (total 2), stays 2 across >=4 unchanged ticks.
	keys <- Key{Code: KeyEnter}
	waitUntil("initial open request metrics", func() bool {
		return hitsAndScreen(&openMetricsHits, 2, screen, "ДЕТАЛИ ЗАПРОСА")
	})
	baseOv = overviewHits.Load()
	waitUntil("4+ auto overview ticks while open request unchanged", func() bool { return overviewHits.Load() >= baseOv+4 })
	if got := openMetricsHits.Load(); got != 2 {
		t.Fatalf("open request auto-refresh repeated RequestMetrics on unchanged ticks: got %d want 2", got)
	}

	// 3. Trigger a material change (ACPTurns increments) -> auto-refresh updates once (total 3), then stays 3!
	materialBump.Store(1)
	waitUntil("material change refresh", func() bool { return openMetricsHits.Load() == 3 })
	baseOv = overviewHits.Load()
	waitUntil("3+ unchanged ticks after material change", func() bool { return overviewHits.Load() >= baseOv+3 })
	if got := openMetricsHits.Load(); got != 3 {
		t.Fatalf("open request kept polling RequestMetrics after material change settled: got %d want 3", got)
	}

	// A policy change and a card transition must each refresh the open view
	// even when neither the assignment nor the ACP counters change.
	required.Store(true)
	waitUntil("effective review requirement", func() bool { return strings.Contains(screen.LastFrame(), "обязательно (revmux)") })
	cardVersion.Store(1)
	waitUntil("card changed stage", func() bool { return strings.Contains(screen.LastFrame(), cardStageRU("testing")) })

	// 4. Return to main (Esc, Esc), expand Done ('c'), jump to bottom ('G'), open Done request (Enter) ->
	//    loads once (doneMetricsHits==1), stays 1 across >=4 ticks AND across Esc + re-open!
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyRune, Rune: 'c'}
	keys <- Key{Code: KeyRune, Rune: 'G'}
	keys <- Key{Code: KeyEnter}
	waitUntil("initial done request metrics", func() bool {
		return hitsAndScreen(&doneMetricsHits, 1, screen, "ДЕТАЛИ ЗАПРОСА", "Готово")
	})
	baseOv = overviewHits.Load()
	waitUntil("4+ auto overview ticks while done request open", func() bool { return overviewHits.Load() >= baseOv+4 })
	if got := doneMetricsHits.Load(); got != 1 {
		t.Fatalf("done request auto-refresh repeated RequestMetrics: got %d want 1", got)
	}
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyEnter}
	baseOv = overviewHits.Load()
	waitUntil("2+ ticks after cached done re-open", func() bool { return overviewHits.Load() >= baseOv+2 })
	if got := doneMetricsHits.Load(); got != 1 {
		t.Fatalf("re-opening cached done request re-scanned RequestMetrics: got %d want 1", got)
	}

	// 5. Manual 'r' on done request MUST explicitly refresh (doneMetricsHits -> 2).
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntil("manual r refresh on done request", func() bool { return doneMetricsHits.Load() == 2 })

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

type partialRetryFixture struct {
	srv             *httptest.Server
	overviewHits    atomic.Int32
	openMetricsHits atomic.Int32
	openCardsHits   atomic.Int32
	openCardsFail   atomic.Bool
	openSlowOnce    atomic.Bool
	doneMetricsHits atomic.Int32
	doneCardsHits   atomic.Int32
	doneCardsFail   atomic.Bool
	failMetricsHits atomic.Int32
	failMetrics503  atomic.Bool
	failCards503    atomic.Bool
	failShow503     atomic.Bool
	failShowHits    atomic.Int32
}

func newPartialRetryFixture(t *testing.T, projID, openReq, doneReq, failReq string) *partialRetryFixture {
	f := &partialRetryFixture{}
	f.openCardsFail.Store(true)
	f.openSlowOnce.Store(true)
	f.doneCardsFail.Store(true)
	f.failMetrics503.Store(true)
	f.srv = localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r, projID, openReq, doneReq, failReq)
	}))
	return f
}

func (f *partialRetryFixture) serve(w http.ResponseWriter, r *http.Request, projID, openReq, doneReq, failReq string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/acp/v1/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		<-r.Context().Done()
	case "/v1/overview":
		f.serveOverview(w, projID, openReq, doneReq, failReq)
	case "/v1/stats/requests/" + openReq:
		f.openMetricsHits.Add(1)
		if f.openSlowOnce.CompareAndSwap(true, false) {
			time.Sleep(110 * time.Millisecond)
		}
		since := "2026-12-15T19:00:00Z"
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			ProjectID: projID, RequestID: openReq, Window: store.MetricsWindow{AsOf: "2026-12-15T20:00:00Z"},
			Flow: store.RequestFlow{State: "in_progress"},
			Live: store.LiveMetrics{Blocked: []store.LiveBlockedItem{{
				ProjectID: projID, RequestID: openReq, Participant: domain.Coordinator, Role: domain.Coordinator,
				BlockedSince: &since, Blocker: store.LiveBlocker{Kind: "timeout"},
			}}},
		})
	case "/v1/stats/requests/" + doneReq:
		f.doneMetricsHits.Add(1)
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{Flow: store.RequestFlow{State: "done"}})
	case "/v1/stats/requests/" + failReq:
		f.failMetricsHits.Add(1)
		if f.failMetrics503.Load() {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		tok := int64(4321)
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			Usage: store.UsageMetrics{
				ACPTurns:    1,
				TotalTokens: store.UsageCounter{Total: &tok, ReportedTurns: 1, TotalTurns: 1},
			},
		})
	case "/acp/v1/requests/" + openReq:
		_ = json.NewEncoder(w).Encode(domain.Request{ID: openReq, ProjectID: projID, Goal: "Открытый с хвостом канала", State: "in_progress"})
	case "/acp/v1/requests/" + doneReq:
		_ = json.NewEncoder(w).Encode(domain.Request{
			ID: doneReq, ProjectID: projID, Goal: "Завершённый с 503 карточек", State: "done",
			Result: &domain.RequestResult{Summary: "Итог done", Revision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
		})
	case "/acp/v1/requests/" + failReq, "/acp/v1/requests/" + failReq + "/cards":
		f.serveFailRequest(w, r, projID, failReq)
	case "/acp/v1/requests/" + openReq + "/cards":
		f.serveCards(w, &f.openCardsHits, &f.openCardsFail, openReq, "c1", "Восстановленная карточка", "development")
	case "/acp/v1/requests/" + doneReq + "/cards":
		f.serveCards(w, &f.doneCardsHits, &f.doneCardsFail, doneReq, "c2", "Готовая карточка", "done")
	case "/acp/v1/requests/" + openReq + "/channel":
		serveSixPageChannel(w, r)
	default:
		if strings.HasSuffix(r.URL.Path, "/channel") || strings.HasSuffix(r.URL.Path, "/cards") ||
			strings.HasSuffix(r.URL.Path, "/decisions") || strings.HasSuffix(r.URL.Path, "/reviews") {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
			return
		}
		http.NotFound(w, r)
	}
}

func (f *partialRetryFixture) serveFailRequest(w http.ResponseWriter, r *http.Request, projID, reqID string) {
	if strings.HasSuffix(r.URL.Path, "/cards") {
		if f.failCards503.Load() {
			http.Error(w, "cards unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		return
	}
	if f.failShow503.Load() {
		f.failShowHits.Add(1)
		http.Error(w, "show unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, ProjectID: projID, Goal: "Запрос с 503 метрик", State: "in_progress"})
}

func (f *partialRetryFixture) serveOverview(w http.ResponseWriter, projID, openReq, doneReq, failReq string) {
	tick := int64(f.overviewHits.Add(1))
	el := 10_000 + tick*1000
	since := "2026-12-15T19:00:00Z"
	asOf := time.Date(2026, 12, 15, 20, 0, int(tick%60), 0, time.UTC).Format(time.RFC3339Nano)
	_ = json.NewEncoder(w).Encode(store.OverviewReport{
		AsOf:     asOf,
		Projects: []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 2}},
		OpenRequests: []store.OverviewOpenRequest{
			{
				ID: openReq, ProjectID: projID, Goal: "Открытый с хвостом канала", State: "in_progress",
				CreatedAt: since, ElapsedMS: &el, ActiveBlockers: 1,
				Usage: store.OverviewUsage{ACPTurns: 1, ActiveMS: &el},
			},
			{
				ID: failReq, ProjectID: projID, Goal: "Запрос с 503 метрик", State: "in_progress",
				CreatedAt: "2026-12-15T18:50:00Z", ElapsedMS: &el,
				Usage: store.OverviewUsage{ACPTurns: 1, ActiveMS: &el},
			},
		},
		QueuedRequests: []store.OverviewOpenRequest{},
		DoneRequests: []store.OverviewDoneRequest{{
			ID: doneReq, ProjectID: projID, Goal: "Завершённый с 503 карточек", State: "done", HasSummary: true, CreatedAt: "2026-12-15T18:00:00Z",
		}},
		OpenQuestions: []store.OverviewQuestion{},
		Blockers: []store.OverviewBlocker{{
			ProjectID: projID, RequestID: openReq, Participant: domain.Coordinator, Role: domain.Coordinator,
			BlockSource: domain.RequestBlockSourceACP, BlockerKind: "timeout", BlockedSince: &since,
		}},
	})
}

func (f *partialRetryFixture) serveCards(w http.ResponseWriter, hits *atomic.Int32, fail *atomic.Bool, reqID, cardID, title, state string) {
	hits.Add(1)
	if fail.Load() {
		http.Error(w, "cards 503", http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items":      []domain.RequestCard{{ID: cardID, RequestID: reqID, Title: title, State: state}},
		"next_after": 0,
	})
}

func serveSixPageChannel(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	if after < 5 {
		next := after + 1
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items":      []domain.ChannelMessage{{ID: "m" + strconv.Itoa(next), Author: domain.Coordinator, Recipient: "owner", Text: "filler", CreatedAt: "2026-12-15T19:00:00Z"}},
			"next_after": next,
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items":      []domain.ChannelMessage{{ID: "m6", Author: "arteld", Recipient: "owner", Text: "ACP assignment coordinator blocked: page6-tail-notice.", CreatedAt: "2026-12-15T19:01:00Z"}},
		"next_after": 0,
	})
}

func hitsAndScreen(counter *atomic.Int32, want int32, screen *recordingScreen, substrs ...string) bool {
	return counter.Load() == want && screenContainsAll(screen, substrs...)
}

func screenContainsAll(screen *recordingScreen, substrs ...string) bool {
	frame := screen.LastFrame()
	for _, s := range substrs {
		if !strings.Contains(frame, s) {
			return false
		}
	}
	return true
}

func waitUntilCond(t *testing.T, label string, cond func() bool, diag func() string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %s", label, diag())
}

// TestRunnerPartialChildRetrySlowLoadChannelCatchupAndMetricsBackoff verifies:
//  1. Slow initial detail load (> 1 overview tick) does NOT queue a duplicate pending fetch.
//  2. Persistent 503 on /cards (for both open and done requests) retries /cards without
//     repeating full RequestMetrics history scans; once /cards recovers on done, detail caches cleanly.
//  3. ChannelTruncated (>5 pages) in ViewRequest advances the channel tail on subsequent ticks
//     without re-calling RequestMetrics, rendering the page-6 blocker notice on screen.
//  4. Persistent 503 on RequestMetrics uses bounded retries with backoff/pause instead of
//     re-scanning every overview tick, while manual 'r' immediately retries and recovers.
func TestRunnerPartialChildRetrySlowLoadChannelCatchupAndMetricsBackoff(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		openReq = "22222222-2222-4222-8222-222222222222"
		doneReq = "33333333-3333-4333-8333-333333333333"
		failReq = "44444444-4444-4444-8444-444444444444"
	)
	fx := newPartialRetryFixture(t, projID, openReq, doneReq, failReq)
	defer fx.srv.Close()

	client, err := NewClient(localtest.Daemon(t, fx.srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 110, h: 35}
	diag := func() string {
		return "ov=" + strconv.Itoa(int(fx.overviewHits.Load())) +
			" openM=" + strconv.Itoa(int(fx.openMetricsHits.Load())) +
			" openC=" + strconv.Itoa(int(fx.openCardsHits.Load())) +
			" doneM=" + strconv.Itoa(int(fx.doneMetricsHits.Load())) +
			" doneC=" + strconv.Itoa(int(fx.doneCardsHits.Load())) +
			" failM=" + strconv.Itoa(int(fx.failMetricsHits.Load())) +
			"\n" + screen.LastFrame()
	}

	keys := make(chan Key, 32)
	runDone := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		runDone <- Run(ctx, client, screen, keys, nil, RunConfig{
			RefreshInterval:   25 * time.Millisecond,
			MetricsRetryDelay: 80 * time.Millisecond,
		})
	}()

	// 1. Slow initial load + /cards 503 + 6-page channel tail on openReq.
	waitUntilCond(t, "initial overview", func() bool {
		return screenContainsAll(screen, "> [Блокировка] [Альфа]", "Открытый с хвостом канала", "Запрос с 503 метрик")
	}, diag)
	keys <- Key{Code: KeyTab}
	waitUntilCond(t, "active request selected", func() bool {
		return screenContainsAll(screen, "> [Альфа] Открытый с хвостом канала")
	}, diag)
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "page 6 channel notice rendered + cards retried", func() bool {
		return fx.openCardsHits.Load() >= 3 && strings.Contains(screen.LastFrame(), "page6-tail-notice")
	}, diag)
	if got := fx.openMetricsHits.Load(); got != 1 {
		t.Fatalf("slow initial load / cards 503 / channel catch-up re-called RequestMetrics: got %d want 1", got)
	}
	fx.openCardsFail.Store(false)
	waitUntilCond(t, "recovered open card rendered", func() bool {
		return strings.Contains(screen.LastFrame(), "Восстановленная карточка")
	}, diag)
	cardsAfterRecovery := fx.openCardsHits.Load()
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "3+ clean ticks after open recovery", func() bool { return fx.overviewHits.Load() >= baseOv+3 }, diag)
	if fx.openMetricsHits.Load() != 1 || fx.openCardsHits.Load() != cardsAfterRecovery {
		t.Fatalf("unexpected open polling after recovery: metrics=%d cards=%d (want 1, %d)",
			fx.openMetricsHits.Load(), fx.openCardsHits.Load(), cardsAfterRecovery)
	}

	// 2. Persistent /cards 503 on doneReq -> RequestMetrics stays 1, caches cleanly on recovery.
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyRune, Rune: 'c'}
	keys <- Key{Code: KeyRune, Rune: 'G'}
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "done /cards retried during 503", func() bool { return fx.doneCardsHits.Load() >= 3 }, diag)
	if got := fx.doneMetricsHits.Load(); got != 1 {
		t.Fatalf("done request repeated RequestMetrics during /cards 503: got %d want 1", got)
	}
	fx.doneCardsFail.Store(false)
	waitUntilCond(t, "done card rendered after recovery", func() bool {
		return strings.Contains(screen.LastFrame(), "Готовая карточка")
	}, diag)
	doneCardsAfterRecovery := fx.doneCardsHits.Load()
	baseOv = fx.overviewHits.Load()
	waitUntilCond(t, "3+ clean ticks after done recovery", func() bool { return fx.overviewHits.Load() >= baseOv+3 }, diag)
	if fx.doneMetricsHits.Load() != 1 || fx.doneCardsHits.Load() != doneCardsAfterRecovery {
		t.Fatalf("unexpected done polling after caching: metrics=%d cards=%d (want 1, %d)",
			fx.doneMetricsHits.Load(), fx.doneCardsHits.Load(), doneCardsAfterRecovery)
	}

	// 3. Persistent 503 on RequestMetrics -> bounded retries/pause, manual 'r' recovers immediately.
	fx.failCards503.Store(true)
	keys <- Key{Code: KeyEsc}
	keys <- Key{Code: KeyRune, Rune: 'g'}
	keys <- Key{Code: KeyTab}
	keys <- Key{Code: KeyDown}
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "failReq reached auto retry cap", func() bool {
		return hitsAndScreen(&fx.failMetricsHits, maxAutoMetricsRetries, screen, "ДЕТАЛИ ЗАПРОСА")
	}, diag)
	fx.failShow503.Store(true)
	waitUntilCond(t, "show failed during child-only retries", func() bool { return fx.failShowHits.Load() >= 2 }, diag)
	fx.failShow503.Store(false)
	baseOv = fx.overviewHits.Load()
	waitUntilCond(t, "5+ ticks after retry cap", func() bool { return fx.overviewHits.Load() >= baseOv+5 }, diag)
	if got := fx.failMetricsHits.Load(); got != maxAutoMetricsRetries {
		t.Fatalf("MetricsFailed auto-retries exceeded cap %d: got %d", maxAutoMetricsRetries, got)
	}
	fx.failMetrics503.Store(false)
	fx.failCards503.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r recovered failReq metrics", func() bool {
		return fx.failMetricsHits.Load() == maxAutoMetricsRetries+1 && strings.Contains(screen.LastFrame(), "Токены: 4.3k")
	}, diag)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

const (
	blockerMode1         = 0
	blockerModeUncertain = 1
	blockerModeCleared   = 2
	blockerMode2         = 3
)

type blockerLifecycleFixture struct {
	srv          *httptest.Server
	overviewHits atomic.Int32
	metricsHits  atomic.Int32
	mode         atomic.Int32
}

func newBlockerLifecycleFixture(t *testing.T, projID, reqID string) *blockerLifecycleFixture {
	f := &blockerLifecycleFixture{}
	f.mode.Store(blockerMode1)
	f.srv = localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r, projID, reqID)
	}))
	return f
}

func (f *blockerLifecycleFixture) serve(w http.ResponseWriter, r *http.Request, projID, reqID string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/acp/v1/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		<-r.Context().Done()
	case "/v1/overview":
		f.serveOverview(w, projID, reqID)
	case "/v1/stats/requests/" + reqID:
		f.metricsHits.Add(1)
		since := "2026-12-15T19:00:00Z"
		_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
			Live: store.LiveMetrics{Blocked: []store.LiveBlockedItem{{
				RequestID: reqID, Participant: domain.Coordinator, Role: domain.Coordinator,
				BlockedSince: &since, Blocker: store.LiveBlocker{Kind: "timeout"},
			}}},
		})
	case "/acp/v1/requests/" + reqID + "/channel":
		msgs := []domain.ChannelMessage{{
			ID: "m1", Author: "arteld", Recipient: "owner",
			Text: "ACP assignment coordinator blocked: old-blocker-notice.", CreatedAt: "2026-12-15T19:00:01Z",
		}}
		if f.mode.Load() == blockerMode2 {
			msgs = append(msgs, domain.ChannelMessage{
				ID: "m2", Author: "arteld", Recipient: "owner",
				Text: "ACP assignment coordinator blocked: new-blocker-notice-T2.", CreatedAt: "2026-12-15T19:30:01Z",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": msgs, "next_after": 0})
	case "/acp/v1/requests/" + reqID + "/reviews":
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
	default:
		http.NotFound(w, r)
	}
}

func (f *blockerLifecycleFixture) serveOverview(w http.ResponseWriter, projID, reqID string) {
	tick := int64(f.overviewHits.Add(1))
	el := 15_000 + tick*1000
	asOf := time.Date(2026, 12, 15, 20, 0, int(tick%60), 0, time.UTC).Format(time.RFC3339Nano)
	rep := store.OverviewReport{
		AsOf:     asOf,
		Projects: []store.OverviewProject{{ID: projID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 1}},
		OpenRequests: []store.OverviewOpenRequest{{
			ID: reqID, ProjectID: projID, Goal: "Проверка блокировки", State: "in_progress",
			CreatedAt: "2026-12-15T19:00:00Z", ElapsedMS: &el,
		}},
		QueuedRequests: []store.OverviewOpenRequest{},
		DoneRequests:   []store.OverviewDoneRequest{},
		OpenQuestions:  []store.OverviewQuestion{},
		Blockers:       []store.OverviewBlocker{},
	}
	switch f.mode.Load() {
	case blockerMode1:
		since := "2026-12-15T19:00:00Z"
		rep.OpenRequests[0].ActiveBlockers = 1
		rep.Blockers = []store.OverviewBlocker{{
			ProjectID: projID, RequestID: reqID, RequestGoal: "Проверка блокировки",
			Participant: domain.Coordinator, Role: domain.Coordinator,
			BlockSource: domain.RequestBlockSourceACP, BlockerKind: "timeout",
			BlockedSince: &since, ElapsedMS: &el,
		}}
	case blockerModeUncertain:
		rep.AttentionTruncated = true
	case blockerMode2:
		since := "2026-12-15T19:30:00Z"
		rep.OpenRequests[0].ActiveBlockers = 1
		rep.Blockers = []store.OverviewBlocker{{
			ProjectID: projID, RequestID: reqID, RequestGoal: "Проверка блокировки",
			Participant: domain.Coordinator, Role: domain.Coordinator,
			BlockSource: domain.RequestBlockSourceACP, BlockerKind: "stalled",
			BlockedSince: &since, ElapsedMS: &el,
		}}
	}
	_ = json.NewEncoder(w).Encode(rep)
}

func verifyBlockerLateReplyReconciliation(t *testing.T, endpoint, projID, reqID string) {
	t.Helper()
	st := NewState(endpoint)
	blockerItem := AttentionItem{
		Key: "attn:blocker:" + reqID + ":coordinator", Kind: AttentionBlocker,
		ProjectID: projID, RequestID: reqID, Participant: domain.Coordinator, Role: "Координатор",
		BlockSource: domain.RequestBlockSourceACP, BlockerKind: "timeout", Since: "2026-12-15T19:00:00Z",
	}
	st.ApplySnapshot(OverviewSnapshot{Attention: []AttentionItem{blockerItem}}, nil)
	st.Views = append(st.Views, ViewFrame{Kind: ViewAttention, Attention: &AttentionDetail{Item: blockerItem, Loaded: true}})

	// Complete overview clears blocker; late in-flight reply with Resolved=false must stay Resolved=true.
	st.ApplySnapshot(OverviewSnapshot{Projects: []ProjectOverview{{ID: projID}}}, nil)
	st.ApplyAttentionDetail(AttentionDetail{Item: blockerItem, Loaded: true, Resolved: false, ChannelNotice: "late-notice"})
	if !st.CurrentView().Attention.Resolved || st.CurrentView().Attention.Stale {
		t.Fatalf("late reply overwrote confirmed blocker resolution: %+v", st.CurrentView().Attention)
	}
	if rendered := strings.Join(RenderPlainLines(st, 100, 30, time.Now()), "\n"); !strings.Contains(rendered, "Блокировка снята") || strings.Contains(rendered, "Активная блокировка") {
		t.Fatalf("expected resolved screen after late reply:\n%s", rendered)
	}

	// Uncertain snapshot (incomplete attention) + late reply with Resolved=true -> must stay Stale=true, Resolved=false.
	st.ApplySnapshot(OverviewSnapshot{Attention: nil, AttentionUncertain: true}, nil)
	st.ApplyAttentionDetail(AttentionDetail{Item: blockerItem, Loaded: true, Resolved: true})
	if st.CurrentView().Attention.Resolved || !st.CurrentView().Attention.Stale {
		t.Fatalf("uncertain project snapshot falsely marked blocker resolved: %+v", st.CurrentView().Attention)
	}
	if rendered := strings.Join(RenderPlainLines(st, 100, 30, time.Now()), "\n"); !strings.Contains(rendered, "Прежние данные") || strings.Contains(rendered, "Блокировка снята") {
		t.Fatalf("expected stale screen under incomplete attention:\n%s", rendered)
	}
}

// TestRunnerBlockerResolutionUncertaintyLateReplyAndNewBlocker verifies:
//  1. When a blocker disappears from a complete overview, ViewAttention transitions to
//     "Блокировка снята" and stays resolved across ticks (never flipped back by FetchAttentionDetailAuto).
//  2. A late in-flight ApplyAttentionDetail reply with Resolved=false cannot overwrite
//     confirmed resolution against a cleared complete overview.
//  3. Under an incomplete/uncertain overview (AttentionUncertain=true),
//     ViewAttention shows "Прежние данные" (Stale=true, Resolved=false), never false "Блокировка снята".
//  4. When a NEW real blocker for the SAME participant appears later, ViewAttention immediately
//     shows "Активная блокировка" with the new blocker's reason and new channel notice.
func TestRunnerBlockerResolutionUncertaintyLateReplyAndNewBlocker(t *testing.T) {
	const (
		projID = "11111111-1111-4111-8111-111111111111"
		reqID  = "22222222-2222-4222-8222-222222222222"
	)
	fx := newBlockerLifecycleFixture(t, projID, reqID)
	defer fx.srv.Close()

	client, err := NewClient(localtest.Daemon(t, fx.srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 110, h: 35}
	diag := func() string {
		return "ov=" + strconv.Itoa(int(fx.overviewHits.Load())) +
			" metrics=" + strconv.Itoa(int(fx.metricsHits.Load())) + "\n" + screen.LastFrame()
	}

	keys := make(chan Key, 32)
	runDone := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		runDone <- Run(ctx, client, screen, keys, nil, RunConfig{RefreshInterval: 25 * time.Millisecond})
	}()

	waitUntilCond(t, "initial overview", func() bool {
		return screenContainsAll(screen, "> [Блокировка] [Альфа]", "Проверка блокировки")
	}, diag)
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "active blocker 1 rendered", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Активная блокировка") && strings.Contains(f, "old-blocker-notice")
	}, diag)

	// Incomplete/uncertain overview -> shows "Прежние данные", never false "Блокировка снята".
	fx.mode.Store(blockerModeUncertain)
	waitUntilCond(t, "uncertain blocker shows stale warning", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Прежние данные") && !strings.Contains(f, "Блокировка снята")
	}, diag)
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "3+ uncertain ticks keep stale warning", func() bool { return fx.overviewHits.Load() >= baseOv+3 }, diag)
	if f := screen.LastFrame(); !strings.Contains(f, "Прежние данные") || strings.Contains(f, "Блокировка снята") {
		t.Fatalf("uncertain overview falsely resolved blocker:\n%s", f)
	}

	// Complete overview clears blocker -> stays "Блокировка снята" across 4+ ticks without RequestMetrics calls.
	fx.mode.Store(blockerModeCleared)
	waitUntilCond(t, "cleared blocker shows resolved", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Блокировка снята") && !strings.Contains(f, "Активная блокировка")
	}, diag)
	baseOv = fx.overviewHits.Load()
	waitUntilCond(t, "4+ ticks keep blocker resolved", func() bool { return fx.overviewHits.Load() >= baseOv+4 }, diag)
	if f := screen.LastFrame(); !strings.Contains(f, "Блокировка снята") || strings.Contains(f, "Активная блокировка") {
		t.Fatalf("cleared blocker flipped back to active:\n%s", f)
	}
	if got := fx.metricsHits.Load(); got != 1 {
		t.Fatalf("cleared blocker auto-refresh re-called RequestMetrics: got %d want 1", got)
	}

	// NEW real blocker for the SAME participant -> immediately shows active with new reason & channel notice.
	fx.mode.Store(blockerMode2)
	waitUntilCond(t, "new blocker for same participant rendered", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Активная блокировка") &&
			!strings.Contains(f, "Блокировка снята") &&
			strings.Contains(f, "агент завис без прогресса") &&
			strings.Contains(f, "new-blocker-notice-T2")
	}, diag)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	verifyBlockerLateReplyReconciliation(t, fx.srv.URL, projID, reqID)
}
