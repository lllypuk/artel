package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// recordingTestRecipient is a test-only DeliveryTarget that records every call
// reaching the boundary and can simulate lost responses or mid-call crashes.
type recordingTestRecipient struct {
	mu    sync.Mutex
	calls []app.DeliveryTargetRequest
	hook  func(ctx context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error)
}

func (r *recordingTestRecipient) Deliver(ctx context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	return app.DeliveryTargetReceipt{
		ExternalRef: string(req.Action) + ":" + req.VerifiedRevision[:12],
		Summary:     "applied on test recipient",
	}, nil
}

func (r *recordingTestRecipient) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recordingTestRecipient) snapshot() []app.DeliveryTargetRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func isolatedGitEnv(t *testing.T) []string {
	t.Helper()
	gitHome := t.TempDir()
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + gitHome,
		"XDG_CONFIG_HOME=" + filepath.Join(gitHome, "config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel-test@example.invalid",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel-test@example.invalid",
	}
}

func runDeliveryGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Test helper invokes git with fixed arguments against temporary test repositories.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv(t)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initDeliveryGitRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repo, "add", "README.md")
	runDeliveryGit(t, repo, "commit", "-m", "initial commit")
	return repo
}

type deliveryTestEnv struct {
	dataDir     string
	dbPath      string
	repoDir     string
	store       *store.Store
	workspaces  *app.RequestWorkspaces
	projectID   string
	requestID   string
	cardID      string
	verifiedRev string
	worktreeDir string
}

func setupVerifiedClosedRequest(t *testing.T, goal string) *deliveryTestEnv {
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
		Name:     ptr("DeliveryPilot"),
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
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}

	startRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start request: %v", err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		t.Fatal(err)
	}
	if started.Workspace == nil || started.Workspace.Path == "" {
		t.Fatalf("expected ready workspace after start, got %+v", started)
	}

	cardRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Add feature"})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("dev start: %v", err)
	}

	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "feature.txt"), []byte("verified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, started.Workspace.Path, "add", "feature.txt")
	runDeliveryGit(t, started.Workspace.Path, "commit", "-m", "implement verified change")
	verifiedRev := runDeliveryGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: verifiedRev}); err != nil {
		t.Fatalf("dev submit: %v", err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified locally"}); err != nil {
		t.Fatalf("coord accept: %v", err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     verifiedRev,
		Verification: "all local tests passed",
		Summary:      "Implemented verified local revision.",
	}); err != nil {
		t.Fatalf("close request: %v", err)
	}

	return &deliveryTestEnv{
		dataDir:     dataDir,
		dbPath:      dbPath,
		repoDir:     repoDir,
		store:       s,
		workspaces:  ws,
		projectID:   proj.ID,
		requestID:   req.ID,
		cardID:      card.ID,
		verifiedRev: verifiedRev,
		worktreeDir: started.Workspace.Path,
	}
}

func boolPtr(v bool) *bool { return &v }

func assertDeliverError(t *testing.T, svc *app.RevisionDeliveryService, in app.DeliverRevisionInput, wantCode string) {
	t.Helper()
	if in.IdempotencyKey == "" {
		in.IdempotencyKey = uuid.NewV4().String()
	}
	_, err := svc.Deliver(t.Context(), in)
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("deliver actor=%s action=%s: expected %s, got %v", in.Actor, in.Action, wantCode, err)
	}
}

func TestRevisionDeliveryPolicyBoundariesAndTestRecipient(t *testing.T) {
	env := setupVerifiedClosedRequest(t, "Please git push, create PR, merge to main and publish release v1.0!")
	recipient := &recordingTestRecipient{}
	deliverySvc := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient)

	// 1. Default local-only policy blocks all 4 actions with ZERO recipient calls.
	for _, action := range domain.AllDeliveryActions() {
		assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
			Actor: domain.RequestOwner, RequestID: env.requestID, Action: action, Revision: env.verifiedRev,
		}, "forbidden")
	}
	if recipient.count() != 0 {
		t.Fatalf("expected 0 recipient calls under default local-only policy, got %d", recipient.count())
	}

	// 2. Owner enables publish_branch and create_pull_request; request narrows create_pull_request=false.
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), env.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Agents cannot execute delivery -> forbidden, 0 calls.
	for _, actor := range []string{domain.Coordinator, env.cardID} {
		assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
			Actor: actor, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
		}, "forbidden")
	}
	// 4. Narrowed/disallowed actions make ZERO recipient calls.
	for _, action := range []domain.DeliveryAction{
		domain.DeliveryActionCreatePullRequest, domain.DeliveryActionMergeTargetBranch, domain.DeliveryActionRelease,
	} {
		assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
			Actor: domain.RequestOwner, RequestID: env.requestID, Action: action, Revision: env.verifiedRev,
		}, "forbidden")
	}
	if recipient.count() != 0 {
		t.Fatalf("expected 0 recipient calls for unauthorized/disallowed actions, got %d", recipient.count())
	}

	// 5. Allowed publish_branch succeeds once with exact verified revision binding.
	rec, err := deliverySvc.Deliver(t.Context(), app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	})
	if err != nil {
		t.Fatalf("allowed publish_branch failed: %v", err)
	}
	wantBranch := store.RequestWorkspaceBranchPrefix + env.requestID
	if rec.State != domain.RevisionDeliveryStateSucceeded || rec.VerifiedRevision != env.verifiedRev || rec.Branch != wantBranch {
		t.Fatalf("unexpected succeeded delivery record: %+v", rec)
	}
	if recipient.count() != 1 || recipient.snapshot()[0].VerifiedRevision != env.verifiedRev || recipient.snapshot()[0].Branch != wantBranch {
		t.Fatalf("unexpected target calls: %+v", recipient.snapshot())
	}

	// 6. Repeating publish_branch after success is blocked with ZERO duplicate calls.
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("duplicate delivery must not invoke recipient again; count=%d", recipient.count())
	}
}

func TestRevisionDeliveryRevocationAndTamperRefuseWithZeroCalls(t *testing.T) {
	env := setupVerifiedClosedRequest(t, "Verify revocation and tamper protection")
	recipient := &recordingTestRecipient{}
	deliverySvc := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient)

	// Enable publish_branch & create_pull_request on project, record explicit
	// publish_branch=true on request, then revoke publish_branch on project.
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     boolPtr(true),
		CreatePullRequest: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), env.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0,
		PublishBranch:   boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1,
		PublishBranch:   boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}

	// Stale request permission must NOT expand revoked project policy -> 0 calls.
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	}, "forbidden")
	if recipient.count() != 0 {
		t.Fatalf("revoked policy must make 0 recipient calls, got %d", recipient.count())
	}

	// Wrong revision SHA for allowed create_pull_request -> conflict, 0 calls.
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionCreatePullRequest, Revision: strings.Repeat("a", 40),
	}, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("substituted SHA must make 0 recipient calls, got %d", recipient.count())
	}

	// Tamper with the live worktree branch by adding an unverified commit AFTER close!
	if err := os.WriteFile(filepath.Join(env.worktreeDir, "tampered.txt"), []byte("unverified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, env.worktreeDir, "add", "tampered.txt")
	runDeliveryGit(t, env.worktreeDir, "commit", "-m", "unverified post-close tamper commit")

	// Even when caller passes the original verifiedRev, live Git verification
	// detects branch substitution and refuses BEFORE calling recipient -> 0 calls!
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionCreatePullRequest, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("post-close tampered branch must make 0 recipient calls, got %d", recipient.count())
	}
}

func TestRevisionDeliveryLostResponseAndRestartPreventDuplicates(t *testing.T) {
	env := setupVerifiedClosedRequest(t, "Verify lost response and restart deduplication")
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}

	recipient := &recordingTestRecipient{
		hook: func(_ context.Context, _ app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			return app.DeliveryTargetReceipt{}, app.ErrDeliveryResponseLost
		},
	}
	pubKey := uuid.NewV4().String()
	rec, err := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient).Deliver(t.Context(), app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, IdempotencyKey: pubKey, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	})
	var uncertain *app.DeliveryUncertainError
	if !errors.As(err, &uncertain) || rec.State != domain.RevisionDeliveryStateUnknown || rec.UnknownReason != domain.RevisionDeliveryUnknownResponseLost {
		t.Fatalf("expected unknown/response_lost error, got rec=%+v err=%v", rec, err)
	}

	// Simulate abrupt crash mid-flight on create_pull_request BEFORE FinishRevisionDelivery.
	prRecipient := &recordingTestRecipient{
		hook: func(_ context.Context, _ app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			_ = env.store.Close()
			return app.DeliveryTargetReceipt{ExternalRef: "pr-42"}, nil
		},
	}
	prKey := uuid.NewV4().String()
	_, _ = app.NewRevisionDeliveryService(env.store, env.workspaces, prRecipient).Deliver(t.Context(), app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, IdempotencyKey: prKey, Action: domain.DeliveryActionCreatePullRequest, Revision: env.verifiedRev,
	})
	if recipient.count() != 1 || prRecipient.count() != 1 {
		t.Fatalf("expected 1 call each before restart, got pub=%d pr=%d", recipient.count(), prRecipient.count())
	}

	restartedStore, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatalf("reopen store after restart: %v", err)
	}
	defer func() { _ = restartedStore.Close() }()
	if err := restartedStore.RecoverACP(t.Context()); err != nil {
		t.Fatalf("RecoverACP after restart: %v", err)
	}
	restartedWS := app.NewRequestWorkspaces(restartedStore, env.dataDir)
	restartedSvc := app.NewRevisionDeliveryService(restartedStore, restartedWS, recipient)
	restartedPRSvc := app.NewRevisionDeliveryService(restartedStore, restartedWS, prRecipient)

	assertDeliverError(t, restartedSvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	}, "conflict")
	assertDeliverError(t, restartedPRSvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionCreatePullRequest, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 1 || prRecipient.count() != 1 {
		t.Fatalf("retries after restart must not duplicate calls; pub=%d pr=%d", recipient.count(), prRecipient.count())
	}

	verifyPostRestartReconciliation(t, restartedStore, restartedSvc, recipient, env)
}

func verifyPostRestartReconciliation(t *testing.T, s *store.Store, svc *app.RevisionDeliveryService, recipient *recordingTestRecipient, env *deliveryTestEnv) {
	t.Helper()
	page, err := s.ListRevisionDeliveries(t.Context(), env.requestID, 0, 10)
	if err != nil || len(page.Deliveries) != 2 {
		t.Fatalf("expected 2 durable deliveries after restart, got %+v err=%v", page, err)
	}
	if page.Deliveries[0].State != domain.RevisionDeliveryStateUnknown || page.Deliveries[0].UnknownReason != domain.RevisionDeliveryUnknownResponseLost ||
		page.Deliveries[1].State != domain.RevisionDeliveryStateUnknown || page.Deliveries[1].UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart {
		t.Fatalf("unexpected delivery states after restart: %+v", page.Deliveries)
	}
	if _, err := s.ResolveRevisionDelivery(t.Context(), env.requestID, page.Deliveries[0].ID, uuid.NewV4().String(), store.ResolveRevisionDeliveryInput{
		ExpectedVersion: page.Deliveries[0].Version,
		Resolution:      domain.RevisionDeliveryResolveConfirmSucceeded,
		Reason:          "Verified branch exists at exact verified revision on test recipient",
		ExternalRef:     "refs/heads/" + store.RequestWorkspaceBranchPrefix + env.requestID,
	}); err != nil {
		t.Fatalf("reconcile confirm_succeeded: %v", err)
	}
	assertDeliverError(t, svc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("expected 0 extra calls after confirm_succeeded, got %d", recipient.count())
	}
}

func TestLocalOnlyModeAndReadinessRemainTruthfulWhenPolicyEnabled(t *testing.T) {
	env := setupVerifiedClosedRequest(t, "Verify readiness stays truthful about local delivery")

	// Owner enables all 4 policy flags on the project.
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   0,
		PublishBranch:     boolPtr(true),
		CreatePullRequest: boolPtr(true),
		MergeTargetBranch: boolPtr(true),
		Release:           boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}

	// Production service has nil external target -> fails closed in local-only mode.
	prodSvc := app.NewRevisionDeliveryService(env.store, env.workspaces, nil)
	if prodSvc.HasExternalTarget() {
		t.Fatal("production service must not report an enabled external target")
	}
	_, err := prodSvc.Deliver(t.Context(), app.DeliverRevisionInput{
		Actor:          domain.RequestOwner,
		RequestID:      env.requestID,
		IdempotencyKey: uuid.NewV4().String(),
		Action:         domain.DeliveryActionPublishBranch,
		Revision:       env.verifiedRev,
	})
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict in local-only mode without external target, got %v", err)
	}

	// Project readiness MUST still truthfully report local_verified_git_revision
	// and disallow external actions because no external delivery executor is active.
	instance, err := env.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadiness(env.store, local.Paths{DataDir: env.dataDir}, instance, false, acp.Config{})
	report, err := readiness.Check(t.Context(), env.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if report.DeliveryBoundary.Scope != domain.RuntimeDeliveryScopeLocal {
		t.Fatalf("readiness must keep local scope, got %+v", report.DeliveryBoundary)
	}
	for _, disallowed := range []string{"git_push", "remote_pull_request", "publish", "deploy", "network_delivery"} {
		if !slices.Contains(report.DeliveryBoundary.Disallowed, disallowed) {
			t.Fatalf("readiness must still report %q disallowed in local pilot, got %+v", disallowed, report.DeliveryBoundary)
		}
	}
}

func TestRevisionDeliverySerializationAgainstConcurrentRevocationAndBranchMove(t *testing.T) {
	env := setupVerifiedClosedRequest(t, "Verify locks held through target dispatch without open SQLite tx")
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	recipient := &recordingTestRecipient{
		hook: func(_ context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			close(entered)
			<-release
			return app.DeliveryTargetReceipt{ExternalRef: "branch:" + req.VerifiedRevision[:12]}, nil
		},
	}
	deliverySvc := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient)

	deliverDone := make(chan error, 1)
	go func() {
		_, err := deliverySvc.Deliver(t.Context(), app.DeliverRevisionInput{
			Actor:          domain.RequestOwner,
			RequestID:      env.requestID,
			IdempotencyKey: uuid.NewV4().String(),
			Action:         domain.DeliveryActionPublishBranch,
			Revision:       env.verifiedRev,
		})
		deliverDone <- err
	}()
	<-entered

	// 1. SQLite must NOT hold an open write transaction while recipient runs.
	page, err := env.store.ListRevisionDeliveries(t.Context(), env.requestID, 0, 10)
	if err != nil || len(page.Deliveries) != 1 || page.Deliveries[0].State != domain.RevisionDeliveryStateInProgress {
		t.Fatalf("expected readable in_progress record during target call, got %+v err=%v", page, err)
	}

	// 2. Concurrent Git branch movement MUST fail because WithLockedTip holds the ref lock.
	if err := os.WriteFile(filepath.Join(env.worktreeDir, "race.txt"), []byte("race\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, env.worktreeDir, "add", "race.txt")
	// #nosec G204 -- Test invokes git commit with fixed args to verify WithLockedTip ref lock.
	raceCommit := exec.CommandContext(t.Context(), "git", "commit", "-m", "concurrent move during delivery")
	raceCommit.Dir = env.worktreeDir
	raceCommit.Env = isolatedGitEnv(t)
	if out, commitErr := raceCommit.CombinedOutput(); commitErr == nil {
		t.Fatalf("expected git commit to fail while WithLockedTip holds ref lock, output=%s", out)
	}

	// 3. Concurrent policy revocation MUST wait until target.Deliver finishes.
	revokeDone := make(chan error, 1)
	go func() {
		_, revErr := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
			ExpectedVersion: 1, CreatePullRequest: boolPtr(false),
		})
		revokeDone <- revErr
	}()
	select {
	case revErr := <-revokeDone:
		t.Fatalf("policy revocation finished while delivery target was still executing (err=%v)", revErr)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-deliverDone; err != nil {
		t.Fatalf("delivery failed: %v", err)
	}
	if err := <-revokeDone; err != nil {
		t.Fatalf("revocation failed after delivery release: %v", err)
	}

	// Subsequent delivery of revoked create_pull_request fails forbidden with 0 calls.
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionCreatePullRequest, Revision: env.verifiedRev,
	}, "forbidden")
	if recipient.count() != 1 {
		t.Fatalf("expected exactly 1 call total, got %d", recipient.count())
	}
}

func TestRevisionDeliverySerializationAgainstProjectArchive(t *testing.T) {
	// Order 1: archiving through app.Service.Execute while publish_branch is in flight
	// waits until target dispatch and outcome persistence finish, then blocks a separate
	// allowed action (create_pull_request) before calling the recipient (0 calls).
	env := setupVerifiedClosedRequest(t, "Verify archive waits for active delivery")
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true), CreatePullRequest: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	recipient := &recordingTestRecipient{
		hook: func(_ context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
			close(entered)
			<-release
			return app.DeliveryTargetReceipt{ExternalRef: "branch:" + req.VerifiedRevision[:12]}, nil
		},
	}
	deliverySvc := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient)
	manualSvc := app.New(env.store)

	deliverDone := make(chan error, 1)
	go func() {
		_, err := deliverySvc.Deliver(t.Context(), app.DeliverRevisionInput{
			Actor: domain.RequestOwner, RequestID: env.requestID, IdempotencyKey: uuid.NewV4().String(),
			Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
		})
		deliverDone <- err
	}()
	<-entered

	// SQLite must remain readable during target I/O (no open write transaction).
	if page, err := env.store.ListRevisionDeliveries(t.Context(), env.requestID, 0, 10); err != nil || len(page.Deliveries) != 1 || page.Deliveries[0].State != domain.RevisionDeliveryStateInProgress {
		t.Fatalf("expected readable in_progress record while target runs, got %+v err=%v", page, err)
	}

	archiveKey := uuid.NewV4().String()
	archiveCmd := app.Command{
		Action: app.EditProject, ProjectID: env.projectID, Archived: boolPtr(true), ExpectedVersion: 1,
	}
	archiveDone := make(chan error, 1)
	go func() {
		_, err := manualSvc.Execute(t.Context(), archiveKey, "PATCH", "/v1/projects/"+env.projectID, archiveCmd)
		archiveDone <- err
	}()
	select {
	case err := <-archiveDone:
		t.Fatalf("project archive completed while delivery target was still executing (err=%v)", err)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-deliverDone; err != nil {
		t.Fatalf("in-flight publish_branch failed: %v", err)
	}
	if err := <-archiveDone; err != nil {
		t.Fatalf("project archive failed after delivery finished: %v", err)
	}

	// Idempotent replay of archive returns archived project cleanly.
	if replay, err := manualSvc.Execute(t.Context(), archiveKey, "PATCH", "/v1/projects/"+env.projectID, archiveCmd); err != nil || replay.Status != 200 {
		t.Fatalf("archive idempotent replay failed: %+v err=%v", replay, err)
	}

	// Separate allowed action (create_pull_request) is now rejected due to archive with 0 calls.
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionCreatePullRequest, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("archived project must reject separate allowed action with 0 extra calls, got %d", recipient.count())
	}

	// Order 2: fresh project archived before any delivery starts rejects publish_branch with 0 calls and 0 rows.
	verifyArchivedProjectBlocksFreshDelivery(t)
}

func verifyArchivedProjectBlocksFreshDelivery(t *testing.T) {
	t.Helper()
	env := setupVerifiedClosedRequest(t, "Verify archived project blocks fresh delivery")
	if _, err := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: boolPtr(true),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+env.projectID, app.Command{
		Action: app.EditProject, ProjectID: env.projectID, Archived: boolPtr(true), ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("archive fresh project: %v", err)
	}

	recipient := &recordingTestRecipient{}
	deliverySvc := app.NewRevisionDeliveryService(env.store, env.workspaces, recipient)
	assertDeliverError(t, deliverySvc, app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: env.requestID, Action: domain.DeliveryActionPublishBranch, Revision: env.verifiedRev,
	}, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("archived project must make 0 recipient calls, got %d", recipient.count())
	}
	if page, err := env.store.ListRevisionDeliveries(t.Context(), env.requestID, 0, 10); err != nil || len(page.Deliveries) != 0 {
		t.Fatalf("archived rejection must persist 0 delivery rows, got %+v err=%v", page, err)
	}
}
