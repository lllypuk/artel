package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type cardDeliveryFixture struct {
	t          *testing.T
	dataDir    string
	dbPath     string
	repoDir    string
	store      *store.Store
	workspaces *app.RequestWorkspaces
	projectID  string
	requestID  string
}

func setupTaskResultMRFixture(t *testing.T, goal string) *cardDeliveryFixture {
	t.Helper()
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	repoDir := initDeliveryGitRepo(t)
	svc := app.New(s)
	projRes, err := svc.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     ptr("CardDeliveryPilot"),
		RootPath: &repoDir,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, dataDir)
	reqRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       proj.ID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolTaskResult,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	return &cardDeliveryFixture{
		t: t, dataDir: dataDir, dbPath: dbPath, repoDir: repoDir,
		store: s, workspaces: ws, projectID: proj.ID, requestID: req.ID,
	}
}

func (f *cardDeliveryFixture) addMRCard(title string, dependsOn []string) domain.RequestCard {
	f.t.Helper()
	res, err := f.workspaces.MutateRequest(f.t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title:     title,
		DependsOn: dependsOn,
		Spec: &domain.TaskSpec{
			Subject:            title,
			ExpectedResult:     title + " committed",
			DeliverableKind:    domain.DeliverableKindGit,
			DeliveryTarget:     domain.DeliveryTargetMR,
			AcceptanceCriteria: title + " verified",
			VerificationMethod: "unit test",
		},
	})
	if err != nil {
		f.t.Fatalf("add-card %s: %v", title, err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		f.t.Fatal(err)
	}
	return card
}

func (f *cardDeliveryFixture) commitAndAcceptMRCard(card domain.RequestCard, fileName, content string) (domain.RequestCard, string) {
	f.t.Helper()
	ctx := f.t.Context()
	devRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: f.requestID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: card.Version,
	})
	if err != nil {
		f.t.Fatalf("move %s development: %v", card.Title, err)
	}
	if err := json.Unmarshal(devRes.Body, &card); err != nil {
		f.t.Fatal(err)
	}
	cardWS, found, err := f.store.CardWorkspace(ctx, card.ID)
	if err != nil || !found {
		f.t.Fatalf("card workspace %s missing: found=%v err=%v", card.Title, found, err)
	}
	if err := os.WriteFile(filepath.Join(cardWS.WorktreePath, fileName), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	runDeliveryGit(f.t, cardWS.WorktreePath, "add", fileName)
	runDeliveryGit(f.t, cardWS.WorktreePath, "commit", "-m", "implement "+card.Title)
	rev := runDeliveryGit(f.t, cardWS.WorktreePath, "rev-parse", "HEAD")

	revRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: f.requestID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: card.Version, Revision: rev, Evidence: "verified " + fileName,
	})
	if err != nil {
		f.t.Fatalf("move %s review: %v", card.Title, err)
	}
	if err := json.Unmarshal(revRes.Body, &card); err != nil {
		f.t.Fatal(err)
	}
	accRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept,
		ExpectedVersion: card.Version, Reason: "locally verified " + card.Title,
	})
	if err != nil {
		f.t.Fatalf("accept %s: %v", card.Title, err)
	}
	if err := json.Unmarshal(accRes.Body, &card); err != nil {
		f.t.Fatal(err)
	}
	return card, rev
}

func (f *cardDeliveryFixture) enableCreatePRPolicy() {
	f.t.Helper()
	ctx := f.t.Context()
	allow := true
	if _, err := f.store.SetProjectDeliveryPolicy(ctx, f.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     &allow,
		CreatePullRequest: &allow,
	}); err != nil {
		f.t.Fatalf("enable project delivery policy: %v", err)
	}
	if _, err := f.store.SetRequestDeliveryPolicy(ctx, f.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     &allow,
		CreatePullRequest: &allow,
	}); err != nil {
		f.t.Fatalf("enable request delivery policy: %v", err)
	}
}

func (f *cardDeliveryFixture) readCard(cardID string) domain.RequestCard {
	f.t.Helper()
	val, err := f.store.ReadRequest(f.t.Context(), store.RequestTarget{
		Action: "card", Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardID,
	}, store.RequestQuery{})
	if err != nil {
		f.t.Fatalf("read card %s: %v", cardID, err)
	}
	return val.(domain.RequestCard)
}

func assertCardMRDeliveryRefusalAndFirstPublish(
	t *testing.T, f *cardDeliveryFixture, delSvc *app.RevisionDeliveryService,
	recipient *recordingTestRecipient, cardA domain.RequestCard, revA string,
) domain.CardDelivery {
	t.Helper()
	ctx := t.Context()
	if cardA.State != "pull_request" {
		t.Fatalf("expected A in pull_request before publication, got %q", cardA.State)
	}
	readA := f.readCard(cardA.ID)
	if readA.ResultState == nil || readA.ResultState.PublicationState != domain.CardPublicationStateAwaitingPublishApproval {
		t.Fatalf("expected A awaiting_publish_approval, got %+v", readA.ResultState)
	}
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revA,
	}); err == nil {
		t.Fatal("expected DeliverCard refusal when create_pull_request is disallowed")
	}
	if recipient.count() != 0 {
		t.Fatalf("expected 0 target calls on policy refusal, got %d", recipient.count())
	}
	if _, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{Verification: "v", Summary: "s"}); err == nil {
		t.Fatal("expected close rejection while MR cards remain unpublished/unfinished")
	}
	f.enableCreatePRPolicy()
	keyA := uuid.NewV4().String()
	delA, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: keyA, Action: domain.DeliveryActionCreatePullRequest, Revision: revA,
	})
	if err != nil {
		t.Fatalf("DeliverCard A: %v", err)
	}
	if delA.State != domain.RevisionDeliveryStateSucceeded || delA.CardID != cardA.ID || delA.ResultVersion != 1 {
		t.Fatalf("unexpected delivery A: %+v", delA)
	}
	readA = f.readCard(cardA.ID)
	if readA.State != "done" || readA.ResultState == nil ||
		readA.ResultState.PublicationState != domain.CardPublicationStatePublished ||
		readA.ResultState.PublicationRef != delA.ExternalRef {
		t.Fatalf("expected A done+published after MR creation, got state=%s result_state=%+v", readA.State, readA.ResultState)
	}
	replayA, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: keyA, Action: domain.DeliveryActionCreatePullRequest, Revision: revA,
	})
	if err != nil || replayA.ID != delA.ID || recipient.count() != 1 {
		t.Fatalf("expected idempotent replay of delivery A with 1 call, got %+v calls=%d err=%v", replayA, recipient.count(), err)
	}
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revA,
	}); err == nil {
		t.Fatal("expected duplicate create_pull_request with new idempotency key to be rejected")
	}
	return delA
}

func assertDependentCardMRsAndClose(
	t *testing.T, f *cardDeliveryFixture, delSvc *app.RevisionDeliveryService,
	cardA, cardB, cardC domain.RequestCard, revB, revC string, delA domain.CardDelivery,
) {
	t.Helper()
	ctx := t.Context()
	diffA, err := f.workspaces.InspectCardDiffPatch(ctx, f.requestID, cardA.ID, "task")
	if err != nil || !strings.Contains(diffA.Patch, "fix_a.txt") || strings.Contains(diffA.Patch, "feat_b.txt") {
		t.Fatalf("expected isolated diff for A without B, got err=%v patch=%q", err, diffA.Patch)
	}
	diffB, err := f.workspaces.InspectCardDiffPatch(ctx, f.requestID, cardB.ID, "task")
	if err != nil || !strings.Contains(diffB.Patch, "feat_b.txt") || strings.Contains(diffB.Patch, "fix_a.txt") {
		t.Fatalf("expected isolated diff for B without A, got err=%v patch=%q", err, diffB.Patch)
	}
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardC.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revC, TargetBranch: "main",
	}); err == nil {
		t.Fatal("expected dependent MR C targeting main while upstream MR B is unpublished to be rejected")
	}
	delC, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardC.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revC,
	})
	if err != nil || delC.TargetBranch != "artel/task/"+cardB.ID {
		t.Fatalf("DeliverCard C target mismatch: del=%+v err=%v", delC, err)
	}
	delB, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardB.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revB,
	})
	if err != nil || delA.ExternalRef == delB.ExternalRef || delA.Branch == delB.Branch {
		t.Fatalf("expected distinct MR bindings and branches for A vs B: A=%+v B=%+v err=%v", delA, delB, err)
	}
	cA, cB, cC := f.readCard(cardA.ID), f.readCard(cardB.ID), f.readCard(cardC.ID)
	closeRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{
		Verification: "A, B, and C MRs verified and published",
		Summary:      "All three MRs published cleanly",
		CardVersions: []string{
			cA.ID + "@" + itoa64(cA.Version),
			cB.ID + "@" + itoa64(cB.Version),
			cC.ID + "@" + itoa64(cC.Version),
		},
	})
	if err != nil {
		t.Fatalf("close request after all card MRs published: %v", err)
	}
	var closed domain.Request
	if err := json.Unmarshal(closeRes.Body, &closed); err != nil {
		t.Fatal(err)
	}
	if closed.State != "done" || closed.TaskProgress == nil || closed.TaskProgress.Completed != 3 || closed.TaskProgress.Remaining != 0 {
		t.Fatalf("unexpected closed request: %+v", closed)
	}
}

func TestTaskResultV1CardDeliveryPolicyRefusalAndIndependentMRs(t *testing.T) {
	f := setupTaskResultMRFixture(t, "Deliver two independent MR fixes plus one dependent MR")
	cardA := f.addMRCard("Task A MR", nil)
	cardB := f.addMRCard("Task B MR", nil)
	cardC := f.addMRCard("Task C dependent MR", []string{cardB.ID})

	cardA, revA := f.commitAndAcceptMRCard(cardA, "fix_a.txt", "fix A\n")
	recipient := &recordingTestRecipient{}
	delSvc := app.NewRevisionDeliveryService(f.store, f.workspaces, recipient)
	delA := assertCardMRDeliveryRefusalAndFirstPublish(t, f, delSvc, recipient, cardA, revA)
	cardB, revB := f.commitAndAcceptMRCard(cardB, "feat_b.txt", "feat B\n")
	cardC, revC := f.commitAndAcceptMRCard(cardC, "ext_c.txt", "ext C\n")
	assertDependentCardMRsAndClose(t, f, delSvc, cardA, cardB, cardC, revB, revC, delA)
}

func doOwnerCardDeliveryHTTP(t *testing.T, srvURL, token, method, path, key string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, srvURL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func assertLostResponseFencingAndNotAppliedResolveHTTP(
	t *testing.T, f *cardDeliveryFixture, srvURL, ownerToken, basePath, cardID, revA string, recipient *recordingTestRecipient,
) {
	t.Helper()
	key1 := uuid.NewV4().String()
	status, body := doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "POST", basePath, key1, map[string]any{
		"action": domain.DeliveryActionCreatePullRequest, "revision": revA,
	})
	if status != 200 {
		t.Fatalf("expected 200 with durable unknown delivery, got %d: %s", status, body)
	}
	var del1 domain.CardDelivery
	if err := json.Unmarshal(body, &del1); err != nil {
		t.Fatal(err)
	}
	if del1.State != domain.RevisionDeliveryStateUnknown || del1.UnknownReason != domain.RevisionDeliveryUnknownResponseLost {
		t.Fatalf("expected unknown/response_lost delivery, got %+v", del1)
	}
	readA := f.readCard(cardID)
	if readA.State != "pull_request" || readA.ResultState == nil || readA.ResultState.PublicationState != domain.CardPublicationStateUnknown {
		t.Fatalf("expected card in pull_request/unknown, got state=%s rs=%+v", readA.State, readA.ResultState)
	}
	status, _ = doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "POST", basePath, key1, map[string]any{
		"action": domain.DeliveryActionCreatePullRequest, "revision": revA,
	})
	if status != 200 || recipient.count() != 1 {
		t.Fatalf("expected idempotent replay with 1 call, got status=%d calls=%d", status, recipient.count())
	}
	status, _ = doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "POST", basePath, uuid.NewV4().String(), map[string]any{
		"action": domain.DeliveryActionCreatePullRequest, "revision": revA,
	})
	if status != 409 || recipient.count() != 1 {
		t.Fatalf("expected 409 conflict while unknown delivery open, got status=%d calls=%d", status, recipient.count())
	}
	assertRecoverAndResolveNotAppliedHTTP(t, f, srvURL, ownerToken, basePath, cardID, del1)
}

func assertRecoverAndResolveNotAppliedHTTP(
	t *testing.T, f *cardDeliveryFixture, srvURL, ownerToken, basePath, cardID string, del1 domain.CardDelivery,
) {
	t.Helper()
	if err := f.store.RecoverRevisionDeliveries(t.Context()); err != nil {
		t.Fatalf("RecoverRevisionDeliveries: %v", err)
	}
	status, body := doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "GET", basePath+"/"+del1.ID, "", nil)
	if status != 200 {
		t.Fatalf("GET card delivery detail failed: %d %s", status, body)
	}
	var detail domain.CardDeliveryDetail
	if err := json.Unmarshal(body, &detail); err != nil || detail.Recovery == nil || detail.Delivery.State != domain.RevisionDeliveryStateUnknown || len(detail.Attempts) != 1 {
		t.Fatalf("expected recovery guide + 1 attempt, got %+v err=%v", detail, err)
	}
	status, body = doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "POST", basePath+"/"+del1.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"expected_version": del1.Version,
		"resolution":       domain.RevisionDeliveryResolveConfirmNotApplied,
		"reason":           "verified no MR created on remote",
	})
	if status != 200 {
		t.Fatalf("resolve confirm_not_applied failed: %d %s", status, body)
	}
	readA := f.readCard(cardID)
	if readA.State != "pull_request" || readA.ResultState.PublicationState != domain.CardPublicationStateNotApplied {
		t.Fatalf("expected pull_request/not_applied after confirm_not_applied, got %+v", readA)
	}
}

func assertCrashRecoveryAndConfirmSucceededHTTP(
	t *testing.T, f *cardDeliveryFixture, srvURL, ownerToken, basePath, cardID, revA string,
) {
	t.Helper()
	ctx := t.Context()
	cardWS, _, err := f.store.CardWorkspace(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := f.store.BeginCardDelivery(ctx, store.BeginCardDeliveryInput{
		RequestID: f.requestID, CardID: cardID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, ExpectedRevision: revA, ExpectedWorkspace: cardWS,
	})
	if err != nil {
		t.Fatalf("BeginCardDelivery crash simulation: %v", err)
	}
	if err := f.store.RecoverRevisionDeliveries(ctx); err != nil {
		t.Fatalf("RecoverRevisionDeliveries after crash: %v", err)
	}
	det2, err := f.store.CardDeliveryDetail(ctx, f.requestID, cardID, claimed.Delivery.ID)
	if err != nil || det2.Delivery.State != domain.RevisionDeliveryStateUnknown || det2.Delivery.UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart {
		t.Fatalf("expected recovered unknown/daemon_restart, got %+v err=%v", det2.Delivery, err)
	}
	status, body := doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "POST", basePath+"/"+det2.Delivery.ID+"/resolve", uuid.NewV4().String(), map[string]any{
		"expected_version": det2.Delivery.Version,
		"resolution":       domain.RevisionDeliveryResolveConfirmSucceeded,
		"reason":           "verified MR !42 exists on remote",
		"external_ref":     "mr/42",
	})
	if status != 200 {
		t.Fatalf("resolve confirm_succeeded failed: %d %s", status, body)
	}
	readA := f.readCard(cardID)
	if readA.State != "done" || readA.ResultState == nil ||
		readA.ResultState.PublicationState != domain.CardPublicationStatePublished ||
		readA.ResultState.PublicationRef != "mr/42" {
		t.Fatalf("expected card done/published(mr/42) after confirm_succeeded, got state=%s rs=%+v", readA.State, readA.ResultState)
	}
	status, body = doOwnerCardDeliveryHTTP(t, srvURL, ownerToken, "GET", basePath, "", nil)
	if status != 200 {
		t.Fatalf("GET list card deliveries failed: %d %s", status, body)
	}
	var page store.CardDeliveryPage
	if err := json.Unmarshal(body, &page); err != nil || len(page.Items) != 2 ||
		page.Items[0].State != domain.RevisionDeliveryStateNotApplied ||
		page.Items[1].State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("unexpected delivery history page: %+v err=%v", page, err)
	}
}

func TestTaskResultV1CardDeliveryLostResponseRestartAndResolveOverHTTP(t *testing.T) {
	ctx := t.Context()
	f := setupTaskResultMRFixture(t, "Verify lost-response unknown fencing, restart recovery, and owner resolution")
	cardA := f.addMRCard("Task A MR recovery", nil)
	cardA, revA := f.commitAndAcceptMRCard(cardA, "fix_recover.txt", "recover\n")
	f.enableCreatePRPolicy()

	recipient := &recordingTestRecipient{
		hook: func(context.Context, app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			return app.DeliveryTargetReceipt{}, app.ErrDeliveryResponseLost
		},
	}
	delSvc := app.NewRevisionDeliveryService(f.store, f.workspaces, recipient)
	ownerToken := strings.Repeat("a", 64)
	h := api.New(ctx, f.store,
		api.WithRequestWorkspaces(f.workspaces),
		api.WithRevisionDelivery(delSvc),
	)
	ts := httptest.NewUnstartedServer(nil)
	addr := ts.Listener.Addr().String()
	ts.Config.Handler = api.Protect(ownerToken, addr, h)
	ts.Start()
	t.Cleanup(ts.Close)

	basePath := "/acp/v1/requests/" + f.requestID + "/cards/" + cardA.ID + "/deliveries"
	assertLostResponseFencingAndNotAppliedResolveHTTP(t, f, ts.URL, ownerToken, basePath, cardA.ID, revA, recipient)
	assertCrashRecoveryAndConfirmSucceededHTTP(t, f, ts.URL, ownerToken, basePath, cardA.ID, revA)
	_ = errors.New
}

func assertInFlightDeliveryGlobalReceiptAndEmptyRef(
	t *testing.T, f *cardDeliveryFixture, cardA domain.RequestCard, revAv1 string,
) {
	t.Helper()
	ctx := t.Context()
	entered := make(chan struct{})
	release := make(chan struct{})
	blockingRecipient := &recordingTestRecipient{
		hook: func(context.Context, app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			close(entered)
			<-release
			return app.DeliveryTargetReceipt{ExternalRef: "", Summary: "missing ref"}, nil
		},
	}
	delSvc := app.NewRevisionDeliveryService(f.store, f.workspaces, blockingRecipient)
	sharedKey := uuid.NewV4().String()
	doneCh := make(chan struct {
		del domain.CardDelivery
		err error
	}, 1)
	go func() {
		d, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
			Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
			IdempotencyKey: sharedKey, Action: domain.DeliveryActionCreatePullRequest, Revision: revAv1,
		})
		doneCh <- struct {
			del domain.CardDelivery
			err error
		}{d, err}
	}()
	<-entered
	if _, foreignErr := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: f.requestID,
	}, sharedKey, store.RequestInput{
		Title: "Foreign collision",
		Spec: &domain.TaskSpec{
			Subject: "x", ExpectedResult: "y", DeliverableKind: domain.DeliverableKindGit,
			DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "z", VerificationMethod: "test",
		},
	}); foreignErr == nil {
		t.Fatal("expected foreign mutation reusing in-flight delivery Idempotency-Key to fail closed")
	}
	close(release)
	res1 := <-doneCh
	var uncertain *app.CardDeliveryUncertainError
	if !errors.As(res1.err, &uncertain) || res1.del.State != domain.RevisionDeliveryStateUnknown || res1.del.UnknownReason != domain.RevisionDeliveryUnknownAmbiguousError {
		t.Fatalf("expected empty external_ref on create_pull_request to fence as unknown/ambiguous_error, got del=%+v err=%v", res1.del, res1.err)
	}
	curA := f.readCard(cardA.ID)
	if _, reworkErr := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: curA.State, ReviewAction: domain.CardReviewActionRework, ExpectedVersion: curA.Version, Reason: "blocked by unknown delivery",
	}); reworkErr == nil {
		t.Fatal("expected rework to fail closed while card has an unresolved unknown delivery")
	}
	if _, err := f.store.ResolveCardDelivery(ctx, f.requestID, cardA.ID, res1.del.ID, uuid.NewV4().String(), store.ResolveRevisionDeliveryInput{
		ExpectedVersion: res1.del.Version, Resolution: domain.RevisionDeliveryResolveConfirmSucceeded, Reason: "empty ref must fail",
	}); err == nil {
		t.Fatal("expected ResolveCardDelivery confirm_succeeded with empty external_ref to fail")
	}
	if _, err := f.store.ResolveCardDelivery(ctx, f.requestID, cardA.ID, res1.del.ID, uuid.NewV4().String(), store.ResolveRevisionDeliveryInput{
		ExpectedVersion: res1.del.Version, Resolution: domain.RevisionDeliveryResolveConfirmSucceeded,
		Reason: "confirmed mr/101", ExternalRef: "mr/101",
	}); err != nil {
		t.Fatalf("resolve A@v1 succeeded: %v", err)
	}
}

func assertReworkAndPublishCardV2(
	t *testing.T, f *cardDeliveryFixture, delSvc *app.RevisionDeliveryService, cardA domain.RequestCard,
) string {
	t.Helper()
	ctx := t.Context()
	curA := f.readCard(cardA.ID)
	reworkRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: curA.Version, Reason: "need v2",
	})
	if err != nil {
		t.Fatalf("rework A after v1 published: %v", err)
	}
	var cardAv2 domain.RequestCard
	_ = json.Unmarshal(reworkRes.Body, &cardAv2)
	cardWS, _, err := f.store.CardWorkspace(ctx, cardA.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cardWS.WorktreePath, "a.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, cardWS.WorktreePath, "add", "a.txt")
	runDeliveryGit(t, cardWS.WorktreePath, "commit", "-m", "A v2")
	revAv2 := runDeliveryGit(t, cardWS.WorktreePath, "rev-parse", "HEAD")
	subRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: cardA.ID, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardAv2.Version, Revision: revAv2, Evidence: "v2 ok",
	})
	if err != nil {
		t.Fatalf("resubmit A@v2: %v", err)
	}
	_ = json.Unmarshal(subRes.Body, &cardAv2)
	if _, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardAv2.Version, Reason: "accept v2",
	}); err != nil {
		t.Fatalf("accept A@v2: %v", err)
	}
	delAv2, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest, Revision: revAv2,
	})
	if err != nil || delAv2.State != domain.RevisionDeliveryStateSucceeded || delAv2.ResultVersion != 2 {
		t.Fatalf("expected publishing A@v2 to succeed cleanly after A@v1, got del=%+v err=%v", delAv2, err)
	}
	return revAv2
}

func assertDependentTargetsMainOnlyAfterUpstreamMerge(
	t *testing.T, f *cardDeliveryFixture, delSvc *app.RevisionDeliveryService, cardA, cardC domain.RequestCard, revAv2 string,
) {
	t.Helper()
	ctx := t.Context()
	curC := f.readCard(cardC.ID)
	cardCWS, _, err := f.store.CardWorkspace(ctx, cardC.ID)
	if err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, cardCWS.WorktreePath, "merge", "--no-edit", revAv2)
	revCv2 := runDeliveryGit(t, cardCWS.WorktreePath, "rev-parse", "HEAD")
	rewC, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardC.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: curC.Version, Reason: "rebase on A@v2",
	})
	if err != nil {
		t.Fatalf("rework invalidated C: %v", err)
	}
	_ = json.Unmarshal(rewC.Body, &curC)
	resubC, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: cardC.ID, RequestID: f.requestID, CardID: cardC.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: curC.Version, Revision: revCv2, Evidence: "c v2 ok",
	})
	if err != nil {
		t.Fatalf("resubmit C@v2: %v", err)
	}
	_ = json.Unmarshal(resubC.Body, &curC)
	if _, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardC.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: curC.Version, Reason: "accept C@v2",
	}); err != nil {
		t.Fatalf("accept C@v2: %v", err)
	}
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionMergeTargetBranch,
		Revision: revAv2, TargetBranch: "main",
	}); err != nil {
		t.Fatalf("merge A@v2 into main: %v", err)
	}
	delCMain, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardC.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revCv2, TargetBranch: "main",
	})
	if err != nil || delCMain.State != domain.RevisionDeliveryStateSucceeded || delCMain.TargetBranch != "main" {
		t.Fatalf("expected C targeting main to succeed after A@v2 merged into main, got del=%+v err=%v", delCMain, err)
	}
}

// Observable failure (Navigator Findings #1, #2, #3):
//  1. Publishing v1 then reworking to v2 and publishing v2 must not deadlock on
//     card_deliveries uniqueness; rework while an unknown delivery is open must
//     fail closed; stale v1 resolution must never mark v2 published/done.
//  2. Global mutation_receipts must be reserved before calling the external
//     target so foreign mutations cannot hijack the same Idempotency-Key.
//  3. Empty external_ref on create_pull_request must fence as unknown (and fail
//     validation on confirm_succeeded), and published-but-unmerged upstream B
//     must keep blocking dependent C from targeting main until B is merged.
func TestTaskResultV1CardDeliveryV2ReworkFencesGlobalReceiptAndMergeGate(t *testing.T) {
	ctx := t.Context()
	f := setupTaskResultMRFixture(t, "Verify v2 publish, global receipt fence, empty ref, and merge gate")
	allow := true
	if _, err := f.store.SetProjectDeliveryPolicy(ctx, f.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow, MergeTargetBranch: &allow, Release: &allow,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetRequestDeliveryPolicy(ctx, f.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow, MergeTargetBranch: &allow, Release: &allow,
	}); err != nil {
		t.Fatal(err)
	}

	cardA := f.addMRCard("Task A v1->v2", nil)
	cardC := f.addMRCard("Task C depends on A", []string{cardA.ID})
	cardA, revAv1 := f.commitAndAcceptMRCard(cardA, "a.txt", "v1\n")
	cardC, revC := f.commitAndAcceptMRCard(cardC, "c.txt", "c1\n")

	assertInFlightDeliveryGlobalReceiptAndEmptyRef(t, f, cardA, revAv1)

	delSvcOK := app.NewRevisionDeliveryService(f.store, f.workspaces, &recordingTestRecipient{})
	if _, err := delSvcOK.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardC.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revC, TargetBranch: "main",
	}); err == nil {
		t.Fatal("expected dependent C targeting main to be rejected while upstream A is only published, not merged")
	}
	if _, err := delSvcOK.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardC.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revC, TargetBranch: "bad..branch",
	}); err == nil {
		t.Fatal("expected invalid target_branch name to be rejected")
	}

	revAv2 := assertReworkAndPublishCardV2(t, f, delSvcOK, cardA)
	assertDependentTargetsMainOnlyAfterUpstreamMerge(t, f, delSvcOK, cardA, cardC, revAv2)
}

func setupCheckedAcceptedMRCardForPreservation(t *testing.T, f *cardDeliveryFixture) (domain.RequestCard, string) {
	t.Helper()
	ctx := t.Context()
	allow := true
	if _, err := f.store.SetProjectDeliveryPolicy(ctx, f.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow, MergeTargetBranch: &allow, Release: &allow,
	}); err != nil {
		t.Fatal(err)
	}
	checks := []domain.AcceptanceCheckSpec{{
		ID: "unit", Kind: domain.AcceptanceCheckKindIntegration,
		Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit",
	}}
	if _, err := app.New(f.store).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+f.projectID, app.Command{
		Action: app.EditProject, ProjectID: f.projectID, ExpectedVersion: 1, AcceptanceChecks: &checks,
	}); err != nil {
		t.Fatalf("configure project acceptance_checks: %v", err)
	}
	req2Res, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: f.projectID, Goal: "Pinned checks MR preservation",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatalf("create request with acceptance checks: %v", err)
	}
	var req2 domain.Request
	_ = json.Unmarshal(req2Res.Body, &req2)
	f.requestID = req2.ID
	if _, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatalf("start request2: %v", err)
	}
	if _, err := f.store.SetRequestDeliveryPolicy(ctx, f.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allow, CreatePullRequest: &allow, MergeTargetBranch: &allow, Release: &allow,
	}); err != nil {
		t.Fatal(err)
	}
	return commitPassCheckAndAcceptMRCard(t, f)
}

func commitPassCheckAndAcceptMRCard(t *testing.T, f *cardDeliveryFixture) (domain.RequestCard, string) {
	t.Helper()
	ctx := t.Context()
	cardA := f.addMRCard("Task A MR preservation", nil)
	devRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: cardA.ID, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: cardA.Version})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(devRes.Body, &cardA)
	cardWS, found, err := f.store.CardWorkspace(ctx, cardA.ID)
	if err != nil || !found {
		t.Fatalf("CardWorkspace(A): found=%v err=%v", found, err)
	}
	if err := os.WriteFile(filepath.Join(cardWS.WorktreePath, "mr_keep.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, cardWS.WorktreePath, "add", "mr_keep.txt")
	runDeliveryGit(t, cardWS.WorktreePath, "commit", "-m", "implement mr_keep")
	revA := runDeliveryGit(t, cardWS.WorktreePath, "rev-parse", "HEAD")
	revRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: cardA.ID, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: revA, Evidence: "verified"})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(revRes.Body, &cardA)
	if _, err := f.store.MutateRequestVerified(ctx, store.RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{Revision: revA, ExpectedResultVersion: 1}, &store.RequestCommitGuard{
		AcceptancePolicy: &store.AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}},
	}); err != nil {
		t.Fatalf("queue unit check for A: %v", err)
	}
	var chk *store.ClaimedAcceptanceCheck
	for range 4 {
		w, cErr := f.store.ClaimProjectWork(ctx, f.projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 2})
		if cErr != nil || w == nil {
			break
		}
		if w.AcceptanceCheck != nil {
			chk = w.AcceptanceCheck
			break
		}
		if w.Assignment != nil {
			_ = f.store.StartACPPrompt(ctx, w.Assignment, "s", "k")
			_ = f.store.FinishACP(ctx, w.Assignment, "")
		}
	}
	if chk == nil {
		t.Fatal("expected claimed acceptance check for A")
	}
	zero := 0
	if _, err := f.store.FinishCardAcceptanceCheck(ctx, chk, store.AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "unit ok", ExitCode: &zero,
	}); err != nil {
		t.Fatalf("finish check passed: %v", err)
	}
	accRes, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "verified",
	})
	if err != nil {
		t.Fatalf("accept A after passed check: %v", err)
	}
	_ = json.Unmarshal(accRes.Body, &cardA)
	return cardA, revA
}

func assertPublishedMRSurvivesLatePushAndUnknownMerge(t *testing.T, f *cardDeliveryFixture, delSvc *app.RevisionDeliveryService, cardA domain.RequestCard, revA string) {
	t.Helper()
	ctx := t.Context()
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch, Revision: revA,
	}); err != nil {
		t.Fatalf("late publish_branch A: %v", err)
	}
	afterPush := f.readCard(cardA.ID)
	if afterPush.ResultState == nil || afterPush.ResultState.PublicationState != domain.CardPublicationStatePublished || afterPush.ResultState.PublicationRef != "mr/202" {
		t.Fatalf("late publish_branch clobbered published MR state/ref: %+v", afterPush.ResultState)
	}
	lostMergeSvc := app.NewRevisionDeliveryService(f.store, f.workspaces, &recordingTestRecipient{
		hook: func(context.Context, app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			return app.DeliveryTargetReceipt{}, app.ErrDeliveryResponseLost
		},
	})
	mergeDel, mergeErr := lostMergeSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionMergeTargetBranch,
		Revision: revA, TargetBranch: "main",
	})
	var uncertain *app.CardDeliveryUncertainError
	if !errors.As(mergeErr, &uncertain) || mergeDel.State != domain.RevisionDeliveryStateUnknown {
		t.Fatalf("expected unknown merge delivery, got del=%+v err=%v", mergeDel, mergeErr)
	}
	afterMergeUnknown := f.readCard(cardA.ID)
	if afterMergeUnknown.ResultState == nil || afterMergeUnknown.ResultState.PublicationState != domain.CardPublicationStatePublished || afterMergeUnknown.ResultState.PublicationRef != "mr/202" {
		t.Fatalf("unknown merge clobbered published MR state/ref: %+v", afterMergeUnknown.ResultState)
	}
	if _, err := f.store.ResolveCardDelivery(ctx, f.requestID, cardA.ID, mergeDel.ID, uuid.NewV4().String(), store.ResolveRevisionDeliveryInput{
		ExpectedVersion: mergeDel.Version, Resolution: domain.RevisionDeliveryResolveConfirmNotApplied, Reason: "merge did not apply",
	}); err != nil {
		t.Fatalf("resolve merge not_applied: %v", err)
	}
	afterResolve := f.readCard(cardA.ID)
	if afterResolve.ResultState == nil || afterResolve.ResultState.PublicationState != domain.CardPublicationStatePublished || afterResolve.ResultState.PublicationRef != "mr/202" {
		t.Fatalf("not_applied merge resolution clobbered published MR state/ref: %+v", afterResolve.ResultState)
	}
	if _, err := f.workspaces.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: f.requestID,
	}, uuid.NewV4().String(), store.RequestInput{
		Verification: "MR published and verified", Summary: "Closed with published MR preserved", Revision: revA,
	}); err != nil {
		t.Fatalf("expected close to succeed with preserved published MR: %v", err)
	}
}

// Observable failure (Navigator e33a3d4 Findings #1 & #2 + Revmux #29/#40/#47):
//  1. Re-running card-run-checks on an already-accepted card must fail closed
//     for being already accepted (with real project acceptance_checks configured),
//     DeliverCard must re-verify active gates & optional ExpectedResultVersion CAS
//     (refusing with 0 target calls), and bare release without a prior MR must
//     never forge publication_state=published.
//  2. After create_pull_request succeeds (published, mr/202), subsequent
//     publish_branch success or merge_target_branch unknown/not_applied must
//     NEVER erase publication_state=published or publication_ref, keeping close ready.
func TestTaskResultV1PublishedMRPreservedAcrossLaterActionsAndAcceptedCheckFence(t *testing.T) {
	ctx := t.Context()
	f := setupTaskResultMRFixture(t, "Verify accepted check fence and MR publication preservation across later delivery actions")
	cardA, revA := setupCheckedAcceptedMRCardForPreservation(t, f)

	// 1) Re-running card-run-checks on an already-accepted card MUST be rejected specifically for being accepted!
	if _, err := f.store.MutateRequestVerified(ctx, store.RequestTarget{
		Action: "card-run-checks", Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{Revision: revA}, &store.RequestCommitGuard{
		AcceptancePolicy: &store.AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}},
	}); err == nil || !strings.Contains(err.Error(), "already accepted") {
		t.Fatalf("expected card-run-checks on already-accepted card to fail with 'already accepted', got %v", err)
	}

	// 1b) Mismatched ExpectedResultVersion CAS MUST fail closed with 0 target calls!
	okRecipient := &recordingTestRecipient{
		hook: func(_ context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			if req.Action == domain.DeliveryActionCreatePullRequest {
				return app.DeliveryTargetReceipt{ExternalRef: "mr/202", Summary: "MR 202"}, nil
			}
			return app.DeliveryTargetReceipt{ExternalRef: "refs/heads/" + req.Branch, Summary: "ok"}, nil
		},
	}
	delSvc := app.NewRevisionDeliveryService(f.store, f.workspaces, okRecipient)
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revA, ExpectedResultVersion: 99,
	}); err == nil || okRecipient.count() != 0 {
		t.Fatalf("expected mismatched ExpectedResultVersion to fail closed with 0 target calls, calls=%d err=%v", okRecipient.count(), err)
	}

	// 1c) Bare non-MR delivery (release) without a prior succeeded create_pull_request MUST preserve
	// exact PublicationState (pending_publish, NOT stuck at publishing or forged to published) AND
	// emit a schema-valid card_delivery_updated event that passes ev.Validate()!
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionRelease,
		Revision: revA, ExpectedResultVersion: 1,
	}); err != nil {
		t.Fatalf("bare release A: %v", err)
	}
	afterBareRelease := f.readCard(cardA.ID)
	if afterBareRelease.State != "pull_request" || afterBareRelease.ResultState == nil ||
		afterBareRelease.ResultState.PublicationState != domain.CardPublicationStatePendingPublish {
		t.Fatalf("bare release without MR corrupted state (expected pull_request/pending_publish): state=%q rs=%+v", afterBareRelease.State, afterBareRelease.ResultState)
	}
	evPage, err := f.store.RequestEvents(ctx, store.RequestEventQuery{RequestID: f.requestID})
	if err != nil || len(evPage.Events) == 0 {
		t.Fatalf("read events after bare release: page=%+v err=%v", evPage, err)
	}
	foundDeliveryEv := false
	for _, ev := range evPage.Events {
		if err := ev.Validate(); err != nil {
			t.Fatalf("recorded event seq=%d kind=%s failed Validate(): %v (ev=%+v)", ev.Seq, ev.Kind, err, ev)
		}
		if ev.Kind == domain.RequestEventCardDeliveryUpdated && ev.CardID == cardA.ID {
			foundDeliveryEv = true
			if ev.PublicationState != domain.CardPublicationStatePendingPublish {
				t.Fatalf("expected card_delivery_updated publication_state=pending_publish, got %q", ev.PublicationState)
			}
		}
	}
	if !foundDeliveryEv {
		t.Fatalf("expected valid card_delivery_updated event after bare release, got %+v", evPage.Events)
	}

	// 2) Publish MR -> published (mr/202) with ExpectedResultVersion=1 and confirm preservation across late actions!
	if _, err := delSvc.DeliverCard(ctx, app.DeliverCardInput{
		Actor: domain.RequestOwner, RequestID: f.requestID, CardID: cardA.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		Revision: revA, ExpectedResultVersion: 1,
	}); err != nil {
		t.Fatalf("create_pull_request A: %v", err)
	}
	assertPublishedMRSurvivesLatePushAndUnknownMerge(t, f, delSvc, cardA, revA)
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
