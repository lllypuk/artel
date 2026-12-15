package api

import (
	"fmt"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestRequestCallbacksAPILifecycleAndAuthBoundaries(t *testing.T) {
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
		"project_id": f.project, "goal": "Callback API lifecycle",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "C"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, 200))

	// Owner-only auth across all 10 routes.
	routes := []struct{ method, path string }{
		{"PUT", "/acp/v1/requests/" + req.ID + "/callback-binding"},
		{"GET", "/acp/v1/requests/" + req.ID + "/callback-binding"},
		{"DELETE", "/acp/v1/requests/" + req.ID + "/callback-binding"},
		{"GET", "/acp/v1/callbacks"},
		{"GET", "/acp/v1/callbacks/" + uuid.NewV4().String()},
		{"POST", "/acp/v1/callbacks/" + uuid.NewV4().String() + "/claim"},
		{"POST", "/acp/v1/callbacks/" + uuid.NewV4().String() + "/attempts/" + uuid.NewV4().String()},
		{"POST", "/acp/v1/callbacks/" + uuid.NewV4().String() + "/ack"},
		{"POST", "/acp/v1/callbacks/" + uuid.NewV4().String() + "/confirm-reply"},
		{"POST", "/acp/v1/callbacks/" + uuid.NewV4().String() + "/resolve"},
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

	// Reject unsupported client and non-UUID selectors.
	convID := uuid.NewV4().String()
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "conversation_id": convID,
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "conversation_id": "latest",
	}, 400)

	// Bind explicitly to codex conversation UUID.
	binding := workDecode[domain.CallbackBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "conversation_id": convID,
	}, 200))
	if binding.Client != domain.CallbackClientCodex || binding.ConversationID != convID || binding.Status != domain.CallbackBindingActive {
		t.Fatalf("unexpected binding: %+v", binding)
	}
	fetched := workDecode[domain.CallbackBinding](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/callback-binding", "", nil, 200))
	if fetched.ID != binding.ID {
		t.Fatalf("get binding mismatch: %+v", fetched)
	}

	// Coordinator asks owner -> callback materialized.
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Choose behavior", "scope": "cli", "options": []string{"opt1", "opt2"}, "recommendation": "opt1",
	}, 200)

	page := workDecode[store.CallbackPage](t, f.call(f.owner, "GET", "/acp/v1/callbacks?request_id="+req.ID+"&active_only=true", "", nil, 200))
	if len(page.Callbacks) != 1 {
		t.Fatalf("expected 1 callback, got %+v", page)
	}
	cb := page.Callbacks[0]

	// Claim -> reject explicitly empty failure_reason on unsupported_client -> Accepted -> Ack -> ConfirmReply -> Get detail.
	claimed := workDecode[domain.CallbackClaimResult](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": cb.Version, "binding_id": cb.BindingID, "conversation_id": cb.ConversationID, "receiver_id": "test-recv",
	}, 200))
	f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/attempts/"+claimed.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "unsupported_client", "failure_reason": "",
	}, 400)
	acc := workDecode[domain.CallbackClaimResult](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/attempts/"+claimed.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "accepted", "client_ref": "turn-123",
	}, 200))
	proc := workDecode[domain.RequestCallback](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": acc.Callback.Version,
	}, 200))
	replied := workDecode[domain.RequestCallback](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/confirm-reply", uuid.NewV4().String(), map[string]any{
		"expected_version": proc.Version,
	}, 200))
	if replied.State != domain.CallbackStateReplied || replied.RepliedAt == nil {
		t.Fatalf("unexpected replied callback: %+v", replied)
	}

	detail := workDecode[domain.RequestCallbackDetail](t, f.call(f.owner, "GET", "/acp/v1/callbacks/"+cb.ID+"?attempts_after=0&attempts_limit=10", "", nil, 200))
	if detail.Callback.State != domain.CallbackStateReplied || detail.Timing.EventToRepliedMs == nil {
		t.Fatalf("unexpected detail: %+v", detail)
	}

	// Revoke binding.
	revokedBody := callOwnerRaw(t, f.handler, f.owner, "DELETE", fmt.Sprintf("/acp/v1/requests/%s/callback-binding?expected_version=%d", req.ID, binding.Version), "", uuid.NewV4().String(), 200)
	revoked := workDecode[domain.CallbackBinding](t, revokedBody)
	if revoked.Status != domain.CallbackBindingRevoked {
		t.Fatalf("expected revoked binding, got %+v", revoked)
	}
}

func apiTestRoomNormalizer(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "room:") {
		return "", false
	}
	slug := strings.TrimPrefix(lower, "room:")
	if len(slug) == 0 || len(slug) > 64 {
		return "", false
	}
	for i := range len(slug) {
		c := slug[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return "", false
		}
	}
	return "room:" + slug, true
}

func TestRequestCallbacksMultiClientRegistryAndOpenAPIContract(t *testing.T) {
	// Visible failure: OpenAPI schema or HTTP API rejects a registered non-UUID
	// client, OR default production API accepts unconfirmed clients (claude/agy),
	// OR Artel UUID path/body identifiers stop enforcing strict UUIDs.
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("a", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Multi-client callback API contract",
	}, 200))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)

	for _, unreg := range []string{"claude", "agy", "agterm", "testchat"} {
		f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
			"client": unreg, "conversation_id": "room:alpha-42",
		}, 400)
	}

	testReg, err := domain.DefaultCallbackClientRegistry().With(domain.CallbackClientSpec{
		Name:                    "testchat",
		NormalizeConversationID: apiTestRoomNormalizer,
	})
	if err != nil {
		t.Fatalf("build test registry: %v", err)
	}
	f.store.SetCallbackClients(testReg)

	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "codex", "conversation_id": "room:alpha-42",
	}, 400)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req.ID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "testchat", "conversation_id": uuid.NewV4().String(),
	}, 400)
	callOwnerRaw(t, f.handler, f.owner, "GET", "/acp/v1/requests/not-a-uuid/callback-binding", "", "", 400)

	assertAPITestchatFullLifecycle(t, &f, req.ID, coord)
}

func assertAPITestchatFullLifecycle(t *testing.T, f *workAPI, reqID string, coord app.RequestCredential) {
	t.Helper()
	binding := workDecode[domain.CallbackBinding](t, f.call(f.owner, "PUT", "/acp/v1/requests/"+reqID+"/callback-binding", uuid.NewV4().String(), map[string]any{
		"client": "testchat", "conversation_id": "ROOM:Alpha-42",
	}, 200))
	if binding.Client != "testchat" || binding.ConversationID != "room:alpha-42" || binding.Status != domain.CallbackBindingActive {
		t.Fatalf("unexpected testchat binding: %+v", binding)
	}
	f.call(coord, "POST", "/acp/v1/requests/"+reqID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Choose transport", "scope": "callbacks", "options": []string{"a", "b"}, "recommendation": "a",
	}, 200)
	page := workDecode[store.CallbackPage](t, f.call(f.owner, "GET", "/acp/v1/callbacks?request_id="+reqID+"&active_only=true", "", nil, 200))
	if len(page.Callbacks) != 1 || page.Callbacks[0].Client != "testchat" || page.Callbacks[0].ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected testchat callback page: %+v", page)
	}
	cb := page.Callbacks[0]
	callOwnerRaw(t, f.handler, coord, "POST", "/acp/v1/callbacks/"+cb.ID+"/claim", `{"expected_version":1,"binding_id":"`+cb.BindingID+`","conversation_id":"room:alpha-42"}`, uuid.NewV4().String(), 401)

	claimed := workDecode[domain.CallbackClaimResult](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/claim", uuid.NewV4().String(), map[string]any{
		"expected_version": cb.Version, "binding_id": cb.BindingID, "conversation_id": "ROOM:Alpha-42", "receiver_id": "testchat-recv",
	}, 200))
	if claimed.Attempt.ConversationID != "room:alpha-42" {
		t.Fatalf("expected canonical room:alpha-42 on attempt, got %+v", claimed.Attempt)
	}
	acc := workDecode[domain.CallbackClaimResult](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/attempts/"+claimed.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "accepted", "client_ref": "chat-turn-9",
	}, 200))
	proc := workDecode[domain.RequestCallback](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": acc.Callback.Version,
	}, 200))
	replied := workDecode[domain.RequestCallback](t, f.call(f.owner, "POST", "/acp/v1/callbacks/"+cb.ID+"/confirm-reply", uuid.NewV4().String(), map[string]any{
		"expected_version": proc.Version,
	}, 200))
	if replied.State != domain.CallbackStateReplied || replied.ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected replied callback: %+v", replied)
	}
	detail := workDecode[domain.RequestCallbackDetail](t, f.call(f.owner, "GET", "/acp/v1/callbacks/"+cb.ID+"?attempts_after=0&attempts_limit=10", "", nil, 200))
	if detail.Callback.ConversationID != "room:alpha-42" || len(detail.Attempts) != 1 {
		t.Fatalf("unexpected testchat detail: %+v", detail)
	}
	callOwnerRaw(t, f.handler, f.owner, "DELETE", fmt.Sprintf("/acp/v1/requests/%s/callback-binding?expected_version=%d", reqID, binding.Version), "", uuid.NewV4().String(), 200)
}
