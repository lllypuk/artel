package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type testMRRecord struct {
	id, iid, url, mrKey, branch, targetBranch string
	state                                     domain.MergeTrainMRState
	baseRev, headRev, mergedRev               string
	candidateGen, approvalVersion             int64
	ciStatus                                  domain.MergeTrainCIStatus
	ciBase, ciHead, ciSummary                 string
	ciCandidateGen, ciApprovalVersion         int64
}

type testCASRecipient struct {
	mu               sync.Mutex
	t                *testing.T
	bareByProject    map[string]string
	atomicMergeCAS   bool
	unavailable      bool
	nextMRNum        int
	mrsByID          map[string]*testMRRecord
	mrByKey          map[string]*testMRRecord
	publishCount     int
	upsertMRCount    int
	mergeCalls       int
	successfulMerges int
	ciDefaultStatus  domain.MergeTrainCIStatus
	// Optional fault injection hooks:
	dropAfterPublishBranch bool
	dropAfterUpsertMR      bool
	dropAfterMergeMR       bool
	rejectPublishItemID    string
	onBeforeMergeCAS       func(bareRepo string, req app.MergeTrainMergeMRRequest)
	inspectMROverride      func(req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, bool, error)
	upsertMROverride       func(req app.MergeTrainUpsertMRRequest) (app.MergeTrainMRReceipt, bool, error)
	inspectBranchOverride  func(projectID, branch string) (string, bool, error)
	readTargetHeadOverride func(projectID, targetBranch string) (string, bool, error)
}

func newTestCASRecipient(t *testing.T, atomicCAS bool) *testCASRecipient {
	t.Helper()
	return &testCASRecipient{
		t:               t,
		bareByProject:   make(map[string]string),
		atomicMergeCAS:  atomicCAS,
		mrsByID:         make(map[string]*testMRRecord),
		mrByKey:         make(map[string]*testMRRecord),
		ciDefaultStatus: domain.MergeTrainCIPassed,
	}
}

func (r *testCASRecipient) bindProjectBare(projectID, bareRepo string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bareByProject[projectID] = bareRepo
}

func (r *testCASRecipient) Capabilities() app.MergeTrainTargetCapabilities {
	r.mu.Lock()
	defer r.mu.Unlock()
	return app.MergeTrainTargetCapabilities{AtomicMergeCAS: r.atomicMergeCAS}
}

func (r *testCASRecipient) RemoteName() string { return "origin" }

func (r *testCASRecipient) bareFor(projectID string) (string, error) {
	bare, ok := r.bareByProject[projectID]
	if !ok || bare == "" {
		return "", errors.New("bare repo not bound")
	}
	return bare, nil
}

func (r *testCASRecipient) ReadTargetHead(_ context.Context, projectID, targetBranch string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return "", errors.New("recipient unreachable")
	}
	if r.readTargetHeadOverride != nil {
		if rev, ok, err := r.readTargetHeadOverride(projectID, targetBranch); ok || err != nil {
			return rev, err
		}
	}
	bare, err := r.bareFor(projectID)
	if err != nil {
		return "", err
	}
	return mtGitOutput(bare, "rev-parse", "refs/heads/"+targetBranch)
}

func (r *testCASRecipient) InspectBranch(_ context.Context, projectID, branch string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return "", false, errors.New("recipient unreachable")
	}
	if r.inspectBranchOverride != nil {
		return r.inspectBranchOverride(projectID, branch)
	}
	bare, err := r.bareFor(projectID)
	if err != nil {
		return "", false, err
	}
	rev, err := mtGitOutput(bare, "rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		return "", false, nil
	}
	return rev, true, nil
}

func (r *testCASRecipient) PublishBranch(_ context.Context, req app.MergeTrainPublishBranchRequest) (app.MergeTrainPublishBranchReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return app.MergeTrainPublishBranchReceipt{}, errors.New("recipient unreachable")
	}
	if r.rejectPublishItemID != "" && req.ItemID == r.rejectPublishItemID {
		return app.MergeTrainPublishBranchReceipt{}, &app.DeliveryNotAppliedError{Reason: "protected branch rule rejected push"}
	}
	var mr *testMRRecord
	if req.ExistingMRID != "" {
		mr = r.mrsByID[req.ExistingMRID]
	}
	if mr == nil && req.ItemID != "" {
		mr = r.mrByKey[req.ItemID]
	}
	if mr != nil && mr.state == domain.MergeTrainMRStateClosed && !req.AllowReopen {
		return app.MergeTrainPublishBranchReceipt{}, app.ErrMergeTrainMRClosed
	}
	r.publishCount++
	if _, err := mtGitOutput(req.ProjectRoot, "push", "--force", "origin", "refs/heads/"+req.DeliveryBranch+":refs/heads/"+req.DeliveryBranch); err != nil {
		return app.MergeTrainPublishBranchReceipt{}, err
	}
	if r.dropAfterPublishBranch {
		r.dropAfterPublishBranch = false
		return app.MergeTrainPublishBranchReceipt{}, errors.New("connection reset after branch pushed")
	}
	return app.MergeTrainPublishBranchReceipt{
		ExternalRef:  "origin/" + req.DeliveryBranch,
		HeadRevision: req.ExpectedHeadRevision,
		Summary:      "pushed branch",
	}, nil
}

func (r *testCASRecipient) UpsertMR(_ context.Context, req app.MergeTrainUpsertMRRequest) (app.MergeTrainMRReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return app.MergeTrainMRReceipt{}, errors.New("recipient unreachable")
	}
	r.upsertMRCount++
	var mr *testMRRecord
	if req.ExistingMRID != "" {
		mr = r.mrsByID[req.ExistingMRID]
	}
	if mr == nil {
		mr = r.mrByKey[req.MRKey]
	}
	if mr == nil {
		r.nextMRNum++
		mr = &testMRRecord{
			id:           fmt.Sprintf("mr-%d", r.nextMRNum),
			iid:          fmt.Sprintf("!%d", r.nextMRNum),
			url:          fmt.Sprintf("https://git.local/mr/%d", r.nextMRNum),
			mrKey:        req.MRKey,
			branch:       req.DeliveryBranch,
			targetBranch: req.TargetBranch,
			state:        domain.MergeTrainMRStateOpen,
		}
		r.mrsByID[mr.id] = mr
		r.mrByKey[req.MRKey] = mr
	} else if mr.state == domain.MergeTrainMRStateClosed {
		if !req.AllowReopen {
			return app.MergeTrainMRReceipt{}, app.ErrMergeTrainMRClosed
		}
		mr.state = domain.MergeTrainMRStateOpen
	}
	mr.baseRev = req.ExpectedBaseRevision
	mr.headRev = req.ExpectedHeadRevision
	mr.candidateGen = req.CandidateGen
	mr.approvalVersion = req.ApprovalVersion
	mr.ciStatus = r.ciDefaultStatus
	mr.ciBase = req.ExpectedBaseRevision
	mr.ciHead = req.ExpectedHeadRevision
	mr.ciCandidateGen = req.CandidateGen
	mr.ciApprovalVersion = req.ApprovalVersion
	mr.ciSummary = "ci " + string(r.ciDefaultStatus)
	if r.dropAfterUpsertMR {
		r.dropAfterUpsertMR = false
		return app.MergeTrainMRReceipt{}, errors.New("connection reset after MR created")
	}
	if r.upsertMROverride != nil {
		if rec, ok, err := r.upsertMROverride(req); ok {
			return rec, err
		}
	}
	return app.MergeTrainMRReceipt{MRID: mr.id, MRIID: mr.iid, MRURL: mr.url, Summary: "mr upserted"}, nil
}

func (r *testCASRecipient) InspectMR(_ context.Context, req app.MergeTrainInspectMRRequest) (app.MergeTrainMRObservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return app.MergeTrainMRObservation{}, errors.New("recipient unreachable")
	}
	if r.inspectMROverride != nil {
		if obs, ok, err := r.inspectMROverride(req); ok {
			return obs, err
		}
	}
	bare, err := r.bareFor(req.ProjectID)
	if err != nil {
		return app.MergeTrainMRObservation{}, err
	}
	targetHead, err := mtGitOutput(bare, "rev-parse", "refs/heads/"+req.TargetBranch)
	if err != nil {
		return app.MergeTrainMRObservation{}, err
	}
	mr := r.mrsByID[req.MRID]
	if mr == nil {
		mr = r.mrByKey[req.MRKey]
	}
	if mr == nil {
		return app.MergeTrainMRObservation{Exists: false, TargetHead: targetHead}, nil
	}
	return app.MergeTrainMRObservation{
		Exists:            true,
		MRID:              mr.id,
		MRIID:             mr.iid,
		MRURL:             mr.url,
		MRState:           mr.state,
		BaseRevision:      mr.baseRev,
		HeadRevision:      mr.headRev,
		CandidateGen:      mr.candidateGen,
		ApprovalVersion:   mr.approvalVersion,
		TargetHead:        targetHead,
		CIStatus:          mr.ciStatus,
		CIBaseRevision:    mr.ciBase,
		CIHeadRevision:    mr.ciHead,
		CICandidateGen:    mr.ciCandidateGen,
		CIApprovalVersion: mr.ciApprovalVersion,
		CISummary:         mr.ciSummary,
		MergedRevision:    mr.mergedRev,
	}, nil
}

func (r *testCASRecipient) MergeMR(_ context.Context, req app.MergeTrainMergeMRRequest) (app.MergeTrainMergeReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unavailable {
		return app.MergeTrainMergeReceipt{}, errors.New("recipient unreachable")
	}
	r.mergeCalls++
	bare, err := r.bareFor(req.ProjectID)
	if err != nil {
		return app.MergeTrainMergeReceipt{}, err
	}
	if r.onBeforeMergeCAS != nil {
		hook := r.onBeforeMergeCAS
		r.onBeforeMergeCAS = nil
		hook(bare, req)
	}
	mr := r.mrsByID[req.MRID]
	if mr == nil || mr.state != domain.MergeTrainMRStateOpen {
		return app.MergeTrainMergeReceipt{}, &app.DeliveryNotAppliedError{Reason: "MR not open"}
	}
	if mr.headRev != req.ExpectedHeadRevision {
		return app.MergeTrainMergeReceipt{}, app.ErrMergeTrainHeadMismatch
	}
	// Atomic CAS update-ref on bare repo: fails if refs/heads/<target> != ExpectedBaseRevision!
	liveBase, err := mtGitOutput(bare, "rev-parse", "refs/heads/"+req.TargetBranch)
	if err != nil {
		return app.MergeTrainMergeReceipt{}, err
	}
	if liveBase != req.ExpectedBaseRevision {
		return app.MergeTrainMergeReceipt{}, app.ErrMergeTrainBaseMismatch
	}
	if _, err := mtGitOutput(bare, "update-ref", "refs/heads/"+req.TargetBranch, req.ExpectedHeadRevision, req.ExpectedBaseRevision); err != nil {
		return app.MergeTrainMergeReceipt{}, app.ErrMergeTrainBaseMismatch
	}
	mr.state = domain.MergeTrainMRStateMerged
	mr.mergedRev = req.ExpectedHeadRevision
	r.successfulMerges++
	if r.dropAfterMergeMR {
		r.dropAfterMergeMR = false
		return app.MergeTrainMergeReceipt{}, errors.New("connection reset after merge applied")
	}
	return app.MergeTrainMergeReceipt{
		MergedRevision: mr.mergedRev,
		ExternalRef:    mr.url,
		Summary:        "merged atomically",
	}, nil
}

func (r *testCASRecipient) closeMRWithoutMerge(mrID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if mr := r.mrsByID[mrID]; mr != nil {
		mr.state = domain.MergeTrainMRStateClosed
	}
}

type testMTCheckRunner struct {
	mu           sync.Mutex
	defaultFn    func(req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error)
	namedFn      func(req app.DeliveryUnitVerifyRequest, name string) (app.DeliveryUnitCheckOutcome, error)
	defaultCalls int
	namedCalls   int
}

func (c *testMTCheckRunner) RunChecks(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
	c.mu.Lock()
	c.defaultCalls++
	fn := c.defaultFn
	c.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "checks passed"}, nil
}

func (c *testMTCheckRunner) RunNamedCheck(_ context.Context, req app.DeliveryUnitVerifyRequest, name string) (app.DeliveryUnitCheckOutcome, error) {
	c.mu.Lock()
	c.namedCalls++
	fn := c.namedFn
	c.mu.Unlock()
	if fn != nil {
		return fn(req, name)
	}
	return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "named check " + name + " passed"}, nil
}

type testMTReviewRunner struct {
	mu               sync.Mutex
	calls            int
	interactionCalls int
	fn               func(req app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error)
}

func (r *testMTReviewRunner) RunMergeTrainReview(_ context.Context, req app.MergeTrainReviewRequest) (app.DeliveryUnitReviewOutcome, error) {
	r.mu.Lock()
	r.calls++
	if req.FocusInteraction {
		r.interactionCalls++
	}
	fn := r.fn
	r.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: fmt.Sprintf("revmux-%d", r.calls), Summary: "revmux passed"}, nil
}

type mtAppEnv struct {
	t          *testing.T
	tmp        string
	bareRepo   string
	clone1     string
	clone2     string
	store      *store.Store
	workspaces *app.RequestWorkspaces
	projectID  string
	project2ID string
	recipient  *testCASRecipient
	checks     *testMTCheckRunner
	reviews    *testMTReviewRunner
	svc        *app.MergeTrainService
}

func setupMTAppEnv(t *testing.T, reviewMode domain.ReviewMode, atomicCAS bool, withTarget bool) *mtAppEnv {
	t.Helper()
	tmp := t.TempDir()
	bare := filepath.Join(tmp, "origin.git")
	mustMTGit(t, tmp, "init", "--bare", "--initial-branch=main", bare)
	clone1 := filepath.Join(tmp, "clone1")
	clone2 := filepath.Join(tmp, "clone2")
	mustMTGit(t, tmp, "clone", bare, clone1)
	if err := os.WriteFile(filepath.Join(clone1, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustMTGit(t, clone1, "add", "README.md")
	mustMTGit(t, clone1, "commit", "-m", "initial commit")
	mustMTGit(t, clone1, "push", "-u", "origin", "main")
	mustMTGit(t, tmp, "clone", bare, clone2)

	dataDir := filepath.Join(tmp, "artel-data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := app.NewRequestWorkspaces(st, dataDir)
	proj1 := registerMTProject(t, st, "proj1", clone1, reviewMode)
	proj2 := registerMTProject(t, st, "proj2", clone2, reviewMode)
	if reviewMode == domain.ReviewModeRevmux {
		ws.SetReviewPolicies(map[string]store.ReviewPolicy{
			proj1: {InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 5},
			proj2: {InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 5},
		})
	}

	rec := newTestCASRecipient(t, atomicCAS)
	rec.bindProjectBare(proj1, bare)
	rec.bindProjectBare(proj2, bare)
	chk := &testMTCheckRunner{}
	rev := &testMTReviewRunner{}

	opts := []app.MergeTrainServiceOption{
		app.WithMergeTrainCheckRunner(chk),
		app.WithMergeTrainReviewRunner(rev),
	}
	if withTarget {
		opts = append(opts, app.WithMergeTrainTarget(rec))
	}
	svc := app.NewMergeTrainService(st, ws, opts...)
	return &mtAppEnv{
		t: t, tmp: tmp, bareRepo: bare, clone1: clone1, clone2: clone2,
		store: st, workspaces: ws, projectID: proj1, project2ID: proj2,
		recipient: rec, checks: chk, reviews: rev, svc: svc,
	}
}

func (e *mtAppEnv) addIndependentRepoProject(name string, reviewMode domain.ReviewMode) string {
	e.t.Helper()
	bare := filepath.Join(e.tmp, name+"-origin.git")
	mustMTGit(e.t, e.tmp, "init", "--bare", "--initial-branch=main", bare)
	clone := filepath.Join(e.tmp, name+"-clone")
	mustMTGit(e.t, e.tmp, "clone", bare, clone)
	if err := os.WriteFile(filepath.Join(clone, "README.md"), []byte(name+"\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	mustMTGit(e.t, clone, "add", "README.md")
	mustMTGit(e.t, clone, "commit", "-m", "init "+name)
	mustMTGit(e.t, clone, "push", "-u", "origin", "main")
	projID := registerMTProject(e.t, e.store, name, clone, reviewMode)
	e.recipient.bindProjectBare(projID, bare)
	return projID
}

func registerMTProject(t *testing.T, st *store.Store, name, root string, mode domain.ReviewMode) string {
	t.Helper()
	id := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := st.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: id}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		p := domain.Project{ID: id, Name: name, RootPath: root, ReviewMode: mode, Version: 1}
		snap.Projects = append(snap.Projects, p)
		b, _ := json.Marshal(p)
		return store.Result{Status: 201, Body: b}, &store.Event{Action: "project_create", ProjectID: id, Timestamp: now}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *mtAppEnv) setPermissions(projID string, ver int64, pub, pr, merge bool) {
	e.t.Helper()
	if _, err := e.store.SetProjectDeliveryPolicy(e.t.Context(), projID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: ver, PublishBranch: &pub, CreatePullRequest: &pr, MergeTargetBranch: &merge,
	}); err != nil {
		e.t.Fatalf("set permissions: %v", err)
	}
}

func (e *mtAppEnv) createPendingReq(projID, goal string) string {
	e.t.Helper()
	res, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: goal, FlowTargetBranch: "main",
	})
	if err != nil {
		e.t.Fatalf("create req: %v", err)
	}
	var r domain.Request
	if err := json.Unmarshal(res.Body, &r); err != nil {
		e.t.Fatal(err)
	}
	return r.ID
}

func (e *mtAppEnv) finishReq(reqID, fileRel, content string) string {
	e.t.Helper()
	startRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		e.t.Fatalf("start req: %v", err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		e.t.Fatal(err)
	}
	cardRes, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Title: "Implement " + fileRel})
	if err != nil {
		e.t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, fileRel), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	mustMTGit(e.t, started.Workspace.Path, "add", fileRel)
	mustMTGit(e.t, started.Workspace.Path, "commit", "-m", "add "+fileRel)
	rev := mustMTGit(e.t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: rev}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"}); err != nil {
		e.t.Fatal(err)
	}
	if started.ReviewRequired {
		e.passReqReview(reqID, card.ID, rev)
	}
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "ok", Summary: "done " + fileRel,
	}); err != nil {
		e.t.Fatal(err)
	}
	return rev
}

func (e *mtAppEnv) passReqReview(reqID, _ string, rev string) {
	e.t.Helper()
	if _, err := e.workspaces.MutateRequest(e.t.Context(), store.RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "ok",
	}); err != nil {
		e.t.Fatalf("request-review: %v", err)
	}
	claimed, err := e.store.ClaimReview(e.t.Context(), e.projectID, 3)
	if err != nil || claimed == nil {
		e.t.Fatalf("claim review: %+v %v", claimed, err)
	}
	zero := 0
	if _, err := e.store.FinishReview(e.t.Context(), claimed, store.ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true,
		Sources:  &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{},
	}, 3); err != nil {
		e.t.Fatalf("finish review: %v", err)
	}
}

func (e *mtAppEnv) createClosedReq(projID, goal, fileRel, content string) string {
	id := e.createPendingReq(projID, goal)
	e.finishReq(id, fileRel, content)
	return id
}

func (e *mtAppEnv) enqueueItem(projID, reqID string, deps ...string) domain.MergeTrainItem {
	e.t.Helper()
	res, err := e.svc.EnqueueItem(e.t.Context(), uuid.NewV4().String(), store.EnqueueMergeTrainItemInput{
		Actor: domain.RequestOwner, ProjectID: projID, RequestID: reqID, TargetBranch: "main", DependsOn: deps,
	})
	if err != nil {
		e.t.Fatalf("enqueue %s: %v", reqID, err)
	}
	var d domain.MergeTrainItemDetail
	if err := json.Unmarshal(res.Body, &d); err != nil {
		e.t.Fatal(err)
	}
	return d.Item
}

func (e *mtAppEnv) pushExternalMainCommit(fileRel, content string) string {
	e.t.Helper()
	mustMTGit(e.t, e.clone2, "pull", "--ff-only", "origin", "main")
	if err := os.WriteFile(filepath.Join(e.clone2, fileRel), []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
	mustMTGit(e.t, e.clone2, "add", fileRel)
	mustMTGit(e.t, e.clone2, "commit", "-m", "external "+fileRel)
	rev := mustMTGit(e.t, e.clone2, "rev-parse", "HEAD")
	mustMTGit(e.t, e.clone2, "push", "origin", "main")
	return rev
}

func mtGitOutput(dir string, args ...string) (string, error) {
	// #nosec G204 -- Test helper invokes git in t.TempDir().
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel@example.test",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel@example.test",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func mustMTGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := mtGitOutput(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
