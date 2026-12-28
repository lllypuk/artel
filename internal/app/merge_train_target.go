package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

var (
	// ErrMergeTrainBaseMismatch indicates that the target's atomic CAS merge
	// rejected the merge because target_branch moved away from ExpectedBaseRevision.
	ErrMergeTrainBaseMismatch = errors.New("target branch base revision changed during atomic merge")

	// ErrMergeTrainHeadMismatch indicates that the target's atomic CAS merge
	// rejected the merge because the MR head moved away from ExpectedHeadRevision.
	ErrMergeTrainHeadMismatch = errors.New("MR head revision changed during atomic merge")

	// ErrMergeTrainTargetUnavailable indicates a transient target outage where
	// read-only reconciliation cannot determine external state and must not retry.
	ErrMergeTrainTargetUnavailable = errors.New("merge train recipient unavailable")

	// ErrMergeTrainMRClosed indicates the recipient refused to modify or reopen a
	// closed MR without explicit owner authorization (AllowReopen=true).
	ErrMergeTrainMRClosed = errors.New("merge train MR is closed")
)

// MergeTrainTargetCapabilities declares which safety guarantees the external
// recipient enforces atomically.
type MergeTrainTargetCapabilities struct {
	// AtomicMergeCAS must be true ONLY when MergeMR atomically checks both
	// ExpectedBaseRevision and ExpectedHeadRevision inside the merge operation.
	// Reading SHAs before calling merge is insufficient; when false, automatic
	// merge is disabled fail-closed.
	AtomicMergeCAS bool
}

// MergeTrainPublishBranchRequest carries verified local branch state for push.
type MergeTrainPublishBranchRequest struct {
	IntentKey            string
	ProjectID            string
	ProjectRoot          string
	ItemID               string
	ExistingMRID         string
	AllowReopen          bool
	TargetBranch         string
	DeliveryBranch       string
	ExpectedBaseRevision string
	ExpectedHeadRevision string
}

// MergeTrainPublishBranchReceipt confirms remote branch publication.
type MergeTrainPublishBranchReceipt struct {
	ExternalRef  string
	HeadRevision string
	Summary      string
}

// MergeTrainUpsertMRRequest opens or updates a task's single MR using a stable
// MRKey (item ID) so retries/recovery never create duplicate MRs.
type MergeTrainUpsertMRRequest struct {
	IntentKey            string
	MRKey                string
	ExistingMRID         string
	ProjectID            string
	ItemID               string
	RequestID            string
	DeliveryGroupID      string
	TargetBranch         string
	DeliveryBranch       string
	ExpectedBaseRevision string
	ExpectedHeadRevision string
	CandidateGen         int64
	ApprovalVersion      int64
	AllowReopen          bool
}

// MergeTrainMRReceipt confirms MR creation or update.
type MergeTrainMRReceipt struct {
	MRID    string
	MRIID   string
	MRURL   string
	Summary string
}

// MergeTrainInspectMRRequest identifies one task's MR for read-only inspection.
type MergeTrainInspectMRRequest struct {
	ProjectID      string
	ItemID         string
	MRKey          string
	MRID           string
	TargetBranch   string
	DeliveryBranch string
}

// MergeTrainMRObservation captures live read-only MR, CI, and target branch
// state observed from the recipient.
type MergeTrainMRObservation struct {
	Exists            bool
	MRID              string
	MRIID             string
	MRURL             string
	MRState           domain.MergeTrainMRState
	BaseRevision      string
	HeadRevision      string
	CandidateGen      int64
	ApprovalVersion   int64
	TargetHead        string
	CIStatus          domain.MergeTrainCIStatus
	CIBaseRevision    string
	CIHeadRevision    string
	CICandidateGen    int64
	CIApprovalVersion int64
	CISummary         string
	MergedRevision    string
}

// MergeTrainMergeMRRequest requests an atomic compare-and-swap merge into
// TargetBranch strictly matching ExpectedBaseRevision and ExpectedHeadRevision.
type MergeTrainMergeMRRequest struct {
	IntentKey            string
	ProjectID            string
	ItemID               string
	MRID                 string
	MRIID                string
	TargetBranch         string
	DeliveryBranch       string
	ExpectedBaseRevision string
	ExpectedHeadRevision string
	ApprovalVersion      int64
}

// MergeTrainMergeReceipt confirms atomic merge completion and resulting commit
// SHA on TargetBranch.
type MergeTrainMergeReceipt struct {
	MergedRevision string
	ExternalRef    string
	Summary        string
}

// MergeTrainTarget abstracts external branch/MR/CI/merge recipient operations.
// Production arteld leaves this nil (local-only boundary). Tests and opt-in
// pilots plug in a real bare-Git atomic CAS recipient.
type MergeTrainTarget interface {
	Capabilities() MergeTrainTargetCapabilities
	RemoteName() string
	ReadTargetHead(ctx context.Context, projectID, targetBranch string) (string, error)
	PublishBranch(ctx context.Context, req MergeTrainPublishBranchRequest) (MergeTrainPublishBranchReceipt, error)
	UpsertMR(ctx context.Context, req MergeTrainUpsertMRRequest) (MergeTrainMRReceipt, error)
	InspectMR(ctx context.Context, req MergeTrainInspectMRRequest) (MergeTrainMRObservation, error)
	MergeMR(ctx context.Context, req MergeTrainMergeMRRequest) (MergeTrainMergeReceipt, error)
}

// MergeTrainBranchInspector optionally lets read-only reconciliation inspect
// whether a branch was published on the recipient after a lost publish response.
type MergeTrainBranchInspector interface {
	InspectBranch(ctx context.Context, projectID, branch string) (headRevision string, exists bool, err error)
}

// MergeTrainReviewRequest provides an isolated detached checkout and exact
// revision range for mandatory revmux review on a merge train candidate.
type MergeTrainReviewRequest struct {
	ProjectID         string
	ProjectRoot       string
	RepoCommonDir     string
	ItemID            string
	RequestID         string
	DeliveryGroupID   string
	TargetBranch      string
	DeliveryBranch    string
	BaseRevision      string
	AssembledRevision string
	Workdir           string
	AttemptID         string
	CandidateGen      int64
	AttemptNumber     int
	HasPriorReview    bool
	FocusInteraction  bool
	PlanContext       *store.MergeTrainPlanReviewContext
}

// MergeTrainReviewRunner executes trusted revmux review for merge train
// candidates (never supplied by client flags).
type MergeTrainReviewRunner interface {
	RunMergeTrainReview(ctx context.Context, req MergeTrainReviewRequest) (DeliveryUnitReviewOutcome, error)
}

type namedDeliveryUnitCheckRunner interface {
	RunNamedCheck(ctx context.Context, req DeliveryUnitVerifyRequest, checkName string) (DeliveryUnitCheckOutcome, error)
}

// TrustedMergeTrainReviewRunner executes owner-configured revmux profiles from
// ACPRuntime against an isolated detached merge train candidate checkout.
type TrustedMergeTrainReviewRunner struct {
	db             *store.Store
	runtime        *ACPRuntime
	paths          local.Paths
	cleanupLock    *os.File
	checkAdmission func() error
}

// NewTrustedMergeTrainReviewRunner builds a runtime-backed revmux runner for
// merge train candidates with daemon boundary path protection.
func NewTrustedMergeTrainReviewRunner(db *store.Store, runtime *ACPRuntime, paths local.Paths, cleanupLock *os.File, checkAdmission func() error) *TrustedMergeTrainReviewRunner {
	return &TrustedMergeTrainReviewRunner{
		db:             db,
		runtime:        runtime,
		paths:          paths,
		cleanupLock:    cleanupLock,
		checkAdmission: checkAdmission,
	}
}

func (r *TrustedMergeTrainReviewRunner) reviewSnapshot(projectID string) (*ACPRuntimeSnapshot, *acp.ReviewConfig, bool) {
	if r == nil || r.runtime == nil {
		return nil, nil, false
	}
	snap := r.runtime.Snapshot()
	if snap == nil || !snap.ACPLoaded {
		return nil, nil, false
	}
	proj, ok := snap.Resolved.Config.Projects[projectID]
	if !ok || proj.Review == nil {
		return nil, nil, false
	}
	return snap, proj.Review, true
}

func (r *TrustedMergeTrainReviewRunner) verifyDispatchBinding(ctx context.Context, snap *ACPRuntimeSnapshot, projectID, projectRoot string) error {
	if r == nil || r.db == nil {
		return nil
	}
	binding, bound, err := r.db.DispatchProjectACPBinding(ctx, projectID, projectRoot)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return domain.Conflict("project registration is archived or root changed before review dispatch")
	}
	if err != nil {
		return err
	}
	if snap != nil {
		if expected, expectedBound := snap.Resolved.BoundProjects[projectID]; expectedBound {
			if !bound || !sameProjectACPBinding(binding, expected) {
				return domain.Conflict("bound review profile or project binding changed before dispatch")
			}
		}
	}
	return nil
}

const maxMergeTrainReviewGoalBytes = 64 * 1024

func sanitizeReviewGoalSegment(s string) string {
	s = strings.ToValidUTF8(s, " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func formatTaskRequestsGoal(reqs []store.MergeTrainPlanRequestContext, fallbackReqID, fallbackGoal string) string {
	if len(reqs) == 0 {
		g := sanitizeReviewGoalSegment(fallbackGoal)
		if fallbackReqID != "" && g != "" {
			return fmt.Sprintf("req=%s: %s", fallbackReqID, g)
		}
		return g
	}
	if len(reqs) == 1 {
		return fmt.Sprintf("req=%s: %s", reqs[0].RequestID, sanitizeReviewGoalSegment(reqs[0].Goal))
	}
	var b strings.Builder
	for i, rc := range reqs {
		if i > 0 {
			b.WriteString("; follow-up ")
		} else {
			b.WriteString("original ")
		}
		fmt.Fprintf(&b, "req=%s: %s", rc.RequestID, sanitizeReviewGoalSegment(rc.Goal))
	}
	return b.String()
}

func buildMergeTrainReviewGoal(req MergeTrainReviewRequest) (string, error) {
	if !req.FocusInteraction {
		if req.PlanContext != nil {
			if taskDesc := formatTaskRequestsGoal(req.PlanContext.CurrentRequests, req.RequestID, req.PlanContext.CurrentGoal); taskDesc != "" {
				out := "Verify task MR candidate changes on current target branch. Task goal: " + taskDesc
				if len(out) > maxMergeTrainReviewGoalBytes {
					return "", errors.New("task review goal exceeds maximum review input size")
				}
				return out, nil
			}
		}
		return "Verify task MR candidate changes on current target branch.", nil
	}
	if req.DeliveryGroupID != "" && (req.PlanContext == nil || sanitizeReviewGoalSegment(req.PlanContext.PlanGoal) == "") {
		return "", errors.New("final interaction review requires non-empty approved plan goal")
	}
	var b strings.Builder
	b.WriteString("Final plan verification: review cross-task interaction of all merged plan tasks and this final candidate on target branch.")
	if req.PlanContext != nil {
		if planGoal := sanitizeReviewGoalSegment(req.PlanContext.PlanGoal); planGoal != "" {
			b.WriteString(" Plan goal: ")
			b.WriteString(planGoal)
			b.WriteString(".")
		}
		if curDesc := formatTaskRequestsGoal(req.PlanContext.CurrentRequests, req.RequestID, req.PlanContext.CurrentGoal); curDesc != "" {
			b.WriteString(" Final task goal: ")
			b.WriteString(curDesc)
			b.WriteString(".")
		}
		if len(req.PlanContext.MergedTasks) > 0 {
			b.WriteString(" Merged plan tasks:")
			for _, mt := range req.PlanContext.MergedTasks {
				fmt.Fprintf(&b, " [%s rev=%s %s]", mt.ItemID, mt.MergedRevision, formatTaskRequestsGoal(mt.Requests, mt.RequestID, mt.Goal))
			}
		}
	}
	out := b.String()
	if len(out) > maxMergeTrainReviewGoalBytes {
		return "", errors.New("final interaction review context exceeds maximum review input size")
	}
	return out, nil
}

func mergeTrainReviewProfileAndTask(cfg *acp.ReviewConfig, req MergeTrainReviewRequest) (profile, taskName, runName, goal string, maxRounds int, err error) {
	profile = cfg.InitialProfile
	if profile == "" {
		profile = acp.DefaultReviewInitialProfile
	}
	if req.HasPriorReview && !req.FocusInteraction {
		if cfg.ConfirmProfile != "" {
			profile = cfg.ConfirmProfile
		} else {
			profile = acp.DefaultReviewConfirmProfile
		}
	}
	maxRounds = acp.DefaultReviewMaxRounds
	if cfg.MaxRounds > 0 {
		maxRounds = cfg.MaxRounds
	}
	gen := max(1, req.CandidateGen)
	attempt := max(1, req.AttemptNumber)
	taskName = fmt.Sprintf("merge-train-%s-g%d-a%d", req.ItemID, gen, attempt)
	runName = fmt.Sprintf("gen-%d-a%d", gen, attempt)
	if req.FocusInteraction {
		taskName = fmt.Sprintf("merge-train-final-%s-g%d-a%d", req.ItemID, gen, attempt)
		runName = "final-" + runName
	}
	goal, err = buildMergeTrainReviewGoal(req)
	if err != nil {
		return "", "", "", "", 0, err
	}
	return profile, taskName, runName, goal, maxRounds, nil
}

// RunMergeTrainReview runs trusted revmux on BaseRevision..AssembledRevision in
// an isolated task directory under <data-dir>.reviews with the same repository
// and daemon boundary checks used by ACPWorkers.runReview.
func (r *TrustedMergeTrainReviewRunner) RunMergeTrainReview(ctx context.Context, req MergeTrainReviewRequest) (DeliveryUnitReviewOutcome, error) {
	if r.checkAdmission != nil {
		if err := r.checkAdmission(); err != nil {
			return DeliveryUnitReviewOutcome{}, err
		}
	}
	if req.FocusInteraction && req.DeliveryGroupID != "" &&
		(req.PlanContext == nil || sanitizeReviewGoalSegment(req.PlanContext.PlanGoal) == "") {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: "final interaction review requires non-empty approved plan goal"}, nil
	}
	snap, cfg, ok := r.reviewSnapshot(req.ProjectID)
	if !ok {
		return DeliveryUnitReviewOutcome{}, domain.Conflict("trusted revmux review profile is not configured for project")
	}
	if err := r.verifyDispatchBinding(ctx, snap, req.ProjectID, req.ProjectRoot); err != nil {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: sanitizeDeliveryText(err.Error(), 512)}, nil
	}
	reviewsRoot := ReviewsRoot(r.paths.DataDir)
	protectedRoots, reason := r.verifyBoundary(ctx, req, reviewsRoot, cfg)
	if reason != "" {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: sanitizeDeliveryText(reason, 512)}, nil
	}
	profile, taskName, runName, goal, maxRounds, goalErr := mergeTrainReviewProfileAndTask(cfg, req)
	if goalErr != nil {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: sanitizeDeliveryText(goalErr.Error(), 512)}, nil
	}
	if blocked, ok := r.reserveReviewRound(ctx, req, maxRounds); ok {
		return blocked, nil
	}
	timeout := reviewTimeout(cfg)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var hookAdmissionErr error
	beforeCmd := func(c context.Context) error {
		if r.checkAdmission != nil {
			if err := r.checkAdmission(); err != nil {
				hookAdmissionErr = err
				return err
			}
		}
		if err := r.verifyDispatchBinding(c, snap, req.ProjectID, req.ProjectRoot); err != nil {
			return err
		}
		return c.Err()
	}
	res := runRevmux(runCtx, revmuxrun.Config{
		Binary:       cfg.Binary,
		ConfigDir:    cfg.ConfigDir,
		Home:         cfg.Home,
		PathDirs:     cfg.PathDirs,
		Timeout:      timeout,
		AgyBin:       cfg.AgyBin,
		CodexSandbox: cfg.CodexSandbox,
	}, revmuxrun.RunInput{
		RequestID:      req.RequestID,
		Branch:         req.DeliveryBranch,
		BaseRevision:   req.BaseRevision,
		HeadRevision:   req.AssembledRevision,
		RevmuxTask:     taskName,
		RevmuxRun:      runName,
		Profile:        profile,
		MaxRounds:      maxRounds,
		Workdir:        req.Workdir,
		ReviewsRoot:    reviewsRoot,
		Goal:           goal,
		ProtectedRoots: protectedRoots,
		BeforeCommand:  beforeCmd,
		CleanupLock:    r.cleanupLock,
	})
	if err := reviewCleanupPendingErr(res); err != nil {
		return DeliveryUnitReviewOutcome{}, err
	}
	if hookAdmissionErr != nil {
		return DeliveryUnitReviewOutcome{}, hookAdmissionErr
	}
	if r.checkAdmission != nil {
		if err := r.checkAdmission(); err != nil {
			return DeliveryUnitReviewOutcome{}, err
		}
	}
	return formatMergeTrainReviewOutcome(res, taskName, runName), nil
}

func (r *TrustedMergeTrainReviewRunner) reserveReviewRound(ctx context.Context, req MergeTrainReviewRequest, maxRounds int) (DeliveryUnitReviewOutcome, bool) {
	if r.db == nil || req.AttemptID == "" {
		return DeliveryUnitReviewOutcome{}, false
	}
	allowed, resErr := r.db.ReserveMergeTrainReviewRound(ctx, req.ItemID, req.AttemptID, req.FocusInteraction, maxRounds)
	if resErr != nil {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: sanitizeDeliveryText(resErr.Error(), 512)}, true
	}
	if !allowed {
		return DeliveryUnitReviewOutcome{Passed: false, Summary: "revmux review round budget exhausted"}, true
	}
	return DeliveryUnitReviewOutcome{}, false
}

func formatMergeTrainReviewOutcome(res revmuxrun.RunResult, taskName, runName string) DeliveryUnitReviewOutcome {
	ref := taskName + "/" + runName
	if res.Outcome == revmuxrun.OutcomePassed {
		return DeliveryUnitReviewOutcome{Passed: true, ReviewRef: ref, Summary: "revmux passed"}
	}
	summary := strings.TrimSpace(res.Reason)
	if summary == "" {
		summary = "revmux " + string(res.Outcome)
	}
	reviewRef := ""
	if res.Outcome == revmuxrun.OutcomeFailed {
		reviewRef = ref
	}
	return DeliveryUnitReviewOutcome{Passed: false, ReviewRef: reviewRef, Summary: sanitizeDeliveryText(summary, 512)}
}

func (r *TrustedMergeTrainReviewRunner) verifyBoundary(ctx context.Context, req MergeTrainReviewRequest, reviewsRoot string, cfg *acp.ReviewConfig) ([]string, string) {
	helper := ACPWorkers{Paths: r.paths}
	if !helper.safeRoots(req.Workdir, cfg.Home) ||
		!helper.safeRoots(cfg.ConfigDir, cfg.Home) ||
		!helper.safeReviewsRoot(reviewsRoot) {
		return nil, "review configuration or workspace path is unsafe or overlaps daemon state"
	}
	repoRoots, err := collectRepositoryBoundaryRoots(ctx, req.ProjectRoot, req.Workdir, req.RepoCommonDir)
	if err != nil {
		return nil, "project repository worktree roots could not be verified"
	}
	worktreesRoot := filepath.Clean(r.paths.DataDir) + ".worktrees"
	revCheck := verifyReviewPathsWithRoots(r.paths, req.ProjectRoot, req.RepoCommonDir, worktreesRoot, reviewsRoot, cfg, repoRoots)
	if revCheck.Status != CheckPass {
		return nil, firstIssueMessage(revCheck.Issues, "review configuration or workspace path is unsafe or overlaps daemon state")
	}
	protected := deduplicateCleanPaths(append(
		nonEmptyPaths(req.ProjectRoot, req.RepoCommonDir, r.paths.DataDir, r.paths.TokenFile, worktreesRoot),
		repoRoots...,
	))
	return protected, ""
}

// MergeTrainServiceOption configures optional trusted runners and test-only
// external targets on MergeTrainService.
type MergeTrainServiceOption func(*MergeTrainService)

// WithMergeTrainTarget wires an external recipient (nil in production local-only mode).
func WithMergeTrainTarget(target MergeTrainTarget) MergeTrainServiceOption {
	return func(s *MergeTrainService) {
		s.target = target
	}
}

// WithMergeTrainCheckRunner wires a trusted project check runner (delivery_checks).
func WithMergeTrainCheckRunner(runner DeliveryUnitCheckRunner) MergeTrainServiceOption {
	return func(s *MergeTrainService) {
		s.checkRunner = runner
	}
}

// WithMergeTrainReviewRunner wires a trusted revmux review runner.
func WithMergeTrainReviewRunner(runner MergeTrainReviewRunner) MergeTrainServiceOption {
	return func(s *MergeTrainService) {
		s.reviewRunner = runner
	}
}

// WithMergeTrainCheckAdmission wires a daemon admission check before worker ticks.
func WithMergeTrainCheckAdmission(fn func() error) MergeTrainServiceOption {
	return func(s *MergeTrainService) {
		s.checkAdmission = fn
	}
}

// WithMergeTrainRuntime wires the shared ACPRuntime snapshot so merge train
// candidate claims enforce the same project and repository concurrency limits
// as ACP workers.
func WithMergeTrainRuntime(rt *ACPRuntime) MergeTrainServiceOption {
	return func(s *MergeTrainService) {
		s.runtime = rt
	}
}
