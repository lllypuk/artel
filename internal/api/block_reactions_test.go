package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func seedBlockedReviewRequest(t *testing.T, f *workAPI, goal string) (reqID string, coord, dev app.RequestCredential, card domain.RequestCard, rev string, rv domain.RequestReview) {
	t.Helper()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": goal,
	}, 200))
	reqID = req.ID
	path := "/acp/v1/requests/" + reqID
	coord = workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "CONFIDENTIAL_CARD_TITLE"}, 200))
	dev = workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+card.ID, "", nil, 200))
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	rev = commitWorktreeFile(t, started.Workspace.Path, "work-"+reqID[:8]+".txt", "data\n", "commit "+reqID[:8])
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": rev}, 200)
	f.call(coord, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 3, "reason": "accepted"}, 200)

	// Enable revmux policy via direct store review request + failed final round hitting limit (1/1).
	policy := &store.ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 1}
	res, err := f.store.MutateRequestVerified(t.Context(), store.RequestTarget{
		Actor: domain.Coordinator, Action: "request-review", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "CONFIDENTIAL_VERIFICATION_TEXT",
	}, &store.RequestCommitGuard{ReviewPolicy: policy})
	if err != nil {
		t.Fatalf("request-review: %v", err)
	}
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		t.Fatal(err)
	}
	claimed, err := f.store.ClaimReview(t.Context(), f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	rv, err = f.store.FinishReview(t.Context(), claimed, store.ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{
			{ID: "F1", File: "secret/file.go", Severity: "major", Title: "CONFIDENTIAL_FINDING_TITLE", Body: "CONFIDENTIAL_FINDING_BODY", Fix: "CONFIDENTIAL_FIX"},
		},
	}, 1)
	if err != nil {
		t.Fatalf("FinishReview: %v", err)
	}
	return reqID, coord, dev, card, rev, rv
}

func TestBlockReactionsHTTPAuthIsolationAndValidation(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("a", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"review_mode": "revmux", "expected_version": 1,
	}, 200)

	obsToken := strings.Repeat("b", 64)
	if _, err := f.store.MutateObserver(t.Context(), store.ObserverOwnerMutation{
		ObserverID: uuid.NewV4().String(), Key: uuid.NewV4().String(), Action: "provision", Label: "Obs", Verifier: local.TokenVerifier(obsToken),
	}); err != nil {
		t.Fatal(err)
	}

	reqID, coord, dev, card, _, _ := seedBlockedReviewRequest(t, &f, "Auth isolation test")
	handlerToken := local.BlockReactionTokenPrefix + strings.Repeat("c", 64)
	otherHandlerToken := local.BlockReactionTokenPrefix + strings.Repeat("d", 64)

	// Reject registering owner's own credential verifier, invalid recipient/verifier, and unknown fields.
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-1", "token_verifier": local.TokenVerifier(f.owner.Token),
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "UPPER_INVALID", "token_verifier": local.TokenVerifier(handlerToken),
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-1", "token_verifier": "short",
	}, 400)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-1", "token_verifier": local.TokenVerifier(handlerToken), "auto_resume": true,
	}, 400)

	b1 := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-1", "token_verifier": local.TokenVerifier(handlerToken),
	}, 200))
	b2 := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-2", "token_verifier": local.TokenVerifier(otherHandlerToken),
	}, 200))

	handler1Cred := app.RequestCredential{Token: handlerToken}
	handler2Cred := app.RequestCredential{Token: otherHandlerToken}
	page1 := workDecode[store.BlockReactionPage](t, f.call(handler1Cred, "GET", "/acp/v1/block-reaction-bindings/"+b1.ID+"/reactions", "", nil, 200))
	if len(page1.Reactions) != 1 {
		t.Fatalf("expected 1 materialized reaction on b1, got %+v", page1)
	}
	r1 := page1.Reactions[0]

	// 1. All 7 owner routes MUST reject non-owner credentials (including scoped handler tokens!) with 401.
	ownerRoutes := []struct{ method, path string }{
		{"POST", "/acp/v1/requests/" + reqID + "/block-reaction-bindings"},
		{"GET", "/acp/v1/requests/" + reqID + "/block-reaction-bindings"},
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID},
		{"DELETE", "/acp/v1/block-reaction-bindings/" + b1.ID},
		{"GET", "/acp/v1/block-reactions"},
		{"GET", "/acp/v1/block-reactions/" + r1.ID},
		{"POST", "/acp/v1/block-reactions/" + r1.ID + "/resolve"},
	}
	badOwnerCreds := []app.RequestCredential{
		{}, {Token: "wrong"}, {Token: obsToken}, coord, dev, handler1Cred, {Token: f.owner.Token, Participant: "coordinator"},
	}
	for _, rt := range ownerRoutes {
		for _, cred := range badOwnerCreds {
			callOwnerRaw(t, f.handler, cred, rt.method, rt.path, "", uuid.NewV4().String(), 401)
		}
	}

	// 2. All 8 scoped handler routes MUST reject owner, ACP, observer, other-binding, and participant-header creds with 401.
	scopedRoutes := []struct{ method, path string }{
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID + "/events"},
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID + "/stream"},
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions"},
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions/" + r1.ID},
		{"GET", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions/" + r1.ID + "/context"},
		{"POST", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions/" + r1.ID + "/ack"},
		{"POST", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions/" + r1.ID + "/start"},
		{"POST", "/acp/v1/block-reaction-bindings/" + b1.ID + "/reactions/" + r1.ID + "/attempts/" + uuid.NewV4().String()},
	}
	badScopedCreds := []app.RequestCredential{
		{}, {Token: "wrong"}, f.owner, {Token: obsToken}, coord, dev, handler2Cred, {Token: handlerToken, Participant: "coordinator"},
	}
	for _, rt := range scopedRoutes {
		for _, cred := range badScopedCreds {
			callOwnerRaw(t, f.handler, cred, rt.method, rt.path, "", uuid.NewV4().String(), 401)
		}
	}

	// 3. Scoped handler token MUST NEVER grant access to owner, ACP request/mutation, notification, stats, or observer routes!
	forbiddenForHandler := []struct{ method, path string }{
		{"GET", "/v1/snapshot"},
		{"GET", "/v1/projects"},
		{"GET", "/v1/observers"},
		{"GET", "/acp/v1/events"},
		{"GET", "/acp/v1/stream"},
		{"GET", "/acp/v1/notifications"},
		{"GET", "/acp/v1/requests/" + reqID},
		{"GET", "/acp/v1/requests/" + reqID + "/channel"},
		{"GET", "/acp/v1/requests/" + reqID + "/decisions"},
		{"GET", "/acp/v1/requests/" + reqID + "/reviews"},
		{"POST", "/acp/v1/requests/" + reqID + "/channel"},
		{"POST", "/acp/v1/requests/" + reqID + "/cards"},
		{"POST", "/acp/v1/requests/" + reqID + "/cards/" + card.ID + "/transition"},
		{"POST", "/acp/v1/requests/" + reqID + "/reviews"},
		{"POST", "/acp/v1/requests/" + reqID + "/close"},
		{"GET", "/v1/stats/requests/" + reqID},
	}
	for _, rt := range forbiddenForHandler {
		callOwnerRaw(t, f.handler, handler1Cred, rt.method, rt.path, "", uuid.NewV4().String(), 401)
	}

	// 4. Strict query / body validation: reject non-empty DELETE body, unknown query params, and spoofed advisory_only=false.
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/block-reaction-bindings/"+b2.ID, `{}`, uuid.NewV4().String(), 400)
	f.call(f.owner, "GET", "/acp/v1/block-reactions?state=bogus", "", nil, 400)
	f.call(handler1Cred, "GET", "/acp/v1/block-reaction-bindings/"+b1.ID+"/reactions?request_id="+reqID, "", nil, 400)
	f.call(handler1Cred, "POST", "/acp/v1/block-reaction-bindings/"+b1.ID+"/reactions/"+r1.ID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": r1.Version,
	}, 200)
	started := workDecode[domain.BlockReactionStartResult](t, f.call(handler1Cred, "POST", "/acp/v1/block-reaction-bindings/"+b1.ID+"/reactions/"+r1.ID+"/start", uuid.NewV4().String(), map[string]any{
		"expected_version": r1.Version + 1,
	}, 200))
	f.call(handler1Cred, "POST", "/acp/v1/block-reaction-bindings/"+b1.ID+"/reactions/"+r1.ID+"/attempts/"+started.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "recommended",
		"recommendation": map[string]any{
			"advisory_only":      false,
			"classification":     domain.BlockCauseReviewRoundLimitFailed,
			"cause_summary":      "x",
			"recommended_action": domain.BlockActionInspectReviewFindings,
			"action_summary":     "y",
		},
	}, 400)
}

func assertLiveStreamClosesOnRevokeAndResolveContract(t *testing.T, f *workAPI, binding domain.BlockReactionBinding, handlerToken string, reactionID string, afterSeq int64, req2ID string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		f.handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	liveCtx, liveCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer liveCancel()
	liveReq, err := http.NewRequestWithContext(liveCtx, "GET", srv.URL+"/acp/v1/block-reaction-bindings/"+binding.ID+"/stream?after="+strconv.FormatInt(afterSeq, 10), nil)
	if err != nil {
		t.Fatal(err)
	}
	liveReq.Header.Set("Authorization", "Bearer "+handlerToken)
	resp, err := srv.Client().Do(liveReq)
	if err != nil {
		t.Fatalf("open live scoped stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, ": connected") {
		t.Fatalf("expected : connected frame, got %q err=%v", line, err)
	}

	revoked := workDecode[domain.BlockReactionBinding](t, callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/block-reaction-bindings/"+binding.ID+"?expected_version=1", "", uuid.NewV4().String(), 200))
	if revoked.Status != domain.BlockReactionBindingRevoked {
		t.Fatalf("expected revoked binding, got %+v", revoked)
	}
	for {
		_, readErr := reader.ReadString('\n')
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				t.Fatalf("expected server EOF after binding revoke before client timeout, got %v (ctxErr=%v)", readErr, liveCtx.Err())
			}
			break
		}
	}
	if liveCtx.Err() != nil {
		t.Fatalf("client timeout expired before server closed revoked SSE stream: %v", liveCtx.Err())
	}
	ownerAfterRevoke := workDecode[domain.BlockReactionDetail](t, f.call(f.owner, "GET", "/acp/v1/block-reactions/"+reactionID, "", nil, 200))
	if ownerAfterRevoke.Reaction.State != domain.BlockReactionStateRecommended || ownerAfterRevoke.Reaction.Recommendation == nil {
		t.Fatalf("completed recommendation lost after revoke: %+v", ownerAfterRevoke)
	}

	tok2 := local.BlockReactionTokenPrefix + strings.Repeat("9", 64)
	cred2 := app.RequestCredential{Token: tok2}
	b2 := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req2ID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-req2", "token_verifier": local.TokenVerifier(tok2),
	}, 200))
	r2 := workDecode[store.BlockReactionPage](t, f.call(cred2, "GET", "/acp/v1/block-reaction-bindings/"+b2.ID+"/reactions", "", nil, 200)).Reactions[0]
	r2Ack := workDecode[domain.BlockReaction](t, f.call(cred2, "POST", "/acp/v1/block-reaction-bindings/"+b2.ID+"/reactions/"+r2.ID+"/ack", uuid.NewV4().String(), map[string]any{"expected_version": r2.Version}, 200))
	r2Start := workDecode[domain.BlockReactionStartResult](t, f.call(cred2, "POST", "/acp/v1/block-reaction-bindings/"+b2.ID+"/reactions/"+r2.ID+"/start", uuid.NewV4().String(), map[string]any{"expected_version": r2Ack.Version}, 200))
	r2Unk := workDecode[domain.BlockReaction](t, f.call(f.owner, "POST", "/acp/v1/block-reactions/"+r2.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "unknown", "expected_version": r2Start.Reaction.Version,
	}, 200))
	r2Requeued := workDecode[domain.BlockReaction](t, f.call(f.owner, "POST", "/acp/v1/block-reactions/"+r2.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "received", "expected_version": r2Unk.Version,
	}, 200))
	if r2Requeued.State != domain.BlockReactionStateReceived {
		t.Fatalf("expected resolved received, got %+v", r2Requeued)
	}
	// Verify revoked->rebound explicit handoff returns replacement_reaction_id matching OpenAPI contract.
	r2Start2 := workDecode[domain.BlockReactionStartResult](t, f.call(cred2, "POST", "/acp/v1/block-reaction-bindings/"+b2.ID+"/reactions/"+r2.ID+"/start", uuid.NewV4().String(), map[string]any{"expected_version": r2Requeued.Version}, 200))
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/block-reaction-bindings/"+b2.ID+"?expected_version=1", "", uuid.NewV4().String(), 200)
	tok2New := local.BlockReactionTokenPrefix + strings.Repeat("5", 64)
	cred2New := app.RequestCredential{Token: tok2New}
	b2New := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req2ID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "triage-req2", "token_verifier": local.TokenVerifier(tok2New),
	}, 200))
	if emptyNew := workDecode[store.BlockReactionPage](t, f.call(cred2New, "GET", "/acp/v1/block-reaction-bindings/"+b2New.ID+"/reactions", "", nil, 200)); len(emptyNew.Reactions) != 0 {
		t.Fatalf("expected zero duplicate reactions on re-bound b2New before resolve, got %+v", emptyNew)
	}
	r2Fenced := workDecode[domain.BlockReaction](t, f.call(f.owner, "POST", "/acp/v1/block-reactions/"+r2.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "unknown", "expected_version": r2Start2.Reaction.Version + 1,
	}, 200))
	r2Handoff := workDecode[domain.BlockReaction](t, f.call(f.owner, "POST", "/acp/v1/block-reactions/"+r2.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "received", "expected_version": r2Fenced.Version,
	}, 200))
	if r2Handoff.State != domain.BlockReactionStateSuperseded || r2Handoff.ReplacementReactionID == "" {
		t.Fatalf("expected superseded handoff with replacement_reaction_id, got %+v", r2Handoff)
	}
}

func assertHTTPReactionContextAndRecommendation(t *testing.T, f *workAPI, binding domain.BlockReactionBinding, handlerCred app.RequestCredential, req1ID, rv1ID string) string {
	t.Helper()
	rPage := workDecode[store.BlockReactionPage](t, f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions?active_only=true&after=0&limit=10", "", nil, 200))
	if len(rPage.Reactions) != 1 {
		t.Fatalf("expected 1 scoped reaction, got %+v", rPage)
	}
	r := rPage.Reactions[0]
	acked := workDecode[domain.BlockReaction](t, f.call(handlerCred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": r.Version, "handler_id": "external-triage-worker",
	}, 200))
	ctxBytes := f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/context", "", nil, 200)
	for _, secret := range []string{"CONFIDENTIAL_GOAL", "CONFIDENTIAL_CARD_TITLE", "CONFIDENTIAL_VERIFICATION", "CONFIDENTIAL_FINDING", "CONFIDENTIAL_FIX", "CONFIDENTIAL_DECISION", "secret/file.go"} {
		if strings.Contains(string(ctxBytes), secret) {
			t.Fatalf("HTTP context leaked %q: %s", secret, ctxBytes)
		}
	}
	ctxData := workDecode[domain.BlockReactionContext](t, ctxBytes)
	if ctxData.CauseCode != domain.BlockCauseReviewRoundLimitFailed || ctxData.Review == nil || !ctxData.Review.RoundLimitReached || ctxData.Review.GatingCount != 1 {
		t.Fatalf("unexpected HTTP context: %+v", ctxData)
	}
	started := workDecode[domain.BlockReactionStartResult](t, f.call(handlerCred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/start", uuid.NewV4().String(), map[string]any{
		"expected_version": acked.Version, "handler_id": "external-triage-worker",
	}, 200))
	scopedDet := workDecode[domain.BlockReactionDetail](t, f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"?attempts_after=0&attempts_limit=10", "", nil, 200))
	if len(scopedDet.Attempts) != 1 || scopedDet.Attempts[0].State != domain.BlockReactionAttemptAnalyzing {
		t.Fatalf("unexpected scoped detail: %+v", scopedDet)
	}
	finished := workDecode[domain.BlockReactionStartResult](t, f.call(handlerCred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/attempts/"+started.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "recommended",
		"recommendation": map[string]any{
			"classification":     domain.BlockCauseReviewRoundLimitFailed,
			"cause_summary":      "Revmux round 1 reached the configured limit with 1 major finding.",
			"recommended_action": domain.BlockActionIncreaseReviewLimitOrFixManually,
			"action_summary":     "Inspect the finding via artelctl requests review and decide whether to fix locally or raise max_rounds.",
			"options":            []map[string]string{{"label": "Inspect finding", "summary": "Read review details and inspect local worktree."}},
			"evidence_refs":      []string{"review:" + rv1ID},
		},
	}, 200))
	if finished.Reaction.State != domain.BlockReactionStateRecommended || finished.Reaction.Recommendation == nil || !finished.Reaction.Recommendation.AdvisoryOnly {
		t.Fatalf("unexpected finished reaction: %+v", finished)
	}
	ownerList := workDecode[store.BlockReactionPage](t, f.call(f.owner, "GET", "/acp/v1/block-reactions?request_id="+req1ID+"&state=recommended", "", nil, 200))
	if len(ownerList.Reactions) != 1 || ownerList.Reactions[0].Recommendation == nil {
		t.Fatalf("unexpected owner reaction list: %+v", ownerList)
	}
	ownerDet := workDecode[domain.BlockReactionDetail](t, f.call(f.owner, "GET", "/acp/v1/block-reactions/"+r.ID, "", nil, 200))
	if ownerDet.Reaction.Recommendation == nil || ownerDet.Reaction.Recommendation.RecommendedAction != domain.BlockActionIncreaseReviewLimitOrFixManually {
		t.Fatalf("unexpected owner reaction detail: %+v", ownerDet)
	}
	return r.ID
}

func TestBlockReactionsHTTPStreamEventsRecoveryAndOpenAPIContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("e", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"review_mode": "revmux", "expected_version": 1,
	}, 200)

	req1ID, coord1, _, _, _, rv1 := seedBlockedReviewRequest(t, &f, "CONFIDENTIAL_GOAL_REQ1")
	req2ID, _, _, _, _, _ := seedBlockedReviewRequest(t, &f, "CONFIDENTIAL_GOAL_REQ2")

	f.call(coord1, "POST", "/acp/v1/requests/"+req1ID+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "CONFIDENTIAL_DECISION_Q", "scope": "scope", "options": []string{"A", "B"}, "recommendation": "A",
	}, 200)
	f.call(f.owner, "PUT", "/acp/v1/requests/"+req1ID+"/notification-binding", uuid.NewV4().String(), map[string]any{
		"client": "agterm", "session_id": uuid.NewV4().String(),
	}, 200)

	handlerToken := local.BlockReactionTokenPrefix + strings.Repeat("f", 64)
	handlerCred := app.RequestCredential{Token: handlerToken}
	binding := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+req1ID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "external-triage", "token_verifier": local.TokenVerifier(handlerToken),
	}, 200))

	bindListRaw := f.call(f.owner, "GET", "/acp/v1/requests/"+req1ID+"/block-reaction-bindings?status=active&after=0&limit=10", "", nil, 200)
	if strings.Contains(string(bindListRaw), local.TokenVerifier(handlerToken)) || strings.Contains(string(bindListRaw), handlerToken) {
		t.Fatalf("binding list leaked verifier/token: %s", bindListRaw)
	}
	gotBind := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID, "", nil, 200))
	if gotBind.ID != binding.ID || gotBind.RecipientID != "external-triage" {
		t.Fatalf("unexpected get binding: %+v", gotBind)
	}

	evPage := workDecode[store.RequestEventPage](t, f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/events?after=0&limit=50", "", nil, 200))
	if len(evPage.Events) != 1 || evPage.Events[0].Kind != domain.RequestEventWorkBlocked || evPage.Events[0].RequestID != req1ID || evPage.Events[0].ReviewID != rv1.ID {
		t.Fatalf("scoped events leaked non-block or other-request events: %+v (req2=%s)", evPage, req2ID)
	}
	f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/events?instance_id="+uuid.NewV4().String(), "", nil, 409)
	f.call(handlerCred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/events?after=9999", "", nil, 409)

	streamCtx, cancelStream := context.WithCancel(t.Context())
	defer cancelStream()
	reqStream := httptest.NewRequestWithContext(streamCtx, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/stream?instance_id="+evPage.InstanceID+"&after=0", nil)
	reqStream.Host = "127.0.0.1:7331"
	reqStream.Header.Set("Authorization", "Bearer "+handlerToken)
	reqStream.Header.Set("Last-Event-ID", "0")
	rec := &flushCancelRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancelStream}
	f.handler.ServeHTTP(rec, reqStream)
	if rec.Code != 200 || rec.Header().Get("X-Artel-Instance-ID") != evPage.InstanceID || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("scoped stream failed: code=%d headers=%v", rec.Code, rec.Header())
	}
	checkRequestContract(t, reqStream)

	reactionID := assertHTTPReactionContextAndRecommendation(t, &f, binding, handlerCred, req1ID, rv1.ID)
	assertLiveStreamClosesOnRevokeAndResolveContract(t, &f, binding, handlerToken, reactionID, evPage.NextAfter, req2ID)
}

func validateOpenAPIRequestError(t *testing.T, method, path, body string) error {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, "https://127.0.0.1:7331"+path, bytes.NewBufferString(body))
	r.Host = "127.0.0.1:7331"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Idempotency-Key", uuid.NewV4().String())
	router, err := legacy.NewRouter(contract(t))
	if err != nil {
		t.Fatal(err)
	}
	route, params, err := router.FindRoute(r)
	if err != nil {
		t.Fatal(err)
	}
	input := &openapi3filter.RequestValidationInput{
		Request:    r,
		PathParams: params,
		Route:      route,
		Options:    &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}
	return openapi3filter.ValidateRequest(t.Context(), input)
}

func TestBlockReactionsOpenAPIOneOfAndUTF8ByteLimits(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("7", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"review_mode": "revmux", "expected_version": 1,
	}, 200)

	reqID, _, _, _, _, _ := seedBlockedReviewRequest(t, &f, "OneOf and UTF-8 bytes")
	tok := local.BlockReactionTokenPrefix + strings.Repeat("8", 64)
	cred := app.RequestCredential{Token: tok}
	binding := workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
		"recipient_id": "schema-agent", "token_verifier": local.TokenVerifier(tok),
	}, 200))
	r := workDecode[store.BlockReactionPage](t, f.call(cred, "GET", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions", "", nil, 200)).Reactions[0]
	acked := workDecode[domain.BlockReaction](t, f.call(cred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": r.Version,
	}, 200))
	s1 := workDecode[domain.BlockReactionStartResult](t, f.call(cred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/start", uuid.NewV4().String(), map[string]any{
		"expected_version": acked.Version,
	}, 200))
	attemptPath := "/acp/v1/block-reaction-bindings/" + binding.ID + "/reactions/" + r.ID + "/attempts/" + s1.Attempt.ID

	// 1. Cross-branch invalid payloads MUST be rejected by BOTH OpenAPI oneOf validation AND HTTP API (400).
	validRec := map[string]any{
		"classification":     domain.BlockCauseReviewRoundLimitFailed,
		"cause_summary":      "ok",
		"recommended_action": domain.BlockActionInspectReviewFindings,
		"action_summary":     "ok",
	}
	invalidBranches := []map[string]any{
		{"outcome": "recommended"},
		{"outcome": "recommended", "recommendation": validRec, "failure_reason": "temporary_error"},
		{"outcome": "recommended", "recommendation": validRec, "unknown_reason": "timeout"},
		{"outcome": "retryable_failure"},
		{"outcome": "retryable_failure", "failure_reason": "temporary_error", "recommendation": validRec},
		{"outcome": "retryable_failure", "failure_reason": "temporary_error", "unknown_reason": "timeout"},
		{"outcome": "unknown", "recommendation": validRec},
		{"outcome": "unknown", "failure_reason": "temporary_error"},
	}
	for _, payload := range invalidBranches {
		raw, _ := json.Marshal(payload)
		if err := validateOpenAPIRequestError(t, "POST", attemptPath, string(raw)); err == nil {
			t.Fatalf("OpenAPI oneOf unexpectedly accepted invalid payload %s", raw)
		}
		f.call(cred, "POST", attemptPath, uuid.NewV4().String(), payload, 400)
	}

	// 2. Valid retryable_failure and unknown branches pass both HTTP API and OpenAPI oneOf validation.
	ret := workDecode[domain.BlockReactionStartResult](t, f.call(cred, "POST", attemptPath, uuid.NewV4().String(), map[string]any{
		"outcome": "retryable_failure", "failure_reason": "temporary_error",
	}, 200))
	s2 := workDecode[domain.BlockReactionStartResult](t, f.call(cred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/start", uuid.NewV4().String(), map[string]any{
		"expected_version": ret.Reaction.Version,
	}, 200))
	unk := workDecode[domain.BlockReactionStartResult](t, f.call(cred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/attempts/"+s2.Attempt.ID, uuid.NewV4().String(), map[string]any{
		"outcome": "unknown", "unknown_reason": "timeout",
	}, 200))
	requeued := workDecode[domain.BlockReaction](t, f.call(f.owner, "POST", "/acp/v1/block-reactions/"+r.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"action": "received", "expected_version": unk.Reaction.Version,
	}, 200))
	s3 := workDecode[domain.BlockReactionStartResult](t, f.call(cred, "POST", "/acp/v1/block-reaction-bindings/"+binding.ID+"/reactions/"+r.ID+"/start", uuid.NewV4().String(), map[string]any{
		"expected_version": requeued.Version,
	}, 200))
	attemptPath3 := "/acp/v1/block-reaction-bindings/" + binding.ID + "/reactions/" + r.ID + "/attempts/" + s3.Attempt.ID

	// 3. Multi-byte UTF-8 (2-byte Cyrillic 'я') byte limits: over byte limit -> 400; exact byte limit -> 200 + OpenAPI valid.
	overSummary := strings.Repeat("я", 1025)  // 1025 runes <= 2048, but 2050 UTF-8 bytes > 2048!
	exactSummary := strings.Repeat("я", 1024) // 2048 UTF-8 bytes.
	overOptLabel := strings.Repeat("я", 61)   // 122 UTF-8 bytes > 120.
	exactOptLabel := strings.Repeat("я", 60)  // 120 UTF-8 bytes.
	overOptSum := strings.Repeat("я", 257)    // 514 UTF-8 bytes > 512.
	exactOptSum := strings.Repeat("я", 256)   // 512 UTF-8 bytes.

	for _, badRec := range []map[string]any{
		{"classification": domain.BlockCauseReviewRoundLimitFailed, "cause_summary": overSummary, "recommended_action": domain.BlockActionInspectReviewFindings, "action_summary": "ok"},
		{"classification": domain.BlockCauseReviewRoundLimitFailed, "cause_summary": "ok", "recommended_action": domain.BlockActionInspectReviewFindings, "action_summary": overSummary},
		{"classification": domain.BlockCauseReviewRoundLimitFailed, "cause_summary": "ok", "recommended_action": domain.BlockActionInspectReviewFindings, "action_summary": "ok", "options": []map[string]string{{"label": overOptLabel, "summary": "ok"}}},
		{"classification": domain.BlockCauseReviewRoundLimitFailed, "cause_summary": "ok", "recommended_action": domain.BlockActionInspectReviewFindings, "action_summary": "ok", "options": []map[string]string{{"label": "ok", "summary": overOptSum}}},
	} {
		f.call(cred, "POST", attemptPath3, uuid.NewV4().String(), map[string]any{
			"outcome": "recommended", "recommendation": badRec,
		}, 400)
	}
	f.call(cred, "POST", attemptPath3, uuid.NewV4().String(), map[string]any{
		"outcome": "recommended",
		"recommendation": map[string]any{
			"classification":     domain.BlockCauseReviewRoundLimitFailed,
			"cause_summary":      exactSummary,
			"recommended_action": domain.BlockActionInspectReviewFindings,
			"action_summary":     exactSummary,
			"options":            []map[string]string{{"label": exactOptLabel, "summary": exactOptSum}},
		},
	}, 200)
}

func assertScopedRoutesRejectCreds(t *testing.T, handler http.Handler, bindingID, reactionID string, creds []app.RequestCredential) {
	t.Helper()
	routes := []struct{ method, path string }{
		{"GET", "/acp/v1/block-reaction-bindings/" + bindingID + "/events"},
		{"GET", "/acp/v1/block-reaction-bindings/" + bindingID + "/stream"},
		{"GET", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions"},
		{"GET", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions/" + reactionID},
		{"GET", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions/" + reactionID + "/context"},
		{"POST", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions/" + reactionID + "/ack"},
		{"POST", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions/" + reactionID + "/start"},
		{"POST", "/acp/v1/block-reaction-bindings/" + bindingID + "/reactions/" + reactionID + "/attempts/" + uuid.NewV4().String()},
	}
	for _, rt := range routes {
		for _, cred := range creds {
			callOwnerRaw(t, handler, cred, rt.method, rt.path, "", uuid.NewV4().String(), 401)
		}
	}
}

func ownerReactionIDForBinding(t *testing.T, f *workAPI, reqID, bindingID string) string {
	t.Helper()
	page := workDecode[store.BlockReactionPage](t, f.call(f.owner, "GET", "/acp/v1/block-reactions?request_id="+reqID, "", nil, 200))
	for _, rx := range page.Reactions {
		if rx.BindingID == bindingID {
			return rx.ID
		}
	}
	t.Fatalf("no reaction found for binding %s in %+v", bindingID, page.Reactions)
	return ""
}

func TestBlockReactionsRejectsRegisteredACPGrantAndBareTokens(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("a", 64)}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"review_mode": "revmux", "expected_version": 1,
	}, 200)

	reqID, coord, dev, card, _, _ := seedBlockedReviewRequest(t, &f, "ACP grant separation regression")
	bareToken := strings.Repeat("4", 64)
	validToken := local.BlockReactionTokenPrefix + strings.Repeat("3", 64)

	bind := func(recipient, rawSecret string) domain.BlockReactionBinding {
		return workDecode[domain.BlockReactionBinding](t, f.call(f.owner, "POST", "/acp/v1/requests/"+reqID+"/block-reaction-bindings", uuid.NewV4().String(), map[string]any{
			"recipient_id":   recipient,
			"token_verifier": local.TokenVerifier(rawSecret),
		}, 200))
	}
	bCoord := bind("acp-coord-hash", coord.Token)
	bDev := bind("acp-dev-hash", dev.Token)
	bBare := bind("bare-hex-hash", bareToken)
	bValid := bind("valid-prefixed", validToken)

	// Even when the owner registers SHA256(realACPGrant.Token) or SHA256(bare64Hex) as token_verifier,
	// presenting the bare ACP grant or bare 64-hex token MUST fail with 401 on ALL 8 scoped routes (including /stream).
	assertScopedRoutesRejectCreds(t, f.handler, bCoord.ID, ownerReactionIDForBinding(t, &f, reqID, bCoord.ID), []app.RequestCredential{
		{Token: coord.Token},
		coord,
		{Token: local.BlockReactionTokenPrefix + coord.Token},
	})
	assertScopedRoutesRejectCreds(t, f.handler, bDev.ID, ownerReactionIDForBinding(t, &f, reqID, bDev.ID), []app.RequestCredential{
		{Token: dev.Token},
		dev,
		{Token: local.BlockReactionTokenPrefix + dev.Token},
	})
	assertScopedRoutesRejectCreds(t, f.handler, bBare.ID, ownerReactionIDForBinding(t, &f, reqID, bBare.ID), []app.RequestCredential{
		{Token: bareToken},
		{Token: local.BlockReactionTokenPrefix + bareToken},
	})

	// Reverse isolation: valid prefixed block-reaction token MUST fail with 401 on ACP, owner, observer, and delivery routes.
	validCred := app.RequestCredential{Token: validToken}
	deliveryStatusPath := "/v1/observers/" + uuid.NewV4().String() + "/delivery/" + uuid.NewV4().String()
	for _, cred := range []app.RequestCredential{
		validCred,
		{Token: validToken, Participant: domain.Coordinator},
		{Token: validToken, Participant: card.ID},
		{Token: local.BlockReactionTokenPrefix + coord.Token, Participant: domain.Coordinator},
	} {
		callOwnerRaw(t, f.handler, cred, "GET", "/acp/v1/requests/"+reqID, "", "", 401)
		callOwnerRaw(t, f.handler, cred, "GET", "/acp/v1/requests/"+reqID+"/cards", "", "", 401)
		callOwnerRaw(t, f.handler, cred, "GET", "/v1/snapshot", "", "", 401)
		callOwnerRaw(t, f.handler, cred, "GET", "/v1/observers", "", "", 401)
		callOwnerRaw(t, f.handler, cred, "GET", deliveryStatusPath, "", "", 401)
	}

	// Normal ACP grants remain intact and valid prefixed binding works until revoked.
	f.call(coord, "GET", "/acp/v1/requests/"+reqID, "", nil, 200)
	f.call(dev, "GET", "/acp/v1/requests/"+reqID, "", nil, 200)
	validRxID := ownerReactionIDForBinding(t, &f, reqID, bValid.ID)
	f.call(validCred, "GET", "/acp/v1/block-reaction-bindings/"+bValid.ID+"/events?after=0&limit=10", "", nil, 200)
	rx := workDecode[domain.BlockReaction](t, f.call(validCred, "POST", "/acp/v1/block-reaction-bindings/"+bValid.ID+"/reactions/"+validRxID+"/ack", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "handler_id": "prefixed-worker",
	}, 200))
	if rx.State != domain.BlockReactionStateReceived {
		t.Fatalf("expected received state, got %+v", rx)
	}
	f.call(validCred, "GET", "/acp/v1/block-reaction-bindings/"+bValid.ID+"/reactions/"+validRxID+"/context", "", nil, 200)
	callOwnerRaw(t, f.handler, f.owner, "DELETE", "/acp/v1/block-reaction-bindings/"+bValid.ID+"?expected_version=1", "", uuid.NewV4().String(), 200)
	assertScopedRoutesRejectCreds(t, f.handler, bValid.ID, validRxID, []app.RequestCredential{validCred})
}
