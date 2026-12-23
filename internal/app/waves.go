package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// WaveProjectInput declares one project referenced by a wave preview or version.
// Readiness, Git identity, and delivery permissions are never accepted from input;
// they are always evaluated authoritatively by arteld.
type WaveProjectInput struct {
	Key                   string                  `json:"key"`
	ProjectID             string                  `json:"project_id,omitempty"`
	Name                  string                  `json:"name,omitempty"`
	RootPath              string                  `json:"root_path,omitempty"`
	Description           *string                 `json:"description,omitempty"`
	ReviewMode            *domain.ReviewMode      `json:"review_mode,omitempty"`
	ExpectedHead          string                  `json:"expected_head,omitempty"`
	ExpectedRepoCommonDir string                  `json:"expected_repo_common_dir,omitempty"`
	ExpectedObjectFormat  string                  `json:"expected_object_format,omitempty"`
	Coordinator           *AttachProfileSelection `json:"coordinator,omitempty"`
	Developer             *AttachProfileSelection `json:"developer,omitempty"`
	Review                *AttachProfileSelection `json:"review,omitempty"`
	Research              *AttachProfileSelection `json:"research,omitempty"`
	DeliveryChecks        *AttachProfileSelection `json:"delivery_checks,omitempty"`
	MaxConcurrentRequests int                     `json:"max_concurrent_requests,omitempty"`
}

// WaveMergeConditionInput declares a read-only "merge first" precondition.
// It never grants merge or push permissions.
type WaveMergeConditionInput struct {
	TargetBranch      string   `json:"target_branch"`
	RequiredRevisions []string `json:"required_revisions,omitempty"`
	RequiredItemKeys  []string `json:"required_item_keys,omitempty"`
}

// WaveItemInput declares one planned work item in a wave specification.
type WaveItemInput struct {
	Key                  string                    `json:"key"`
	ProjectKey           string                    `json:"project_key"`
	Goal                 string                    `json:"goal"`
	EpicKey              string                    `json:"epic_key,omitempty"`
	ExpectedBaseRevision string                    `json:"expected_base_revision,omitempty"`
	ReviewRequired       bool                      `json:"review_required,omitempty"`
	DependsOn            []string                  `json:"depends_on,omitempty"`
	MergeConditions      []WaveMergeConditionInput `json:"merge_conditions,omitempty"`
}

// WaveSpecInput is the owner input for previewing or creating a versioned wave.
type WaveSpecInput struct {
	Title    string             `json:"title"`
	EpicKey  string             `json:"epic_key,omitempty"`
	Projects []WaveProjectInput `json:"projects"`
	Items    []WaveItemInput    `json:"items"`
}

// ReviseWaveRequest appends a new immutable version to an existing wave with
// optimistic concurrency on ExpectedVersion.
type ReviseWaveRequest struct {
	ExpectedVersion int64              `json:"expected_version"`
	Title           string             `json:"title"`
	EpicKey         string             `json:"epic_key,omitempty"`
	Projects        []WaveProjectInput `json:"projects"`
	Items           []WaveItemInput    `json:"items"`
}

// Spec converts a revision request into its underlying WaveSpecInput.
func (r ReviseWaveRequest) Spec() WaveSpecInput {
	return WaveSpecInput{
		Title:    r.Title,
		EpicKey:  r.EpicKey,
		Projects: r.Projects,
		Items:    r.Items,
	}
}

// WaveService evaluates read-only cross-project wave previews using shared
// ACPRuntime snapshots and Card 05 attachment checks, persists immutable wave
// versions, and records atomic owner decisions without side-effect launches.
type WaveService struct {
	store          *store.Store
	runtime        *ACPRuntime
	attachment     *ProjectAttachmentService
	readiness      *ProjectReadiness
	checkAdmission func() error
	approveSem     chan struct{}

	// testHookAfterReceiptMiss allows white-box tests to deterministically
	// sequence concurrent same-UUID callers after both miss the initial
	// LookupMutationReceipt and before the second reads wave state from DB.
	testHookAfterReceiptMiss func(context.Context)

	// testHookBeforeDecideWrite allows white-box tests to deterministically
	// synchronize strictly after recheckWaveApprovalGitBeforeWrite succeeds
	// and immediately before DecideWaveWithGuard opens its SQLite write tx.
	testHookBeforeDecideWrite func(context.Context)
}

// NewWaveService constructs a WaveService backed by the shared store,
// ProjectAttachmentService, and ProjectReadiness diagnostics.
func NewWaveService(
	s *store.Store,
	attachment *ProjectAttachmentService,
	readiness *ProjectReadiness,
	checkAdmission func() error,
) *WaveService {
	if readiness == nil && attachment != nil {
		readiness = attachment.readiness
	}
	var runtime *ACPRuntime
	if attachment != nil && attachment.runtime != nil {
		runtime = attachment.runtime
	} else if readiness != nil && readiness.runtime != nil {
		runtime = readiness.runtime
	}
	return &WaveService{
		store:          s,
		runtime:        runtime,
		attachment:     attachment,
		readiness:      readiness,
		checkAdmission: checkAdmission,
		approveSem:     make(chan struct{}, 1),
	}
}

func (svc *WaveService) checkDaemonAdmission() error {
	if svc == nil || svc.checkAdmission == nil {
		return nil
	}
	if err := svc.checkAdmission(); err != nil {
		return &domain.Error{Code: "daemon_unavailable", Message: "daemon is shutting down"}
	}
	return nil
}

// Preview evaluates a wave specification completely read-only without creating
// projects, bindings, requests, worktrees, or launching any agent/revmux process.
func (svc *WaveService) Preview(ctx context.Context, spec WaveSpecInput) (domain.WaveVersion, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return domain.WaveVersion{}, err
	}
	normalized, topoOrder, err := normalizeAndValidateWaveSpec(spec)
	if err != nil {
		return domain.WaveVersion{}, err
	}
	return svc.evaluateWaveVersion(ctx, normalized, topoOrder, nil, nil)
}

// Create evaluates spec and atomically persists a new wave and its immutable
// version 1 together with an audit event and mutation receipt.
func (svc *WaveService) Create(ctx context.Context, actor, key, method, path string, spec WaveSpecInput) (store.Result, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	if err := domain.ValidateWaveActor(actor); err != nil {
		return store.Result{}, err
	}
	if !validCanonicalNonNilUUID(key) {
		return store.Result{}, domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	normalized, topoOrder, err := normalizeAndValidateWaveSpec(spec)
	if err != nil {
		return store.Result{}, err
	}
	m, err := buildWaveMutation(key, method, path, normalized)
	if err != nil {
		return store.Result{}, err
	}
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		return existing, nil
	}
	version, err := svc.evaluateWaveVersion(ctx, normalized, topoOrder, nil, nil)
	if err != nil {
		return store.Result{}, err
	}
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	return svc.store.CreateWave(ctx, actor, m, version)
}

// Revise evaluates an updated wave specification against an existing wave,
// computes diffs and selective per-item re-approval states, and atomically
// appends immutable version ExpectedVersion+1.
func (svc *WaveService) Revise(ctx context.Context, actor, waveID, key, method, path string, req ReviseWaveRequest) (store.Result, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	if err := domain.ValidateWaveActor(actor); err != nil {
		return store.Result{}, err
	}
	if !validCanonicalNonNilUUID(waveID) {
		return store.Result{}, domain.Invalid("canonical wave UUID required")
	}
	if !validCanonicalNonNilUUID(key) {
		return store.Result{}, domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	if req.ExpectedVersion < 1 {
		return store.Result{}, domain.Invalid("positive expected_version required")
	}
	normalizedSpec, topoOrder, err := normalizeAndValidateWaveSpec(req.Spec())
	if err != nil {
		return store.Result{}, err
	}
	normalizedReq := ReviseWaveRequest{
		ExpectedVersion: req.ExpectedVersion,
		Title:           normalizedSpec.Title,
		EpicKey:         normalizedSpec.EpicKey,
		Projects:        normalizedSpec.Projects,
		Items:           normalizedSpec.Items,
	}
	m, err := buildWaveMutation(key, method, path, normalizedReq)
	if err != nil {
		return store.Result{}, err
	}
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		return existing, nil
	}
	if svc.testHookAfterReceiptMiss != nil {
		svc.testHookAfterReceiptMiss(ctx)
	}
	base, err := svc.store.LoadWaveRevisionBase(ctx, waveID)
	if err != nil {
		return store.Result{}, err
	}
	if err := domain.CheckWaveVersion(req.ExpectedVersion, base.Wave.CurrentVersion); err != nil {
		return svc.replayReceiptOrError(ctx, m, err)
	}
	version, err := svc.evaluateWaveVersion(ctx, normalizedSpec, topoOrder, &base.PreviousVersion, base.LatestApproved)
	if err != nil {
		return store.Result{}, err
	}
	var expectedApprovedVersion int64
	if base.LatestApproved != nil {
		expectedApprovedVersion = base.LatestApproved.WaveVersion
	}
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	return svc.store.AppendWaveVersion(ctx, actor, waveID, m, req.ExpectedVersion, expectedApprovedVersion, version)
}

func (svc *WaveService) replayReceiptOrError(ctx context.Context, m store.Mutation, origErr error) (store.Result, error) {
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		return existing, nil
	}
	return store.Result{}, origErr
}

// Decide records the owner's single atomic decision for one exact wave version.
// Fresh approvals re-evaluate current local conditions for ready items (HEAD,
// profiles, boundaries, permissions, and shared-repo limits) without starting
// any work and atomically re-verify DB and runtime freshness inside SQLite,
// while exact UUID replays of already-recorded decisions and reject/cancel
// decisions remain available after later drift.
func (svc *WaveService) Decide(ctx context.Context, actor, waveID, key, method, path string, in store.DecideWaveInput) (store.Result, error) {
	if err := svc.checkDaemonAdmission(); err != nil {
		return store.Result{}, err
	}
	if err := validateWaveDecisionRequest(actor, waveID, key, in); err != nil {
		return store.Result{}, err
	}
	m, err := buildWaveMutation(key, method, path, in)
	if err != nil {
		return store.Result{}, err
	}
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		return existing, nil
	}
	if svc.testHookAfterReceiptMiss != nil {
		svc.testHookAfterReceiptMiss(ctx)
	}
	if in.Decision == domain.WaveDecisionApproved {
		eval, err := svc.verifyWaveApprovalFreshness(ctx, waveID, in)
		if err != nil {
			return svc.replayReceiptOrError(ctx, m, err)
		}
		if err := svc.checkDaemonAdmission(); err != nil {
			return store.Result{}, err
		}
		return svc.approveWaveWithLockedHeads(ctx, actor, waveID, m, in, eval)
	}
	return svc.store.DecideWaveWithGuard(ctx, actor, waveID, m, in, nil)
}

func lockedHeadTargetsForWave(eval waveEvaluationResult) []worktree.LockedHeadTarget {
	targets := make([]worktree.LockedHeadTarget, 0, len(eval.version.Projects))
	for _, p := range eval.version.Projects {
		if p.Status != domain.WavePreviewReady {
			continue
		}
		targets = append(targets, worktree.LockedHeadTarget{
			RootPath:      p.RootPath,
			RepoCommonDir: p.RepoCommonDir,
			ExpectedHead:  p.ObservedHead,
		})
	}
	return targets
}

// approveWaveWithLockedHeads protects all verified project HEADs with
// verify-only Git ref locks until after SQLite commit or rollback, rechecking
// repo identity, paths, and shared-repo limits under those locks before opening
// the SQLite write transaction.
func (svc *WaveService) approveWaveWithLockedHeads(
	ctx context.Context,
	actor, waveID string,
	m store.Mutation,
	in store.DecideWaveInput,
	eval waveEvaluationResult,
) (store.Result, error) {
	if svc.approveSem != nil {
		select {
		case svc.approveSem <- struct{}{}:
			defer func() { <-svc.approveSem }()
		case <-ctx.Done():
			return store.Result{}, ctx.Err()
		}
	}
	if existing, found, err := svc.store.LookupMutationReceipt(ctx, m); err != nil {
		return store.Result{}, err
	} else if found {
		return existing, nil
	}
	if svc.runtime != nil && svc.runtime.Snapshot() != eval.snap {
		return svc.replayReceiptOrError(ctx, m, waveConditionChangedConflict(eval.currentVersion))
	}
	if !svc.verifyWaveEnvStable(eval) {
		return svc.replayReceiptOrError(ctx, m, waveConditionChangedConflict(eval.currentVersion))
	}
	eval.topology = make(waveTopology)
	_, perTimeout := currentRepoInspector()
	var res store.Result
	err := worktree.WithLockedHeads(ctx, lockedHeadTargetsForWave(eval), perTimeout, func() error {
		if err := svc.recheckWaveApprovalGitBeforeWrite(ctx, eval); err != nil {
			return err
		}
		if svc.testHookBeforeDecideWrite != nil {
			svc.testHookBeforeDecideWrite(ctx)
		}
		guard := svc.buildWaveDecisionCommitGuard(eval)
		var decErr error
		res, decErr = svc.store.DecideWaveWithGuard(ctx, actor, waveID, m, in, guard)
		return decErr
	})
	if err != nil {
		if ctx.Err() != nil {
			return store.Result{}, ctx.Err()
		}
		if errors.Is(err, worktree.ErrRevisionMismatch) ||
			errors.Is(err, worktree.ErrInvalidRepository) ||
			errors.Is(err, worktree.ErrUnsafePath) ||
			errors.Is(err, context.DeadlineExceeded) {
			return svc.replayReceiptOrError(ctx, m, waveConditionChangedConflict(eval.currentVersion))
		}
		return svc.replayReceiptOrError(ctx, m, err)
	}
	return res, nil
}

func validateWaveDecisionRequest(actor, waveID, key string, in store.DecideWaveInput) error {
	if err := domain.ValidateWaveActor(actor); err != nil {
		return err
	}
	if !validCanonicalNonNilUUID(waveID) {
		return domain.Invalid("canonical wave UUID required")
	}
	if !validCanonicalNonNilUUID(key) {
		return domain.Invalid("Idempotency-Key must be a canonical UUID")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if in.ExpectedDigest == "" {
		return domain.Invalid("expected_digest is required")
	}
	if !domain.ValidWaveDigest(in.ExpectedDigest) {
		return domain.Invalid("expected_digest must be a 64-character lowercase hex digest")
	}
	if !domain.ValidWaveDecision(in.Decision) {
		return domain.Invalid("decision must be approved, rejected, or cancelled")
	}
	if !utf8.ValidString(in.Comment) || len(in.Comment) > domain.WaveMaxCommentBytes || strings.ContainsRune(in.Comment, 0) {
		return domain.Invalid("comment must be valid UTF-8 within 4096 bytes")
	}
	return nil
}

func (svc *WaveService) verifyWaveApprovalFreshness(ctx context.Context, waveID string, in store.DecideWaveInput) (waveEvaluationResult, error) {
	base, err := svc.store.LoadWaveRevisionBase(ctx, waveID)
	if err != nil {
		return waveEvaluationResult{}, err
	}
	if err := domain.CheckWaveVersion(in.ExpectedVersion, base.Wave.CurrentVersion); err != nil {
		return waveEvaluationResult{}, err
	}
	stored := base.PreviousVersion
	if in.ExpectedDigest != stored.Digest {
		return waveEvaluationResult{}, &domain.Error{
			Code:              "conflict",
			Message:           "wave version digest does not match expected_digest",
			CurrentVersion:    base.Wave.CurrentVersion,
			HasCurrentVersion: true,
		}
	}
	if base.Wave.LatestDecisionVersion == in.ExpectedVersion {
		return waveEvaluationResult{}, &domain.Error{
			Code:              "conflict",
			Message:           "wave version already decided",
			CurrentVersion:    base.Wave.CurrentVersion,
			HasCurrentVersion: true,
		}
	}
	if stored.ReadyItems == 0 {
		return waveEvaluationResult{}, domain.Conflict("wave version has no ready work items to approve")
	}
	rebuilt, topoOrder, err := rebuildWaveSpecForApprovalCheck(stored)
	if err != nil {
		return waveEvaluationResult{}, err
	}
	eval, err := svc.evaluateWaveVersionWithState(ctx, rebuilt, topoOrder, nil, base.LatestApproved)
	if err != nil {
		return waveEvaluationResult{}, err
	}
	if err := compareWaveReadyConditions(base.Wave.CurrentVersion, stored, eval.version); err != nil {
		return waveEvaluationResult{}, err
	}
	eval.currentVersion = base.Wave.CurrentVersion
	return eval, nil
}

func waveConditionChangedConflict(currentVersion int64) error {
	return &domain.Error{
		Code:              "conflict",
		Message:           "wave conditions changed since preview; revise wave before approving",
		CurrentVersion:    currentVersion,
		HasCurrentVersion: true,
	}
}

func (svc *WaveService) waveWorktreeManager(snap *ACPRuntimeSnapshot) worktree.Manager {
	dataDir := ""
	switch {
	case svc.attachment != nil && svc.attachment.dataDir() != "":
		dataDir = svc.attachment.dataDir()
	case svc.readiness != nil && svc.readiness.paths.DataDir != "":
		dataDir = svc.readiness.paths.DataDir
	case svc.store != nil:
		dataDir = svc.store.DataDir()
	}
	var forbidden []string
	if snap != nil {
		forbidden = snap.ForbiddenRoots
	}
	return worktree.Manager{
		Store:          svc.store,
		DataDir:        dataDir,
		ForbiddenRoots: forbidden,
	}
}

// recheckWaveApprovalGitBeforeWrite performs a bounded read-only Git
// verification strictly after the final daemon admission callback and
// immediately before DecideWaveWithGuard opens its SQLite transaction,
// catching late HEAD moves, same-HEAD repository swaps, and neighbor root
// changes without executing Git inside SQLite.
func (svc *WaveService) recheckWaveApprovalGitBeforeWrite(ctx context.Context, eval waveEvaluationResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !svc.verifyWaveEnvStable(eval) {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	recheckedRepos := make(map[string]string, len(eval.version.Projects))
	manager := svc.waveWorktreeManager(eval.snap)
	_, perTimeout := currentRepoInspector()

	for _, p := range eval.version.Projects {
		if p.Status != domain.WavePreviewReady {
			continue
		}
		if err := recheckWaveProjectGitState(ctx, manager, perTimeout, p, eval); err != nil {
			return err
		}
		if err := eval.refreshWaveBoundaries(ctx, p); err != nil {
			return err
		}
		recheckedRepos[p.RootPath] = p.RepoCommonDir
	}

	if !eval.topology.rememberPeers(eval, recheckedRepos) {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	recheckProjects := slices.Clone(eval.version.Projects)
	if err := applySharedRepoLimits(
		ctx,
		eval.snap,
		eval.projectsList,
		eval.bindingsByID,
		eval.repoWork,
		recheckedRepos,
		map[string]bool{},
		recheckProjects,
		eval.projectHasReadyItem,
	); err != nil {
		return err
	}
	for i, p := range eval.version.Projects {
		if p.Status != domain.WavePreviewReady {
			continue
		}
		if recheckProjects[i].SharedRepoGroupLimit != p.SharedRepoGroupLimit {
			return waveConditionChangedConflict(eval.currentVersion)
		}
	}
	if !svc.verifyWaveEnvStable(eval) {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	return nil
}

func recheckWaveProjectGitState(
	ctx context.Context,
	manager worktree.Manager,
	perTimeout time.Duration,
	p domain.WaveProjectSpec,
	eval waveEvaluationResult,
) error {
	gitID, hasID := eval.gitIdentities[p.Key]
	if !hasID || !gitID.verify() {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	id, ok := inspectWaveRepoWithTimeout(ctx, p.RootPath)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !ok || id.CommonDir != p.RepoCommonDir || id.ObjectFormat != p.ObjectFormat {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	budget, err := boundedRepoInspectBudget(ctx, perTimeout)
	if err != nil {
		return err
	}
	subCtx, cancel := context.WithTimeout(ctx, budget)
	ws := manager.InspectProject(subCtx, p.RootPath)
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(ws.Issues) > 0 || !ws.GitRepository || !ws.HeadCommitPresent || !ws.WorktreeConstraintsOK ||
		ws.HeadRevision != p.ObservedHead || ws.RepoCommonDir != p.RepoCommonDir || ws.ObjectFormat != p.ObjectFormat {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	if !gitID.verify() {
		return waveConditionChangedConflict(eval.currentVersion)
	}
	return nil
}

func (svc *WaveService) buildWaveDecisionCommitGuard(eval waveEvaluationResult) *store.WaveDecisionCommitGuard {
	guard := &store.WaveDecisionCommitGuard{
		Projects:        make([]store.WaveProjectCommitSnapshot, 0, len(eval.version.Projects)),
		RepoStateDigest: eval.repoStateDigest,
		CheckEnvFresh: func() bool {
			return svc.verifyWaveEnvStable(eval)
		},
	}
	if svc.runtime != nil {
		expectedSnap := eval.snap
		guard.CheckRuntimeFresh = func() bool {
			return svc.runtime.Snapshot() == expectedSnap
		}
	}
	for _, p := range eval.version.Projects {
		snap := store.WaveProjectCommitSnapshot{
			ProjectKey:          p.Key,
			Kind:                p.Kind,
			ProjectID:           p.ProjectID,
			Name:                p.Name,
			Description:         p.Description,
			RootPath:            p.RootPath,
			ReviewMode:          p.ReviewMode,
			DeliveryPermissions: p.DeliveryPermissions,
		}
		if p.Kind != domain.WaveProjectAttachNew {
			if b, ok := eval.bindingsByID[p.ProjectID]; ok {
				snap.HasDurableBinding = true
				snap.DurableBinding = b
			}
		}
		guard.Projects = append(guard.Projects, snap)
	}
	return guard
}

func attachSelectionFromProfileRef(ref *domain.ProfileRef) *AttachProfileSelection {
	if ref == nil {
		return nil
	}
	return &AttachProfileSelection{Name: ref.Name, Version: ref.Version}
}

func waveProjectInputFromSpec(p domain.WaveProjectSpec) WaveProjectInput {
	reviewMode := p.ReviewMode
	in := WaveProjectInput{
		Key:                   p.Key,
		ProjectID:             p.ProjectID,
		RootPath:              p.RootPath,
		ReviewMode:            &reviewMode,
		ExpectedHead:          p.ObservedHead,
		ExpectedRepoCommonDir: p.RepoCommonDir,
		ExpectedObjectFormat:  p.ObjectFormat,
	}
	if p.Kind == domain.WaveProjectExisting {
		return in
	}
	in.Name = p.Name
	if p.Kind == domain.WaveProjectAttachNew && p.Description != "" {
		desc := p.Description
		in.Description = &desc
	}
	in.Coordinator = attachSelectionFromProfileRef(p.Profiles.Coordinator)
	in.Developer = attachSelectionFromProfileRef(p.Profiles.Developer)
	in.Review = attachSelectionFromProfileRef(p.Profiles.Review)
	in.Research = attachSelectionFromProfileRef(p.Profiles.Research)
	in.DeliveryChecks = attachSelectionFromProfileRef(p.Profiles.DeliveryChecks)
	in.MaxConcurrentRequests = effectiveWaveLimit(p.MaxConcurrentRequests)
	return in
}

func waveItemInputFromSpec(item domain.WaveWorkItem) WaveItemInput {
	conds := make([]WaveMergeConditionInput, len(item.MergeConditions))
	for i, mc := range item.MergeConditions {
		conds[i] = WaveMergeConditionInput{
			TargetBranch:      mc.TargetBranch,
			RequiredRevisions: slices.Clone(mc.RequiredRevisions),
			RequiredItemKeys:  slices.Clone(mc.RequiredItemKeys),
		}
	}
	return WaveItemInput{
		Key:                  item.Key,
		ProjectKey:           item.ProjectKey,
		Goal:                 item.Goal,
		EpicKey:              item.EpicKey,
		ExpectedBaseRevision: item.ExpectedBaseRevision,
		ReviewRequired:       item.ReviewRequired,
		DependsOn:            slices.Clone(item.DependsOn),
		MergeConditions:      conds,
	}
}

func rebuildWaveSpecForApprovalCheck(stored domain.WaveVersion) (WaveSpecInput, []int, error) {
	readyProjectKeys := make(map[string]bool, len(stored.Projects))
	readyItems := make([]WaveItemInput, 0, len(stored.Items))
	itemIndex := make(map[string]int, len(stored.Items))
	for _, item := range stored.Items {
		if item.Status != domain.WavePreviewReady {
			continue
		}
		readyProjectKeys[item.ProjectKey] = true
		itemIndex[item.Key] = len(readyItems)
		readyItems = append(readyItems, waveItemInputFromSpec(item))
	}
	readyProjects := make([]WaveProjectInput, 0, len(readyProjectKeys))
	for _, p := range stored.Projects {
		if p.Status != domain.WavePreviewReady || !readyProjectKeys[p.Key] {
			continue
		}
		readyProjects = append(readyProjects, waveProjectInputFromSpec(p))
	}
	edges, err := buildWaveItemDependencyEdges(readyItems, itemIndex)
	if err != nil {
		return WaveSpecInput{}, nil, err
	}
	topoOrder, err := topoSortWaveItems(edges)
	if err != nil {
		return WaveSpecInput{}, nil, err
	}
	return WaveSpecInput{
		Title:    stored.Title,
		EpicKey:  stored.EpicKey,
		Projects: readyProjects,
		Items:    readyItems,
	}, topoOrder, nil
}

func compareWaveReadyConditions(currentVersion int64, stored, live domain.WaveVersion) error {
	storedProjs := make(map[string]domain.WaveProjectSpec, len(stored.Projects))
	for _, p := range stored.Projects {
		storedProjs[p.Key] = p
	}
	liveProjs := make(map[string]domain.WaveProjectSpec, len(live.Projects))
	for _, p := range live.Projects {
		liveProjs[p.Key] = p
	}
	liveItems := make(map[string]domain.WaveWorkItem, len(live.Items))
	for _, item := range live.Items {
		liveItems[item.Key] = item
	}
	for _, storedItem := range stored.Items {
		if storedItem.Status != domain.WavePreviewReady {
			continue
		}
		storedProj := storedProjs[storedItem.ProjectKey]
		liveProj, hasProj := liveProjs[storedItem.ProjectKey]
		liveItem, hasItem := liveItems[storedItem.Key]
		if !hasProj || !hasItem ||
			liveProj.Status != domain.WavePreviewReady ||
			liveProj.ConditionDigest != storedProj.ConditionDigest ||
			liveItem.Status != domain.WavePreviewReady ||
			liveItem.ConditionDigest != storedItem.ConditionDigest {
			return &domain.Error{
				Code:              "conflict",
				Message:           "wave conditions changed since preview; revise wave before approving",
				CurrentVersion:    currentVersion,
				HasCurrentVersion: true,
			}
		}
	}
	return nil
}

// List returns all recorded waves ordered by most recently updated first.
func (svc *WaveService) List(ctx context.Context) ([]domain.Wave, error) {
	return svc.store.ListWaves(ctx)
}

// Get returns a wave together with its current version and default bounded
// history page of versions, decisions, and events.
func (svc *WaveService) Get(ctx context.Context, waveID string) (domain.WaveView, error) {
	return svc.GetPage(ctx, waveID, store.WaveViewQuery{})
}

// GetPage returns a wave together with its authoritative current version and
// bounded paginated slices of versions, decisions, and events.
func (svc *WaveService) GetPage(ctx context.Context, waveID string, q store.WaveViewQuery) (domain.WaveView, error) {
	if !validCanonicalNonNilUUID(waveID) {
		return domain.WaveView{}, domain.Invalid("canonical wave UUID required")
	}
	return svc.store.GetWaveViewPage(ctx, waveID, q)
}

func buildWaveMutation(key, method, path string, payload any) (store.Mutation, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return store.Mutation{}, err
	}
	sum := sha256.Sum256(raw)
	return store.Mutation{
		Key:    key,
		Method: method,
		Path:   path,
		Hash:   hex.EncodeToString(sum[:]),
	}, nil
}

func waveProjectHasAttachFields(p WaveProjectInput) bool {
	return p.Coordinator != nil ||
		p.Developer != nil ||
		p.Review != nil ||
		p.Research != nil ||
		p.DeliveryChecks != nil ||
		p.MaxConcurrentRequests != 0
}

func normalizeAndValidateWaveSpec(spec WaveSpecInput) (WaveSpecInput, []int, error) {
	if err := domain.ValidateText(spec.Title, 1, domain.WaveMaxTitleRunes); err != nil || strings.ContainsRune(spec.Title, 0) {
		return WaveSpecInput{}, nil, domain.Invalid("wave title must be 1 to 200 valid UTF-8 characters")
	}
	if spec.EpicKey != "" && !domain.ValidEpicKey(spec.EpicKey) {
		return WaveSpecInput{}, nil, domain.Invalid("invalid wave epic_key")
	}
	projects, projIndex, err := normalizeWaveProjects(spec.Projects)
	if err != nil {
		return WaveSpecInput{}, nil, err
	}
	items, topoOrder, referencedProjects, err := normalizeWaveItems(spec.Items, projIndex)
	if err != nil {
		return WaveSpecInput{}, nil, err
	}
	for _, p := range projects {
		if !referencedProjects[p.Key] {
			return WaveSpecInput{}, nil, domain.Invalid("unreferenced project key in wave: " + p.Key)
		}
	}
	return WaveSpecInput{
		Title:    spec.Title,
		EpicKey:  spec.EpicKey,
		Projects: projects,
		Items:    items,
	}, topoOrder, nil
}

func normalizeWaveProjects(in []WaveProjectInput) ([]WaveProjectInput, map[string]int, error) {
	if len(in) < 1 || len(in) > domain.WaveMaxProjects {
		return nil, nil, domain.Invalid("wave requires 1 to 32 projects")
	}
	out := make([]WaveProjectInput, len(in))
	byKey := make(map[string]int, len(in))
	seenIDs := make(map[string]bool, len(in))
	seenRoots := make(map[string]bool, len(in))
	for i, p := range in {
		if !domain.ValidWaveKey(p.Key) {
			return nil, nil, domain.Invalid("invalid wave project key")
		}
		if _, dup := byKey[p.Key]; dup {
			return nil, nil, domain.Invalid("duplicate wave project key")
		}
		byKey[p.Key] = i
		normalized, err := normalizeWaveProjectInput(p)
		if err != nil {
			return nil, nil, err
		}
		if normalized.ProjectID != "" {
			if seenIDs[normalized.ProjectID] {
				return nil, nil, domain.Invalid("duplicate project_id in wave")
			}
			seenIDs[normalized.ProjectID] = true
		}
		if normalized.RootPath != "" {
			if seenRoots[normalized.RootPath] {
				return nil, nil, domain.Invalid("duplicate root_path in wave")
			}
			seenRoots[normalized.RootPath] = true
		}
		out[i] = normalized
	}
	return out, byKey, nil
}

func normalizeWaveProjectInput(p WaveProjectInput) (WaveProjectInput, error) {
	if err := validateWaveProjectExpectations(p); err != nil {
		return WaveProjectInput{}, err
	}
	hasAttach := waveProjectHasAttachFields(p)
	if err := validateWaveProjectIdentity(p); err != nil {
		return WaveProjectInput{}, err
	}
	if p.ProjectID != "" && !hasAttach {
		return p, nil
	}
	return validateWaveProjectProfiles(p)
}

func validateWaveProjectExpectations(p WaveProjectInput) error {
	if p.ReviewMode != nil && !domain.ValidReviewMode(*p.ReviewMode) {
		return domain.Invalid("invalid project review_mode")
	}
	if p.ExpectedHead != "" && !domain.ValidGitRevision(p.ExpectedHead) {
		return domain.Invalid("expected_head must be a 40- or 64-character lowercase hex revision")
	}
	if p.ExpectedRepoCommonDir != "" && !validCleanAbsolutePathArg(p.ExpectedRepoCommonDir) {
		return domain.Invalid("expected_repo_common_dir must be a clean absolute path")
	}
	if p.ExpectedObjectFormat != "" && p.ExpectedObjectFormat != "sha1" && p.ExpectedObjectFormat != "sha256" {
		return domain.Invalid("expected_object_format must be sha1 or sha256")
	}
	return nil
}

func validateWaveProjectIdentity(p WaveProjectInput) error {
	if p.ProjectID != "" {
		if !validCanonicalNonNilUUID(p.ProjectID) {
			return domain.Invalid("invalid project_id UUID")
		}
		if p.Name != "" || p.Description != nil {
			return domain.Invalid("name and description cannot be set when referencing an existing project_id")
		}
		if p.RootPath != "" && !validCleanAbsolutePathArg(p.RootPath) {
			return domain.Invalid("root_path must be a clean absolute path")
		}
		return nil
	}
	if err := domain.ValidateText(p.Name, 1, 120); err != nil || strings.ContainsRune(p.Name, 0) {
		return domain.Invalid("new wave project name must be 1 to 120 valid UTF-8 characters")
	}
	if !validCleanAbsolutePathArg(p.RootPath) {
		return domain.Invalid("new wave project root_path must be a clean absolute path")
	}
	if p.Description != nil && (!utf8.ValidString(*p.Description) || len(*p.Description) > 16*1024 || strings.ContainsRune(*p.Description, 0)) {
		return domain.Invalid("project description must be valid UTF-8 within 16 KiB")
	}
	return nil
}

func validateWaveProjectProfiles(p WaveProjectInput) (WaveProjectInput, error) {
	if p.Coordinator == nil || p.Developer == nil {
		return WaveProjectInput{}, domain.Invalid("project attachment requires coordinator and developer profiles")
	}
	if err := validateProfileSelection(*p.Coordinator, "coordinator"); err != nil {
		return WaveProjectInput{}, err
	}
	if err := validateProfileSelection(*p.Developer, "developer"); err != nil {
		return WaveProjectInput{}, err
	}
	if err := validateOptionalProfileSelection(p.Review, "review"); err != nil {
		return WaveProjectInput{}, err
	}
	if err := validateOptionalProfileSelection(p.Research, "research"); err != nil {
		return WaveProjectInput{}, err
	}
	if err := validateOptionalProfileSelection(p.DeliveryChecks, "delivery_checks"); err != nil {
		return WaveProjectInput{}, err
	}
	if p.MaxConcurrentRequests == 0 {
		p.MaxConcurrentRequests = 1
	}
	if p.MaxConcurrentRequests < 1 || p.MaxConcurrentRequests > domain.MaxProjectConcurrentRequests {
		return WaveProjectInput{}, domain.Invalid("max_concurrent_requests must be between 1 and 8")
	}
	return p, nil
}

func normalizeWaveItems(in []WaveItemInput, projIndex map[string]int) ([]WaveItemInput, []int, map[string]bool, error) {
	if len(in) < 1 || len(in) > domain.WaveMaxItems {
		return nil, nil, nil, domain.Invalid("wave requires 1 to 64 work items")
	}
	out, itemIndex, referencedProjects, err := validateWaveItemBasics(in, projIndex)
	if err != nil {
		return nil, nil, nil, err
	}
	edges, err := buildWaveItemDependencyEdges(out, itemIndex)
	if err != nil {
		return nil, nil, nil, err
	}
	topoOrder, err := topoSortWaveItems(edges)
	if err != nil {
		return nil, nil, nil, err
	}
	return out, topoOrder, referencedProjects, nil
}

func validateWaveItemBasics(in []WaveItemInput, projIndex map[string]int) ([]WaveItemInput, map[string]int, map[string]bool, error) {
	out := make([]WaveItemInput, len(in))
	itemIndex := make(map[string]int, len(in))
	referencedProjects := make(map[string]bool, len(projIndex))
	for i, item := range in {
		if !domain.ValidWaveKey(item.Key) {
			return nil, nil, nil, domain.Invalid("invalid wave item key")
		}
		if _, dup := itemIndex[item.Key]; dup {
			return nil, nil, nil, domain.Invalid("duplicate wave item key")
		}
		if _, ok := projIndex[item.ProjectKey]; !ok {
			return nil, nil, nil, domain.Invalid("wave item references unknown project_key")
		}
		if !utf8.ValidString(item.Goal) || len(item.Goal) > domain.WaveMaxGoalBytes || strings.ContainsRune(item.Goal, 0) || strings.TrimSpace(item.Goal) == "" {
			return nil, nil, nil, domain.Invalid("wave item goal must be non-empty UTF-8 within 16 KiB")
		}
		if item.EpicKey != "" && !domain.ValidEpicKey(item.EpicKey) {
			return nil, nil, nil, domain.Invalid("invalid wave item epic_key")
		}
		if item.ExpectedBaseRevision != "" && !domain.ValidGitRevision(item.ExpectedBaseRevision) {
			return nil, nil, nil, domain.Invalid("expected_base_revision must be a 40- or 64-character lowercase hex revision")
		}
		if len(item.MergeConditions) > domain.WaveMaxMergeConditions {
			return nil, nil, nil, domain.Invalid("too many merge_conditions on wave item")
		}
		itemIndex[item.Key] = i
		referencedProjects[item.ProjectKey] = true
		out[i] = item
	}
	return out, itemIndex, referencedProjects, nil
}

func buildWaveItemDependencyEdges(items []WaveItemInput, itemIndex map[string]int) ([][]int, error) {
	edges := make([][]int, len(items))
	for i := range items {
		depSeen := make(map[string]bool, len(items[i].DependsOn))
		for _, dep := range items[i].DependsOn {
			depIdx, ok := itemIndex[dep]
			if !ok {
				return nil, domain.Invalid("wave item depends_on references unknown item key")
			}
			if depIdx == i || depSeen[dep] {
				return nil, domain.Invalid("invalid or duplicate wave item dependency")
			}
			depSeen[dep] = true
			edges[i] = append(edges[i], depIdx)
		}
		for _, mc := range items[i].MergeConditions {
			mcEdges, err := validateWaveMergeCondition(i, mc, itemIndex)
			if err != nil {
				return nil, err
			}
			for _, depIdx := range mcEdges {
				if !slices.Contains(edges[i], depIdx) {
					edges[i] = append(edges[i], depIdx)
				}
			}
		}
	}
	return edges, nil
}

func validateWaveMergeCondition(itemIdx int, mc WaveMergeConditionInput, itemIndex map[string]int) ([]int, error) {
	if !domain.ValidWaveBranchName(mc.TargetBranch) {
		return nil, domain.Invalid("invalid merge condition target_branch")
	}
	if len(mc.RequiredRevisions) == 0 && len(mc.RequiredItemKeys) == 0 {
		return nil, domain.Invalid("merge condition requires required_revisions or required_item_keys")
	}
	if len(mc.RequiredRevisions) > domain.WaveMaxMergeRevisions {
		return nil, domain.Invalid("too many required_revisions in merge condition")
	}
	revSeen := make(map[string]bool, len(mc.RequiredRevisions))
	for _, rev := range mc.RequiredRevisions {
		if !domain.ValidGitRevision(rev) || revSeen[rev] {
			return nil, domain.Invalid("invalid or duplicate merge condition required_revision")
		}
		revSeen[rev] = true
	}
	keySeen := make(map[string]bool, len(mc.RequiredItemKeys))
	deps := make([]int, 0, len(mc.RequiredItemKeys))
	for _, rk := range mc.RequiredItemKeys {
		depIdx, ok := itemIndex[rk]
		if !ok {
			return nil, domain.Invalid("merge condition references unknown item key")
		}
		if depIdx == itemIdx || keySeen[rk] {
			return nil, domain.Invalid("invalid or duplicate merge condition required_item_key")
		}
		keySeen[rk] = true
		deps = append(deps, depIdx)
	}
	return deps, nil
}

func topoSortWaveItems(deps [][]int) ([]int, error) {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make([]int, len(deps))
	order := make([]int, 0, len(deps))
	var visit func(int) error
	visit = func(node int) error {
		if state[node] == visiting {
			return domain.Invalid("wave item dependencies contain a cycle")
		}
		if state[node] == visited {
			return nil
		}
		state[node] = visiting
		for _, dep := range deps[node] {
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[node] = visited
		order = append(order, node)
		return nil
	}
	for i := range len(deps) {
		if state[i] == unvisited {
			if err := visit(i); err != nil {
				return nil, err
			}
		}
	}
	return order, nil
}

type fileIdentity struct {
	dev   uint64
	ino   uint64
	isDir bool
}

func statFileIdentity(path string) (fileIdentity, bool) {
	if path == "" {
		return fileIdentity{}, false
	}
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return fileIdentity{}, false
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return fileIdentity{}, false
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	isReg := st.Mode&unix.S_IFMT == unix.S_IFREG
	if !isDir && !isReg {
		return fileIdentity{}, false
	}
	return fileIdentity{dev: st.Dev, ino: st.Ino, isDir: isDir}, true
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	// #nosec G115 -- Successful unix.Open returns a nonnegative file descriptor.
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(data)) > maxBytes {
		return nil, false
	}
	return data, true
}

func isCanonicalNoSymlinkPath(path string) bool {
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	if local.CheckNoSymlinks(path) != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == path
}

// waveGitPathIdentity pins the filesystem identity of a verified checkout root,
// its .git entry (plus pointer contents, gitdir, and commondir file for linked
// worktrees), and its canonical Git common directory so later directory swaps,
// symlink substitutions, or in-place pointer edits are detected cheaply without
// spawning Git or touching SQLite.
type waveGitPathIdentity struct {
	rootPath        string
	rootID          fileIdentity
	dotGitPath      string
	dotGitID        fileIdentity
	dotGitRaw       []byte
	gitDirPath      string
	gitDirID        fileIdentity
	commonDirFile   string
	commonDirFileID fileIdentity
	commonDirRaw    []byte
	commonDirPath   string
	commonDirID     fileIdentity
}

const maxGitPointerFileBytes = 8192

func captureWaveGitPathIdentity(rootPath, commonDir string) (waveGitPathIdentity, bool) {
	if !isCanonicalNoSymlinkPath(rootPath) || !isCanonicalNoSymlinkPath(commonDir) {
		return waveGitPathIdentity{}, false
	}
	rootID, ok := statFileIdentity(rootPath)
	if !ok || !rootID.isDir {
		return waveGitPathIdentity{}, false
	}
	commonDirID, ok := statFileIdentity(commonDir)
	if !ok || !commonDirID.isDir {
		return waveGitPathIdentity{}, false
	}
	dotGitPath := filepath.Join(rootPath, ".git")
	if local.CheckNoSymlinks(dotGitPath) != nil {
		return waveGitPathIdentity{}, false
	}
	dotGitID, ok := statFileIdentity(dotGitPath)
	if !ok {
		return waveGitPathIdentity{}, false
	}
	out := waveGitPathIdentity{
		rootPath:      rootPath,
		rootID:        rootID,
		dotGitPath:    dotGitPath,
		dotGitID:      dotGitID,
		commonDirPath: commonDir,
		commonDirID:   commonDirID,
	}
	if dotGitID.isDir {
		if dotGitPath != commonDir || dotGitID != commonDirID {
			return waveGitPathIdentity{}, false
		}
		return out, true
	}
	return captureLinkedWorktreeIdentity(out)
}

func captureLinkedWorktreeIdentity(out waveGitPathIdentity) (waveGitPathIdentity, bool) {
	dotGitRaw, ok := readBoundedRegularFile(out.dotGitPath, maxGitPointerFileBytes)
	if !ok || len(dotGitRaw) == 0 {
		return waveGitPathIdentity{}, false
	}
	gitDir, ok := local.ReadGitDirPointer(out.rootPath)
	if !ok || !isCanonicalNoSymlinkPath(gitDir) {
		return waveGitPathIdentity{}, false
	}
	gitDirID, ok := statFileIdentity(gitDir)
	if !ok || !gitDirID.isDir {
		return waveGitPathIdentity{}, false
	}
	out.dotGitRaw = dotGitRaw
	out.gitDirPath = gitDir
	out.gitDirID = gitDirID

	commonDirFile := filepath.Join(gitDir, "commondir")
	if _, err := os.Lstat(commonDirFile); err == nil {
		if local.CheckNoSymlinks(commonDirFile) != nil {
			return waveGitPathIdentity{}, false
		}
		cdID, ok := statFileIdentity(commonDirFile)
		if !ok || cdID.isDir {
			return waveGitPathIdentity{}, false
		}
		cdRaw, ok := readBoundedRegularFile(commonDirFile, maxGitPointerFileBytes)
		if !ok || len(cdRaw) == 0 {
			return waveGitPathIdentity{}, false
		}
		out.commonDirFile = commonDirFile
		out.commonDirFileID = cdID
		out.commonDirRaw = cdRaw
	} else if !errors.Is(err, os.ErrNotExist) {
		return waveGitPathIdentity{}, false
	}
	return out, true
}

type preInspectGitAnchor struct {
	valid     bool
	rootID    fileIdentity
	dotGitID  fileIdentity
	dotGitRaw []byte
}

func capturePreInspectGitAnchor(rootPath string) preInspectGitAnchor {
	if !isCanonicalNoSymlinkPath(rootPath) {
		return preInspectGitAnchor{}
	}
	rootID, ok := statFileIdentity(rootPath)
	if !ok || !rootID.isDir {
		return preInspectGitAnchor{}
	}
	dotGitPath := filepath.Join(rootPath, ".git")
	if local.CheckNoSymlinks(dotGitPath) != nil {
		return preInspectGitAnchor{}
	}
	dotGitID, ok := statFileIdentity(dotGitPath)
	if !ok {
		return preInspectGitAnchor{}
	}
	var raw []byte
	if !dotGitID.isDir {
		raw, ok = readBoundedRegularFile(dotGitPath, maxGitPointerFileBytes)
		if !ok || len(raw) == 0 {
			return preInspectGitAnchor{}
		}
	}
	return preInspectGitAnchor{valid: true, rootID: rootID, dotGitID: dotGitID, dotGitRaw: raw}
}

func (a preInspectGitAnchor) matches(id waveGitPathIdentity) bool {
	if !a.valid || a.rootID != id.rootID || a.dotGitID != id.dotGitID {
		return false
	}
	return a.dotGitID.isDir || bytes.Equal(a.dotGitRaw, id.dotGitRaw)
}

func (exp waveGitPathIdentity) verify() bool {
	if !isCanonicalNoSymlinkPath(exp.rootPath) || !isCanonicalNoSymlinkPath(exp.commonDirPath) {
		return false
	}
	if curRoot, ok := statFileIdentity(exp.rootPath); !ok || curRoot != exp.rootID {
		return false
	}
	if unix.Access(exp.rootPath, unix.R_OK|unix.X_OK) != nil {
		return false
	}
	if local.CheckNoSymlinks(exp.dotGitPath) != nil {
		return false
	}
	if curDotGit, ok := statFileIdentity(exp.dotGitPath); !ok || curDotGit != exp.dotGitID {
		return false
	}
	if !exp.dotGitID.isDir && !exp.verifyLinkedWorktree() {
		return false
	}
	if curCommon, ok := statFileIdentity(exp.commonDirPath); !ok || curCommon != exp.commonDirID {
		return false
	}
	return true
}

func (exp waveGitPathIdentity) verifyLinkedWorktree() bool {
	curRaw, ok := readBoundedRegularFile(exp.dotGitPath, maxGitPointerFileBytes)
	if !ok || !bytes.Equal(curRaw, exp.dotGitRaw) {
		return false
	}
	gitDir, ok := local.ReadGitDirPointer(exp.rootPath)
	if !ok || gitDir != exp.gitDirPath || !isCanonicalNoSymlinkPath(exp.gitDirPath) {
		return false
	}
	if curGitDir, ok := statFileIdentity(exp.gitDirPath); !ok || curGitDir != exp.gitDirID {
		return false
	}
	if exp.commonDirFile != "" {
		if local.CheckNoSymlinks(exp.commonDirFile) != nil {
			return false
		}
		if curCD, ok := statFileIdentity(exp.commonDirFile); !ok || curCD != exp.commonDirFileID {
			return false
		}
		curCDRaw, ok := readBoundedRegularFile(exp.commonDirFile, maxGitPointerFileBytes)
		if !ok || !bytes.Equal(curCDRaw, exp.commonDirRaw) {
			return false
		}
	} else if _, err := os.Lstat(filepath.Join(exp.gitDirPath, "commondir")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return true
}

// waveProjectReadinessTarget stores pre-collected, pure-filesystem readiness
// inputs for one ready wave project so required executables, adapters, private
// homes, and mandatory revmux availability can be re-verified after approveSem
// and inside DecideWaveWithGuard without spawning subprocesses or querying DB.
type waveProjectReadinessTarget struct {
	kind               domain.WaveProjectKind
	bound              bool
	effectiveMode      domain.ReviewMode
	acpProj            acp.Project
	rootPath           string
	repoCommonDir      string
	worktreesRoot      string
	mainWorktreeRoot   string
	boundaryRoots      []string
	launchBlockedPaths []string
	fsChecks           worktree.ProjectFilesystemChecks
}

func (svc *WaveService) verifyWaveEnvStable(eval waveEvaluationResult) bool {
	if !eval.topology.stable() {
		return false
	}
	if eval.snap == nil || !eval.snap.ACPLoaded || svc.readiness == nil {
		return false
	}
	artelctl := eval.snap.Resolved.Config.Artelctl
	if artelctl == "" {
		artelctl = eval.snap.BaseConfig.Artelctl
	}
	if checkArtelctlExecutable(artelctl).Status != CheckPass {
		return false
	}
	for _, p := range eval.version.Projects {
		if p.Status != domain.WavePreviewReady {
			continue
		}
		gitID, hasID := eval.gitIdentities[p.Key]
		if !hasID || !gitID.verify() {
			return false
		}
		rt, hasRT := eval.readinessTargets[p.Key]
		if !hasRT || !svc.verifyProjectReadinessTarget(eval.snap, rt) {
			return false
		}
	}
	return true
}

func (svc *WaveService) verifyProjectReadinessTarget(snap *ACPRuntimeSnapshot, t waveProjectReadinessTarget) bool {
	if !t.fsChecks.Verify() {
		return false
	}
	if svc.readiness.checkRoleProfileWithRoots(snap, t.acpProj.Coordinator, t.worktreesRoot, t.launchBlockedPaths, t.boundaryRoots).Status != CheckPass {
		return false
	}
	if svc.readiness.checkRoleProfileWithRoots(snap, t.acpProj.Developer, t.worktreesRoot, t.launchBlockedPaths, t.boundaryRoots).Status != CheckPass {
		return false
	}
	if t.effectiveMode == domain.ReviewModeRevmux || (t.kind != domain.WaveProjectExisting && t.acpProj.Review != nil) {
		revCheck := svc.readiness.buildReviewCheckWithRoots(
			snap, t.effectiveMode, t.bound, true, t.acpProj.Review,
			t.rootPath, t.repoCommonDir, t.worktreesRoot, t.boundaryRoots, true, nil,
		)
		if revCheck.Status != CheckPass {
			return false
		}
	}
	if t.kind != domain.WaveProjectExisting {
		if !svc.verifyAttachOptionalReadinessTarget(snap, t) {
			return false
		}
	}
	return true
}

func (svc *WaveService) verifyAttachOptionalReadinessTarget(snap *ACPRuntimeSnapshot, t waveProjectReadinessTarget) bool {
	if t.acpProj.DeliveryChecks != nil {
		if verifyAttachDeliveryChecksReadiness(t.acpProj.DeliveryChecks, t.boundaryRoots, t.repoCommonDir) != nil {
			return false
		}
	}
	if t.acpProj.Research == nil {
		return true
	}
	if svc.readiness.checkResearchProjectPathsWithSnapshot(snap, t.rootPath, t.repoCommonDir) != nil {
		return false
	}
	switch t.acpProj.Research.EffectiveMode() {
	case acp.ResearchNative:
		if _, err := svc.readiness.checkNativeResearchProfileWithSnapshot(snap, "", t.acpProj, t.rootPath, t.repoCommonDir, t.worktreesRoot, t.boundaryRoots, t.launchBlockedPaths); err != nil {
			return false
		}
		mainCheckout, _ := CanonicalMainCheckoutPath(t.rootPath, t.repoCommonDir, t.mainWorktreeRoot)
		return ValidateNativeResearchPolicyFile(*t.acpProj.Research, mainCheckout) == nil
	case acp.ResearchLandlock:
		_, err := svc.readiness.checkResearchCoordinator(snap, t.acpProj, t.rootPath, t.repoCommonDir, t.worktreesRoot, t.boundaryRoots, t.launchBlockedPaths)
		return err == nil
	default:
		return false
	}
}

type waveEvaluationResult struct {
	version             domain.WaveVersion
	currentVersion      int64
	snap                *ACPRuntimeSnapshot
	projectsList        []domain.Project
	projectsByID        map[string]domain.Project
	bindingsByID        map[string]domain.ProjectACPBinding
	repoWork            []store.WaveRepoWorkEntry
	projectHasReadyItem map[string]bool
	gitIdentities       map[string]waveGitPathIdentity
	topology            waveTopology
	readinessTargets    map[string]waveProjectReadinessTarget
	repoStateDigest     string
}

func (svc *WaveService) evaluateWaveVersion(
	ctx context.Context,
	spec WaveSpecInput,
	topoOrder []int,
	prevVersion *domain.WaveVersion,
	latestApproved *domain.WaveDecision,
) (domain.WaveVersion, error) {
	res, err := svc.evaluateWaveVersionWithState(ctx, spec, topoOrder, prevVersion, latestApproved)
	if err != nil {
		return domain.WaveVersion{}, err
	}
	return res.version, nil
}

func (svc *WaveService) currentRuntimeSnapshot() *ACPRuntimeSnapshot {
	if svc.runtime != nil {
		return svc.runtime.Snapshot()
	}
	if svc.attachment != nil {
		return svc.attachment.snapshot()
	}
	if svc.readiness != nil {
		return svc.readiness.snapshot()
	}
	return nil
}

func (svc *WaveService) evaluateWaveVersionWithState(
	ctx context.Context,
	spec WaveSpecInput,
	topoOrder []int,
	prevVersion *domain.WaveVersion,
	latestApproved *domain.WaveDecision,
) (waveEvaluationResult, error) {
	snap := svc.currentRuntimeSnapshot()
	projectsList, bindingsList, repoWork, repoStateDigest, err := svc.store.LoadWaveEvaluationContext(ctx)
	if err != nil {
		return waveEvaluationResult{}, err
	}
	projectsByID := make(map[string]domain.Project, len(projectsList))
	activeRootOwner := make(map[string]string, len(projectsList))
	for _, p := range projectsList {
		projectsByID[p.ID] = p
		if !p.Archived {
			activeRootOwner[p.RootPath] = p.ID
		}
	}
	bindingsByID := make(map[string]domain.ProjectACPBinding, len(bindingsList))
	for _, b := range bindingsList {
		bindingsByID[b.ProjectID] = b
	}

	inspectedRepos := make(map[string]string, len(spec.Projects))
	unresolvedRepos := make(map[string]bool)
	gitIdentities := make(map[string]waveGitPathIdentity, len(spec.Projects))
	readinessTargets := make(map[string]waveProjectReadinessTarget, len(spec.Projects))
	evaluatedProjects := make([]domain.WaveProjectSpec, len(spec.Projects))
	projectByKey := make(map[string]int, len(spec.Projects))
	for i, pIn := range spec.Projects {
		evaluatedProjects[i] = svc.evaluateWaveProject(
			ctx, snap, pIn, projectsByID, activeRootOwner, bindingsByID,
			inspectedRepos, unresolvedRepos, gitIdentities, readinessTargets,
		)
		projectByKey[pIn.Key] = i
	}
	if err := ctx.Err(); err != nil {
		return waveEvaluationResult{}, err
	}

	// Pass 1: determine item admissibility and blockers in topological order
	// before computing shared-repo limits, so skipped attachments whose items
	// are all blocked never lower a ready project's shared-repository limit.
	evaluatedItems := make([]domain.WaveWorkItem, len(spec.Items))
	itemIndexByKey := make(map[string]int, len(spec.Items))
	for i, itemIn := range spec.Items {
		itemIndexByKey[itemIn.Key] = i
	}
	projectHasReadyItem := make(map[string]bool, len(spec.Projects))
	for _, idx := range topoOrder {
		itemIn := spec.Items[idx]
		projSpec := evaluatedProjects[projectByKey[itemIn.ProjectKey]]
		evaluatedItems[idx] = evaluateWaveItemAdmissibility(spec.EpicKey, itemIn, projSpec, evaluatedItems, itemIndexByKey)
		if evaluatedItems[idx].Status == domain.WavePreviewReady {
			projectHasReadyItem[itemIn.ProjectKey] = true
		}
	}

	// Pass 2: compute scheduler-aligned shared-repo limits over live roots and
	// active/open workspaces, then finalize project and item condition digests.
	if err := applySharedRepoLimits(ctx, snap, projectsList, bindingsByID, repoWork, inspectedRepos, unresolvedRepos, evaluatedProjects, projectHasReadyItem); err != nil {
		return waveEvaluationResult{}, err
	}
	for i := range evaluatedProjects {
		evaluatedProjects[i].ConditionDigest = domain.ComputeWaveProjectConditionDigest(evaluatedProjects[i])
	}

	priorApprovedItems := make(map[string]domain.WaveAuthorizedItem)
	if latestApproved != nil {
		for _, item := range latestApproved.AuthorizedItems {
			priorApprovedItems[item.ItemKey] = item
		}
	}
	for _, idx := range topoOrder {
		item := evaluatedItems[idx]
		projSpec := evaluatedProjects[projectByKey[item.ProjectKey]]
		evaluatedItems[idx] = finalizeWaveItem(item, projSpec, evaluatedItems, itemIndexByKey, priorApprovedItems)
	}

	version := domain.WaveVersion{
		Version:   0,
		Title:     spec.Title,
		EpicKey:   spec.EpicKey,
		Projects:  evaluatedProjects,
		Items:     evaluatedItems,
		CreatedBy: domain.RequestOwner,
	}
	populateWaveVersionCounts(&version)
	if prevVersion != nil {
		version.Diff = computeWaveVersionDiff(*prevVersion, version)
	}
	version.Digest = domain.ComputeWaveVersionDigest(version)
	return waveEvaluationResult{
		version:             version,
		snap:                snap,
		projectsList:        projectsList,
		projectsByID:        projectsByID,
		bindingsByID:        bindingsByID,
		repoWork:            repoWork,
		projectHasReadyItem: projectHasReadyItem,
		gitIdentities:       gitIdentities,
		readinessTargets:    readinessTargets,
		repoStateDigest:     repoStateDigest,
	}, nil
}

func appendWaveBlocker(blockers []domain.WaveBlocker, code, message string) []domain.WaveBlocker {
	for _, existing := range blockers {
		if existing.Code == code && existing.Message == message {
			return blockers
		}
	}
	return append(blockers, domain.WaveBlocker{Code: code, Message: message})
}

func (svc *WaveService) evaluateWaveProject(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	in WaveProjectInput,
	projectsByID map[string]domain.Project,
	activeRootOwner map[string]string,
	bindingsByID map[string]domain.ProjectACPBinding,
	inspectedRepos map[string]string,
	unresolvedRepos map[string]bool,
	gitIdentities map[string]waveGitPathIdentity,
	readinessTargets map[string]waveProjectReadinessTarget,
) domain.WaveProjectSpec {
	hasAttach := waveProjectHasAttachFields(in)
	if in.ProjectID != "" && !hasAttach {
		return svc.evaluateExistingWaveProject(ctx, snap, in, projectsByID, bindingsByID, inspectedRepos, unresolvedRepos, gitIdentities, readinessTargets)
	}
	return svc.evaluateAttachWaveProject(ctx, snap, in, projectsByID, activeRootOwner, bindingsByID, inspectedRepos, gitIdentities, readinessTargets)
}

func (svc *WaveService) evaluateExistingWaveProject(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	in WaveProjectInput,
	projectsByID map[string]domain.Project,
	bindingsByID map[string]domain.ProjectACPBinding,
	inspectedRepos map[string]string,
	unresolvedRepos map[string]bool,
	gitIdentities map[string]waveGitPathIdentity,
	readinessTargets map[string]waveProjectReadinessTarget,
) domain.WaveProjectSpec {
	out := domain.WaveProjectSpec{
		Key:                   in.Key,
		Kind:                  domain.WaveProjectExisting,
		ProjectID:             in.ProjectID,
		RootPath:              in.RootPath,
		ReviewMode:            domain.ReviewModeCoordinator,
		BindingSource:         string(BindingSourceNone),
		MaxConcurrentRequests: 1,
		SharedRepoGroupLimit:  1,
		DeliveryScope:         domain.RuntimeDeliveryScopeLocal,
		Blockers:              []domain.WaveBlocker{},
	}
	proj, ok := projectsByID[in.ProjectID]
	if !ok {
		out.Blockers = appendWaveBlocker(out.Blockers, "project_not_found", "registered project was not found")
		out.Status = domain.WavePreviewBlocked
		return out
	}
	out.Name = proj.Name
	out.Description = proj.Description
	out.RootPath = proj.RootPath
	out.ReviewMode = proj.EffectiveReviewMode()
	out.ReviewRequired = out.ReviewMode == domain.ReviewModeRevmux
	if policy, err := svc.store.ProjectDeliveryPolicy(ctx, proj.ID); err == nil {
		out.DeliveryPermissions = policy.Permissions
	} else {
		out.Blockers = appendWaveBlocker(out.Blockers, "delivery_policy_unavailable", "project delivery policy could not be loaded")
	}
	checkExistingProjectMeta(&out, proj, in)
	evaluateExistingProjectRuntime(&out, snap, proj, bindingsByID)
	preAnchor := capturePreInspectGitAnchor(proj.RootPath)
	wsInspect := svc.evaluateExistingProjectReadiness(ctx, &out, proj, inspectedRepos, unresolvedRepos)

	out.Blockers = checkWaveRepoExpectations(out.Blockers, in, out.ObservedHead, out.RepoCommonDir, out.ObjectFormat)
	if len(out.Blockers) == 0 {
		out.Status = domain.WavePreviewReady
		if gitID, ok := captureWaveGitPathIdentity(out.RootPath, out.RepoCommonDir); ok && preAnchor.matches(gitID) {
			gitIdentities[out.Key] = gitID
		}
		if rt, ok := svc.captureExistingReadinessTarget(ctx, snap, out, proj, wsInspect); ok {
			readinessTargets[out.Key] = rt
		}
	} else {
		out.Status = domain.WavePreviewBlocked
	}
	return out
}

func (svc *WaveService) captureExistingReadinessTarget(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	out domain.WaveProjectSpec,
	proj domain.Project,
	wsInspect worktree.ProjectInspection,
) (waveProjectReadinessTarget, bool) {
	acpProj, ok := loadedProjectFromSnapshot(snap, proj.ID)
	if !ok {
		return waveProjectReadinessTarget{}, false
	}
	_, bound := snap.Resolved.BoundProjects[proj.ID]
	worktreesRoot := wsInspect.WorktreesRoot
	if worktreesRoot == "" && svc.readiness != nil && svc.readiness.paths.DataDir != "" {
		worktreesRoot = svc.readiness.paths.DataDir + ".worktrees"
	}
	boundaryRoots, rootErr := collectRepositoryBoundaryRoots(ctx, out.RootPath, "", out.RepoCommonDir)
	if rootErr != nil || len(boundaryRoots) == 0 {
		boundaryRoots = repositoryBoundaryRoots(out.RootPath, out.RepoCommonDir)
	}
	var launchBlocked []string
	if bound {
		launchBlocked = boundaryRoots
	}
	return waveProjectReadinessTarget{
		kind:               out.Kind,
		bound:              bound,
		effectiveMode:      out.ReviewMode,
		acpProj:            acpProj,
		rootPath:           out.RootPath,
		repoCommonDir:      out.RepoCommonDir,
		worktreesRoot:      worktreesRoot,
		mainWorktreeRoot:   wsInspect.MainWorktreeRoot,
		boundaryRoots:      boundaryRoots,
		launchBlockedPaths: launchBlocked,
		fsChecks:           wsInspect.FilesystemChecks,
	}, true
}

func checkExistingProjectMeta(out *domain.WaveProjectSpec, proj domain.Project, in WaveProjectInput) {
	if proj.Archived {
		out.Blockers = appendWaveBlocker(out.Blockers, "project_archived", "archived project cannot be scheduled in a wave")
	}
	if in.RootPath != "" && in.RootPath != proj.RootPath {
		out.Blockers = appendWaveBlocker(out.Blockers, "root_path_mismatch", "requested root_path does not match registered project root")
	}
	if in.ReviewMode != nil && *in.ReviewMode != out.ReviewMode {
		out.Blockers = appendWaveBlocker(out.Blockers, "review_mode_mismatch", "requested review_mode does not match registered project review_mode")
	}
}

func evaluateExistingProjectRuntime(out *domain.WaveProjectSpec, snap *ACPRuntimeSnapshot, proj domain.Project, bindingsByID map[string]domain.ProjectACPBinding) {
	if snap == nil || !snap.ACPLoaded {
		out.Blockers = appendWaveBlocker(out.Blockers, "acp_config_not_loaded", "arteld is running without --acp-config; autonomous execution is unavailable")
		return
	}
	projectID := proj.ID
	_, isStatic := snap.BaseConfig.Projects[projectID]
	durableBinding, hasDurable := bindingsByID[projectID]
	switch {
	case len(snap.Resolved.BindingIssues[projectID]) > 0:
		out.BindingSource = string(BindingSourceDurableInvalid)
		for _, iss := range snap.Resolved.BindingIssues[projectID] {
			out.Blockers = appendWaveBlocker(out.Blockers, string(iss.Code), iss.Message)
		}
	case isStatic:
		out.BindingSource = string(BindingSourceStatic)
	case hasDurable:
		out.BindingSource = string(BindingSourceDurable)
	}
	if hasDurable && durableBinding.CanonicalRoot != "" && durableBinding.CanonicalRoot != proj.RootPath {
		out.Blockers = appendWaveBlocker(out.Blockers, string(acp.BindingIssueRootMismatch), "stored project ACP binding root does not match registered project root")
	}
	if hasDurable {
		if activeBinding, ok := snap.Resolved.BoundProjects[projectID]; ok && !sameProjectACPBinding(activeBinding, durableBinding) {
			out.Blockers = appendWaveBlocker(out.Blockers, "acp_binding_stale", "published runtime snapshot binding does not match stored project ACP binding")
		}
	}
	if cfgProj, configured := snap.Resolved.Config.Projects[projectID]; configured {
		out.MaxConcurrentRequests = cfgProj.EffectiveMaxConcurrentRequests()
		out.Profiles = waveProfileSetFromACPProject(cfgProj)
		out.InlineRoleVersions = waveInlineRoleVersionsFromACPProject(cfgProj)
		out.ConfigFingerprint = projectConfigFingerprint(cfgProj)
	} else if len(snap.Resolved.BindingIssues[projectID]) == 0 {
		out.Blockers = appendWaveBlocker(out.Blockers, "project_not_bound", "project has no active ACP profile binding")
	}
	if repoDir := snap.ProjectRepoDirs[projectID]; repoDir != "" {
		out.RepoCommonDir = repoDir
	}
}

func inspectWaveRepoWithTimeout(ctx context.Context, root string) (worktree.RepoIdentity, bool) {
	inspectFn, perTimeout := currentRepoInspector()
	budget, err := boundedRepoInspectBudget(ctx, perTimeout)
	if err != nil {
		return worktree.RepoIdentity{}, false
	}
	subCtx, cancel := context.WithTimeout(ctx, budget)
	id, idErr := inspectFn(subCtx, root)
	cancel()
	if idErr != nil || id.CommonDir == "" {
		return worktree.RepoIdentity{}, false
	}
	return id, true
}

func (svc *WaveService) evaluateExistingProjectReadiness(
	ctx context.Context,
	out *domain.WaveProjectSpec,
	proj domain.Project,
	inspectedRepos map[string]string,
	unresolvedRepos map[string]bool,
) worktree.ProjectInspection {
	if svc.readiness == nil {
		out.RepoCommonDir = ""
		out.Blockers = appendWaveBlocker(out.Blockers, "readiness_unavailable", "local project readiness check is unavailable")
		return worktree.ProjectInspection{}
	}
	report, wsInspect, err := svc.readiness.checkWithInspect(ctx, proj.ID)
	if err != nil {
		out.RepoCommonDir = ""
		out.Blockers = appendWaveBlocker(out.Blockers, "readiness_unavailable", "local project readiness check could not complete")
		return worktree.ProjectInspection{}
	}
	if report.Checks.Workspace.HeadRevision != nil {
		out.ObservedHead = *report.Checks.Workspace.HeadRevision
	}
	if report.Checks.Workspace.ObjectFormat != nil {
		out.ObjectFormat = *report.Checks.Workspace.ObjectFormat
	}
	if report.Checks.Workspace.GitRepository {
		if id, ok := inspectWaveRepoWithTimeout(ctx, proj.RootPath); ok {
			out.RepoCommonDir = id.CommonDir
			inspectedRepos[proj.RootPath] = id.CommonDir
			if out.ObjectFormat == "" {
				out.ObjectFormat = id.ObjectFormat
			}
		} else {
			out.RepoCommonDir = ""
			unresolvedRepos[proj.RootPath] = true
			out.Blockers = appendWaveBlocker(out.Blockers, "repo_identity_unavailable", "local Git repository identity could not be verified")
		}
	} else {
		out.RepoCommonDir = ""
	}
	if !report.Ready {
		for _, iss := range collectReadinessBlockers(report) {
			out.Blockers = appendWaveBlocker(out.Blockers, iss.Code, iss.Message)
		}
	}
	if out.ReviewMode == domain.ReviewModeRevmux && report.Checks.Review.Status != CheckPass && !projHasReviewBlocker(out.Blockers) {
		out.Blockers = appendWaveBlocker(out.Blockers, "review_profile_not_ready", "mandatory revmux review check did not pass")
	}
	return wsInspect
}

func (svc *WaveService) evaluateAttachWaveProject(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	in WaveProjectInput,
	projectsByID map[string]domain.Project,
	activeRootOwner map[string]string,
	bindingsByID map[string]domain.ProjectACPBinding,
	inspectedRepos map[string]string,
	gitIdentities map[string]waveGitPathIdentity,
	readinessTargets map[string]waveProjectReadinessTarget,
) domain.WaveProjectSpec {
	out := initAttachWaveProjectSpec(in)
	if out.Kind == domain.WaveProjectAttachExisting {
		if !svc.evaluateAttachExistingGuards(ctx, &out, snap, in, projectsByID, bindingsByID) {
			out.Status = domain.WavePreviewBlocked
			return out
		}
	} else if _, exists := activeRootOwner[in.RootPath]; exists {
		out.Blockers = appendWaveBlocker(out.Blockers, "active_root_conflict", "active project root already exists")
	}

	if snap == nil || !snap.ACPLoaded {
		out.Blockers = appendWaveBlocker(out.Blockers, "acp_config_not_loaded", "arteld is running without --acp-config; manual mode does not support ACP project attachment")
		out.Status = domain.WavePreviewBlocked
		return out
	}
	preAnchor := capturePreInspectGitAnchor(out.RootPath)
	candidateProj, wsInspect, hasCandidate := svc.evaluateAttachCandidateConfig(ctx, &out, snap, in, inspectedRepos)
	if len(out.Blockers) == 0 {
		out.Status = domain.WavePreviewReady
		if gitID, ok := captureWaveGitPathIdentity(out.RootPath, out.RepoCommonDir); ok && preAnchor.matches(gitID) {
			gitIdentities[out.Key] = gitID
		}
		if hasCandidate {
			boundaryRoots, rootErr := collectRepositoryBoundaryRoots(ctx, out.RootPath, "", out.RepoCommonDir)
			if rootErr != nil || len(boundaryRoots) == 0 {
				boundaryRoots = repositoryBoundaryRoots(out.RootPath, out.RepoCommonDir)
			}
			readinessTargets[out.Key] = waveProjectReadinessTarget{
				kind:               out.Kind,
				bound:              true,
				effectiveMode:      out.ReviewMode,
				acpProj:            candidateProj,
				rootPath:           out.RootPath,
				repoCommonDir:      out.RepoCommonDir,
				worktreesRoot:      wsInspect.WorktreesRoot,
				mainWorktreeRoot:   wsInspect.MainWorktreeRoot,
				boundaryRoots:      boundaryRoots,
				launchBlockedPaths: boundaryRoots,
				fsChecks:           wsInspect.FilesystemChecks,
			}
		}
	} else {
		out.Status = domain.WavePreviewBlocked
	}
	return out
}

func initAttachWaveProjectSpec(in WaveProjectInput) domain.WaveProjectSpec {
	kind := domain.WaveProjectAttachNew
	if in.ProjectID != "" {
		kind = domain.WaveProjectAttachExisting
	}
	reviewMode := domain.ReviewModeCoordinator
	if in.ReviewMode != nil {
		reviewMode = *in.ReviewMode
	}
	desc := ""
	if in.Description != nil {
		desc = *in.Description
	}
	return domain.WaveProjectSpec{
		Key:                   in.Key,
		Kind:                  kind,
		ProjectID:             in.ProjectID,
		Name:                  in.Name,
		Description:           desc,
		RootPath:              in.RootPath,
		ReviewMode:            reviewMode,
		ReviewRequired:        reviewMode == domain.ReviewModeRevmux,
		BindingSource:         "pending_attach",
		MaxConcurrentRequests: in.MaxConcurrentRequests,
		SharedRepoGroupLimit:  in.MaxConcurrentRequests,
		DeliveryScope:         domain.RuntimeDeliveryScopeLocal,
		Blockers:              []domain.WaveBlocker{},
	}
}

func (svc *WaveService) evaluateAttachExistingGuards(
	ctx context.Context,
	out *domain.WaveProjectSpec,
	snap *ACPRuntimeSnapshot,
	in WaveProjectInput,
	projectsByID map[string]domain.Project,
	bindingsByID map[string]domain.ProjectACPBinding,
) bool {
	proj, ok := projectsByID[in.ProjectID]
	if !ok {
		out.Blockers = appendWaveBlocker(out.Blockers, "project_not_found", "registered project was not found")
		return false
	}
	out.Name = proj.Name
	out.Description = proj.Description
	out.RootPath = proj.RootPath
	out.ReviewMode = proj.EffectiveReviewMode()
	out.ReviewRequired = out.ReviewMode == domain.ReviewModeRevmux
	if policy, err := svc.store.ProjectDeliveryPolicy(ctx, proj.ID); err == nil {
		out.DeliveryPermissions = policy.Permissions
	} else {
		out.Blockers = appendWaveBlocker(out.Blockers, "delivery_policy_unavailable", "project delivery policy could not be loaded")
	}
	checkExistingProjectMeta(out, proj, in)
	if _, hasBinding := bindingsByID[proj.ID]; hasBinding {
		out.Blockers = appendWaveBlocker(out.Blockers, "project_already_bound", "project already has an ACP profile binding")
	}
	if snap != nil {
		if _, isStatic := snap.BaseConfig.Projects[proj.ID]; isStatic {
			out.Blockers = appendWaveBlocker(out.Blockers, "static_project_conflict", "project is statically configured in --acp-config and cannot be rebound")
		}
	}
	if hasOpen, err := svc.store.HasOpenAutonomousWork(ctx, proj.ID); err != nil {
		out.Blockers = appendWaveBlocker(out.Blockers, "queue_check_failed", "project queue check failed")
	} else if hasOpen {
		out.Blockers = appendWaveBlocker(out.Blockers, "open_autonomous_work", "project has open or pending autonomous work; resolve existing queue before attaching")
	}
	return true
}

func (svc *WaveService) evaluateAttachCandidateConfig(
	ctx context.Context,
	out *domain.WaveProjectSpec,
	snap *ACPRuntimeSnapshot,
	in WaveProjectInput,
	inspectedRepos map[string]string,
) (acp.Project, worktree.ProjectInspection, bool) {
	attachReq := waveProjectToAttachRequest(in, out.RootPath, out.ReviewMode)
	binding, profileBlockers := pinWaveAttachProfiles(snap.BaseConfig, attachReq, out.ReviewMode, out.RootPath)
	out.Profiles = waveProfileSetFromBinding(binding)
	out.Blockers = append(out.Blockers, profileBlockers...)

	wsInspect, wsBlockers := svc.inspectWaveAttachWorkspace(ctx, snap, out.RootPath, attachReq)
	out.ObservedHead = wsInspect.HeadRevision
	out.RepoCommonDir = wsInspect.RepoCommonDir
	out.ObjectFormat = wsInspect.ObjectFormat
	if wsInspect.RepoCommonDir != "" {
		inspectedRepos[out.RootPath] = wsInspect.RepoCommonDir
	}
	out.Blockers = append(out.Blockers, wsBlockers...)

	if len(profileBlockers) != 0 || wsInspect.RepoCommonDir == "" {
		return acp.Project{}, wsInspect, false
	}
	binding.RepoCommonDir = wsInspect.RepoCommonDir
	binding.ObjectFormat = wsInspect.ObjectFormat
	candidateProj, issues := acp.ValidateCandidateBinding(snap.BaseConfig, snap.Resolved.Config.Projects, binding)
	for _, iss := range issues {
		out.Blockers = appendWaveBlocker(out.Blockers, string(iss.Code), iss.Message)
	}
	if len(issues) != 0 {
		return acp.Project{}, wsInspect, false
	}
	out.ConfigFingerprint = projectConfigFingerprint(candidateProj)
	if svc.attachment != nil {
		if err := svc.attachment.verifyAttachLocalReadiness(ctx, snap, out.ReviewMode, candidateProj, out.RootPath, wsInspect); err != nil {
			out.Blockers = appendWaveBlocker(out.Blockers, classifyAttachReadinessBlocker(err), err.Error())
		}
	}
	return candidateProj, wsInspect, true
}

func waveProjectToAttachRequest(in WaveProjectInput, canonicalRoot string, reviewMode domain.ReviewMode) AttachProjectRequest {
	req := AttachProjectRequest{
		ProjectID:             in.ProjectID,
		Name:                  in.Name,
		RootPath:              canonicalRoot,
		Description:           in.Description,
		ReviewMode:            &reviewMode,
		ExpectedHead:          in.ExpectedHead,
		ExpectedRepoCommonDir: in.ExpectedRepoCommonDir,
		ExpectedObjectFormat:  in.ExpectedObjectFormat,
		Review:                in.Review,
		Research:              in.Research,
		DeliveryChecks:        in.DeliveryChecks,
		MaxConcurrentRequests: in.MaxConcurrentRequests,
	}
	if in.Coordinator != nil {
		req.Coordinator = *in.Coordinator
	}
	if in.Developer != nil {
		req.Developer = *in.Developer
	}
	return req
}

func pinWaveAttachProfiles(
	base acp.Config,
	req AttachProjectRequest,
	effectiveReviewMode domain.ReviewMode,
	canonicalRoot string,
) (domain.ProjectACPBinding, []domain.WaveBlocker) {
	var blockers []domain.WaveBlocker
	binding := domain.ProjectACPBinding{
		ProjectID:             req.ProjectID,
		Version:               1,
		CanonicalRoot:         canonicalRoot,
		MaxConcurrentRequests: req.MaxConcurrentRequests,
	}
	if ref, err := pinCatalogProfile(base.Profiles, req.Coordinator, "coordinator"); err != nil {
		blockers = appendWaveBlocker(blockers, "coordinator_profile_unavailable", err.Error())
	} else {
		binding.Coordinator = ref
	}
	if ref, err := pinCatalogProfile(base.Profiles, req.Developer, "developer"); err != nil {
		blockers = appendWaveBlocker(blockers, "developer_profile_unavailable", err.Error())
	} else {
		binding.Developer = ref
	}
	if effectiveReviewMode == domain.ReviewModeRevmux && req.Review == nil {
		blockers = appendWaveBlocker(blockers, "mandatory_review_profile_missing", "project review_mode revmux requires a review profile")
	} else if ref, err := pinOptionalCatalogProfile(base.ReviewProfiles, req.Review, "review"); err != nil {
		blockers = appendWaveBlocker(blockers, "review_profile_unavailable", err.Error())
	} else {
		binding.Review = ref
	}
	if ref, err := pinOptionalCatalogProfile(base.ResearchProfiles, req.Research, "research"); err != nil {
		blockers = appendWaveBlocker(blockers, "research_profile_unavailable", err.Error())
	} else {
		binding.Research = ref
	}
	if ref, err := pinOptionalCatalogProfile(base.DeliveryCheckProfiles, req.DeliveryChecks, "delivery checks"); err != nil {
		blockers = appendWaveBlocker(blockers, "delivery_checks_profile_unavailable", err.Error())
	} else {
		binding.DeliveryChecks = ref
	}
	return binding, blockers
}

func (svc *WaveService) inspectWaveAttachWorkspace(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	canonicalRoot string,
	req AttachProjectRequest,
) (worktree.ProjectInspection, []domain.WaveBlocker) {
	if svc.attachment == nil {
		return worktree.ProjectInspection{}, []domain.WaveBlocker{{Code: "workspace_inspection_unavailable", Message: "project attachment service unavailable"}}
	}
	wsInspect, err := svc.attachment.verifyAttachWorkspaceWithInspect(ctx, snap, canonicalRoot, req)
	if err == nil {
		return wsInspect, nil
	}
	var blockers []domain.WaveBlocker
	coveredByIssue := false
	errMsg := err.Error()
	for _, iss := range wsInspect.Issues {
		blockers = appendWaveBlocker(blockers, iss.Code, iss.Message)
		if iss.Message == errMsg {
			coveredByIssue = true
		}
	}
	if !coveredByIssue {
		blockers = appendWaveBlocker(blockers, classifyWorkspaceBlocker(err), errMsg)
	}
	return wsInspect, blockers
}

func classifyWorkspaceBlocker(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "expected_head"):
		return "expected_head_mismatch"
	case strings.Contains(msg, "expected_repo_common_dir"):
		return "expected_repo_common_dir_mismatch"
	case strings.Contains(msg, "expected_object_format"):
		return "expected_object_format_mismatch"
	case strings.Contains(msg, "protected Artel path"):
		return "protected_path_overlap"
	case strings.Contains(msg, "not readable or traversable"):
		return "root_not_accessible"
	default:
		return "workspace_not_ready"
	}
}

func classifyAttachReadinessBlocker(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "review profile"):
		return "review_profile_not_ready"
	case strings.Contains(msg, "coordinator profile"):
		return "coordinator_profile_not_ready"
	case strings.Contains(msg, "developer profile"):
		return "developer_profile_not_ready"
	case strings.Contains(msg, "research"):
		return "research_profile_not_ready"
	case strings.Contains(msg, "delivery check"):
		return "delivery_checks_not_ready"
	default:
		return "local_readiness_failed"
	}
}

func collectReadinessBlockers(report ProjectReadinessReport) []domain.WaveBlocker {
	var out []domain.WaveBlocker
	add := func(issues []ReadinessIssue) {
		for _, iss := range issues {
			out = appendWaveBlocker(out, iss.Code, iss.Message)
		}
	}
	add(report.Checks.Project.Issues)
	add(report.Checks.Workspace.Issues)
	add(report.Checks.ACP.Issues)
	add(report.Checks.ACP.Artelctl.Issues)
	add(report.Checks.ACP.Coordinator.Issues)
	add(report.Checks.ACP.Developer.Issues)
	add(report.Checks.Review.Issues)
	if len(out) == 0 && !report.Ready {
		out = appendWaveBlocker(out, "project_not_ready", "project failed local readiness checks")
	}
	return out
}

func checkWaveRepoExpectations(blockers []domain.WaveBlocker, in WaveProjectInput, head, commonDir, objFormat string) []domain.WaveBlocker {
	hasPriorBlocker := len(blockers) > 0
	if in.ExpectedObjectFormat != "" && objFormat != in.ExpectedObjectFormat && (objFormat != "" || !hasPriorBlocker) {
		blockers = appendWaveBlocker(blockers, "expected_object_format_mismatch", "repository Git object format does not match expected_object_format")
	}
	if in.ExpectedRepoCommonDir != "" && commonDir != in.ExpectedRepoCommonDir && (commonDir != "" || !hasPriorBlocker) {
		blockers = appendWaveBlocker(blockers, "expected_repo_common_dir_mismatch", "repository Git common directory does not match expected_repo_common_dir")
	}
	if in.ExpectedHead != "" && head != in.ExpectedHead && (head != "" || !hasPriorBlocker) {
		blockers = appendWaveBlocker(blockers, "expected_head_mismatch", "repository HEAD does not match expected_head")
	}
	return blockers
}

func waveInlineRoleVersionsFromACPProject(proj acp.Project) *domain.WaveRoleVersions {
	var out domain.WaveRoleVersions
	hasAny := false
	if proj.ProfileRefs.Coordinator == nil && len(proj.Coordinator.Command) > 0 {
		out.Coordinator = proj.Coordinator.Version()
		hasAny = true
	}
	if proj.ProfileRefs.Developer == nil && len(proj.Developer.Command) > 0 {
		out.Developer = proj.Developer.Version()
		hasAny = true
	}
	if proj.Review != nil && proj.ProfileRefs.Review == nil {
		out.Review = proj.Review.Version()
		hasAny = true
	}
	if proj.Research != nil && proj.ProfileRefs.Research == nil {
		out.Research = proj.Research.Version()
		hasAny = true
	}
	if proj.DeliveryChecks != nil && proj.ProfileRefs.DeliveryChecks == nil {
		out.DeliveryChecks = proj.DeliveryChecks.Version()
		hasAny = true
	}
	if !hasAny {
		return nil
	}
	return &out
}

func waveProfileSetFromACPProject(proj acp.Project) domain.WaveProfileSet {
	return domain.WaveProfileSet{
		Coordinator:    copyProfileRef(proj.ProfileRefs.Coordinator),
		Developer:      copyProfileRef(proj.ProfileRefs.Developer),
		Review:         copyProfileRef(proj.ProfileRefs.Review),
		Research:       copyProfileRef(proj.ProfileRefs.Research),
		DeliveryChecks: copyProfileRef(proj.ProfileRefs.DeliveryChecks),
	}
}

func waveProfileSetFromBinding(b domain.ProjectACPBinding) domain.WaveProfileSet {
	var set domain.WaveProfileSet
	if domain.ValidProfileRef(b.Coordinator) {
		c := b.Coordinator
		set.Coordinator = &c
	}
	if domain.ValidProfileRef(b.Developer) {
		d := b.Developer
		set.Developer = &d
	}
	set.Review = copyProfileRef(b.Review)
	set.Research = copyProfileRef(b.Research)
	set.DeliveryChecks = copyProfileRef(b.DeliveryChecks)
	return set
}

func copyProfileRef(ref *domain.ProfileRef) *domain.ProfileRef {
	if ref == nil {
		return nil
	}
	c := *ref
	return &c
}

func projectConfigFingerprint(proj acp.Project) string {
	raw, _ := json.Marshal(proj)
	const tag = "artel.acp.project.v1\x00"
	buf := make([]byte, 0, len(tag)+len(raw))
	buf = append(buf, tag...)
	buf = append(buf, raw...)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

func effectiveWaveLimit(limit int) int {
	if limit < 1 {
		return 1
	}
	return limit
}

func collectProposedWaveProjectLimits(projects []domain.WaveProjectSpec, projectHasReadyItem map[string]bool) map[string]int {
	proposed := make(map[string]int, len(projects))
	for _, p := range projects {
		if p.ProjectID == "" || p.Kind != domain.WaveProjectAttachExisting || p.Status != domain.WavePreviewReady || !projectHasReadyItem[p.Key] {
			continue
		}
		proposed[p.ProjectID] = effectiveWaveLimit(p.MaxConcurrentRequests)
	}
	return proposed
}

type waveSharedRepoState struct {
	liveByPath     map[string]string
	unresolved     map[string]bool
	disjointByRepo map[string]map[string]bool
}

func collectWaveSharedRepoInspectPaths(
	projectsList []domain.Project,
	archivedByID map[string]bool,
	repoWork []store.WaveRepoWorkEntry,
	liveByPath map[string]string,
	unresolved map[string]bool,
) []string {
	var toInspect []string
	// Match scheduler listExtraProjectRootsTx: inspect every active registered
	// project root (bound or unbound) because an unbound active neighbor on a
	// linked worktree enforces limit 1 in candidateRepoCapacity.
	for _, p := range projectsList {
		if p.Archived || p.RootPath == "" || liveByPath[p.RootPath] != "" || unresolved[p.RootPath] {
			continue
		}
		toInspect = append(toInspect, p.RootPath)
	}
	for _, w := range repoWork {
		if archivedByID[w.ProjectID] || w.PinnedRepoDir != "" || w.Workspace == "" || liveByPath[w.Workspace] != "" || unresolved[w.Workspace] {
			continue
		}
		toInspect = append(toInspect, w.Workspace)
	}
	return toInspect
}

func inspectWaveSharedRepoRoots(
	ctx context.Context,
	projectsList []domain.Project,
	archivedByID map[string]bool,
	repoWork []store.WaveRepoWorkEntry,
	inspectedRepos map[string]string,
	unresolvedRepos map[string]bool,
	waveProjects []domain.WaveProjectSpec,
) (waveSharedRepoState, error) {
	liveByPath := make(map[string]string, len(inspectedRepos))
	for p, dir := range inspectedRepos {
		if p != "" && dir != "" {
			liveByPath[p] = dir
		}
	}
	unresolved := make(map[string]bool, len(unresolvedRepos))
	for p := range unresolvedRepos {
		if p != "" && liveByPath[p] == "" {
			unresolved[p] = true
		}
	}
	toInspect := collectWaveSharedRepoInspectPaths(projectsList, archivedByID, repoWork, liveByPath, unresolved)
	if len(toInspect) > 0 {
		outcomes, err := inspectRepoIdentitiesConcurrent(ctx, toInspect)
		if err != nil {
			return waveSharedRepoState{}, err
		}
		for root, res := range outcomes {
			if res.err == nil && res.repo.CommonDir != "" {
				liveByPath[root] = res.repo.CommonDir
			} else {
				unresolved[root] = true
			}
		}
	}
	var disjoint map[string]map[string]bool
	if len(unresolved) > 0 {
		candidateRoots := make([]string, 0, len(waveProjects))
		for _, p := range waveProjects {
			if p.RootPath != "" && liveByPath[p.RootPath] != "" {
				candidateRoots = append(candidateRoots, p.RootPath)
			}
		}
		var err error
		disjoint, err = (liveClaimRepoState{
			verifiedWorkspaces: liveByPath,
			checkedUnresolved:  unresolved,
		}).proveDisjointRoots(ctx, candidateRoots)
		if err != nil {
			return waveSharedRepoState{}, err
		}
	}
	return waveSharedRepoState{
		liveByPath:     liveByPath,
		unresolved:     unresolved,
		disjointByRepo: disjoint,
	}, nil
}

// peerMatchesCandidate mirrors store.repoGroupIndex.workMatchesCandidateRepo:
// durable pins and verified live repositories compare by common dir; failed
// inspections conservatively match unless the specific candidate repository
// proved the unresolved path disjoint.
func (st waveSharedRepoState) peerMatchesCandidate(peerRepoDir, peerWorkspace, candRepoDir, candWorkspace string) bool {
	if candRepoDir != "" && peerRepoDir != "" {
		return peerRepoDir == candRepoDir
	}
	if peerWorkspace != "" && peerWorkspace == candWorkspace {
		return true
	}
	return peerRepoDir == "" && peerWorkspace != "" && st.unresolved[peerWorkspace] && !st.disjointByRepo[candRepoDir][peerWorkspace]
}

func buildEffectiveWaveProjectLimits(
	snap *ACPRuntimeSnapshot,
	proposedLimitsByID map[string]int,
) map[string]int {
	n := len(proposedLimitsByID)
	if snap != nil {
		n += len(snap.ProjectLimits)
	}
	effective := make(map[string]int, n)
	if snap != nil {
		// Mirror scheduler buildProjectClaimOptions: use ONLY resolved
		// snap.ProjectLimits without restoring excluded BaseConfig entries.
		maps.Copy(effective, snap.ProjectLimits)
	}
	// Overlay proposed limits strictly for ready attach_existing projects with
	// ready items so their post-approval limit replaces their pre-attachment
	// default of 1 without re-applying the prior limit.
	maps.Copy(effective, proposedLimitsByID)
	return effective
}

func clampWaveLimitFromReadyNewAttachments(
	best int,
	projIdx int,
	projects []domain.WaveProjectSpec,
	projectHasReadyItem map[string]bool,
	repoState waveSharedRepoState,
) int {
	p := projects[projIdx]
	for j, other := range projects {
		if j == projIdx || other.Kind != domain.WaveProjectAttachNew {
			continue
		}
		if other.Status != domain.WavePreviewReady || !projectHasReadyItem[other.Key] {
			continue
		}
		limit := effectiveWaveLimit(other.MaxConcurrentRequests)
		if limit >= best {
			continue
		}
		if repoState.peerMatchesCandidate(other.RepoCommonDir, other.RootPath, p.RepoCommonDir, p.RootPath) {
			best = limit
		}
	}
	return best
}

func applySharedRepoLimits(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectsList []domain.Project,
	bindingsByID map[string]domain.ProjectACPBinding,
	repoWork []store.WaveRepoWorkEntry,
	inspectedRepos map[string]string,
	unresolvedRepos map[string]bool,
	projects []domain.WaveProjectSpec,
	projectHasReadyItem map[string]bool,
) error {
	archivedByID := make(map[string]bool, len(projectsList))
	for _, p := range projectsList {
		archivedByID[p.ID] = p.Archived
	}
	repoState, err := inspectWaveSharedRepoRoots(ctx, projectsList, archivedByID, repoWork, inspectedRepos, unresolvedRepos, projects)
	if err != nil {
		return err
	}
	proposedLimitsByID := collectProposedWaveProjectLimits(projects, projectHasReadyItem)
	effectiveLimits := buildEffectiveWaveProjectLimits(snap, proposedLimitsByID)
	for i := range projects {
		best := store.ComputeSharedRepoLimit(store.SharedRepoLimitInput{
			ProjectID:       projects[i].ProjectID,
			ProjectLimit:    effectiveWaveLimit(projects[i].MaxConcurrentRequests),
			CandRepoDir:     projects[i].RepoCommonDir,
			CandWorkspace:   projects[i].RootPath,
			Projects:        projectsList,
			Bindings:        bindingsByID,
			ProjectLimits:   effectiveLimits,
			RepoWork:        repoWork,
			LiveRepoByPath:  repoState.liveByPath,
			UnresolvedRoots: repoState.unresolved,
			DisjointByRepo:  repoState.disjointByRepo,
		})
		// Existing and attach_existing DB projects are accounted for exactly once
		// above via store.ComputeSharedRepoLimit (skipping archived projects and
		// overlaying proposed limits for ready attach_existing candidates).
		// Only ready attach_new candidates with ready items have no DB row yet.
		best = clampWaveLimitFromReadyNewAttachments(best, i, projects, projectHasReadyItem, repoState)
		projects[i].SharedRepoGroupLimit = best
	}
	return nil
}

func evaluateWaveItemAdmissibility(
	waveEpicKey string,
	in WaveItemInput,
	proj domain.WaveProjectSpec,
	evaluatedItems []domain.WaveWorkItem,
	itemIndexByKey map[string]int,
) domain.WaveWorkItem {
	epicKey := in.EpicKey
	if epicKey == "" {
		epicKey = waveEpicKey
	}
	reviewRequired := in.ReviewRequired || proj.ReviewRequired
	baseRev, blockers := evaluateWaveItemBaseAndReview(in, proj, reviewRequired)

	deps := slices.Clone(in.DependsOn)
	if deps == nil {
		deps = []string{}
	}
	for _, depKey := range deps {
		if evaluatedItems[itemIndexByKey[depKey]].Status != domain.WavePreviewReady {
			blockers = appendWaveBlocker(blockers, "dependency_blocked", "depends on blocked wave item "+depKey)
		}
	}
	mergeConds, blockers := evaluateWaveItemMergeConditions(in.MergeConditions, evaluatedItems, itemIndexByKey, blockers)

	status := domain.WavePreviewReady
	if len(blockers) > 0 {
		status = domain.WavePreviewBlocked
	}
	return domain.WaveWorkItem{
		Key:                  in.Key,
		ProjectKey:           in.ProjectKey,
		Goal:                 in.Goal,
		EpicKey:              epicKey,
		ExpectedBaseRevision: baseRev,
		ReviewRequired:       reviewRequired,
		DependsOn:            deps,
		MergeConditions:      mergeConds,
		Status:               status,
		Blockers:             blockers,
	}
}

func finalizeWaveItem(
	item domain.WaveWorkItem,
	proj domain.WaveProjectSpec,
	evaluatedItems []domain.WaveWorkItem,
	itemIndexByKey map[string]int,
	priorApproved map[string]domain.WaveAuthorizedItem,
) domain.WaveWorkItem {
	item.Permissions = domain.WavePermissionSummary{
		DeliveryScope:       domain.RuntimeDeliveryScopeLocal,
		Delivery:            proj.DeliveryPermissions,
		AllowsProjectAttach: proj.Kind != domain.WaveProjectExisting,
		AllowsMerge:         proj.DeliveryPermissions.MergeTargetBranch,
		AllowsPush:          proj.DeliveryPermissions.PublishBranch,
	}
	item.Limits = domain.WaveLimitSummary{
		ProjectMaxConcurrent:    proj.MaxConcurrentRequests,
		SharedRepoMaxConcurrent: proj.SharedRepoGroupLimit,
		RepoCommonDir:           proj.RepoCommonDir,
	}
	item.ConditionDigest = domain.ComputeWaveItemConditionDigest(
		item,
		proj.ConditionDigest,
		collectWavePrerequisiteDigests(item.DependsOn, item.MergeConditions, evaluatedItems, itemIndexByKey),
	)
	item.ReapprovalState = computeWaveItemReapprovalState(item, priorApproved)
	return item
}

func collectWavePrerequisiteDigests(
	deps []string,
	mergeConds []domain.WaveMergeCondition,
	evaluatedItems []domain.WaveWorkItem,
	itemIndexByKey map[string]int,
) map[string]string {
	out := make(map[string]string, len(deps))
	for _, depKey := range deps {
		out[depKey] = evaluatedItems[itemIndexByKey[depKey]].ConditionDigest
	}
	for _, mc := range mergeConds {
		for _, rk := range mc.RequiredItemKeys {
			out[rk] = evaluatedItems[itemIndexByKey[rk]].ConditionDigest
		}
	}
	return out
}

func evaluateWaveItemBaseAndReview(in WaveItemInput, proj domain.WaveProjectSpec, reviewRequired bool) (string, []domain.WaveBlocker) {
	baseRev := in.ExpectedBaseRevision
	blockers := []domain.WaveBlocker{}
	if baseRev == "" {
		baseRev = proj.ObservedHead
	} else if (proj.Status == domain.WavePreviewReady || proj.ObservedHead != "") && baseRev != proj.ObservedHead {
		blockers = appendWaveBlocker(blockers, "base_revision_mismatch", "expected_base_revision does not match observed project HEAD")
	}
	if proj.Status != domain.WavePreviewReady {
		blockers = appendWaveBlocker(blockers, "project_blocked", "target project "+proj.Key+" is blocked")
	}
	if reviewRequired {
		if proj.ReviewMode != domain.ReviewModeRevmux {
			blockers = appendWaveBlocker(blockers, "mandatory_review_unavailable", "mandatory revmux review is required, but target project review_mode is coordinator")
		} else if projHasReviewBlocker(proj.Blockers) {
			blockers = appendWaveBlocker(blockers, "mandatory_review_unavailable", "mandatory revmux review profile is not ready on target project")
		}
	}
	return baseRev, blockers
}

func evaluateWaveItemMergeConditions(
	in []WaveMergeConditionInput,
	evaluatedItems []domain.WaveWorkItem,
	itemIndexByKey map[string]int,
	blockers []domain.WaveBlocker,
) ([]domain.WaveMergeCondition, []domain.WaveBlocker) {
	mergeConds := make([]domain.WaveMergeCondition, len(in))
	for i, mc := range in {
		revs := slices.Clone(mc.RequiredRevisions)
		keys := slices.Clone(mc.RequiredItemKeys)
		for _, rk := range keys {
			if evaluatedItems[itemIndexByKey[rk]].Status != domain.WavePreviewReady {
				blockers = appendWaveBlocker(blockers, "dependency_blocked", "merge condition requires blocked wave item "+rk)
			}
		}
		mergeConds[i] = domain.WaveMergeCondition{
			TargetBranch:      mc.TargetBranch,
			RequiredRevisions: revs,
			RequiredItemKeys:  keys,
			GrantsMergeOrPush: false,
		}
	}
	return mergeConds, blockers
}

func computeWaveItemReapprovalState(item domain.WaveWorkItem, priorApproved map[string]domain.WaveAuthorizedItem) domain.WaveItemReapprovalState {
	if item.Status != domain.WavePreviewReady {
		return domain.WaveReapprovalBlocked
	}
	if len(priorApproved) == 0 {
		return domain.WaveReapprovalNew
	}
	prev, existed := priorApproved[item.Key]
	switch {
	case !existed:
		return domain.WaveReapprovalNew
	case prev.ConditionDigest == item.ConditionDigest && (prev.Scope == domain.WaveAuthAdmit || prev.Scope == domain.WaveAuthKeepExisting):
		return domain.WaveReapprovalUnchanged
	default:
		return domain.WaveReapprovalChanged
	}
}

func projHasReviewBlocker(blockers []domain.WaveBlocker) bool {
	for _, b := range blockers {
		if strings.Contains(b.Code, "review") || strings.Contains(b.Code, "revmux") {
			return true
		}
	}
	return false
}

func populateWaveVersionCounts(v *domain.WaveVersion) {
	projectHasReadyItem := make(map[string]bool, len(v.Projects))
	for _, item := range v.Items {
		if item.Status == domain.WavePreviewReady {
			v.ReadyItems++
			projectHasReadyItem[item.ProjectKey] = true
		} else {
			v.BlockedItems++
		}
		switch item.ReapprovalState {
		case domain.WaveReapprovalUnchanged:
			v.UnchangedItems++
		case domain.WaveReapprovalChanged:
			v.ChangedItems++
		case domain.WaveReapprovalNew:
			v.NewItems++
		}
	}
	for _, p := range v.Projects {
		if p.Status == domain.WavePreviewReady {
			v.ReadyProjects++
			if (p.Kind == domain.WaveProjectAttachNew || p.Kind == domain.WaveProjectAttachExisting) && projectHasReadyItem[p.Key] {
				v.PendingAttachments++
			}
		} else {
			v.BlockedProjects++
		}
	}
}

func computeWaveVersionDiff(prev, cur domain.WaveVersion) *domain.WaveVersionDiff {
	diff := &domain.WaveVersionDiff{
		FromVersion:     prev.Version,
		AddedProjects:   []string{},
		ChangedProjects: []string{},
		RemovedProjects: []string{},
		AddedItems:      []string{},
		ChangedItems:    []string{},
		UnchangedItems:  []string{},
		RemovedItems:    []string{},
		BlockedItems:    []string{},
	}
	prevProjs := make(map[string]string, len(prev.Projects))
	for _, p := range prev.Projects {
		prevProjs[p.Key] = p.ConditionDigest
	}
	curProjs := make(map[string]bool, len(cur.Projects))
	for _, p := range cur.Projects {
		curProjs[p.Key] = true
		oldDigest, existed := prevProjs[p.Key]
		if !existed {
			diff.AddedProjects = append(diff.AddedProjects, p.Key)
		} else if oldDigest != p.ConditionDigest {
			diff.ChangedProjects = append(diff.ChangedProjects, p.Key)
		}
	}
	for _, p := range prev.Projects {
		if !curProjs[p.Key] {
			diff.RemovedProjects = append(diff.RemovedProjects, p.Key)
		}
	}

	prevItems := make(map[string]string, len(prev.Items))
	for _, item := range prev.Items {
		prevItems[item.Key] = item.ConditionDigest
	}
	curItems := make(map[string]bool, len(cur.Items))
	for _, item := range cur.Items {
		curItems[item.Key] = true
		if item.Status != domain.WavePreviewReady {
			diff.BlockedItems = append(diff.BlockedItems, item.Key)
		}
		oldDigest, existed := prevItems[item.Key]
		switch {
		case !existed:
			diff.AddedItems = append(diff.AddedItems, item.Key)
		case oldDigest != item.ConditionDigest:
			diff.ChangedItems = append(diff.ChangedItems, item.Key)
		default:
			diff.UnchangedItems = append(diff.UnchangedItems, item.Key)
		}
	}
	for _, item := range prev.Items {
		if !curItems[item.Key] {
			diff.RemovedItems = append(diff.RemovedItems, item.Key)
		}
	}
	return diff
}
