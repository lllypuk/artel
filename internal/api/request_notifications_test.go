package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"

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
		"client": "agterm", "session_id": sessID, "auto_resume": true,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "pi", "session_id": sessID,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "session_id": sessID,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": "active",
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": sessID[:8],
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", "not-a-uuid", map[string]any{
		"client": "agterm", "session_id": sessID,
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

	// Explicit agterm binding (accepts canonical uppercase UUID and stores normalized lowercase) + GET.
	sessID := uuid.NewV4().String()
	bind := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": strings.ToUpper(sessID),
	}, 200))
	if bind.SessionID != sessID || bind.Client != domain.NotificationClientAgterm {
		t.Fatalf("expected normalized agterm binding: %+v", bind)
	}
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
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 3, "reason": "ok"}, 200)
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/close", uuid.NewV4().String(), map[string]string{"revision": rev, "verification": "verified", "summary": "completed notification test request"}, 200)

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
		"client": "agterm", "session_id": lateSess,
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
		"client": "agterm", "session_id": sessA,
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
		"client": "agterm", "session_id": sessA,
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

func validateAttemptBodyContract(t *testing.T, router routers.Router, notifID, attemptID, body string) error {
	t.Helper()
	path := "/acp/v1/notifications/" + notifID + "/attempts/" + attemptID
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
	r.URL.Scheme = "https"
	r.URL.Host = "127.0.0.1:7331"
	r.Host = r.URL.Host
	r.Header.Set("Idempotency-Key", uuid.NewV4().String())
	r.Header.Set("Content-Type", "application/json")
	route, params, err := router.FindRoute(r)
	if err != nil {
		t.Fatal(err)
	}
	return openapi3filter.ValidateRequest(t.Context(), &openapi3filter.RequestValidationInput{
		Request: r, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	})
}

func setupNotificationAttemptHTTPTarget(t *testing.T, f workAPI, marker string) (bind domain.NotificationBinding, notif domain.RequestNotification) {
	t.Helper()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Attempt contract " + marker,
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	bind = workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": uuid.NewV4().String(),
	}, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Q", "scope": "S", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200)
	page := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+bind.ID, "", nil, 200))
	return bind, page.Notifications[0]
}

func TestRecordNotificationAttemptContractAndValidation(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("e", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	router, err := legacy.NewRouter(contract(t))
	if err != nil {
		t.Fatal(err)
	}
	bind, n := setupNotificationAttemptHTTPTarget(t, f, "main")
	claimed := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": n.Version, "binding_id": bind.ID, "session_id": bind.SessionID,
	}, 200))
	path := "/acp/v1/notifications/" + n.ID + "/attempts/" + claimed.Attempt.ID

	invalidBodies := []string{
		`{}`,
		`{"outcome":"invalid"}`,
		`{"outcome":"retryable_failure"}`,
		`{"outcome":"retryable_failure","failure_reason":""}`,
		`{"outcome":"retryable_failure","failure_reason":null}`,
		`{"outcome":"retryable_failure","failure_reason":"bogus"}`,
		`{"outcome":"retryable_failure","failure_reason":"session_busy","unknown_reason":"timeout"}`,
		`{"outcome":"retryable_failure","failure_reason":"session_busy","unknown_reason":""}`,
		`{"outcome":"unknown","failure_reason":"session_busy"}`,
		`{"outcome":"unknown","failure_reason":""}`,
		`{"outcome":"unknown","unknown_reason":""}`,
		`{"outcome":"unknown","unknown_reason":null}`,
		`{"outcome":"unknown","unknown_reason":"daemon_restart"}`,
		`{"outcome":"queued","failure_reason":"session_busy"}`,
		`{"outcome":"queued","failure_reason":""}`,
		`{"outcome":"queued","unknown_reason":"timeout"}`,
		`{"outcome":"queued","unknown_reason":""}`,
		`{"outcome":"confirmed","failure_reason":"temporary_error"}`,
		`{"outcome":"confirmed","unknown_reason":"interrupted"}`,
	}
	for _, raw := range invalidBodies {
		if err := validateAttemptBodyContract(t, router, n.ID, claimed.Attempt.ID, raw); err == nil {
			t.Fatalf("expected OpenAPI schema rejection for %s", raw)
		}
		callOwnerRaw(t, f.handler, f.owner, "POST", path, raw, uuid.NewV4().String(), 400)
	}

	assertValidAttemptBodiesContractAndHTTP(t, f, router, bind, claimed)
	assertClaimConflictSchemaContract(t, router)
}

func assertValidAttemptBodiesContractAndHTTP(t *testing.T, f workAPI, router routers.Router, bind domain.NotificationBinding, first domain.NotificationClaimResult) {
	t.Helper()
	validPayloads := []struct {
		body            string
		wantNextPending bool
	}{
		{body: `{"outcome":"retryable_failure","failure_reason":"session_busy"}`, wantNextPending: true},
		{body: `{"outcome":"queued"}`},
	}
	cur := first
	for i, tc := range validPayloads {
		if err := validateAttemptBodyContract(t, router, cur.Notification.ID, cur.Attempt.ID, tc.body); err != nil {
			t.Fatalf("expected OpenAPI acceptance for %s: %v", tc.body, err)
		}
		res := workDecode[domain.NotificationClaimResult](t, callOwnerRaw(t, f.handler, f.owner, "POST",
			"/acp/v1/notifications/"+cur.Notification.ID+"/attempts/"+cur.Attempt.ID, tc.body, uuid.NewV4().String(), 200))
		if tc.wantNextPending && i+1 < len(validPayloads) {
			cur = workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+res.Notification.ID+"/claim", uuid.NewV4().String(), map[string]any{
				"expected_version": res.Notification.Version, "binding_id": bind.ID, "session_id": bind.SessionID,
			}, 200))
		}
	}

	for _, body := range []string{
		`{"outcome":"unknown"}`,
		`{"outcome":"unknown","unknown_reason":"timeout"}`,
		`{"outcome":"confirmed"}`,
	} {
		bItem, nItem := setupNotificationAttemptHTTPTarget(t, f, "valid")
		cItem := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+nItem.ID+"/claim", uuid.NewV4().String(), map[string]any{
			"expected_version": nItem.Version, "binding_id": bItem.ID, "session_id": bItem.SessionID,
		}, 200))
		if err := validateAttemptBodyContract(t, router, nItem.ID, cItem.Attempt.ID, body); err != nil {
			t.Fatalf("expected OpenAPI acceptance for %s: %v", body, err)
		}
		callOwnerRaw(t, f.handler, f.owner, "POST", "/acp/v1/notifications/"+nItem.ID+"/attempts/"+cItem.Attempt.ID, body, uuid.NewV4().String(), 200)
	}
}

func TestNotificationArchivedUnbindAndSessionSerializationHTTP(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("f", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	// Archive project -> PUT forbidden (409), non-owner DELETE -> 401, owner DELETE -> 200 + replay + stale claim 409.
	reqArch := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Archived unbind",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqArch.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+reqArch.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	sessArch := uuid.NewV4().String()
	bArch := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+reqArch.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": sessArch,
	}, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+reqArch.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Q", "scope": "S", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200)
	nArch := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+bArch.ID, "", nil, 200)).Notifications[0]

	callOwnerRaw(t, f.handler, f.owner, "PATCH", "/v1/projects/"+f.project, `{"archived":true,"expected_version":1}`, uuid.NewV4().String(), 200)
	callOwnerRaw(t, f.handler, coord, "DELETE", "/acp/v1/requests/"+reqArch.ID+"/notification-binding?expected_version=1", "", uuid.NewV4().String(), 401)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+reqArch.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": uuid.NewV4().String(), "expected_version": 1,
	}, 409)
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+reqArch.ID+"/notification-binding?expected_version=99", "", uuid.NewV4().String(), 409)

	delKey := uuid.NewV4().String()
	del1 := callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+reqArch.ID+"/notification-binding?expected_version=1", "", delKey, 200)
	del2 := callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/requests/"+reqArch.ID+"/notification-binding?expected_version=1", "", delKey, 200)
	if !bytes.Equal(del1, del2) {
		t.Fatalf("archived DELETE replay mismatch: %s vs %s", del1, del2)
	}
	f.call(f.owner, "POST", "/acp/v1/notifications/"+nArch.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nArch.Version, "binding_id": bArch.ID, "session_id": sessArch,
	}, 409)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+reqArch.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": uuid.NewV4().String(),
	}, 409)

	assertHTTPSessionSerializationAcrossRequests(t, f)
}

func assertHTTPSessionSerializationAcrossRequests(t *testing.T, f workAPI) {
	t.Helper()
	sessShared := uuid.NewV4().String()
	sessOther := uuid.NewV4().String()

	b1, n1, req1, dec1, coord1 := spawnPendingHTTPNotification(t, f, sessShared, "SECRET_SESSION_BLOCK")
	b2, n2, _, _, _ := spawnPendingHTTPNotification(t, f, sessShared, "SECOND_SESSION")
	b3, n3, _, _, _ := spawnPendingHTTPNotification(t, f, sessOther, "OTHER_SESSION")

	// Live delivering claim on n1 blocks n2 with blocking_notification_id=n1.ID and no leakage or mutation.
	c1 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n1.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": n1.Version, "binding_id": b1.ID, "session_id": sessShared,
	}, 200))
	assertHTTPClaimSessionBlocked(t, f, n2, b2.ID, sessShared, n1.ID, []string{"SECRET_SESSION_BLOCK", req1.ID, sessShared})
	assertHTTPClaimNonReservationRejections(t, f, n1, n2, b1.ID, b2.ID, sessShared, coord1)

	// Other session proceeds independently; finishing n1 unblocks n2.
	c3 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n3.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": n3.Version, "binding_id": b3.ID, "session_id": sessOther,
	}, 200))
	f.call(f.owner, "POST", "/acp/v1/notifications/"+n3.ID+"/attempts/"+c3.Attempt.ID, uuid.NewV4().String(), map[string]any{"outcome": "queued"}, 200)
	f.call(f.owner, "POST", "/acp/v1/notifications/"+n1.ID+"/attempts/"+c1.Attempt.ID, uuid.NewV4().String(), map[string]any{"outcome": "queued"}, 200)

	c2 := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+n2.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": n2.Version, "binding_id": b2.ID, "session_id": sessShared,
	}, 200))
	f.call(f.owner, "POST", "/acp/v1/notifications/"+n2.ID+"/attempts/"+c2.Attempt.ID, uuid.NewV4().String(), map[string]any{"outcome": "queued"}, 200)

	assertHTTPDaemonRestartReservation(t, f, uuid.NewV4().String(), sessOther)
	_ = dec1
}

func spawnPendingHTTPNotification(t *testing.T, f workAPI, sessID, secretMarker string) (domain.NotificationBinding, domain.RequestNotification, domain.Request, domain.RequestDecision, app.RequestCredential) {
	t.Helper()
	p, _, _ := gitEventProject(t, f.store)
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": p, "goal": "Serialize " + secretMarker,
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	b := workDecode[domain.NotificationBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": sessID,
	}, 200))
	dec := workDecode[domain.RequestDecision](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": secretMarker + "_QUESTION", "scope": secretMarker + "_SCOPE", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200))
	page := workDecode[store.NotificationPage](t, f.call(f.owner, "GET", "/acp/v1/notifications?binding_id="+b.ID, "", nil, 200))
	return b, page.Notifications[0], req, dec, coord
}

func assertHTTPClaimSessionBlocked(t *testing.T, f workAPI, nTarget domain.RequestNotification, bindingID, sessID, wantBlockingID string, forbidden []string) {
	t.Helper()
	body := f.call(f.owner, "POST", "/acp/v1/notifications/"+nTarget.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nTarget.Version, "binding_id": bindingID, "session_id": sessID,
	}, 409)
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["code"] != "conflict" || raw["blocking_notification_id"] != wantBlockingID {
		t.Fatalf("unexpected blocked claim 409 payload: %s", body)
	}
	if _, hasVer := raw["current_version"]; hasVer {
		t.Fatalf("session-blocked 409 must omit current_version: %s", body)
	}
	msg, _ := raw["message"].(string)
	if strings.TrimSpace(msg) == "" {
		t.Fatalf("missing message in blocked claim 409: %s", body)
	}
	for _, needle := range forbidden {
		if strings.Contains(msg, needle) {
			t.Fatalf("blocked claim message leaked %q: %s", needle, body)
		}
	}
	det := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+nTarget.ID, "", nil, 200))
	if det.Notification.State != domain.NotificationStatePending || det.Notification.Version != nTarget.Version ||
		det.Notification.AttemptCount != 0 || len(det.Attempts) != 0 {
		t.Fatalf("blocked session claim mutated target: %+v", det)
	}
}

func assertHTTPClaimNonReservationRejections(t *testing.T, f workAPI, nDelivering, nPending domain.RequestNotification, bDelivering, bPending, sessID string, nonOwner app.RequestCredential) {
	t.Helper()
	claimBody := `{"expected_version":1,"binding_id":"` + bPending + `","session_id":"` + sessID + `"}`
	for _, cred := range []app.RequestCredential{{}, nonOwner} {
		unauth := callOwnerRaw(t, f.handler, cred, "POST", "/acp/v1/notifications/"+nPending.ID+"/claim", claimBody, uuid.NewV4().String(), 401)
		if strings.Contains(string(unauth), "blocking_notification_id") {
			t.Fatalf("unauthorized 401 leaked blocking_notification_id: %s", unauth)
		}
	}
	// Wrong expected_version on pending nPending -> version conflict with current_version and no blocking_notification_id.
	verErr := f.call(f.owner, "POST", "/acp/v1/notifications/"+nPending.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": 99, "binding_id": bPending, "session_id": sessID,
	}, 409)
	assertNoBlockingIDField(t, verErr, true)
	// Mismatched session_id and claiming already-delivering nDelivering -> generic 409 without blocking_notification_id.
	sessMismatch := f.call(f.owner, "POST", "/acp/v1/notifications/"+nPending.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nPending.Version, "binding_id": bPending, "session_id": uuid.NewV4().String(),
	}, 409)
	assertNoBlockingIDField(t, sessMismatch, false)
	selfClaim := f.call(f.owner, "POST", "/acp/v1/notifications/"+nDelivering.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nDelivering.Version + 1, "binding_id": bDelivering, "session_id": sessID,
	}, 409)
	assertNoBlockingIDField(t, selfClaim, false)
}

func assertNoBlockingIDField(t *testing.T, body []byte, wantCurrentVersion bool) {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if _, has := raw["blocking_notification_id"]; has {
		t.Fatalf("unexpected blocking_notification_id on non-reservation 409: %s", body)
	}
	if _, hasVer := raw["current_version"]; wantCurrentVersion && !hasVer {
		t.Fatalf("expected current_version on version conflict: %s", body)
	}
}

func assertHTTPDaemonRestartReservation(t *testing.T, f workAPI, sessShared, sessOther string) {
	t.Helper()
	bA, nA, reqA, decA, _ := spawnPendingHTTPNotification(t, f, sessShared, "HTTP_RESTART_SECRET")
	bB, nB, _, _, _ := spawnPendingHTTPNotification(t, f, sessShared, "HTTP_RESTART_WAIT")
	bC, nC, _, _, _ := spawnPendingHTTPNotification(t, f, sessOther, "HTTP_RESTART_OTHER")

	f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nA.Version, "binding_id": bA.ID, "session_id": sessShared,
	}, 200)

	// Simulate daemon restart while A was delivering without recording attempt.
	f.reopen()
	if err := f.store.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	detA := workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+nA.ID, "", nil, 200))
	if detA.Notification.State != domain.NotificationStateUnknown || detA.Notification.UnknownReason != domain.NotificationUnknownDaemonRestart {
		t.Fatalf("expected unknown/daemon_restart after restart: %+v", detA)
	}

	assertHTTPClaimSessionBlocked(t, f, nB, bB.ID, sessShared, nA.ID, []string{"HTTP_RESTART_SECRET", reqA.ID, sessShared})

	cC := workDecode[domain.NotificationClaimResult](t, f.call(f.owner, "POST", "/acp/v1/notifications/"+nC.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nC.Version, "binding_id": bC.ID, "session_id": sessOther,
	}, 200))
	f.call(f.owner, "POST", "/acp/v1/notifications/"+nC.ID+"/attempts/"+cC.Attempt.ID, uuid.NewV4().String(), map[string]any{"outcome": "queued"}, 200)

	// Answering decision A leaves A unresolved and still holding sessShared until explicit resolve.
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqA.ID+"/decisions/"+decA.ID+"/answer", uuid.NewV4().String(), map[string]string{"choice": "A"}, 200)
	assertHTTPClaimSessionBlocked(t, f, nB, bB.ID, sessShared, nA.ID, []string{"HTTP_RESTART_SECRET", reqA.ID, sessShared})

	detA = workDecode[domain.RequestNotificationDetail](t, f.call(f.owner, "GET", "/acp/v1/notifications/"+nA.ID, "", nil, 200))
	f.call(f.owner, "POST", "/acp/v1/notifications/"+nA.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "dismissed", "expected_version": detA.Notification.Version,
	}, 200)
	f.call(f.owner, "POST", "/acp/v1/notifications/"+nB.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": nB.Version, "binding_id": bB.ID, "session_id": sessShared,
	}, 200)
}

func validateResponseContract(t *testing.T, router routers.Router, path string, status int, body string) error {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(`{}`))
	r.URL.Scheme = "https"
	r.URL.Host = "127.0.0.1:7331"
	r.Host = r.URL.Host
	r.Header.Set("Idempotency-Key", uuid.NewV4().String())
	r.Header.Set("Content-Type", "application/json")
	route, params, err := router.FindRoute(r)
	if err != nil {
		t.Fatal(err)
	}
	in := &openapi3filter.RequestValidationInput{
		Request: r, PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}
	hdr := http.Header{"Content-Type": []string{"application/json"}}
	out := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: in,
		Status:                 status,
		Header:                 hdr,
		Options:                &openapi3filter.Options{IncludeResponseStatus: true},
	}
	out.SetBodyBytes([]byte(body))
	return openapi3filter.ValidateResponse(t.Context(), out)
}

func assertClaimConflictSchemaContract(t *testing.T, router routers.Router) {
	t.Helper()
	notifID := uuid.NewV4().String()
	blockID := uuid.NewV4().String()
	claimPath := "/acp/v1/notifications/" + notifID + "/claim"
	validBodies := []string{
		`{"code":"conflict","message":"blocked","blocking_notification_id":"` + blockID + `"}`,
		`{"code":"conflict","message":"version conflict","current_version":2}`,
		`{"code":"conflict","message":"notification is not pending"}`,
	}
	for _, body := range validBodies {
		if err := validateResponseContract(t, router, claimPath, http.StatusConflict, body); err != nil {
			t.Fatalf("expected OpenAPI acceptance for %s: %v", body, err)
		}
	}
	invalidBodies := []string{
		`{"code":"conflict","message":"both","current_version":2,"blocking_notification_id":"` + blockID + `"}`,
		`{"code":"invalid_request","message":"bad code","blocking_notification_id":"` + blockID + `"}`,
		`{"code":"conflict","message":"empty id","blocking_notification_id":""}`,
		`{"code":"conflict","message":"wrong type","blocking_notification_id":123}`,
	}
	for _, body := range invalidBodies {
		if err := validateResponseContract(t, router, claimPath, http.StatusConflict, body); err == nil {
			t.Fatalf("expected OpenAPI rejection for %s", body)
		}
	}
	otherPath := "/acp/v1/notifications/" + notifID + "/resolve"
	if err := validateResponseContract(t, router, otherPath, http.StatusConflict, `{"code":"conflict","message":"leak","blocking_notification_id":"`+blockID+`"}`); err == nil {
		t.Fatal("expected non-claim Error schema to reject blocking_notification_id")
	}
}
