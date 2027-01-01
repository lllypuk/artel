package notifications

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func createDetailsProject(t *testing.T, s *store.Store, name string, mode *domain.ReviewMode) domain.Project {
	t.Helper()
	repo := filepath.Join(t.TempDir(), strings.ToLower(name)+"-repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	initTempGitRepo(t, repo)
	res, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptrStr(name), RootPath: &repo, ReviewMode: mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(res.Body, &proj); err != nil {
		t.Fatal(err)
	}
	return proj
}

func assertDecisionDetailsAndAuth(t *testing.T, h *testNotifHarness, client *Client, reqID, bindID, sessID string) domain.RequestDecision {
	t.Helper()
	dec := askTestDecision(t, h.store, reqID, "EXACT_OWNER_QUESTION?")
	pageDec, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqID, Kind: domain.NotificationKindDecisionRequested})
	if err != nil || len(pageDec.Notifications) != 1 {
		t.Fatalf("expected decision notification, got %+v err=%v", pageDec, err)
	}
	nDec := pageDec.Notifications[0]
	cDec, err := client.ClaimNotification(t.Context(), nDec.ID, uuid.NewV4().String(), store.ClaimNotificationInput{
		ExpectedVersion: nDec.Version, BindingID: bindID, SessionID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}
	qDec, err := client.RecordAttempt(t.Context(), nDec.ID, cDec.Attempt.ID, uuid.NewV4().String(), store.RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptQueued,
	})
	if err != nil {
		t.Fatal(err)
	}

	detDec, err := FetchNotificationDetails(t.Context(), client, nDec.ID)
	if err != nil {
		t.Fatalf("FetchNotificationDetails(decision): %v", err)
	}
	if detDec.Request == nil || detDec.Request.Goal != "Inspectable owner details" ||
		detDec.Decision == nil || detDec.Decision.ID != dec.ID || detDec.Decision.Question != "EXACT_OWNER_QUESTION?" ||
		detDec.Decision.Recommendation != "yes" || len(detDec.Decision.Options) != 2 ||
		detDec.Commands.AnswerDecision == "" || detDec.Commands.ListDecisions == "" {
		t.Fatalf("unexpected decision details: %+v", detDec)
	}
	wantConfirm := "artelctl notifications confirm --notification " + nDec.ID + " --expected-version 3"
	if qDec.Notification.Version != 3 || detDec.Commands.Confirm != wantConfirm {
		t.Fatalf("unexpected confirm command %q want %q", detDec.Commands.Confirm, wantConfirm)
	}

	nonOwner, err := NewClient(localtest.Daemon(t, h.srv.URL), "wrong-token")
	if err != nil {
		t.Fatal(err)
	}
	defer nonOwner.Close()
	if _, err := FetchNotificationDetails(t.Context(), nonOwner, nDec.ID); !IsUnauthorized(err) {
		t.Fatalf("expected unauthorized error for non-owner token, got %v", err)
	}
	return dec
}

func assertWorkBlockedAndOversizedDetails(t *testing.T, h *testNotifHarness, client *Client, proj domain.Project, reqID, decID string) {
	t.Helper()
	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "answer", Actor: domain.RequestOwner, RequestID: reqID, DecisionID: decID,
	}, uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
		t.Fatal(err)
	}
	rvID := seedDegradedReviewOnRequest(t, h.store, proj.ID, reqID, proj.RootPath)
	pageBlk, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqID, Kind: domain.NotificationKindWorkBlocked})
	if err != nil || len(pageBlk.Notifications) != 1 {
		t.Fatalf("expected work_blocked notification, got %+v err=%v", pageBlk, err)
	}
	nBlk := pageBlk.Notifications[0]
	detBlk, err := FetchNotificationDetails(t.Context(), client, nBlk.ID)
	if err != nil || detBlk.Review == nil || detBlk.Review.ID != rvID || detBlk.Commands.ShowReview == "" || detBlk.Commands.RequestChannel == "" {
		t.Fatalf("unexpected work_blocked details: %+v err=%v", detBlk, err)
	}

	h.mu.Lock()
	h.hook = func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+reqID+"/reviews/"+rvID {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"padding":"` + strings.Repeat("a", maxResponseBytes+100) + `"}`))
			return true
		}
		return false
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.hook = nil
		h.mu.Unlock()
	}()

	detOversized, err := FetchNotificationDetails(t.Context(), client, nBlk.ID)
	if err != nil || detOversized.Review != nil || !detOversized.ReviewOmitted {
		t.Fatalf("expected oversized review to degrade to ReviewOmitted=true, got %+v err=%v", detOversized, err)
	}
}

func assertCompletedRequestDetails(t *testing.T, h *testNotifHarness, client *Client, sessID string) {
	t.Helper()
	coordProj := createDetailsProject(t, h.store, "CoordDetailsProj", nil)
	reqDone := createStartedTestRequest(t, h.store, coordProj.ID, "Completed details")
	if _, err := client.PutBinding(t.Context(), reqDone.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	}); err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("b", 40)
	if _, _, err := h.store.PinRequestWorkspace(t.Context(), store.RequestWorkspace{
		RequestID:     reqDone.ID,
		ProjectRoot:   coordProj.RootPath,
		RepoCommonDir: filepath.Join(coordProj.RootPath, ".git"),
		BaseRevision:  strings.Repeat("1", 40),
		Branch:        store.RequestWorkspaceBranchPrefix + reqDone.ID,
		WorktreePath:  "/tmp/wt-" + reqDone.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.MarkRequestWorkspaceReady(t.Context(), reqDone.ID, store.RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(coordProj.RootPath, ".git", "worktrees", reqDone.ID), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqDone.ID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Done card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		actor, state, reviewAction, rev, reason string
		ver                                     int64
	}{
		{card.ID, "development", "", "", "", 1},
		{card.ID, "review", "", sha, "", 2},
		{domain.Coordinator, "review", domain.CardReviewActionAccept, "", "ok", 3},
	} {
		if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqDone.ID, Actor: m.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), store.RequestInput{
			State: m.state, ReviewAction: m.reviewAction, ExpectedVersion: m.ver, Revision: m.rev, Reason: m.reason,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: reqDone.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: sha, Verification: "passed locally", Summary: "Итог завершённого запроса", CardVersions: []string{card.ID + "@4"},
	}); err != nil {
		t.Fatal(err)
	}
	pageComp, err := client.ListNotifications(t.Context(), store.NotificationQuery{RequestID: reqDone.ID, Kind: domain.NotificationKindRequestCompleted})
	if err != nil || len(pageComp.Notifications) != 1 {
		t.Fatalf("expected request_completed notification, got %+v err=%v", pageComp, err)
	}
	detComp, err := FetchNotificationDetails(t.Context(), client, pageComp.Notifications[0].ID)
	if err != nil || detComp.Outcome == nil || detComp.Outcome.Result == nil || detComp.Outcome.Result.Revision != sha ||
		detComp.Outcome.Result.Summary != "Итог завершённого запроса" ||
		detComp.DeliveryBoundary != "local_git_revision_only" || detComp.Commands.ShowResult == "" {
		t.Fatalf("unexpected request_completed details: %+v err=%v", detComp, err)
	}
}

func TestFetchNotificationDetailsDecisionWorkBlockedAndCompleted(t *testing.T) {
	h := newTestNotifHarness(t)
	mode := domain.ReviewModeRevmux
	proj := createDetailsProject(t, h.store, "DetailsProj", &mode)
	req := createStartedTestRequest(t, h.store, proj.ID, "Inspectable owner details")
	client := h.client()
	sessID := uuid.NewV4().String()
	bind, err := client.PutBinding(t.Context(), req.ID, uuid.NewV4().String(), store.PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}

	dec := assertDecisionDetailsAndAuth(t, h, client, req.ID, bind.ID, sessID)
	assertWorkBlockedAndOversizedDetails(t, h, client, proj, req.ID, dec.ID)
	assertCompletedRequestDetails(t, h, client, sessID)
}

// Observable failure (Revmux 03-final #6): card review notification alerts
// (including participantless below-limit degraded card reviews) MUST resolve
// via /cards/{card}/reviews/{review} and emit --card in Commands.ShowReview.
func TestFetchNotificationDetailsCardReviewAlert(t *testing.T) {
	notifID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rvID := uuid.NewV4().String()
	sha := strings.Repeat("a", 40)
	var hitCardEndpoint, hitReqEndpoint bool

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/acp/v1/notifications/" + notifID:
			_ = json.NewEncoder(w).Encode(domain.RequestNotificationDetail{
				Notification: domain.RequestNotification{
					ID: notifID, RequestID: reqID, Kind: domain.NotificationKindWorkBlocked,
					SourceID: domain.CardReviewSourceID(cardID, rvID), BlockSource: domain.RequestBlockSourceReview,
					Participant: "", ReviewID: rvID, ReviewState: string(domain.RequestReviewDegraded),
					State: domain.NotificationStateQueued, Version: 2,
				},
			})
		case "/acp/v1/requests/" + reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, State: "in_progress", ProtocolVersion: domain.RequestProtocolTaskResult})
		case "/acp/v1/requests/" + reqID + "/cards/" + cardID + "/reviews/" + rvID:
			hitCardEndpoint = true
			_ = json.NewEncoder(w).Encode(domain.CardReview{
				ID: rvID, RequestID: reqID, CardID: cardID, ResultVersion: 1, Round: 1, Cycle: 1,
				State: domain.RequestReviewDegraded, BaseRevision: sha, HeadRevision: sha,
			})
		case "/acp/v1/requests/" + reqID + "/reviews/" + rvID:
			hitReqEndpoint = true
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	client, err := NewClient(localtest.Daemon(t, srv.URL), "tok")
	if err != nil {
		t.Fatal(err)
	}
	det, err := FetchNotificationDetails(t.Context(), client, notifID)
	if err != nil {
		t.Fatalf("FetchNotificationDetails: %v", err)
	}
	if !hitCardEndpoint || hitReqEndpoint {
		t.Fatalf("expected card-scoped review endpoint only, hitCard=%v hitReq=%v", hitCardEndpoint, hitReqEndpoint)
	}
	if det.Review == nil || det.Review.ID != rvID || det.Review.State != domain.RequestReviewDegraded {
		t.Fatalf("expected populated Review from CardReview endpoint, got %+v", det.Review)
	}
	wantCmd := "artelctl requests review --request " + reqID + " --card " + cardID + " --review " + rvID
	if det.Commands.ShowReview != wantCmd {
		t.Fatalf("expected Commands.ShowReview=%q, got %q", wantCmd, det.Commands.ShowReview)
	}
}
