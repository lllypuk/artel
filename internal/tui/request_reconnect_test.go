package tui

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const questionSnapshotTime = "2026-12-20T12:00:00Z"

// Open details without a running turn or queue may have no periodic stats
// reads. After recovery under Help they must revalidate their owner question
// when revealed again, even if the request fingerprint has not changed.
func TestViewRequestReconnectFromHelp(t *testing.T) {
	for _, stacked := range []bool{false, true} {
		name := "single request"
		if stacked {
			name = "A to B to A"
		}
		t.Run(name, func(t *testing.T) { checkRequestReconnectFromHelp(t, stacked) })
	}
}

func checkRequestReconnectFromHelp(t *testing.T, stacked bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(serveReconnectQuestion))
	defer srv.Close()
	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	st := NewState(srv.URL)
	snap := OverviewSnapshot{FetchedAt: time.Now()}
	r := runner{ctx: t.Context(), state: st, client: client, screen: &recordingScreen{w: 100, h: 30},
		detailCh: make(chan detailResult, 1), detailFingerprints: map[string]string{},
		requestLiveAfter: map[string]time.Time{},
	}
	for _, id := range []string{testLiveReqID, testDoneReqID} {
		snap.ActiveRequests = append(snap.ActiveRequests, RequestRow{RequestID: id, ProjectID: testProjID, State: "in_progress", OpenQuestions: 1})
		snap.Attention = append(snap.Attention, AttentionItem{
			Key: "attn:question:" + id, Kind: AttentionQuestion, RequestID: id, ProjectID: testProjID,
			DecisionID: id, Author: "коорд", QuestionPreview: "Требуется выбор " + ShortID(id),
		})
		st.Views = append(st.Views, ViewFrame{Kind: ViewRequest, Request: &RequestDetail{
			RequestID: id, Loaded: true, Request: &domain.Request{ID: id, ProjectID: testProjID, State: "in_progress"},
			Metrics: reconnectQuestionMetrics(id),
		}})
		if !stacked {
			break
		}
	}
	st.ApplySnapshot(snap, nil)
	for _, frame := range st.Views[1:] {
		id := frame.Request.RequestID
		frame.Request.metricsOverview = requestOperationalKey(snap, id)
		r.detailFingerprints["req:"+id] = requestMaterialFingerprint(snap, id)
		r.requestLiveAfter["req:"+id] = time.Now().Add(time.Hour)
	}

	current := st.CurrentView().Request
	r.refreshOpenRequestDetail(current, true)
	var late detailResult
	select {
	case late = <-r.detailCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected a pending read before disconnection")
	}
	reconnectKey(t, &r, Key{Code: KeyRune, Rune: '?'})
	if err := r.handleOverviewResult(overviewResult{err: errors.New("connection dropped")}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleOverviewResult(overviewResult{snap: snap}); err != nil {
		t.Fatal(err)
	}
	if err := r.handleDetailResult(late); err != nil {
		t.Fatal(err)
	}
	if r.detailInFlight || st.CurrentView().Kind != ViewHelp || current.metricsOverview != "" {
		t.Fatal("hidden request was refreshed or accepted a pre-disconnection response")
	}

	reconnectKey(t, &r, Key{Code: KeyEsc})
	applyCompletionRead(t, &r)
	checkRecoveredQuestion(t, &r, current.RequestID)
	if stacked {
		reconnectKey(t, &r, Key{Code: KeyEsc})
		applyCompletionRead(t, &r)
		checkRecoveredQuestion(t, &r, testLiveReqID)
	}
}

func reconnectKey(t *testing.T, r *runner, k Key) {
	t.Helper()
	if _, err := r.handleKeyEvent(k); err != nil {
		t.Fatal(err)
	}
}

func checkRecoveredQuestion(t *testing.T, r *runner, id string) {
	t.Helper()
	d := r.state.CurrentView().Request
	frame := strings.Join(RenderPlainLines(r.state, 100, 34, time.Now()), "\n")
	if d.RequestID != id || d.metricsOverview == "" || !strings.Contains(frame, "Требуется выбор "+ShortID(id)) ||
		strings.Contains(frame, "Состояние уточняется") {
		t.Fatalf("question did not recover for %s:\n%s", id, frame)
	}
}

func reconnectQuestionMetrics(id string) *store.RequestMetricsReport {
	return &store.RequestMetricsReport{
		RequestID: id, ProjectID: testProjID, Window: store.MetricsWindow{AsOf: questionSnapshotTime},
		Flow: store.RequestFlow{State: "in_progress"}, Live: store.LiveMetrics{
			WaitingForOwner: []store.LiveOwnerWaitItem{{ProjectID: testProjID, RequestID: id, DecisionID: id}},
		},
	}
}

func serveReconnectQuestion(w http.ResponseWriter, r *http.Request) {
	enc := json.NewEncoder(w)
	if id, ok := strings.CutPrefix(r.URL.Path, "/v1/stats/requests/"); ok {
		_ = enc.Encode(reconnectQuestionMetrics(id))
		return
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/acp/v1/requests/"); ok && !strings.Contains(id, "/") {
		_ = enc.Encode(domain.Request{ID: id, ProjectID: testProjID, State: "in_progress"})
		return
	}
	_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
}

func TestViewRequestActivityReceiptTimeAcrossOverviewPages(t *testing.T) {
	page2At := make(chan time.Time, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := testLiveReqID
		more := r.URL.Query().Get("open_after") == ""
		if !more {
			page2At <- time.Now()
			id = testDoneReqID
		}
		rep := store.OverviewReport{
			AsOf:     questionSnapshotTime,
			Projects: []store.OverviewProject{{ID: testProjID, Name: "Проект", HasRequests: true}},
			OpenRequests: []store.OverviewOpenRequest{{
				ID: id, ProjectID: testProjID, State: "in_progress",
				Running: &store.OverviewRunning{LastActivity: &store.OverviewActivity{
					Kind: "read", Status: "completed", AgeMS: 2000, ObservedAt: questionSnapshotTime,
				}},
			}},
			OpenQuestions: []store.OverviewQuestion{}, QueuedRequests: []store.OverviewOpenRequest{},
			Blockers: []store.OverviewBlocker{}, DoneRequests: []store.OverviewDoneRequest{},
			OpenTruncated: more, ActiveTruncated: more,
		}
		if more {
			rep.OpenNextAfter = "2:50"
		}
		_ = json.NewEncoder(w).Encode(rep)
	}))
	defer srv.Close()
	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	snap, err := client.FetchOverview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case page2 := <-page2At:
		first, second := snap.activityFetchedAt[testLiveReqID], snap.activityFetchedAt[testDoneReqID]
		if first.IsZero() || first.After(page2) || second.Before(page2) || second.After(snap.FetchedAt) {
			t.Fatalf("activity timestamps do not follow page receipt order: first %v second %v, page 2 started at %v", first, second, page2)
		}
	default:
		t.Fatal("second overview page was not fetched")
	}
}
