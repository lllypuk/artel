package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func seedRequestEventsFixture(t *testing.T, f *workAPI, goal string) (reqID string, coord, dev app.RequestCredential, card domain.RequestCard, rev string) {
	t.Helper()
	r := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": goal,
	}, 200))
	path := "/acp/v1/requests/" + r.ID
	coord = workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Implement"}, 200))
	dev = workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+card.ID, "", nil, 200))
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	rev = commitWorktreeFile(t, started.Workspace.Path, "file-"+r.ID[:8]+".txt", "ok\n", "work "+r.ID[:8])
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": rev}, 200)
	f.call(coord, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 3, "reason": "accepted"}, 200)
	return r.ID, coord, dev, card, rev
}

func TestRequestEventsHTTPAuthValidationAndContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	reqID, coord, dev, _, rev := seedRequestEventsFixture(t, &f, "Auth and contract")
	f.call(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{"revision": rev, "verification": "ok", "summary": "closed"}, 200)
	inst, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	// Owner-only enforcement across /acp/v1/events and /acp/v1/stream.
	for _, path := range []string{"/acp/v1/events", "/acp/v1/stream"} {
		for _, cred := range []app.RequestCredential{{}, {Token: "wrong"}, coord, dev, {Token: f.owner.Token, Participant: "coordinator"}} {
			f.call(cred, "GET", path, "", nil, 401)
		}
	}

	// Query and header validation -> 400.
	badQueries := []string{
		"/acp/v1/events?request_id=bad",
		"/acp/v1/events?project_id=bad",
		"/acp/v1/events?instance_id=bad",
		"/acp/v1/events?after=-1",
		"/acp/v1/events?after=+1",
		"/acp/v1/events?limit=0",
		"/acp/v1/events?limit=501",
		"/acp/v1/events?limit=1&limit=2",
		"/acp/v1/events?unknown=1",
		"/acp/v1/events?after=0;x=1",
		"/acp/v1/stream?limit=10",
		"/acp/v1/stream?after=abc",
	}
	for _, p := range badQueries {
		f.call(f.owner, "GET", p, "", nil, 400)
	}
	reqBadLastID := httptest.NewRequestWithContext(t.Context(), "GET", "/acp/v1/stream", nil)
	reqBadLastID.Host = "127.0.0.1:7331"
	reqBadLastID.Header.Set("Authorization", "Bearer "+f.owner.Token)
	reqBadLastID.Header.Set("Last-Event-ID", "nope")
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, reqBadLastID)
	if w.Code != 400 {
		t.Fatalf("bad Last-Event-ID got %d want 400: %s", w.Code, w.Body.String())
	}
	checkContract(t, reqBadLastID, w)

	// Instance mismatch and future cursor -> 409 reset_required before streaming.
	for _, p := range []string{
		"/acp/v1/events?instance_id=" + uuid.NewV4().String(),
		"/acp/v1/events?instance_id=" + inst + "&after=99",
		"/acp/v1/stream?instance_id=" + uuid.NewV4().String(),
		"/acp/v1/stream?instance_id=" + inst + "&after=99",
	} {
		body := f.call(f.owner, "GET", p, "", nil, 409)
		if !strings.Contains(string(body), `"code":"reset_required"`) {
			t.Fatalf("%s expected reset_required, got %s", p, body)
		}
	}

	// Valid replay page passes OpenAPI oneOf validation.
	page := workDecode[store.RequestEventPage](t, f.call(f.owner, "GET", "/acp/v1/events?request_id="+reqID+"&after=0&limit=10", "", nil, 200))
	if page.InstanceID != inst || len(page.Events) != 2 || page.Events[0].Kind != domain.RequestEventCardDone || page.Events[1].Kind != domain.RequestEventRequestCompleted {
		t.Fatalf("unexpected replay page: %+v", page)
	}

	// Valid 200 SSE stream request passes OpenAPI request validation and returns required stream headers.
	streamCtx, cancelStream := context.WithCancel(t.Context())
	defer cancelStream()
	reqStreamOK := httptest.NewRequestWithContext(streamCtx, "GET", "/acp/v1/stream?instance_id="+inst+"&after=0", nil)
	reqStreamOK.Host = "127.0.0.1:7331"
	reqStreamOK.Header.Set("Authorization", "Bearer "+f.owner.Token)
	reqStreamOK.Header.Set("Last-Event-ID", "0")
	rec := &flushCancelRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancelStream}
	f.handler.ServeHTTP(rec, reqStreamOK)
	if rec.Code != 200 || rec.Header().Get("X-Artel-Instance-ID") != inst || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream 200 failed: code=%d headers=%v", rec.Code, rec.Header())
	}
	checkRequestContract(t, reqStreamOK)
}

func checkRequestContract(t *testing.T, r *http.Request) {
	t.Helper()
	r = r.Clone(r.Context())
	r.URL.Scheme = "https"
	r.URL.Host = "127.0.0.1:7331"
	r.Host = r.URL.Host
	route, params, err := contractRouter(t).FindRoute(r)
	if err != nil {
		t.Fatal(err)
	}
	input := &openapi3filter.RequestValidationInput{
		Request: r, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}
	if err = openapi3filter.ValidateRequest(t.Context(), input); err != nil {
		t.Fatalf("request contract: %v", err)
	}
}

type flushCancelRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (r *flushCancelRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if r.cancel != nil {
		r.cancel()
	}
}

func TestRequestEventsReplayAndStreamGaplessHandoff(t *testing.T) {
	s, _ := fixture(t)
	ownerToken := "test-owner"
	serverCtx, serverCancel := context.WithCancel(t.Context())
	defer serverCancel()
	routes := New(serverCtx, s)
	var srvHandler http.Handler
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srvHandler.ServeHTTP(w, r)
	}))
	srv.Start()
	defer srv.Close()
	srvHandler = protectWorkFixture(t, s, ownerToken, strings.TrimPrefix(srv.URL, "http://"), routes)

	f := workAPI{t: t, store: s, handler: protectWorkFixture(t, s, ownerToken, "127.0.0.1:7331", routes), owner: app.RequestCredential{Token: ownerToken}}
	f.project, _, _ = gitEventProject(t, s)

	r1, coord1, _, _, rev1 := seedRequestEventsFixture(t, &f, "First stream")
	r2, coord2, _, _, rev2 := seedRequestEventsFixture(t, &f, "Second stream")

	// 1) Replay initial r1 page (review_flow_v1 emits card_done atomically on close, so 0 events before decisions/close).
	page1 := workDecode[store.RequestEventPage](t, f.call(f.owner, "GET", "/acp/v1/events?request_id="+r1+"&after=0", "", nil, 200))
	if len(page1.Events) != 0 || page1.NextAfter != 0 {
		t.Fatalf("unexpected page1: %+v", page1)
	}

	// 2) Commit r2 decision and r1 decision BETWEEN replay and SSE subscribe.
	dec2 := workDecode[domain.RequestDecision](t, f.call(coord2, "POST", "/acp/v1/requests/"+r2+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "R2 secret?", "scope": "s", "options": []string{"a", "b"}, "recommendation": "a",
	}, 200))
	dec1 := workDecode[domain.RequestDecision](t, f.call(coord1, "POST", "/acp/v1/requests/"+r1+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "R1 secret question?", "scope": "s", "options": []string{"x", "y"}, "recommendation": "x",
	}, 200))

	client := &http.Client{Timeout: 10 * time.Second}
	openSSE := func(rawURL, lastID string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), "GET", srv.URL+rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+ownerToken)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		// #nosec G704 -- Test-owned httptest server.
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.Header.Get("X-Artel-Instance-ID") != page1.InstanceID {
			_ = resp.Body.Close()
			t.Fatalf("unexpected stream response status=%d inst=%q", resp.StatusCode, resp.Header.Get("X-Artel-Instance-ID"))
		}
		return resp
	}

	resp := openSSE("/acp/v1/stream?instance_id="+page1.InstanceID+"&request_id="+r1+"&after="+strconv.FormatInt(page1.NextAfter, 10), "")
	scanner := bufio.NewScanner(resp.Body)
	ev := readOneSSEEvent(t, scanner)
	if ev.Kind != domain.RequestEventDecisionRequested || ev.DecisionID != dec1.ID || ev.RequestID != r1 {
		t.Fatalf("expected decision_requested for r1, got %+v", ev)
	}
	_ = resp.Body.Close()

	// 3) Answer and close while disconnected, then reconnect with Last-Event-ID and verify replay + late start.
	f.call(f.owner, "POST", "/acp/v1/requests/"+r1+"/decisions/"+dec1.ID+"/answer", uuid.NewV4().String(), map[string]string{"choice": "y"}, 200)
	f.call(f.owner, "POST", "/acp/v1/requests/"+r2+"/decisions/"+dec2.ID+"/answer", uuid.NewV4().String(), map[string]string{"choice": "a"}, 200)
	f.call(coord2, "POST", "/acp/v1/requests/"+r2+"/close", uuid.NewV4().String(), map[string]any{"revision": rev2, "verification": "r2 ok", "summary": "r2 summary"}, 200)
	f.call(coord1, "POST", "/acp/v1/requests/"+r1+"/close", uuid.NewV4().String(), map[string]any{"revision": rev1, "verification": "r1 ok", "summary": "r1 summary"}, 200)

	finalPage := workDecode[store.RequestEventPage](t, f.call(f.owner, "GET", "/acp/v1/events?request_id="+r1+"&after=0", "", nil, 200))
	if len(finalPage.Events) != 4 {
		t.Fatalf("expected 4 OpenAPI-validated events for closed r1, got %+v", finalPage)
	}

	resp2 := openSSE("/acp/v1/stream?instance_id="+page1.InstanceID+"&request_id="+r1, strconv.FormatInt(ev.Seq, 10))
	defer func() { _ = resp2.Body.Close() }()
	scanner2 := bufio.NewScanner(resp2.Body)
	evAnswered := readOneSSEEvent(t, scanner2)
	evCardDone := readOneSSEEvent(t, scanner2)
	evCompleted := readOneSSEEvent(t, scanner2)
	if evAnswered.Kind != domain.RequestEventDecisionAnswered || evCardDone.Kind != domain.RequestEventCardDone || evCompleted.Kind != domain.RequestEventRequestCompleted {
		t.Fatalf("unexpected reconnect events: %+v, %+v, %+v", evAnswered, evCardDone, evCompleted)
	}

	// Late start from after=0 on already-closed r1 replays all 4 r1 events in order.
	lateResp := openSSE("/acp/v1/stream?request_id="+r1+"&after=0", "")
	defer func() { _ = lateResp.Body.Close() }()
	lateScanner := bufio.NewScanner(lateResp.Body)
	for _, want := range []string{domain.RequestEventDecisionRequested, domain.RequestEventDecisionAnswered, domain.RequestEventCardDone, domain.RequestEventRequestCompleted} {
		got := readOneSSEEvent(t, lateScanner)
		if got.Kind != want || got.RequestID != r1 {
			t.Fatalf("late stream got %+v want kind=%s", got, want)
		}
	}

	// Server cancellation closes active SSE stream cleanly.
	serverCancel()
	for lateScanner.Scan() {
	}
	if err := lateScanner.Err(); err != nil {
		t.Fatalf("expected clean EOF on shutdown, got %v", err)
	}
}

type slowWriter struct {
	header   http.Header
	deadline time.Time
	writes   int
}

func (w *slowWriter) Header() http.Header                { return w.header }
func (*slowWriter) WriteHeader(int)                      {}
func (w *slowWriter) SetWriteDeadline(d time.Time) error { w.deadline = d; return nil }
func (w *slowWriter) FlushError() error                  { return nil }
func (w *slowWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return len(p), nil
	}
	time.Sleep(time.Until(w.deadline))
	return 0, context.DeadlineExceeded
}

func TestRequestStreamSlowConsumerDoesNotHoldTransaction(t *testing.T) {
	s, h := fixture(t)
	ownerToken := "test-owner"
	handler := protectWorkFixture(t, s, ownerToken, "127.0.0.1:7331", h)
	f := workAPI{t: t, store: s, handler: handler, owner: app.RequestCredential{Token: ownerToken}}
	f.project, _, _ = gitEventProject(t, s)
	rSlow, coordSlow, _, _, revSlow := seedRequestEventsFixture(t, &f, "Slow consumer")
	f.call(coordSlow, "POST", "/acp/v1/requests/"+rSlow+"/close", uuid.NewV4().String(), map[string]any{"revision": revSlow, "verification": "ok", "summary": "slow closed"}, 200)

	w := &slowWriter{header: http.Header{}}
	req := httptest.NewRequestWithContext(t.Context(), "GET", "/acp/v1/stream?after=0", nil)
	req.Host = "127.0.0.1:7331"
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	done := make(chan struct{})
	go func() { handler.ServeHTTP(w, req); close(done) }()

	// Independent store mutations must succeed without waiting for the stalled socket.
	rConc, coordConc, _, _, revConc := seedRequestEventsFixture(t, &f, "Concurrent request")
	f.call(coordConc, "POST", "/acp/v1/requests/"+rConc+"/close", uuid.NewV4().String(), map[string]any{"revision": revConc, "verification": "ok", "summary": "concurrent closed"}, 200)
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("slow request stream was not disconnected")
	}
	if w.writes != 2 {
		t.Fatalf("writes=%d want 2", w.writes)
	}
}

func readOneSSEEvent(t *testing.T, scanner *bufio.Scanner) domain.RequestEvent {
	t.Helper()
	var idStr, eventKind, dataStr string
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if dataStr != "" {
				var ev domain.RequestEvent
				if err := json.Unmarshal([]byte(dataStr), &ev); err != nil {
					t.Fatalf("decode SSE event: %v (%s)", err, dataStr)
				}
				if idStr != strconv.FormatInt(ev.Seq, 10) || eventKind != ev.Kind {
					t.Fatalf("SSE frame mismatch id=%q event=%q body=%+v", idStr, eventKind, ev)
				}
				if err := ev.Validate(); err != nil {
					t.Fatalf("invalid SSE event: %v", err)
				}
				return ev
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "id: "):
			idStr = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			eventKind = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			dataStr = strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatalf("SSE stream ended before event: %v", scanner.Err())
	return domain.RequestEvent{}
}

func TestRequestEventDeliveriesHTTPAuthValidationAndContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	reqID, coord, dev, _, rev := seedRequestEventsFixture(t, &f, "Delivery HTTP contract")
	f.call(coord, "POST", "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{"revision": rev, "verification": "ok", "summary": "closed"}, 200)
	inst, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	evPage := workDecode[store.RequestEventPage](t, f.call(f.owner, "GET", "/acp/v1/events?request_id="+reqID+"&after=0", "", nil, 200))
	if len(evPage.Events) < 2 {
		t.Fatalf("expected events, got %+v", evPage)
	}
	targetEv := evPage.Events[1]

	// Owner-only auth enforcement.
	for _, cred := range []app.RequestCredential{{}, {Token: "wrong"}, coord, dev, {Token: f.owner.Token, Participant: "coordinator"}} {
		f.call(cred, "GET", "/acp/v1/events/deliveries?consumer=leadmes", "", nil, 401)
		f.call(cred, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{"consumer": "leadmes"}, 401)
	}

	// Query and payload validation -> 400.
	for _, p := range []string{
		"/acp/v1/events/deliveries",
		"/acp/v1/events/deliveries?consumer=BAD_NAME",
		"/acp/v1/events/deliveries?consumer=leadmes&state=bogus",
		"/acp/v1/events/deliveries?consumer=leadmes&kind=unknown_kind",
		"/acp/v1/events/deliveries?consumer=leadmes&kind=work_blocked,work_blocked",
		"/acp/v1/events/deliveries?consumer=leadmes&unknown=1",
	} {
		f.call(f.owner, "GET", p, "", nil, 400)
	}
	f.call(f.owner, "POST", "/acp/v1/events/not-a-uuid/confirm-delivery", uuid.NewV4().String(), map[string]any{"consumer": "leadmes"}, 400)
	f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{"consumer": "BAD"}, 400)
	f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{"consumer": "leadmes", "delivery_ref": "message 42"}, 400)
	f.call(f.owner, "POST", "/acp/v1/events/"+uuid.NewV4().String()+"/confirm-delivery", uuid.NewV4().String(), map[string]any{"consumer": "leadmes"}, 404)

	// Instance mismatch -> 409 reset_required.
	bodyReset := f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{
		"consumer":    "leadmes",
		"instance_id": uuid.NewV4().String(),
	}, 409)
	if !strings.Contains(string(bodyReset), `"code":"reset_required"`) {
		t.Fatalf("expected reset_required, got %s", bodyReset)
	}

	// List unconfirmed -> OpenAPI validated.
	delPage := workDecode[store.RequestEventDeliveryPage](t, f.call(f.owner, "GET", "/acp/v1/events/deliveries?consumer=leadmes&kind=request_completed&state=unconfirmed&after=0", "", nil, 200))
	if delPage.InstanceID != inst || len(delPage.Deliveries) != 1 || delPage.Deliveries[0].EventID != targetEv.EventID || delPage.Deliveries[0].DeliveryState != domain.EventDeliveryStateUnconfirmed {
		t.Fatalf("unexpected delivery page: %+v", delPage)
	}

	// Confirm delivery -> OpenAPI validated; same-key receipt replay returns already_confirmed=false;
	// fresh-key duplicate returns already_confirmed=true; ref mismatch returns 409 conflict.
	firstKey := uuid.NewV4().String()
	conf := workDecode[domain.EventDeliveryConfirmation](t, f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", firstKey, map[string]any{
		"consumer":     "leadmes",
		"instance_id":  inst,
		"delivery_ref": "tg:42",
	}, 200))
	if conf.AlreadyConfirmed || conf.Delivery.DeliveryState != domain.EventDeliveryStateConfirmed || conf.Delivery.DeliveryRef != "tg:42" {
		t.Fatalf("unexpected confirmation: %+v", conf)
	}
	confReplay := workDecode[domain.EventDeliveryConfirmation](t, f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", firstKey, map[string]any{
		"consumer":     "leadmes",
		"instance_id":  inst,
		"delivery_ref": "tg:42",
	}, 200))
	if confReplay.AlreadyConfirmed || *confReplay.Delivery.ConfirmedAt != *conf.Delivery.ConfirmedAt {
		t.Fatalf("same-key receipt replay must preserve already_confirmed=false and timestamp: %+v", confReplay)
	}
	confDup := workDecode[domain.EventDeliveryConfirmation](t, f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{
		"consumer":     "leadmes",
		"instance_id":  inst,
		"delivery_ref": "tg:42",
	}, 200))
	if !confDup.AlreadyConfirmed {
		t.Fatalf("expected already_confirmed=true on fresh-key duplicate, got %+v", confDup)
	}
	f.call(f.owner, "POST", "/acp/v1/events/"+targetEv.EventID+"/confirm-delivery", uuid.NewV4().String(), map[string]any{
		"consumer":     "leadmes",
		"instance_id":  inst,
		"delivery_ref": "tg:99",
	}, 409)

	// Confirmed list now returns the event; unconfirmed list returns 0.
	unconfAfter := workDecode[store.RequestEventDeliveryPage](t, f.call(f.owner, "GET", "/acp/v1/events/deliveries?consumer=leadmes&kind=request_completed&state=unconfirmed&after=0", "", nil, 200))
	if len(unconfAfter.Deliveries) != 0 {
		t.Fatalf("expected 0 unconfirmed deliveries, got %+v", unconfAfter)
	}
	confAfter := workDecode[store.RequestEventDeliveryPage](t, f.call(f.owner, "GET", "/acp/v1/events/deliveries?consumer=leadmes&kind=request_completed&state=confirmed&after=0", "", nil, 200))
	if len(confAfter.Deliveries) != 1 || confAfter.Deliveries[0].EventID != targetEv.EventID {
		t.Fatalf("expected 1 confirmed delivery, got %+v", confAfter)
	}
}
