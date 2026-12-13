package api

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestRequestNotificationsHTTPAuthAndValidation(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("a", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	obsToken := strings.Repeat("b", 64)
	if _, err := f.store.MutateObserver(t.Context(), store.ObserverOwnerMutation{
		ObserverID: uuid.NewV4().String(), Key: uuid.NewV4().String(), Action: "provision", Label: "Obs", Verifier: local.TokenVerifier(obsToken),
	}); err != nil {
		t.Fatal(err)
	}
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Auth validation",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "C"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, 200))

	// Owner-only auth across all 9 routes (non-owner credentials and owner+participant all receive 401).
	routes := []struct{ method, path string }{
		{"PUT", "/acp/v1/requests/" + req.ID + "/notification-binding"},
		{"GET", "/acp/v1/requests/" + req.ID + "/notification-binding"},
		{"DELETE", "/acp/v1/requests/" + req.ID + "/notification-binding"},
		{"GET", "/acp/v1/notifications"},
		{"GET", "/acp/v1/notifications/" + uuid.NewV4().String()},
		{"POST", "/acp/v1/notifications/" + uuid.NewV4().String() + "/claim"},
		{"POST", "/acp/v1/notifications/" + uuid.NewV4().String() + "/attempts/" + uuid.NewV4().String()},
		{"POST", "/acp/v1/notifications/" + uuid.NewV4().String() + "/confirm"},
		{"POST", "/acp/v1/notifications/" + uuid.NewV4().String() + "/resolve"},
	}
	badCreds := []app.RequestCredential{
		{},
		{Token: "wrong"},
		{Token: obsToken},
		coord,
		dev,
		{Token: f.owner.Token, Participant: "coordinator"},
	}
	for _, rt := range routes {
		for _, cred := range badCreds {
			callOwnerRaw(t, f.handler, cred, rt.method, rt.path, "", uuid.NewV4().String(), 401)
		}
	}

	// Reject unsupported auto_resume field, invalid client/session, query validation, and non-empty DELETE body.
	sessID := uuid.NewV4().String()
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": sessID, "auto_resume": true,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "pi", "session_id": sessID,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", "not-a-uuid", map[string]any{
		"client": "codex", "session_id": sessID,
	}, 400)
	f.call(f.owner, "GET", "/acp/v1/notifications?state=invalid", "", nil, 400)
	f.call(f.owner, "GET", "/acp/v1/notifications?active_only=maybe", "", nil, 400)
	f.call(f.owner, "GET", "/acp/v1/notifications?after=0;x=1", "", nil, 400)
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+req.ID+"/notification-binding", `{}`, uuid.NewV4().String(), 400)
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+req.ID+"/notification-binding?expected_version=0", "", uuid.NewV4().String(), 400)
}

func TestRequestNotificationsHTTPEndToEndAndContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("c", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	// Verify manual Pi /v1/observers remains isolated.
	obsID := uuid.NewV4().String()
	if _, err := f.store.MutateObserver(t.Context(), store.ObserverOwnerMutation{
		ObserverID: obsID, Key: uuid.NewV4().String(), Action: "provision", Label: "Manual Pi", Verifier: local.TokenVerifier(strings.Repeat("d", 64)),
	}); err != nil {
		t.Fatal(err)
	}
	obsBefore := workDecode[struct {
		Observers []any `json:"observers"`
	}](t, f.call(f.owner, "GET", "/v1/observers", "", nil, 200))

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Notification E2E",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200))

	// Binding does not exist yet -> 404; future cursor -> 409 reset_required.
	f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/notification-binding", "", nil, 404)
	f.call(f.owner, "GET", "/acp/v1/notifications?after=999", "", nil, 409)

	// Explicit Codex binding + GET.
	sessID := uuid.NewV4().String()
	bind := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": sessID,
	}, 200))
	gotBind := workDecode[domain.NotificationBinding](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/notification-binding", "", nil, 200))
	if gotBind.ID != bind.ID || gotBind.DeliveryMode != domain.NotificationModeNotifyOnly {
		t.Fatalf("unexpected binding read: %+v", gotBind)
	}

	// Coordinator asks a decision -> notification materialized -> list/detail -> claim -> retryable failure -> resolve(unknown) -> resolve(pending) -> queued -> confirm.
	dec := workDecode[domain.RequestDecision](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "CONFIDENTIAL_QUESTION", "scope": "CONFIDENTIAL_SCOPE", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200))
	page := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?request_id="+req.ID+"&active_only=true&after=0&limit=10", "", nil, 200))
	if len(page.Notifications) != 1 || page.Notifications[0].DecisionID != dec.ID {
		t.Fatalf("unexpected notification page: %+v", page)
	}
	n := page.Notifications[0]

	c1 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": n.Version, "binding_id": bind.ID, "session_id": sessID, "receiver_id": "receiver-1",
	}, 200))
	ret := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/attempts/"+c1.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "retryable_failure", "failure_reason": "session_busy",
	}, 200))

	c2 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": ret.Notification.Version, "binding_id": bind.ID, "session_id": sessID,
	}, 200))
	// Vanished receiver recovery while delivering -> resolve(unknown), stale attempt returns 409, then resolve(pending).
	unk := workDecode[domain.RequestNotification](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "unknown", "expected_version": c2.Notification.Version,
	}, 200))
	f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/attempts/"+c2.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "queued",
	}, 409)
	reqAgain := workDecode[domain.RequestNotification](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "pending", "expected_version": unk.Version,
	}, 200))

	c3 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": reqAgain.Version, "binding_id": bind.ID, "session_id": sessID,
	}, 200))
	queued := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/attempts/"+c3.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "queued",
	}, 200))
	confirmed := workDecode[domain.RequestNotification](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/confirm", uuid.NewV4().String(), map[string]any{
		"expected_version": queued.Notification.Version,
	}, 200))
	detail := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+n.ID, "", nil, 200))
	if detail.Notification.State != domain.NotificationStateConfirmed || len(detail.Attempts) != 3 ||
		detail.Attempts[1].Resolution != domain.NotificationResolvePending || detail.Attempts[1].ResolvedAt == nil {
		t.Fatalf("unexpected notification detail: %+v", detail)
	}

	// Owner answers decision, card completes, request closes -> request_completed materialized, stats endpoints expose decision_delivery & pass OpenAPI!
	f.call(f.owner, "POST", "/acp/v1/requests/"+req.ID+"/decisions/"+dec.ID+"/answer", uuid.NewV4().String(), map[string]string{"choice": "A"}, 200)
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "Deliver"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, 200))
	f.call(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	rev := commitWorktreeFile(t, started.Workspace.Path, "done.txt", "ok\n", "finish")
	f.call(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": rev}, 200)
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "done", "expected_version": 3, "reason": "ok"}, 200)
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/close", uuid.NewV4().String(), map[string]string{"revision": rev, "verification": "verified"}, 200)

	completedPage := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?request_id="+req.ID+"&kind=request_completed", "", nil, 200))
	if len(completedPage.Notifications) != 1 || completedPage.Notifications[0].Revision != rev {
		t.Fatalf("expected request_completed notification: %+v", completedPage.Notifications)
	}

	// Validate ProjectMetricsReport and RequestMetricsReport decision_delivery against OpenAPI.
	projStats := workDecode[store.ProjectMetricsReport](t, f.call(f.owner, "GET", "/v1/stats/projects/"+f.project, "", nil, 200))
	reqStats := workDecode[store.RequestMetricsReport](t, f.call(f.owner, "GET", "/v1/stats/requests/"+req.ID, "", nil, 200))
	if projStats.DecisionDelivery.ConfirmedDecisions != 1 || reqStats.DecisionDelivery.ConfirmedDecisions != 1 ||
		reqStats.DecisionDelivery.TimeToConfirmation.KnownCount != 1 || reqStats.DecisionDelivery.ConfirmationToAnswer.KnownCount != 1 {
		t.Fatalf("unexpected stats decision_delivery: proj=%+v req=%+v", projStats.DecisionDelivery, reqStats.DecisionDelivery)
	}

	_ = confirmed
	assertClosedLateBindAndObserverIsolation(t, f, req.ID, rev, obsBefore.Observers)
	assertHTTPCrossRebindResolvePending(t, f)
}

func assertClosedLateBindAndObserverIsolation(t *testing.T, f workAPI, reqID, rev string, obsBefore []any) {
	t.Helper()
	// DELETE binding with empty body + expected_version, then late-bind closed request -> request_completed materialized.
	delBody := callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+reqID+"/notification-binding?expected_version=1", "", uuid.NewV4().String(), 200)
	revoked := workDecode[domain.NotificationBinding](t, delBody)
	if revoked.Status != domain.NotificationBindingRevoked || revoked.Version != 2 {
		t.Fatalf("unexpected revoked binding: %+v", revoked)
	}
	lateSess := uuid.NewV4().String()
	lateBind := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+reqID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": lateSess,
	}, 200))
	latePage := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+lateBind.ID, "", nil, 200))
	if len(latePage.Notifications) != 1 || latePage.Notifications[0].Kind != domain.NotificationKindRequestCompleted || latePage.Notifications[0].Revision != rev {
		t.Fatalf("expected request_completed on closed late-bind: %+v", latePage.Notifications)
	}
	obsAfter := workDecode[struct {
		Observers []any `json:"observers"`
	}](t, f.call(f.owner, "GET", "/v1/observers", "", nil, 200))
	if !reflect.DeepEqual(obsBefore, obsAfter.Observers) {
		t.Fatalf("manual Pi observers mutated by ACP notification operations:\nbefore=%+v\nafter=%+v", obsBefore, obsAfter.Observers)
	}
}

func assertHTTPCrossRebindResolvePending(t *testing.T, f workAPI) {
	t.Helper()
	p2, _, _ := gitEventProject(t, f.store)
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": p2, "goal": "Cross-rebind recovery HTTP",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)

	sessA := uuid.NewV4().String()
	bA := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": sessA,
	}, 200))
	dec := workDecode[domain.RequestDecision](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Q", "scope": "S", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200))
	pageA := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+bA.ID, "", nil, 200))
	nA := pageA.Notifications[0]
	cA := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nA.Version, "binding_id": bA.ID, "session_id": sessA,
	}, 200))
	unkA := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/attempts/"+cA.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "unknown", "unknown_reason": "timeout",
	}, 200))

	// Revoke + rebind same sessA: old unknown blocks auto-duplicate; resolve(pending) creates replacement_notification_id.
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+req.ID+"/notification-binding?expected_version=1", "", uuid.NewV4().String(), 200)
	f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "pending", "expected_version": unkA.Notification.Version,
	}, 409)
	bNewA := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": sessA,
	}, 200))
	if emptyPage := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+bNewA.ID+"&active_only=true", "", nil, 200)); len(emptyPage.Notifications) != 0 {
		t.Fatalf("unknown decision duplicated on PUT same session: %+v", emptyPage.Notifications)
	}
	res := workDecode[domain.RequestNotification](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "pending", "expected_version": unkA.Notification.Version,
	}, 200))
	if res.ReplacementNotificationID == "" || res.State != domain.NotificationStateSuperseded || res.BindingID != bA.ID {
		t.Fatalf("unexpected resolve replacement payload: %+v", res)
	}
	repDet := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+res.ReplacementNotificationID, "", nil, 200))
	if repDet.Notification.BindingID != bNewA.ID || repDet.Notification.SessionID != sessA || repDet.Notification.DecisionID != dec.ID || repDet.Notification.State != domain.NotificationStatePending {
		t.Fatalf("unexpected replacement notification detail: %+v", repDet)
	}
	oldDet := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+nA.ID, "", nil, 200))
	if len(oldDet.Attempts) != 1 || oldDet.Attempts[0].Resolution != domain.NotificationResolvePending || oldDet.Attempts[0].ResolvedAt == nil {
		t.Fatalf("expected attempt resolution on old unknown notification: %+v", oldDet)
	}
	assertHTTPNotificationAttemptPagination(t, f, req.ID)
}

func assertHTTPNotificationAttemptPagination(t *testing.T, f workAPI, reqID string) {
	t.Helper()
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/credentials/coordinator", "", nil, 200))
	sess := uuid.NewV4().String()
	b := workDecode[domain.NotificationBinding](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqID+"/notification-binding", "", nil, 200))
	if b.Status == domain.NotificationBindingActive {
		sess = b.SessionID
	}
	dec := workDecode[domain.RequestDecision](t, f.call(coord, "POST", "/acp/v1/requests/"+reqID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Attempt paging?", "scope": "API", "options": []string{"yes", "no"}, "recommendation": "yes",
	}, 200))
	page := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?request_id="+reqID+"&active_only=true&state=pending", "", nil, 200))
	var n domain.RequestNotification
	for _, cand := range page.Notifications {
		if cand.DecisionID == dec.ID {
			n = cand
			break
		}
	}
	if n.ID == "" {
		t.Fatalf("missing pending notification for %s", dec.ID)
	}
	for i := range 3 {
		c := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/claim", uuid.NewV4().String(), map[string]any{
			"expected_version": n.Version, "binding_id": b.ID, "session_id": sess,
		}, 200))
		outcome := map[string]any{"outcome": "retryable_failure", "failure_reason": "session_busy"}
		if i == 2 {
			outcome = map[string]any{"outcome": "queued"}
		}
		res := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/attempts/"+c.Attempt.ID, uuid.NewV4().String(), outcome, 200))
		n = res.Notification
	}

	dZero := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+n.ID+"?attempts_limit=0", "", nil, 200))
	if len(dZero.Attempts) != 0 || dZero.NextAttemptsAfter != 0 || !dZero.HasMoreAttempts {
		t.Fatalf("unexpected attempts_limit=0 HTTP detail: %+v", dZero)
	}
	dPage1 := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+n.ID+"?attempts_limit=2", "", nil, 200))
	if len(dPage1.Attempts) != 2 || dPage1.NextAttemptsAfter != 2 || !dPage1.HasMoreAttempts {
		t.Fatalf("unexpected attempts_limit=2 HTTP detail: %+v", dPage1)
	}
	dPage2 := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+n.ID+"?attempts_after=2&attempts_limit=2", "", nil, 200))
	if len(dPage2.Attempts) != 1 || dPage2.Attempts[0].AttemptNumber != 3 || dPage2.NextAttemptsAfter != 3 || dPage2.HasMoreAttempts {
		t.Fatalf("unexpected attempts_after=2 HTTP detail: %+v", dPage2)
	}
	for _, badQuery := range []string{
		"attempts_limit=-1",
		"attempts_limit=501",
		"attempts_limit=01",
		"attempts_after=-1",
		"unknown=1",
	} {
		f.call(f.owner, "GET", "/acp/v1/notifications/"+n.ID+"?"+badQuery, "", nil, 400)
	}
}

func callOwnerRaw(t *testing.T, handler http.Handler, cred app.RequestCredential, method, path, body, key string, status int) []byte {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		if cred.Token != "" {
			r.Header.Set("Authorization", "Bearer "+cred.Token)
		}
		if cred.Participant != "" {
			r.Header.Set("X-Artel-Participant", cred.Participant)
		}
		handler.ServeHTTP(w, r)
	})
	return request(t, h, method, path, body, key, status)
}
