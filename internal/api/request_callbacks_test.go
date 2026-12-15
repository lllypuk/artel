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
