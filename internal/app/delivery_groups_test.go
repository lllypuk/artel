package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// recordingUnitTestRecipient is a test-only DeliveryUnitTarget +
// DeliveryUnitTargetInspector that simulates a remote PR host in memory,
// tracking every dispatched call and every created PR so tests can verify
// zero-duplicate recovery, reconciliation, and policy enforcement.
type recordingUnitTestRecipient struct {
	mu          sync.Mutex
	calls       []app.DeliveryUnitTargetRequest
	created     map[string]app.DeliveryTargetReceipt
	nextPR      int
	deliverHook func(ctx context.Context, req app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error)
	inspectHook func(ctx context.Context, req app.DeliveryUnitLookupRequest) (app.DeliveryUnitLookupResult, error)
}

func newRecordingUnitTestRecipient() *recordingUnitTestRecipient {
	return &recordingUnitTestRecipient{
		created: make(map[string]app.DeliveryTargetReceipt),
	}
}

func recipientKey(action domain.DeliveryAction, targetBranch, deliveryBranch, baseRev, headRev string) string {
	return string(action) + "|" + targetBranch + "|" + deliveryBranch + "|" + baseRev + "|" + headRev
}

func (r *recordingUnitTestRecipient) DeliverUnit(ctx context.Context, req app.DeliveryUnitTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	hook := r.deliverHook
	r.mu.Unlock()

	create := func() app.DeliveryTargetReceipt {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.nextPR++
		ref := fmt.Sprintf("pr:%d", r.nextPR)
		if req.Action != domain.DeliveryActionCreatePullRequest {
			ref = fmt.Sprintf("%s:%d", req.Action, r.nextPR)
		}
		rec := app.DeliveryTargetReceipt{
			ExternalRef: ref,
			Summary:     "applied on test recipient for " + req.UnitKey,
		}
		k := recipientKey(req.Action, req.TargetBranch, req.DeliveryBranch, req.BaseRevision, req.AssembledRevision)
		r.created[k] = rec
		return rec
	}

	if hook != nil {
		return hook(ctx, req, create)
	}
	return create(), nil
}

func (r *recordingUnitTestRecipient) InspectUnitDelivery(ctx context.Context, req app.DeliveryUnitLookupRequest) (app.DeliveryUnitLookupResult, error) {
	r.mu.Lock()
	hook := r.inspectHook
	k := recipientKey(req.Action, req.TargetBranch, req.DeliveryBranch, req.BaseRevision, req.AssembledRevision)
	rec, exists := r.created[k]
	r.mu.Unlock()

	if hook != nil {
		return hook(ctx, req)
	}
	if exists {
		return app.DeliveryUnitLookupResult{
			Status:      app.DeliveryUnitLookupConfirmedApplied,
			ExternalRef: rec.ExternalRef,
			Reason:      "confirmed on test recipient for exact base and assembled revision",
		}, nil
	}
	return app.DeliveryUnitLookupResult{
		Status: app.DeliveryUnitLookupConfirmedNotApplied,
		Reason: "confirmed absent on test recipient",
	}, nil
}

func (r *recordingUnitTestRecipient) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recordingUnitTestRecipient) countForUnit(unitID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c.UnitID == unitID {
			n++
		}
	}
	return n
}

func (r *recordingUnitTestRecipient) snapshot() []app.DeliveryUnitTargetRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

type funcCheckRunner struct {
	fn func(ctx context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error)
}

func (f funcCheckRunner) RunChecks(ctx context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
	return f.fn(ctx, req)
}

type funcReviewRunner struct {
	fn func(ctx context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitReviewOutcome, error)
}

func (f funcReviewRunner) RunReview(ctx context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitReviewOutcome, error) {
	return f.fn(ctx, req)
}

func passingCheckRunner(summary string) app.DeliveryUnitCheckRunner {
	return funcCheckRunner{fn: func(_ context.Context, _ app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
		return app.DeliveryUnitCheckOutcome{Passed: true, Summary: summary}, nil
	}}
}

func passingReviewRunner() app.DeliveryUnitReviewRunner {
	return funcReviewRunner{fn: func(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitReviewOutcome, error) {
		return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "revmux:" + req.AssembledRevision[:12]}, nil
	}}
}

type groupTestEnv struct {
	t          *testing.T
	dataDir    string
	dbPath     string
	repoDir    string
	store      *store.Store
	workspaces *app.RequestWorkspaces
	projectID  string
	reviewMode domain.ReviewMode
}

type closedGroupReq struct {
	requestID   string
	cardID      string
	worktreeDir string
	baseRev     string
	verifiedRev string
}

func setupDeliveryGroupEnv(t *testing.T, reviewMode domain.ReviewMode, seedFiles map[string]string) *groupTestEnv {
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
	if len(seedFiles) > 0 {
		for rel, content := range seedFiles {
			full := filepath.Join(repoDir, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			runDeliveryGit(t, repoDir, "add", "--", rel)
		}
		runDeliveryGit(t, repoDir, "commit", "-m", "seed shared files")
	}

	mode := reviewMode
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:     app.CreateProject,
		Name:       ptr("Epic8aProject"),
		RootPath:   &repoDir,
		ReviewMode: &mode,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	ws := app.NewRequestWorkspaces(s, dataDir)
	if reviewMode == domain.ReviewModeRevmux {
		ws.SetReviewPolicies(map[string]store.ReviewPolicy{
			proj.ID: {InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 5},
		})
	}
	return &groupTestEnv{
		t:          t,
		dataDir:    dataDir,
		dbPath:     dbPath,
		repoDir:    repoDir,
		store:      s,
		workspaces: ws,
		projectID:  proj.ID,
		reviewMode: reviewMode,
	}
}

func (e *groupTestEnv) mainHead() string {
	e.t.Helper()
	return runDeliveryGit(e.t, e.repoDir, "rev-parse", "refs/heads/main")
}

func (e *groupTestEnv) commitOnMain(rel, content, msg string) string {
	e.t.Helper()
	full := filepath.Join(e.repoDir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runDeliveryGit(e.t, e.repoDir, "add", "--", rel)
	runDeliveryGit(e.t, e.repoDir, "commit", "-m", msg)
	return e.mainHead()
}

func (e *groupTestEnv) createAndCloseRequest(goal, fileRel, fileContent string) closedGroupReq {
	e.t.Helper()
	return e.createAndCloseRequestWithCommit(goal, func(wtPath string) string {
		full := filepath.Join(wtPath, fileRel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			e.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(fileContent), 0o600); err != nil {
			e.t.Fatal(err)
		}
		runDeliveryGit(e.t, wtPath, "add", "--", fileRel)
		runDeliveryGit(e.t, wtPath, "commit", "-m", "implement "+goal)
		return runDeliveryGit(e.t, wtPath, "rev-parse", "HEAD")
	})
}

func (e *groupTestEnv) createAndCloseRequestWithCommit(goal string, produceCommit func(wtPath string) string) closedGroupReq {
	e.t.Helper()
	reqRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: e.projectID,
		Goal:      goal,
	})
	if err != nil {
		e.t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		e.t.Fatal(err)
	}
	startRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		e.t.Fatalf("start request: %v", err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		e.t.Fatal(err)
	}
	cardRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Implement " + goal})
	if err != nil {
		e.t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		e.t.Fatalf("dev start: %v", err)
	}

	verifiedRev := produceCommit(started.Workspace.Path)

	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: verifiedRev}); err != nil {
		e.t.Fatalf("dev submit: %v", err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"}); err != nil {
		e.t.Fatalf("coord accept: %v", err)
	}
	if e.reviewMode == domain.ReviewModeRevmux {
		e.passRequestReview(req.ID, verifiedRev)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     verifiedRev,
		Verification: "all local checks passed",
		Summary:      "Completed " + goal,
	}); err != nil {
		e.t.Fatalf("close request: %v", err)
	}
	return closedGroupReq{
		requestID:   req.ID,
		cardID:      card.ID,
		worktreeDir: started.Workspace.Path,
		baseRev:     started.Workspace.BaseRevision,
		verifiedRev: verifiedRev,
	}
}

func (e *groupTestEnv) passRequestReview(reqID, rev string) {
	e.t.Helper()
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "request-review", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     rev,
		Verification: "local tests passed",
	}); err != nil {
		e.t.Fatalf("request-review: %v", err)
	}
	claimed, err := e.store.ClaimReview(e.t.Context(), e.projectID, 5)
	if err != nil || claimed == nil {
		e.t.Fatalf("claim review: claimed=%+v err=%v", claimed, err)
	}
	code := 0
	if _, err := e.store.FinishReview(e.t.Context(), claimed, store.ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   &code,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
		Findings:   []domain.RequestReviewFinding{},
	}, 5); err != nil {
		e.t.Fatalf("finish review: %v", err)
	}
}

func (e *groupTestEnv) createBlockedRequest(goal string) string {
	e.t.Helper()
	reqRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: e.projectID,
		Goal:      goal,
	})
	if err != nil {
		e.t.Fatalf("create blocked request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		e.t.Fatalf("start blocked request: %v", err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{
		Action: "ask", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Question:       "Choose approach for B",
		Scope:          "product",
		Options:        []string{"Option 1", "Option 2"},
		Recommendation: "Option 1",
	}); err != nil {
		e.t.Fatalf("ask decision on blocked request: %v", err)
	}
	return req.ID
}

func (e *groupTestEnv) enableProjectPRPolicy(publish, pr bool) {
	e.t.Helper()
	pol, err := e.store.ProjectDeliveryPolicy(e.t.Context(), e.projectID)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.SetProjectDeliveryPolicy(e.t.Context(), e.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   pol.Version,
		PublishBranch:     boolPtr(publish),
		CreatePullRequest: boolPtr(pr),
	}); err != nil {
		e.t.Fatalf("set project delivery policy: %v", err)
	}
}

func (e *groupTestEnv) createGroup(mode domain.DeliveryGroupingMode, members []domain.DeliveryGroupMemberSpec) domain.DeliveryGroupDetail {
	e.t.Helper()
	res, err := e.store.CreateDeliveryGroup(e.t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor:         domain.RequestOwner,
		ProjectID:     e.projectID,
		SelectionKind: domain.DeliveryGroupSelectionGoal,
		Goal:          "Deliver parallel work",
		RequestedMode: mode,
		TargetBranch:  "main",
		Members:       members,
	})
	if err != nil {
		e.t.Fatalf("create delivery group: %v", err)
	}
	var detail domain.DeliveryGroupDetail
	if err := json.Unmarshal(res.Body, &detail); err != nil {
		e.t.Fatal(err)
	}
	return detail
}

func assertDomainErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("expected domain error %q, got %v", wantCode, err)
	}
}

func mustPrepareGroup(t *testing.T, svc *app.DeliveryGroupService, groupID string) app.PrepareDeliveryGroupReport {
	t.Helper()
	rep, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil {
		t.Fatalf("PrepareGroup(%s): %v", groupID, err)
	}
	return rep
}

func mustDeliverUnitErrCode(t *testing.T, svc *app.DeliveryGroupService, groupID string, u domain.DeliveryUnit, action domain.DeliveryAction, wantCode string) {
	t.Helper()
	_, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: action,
		BaseRevision: u.BaseRevision, AssembledRevision: u.AssembledRevision,
	})
	assertDomainErrCode(t, err, wantCode)
}

func TestDeliveryGroupCombinedAndSeparatePRsWithExactVerification(t *testing.T) {
	// Observable failure: a combined PR of A+B could inherit individual request
	// reviews without fresh checks/revmux, corrupt main, or fail to assemble real
	// Git delivery branches for both single_pr and separate_prs modes.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeRevmux, nil)
	baseRev := env.mainHead()
	reqA := env.createAndCloseRequest("Feature A", "a.txt", "feature A\n")
	reqB := env.createAndCloseRequest("Feature B", "b.txt", "feature B\n")
	env.enableProjectPRPolicy(true, true)

	recipient := newRecordingUnitTestRecipient()
	verifyCombinedPRPipeline(t, env, recipient, baseRev, reqA, reqB)
	verifySeparatePRsPipeline(t, env, recipient, baseRev, reqA, reqB)
}

func verifyCombinedPRPipeline(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, baseRev string, reqA, reqB closedGroupReq) {
	t.Helper()
	combinedGroup, unit := prepareAndReplayCombinedUnit(t, env, recipient, baseRev, reqA, reqB)
	verifyAndDeliverCombinedUnit(t, env, recipient, baseRev, combinedGroup.Group.ID, unit)
}

func prepareAndReplayCombinedUnit(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, baseRev string, reqA, reqB closedGroupReq) (domain.DeliveryGroupDetail, domain.DeliveryUnitDetail) {
	t.Helper()
	noVerifierSvc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	combinedGroup := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	prepReport := mustPrepareGroup(t, noVerifierSvc, combinedGroup.Group.ID)
	unit := prepReport.Group.Units[0]
	if unit.Unit.AssemblyKind != domain.DeliveryUnitAssemblyKindCombined || unit.Unit.BaseRevision != baseRev || unit.Verification.Satisfied {
		t.Fatalf("expected unverified combined unit on %s, got %+v", baseRev, unit)
	}
	if env.mainHead() != baseRev {
		t.Fatalf("main moved during preparation")
	}
	treeFiles := runDeliveryGit(t, env.repoDir, "ls-tree", "--name-only", unit.Unit.AssembledRevision)
	if !strings.Contains(treeFiles, "a.txt") || !strings.Contains(treeFiles, "b.txt") {
		t.Fatalf("combined commit missing expected files: %s", treeFiles)
	}

	// Idempotent replay of PrepareUnit returns cached receipt without touching Git.
	prepKey := uuid.NewV4().String()
	unitDetail, err := noVerifierSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: combinedGroup.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: unit.Unit.Version,
	})
	if err != nil {
		t.Fatalf("re-prepare unit: %v", err)
	}
	replayedUnit, err := noVerifierSvc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: combinedGroup.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: prepKey, ExpectedVersion: unit.Unit.Version,
	})
	if err != nil || replayedUnit.Unit.Version != unitDetail.Unit.Version {
		t.Fatalf("expected idempotent replay of PrepareUnit, got %+v err=%v", replayedUnit, err)
	}
	// Unverified delivery and missing CheckRunner both fail closed with 0 recipient calls.
	mustDeliverUnitErrCode(t, noVerifierSvc, combinedGroup.Group.ID, unitDetail.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	_, err = noVerifierSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: combinedGroup.Group.ID, UnitID: unitDetail.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unitDetail.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	return combinedGroup, unitDetail
}

func verifyAndDeliverCombinedUnit(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, baseRev, groupID string, unit domain.DeliveryUnitDetail) {
	t.Helper()
	// Checks passing WITHOUT mandatory revmux review still stay awaiting_verification (0 calls).
	checksOnlySvc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(funcCheckRunner{
			fn: func(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
				if req.ProjectRoot != env.repoDir {
					return app.DeliveryUnitCheckOutcome{}, fmt.Errorf("unexpected ProjectRoot %q want %q", req.ProjectRoot, env.repoDir)
				}
				if _, statErr := os.Stat(filepath.Join(req.Workdir, "a.txt")); statErr != nil {
					return app.DeliveryUnitCheckOutcome{}, statErr
				}
				if _, statErr := os.Stat(filepath.Join(req.Workdir, "b.txt")); statErr != nil {
					return app.DeliveryUnitCheckOutcome{}, statErr
				}
				return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "go test passed"}, nil
			},
		}),
	)
	unit, err := checksOnlySvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unit.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unit.Unit.Version,
	})
	if err != nil || unit.Verification.Satisfied || unit.Verification.State != domain.DeliveryUnitVerificationAwaiting {
		t.Fatalf("checks without mandatory revmux must stay awaiting_verification, got %+v err=%v", unit.Verification, err)
	}
	mustDeliverUnitErrCode(t, checksOnlySvc, groupID, unit.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("expected 0 recipient calls before revmux passes, got %d", recipient.count())
	}

	// Real checks + real revmux review pass -> delivers 1 combined PR with confirmed link.
	verifiedSvc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("make check passed")),
		app.WithDeliveryUnitReviewRunner(passingReviewRunner()),
	)
	unit, err = verifiedSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: groupID, UnitID: unit.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unit.Unit.Version,
	})
	if err != nil || !unit.Verification.Satisfied || unit.ReadinessState != domain.DeliveryUnitReadinessReady {
		t.Fatalf("expected verified ready combined unit, got %+v err=%v", unit, err)
	}
	deliverReport, err := verifiedSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || deliverReport.Group.Status != domain.DeliveryGroupStatusCompleted || recipient.count() != 1 {
		t.Fatalf("expected completed combined group with 1 PR, status=%s calls=%d err=%v", deliverReport.Group.Status, recipient.count(), err)
	}
	if len(deliverReport.Group.Units[0].Links) != 1 || deliverReport.Group.Units[0].Links[0].ExternalRef != "pr:1" {
		t.Fatalf("expected confirmed link pr:1, got %+v", deliverReport.Group.Units[0].Links)
	}
	if env.mainHead() != baseRev {
		t.Fatalf("main must stay untouched without merge_target_branch")
	}
}

func verifySeparatePRsPipeline(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, baseRev string, reqA, reqB closedGroupReq) {
	t.Helper()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	sepGroup := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	sepPrep := mustPrepareGroup(t, svc, sepGroup.Group.ID)
	if sepPrep.Group.Status != domain.DeliveryGroupStatusReady {
		t.Fatalf("expected ready separate_prs group after prepare, got %s", sepPrep.Group.Status)
	}
	sepDel, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sepGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || sepDel.Group.Status != domain.DeliveryGroupStatusCompleted || recipient.count() != 3 {
		t.Fatalf("expected 2 separate PRs (3 total calls), status=%s calls=%d err=%v", sepDel.Group.Status, recipient.count(), err)
	}
	if env.mainHead() != baseRev {
		t.Fatalf("main must stay untouched after separate PRs")
	}
}

func TestDeliveryGroupAutoModePartialBlockedBAndDependencyOrder(t *testing.T) {
	// Observable failure: an auto group acts before an explained agent decision,
	// blocked B stalls independent A in separate_prs, single_pr drops blocked B,
	// or dependent B opens its PR before prerequisite A succeeds (or after A fails recheck).
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	reqA := env.createAndCloseRequest("Independent A", "a.txt", "A\n")
	blockedB := env.createBlockedRequest("Blocked B")
	reqC := env.createAndCloseRequest("Independent C", "c.txt", "C\n")
	env.enableProjectPRPolicy(true, true)

	recipient := newRecordingUnitTestRecipient()
	verifyAutoPartialAndBlockedB(t, env, recipient, reqA, blockedB, reqC)
	verifyDependentOrderAndRecheck(t, env, recipient, reqA)
}

func verifyAutoPartialAndBlockedB(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, reqA closedGroupReq, blockedB string, reqC closedGroupReq) {
	t.Helper()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	autoGroup := env.createGroup(domain.DeliveryGroupingModeAuto, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: blockedB},
		{RequestID: reqC.requestID},
	})
	_, err := svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: autoGroup.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	assertDomainErrCode(t, err, "conflict")
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: autoGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "conflict")

	const explanation = "A, B, and C touch disjoint modules and can be verified and rolled back independently"
	if _, err := env.store.RecordDeliveryGroupDecision(t.Context(), autoGroup.Group.ID, uuid.NewV4().String(), store.RecordDeliveryGroupDecisionInput{
		Actor: domain.RequestOwner, ExpectedVersion: autoGroup.Group.Version,
		DecidedBy: domain.DeliveryDecisionSourceAgent, AgentLabel: "coordinator-agent",
		Strategy: domain.DeliveryGroupingStrategySeparatePRs, Explanation: explanation,
	}); err != nil {
		t.Fatalf("record auto decision: %v", err)
	}

	prep := mustPrepareGroup(t, svc, autoGroup.Group.ID)
	if prep.Group.Status != domain.DeliveryGroupStatusPartialReady {
		t.Fatalf("expected partial_ready with blocked B, got %s", prep.Group.Status)
	}
	del, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: autoGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || del.Group.Status != domain.DeliveryGroupStatusPartialReady || recipient.count() != 2 {
		t.Fatalf("expected 2 PRs for A and C while B stays blocked, status=%s calls=%d err=%v", del.Group.Status, recipient.count(), err)
	}
	for _, call := range recipient.snapshot() {
		if call.DecisionExplanation != explanation || slices.Contains(call.MemberRequestIDs, blockedB) {
			t.Fatalf("unexpected call payload with blocked B: %+v", call)
		}
	}

	// single_pr with blocked B refuses assembly/delivery and reports missing B.
	singleBlocked := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: blockedB},
	})
	singlePrep := mustPrepareGroup(t, svc, singleBlocked.Group.ID)
	if singlePrep.Group.Status != domain.DeliveryGroupStatusBlocked || singlePrep.Units[0].Outcome != "skipped_not_ready" {
		t.Fatalf("expected single_pr blocked on B, got %+v", singlePrep)
	}
	if _, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: singleBlocked.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	}); err != nil {
		t.Fatalf("deliver blocked single_pr group: %v", err)
	}
	if recipient.count() != 2 {
		t.Fatalf("blocked single_pr must make 0 extra recipient calls, got %d", recipient.count())
	}
}

func verifyDependentOrderAndRecheck(t *testing.T, env *groupTestEnv, recipient *recordingUnitTestRecipient, reqA closedGroupReq) {
	t.Helper()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	reqDep := env.createAndCloseRequest("Dependent D", "d.txt", "D\n")
	depGroup := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqDep.requestID, DependsOn: []string{reqA.requestID}},
	})
	depPrep := mustPrepareGroup(t, svc, depGroup.Group.ID)
	unitA, unitD := depPrep.Group.Units[0], depPrep.Group.Units[1]

	// Out-of-order dependent D before A must fail with 0 extra calls.
	mustDeliverUnitErrCode(t, svc, depGroup.Group.ID, unitD.Unit, domain.DeliveryActionCreatePullRequest, "conflict")

	// Failing recheck on direct_request A must invalidate verification and block A until re-verified.
	failingSvc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(funcCheckRunner{
			fn: func(_ context.Context, _ app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
				return app.DeliveryUnitCheckOutcome{Passed: false, Summary: "regression test failed"}, nil
			},
		}),
	)
	unitA, err := failingSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID, UnitID: unitA.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unitA.Unit.Version,
	})
	if err != nil || unitA.Verification.Satisfied {
		t.Fatalf("failed recheck must invalidate verification, got %+v err=%v", unitA.Verification, err)
	}
	mustDeliverUnitErrCode(t, failingSvc, depGroup.Group.ID, unitA.Unit, domain.DeliveryActionCreatePullRequest, "conflict")

	// Passing recheck restores A, then DeliverGroup opens A followed by D with PrerequisiteRefs.
	passingSvc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("recheck passed")),
	)
	if _, err := passingSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID, UnitID: unitA.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unitA.Unit.Version,
	}); err != nil {
		t.Fatalf("passing recheck on A: %v", err)
	}
	depDel, err := passingSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: depGroup.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || depDel.Group.Status != domain.DeliveryGroupStatusCompleted {
		t.Fatalf("deliver dependent group: status=%s err=%v", depDel.Group.Status, err)
	}
	calls := recipient.snapshot()
	lastCall := calls[len(calls)-1]
	if lastCall.UnitID != unitD.Unit.ID || lastCall.MergeOrder != 2 || lastCall.PrerequisiteRefs[unitA.Unit.ID] == "" {
		t.Fatalf("dependent PR must receive merge_order=2 and prerequisite ref for A, got %+v", lastCall)
	}
}

func TestDeliveryGroupConflictBaseChangeAndBranchTamperBlockDelivery(t *testing.T) {
	// Observable failure: merge conflict leaves corrupt state, conflict resolution
	// or base branch movement ships unverified/stale code, or tampering with
	// delivery_branch after verification bypasses checks.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeRevmux, map[string]string{
		"shared.txt": "line 1\n",
	})
	base0 := env.mainHead()
	reqA := env.createAndCloseRequest("Edit shared A", "shared.txt", "line 1 from A\n")
	reqB := env.createAndCloseRequest("Edit shared B", "shared.txt", "line 1 from B\n")
	env.enableProjectPRPolicy(true, true)

	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("checks ok")),
		app.WithDeliveryUnitReviewRunner(passingReviewRunner()),
	)
	verifyConflictAndResolution(t, env, svc, recipient, base0, reqA, reqB)
	reqFresh := env.createAndCloseRequest("Fresh for base drift", "fresh.txt", "fresh\n")
	verifyBaseDriftAndTamper(t, env, svc, recipient, base0, reqFresh)
}

func createMergeResolvedCommit(t *testing.T, repoDir, baseRev string, memberRevs []string, resolvedFile, resolvedContent string) string {
	t.Helper()
	tmpBranch := "manual-resolve-" + uuid.NewV4().String()[:8]
	runDeliveryGit(t, repoDir, "checkout", "-b", tmpBranch, baseRev)
	for _, rev := range memberRevs {
		// #nosec G204 -- Fixed test helper invokes git merge on temp repo.
		cmd := exec.CommandContext(t.Context(), "git", "-C", repoDir, "merge", "--no-ff", "--no-commit", rev)
		cmd.Env = isolatedGitEnv(t)
		_, _ = cmd.CombinedOutput()
		if err := os.WriteFile(filepath.Join(repoDir, resolvedFile), []byte(resolvedContent), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, repoDir, "add", "--", resolvedFile)
		runDeliveryGit(t, repoDir, "commit", "-m", "merge resolved "+rev[:8])
	}
	resolved := runDeliveryGit(t, repoDir, "rev-parse", "HEAD")
	runDeliveryGit(t, repoDir, "checkout", "main")
	runDeliveryGit(t, repoDir, "branch", "-D", tmpBranch)
	return resolved
}

func createStandaloneCommitOnBase(t *testing.T, repoDir, baseRev, rel, content, msg string) string {
	t.Helper()
	tmpBranch := "standalone-" + uuid.NewV4().String()[:8]
	runDeliveryGit(t, repoDir, "checkout", "-b", tmpBranch, baseRev)
	if err := os.WriteFile(filepath.Join(repoDir, rel), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryGit(t, repoDir, "add", "--", rel)
	runDeliveryGit(t, repoDir, "commit", "-m", msg)
	sha := runDeliveryGit(t, repoDir, "rev-parse", "HEAD")
	runDeliveryGit(t, repoDir, "checkout", "main")
	runDeliveryGit(t, repoDir, "branch", "-D", tmpBranch)
	return sha
}

func verifyConflictAndResolution(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, recipient *recordingUnitTestRecipient, base0 string, reqA, reqB closedGroupReq) {
	t.Helper()
	conflictGroup := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})

	// 1. Passing resolved_revision BEFORE any conflict must fail closed.
	unrelatedRev := createStandaloneCommitOnBase(t, env.repoDir, base0, "shared.txt", "unrelated\n", "unrelated commit")
	_, err := svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: conflictGroup.Units[0].Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: conflictGroup.Units[0].Unit.Version, ResolvedRevision: unrelatedRev,
	})
	assertDomainErrCode(t, err, "conflict")

	// 2. Normal preparation detects real Git merge conflict on shared.txt and leaves main/worktrees clean.
	prepRes := mustPrepareGroup(t, svc, conflictGroup.Group.ID)
	u := prepRes.Group.Units[0]
	if u.Unit.AssemblyState != domain.DeliveryUnitAssemblyConflict || !strings.Contains(u.Unit.ConflictSummary, "shared.txt") {
		t.Fatalf("expected conflict citing shared.txt, got %+v", u.Unit)
	}
	if env.mainHead() != base0 {
		t.Fatalf("main must not change on conflict")
	}
	if wtList := runDeliveryGit(t, env.repoDir, "worktree", "list", "--porcelain"); strings.Contains(wtList, ".delivery-staging") {
		t.Fatalf("expected staging worktree cleaned up, got:\n%s", wtList)
	}

	// 3. Unrelated commit or partial merge (only A without B) must be rejected as conflict resolution.
	onlyAMerge := createMergeResolvedCommit(t, env.repoDir, base0, []string{reqA.verifiedRev}, "shared.txt", "only A\n")
	for _, badRev := range []string{unrelatedRev, reqA.verifiedRev, onlyAMerge} {
		_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: u.Unit.ID,
			IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version, ResolvedRevision: badRev,
		})
		assertDomainErrCode(t, err, "conflict")
	}

	// 4. Advance main -> base0-based merge resolution must be rejected until unit is re-prepared on base1.
	resolvedOnBase0 := createMergeResolvedCommit(t, env.repoDir, base0, []string{reqA.verifiedRev, reqB.verifiedRev}, "shared.txt", "line 1 from A + B\n")
	base1 := env.commitOnMain("before-resolve.txt", "main moved before resolve\n", "advance main before conflict resolve")
	_, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version, ResolvedRevision: resolvedOnBase0,
	})
	assertDomainErrCode(t, err, "conflict")

	// 5. Re-prepare on base1 (still conflicts), then supply valid merge-parent resolution descending from base1 + A + B.
	u = mustPrepareGroup(t, svc, conflictGroup.Group.ID).Group.Units[0]
	resolvedOnBase1 := createMergeResolvedCommit(t, env.repoDir, base1, []string{reqA.verifiedRev, reqB.verifiedRev}, "shared.txt", "line 1 from A + B on base1\n")
	u, err = svc.PrepareUnit(t.Context(), app.PrepareDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version, ResolvedRevision: resolvedOnBase1,
	})
	if err != nil || u.Unit.AssemblyKind != domain.DeliveryUnitAssemblyKindConflictResolved || !u.Unit.HadConflict || u.Verification.Satisfied {
		t.Fatalf("conflict_resolved unit must await fresh verification, got %+v err=%v", u, err)
	}
	mustDeliverUnitErrCode(t, svc, conflictGroup.Group.ID, u.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("unverified conflict_resolved unit must make 0 calls, got %d", recipient.count())
	}

	u, err = svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: u.Unit.Version,
	})
	if err != nil || !u.Verification.Satisfied {
		t.Fatalf("verify conflict_resolved unit: %+v err=%v", u, err)
	}
	if _, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: conflictGroup.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: u.Unit.BaseRevision, AssembledRevision: u.Unit.AssembledRevision,
	}); err != nil {
		t.Fatalf("deliver verified conflict_resolved unit: %v", err)
	}
}

func verifyBaseDriftAndTamper(t *testing.T, env *groupTestEnv, svc *app.DeliveryGroupService, recipient *recordingUnitTestRecipient, base0 string, reqA closedGroupReq) {
	t.Helper()
	sepGroup := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	uA := mustPrepareGroup(t, svc, sepGroup.Group.ID).Group.Units[0]
	if !uA.Verification.Satisfied {
		t.Fatalf("direct_request unit on unchanged base should be verified")
	}

	// Advance main to base1 -> live Git check catches base drift with 0 extra calls!
	base1 := env.commitOnMain("unrelated.txt", "main moved\n", "advance main")
	mustDeliverUnitErrCode(t, svc, sepGroup.Group.ID, uA.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if recipient.count() != 1 {
		t.Fatalf("stale-base delivery must make 0 extra calls, got %d", recipient.count())
	}
	insp, err := svc.InspectGroupGit(t.Context(), domain.RequestOwner, sepGroup.Group.ID)
	if err != nil || len(insp.Units) != 1 || !insp.Units[0].BaseDrifted || !insp.Units[0].NeedsReassembly {
		t.Fatalf("expected BaseDrifted=true from InspectGroupGit, got %+v err=%v", insp, err)
	}

	// Re-prepare onto base1 -> rebased SHA awaits fresh verification.
	uA = mustPrepareGroup(t, svc, sepGroup.Group.ID).Group.Units[0]
	if uA.Unit.BaseRevision != base1 || !uA.Unit.BaseChanged || uA.Unit.AssemblyKind != domain.DeliveryUnitAssemblyKindRebased || uA.Verification.Satisfied {
		t.Fatalf("expected rebased unit on base1 awaiting verification, got %+v", uA)
	}

	// Moving main DURING VerifyUnit must reject persisting stale verification!
	baseMovingSvc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(funcCheckRunner{
			fn: func(_ context.Context, _ app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
				env.commitOnMain("mid-verify.txt", "moved mid-verify\n", "advance main during verification")
				return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "stale check"}, nil
			},
		}),
		app.WithDeliveryUnitReviewRunner(passingReviewRunner()),
	)
	_, err = baseMovingSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: sepGroup.Group.ID, UnitID: uA.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uA.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")

	// Re-prepare onto latest main, verify cleanly, then tamper delivery_branch -> must reject with 0 extra calls!
	uA = mustPrepareGroup(t, svc, sepGroup.Group.ID).Group.Units[0]
	uA, err = svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: sepGroup.Group.ID, UnitID: uA.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uA.Unit.Version,
	})
	if err != nil || !uA.Verification.Satisfied {
		t.Fatalf("verify on latest main: %+v err=%v", uA, err)
	}
	// Tamper delivery_branch to point to foreign tip -> both DeliverUnit AND PrepareGroup must reject without overwriting it.
	runDeliveryGit(t, env.repoDir, "update-ref", "refs/heads/"+uA.Unit.DeliveryBranch, base0)
	mustDeliverUnitErrCode(t, svc, sepGroup.Group.ID, uA.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	_, err = svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sepGroup.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	assertDomainErrCode(t, err, "conflict")
	if got := runDeliveryGit(t, env.repoDir, "rev-parse", "refs/heads/"+uA.Unit.DeliveryBranch); got != base0 {
		t.Fatalf("PrepareGroup must not overwrite tampered delivery branch: got %s want %s", got, base0)
	}

	// Replace delivery_branch with symbolic ref to main -> PrepareGroup and DeliverUnit must reject and preserve main.
	mainBeforeSym := env.mainHead()
	runDeliveryGit(t, env.repoDir, "symbolic-ref", "refs/heads/"+uA.Unit.DeliveryBranch, "refs/heads/main")
	_, err = svc.PrepareGroup(t.Context(), app.PrepareDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sepGroup.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	assertDomainErrCode(t, err, "conflict")
	mustDeliverUnitErrCode(t, svc, sepGroup.Group.ID, uA.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	if env.mainHead() != mainBeforeSym || recipient.count() != 1 {
		t.Fatalf("symbolic delivery ref must preserve main and make 0 extra calls: main=%s calls=%d", env.mainHead(), recipient.count())
	}
}

func TestDeliveryGroupPermissionsLocalOnlyAndLockSerialization(t *testing.T) {
	// Observable failure: forbidden policy, request narrowing, non-owner grant, or
	// production local-only mode dispatches to recipient or fabricates links; or
	// concurrent revocation / branch update races with an in-flight unit delivery.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	reqA := env.createAndCloseRequest("Perm A", "a.txt", "A\n")
	reqB := env.createAndCloseRequest("Perm B", "b.txt", "B\n")

	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("ok")),
	)
	group := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	prep := mustPrepareGroup(t, svc, group.Group.ID)
	u, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: prep.Group.Units[0].Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: prep.Group.Units[0].Unit.Version,
	})
	if err != nil {
		t.Fatal(err)
	}

	verifyPermissionDenialsAndLocalOnly(t, env, svc, recipient, group.Group.ID, u.Unit, reqA, reqB)
	verifyInFlightLockSerialization(t, env, group.Group.ID, u.Unit, reqA.baseRev)
}

func verifyPermissionDenialsAndLocalOnly(
	t *testing.T,
	env *groupTestEnv,
	svc *app.DeliveryGroupService,
	recipient *recordingUnitTestRecipient,
	groupID string,
	u domain.DeliveryUnit,
	reqA, reqB closedGroupReq,
) {
	t.Helper()
	// Default local-only policy blocks delivery with 0 calls.
	_, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "forbidden")

	// Enable project publish+PR, narrow request B create_pull_request=false -> combined PR forbidden (0 calls).
	env.enableProjectPRPolicy(true, true)
	if _, err := env.store.SetRequestDeliveryPolicy(t.Context(), reqB.requestID, uuid.NewV4().String(), store.SetRequestDeliveryPolicyInput{
		ExpectedVersion: 0, CreatePullRequest: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	mustDeliverUnitErrCode(t, svc, groupID, u, domain.DeliveryActionCreatePullRequest, "forbidden")

	// Non-owner actors (coordinator / developer card) are rejected with 0 calls.
	for _, actor := range []string{domain.Coordinator, reqA.cardID} {
		_, err = svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
			Actor: actor, GroupID: groupID, UnitID: u.ID,
			IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
			BaseRevision: u.BaseRevision, AssembledRevision: u.AssembledRevision,
		})
		assertDomainErrCode(t, err, "forbidden")
	}

	// Production local-only service (target == nil) fails closed with 0 calls.
	prodSvc := app.NewDeliveryGroupService(env.store, env.workspaces)
	if prodSvc.HasExternalTarget() {
		t.Fatal("production DeliveryGroupService must report HasExternalTarget() == false")
	}
	mustDeliverUnitErrCode(t, prodSvc, groupID, u, domain.DeliveryActionPublishBranch, "conflict")
	if recipient.count() != 0 {
		t.Fatalf("expected 0 recipient calls so far, got %d", recipient.count())
	}
}

func verifyInFlightLockSerialization(t *testing.T, env *groupTestEnv, groupID string, u domain.DeliveryUnit, baseRev string) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	blockingRecipient := newRecordingUnitTestRecipient()
	blockingRecipient.deliverHook = func(_ context.Context, _ app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		close(entered)
		<-release
		return create(), nil
	}
	liveSvc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(blockingRecipient))

	deliverDone := make(chan error, 1)
	go func() {
		_, delErr := liveSvc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
			Actor: domain.RequestOwner, GroupID: groupID, UnitID: u.ID,
			IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch,
			BaseRevision: u.BaseRevision, AssembledRevision: u.AssembledRevision,
		})
		deliverDone <- delErr
	}()
	<-entered

	// SQLite must remain readable during target I/O (no open write transaction).
	liveDetail, err := env.store.DeliveryUnitDetail(t.Context(), groupID, u.ID)
	if err != nil || len(liveDetail.Deliveries) != 1 || liveDetail.Deliveries[0].State != domain.RevisionDeliveryStateInProgress {
		t.Fatalf("expected readable in_progress delivery during target I/O, got %+v err=%v", liveDetail.Deliveries, err)
	}

	// Concurrent Git ref move on main and delivery_branch must fail due to WithLockedRefs.
	for _, ref := range []string{"refs/heads/main", "refs/heads/" + u.DeliveryBranch} {
		// #nosec G204 -- Test verifies WithLockedRefs blocks concurrent update-ref.
		cmd := exec.CommandContext(t.Context(), "git", "-C", env.repoDir, "update-ref", ref, baseRev)
		cmd.Env = isolatedGitEnv(t)
		if out, refErr := cmd.CombinedOutput(); refErr == nil {
			t.Fatalf("expected concurrent update-ref on %s to fail while locked, out=%s", ref, out)
		}
	}

	// Concurrent policy revocation waits for active delivery to finish.
	pol, err := env.store.ProjectDeliveryPolicy(t.Context(), env.projectID)
	if err != nil {
		t.Fatal(err)
	}
	revokeDone := make(chan error, 1)
	go func() {
		_, revErr := env.store.SetProjectDeliveryPolicy(t.Context(), env.projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
			ExpectedVersion: pol.Version, PublishBranch: boolPtr(false),
		})
		revokeDone <- revErr
	}()
	select {
	case revErr := <-revokeDone:
		t.Fatalf("policy revocation finished during active unit delivery (err=%v)", revErr)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-deliverDone; err != nil {
		t.Fatalf("in-flight publish_branch failed: %v", err)
	}
	if err := <-revokeDone; err != nil {
		t.Fatalf("revocation failed after delivery release: %v", err)
	}
}

func TestDeliveryGroupLostResponseRestartReconcileAndResumeWithoutDuplicate(t *testing.T) {
	// Observable failure: losing the response after creating PR #1 or crashing
	// mid-flight causes a duplicate PR #1 on retry or prevents continuing to PR #2.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	baseRev := env.mainHead()
	reqA := env.createAndCloseRequest("PR 1 (A)", "a.txt", "A\n")
	reqB := env.createAndCloseRequest("PR 2 (B)", "b.txt", "B\n")
	env.enableProjectPRPolicy(true, true)

	verifyLostResponseReconcileAndResume(t, env, baseRev, reqA, reqB)
	verifyConfirmNotAppliedAndWireReceipt(t, env, reqA)
	verifyRestartRecoveryAndResume(t, env, reqA, reqB)
}

func verifyLostResponseReconcileAndResume(t *testing.T, env *groupTestEnv, baseRev string, reqA, reqB closedGroupReq) {
	t.Helper()
	recipient := newRecordingUnitTestRecipient()
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	prep := mustPrepareGroup(t, svc, group.Group.ID)
	unit1, unit2 := prep.Group.Units[0], prep.Group.Units[1]

	recipient.deliverHook = func(_ context.Context, req app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		if req.UnitID == unit1.Unit.ID {
			_ = create() // PR #1 created externally, then response lost!
			return app.DeliveryTargetReceipt{}, app.ErrDeliveryResponseLost
		}
		return create(), nil
	}

	_, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	var uncertain *app.DeliveryUnitUncertainError
	if !errors.As(err, &uncertain) || uncertain.Delivery.State != domain.RevisionDeliveryStateUnknown ||
		uncertain.Delivery.UnknownReason != domain.RevisionDeliveryUnknownResponseLost {
		t.Fatalf("expected unknown/response_lost error, got %v", err)
	}

	// Blind retries must make ZERO extra calls.
	mustDeliverUnitErrCode(t, svc, group.Group.ID, unit1.Unit, domain.DeliveryActionCreatePullRequest, "conflict")
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if !errors.As(err, &uncertain) || recipient.count() != 1 {
		t.Fatalf("blind retries must halt without extra calls, count=%d err=%v", recipient.count(), err)
	}

	// Indeterminate inspection leaves delivery fenced in unknown.
	recipient.inspectHook = func(_ context.Context, _ app.DeliveryUnitLookupRequest) (app.DeliveryUnitLookupResult, error) {
		return app.DeliveryUnitLookupResult{Status: app.DeliveryUnitLookupIndeterminate}, nil
	}
	if _, err := svc.ReconcileGroup(t.Context(), app.ReconcileDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	}); !errors.As(err, &uncertain) {
		t.Fatalf("indeterminate reconciliation must keep delivery unknown, got %v", err)
	}

	// Read-only reconciliation confirms PR #1 -> DeliverGroup resumes with PR #2 ONLY (no duplicate PR #1).
	recipient.inspectHook = nil
	recReport, err := svc.ReconcileGroup(t.Context(), app.ReconcileDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil || len(recReport.Reconciled) != 1 || recReport.Reconciled[0].Delivery.ExternalRef != "pr:1" {
		t.Fatalf("expected reconciled pr:1, got %+v err=%v", recReport, err)
	}
	resumed, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || resumed.Group.Status != domain.DeliveryGroupStatusCompleted {
		t.Fatalf("resume DeliverGroup failed: status=%s err=%v", resumed.Group.Status, err)
	}
	if recipient.countForUnit(unit1.Unit.ID) != 1 || recipient.countForUnit(unit2.Unit.ID) != 1 || env.mainHead() != baseRev {
		t.Fatalf("expected 1 call per unit and unchanged main, u1=%d u2=%d",
			recipient.countForUnit(unit1.Unit.ID), recipient.countForUnit(unit2.Unit.ID))
	}
}

func verifyConfirmNotAppliedAndWireReceipt(t *testing.T, env *groupTestEnv, reqA closedGroupReq) {
	t.Helper()
	recipient := newRecordingUnitTestRecipient()
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
	})
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	u := mustPrepareGroup(t, svc, group.Group.ID).Group.Units[0]

	// Timeout BEFORE PR creation -> DeliverUnitResult returns HTTP 200 with durable unknown record and replays identically.
	recipient.deliverHook = func(_ context.Context, _ app.DeliveryUnitTargetRequest, _ func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		return app.DeliveryTargetReceipt{}, context.DeadlineExceeded
	}
	key := uuid.NewV4().String()
	res1, err := svc.DeliverUnitResult(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: key, Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: u.Unit.BaseRevision, AssembledRevision: u.Unit.AssembledRevision,
	})
	if err != nil || res1.Status != 200 {
		t.Fatalf("expected HTTP 200 wire receipt for unknown delivery, got %+v err=%v", res1, err)
	}
	resReplay, err := svc.DeliverUnitResult(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: key, Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: u.Unit.BaseRevision, AssembledRevision: u.Unit.AssembledRevision,
	})
	if err != nil || string(resReplay.Body) != string(res1.Body) || recipient.count() != 1 {
		t.Fatalf("expected verbatim idempotent wire replay without extra call, calls=%d err=%v", recipient.count(), err)
	}
	// Replaying the same key via Go DeliverUnit must preserve the unknown error (not nil) with 0 extra calls.
	replayedUnk, err := svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: key, Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: u.Unit.BaseRevision, AssembledRevision: u.Unit.AssembledRevision,
	})
	var uncertain *app.DeliveryUnitUncertainError
	if !errors.As(err, &uncertain) || replayedUnk.State != domain.RevisionDeliveryStateUnknown || recipient.count() != 1 {
		t.Fatalf("expected DeliverUnit replay to preserve unknown error without extra call, state=%s calls=%d err=%v", replayedUnk.State, recipient.count(), err)
	}

	// Read-only inspector proves PR was absent -> resolves to not_applied.
	recipient.deliverHook = nil
	rec, err := svc.ReconcileGroup(t.Context(), app.ReconcileDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	})
	if err != nil || len(rec.Reconciled) != 1 || rec.Reconciled[0].Delivery.State != domain.RevisionDeliveryStateNotApplied {
		t.Fatalf("expected reconciled not_applied, got %+v err=%v", rec, err)
	}

	// Repeating DeliverGroup with the SAME key after DeliveryNotAppliedError must report not_applied (never succeeded) with 0 extra calls.
	verifyNotAppliedGroupReplay(t, svc, recipient, group.Group.ID)

	// Fresh key after not_applied succeeds cleanly.
	recipient.deliverHook = nil
	res2, err := svc.DeliverUnitResult(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: u.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: u.Unit.BaseRevision, AssembledRevision: u.Unit.AssembledRevision,
	})
	if err != nil || res2.Status != 200 || recipient.count() != 3 {
		t.Fatalf("expected fresh delivery after not_applied, calls=%d err=%v", recipient.count(), err)
	}
}

func verifyNotAppliedGroupReplay(t *testing.T, svc *app.DeliveryGroupService, recipient *recordingUnitTestRecipient, groupID string) {
	t.Helper()
	recipient.deliverHook = func(_ context.Context, _ app.DeliveryUnitTargetRequest, _ func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		return app.DeliveryTargetReceipt{}, &app.DeliveryNotAppliedError{Reason: "rejected before remote PR creation"}
	}
	groupKey := uuid.NewV4().String()
	rep1, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID,
		IdempotencyKey: groupKey, Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || len(rep1.Units) != 1 || rep1.Units[0].Outcome != "not_applied" || rep1.Units[0].Delivery == nil || rep1.Units[0].Delivery.State != domain.RevisionDeliveryStateNotApplied {
		t.Fatalf("expected first not_applied outcome, got %+v err=%v", rep1.Units, err)
	}
	callsAfterFirst := recipient.count()
	rep2, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: groupID,
		IdempotencyKey: groupKey, Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || len(rep2.Units) != 1 || rep2.Units[0].Outcome != "not_applied" || rep2.Units[0].Delivery == nil || rep2.Units[0].Delivery.State != domain.RevisionDeliveryStateNotApplied {
		t.Fatalf("same-key DeliverGroup replay after not_applied must report not_applied (not succeeded), got %+v err=%v", rep2.Units, err)
	}
	if recipient.count() != callsAfterFirst {
		t.Fatalf("same-key DeliverGroup replay must not invoke recipient again: before=%d after=%d", callsAfterFirst, recipient.count())
	}
}

func verifyRestartRecoveryAndResume(t *testing.T, env *groupTestEnv, reqA, reqB closedGroupReq) {
	t.Helper()
	recipient := newRecordingUnitTestRecipient()
	group := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	svc := app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitTarget(recipient))
	prep := mustPrepareGroup(t, svc, group.Group.ID)
	crashUnit1, crashUnit2 := prep.Group.Units[0], prep.Group.Units[1]

	recipient.deliverHook = func(_ context.Context, req app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		rec := create()
		if req.UnitID == crashUnit1.Unit.ID {
			_ = env.store.Close() // simulate abrupt crash before FinishDeliveryUnitAction
		}
		return rec, nil
	}
	_, _ = svc.DeliverUnit(t.Context(), app.DeliverDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: crashUnit1.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
		BaseRevision: crashUnit1.Unit.BaseRevision, AssembledRevision: crashUnit1.Unit.AssembledRevision,
	})

	restartedStore, err := store.Open(t.Context(), env.dbPath)
	if err != nil {
		t.Fatalf("reopen store after crash: %v", err)
	}
	defer func() { _ = restartedStore.Close() }()
	if err := restartedStore.RecoverACP(t.Context()); err != nil {
		t.Fatalf("RecoverACP: %v", err)
	}
	recipient.deliverHook = nil
	restartedSvc := app.NewDeliveryGroupService(restartedStore, app.NewRequestWorkspaces(restartedStore, env.dataDir), app.WithDeliveryUnitTarget(recipient))

	afterRestart, err := restartedStore.DeliveryGroupDetail(t.Context(), group.Group.ID)
	if err != nil || afterRestart.Status != domain.DeliveryGroupStatusUnknown {
		t.Fatalf("expected group status unknown after restart, got %+v err=%v", afterRestart.Status, err)
	}
	unkDel := afterRestart.Units[0].Deliveries[0]
	if unkDel.State != domain.RevisionDeliveryStateUnknown || unkDel.UnknownReason != domain.RevisionDeliveryUnknownDaemonRestart || unkDel.Recovery == nil {
		t.Fatalf("expected unknown/daemon_restart with recovery guide, got %+v", unkDel)
	}

	if _, err := restartedSvc.ResolveDelivery(t.Context(), app.ResolveDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: crashUnit1.Unit.ID,
		DeliveryID: unkDel.ID, IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unkDel.Version,
		Resolution:  domain.RevisionDeliveryResolveConfirmSucceeded,
		Reason:      "Confirmed pr:1 on test recipient matching exact base and assembled revision",
		ExternalRef: "pr:1",
	}); err != nil {
		t.Fatalf("manual ResolveDelivery: %v", err)
	}
	afterResume, err := restartedSvc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || afterResume.Group.Status != domain.DeliveryGroupStatusCompleted {
		t.Fatalf("resume after restart failed: status=%s err=%v", afterResume.Group.Status, err)
	}
	if recipient.countForUnit(crashUnit1.Unit.ID) != 1 || recipient.countForUnit(crashUnit2.Unit.ID) != 1 {
		t.Fatalf("expected 1 call each after restart recovery, got u1=%d u2=%d",
			recipient.countForUnit(crashUnit1.Unit.ID), recipient.countForUnit(crashUnit2.Unit.ID))
	}
}

func cloneLocalPilotRepo(t *testing.T, sourceHint, destDir, baseRev string) {
	t.Helper()
	absHint, err := filepath.Abs(sourceHint)
	if err != nil {
		t.Fatalf("resolve pilot source path: %v", err)
	}
	// #nosec G204 G702 -- Opt-in local-only test helper clones user-supplied local repository path into temp dir.
	topCmd := exec.CommandContext(t.Context(), "git", "-C", absHint, "rev-parse", "--show-toplevel")
	topCmd.Env = isolatedGitEnv(t)
	topOut, err := topCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("locate git repository for %s: %v\n%s", absHint, err, topOut)
	}
	repoRoot := strings.TrimSpace(string(topOut))
	// #nosec G204 G702 -- Opt-in local-only test helper clones local repository without network access.
	cloneCmd := exec.CommandContext(t.Context(), "git", "clone", "--no-checkout", repoRoot, destDir)
	cloneCmd.Env = isolatedGitEnv(t)
	if out, err := cloneCmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone %s -> %s failed: %v\n%s", repoRoot, destDir, err, out)
	}
	runDeliveryGit(t, destDir, "checkout", "-B", "main", baseRev)
	runDeliveryGit(t, destDir, "remote", "remove", "origin")
}

// TestDeliveryGroupLocalPilotABScenario replays the §8а acceptance scenarios
// against the real historical pilot revisions A (0d4031e) and B (8a36b01) on
// common base 5223d0b in an isolated temporary clone. It is opt-in via
// ARTEL_PILOT_AB_SOURCE_REPO so CI and regular `go test ./...` never depend on
// real Git history.
func TestDeliveryGroupLocalPilotABScenario(t *testing.T) {
	sourceRepo := strings.TrimSpace(os.Getenv("ARTEL_PILOT_AB_SOURCE_REPO"))
	if sourceRepo == "" {
		t.Skip("opt-in local pilot A/B check; set ARTEL_PILOT_AB_SOURCE_REPO=<repo-path> to run")
	}
	const (
		pilotBase = "5223d0bb7050f63c72be0f774f20b06f06bf401d"
		pilotA    = "0d4031e12fb9c64b379df42137336ca91c23b197"
		pilotB    = "8a36b01dd96ac4477441c5d93cd70299e652498d"
	)

	env, reqA, reqB := setupLocalPilotABEnv(t, sourceRepo, pilotBase, pilotA, pilotB)
	recipient := newRecordingUnitTestRecipient()
	svc := app.NewDeliveryGroupService(env.store, env.workspaces,
		app.WithDeliveryUnitTarget(recipient),
		app.WithDeliveryUnitCheckRunner(passingCheckRunner("pilot A+B checks passed")),
		app.WithDeliveryUnitReviewRunner(passingReviewRunner()),
	)

	// 1. Forbidden publication by default (0 calls), then 1 combined PR after enabling policy.
	single := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID}, {RequestID: reqB.requestID},
	})
	uSingle := mustPrepareGroup(t, svc, single.Group.ID).Group.Units[0]
	uSingle, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: single.Group.ID, UnitID: uSingle.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: uSingle.Unit.Version,
	})
	if err != nil || !uSingle.Verification.Satisfied {
		t.Fatalf("verify combined pilot A+B: %+v err=%v", uSingle, err)
	}
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: single.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	assertDomainErrCode(t, err, "forbidden")

	env.enableProjectPRPolicy(true, true)
	delSingle, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: single.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || delSingle.Group.Status != domain.DeliveryGroupStatusCompleted || recipient.count() != 1 {
		t.Fatalf("combined pilot A+B delivery failed: status=%s calls=%d err=%v", delSingle.Group.Status, recipient.count(), err)
	}

	// 2. Two independent PRs with lost response on PR #1 (A), reconciliation, and resume to PR #2 (B).
	sep := env.createGroup(domain.DeliveryGroupingModeSeparatePRs, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID}, {RequestID: reqB.requestID},
	})
	uA := mustPrepareGroup(t, svc, sep.Group.ID).Group.Units[0]
	recipient.deliverHook = func(_ context.Context, req app.DeliveryUnitTargetRequest, create func() app.DeliveryTargetReceipt) (app.DeliveryTargetReceipt, error) {
		if req.UnitID == uA.Unit.ID {
			_ = create()
			return app.DeliveryTargetReceipt{}, app.ErrDeliveryResponseLost
		}
		return create(), nil
	}
	_, err = svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sep.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	var uncertain *app.DeliveryUnitUncertainError
	if !errors.As(err, &uncertain) {
		t.Fatalf("expected lost response on pilot A PR, got %v", err)
	}
	recipient.deliverHook = nil
	if _, err := svc.ReconcileGroup(t.Context(), app.ReconcileDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sep.Group.ID, IdempotencyKey: uuid.NewV4().String(),
	}); err != nil {
		t.Fatalf("reconcile pilot A PR: %v", err)
	}
	delSep, err := svc.DeliverGroup(t.Context(), app.DeliverDeliveryGroupInput{
		Actor: domain.RequestOwner, GroupID: sep.Group.ID,
		IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionCreatePullRequest,
	})
	if err != nil || delSep.Group.Status != domain.DeliveryGroupStatusCompleted || recipient.count() != 3 || env.mainHead() != pilotBase {
		t.Fatalf("separate pilot A+B delivery failed: status=%s calls=%d main=%s err=%v", delSep.Group.Status, recipient.count(), env.mainHead(), err)
	}
}

func setupLocalPilotABEnv(t *testing.T, sourceRepo, pilotBase, pilotA, pilotB string) (*groupTestEnv, closedGroupReq, closedGroupReq) {
	t.Helper()
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(baseTmp, "pilot-repo")
	cloneLocalPilotRepo(t, sourceRepo, repoDir, pilotBase)

	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	mode := domain.ReviewModeRevmux
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: ptr("LocalPilotAB"), RootPath: &repoDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, dataDir)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{
		proj.ID: {InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 5},
	})
	env := &groupTestEnv{t: t, dataDir: dataDir, repoDir: repoDir, store: s, workspaces: ws, projectID: proj.ID, reviewMode: mode}

	reqA := env.createAndCloseRequestWithCommit("Pilot A (0d4031e)", func(wtPath string) string {
		runDeliveryGit(t, wtPath, "merge", "--ff-only", pilotA)
		return runDeliveryGit(t, wtPath, "rev-parse", "HEAD")
	})
	reqB := env.createAndCloseRequestWithCommit("Pilot B (8a36b01)", func(wtPath string) string {
		runDeliveryGit(t, wtPath, "merge", "--ff-only", pilotB)
		return runDeliveryGit(t, wtPath, "rev-parse", "HEAD")
	})
	if reqA.verifiedRev != pilotA || reqB.verifiedRev != pilotB || reqA.baseRev != pilotBase || reqB.baseRev != pilotBase {
		t.Fatalf("unexpected pilot SHAs: A=%+v B=%+v", reqA, reqB)
	}
	return env, reqA, reqB
}

func newSingleCheckService(env *groupTestEnv, projectID, scriptPath string) *app.DeliveryGroupService {
	runner := app.NewTrustedDeliveryUnitCheckRunner(map[string]app.ProjectDeliveryChecks{
		projectID: {
			Default: "smoke",
			Timeout: 5 * time.Second,
			Checks:  map[string]app.DeliveryUnitCheckSpec{"smoke": {Command: []string{scriptPath}}},
		},
	})
	return app.NewDeliveryGroupService(env.store, env.workspaces, app.WithDeliveryUnitCheckRunner(runner))
}

func assertUnitChecksOutcome(t *testing.T, unit domain.DeliveryUnitDetail, wantPassed, wantSatisfied bool, wantBase, wantHead string) {
	t.Helper()
	ev := unit.Verification.MatchedEvidence
	if unit.Verification.Satisfied != wantSatisfied || ev == nil || ev.ChecksPassed != wantPassed {
		t.Fatalf("unexpected verification outcome (want passed=%t satisfied=%t): %+v", wantPassed, wantSatisfied, unit.Verification)
	}
	if ev.BaseRevision != wantBase || ev.HeadRevision != wantHead {
		t.Fatalf("verification bound to wrong SHA pair: got (%s,%s) want (%s,%s)", ev.BaseRevision, ev.HeadRevision, wantBase, wantHead)
	}
}

func TestDeliveryGroupVerifyWithTrustedCheckRunner(t *testing.T) {
	// Observable failure: stub runners in existing DeliveryGroupService tests do
	// not execute a real command in the detached checkout, so they cannot detect
	// wrong merged contents/HEAD SHA, duplicate script runs on idempotent replay,
	// HEAD tampering passing as success, or foreign-project verify triggering a
	// Git checkout/smudge filter before failing closed with 409.
	env := setupDeliveryGroupEnv(t, domain.ReviewModeCoordinator, nil)
	baseRev := env.mainHead()
	reqA := env.createAndCloseRequestWithCommit("Feature A", func(wtPath string) string {
		if err := os.WriteFile(filepath.Join(wtPath, ".gitattributes"), []byte("a.txt filter=probe\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wtPath, "a.txt"), []byte("from-a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runDeliveryGit(t, wtPath, "add", ".gitattributes", "a.txt")
		runDeliveryGit(t, wtPath, "commit", "-m", "Feature A")
		return runDeliveryGit(t, wtPath, "rev-parse", "HEAD")
	})
	reqB := env.createAndCloseRequest("Feature B", "b.txt", "from-b\n")

	group := env.createGroup(domain.DeliveryGroupingModeSinglePR, []domain.DeliveryGroupMemberSpec{
		{RequestID: reqA.requestID},
		{RequestID: reqB.requestID},
	})
	prepSvc := app.NewDeliveryGroupService(env.store, env.workspaces)
	prep := mustPrepareGroup(t, prepSvc, group.Group.ID)
	unit := prep.Group.Units[0]

	scriptsDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	countFile := filepath.Join(scriptsDir, "runs.count")
	seenHeadFile := filepath.Join(scriptsDir, "seen.head")
	checkoutMarker := filepath.Join(scriptsDir, "checkout.marker")
	runDeliveryGit(t, env.repoDir, "config", "filter.probe.smudge", `sh -c 'printf checkout >> "`+checkoutMarker+`"; cat'`)

	verifyScript := writeCheckScript(t, scriptsDir, "verify-merged.sh", `
set -eu
test -f a.txt
test -f b.txt
git rev-parse HEAD > "`+seenHeadFile+`"
printf '1\n' >> "`+countFile+`"
`)
	failScript := writeCheckScript(t, scriptsDir, "fail-check.sh", `exit 3`)
	tamperScript := writeCheckScript(t, scriptsDir, "tamper-check.sh", `git checkout --detach "`+baseRev+`" && exit 0`)

	// Foreign project config must fail closed BEFORE Git checkout (no smudge filter, no script).
	foreignSvc := newSingleCheckService(env, uuid.NewV4().String(), verifyScript)
	_, err = foreignSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: unit.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")
	if _, statErr := os.Stat(checkoutMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("foreign project verify must not create checkout or trigger Git filters; stat err=%v", statErr)
	}
	if _, statErr := os.Stat(countFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("foreign project check should not have run; stat err=%v", statErr)
	}

	// Real check runs in detached checkout, sees both files + AssembledRevision, persists ChecksPassed=true.
	svc := newSingleCheckService(env, env.projectID, verifyScript)
	verifyKey := uuid.NewV4().String()
	verified, err := svc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: verifyKey, ExpectedVersion: unit.Unit.Version,
	})
	if err != nil {
		t.Fatalf("VerifyUnit with trusted runner failed: %v", err)
	}
	assertUnitChecksOutcome(t, verified, true, true, baseRev, unit.Unit.AssembledRevision)
	if _, statErr := os.Stat(checkoutMarker); statErr != nil {
		t.Fatalf("expected configured verify to exercise detached checkout filter probe: %v", statErr)
	}
	seenHead, err := os.ReadFile(seenHeadFile)
	if err != nil || strings.TrimSpace(string(seenHead)) != unit.Unit.AssembledRevision {
		t.Fatalf("check script saw HEAD=%q want %q (err=%v)", strings.TrimSpace(string(seenHead)), unit.Unit.AssembledRevision, err)
	}

	// Idempotent replay with same key works even when no check runner is configured for the project.
	replayed, err := foreignSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: verifyKey, ExpectedVersion: unit.Unit.Version,
	})
	if err != nil || replayed.Unit.Version != verified.Unit.Version {
		t.Fatalf("unexpected idempotent replay without configured project check: %+v err=%v", replayed, err)
	}
	assertUnitChecksOutcome(t, replayed, true, true, baseRev, unit.Unit.AssembledRevision)
	countRaw, err := os.ReadFile(countFile)
	if err != nil || len(strings.Fields(string(countRaw))) != 1 {
		t.Fatalf("expected exactly 1 script execution across idempotent replay, got %q (err=%v)", string(countRaw), err)
	}

	// Failing check persists ChecksPassed=false and overrides prior passing verification.
	failSvc := newSingleCheckService(env, env.projectID, failScript)
	failed, err := failSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: verified.Unit.Version,
	})
	if err != nil {
		t.Fatalf("failing check VerifyUnit returned error instead of negative verdict: %v", err)
	}
	assertUnitChecksOutcome(t, failed, false, false, baseRev, unit.Unit.AssembledRevision)

	// HEAD-tampering check exiting 0 fails closed and must not promote ChecksPassed.
	tamperSvc := newSingleCheckService(env, env.projectID, tamperScript)
	_, err = tamperSvc.VerifyUnit(t.Context(), app.VerifyDeliveryUnitInput{
		Actor: domain.RequestOwner, GroupID: group.Group.ID, UnitID: unit.Unit.ID,
		IdempotencyKey: uuid.NewV4().String(), ExpectedVersion: failed.Unit.Version,
	})
	assertDomainErrCode(t, err, "conflict")

	afterTamper, err := svc.ShowUnit(t.Context(), domain.RequestOwner, group.Group.ID, unit.Unit.ID)
	if err != nil {
		t.Fatalf("ShowUnit after tamper: %v", err)
	}
	assertUnitChecksOutcome(t, afterTamper, false, false, baseRev, unit.Unit.AssembledRevision)
	if env.mainHead() != baseRev {
		t.Fatalf("owner main branch moved during trusted checks: got %s want %s", env.mainHead(), baseRev)
	}
}
