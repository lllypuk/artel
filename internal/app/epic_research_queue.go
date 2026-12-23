package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/jsonwire"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const (
	maxResearchProposalJSONNesting = 16
	researchInspectTimeout         = 30 * time.Second
)

var errResearchRepositoryChanged = errors.New("epic research project repository changed")

// EpicResearchQueueHandler executes claimed epic_research attempts through the
// isolated ResearchExecutor and atomically persists verified proposals via
// store.AcceptEpicResearch.
type EpicResearchQueueHandler struct {
	Database       *store.Store
	Paths          local.Paths
	Instance       string
	Config         acp.Config
	Runtime        *ACPRuntime
	MaxOutputBytes int
	// CheckAdmission fences launch and prompt start when daemon ownership is lost.
	CheckAdmission func() error
}

type admissionLostError struct{ err error }

func (e admissionLostError) Error() string { return e.err.Error() }
func (e admissionLostError) Unwrap() error { return e.err }

func (h *EpicResearchQueueHandler) checkAdmission() error {
	if h.CheckAdmission == nil {
		return nil
	}
	if err := h.CheckAdmission(); err != nil {
		return admissionLostError{err: err}
	}
	return nil
}

// NewEpicResearchQueueHandler constructs the default queue handler for isolated
// coordinator epic research attempts.
func NewEpicResearchQueueHandler(db *store.Store, paths local.Paths, instance string, cfg acp.Config) *EpicResearchQueueHandler {
	return &EpicResearchQueueHandler{
		Database: db,
		Paths:    paths,
		Instance: instance,
		Config:   cfg,
	}
}

// NewEpicResearchQueueHandlerWithRuntime constructs a queue handler that reads
// protected roots and project research configurations from runtime's shared
// immutable snapshots.
func NewEpicResearchQueueHandlerWithRuntime(db *store.Store, paths local.Paths, instance string, runtime *ACPRuntime) *EpicResearchQueueHandler {
	return &EpicResearchQueueHandler{
		Database: db,
		Paths:    paths,
		Instance: instance,
		Runtime:  runtime,
	}
}

func (h *EpicResearchQueueHandler) currentSnapshot() *ACPRuntimeSnapshot {
	if h.Runtime != nil {
		if snap := h.Runtime.Snapshot(); snap != nil {
			return snap
		}
	}
	return &ACPRuntimeSnapshot{
		ACPLoaded: true,
		Resolved: acp.ResolvedConfig{
			Config: h.Config,
		},
		ForbiddenRoots:      WorkspaceForbiddenRoots(h.Paths, h.Instance, h.Config),
		ResearchDeniedPaths: ResearchPrivateDeniedPaths(h.Paths, h.Instance, h.Config),
	}
}

// A concurrent refresh may temporarily suspend new claims while Git is
// slow. Reuse the claimed profile only in this attempt's private view of
// the current snapshot. Never publish it or override actual binding issues.
// Every gate still checks live Git, the durable binding and launch policy.
func (h *EpicResearchQueueHandler) snapshotForClaim(id string, proj acp.Project) *ACPRuntimeSnapshot {
	snap := h.currentSnapshot()
	pending, ok := snap.Resolved.PendingIdentity[id]
	if !ok || acp.VerifyResearchProfileBinding(proj, pending) != nil {
		return snap
	}
	view := *snap
	view.Resolved.Config.Projects = maps.Clone(snap.Resolved.Config.Projects)
	view.Resolved.Config.Projects[id] = proj
	view.Resolved.BoundProjects = maps.Clone(snap.Resolved.BoundProjects)
	view.Resolved.BoundProjects[id] = pending
	return &view
}

func (h *EpicResearchQueueHandler) turnTimeout(snap *ACPRuntimeSnapshot) time.Duration {
	if snap == nil || snap.Resolved.Config.TurnTimeoutSeconds <= 0 {
		return DefaultResearchTimeout
	}
	d := time.Duration(snap.Resolved.Config.TurnTimeoutSeconds) * time.Second
	if d > MaxResearchTimeout {
		return MaxResearchTimeout
	}
	return d
}

func (h *EpicResearchQueueHandler) inspectProject(ctx context.Context, snap *ACPRuntimeSnapshot, workspaces *RequestWorkspaces, projectRoot, expectedCommonDir string) (worktree.ProjectInspection, string, error) {
	readiness := &ProjectReadiness{paths: h.Paths, instance: h.Instance, acpLoaded: snap.ACPLoaded, config: snap.Resolved.Config, runtime: h.Runtime}
	if err := readiness.checkResearchProjectPathsWithSnapshot(snap, projectRoot, expectedCommonDir); err != nil {
		return worktree.ProjectInspection{}, "project_path_unsafe", nil
	}
	inspectTimeout := min(researchInspectTimeout, h.turnTimeout(snap))
	inspectCtx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	insp, err := workspaces.InspectProject(inspectCtx, projectRoot)
	if err != nil {
		if ctx.Err() != nil {
			return worktree.ProjectInspection{}, "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(inspectCtx.Err(), context.DeadlineExceeded) {
			return worktree.ProjectInspection{}, "project_inspect_timeout", nil
		}
		return worktree.ProjectInspection{}, "project_inspect_failed", nil
	}
	if !insp.GitRepository || !insp.HeadCommitPresent || !insp.WorktreeConstraintsOK || insp.HeadRevision == "" || insp.RepoCommonDir == "" {
		for _, issue := range insp.Issues {
			if issue.Code == "workspace_path_overlap" || issue.Code == "root_unsafe_path" || issue.Code == "worktrees_root_unsafe" {
				return insp, "project_path_unsafe", nil
			}
		}
		return insp, "project_repository_invalid", nil
	}
	if expectedCommonDir != "" && insp.RepoCommonDir != expectedCommonDir {
		return insp, "project_repository_changed", nil
	}
	return insp, "", nil
}

func (h *EpicResearchQueueHandler) verifyDurableResearchBinding(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	claimed *store.ClaimedEpicResearch,
	insp worktree.ProjectInspection,
) (bool, error) {
	binding, bound, err := h.Database.DispatchProjectACPBinding(ctx, claimed.ProjectID, claimed.ProjectRoot)
	if errors.Is(err, store.ErrACPNoLongerReady) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bound {
		if snap != nil {
			if _, wasBound := snap.Resolved.BoundProjects[claimed.ProjectID]; wasBound {
				return false, nil
			}
		}
		return true, nil
	}
	if expected, ok := snap.Resolved.BoundProjects[claimed.ProjectID]; ok && !sameProjectACPBinding(expected, binding) {
		return false, nil
	}
	proj, ok := loadedProjectFromSnapshot(snap, claimed.ProjectID)
	if !ok ||
		binding.CanonicalRoot != claimed.ProjectRoot ||
		binding.RepoCommonDir != claimed.RepoCommonDir ||
		binding.RepoCommonDir != insp.RepoCommonDir ||
		(binding.ObjectFormat != "" && insp.ObjectFormat != binding.ObjectFormat) ||
		acp.VerifyResearchProfileBinding(proj, binding) != nil {
		return false, nil
	}
	return true, nil
}

func (h *EpicResearchQueueHandler) finishNonSucceeded(
	ctx context.Context,
	claimed *store.ClaimedEpicResearch,
	fromState, toState domain.BackgroundOperationState,
	reasonCode string,
) error {
	if err := h.checkAdmission(); err != nil {
		return err
	}
	err := h.Database.FinishEpicResearch(ctx, claimed, fromState, toState, reasonCode)
	if errors.Is(err, store.ErrBackgroundOperationStateMismatch) {
		return nil
	}
	return err
}

// Run executes one claimed epic research attempt outside SQLite transactions.
// Ordinary failures complete the attempt cleanly so independent slots proceed;
// acp.ErrCleanupPending is returned directly to stop unsafe scheduling.
func (h *EpicResearchQueueHandler) Run(
	ctx context.Context,
	proj acp.Project,
	claimed *store.ClaimedEpicResearch,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	if err := h.checkAdmission(); err != nil {
		return err
	}
	snap := h.snapshotForClaim(claimed.ProjectID, proj)
	insp, reason, err := h.inspectProject(ctx, snap, workspaces, claimed.ProjectRoot, claimed.RepoCommonDir)
	if err != nil || reason != "" {
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, reason)
	}
	if valid, err := h.verifyDurableResearchBinding(ctx, snap, claimed, insp); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	} else if !valid {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_policy_changed")
	}
	launch, err := h.checkResearchBinding(ctx, snap, claimed)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_policy_changed")
	}
	promptCtx, err := h.Database.LoadEpicResearchPromptContext(ctx, claimed)
	if err != nil {
		return h.handlePreRunContextError(ctx, claimed, err)
	}

	prompt, err := buildEpicResearchQueuePrompt(promptCtx)
	if err != nil {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationSetup, domain.BackgroundOperationFailed, "research_prompt_invalid")
	}
	if err := h.checkAdmission(); err != nil {
		return err
	}
	return h.executeAndPersist(ctx, snap, launch, claimed, prompt, lock, workspaces)
}

var errResearchPolicyChanged = errors.New("queued research policy changed; submit a new explicit attempt")

func (h *EpicResearchQueueHandler) checkResearchBinding(ctx context.Context, snap *ACPRuntimeSnapshot, claimed *store.ClaimedEpicResearch) (researchLaunch, error) {
	readiness := &ProjectReadiness{paths: h.Paths, instance: h.Instance, acpLoaded: snap.ACPLoaded, config: snap.Resolved.Config, runtime: h.Runtime}
	launch, err := readiness.researchLaunchWithSnapshot(ctx, snap, claimed.ProjectID, claimed.ProjectRoot, claimed.RepoCommonDir, h.Paths.DataDir+".worktrees")
	if err != nil {
		return launch, errResearchPolicyChanged
	}
	if claimed.Binding == (store.EpicResearchBinding{}) && launch.binding.Mode == string(acp.ResearchLandlock) {
		return launch, nil
	}
	if launch.binding != claimed.Binding {
		return launch, errResearchPolicyChanged
	}
	return launch, nil
}

func (h *EpicResearchQueueHandler) verifyLaunchPolicy(ctx context.Context, workspaces *RequestWorkspaces, proj acp.Project, claimed *store.ClaimedEpicResearch, binding store.EpicResearchBinding) error {
	snap := h.snapshotForClaim(claimed.ProjectID, proj)
	insp, reason, err := h.inspectProject(ctx, snap, workspaces, claimed.ProjectRoot, claimed.RepoCommonDir)
	if err != nil {
		return err
	}
	if reason != "" {
		return errResearchRepositoryChanged
	}
	launch, err := h.checkResearchBinding(ctx, snap, claimed)
	if err != nil || launch.binding != binding {
		return errResearchPolicyChanged
	}
	// Read the registration last, after potentially blocking Git and policy checks.
	if valid, err := h.verifyDurableResearchBinding(ctx, snap, claimed, insp); err != nil {
		return err
	} else if !valid {
		return errResearchPolicyChanged
	}
	return nil
}

func (h *EpicResearchQueueHandler) handlePreRunContextError(ctx context.Context, claimed *store.ClaimedEpicResearch, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	var staleErr *store.EpicResearchStaleError
	if errors.As(err, &staleErr) {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationSetup, staleErr.State, staleErr.ReasonCode)
	}
	if errors.Is(err, store.ErrBackgroundOperationStateMismatch) {
		return nil
	}
	return err
}

func (h *EpicResearchQueueHandler) executeAndPersist(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	launch researchLaunch,
	claimed *store.ClaimedEpicResearch,
	prompt string,
	lock *os.File,
	workspaces *RequestWorkspaces,
) error {
	proj := snap.Resolved.Config.Projects[claimed.ProjectID]
	executor := &ResearchExecutor{
		DataDir:                h.Paths.DataDir,
		ForbiddenRoots:         snap.ForbiddenRoots,
		PrivateReadDeniedPaths: snap.ResearchDeniedPaths,
		CleanupLock:            lock,
		LockProject:            workspaces.LockProject,
	}
	var admissionErr error
	var beforePromptErr error
	var runningCommitted bool
	outcome, runErr := executor.Run(ctx, ResearchRequest{
		ProjectRoot:           claimed.ProjectRoot,
		ExpectedRepoCommonDir: claimed.RepoCommonDir,
		PinnedSHA:             claimed.BaseSHA,
		Profile:               launch.profile,
		Executable:            launch.executable,
		Dependencies:          launch.dependencies,
		Mode:                  acp.ResearchMode(launch.binding.Mode),
		SandboxOption:         launch.sandbox,
		BlockedLaunchPaths:    launch.blockedLaunchPaths,
		Prompt:                prompt,
		Timeout:               h.turnTimeout(snap),
		MaxOutputBytes:        h.MaxOutputBytes,
		BeforeLaunch: func() error {
			if err := h.checkAdmission(); err != nil {
				admissionErr = err
				return err
			}
			return h.verifyLaunchPolicy(ctx, workspaces, proj, claimed, launch.binding)
		},
		BeforePrompt: func(turnCtx context.Context, _ string, _ acp.SessionInfo) error {
			if err := h.checkAdmission(); err != nil {
				admissionErr = err
				return err
			}
			if err := h.beforePromptGate(turnCtx, workspaces, proj, claimed, launch.binding); err != nil {
				beforePromptErr = err
				return err
			}
			runningCommitted = true
			return nil
		},
	})
	if errors.Is(runErr, acp.ErrCleanupPending) {
		return runErr
	}
	// On daemon shutdown leave the durable setup/running state for RecoverACP.
	if ctx.Err() != nil {
		return nil
	}
	if admissionErr != nil {
		return admissionErr
	}
	var adm admissionLostError
	if errors.As(beforePromptErr, &adm) {
		return adm.err
	}
	fromState := domain.BackgroundOperationSetup
	if runningCommitted {
		fromState = domain.BackgroundOperationRunning
	}
	if runErr != nil {
		return h.handleRunError(ctx, claimed, fromState, beforePromptErr, runErr, outcome.Observation)
	}
	return h.verifyAndAcceptOutcome(ctx, claimed, outcome)
}

func (h *EpicResearchQueueHandler) beforePromptGate(turnCtx context.Context, workspaces *RequestWorkspaces, proj acp.Project, claimed *store.ClaimedEpicResearch, binding store.EpicResearchBinding) error {
	if err := turnCtx.Err(); err != nil {
		return err
	}
	if err := probeResearchMode(acp.ResearchMode(binding.Mode)); err != nil {
		return err
	}
	if err := h.verifyLaunchPolicy(turnCtx, workspaces, proj, claimed, binding); err != nil {
		return err
	}
	if err := h.checkAdmission(); err != nil {
		return err
	}
	if err := turnCtx.Err(); err != nil {
		return err
	}
	return h.Database.StartEpicResearchPrompt(turnCtx, claimed)
}

func (h *EpicResearchQueueHandler) handleRunError(
	ctx context.Context,
	claimed *store.ClaimedEpicResearch,
	fromState domain.BackgroundOperationState,
	beforePromptErr, runErr error,
	obs acp.TurnObservation,
) error {
	var staleErr *store.EpicResearchStaleError
	if errors.As(beforePromptErr, &staleErr) {
		return h.finishNonSucceeded(ctx, claimed, fromState, staleErr.State, staleErr.ReasonCode)
	}
	if errors.Is(beforePromptErr, store.ErrBackgroundOperationStateMismatch) {
		return nil
	}
	reason := classifyResearchRunFailure(beforePromptErr, runErr, obs)
	return h.finishNonSucceeded(ctx, claimed, fromState, domain.BackgroundOperationFailed, reason)
}

func classifyResearchRunFailure(beforePromptErr, runErr error, obs acp.TurnObservation) string {
	failure := errors.Join(beforePromptErr, runErr)
	switch {
	case errors.Is(failure, errResearchPolicyChanged):
		return "research_policy_changed"
	case errors.Is(runErr, acp.ErrResearchPolicyLost):
		return "research_policy_lost"
	case errors.Is(runErr, acp.ErrResearchSessionRefused):
		return "research_session_refused"
	case errors.Is(failure, acp.ErrIsolationUnavailable) || errors.Is(failure, acp.ErrResearchSupervisionUnavailable):
		return "isolation_unavailable"
	case errors.Is(beforePromptErr, errResearchRepositoryChanged) ||
		errors.Is(runErr, worktree.ErrRepositoryMismatch) ||
		errors.Is(runErr, worktree.ErrUnsafePath):
		return "project_repository_changed"
	case errors.Is(runErr, worktree.ErrResearchCleanupFailed) || errors.Is(runErr, ErrResearchRuntimeCleanup):
		return "research_cleanup_failed"
	case isLaunchPinMismatch(runErr):
		return "research_policy_changed"
	case errors.Is(runErr, ErrResearchVerifyFailed):
		return "research_verification_failed"
	case errors.Is(runErr, acp.ErrOutputTooLarge):
		return "research_output_too_large"
	case errors.Is(runErr, acp.ErrInvalidResearchOutput):
		return "research_output_invalid"
	case errors.Is(runErr, ErrEmptyResearchOutput):
		return "research_output_empty"
	case errors.Is(failure, context.DeadlineExceeded) || obs.FailureKind == acp.FailureTimeout:
		return "research_timeout"
	case errors.Is(runErr, acp.ErrResearchPolicyUnconfirmed):
		return "research_policy_unconfirmed"
	default:
		return "research_execution_failed"
	}
}

func isLaunchPinMismatch(err error) bool {
	var lerr *acp.LaunchError
	return errors.As(err, &lerr) && lerr.Code == "launch_pin_mismatch"
}

type verifiedEpicResearchProposal struct {
	turn  store.EpicResearchTurn
	input store.ReviseEpicGoalVersionInput
}

func (v verifiedEpicResearchProposal) VerifiedProposal(_ context.Context, turn store.EpicResearchTurn) (store.EpicResearchTurn, store.ReviseEpicGoalVersionInput, error) {
	if turn != v.turn {
		return store.EpicResearchTurn{}, store.ReviseEpicGoalVersionInput{}, domain.Conflict("research turn mismatch")
	}
	return v.turn, v.input, nil
}

func (h *EpicResearchQueueHandler) verifyAndAcceptOutcome(ctx context.Context, claimed *store.ClaimedEpicResearch, outcome ResearchOutcome) error {
	if outcome.BaseRevision != claimed.BaseSHA || outcome.RepoCommonDir != claimed.RepoCommonDir {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "research_verification_failed")
	}
	parsed, err := parseEpicResearchProposalJSON(outcome.Output)
	if err != nil {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "research_proposal_invalid")
	}
	turn := store.EpicResearchTurn{
		ProjectID:       claimed.ProjectID,
		GoalID:          claimed.GoalID,
		TurnID:          claimed.AttemptID,
		BaseSHA:         outcome.BaseRevision,
		ExpectedVersion: claimed.ExpectedVersion,
		Claim:           claimed.Claim,
		DecisionID:      claimed.DecisionID,
		Binding:         claimed.Binding,
	}
	in := store.ReviseEpicGoalVersionInput{
		ProjectID:       claimed.ProjectID,
		ExpectedVersion: claimed.ExpectedVersion,
		Goal:            parsed.Goal,
		Boundaries:      parsed.Boundaries,
		Criteria:        parsed.Criteria,
		DeliveryScope:   parsed.DeliveryScope,
	}
	if err := h.checkAdmission(); err != nil {
		return err
	}
	_, acceptErr := h.Database.AcceptEpicResearch(ctx, turn, verifiedEpicResearchProposal{turn: turn, input: in})
	if acceptErr == nil {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	var staleErr *store.EpicResearchStaleError
	if errors.As(acceptErr, &staleErr) {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationRunning, staleErr.State, staleErr.ReasonCode)
	}
	if errors.Is(acceptErr, store.ErrBackgroundOperationStateMismatch) {
		return nil
	}
	var domErr *domain.Error
	if errors.As(acceptErr, &domErr) {
		return h.finishNonSucceeded(ctx, claimed, domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, "research_proposal_rejected")
	}
	return acceptErr
}

type epicResearchPromptVersion struct {
	Version       int64                         `json:"version"`
	Goal          string                        `json:"goal"`
	Boundaries    []string                      `json:"boundaries"`
	Criteria      []domain.EpicGoalCriterion    `json:"criteria"`
	DeliveryScope []domain.EpicGoalDeliveryItem `json:"delivery_scope"`
}

func buildEpicResearchQueuePrompt(ctxData store.EpicResearchPromptContext) (string, error) {
	var b strings.Builder
	b.WriteString("Analyze the repository at this pinned commit and produce a concrete epic goal proposal for the owner's idea.\n")
	b.WriteString("Return EXACTLY ONE JSON object and nothing else (no markdown fences, no commentary before or after the JSON).\n")
	b.WriteString("Required top-level fields: goal (string), boundaries (non-empty string array), criteria (non-empty array of {id, description, check, required}), delivery_scope (non-empty array of {key, title, summary?, criteria_ids, depends_on?}).\n")
	b.WriteString("Do not include identifiers such as project_id, goal_id, expected_version, version, or base_sha.\n")
	b.WriteString("Every criterion id and delivery_scope key must match ^[a-z0-9][a-z0-9._-]*$. Every criterion must have a non-empty verifiable check. Every required criterion must be covered by at least one delivery_scope item. depends_on must be acyclic.\n")
	b.WriteString("\nOwner idea brief:\n")
	b.WriteString(ctxData.Goal.Brief)
	b.WriteString("\n")
	if ctxData.LatestVersion != nil {
		prev, err := json.Marshal(epicResearchPromptVersion{
			Version:       ctxData.LatestVersion.Version,
			Goal:          ctxData.LatestVersion.Goal,
			Boundaries:    ctxData.LatestVersion.Boundaries,
			Criteria:      ctxData.LatestVersion.Criteria,
			DeliveryScope: ctxData.LatestVersion.DeliveryScope,
		})
		if err != nil {
			return "", err
		}
		b.WriteString("\nRevise this prior proposal version while preserving all existing required criteria and addressing the owner's feedback:\n")
		b.Write(prev)
		b.WriteString("\n")
	}
	if ctxData.Decision != nil && strings.TrimSpace(ctxData.Decision.Comment) != "" {
		b.WriteString("\nOwner changes_requested comment:\n")
		b.WriteString(ctxData.Decision.Comment)
		b.WriteString("\n")
	}
	return b.String(), nil
}

type parsedEpicResearchProposal struct {
	Goal          string
	Boundaries    []string
	Criteria      []domain.EpicGoalCriterion
	DeliveryScope []domain.EpicGoalDeliveryItem
}

func parseEpicResearchProposalJSON(raw string) (parsedEpicResearchProposal, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed[0] != '{' || !utf8.ValidString(trimmed) {
		return parsedEpicResearchProposal{}, errors.New("research output must be a single UTF-8 JSON object")
	}
	data := []byte(trimmed)
	if err := rejectDuplicateResearchJSONKeys(data); err != nil {
		return parsedEpicResearchProposal{}, err
	}
	top, err := decodeExactJSONObject(data, []string{"goal", "boundaries", "criteria", "delivery_scope"}, []string{"goal", "boundaries", "criteria", "delivery_scope"})
	if err != nil {
		return parsedEpicResearchProposal{}, err
	}
	goal, err := decodeStrictJSONText(top["goal"])
	if err != nil {
		return parsedEpicResearchProposal{}, err
	}
	boundaries, err := decodeStrictJSONStringSlice(top["boundaries"])
	if err != nil {
		return parsedEpicResearchProposal{}, err
	}
	criteria, err := decodeStrictResearchCriteria(top["criteria"])
	if err != nil {
		return parsedEpicResearchProposal{}, err
	}
	scope, err := decodeStrictResearchDeliveryScope(top["delivery_scope"])
	if err != nil {
		return parsedEpicResearchProposal{}, err
	}
	return parsedEpicResearchProposal{
		Goal:          goal,
		Boundaries:    boundaries,
		Criteria:      criteria,
		DeliveryScope: scope,
	}, nil
}

func rejectDuplicateResearchJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var scan func(int) error
	scan = func(depth int) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		if depth >= maxResearchProposalJSONNesting {
			return errors.New("JSON nesting limit exceeded")
		}
		switch delim {
		case '{':
			seen := make(map[string]bool)
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return err
				}
				k, ok := kTok.(string)
				if !ok || seen[k] {
					return errors.New("duplicate JSON key")
				}
				seen[k] = true
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = dec.Token()
		return err
	}
	if err := scan(0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}

func decodeExactJSONObject(raw []byte, allowed, required []string) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return nil, err
	}
	allowedSet := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = true
	}
	for k, v := range obj {
		if !allowedSet[k] {
			return nil, fmt.Errorf("unexpected JSON field %q", k)
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, fmt.Errorf("null JSON field %q", k)
		}
	}
	for _, k := range required {
		if _, ok := obj[k]; !ok {
			return nil, fmt.Errorf("missing required JSON field %q", k)
		}
	}
	return obj, nil
}

func decodeStrictJSONText(raw json.RawMessage) (string, error) {
	var t jsonwire.Text
	if err := json.Unmarshal(bytes.TrimSpace(raw), &t); err != nil {
		return "", err
	}
	return string(t), nil
}

func decodeStrictJSONStringSlice(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("expected JSON string array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	out := make([]string, len(items))
	for i, item := range items {
		s, err := decodeStrictJSONText(item)
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func decodeStrictJSONBool(raw json.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("true")) {
		return true, nil
	}
	if bytes.Equal(trimmed, []byte("false")) {
		return false, nil
	}
	return false, errors.New("expected JSON boolean")
}

func decodeStrictResearchCriteria(raw json.RawMessage) ([]domain.EpicGoalCriterion, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("expected criteria array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	fields := []string{"id", "description", "check", "required"}
	out := make([]domain.EpicGoalCriterion, len(items))
	for i, item := range items {
		obj, err := decodeExactJSONObject(item, fields, fields)
		if err != nil {
			return nil, err
		}
		id, err := decodeStrictJSONText(obj["id"])
		if err != nil {
			return nil, err
		}
		desc, err := decodeStrictJSONText(obj["description"])
		if err != nil {
			return nil, err
		}
		chk, err := decodeStrictJSONText(obj["check"])
		if err != nil {
			return nil, err
		}
		req, err := decodeStrictJSONBool(obj["required"])
		if err != nil {
			return nil, err
		}
		out[i] = domain.EpicGoalCriterion{ID: id, Description: desc, Check: chk, Required: req}
	}
	return out, nil
}

func decodeStrictResearchDeliveryScope(raw json.RawMessage) ([]domain.EpicGoalDeliveryItem, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("expected delivery_scope array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, err
	}
	allowed := []string{"key", "title", "summary", "criteria_ids", "depends_on"}
	required := []string{"key", "title", "criteria_ids"}
	out := make([]domain.EpicGoalDeliveryItem, len(items))
	for i, item := range items {
		obj, err := decodeExactJSONObject(item, allowed, required)
		if err != nil {
			return nil, err
		}
		key, err := decodeStrictJSONText(obj["key"])
		if err != nil {
			return nil, err
		}
		title, err := decodeStrictJSONText(obj["title"])
		if err != nil {
			return nil, err
		}
		var summary string
		if rawSummary, ok := obj["summary"]; ok {
			summary, err = decodeStrictJSONText(rawSummary)
			if err != nil {
				return nil, err
			}
		}
		criteriaIDs, err := decodeStrictJSONStringSlice(obj["criteria_ids"])
		if err != nil {
			return nil, err
		}
		var dependsOn []string
		if rawDeps, ok := obj["depends_on"]; ok {
			dependsOn, err = decodeStrictJSONStringSlice(rawDeps)
			if err != nil {
				return nil, err
			}
		}
		out[i] = domain.EpicGoalDeliveryItem{
			Key:         key,
			Title:       title,
			Summary:     summary,
			CriteriaIDs: criteriaIDs,
			DependsOn:   dependsOn,
		}
	}
	return out, nil
}
