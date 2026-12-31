package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const directTodoPrepareBackoff = 5 * time.Second

// stepDirectProjectRequests advances deterministic Go orchestration for
// execution_mode='direct' requests belonging to projectID without ever running
// an LLM coordinator turn. It respects admission checks, concurrency bounds,
// candidate_check verification, trusted card acceptance, mandatory pre-close
// revmux review and acceptance checks, rework loops preserving round budgets,
// and single atomic close.
func (w *ACPWorkers) stepDirectProjectRequests(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	workspaces *RequestWorkspaces,
	prepareBackoff map[string]time.Time,
) (bool, error) {
	if w.Database == nil || workspaces == nil {
		return false, nil
	}
	states, err := w.Database.ListDirectRequests(ctx, projectID)
	if err != nil {
		return false, err
	}
	if len(states) == 0 {
		return false, nil
	}

	maxConc := proj.EffectiveMaxConcurrentRequests()
	runnableDirect := countRunnableDirectRequests(states)

	progressed := false
	for _, st := range states {
		if ctx.Err() != nil {
			return progressed, nil
		}
		if err := w.checkAdmission(); err != nil {
			return progressed, err
		}
		didStep, startedTodo, stepErr := w.stepSingleDirectRequest(ctx, snap, projectID, proj, st, runnableDirect, maxConc, workspaces, prepareBackoff)
		if stepErr != nil {
			if isIsolatedDirectDomainError(stepErr) {
				continue
			}
			return progressed, stepErr
		}
		if startedTodo {
			runnableDirect++
		}
		if didStep {
			progressed = true
		}
	}
	return progressed, nil
}

func countRunnableDirectRequests(states []store.DirectRequestState) int {
	n := 0
	for _, st := range states {
		if st.Request.State == "in_progress" &&
			!st.HasOpenDecision &&
			!st.HasBlocked &&
			!st.Request.PlanApprovalPending() &&
			!directWaitingOnlyForSetupBackoff(st) &&
			!directWaitingOnlyOnReviewPause(st) {
			n++
		}
	}
	return n
}

func directWaitingOnlyOnReviewPause(st store.DirectRequestState) bool {
	if st.ReviewPause == nil {
		return false
	}
	if st.HasActiveExecutor || st.HasOpenCandidate || st.HasActiveTechOp || st.HasActiveReview || st.HasActiveAcceptance {
		return false
	}
	if st.ReviewPause.Mode == domain.ReviewPauseModePaused {
		return true
	}
	if st.HasDirectedDeveloper {
		return false
	}
	if st.LatestReview != nil && st.LatestReview.State == domain.RequestReviewPassed {
		return false
	}
	return len(st.Cards) == 1 && st.Cards[0].State == "review" && st.Cards[0].ReviewStatus == domain.CardReviewStatusAccepted
}

func directWaitingOnlyForSetupBackoff(st store.DirectRequestState) bool {
	if !st.HasSetupRetryBackoff || st.HasActiveExecutor || st.HasOpenCandidate ||
		st.HasActiveTechOp || st.HasActiveReview || st.HasActiveAcceptance {
		return false
	}
	if st.HasDirectedDeveloper {
		return true
	}
	if len(st.Cards) == 1 {
		c := st.Cards[0]
		if c.State == "planned" || c.State == "development" || c.ReviewStatus == domain.CardReviewStatusReworkRequested {
			return true
		}
	}
	return false
}

func directRequestBusyOrPaused(st store.DirectRequestState) bool {
	return st.HasOpenDecision || st.HasBlocked || st.HasActiveExecutor ||
		st.HasOpenCandidate || st.HasActiveTechOp || st.HasActiveReview ||
		st.HasActiveAcceptance || st.HasDirectedDeveloper || st.Request.PlanApprovalPending() ||
		(st.ReviewPause != nil && st.ReviewPause.Mode == domain.ReviewPauseModePaused)
}

func (w *ACPWorkers) stepSingleDirectRequest(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	runnableDirect, maxConc int,
	workspaces *RequestWorkspaces,
	prepareBackoff map[string]time.Time,
) (progressed, startedTodo bool, err error) {
	if directRequestBusyOrPaused(st) {
		return false, false, nil
	}
	if st.Request.State == "todo" {
		if runnableDirect >= maxConc {
			return false, false, nil
		}
		didStart, stepErr := w.stepDirectTodoRequest(ctx, snap, projectID, st, workspaces, prepareBackoff)
		return didStart, didStart, stepErr
	}
	didStep, stepErr := w.stepDirectInProgressRequest(ctx, snap, projectID, proj, st, workspaces)
	return didStep, false, stepErr
}

func isIsolatedDirectDomainError(err error) bool {
	var dErr *domain.Error
	return errors.As(err, &dErr)
}

func (w *ACPWorkers) stepDirectTodoRequest(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	st store.DirectRequestState,
	workspaces *RequestWorkspaces,
	prepareBackoff map[string]time.Time,
) (bool, error) {
	if prepareBackoff != nil {
		if until, ok := prepareBackoff[st.Request.ID]; ok && time.Now().Before(until) {
			return false, nil
		}
	}
	projRoot := strings.TrimSpace(st.QueuedWorkspace)
	if projRoot == "" && snap != nil {
		projRoot = snap.ProjectRoots[projectID]
	}
	if projRoot == "" {
		p, found, err := w.Database.Project(ctx, projectID)
		if err != nil || !found || p.Archived {
			return false, err
		}
		projRoot = p.RootPath
	}
	if _, err := workspaces.Prepare(ctx, st.Request.ID, projRoot); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if prepareBackoff != nil {
			prepareBackoff[st.Request.ID] = time.Now().Add(directTodoPrepareBackoff)
		}
		_ = w.Database.DirectRecordTodoPrepareError(ctx, st.Request.ID,
			"direct-mode workspace preparation failed (will retry): "+SafeWorkspaceReason(err))
		return false, nil
	}
	if prepareBackoff != nil {
		delete(prepareBackoff, st.Request.ID)
	}
	_, started, err := w.Database.StartDirectRequest(ctx, st.Request.ID)
	return started, err
}

func (w *ACPWorkers) stepDirectInProgressRequest(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	workspaces *RequestWorkspaces,
) (bool, error) {
	if len(st.Cards) != 1 || st.Workspace == nil || st.Workspace.State != store.RequestWorkspaceReady {
		return false, nil
	}
	card := st.Cards[0]
	if card.State == "planned" || card.State == "development" || card.State == "done" {
		return false, nil
	}
	if card.ReviewStatus == domain.CardReviewStatusReworkRequested {
		return false, nil
	}

	// Stage 0: Before branching between pending/reverify and accepted cards
	// (and regardless of whether DeliveryChecks is currently configured),
	// restore any unresolved terminal candidate_check or candidate_review block
	// matching the exact current (card.Version, card.Revision).
	if card.Revision != "" {
		if op := unresolvedDirectTechOp(st, card); op != nil {
			return w.Database.DirectRestoreTechOpBlock(ctx, st.Request.ID, op.ID, card.Version, card.Revision)
		}
	}

	// Stage 1: submitted candidate awaiting intermediate candidate_check / acceptance.
	if card.ReviewStatus == domain.CardReviewStatusPendingReview || card.ReviewStatus == domain.CardReviewStatusReverifyRequired {
		return w.stepDirectCandidateAcceptance(ctx, snap, projectID, proj, st, card, workspaces)
	}

	// Stage 2: accepted candidate -> mandatory acceptance checks -> mandatory revmux -> close.
	if card.ReviewStatus == domain.CardReviewStatusAccepted {
		return w.stepDirectAcceptedGates(ctx, projectID, proj, st, card, workspaces)
	}
	return false, nil
}

func unresolvedDirectTechOp(st store.DirectRequestState, card domain.RequestCard) *domain.RequestTechOp {
	if op := st.UnresolvedTechOp; op != nil && op.CardVersion == card.Version && op.Revision == card.Revision {
		switch op.Status {
		case domain.TechOpStatusPassed, domain.TechOpStatusSuperseded,
			domain.TechOpStatusQueued, domain.TechOpStatusRunning:
		default:
			return op
		}
	}
	var found *domain.RequestTechOp
	for _, op := range []*domain.RequestTechOp{st.LatestCheckOp, st.LatestReviewOp} {
		if op == nil || op.CardVersion != card.Version || op.Revision != card.Revision {
			continue
		}
		switch op.Status {
		case domain.TechOpStatusPassed, domain.TechOpStatusSuperseded,
			domain.TechOpStatusQueued, domain.TechOpStatusRunning:
			continue
		}
		if found == nil || op.UpdatedAt > found.UpdatedAt || (op.UpdatedAt == found.UpdatedAt && op.CreatedAt > found.CreatedAt) {
			found = op
		}
	}
	return found
}

func currentCandidateCheckProfile(snap *ACPRuntimeSnapshot, projectID string, proj acp.Project) (name, digest string, ok bool) {
	if proj.DeliveryChecks == nil || snap == nil {
		return "", "", false
	}
	projChecks, exists := snap.DeliveryChecks[projectID]
	if !exists {
		return "", "", false
	}
	checkName := proj.DeliveryChecks.Default
	if checkName == "" {
		checkName = projChecks.Default
	}
	spec, exists := projChecks.Checks[checkName]
	if !exists {
		return "", "", false
	}
	timeout := projChecks.Timeout
	if timeout <= 0 {
		timeout = defaultDeliveryCheckTimeout
	}
	return checkName, acceptanceCheckConfigDigest(spec, timeout), true
}

func (w *ACPWorkers) stepDirectCandidateAcceptance(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	card domain.RequestCard,
	workspaces *RequestWorkspaces,
) (bool, error) {
	if card.Revision == "" {
		return false, nil
	}
	if proj.DeliveryChecks != nil {
		defaultPassed := false
		if curName, curDigest, ok := currentCandidateCheckProfile(snap, projectID, proj); ok {
			defaultPassed = st.PassedCheckDigests[curName] == curDigest
		} else if op := st.LatestCheckOp; op != nil && op.CardVersion == card.Version && op.Revision == card.Revision && op.Status == domain.TechOpStatusPassed {
			defaultPassed = true
		}
		if !defaultPassed {
			_, queued, err := w.Database.DirectEnqueueCandidateCheck(ctx, st.Request.ID, card.ID, card.Version, card.Revision)
			return queued, err
		}
	}
	verifiedCards := []domain.VerifiedCard{{
		CardID:   card.ID,
		Version:  card.Version,
		Revision: card.Revision,
	}}
	var accepted bool
	reviewPolicy := workspaces.reviewPolicy(projectID)
	lockErr := workspaces.WithVerifiedDeliveryTarget(ctx, *st.Workspace, card.Revision, verifiedCards, func(verified worktree.VerifiedWorkspace) error {
		var aErr error
		accepted, aErr = w.Database.DirectAcceptCardWithPolicy(ctx, st.Request.ID, card.ID, card.Version, card.Revision, &verified.Binding, reviewPolicy)
		return aErr
	})
	if lockErr != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if err := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
			"direct-mode candidate revision validation failed: "+SafeWorkspaceReason(lockErr)); err != nil {
			return false, err
		}
		return true, nil
	}
	return accepted, nil
}

func (w *ACPWorkers) stepDirectAcceptedGates(
	ctx context.Context,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	card domain.RequestCard,
	workspaces *RequestWorkspaces,
) (bool, error) {
	if card.Revision == "" {
		return false, nil
	}
	verifiedCards := []domain.VerifiedCard{{
		CardID:   card.ID,
		Version:  card.Version,
		Revision: card.Revision,
	}}

	// Gate 1: Mandatory pre-close external revmux review (plan §2B:145-149).
	if st.Request.ReviewRequired {
		revDone, revProgressed, revErr := w.stepDirectReviewGate(ctx, projectID, proj, st, card, verifiedCards, workspaces)
		if revErr != nil || revProgressed || !revDone {
			return revProgressed, revErr
		}
	}

	// Gate 2: Mandatory pre-close acceptance checks on the exact same final SHA.
	checksDone, accStatus, progressed, err := w.stepDirectAcceptanceGate(ctx, projectID, st, card, verifiedCards, workspaces)
	if err != nil || progressed || !checksDone {
		return progressed, err
	}

	// Gate 3: Single atomic close enforcing all pre-close gates in requestTx.
	checksPolicy := workspaces.acceptanceCheckPolicyForProject(projectID)
	verification := formatDirectCloseVerification(st, card, accStatus)
	var closed bool
	lockErr := workspaces.WithVerifiedDeliveryTarget(ctx, *st.Workspace, card.Revision, verifiedCards, func(verified worktree.VerifiedWorkspace) error {
		var cErr error
		closed, cErr = w.Database.DirectCloseRequest(ctx, st.Request.ID, card.Revision, verifiedCards, "", verification, checksPolicy, &verified.Binding)
		return cErr
	})
	if lockErr != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if err := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
			"direct-mode close verification failed: "+SafeWorkspaceReason(lockErr)); err != nil {
			return false, err
		}
		return true, nil
	}
	return closed, nil
}

func formatDirectCloseVerification(st store.DirectRequestState, card domain.RequestCard, accStatus domain.RequestAcceptanceStatus) string {
	var verified []string
	if st.LatestCheckOp != nil && st.LatestCheckOp.Status == domain.TechOpStatusPassed &&
		st.LatestCheckOp.Revision == card.Revision && st.LatestCheckOp.CardVersion <= card.Version {
		verified = append(verified, "candidate_check passed")
	}
	if st.Request.ReviewRequired {
		verified = append(verified, "revmux review passed")
	}
	switch accStatus {
	case domain.AcceptanceStatusChecksPassed:
		verified = append(verified, "acceptance_checks passed")
	case domain.AcceptanceStatusChecksWaived:
		verified = append(verified, "acceptance_checks waived by owner")
	}
	if len(verified) == 0 {
		return "direct mode: no automated delivery_checks or revmux configured; candidate revision verified against isolated worktree tip"
	}
	return "direct mode verified: " + strings.Join(verified, ", ")
}

func (w *ACPWorkers) stepDirectAcceptanceGate(
	ctx context.Context,
	projectID string,
	st store.DirectRequestState,
	card domain.RequestCard,
	verifiedCards []domain.VerifiedCard,
	workspaces *RequestWorkspaces,
) (gateSatisfied bool, status domain.RequestAcceptanceStatus, progressed bool, err error) {
	rawSnap, err := workspaces.ReadRequest(ctx, store.RequestTarget{
		Action:    "checks",
		Actor:     domain.RequestOwner,
		RequestID: st.Request.ID,
	}, store.RequestQuery{Revision: card.Revision})
	if err != nil {
		return false, "", false, err
	}
	snap, ok := rawSnap.(domain.RequestAcceptanceSnapshot)
	if !ok {
		return false, "", false, nil
	}
	switch snap.Status {
	case domain.AcceptanceStatusNotRequired, domain.AcceptanceStatusChecksPassed, domain.AcceptanceStatusChecksWaived:
		return true, snap.Status, false, nil
	case domain.AcceptanceStatusChecksRunning:
		return false, snap.Status, false, nil
	case domain.AcceptanceStatusAwaitingChecks:
		policy := workspaces.acceptanceCheckPolicyForProject(projectID)
		if policy == nil || policy.Unavailable {
			recorded, bErr := w.Database.DirectRecordPreRunAcceptanceUnavailable(ctx, st.Request.ID, card.ID, card.Version, card.Revision, "",
				"trusted verifier profile is unavailable for direct-mode acceptance checks")
			return false, snap.Status, recorded, bErr
		}
		if missing := missingRequiredAcceptanceProfile(snap.Checks, policy); missing != "" {
			recorded, bErr := w.Database.DirectRecordPreRunAcceptanceUnavailable(ctx, st.Request.ID, card.ID, card.Version, card.Revision, missing,
				fmt.Sprintf("required acceptance check profile %q is not configured for this project", missing))
			return false, snap.Status, recorded, bErr
		}
		var started bool
		lockErr := workspaces.WithVerifiedDeliveryTarget(ctx, *st.Workspace, card.Revision, verifiedCards, func(verified worktree.VerifiedWorkspace) error {
			_, okRun, sErr := w.Database.DirectStartAcceptanceChecks(ctx, st.Request.ID, card.Revision, policy, &verified.Binding)
			started = okRun
			return sErr
		})
		if lockErr != nil && ctx.Err() == nil {
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
				"direct-mode acceptance check revision validation failed: "+SafeWorkspaceReason(lockErr))
			return false, snap.Status, bErr == nil, bErr
		}
		return false, snap.Status, started, lockErr
	case domain.AcceptanceStatusChecksFailed:
		if st.FailedAcceptanceAttempts >= store.DefaultTechOpMaxAutoReworks || st.ReworkCount >= store.DefaultTechOpMaxAutoReworks {
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceAcceptanceCheck,
				fmt.Sprintf("direct-mode acceptance checks failed and automatic rework limit (%d) reached", store.DefaultTechOpMaxAutoReworks))
			return false, snap.Status, bErr == nil, bErr
		}
		feedback := formatAcceptanceFailureForRework(snap.Checks)
		guard := store.DirectGateReworkGuard{
			ExpectedAcceptanceRunIDs: collectFailedAcceptanceOutcomeRunIDs(snap.Checks),
			MaxAutoReworks:           store.DefaultTechOpMaxAutoReworks,
		}
		didRework, rErr := w.Database.DirectReworkCardForGateGuarded(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceAcceptanceCheck, guard, feedback)
		return false, snap.Status, didRework, rErr
	default: // AcceptanceStatusChecksUnavailable
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceAcceptanceCheck,
			"direct-mode acceptance checks are unavailable; inspect verifier configuration before retrying")
		return false, snap.Status, bErr == nil, bErr
	}
}

func (w *ACPWorkers) stepDirectReviewGate(
	ctx context.Context,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	card domain.RequestCard,
	verifiedCards []domain.VerifiedCard,
	workspaces *RequestWorkspaces,
) (gateSatisfied, progressed bool, err error) {
	maxRounds := min(projectReviewMaxRounds(proj)+st.GrantedReviewRounds, domain.MaxEffectiveReviewMaxRounds)
	rv := st.LatestReview
	matchesCurrent := rv != nil && rv.HeadRevision == card.Revision && verifiedCardsEqual(rv.Cards, verifiedCards)
	if st.ReviewPause != nil && (!matchesCurrent || rv.State != domain.RequestReviewPassed) {
		return false, false, nil
	}
	if matchesCurrent {
		switch rv.State {
		case domain.RequestReviewPassed:
			return true, false, nil
		case domain.RequestReviewPending, domain.RequestReviewRunning:
			return false, false, nil
		case domain.RequestReviewFailed:
			if st.UsedReviewRounds < maxRounds {
				guard := store.DirectGateReworkGuard{
					ExpectedReviewID: rv.ID,
					MaxReviewRounds:  maxRounds,
				}
				didRework, rErr := w.Database.DirectReworkCardForGateGuarded(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceReview, guard, store.FormatReviewFindingsForRework(*rv))
				return false, didRework, rErr
			}
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceReview,
				fmt.Sprintf("direct-mode final review failed and shared review round limit (%d) reached", maxRounds))
			return false, bErr == nil, bErr
		default: // degraded, error, interrupted, superseded -> fail closed, never auto-retry in a loop
			reason := strings.TrimSpace(rv.StopReason)
			if reason == "" {
				reason = string(rv.State)
			}
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceReview,
				fmt.Sprintf("direct-mode final review stopped (%s): %s. Retry explicitly as owner with retry_of=%s after inspecting.", rv.State, reason, rv.ID))
			return false, bErr == nil, bErr
		}
	}

	if st.FailedReviewRevisions[card.Revision] {
		return w.handleDirectUnchangedPriorReviewRevision(ctx, st, card, maxRounds,
			"already failed final review; please commit a new fix revision before resubmitting")
	}
	if hasTerminalPriorReviewForRevision(rv, card.Revision) {
		return w.handleDirectUnchangedPriorReviewRevision(ctx, st, card, maxRounds,
			fmt.Sprintf("already had a terminal %s review on an older card version; please commit a new revision before resubmitting", rv.State))
	}

	policy := workspaces.reviewPolicyForProject(projectID)
	if policy == nil || policy.Unavailable {
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
			"trusted revmux profile is unavailable for direct-mode mandatory review")
		return false, bErr == nil, bErr
	}
	effectivePolicyMax := min(policy.MaxRounds+st.GrantedReviewRounds, domain.MaxEffectiveReviewMaxRounds)
	if st.UsedReviewRounds >= effectivePolicyMax {
		bErr := w.Database.DirectBlockReviewLimit(ctx, st.Request.ID, card.ID, card.Version, card.Revision, effectivePolicyMax,
			fmt.Sprintf("direct-mode shared review round limit (%d) reached before final review", effectivePolicyMax))
		return false, bErr == nil, bErr
	}
	var started bool
	lockErr := workspaces.WithVerifiedDeliveryTarget(ctx, *st.Workspace, card.Revision, verifiedCards, func(verified worktree.VerifiedWorkspace) error {
		_, okRev, sErr := w.Database.DirectStartFinalReview(ctx, st.Request.ID, card.Revision, verifiedCards, *policy, &verified.Binding)
		started = okRev
		return sErr
	})
	if lockErr != nil && ctx.Err() == nil {
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
			"direct-mode review revision validation failed: "+SafeWorkspaceReason(lockErr))
		return false, bErr == nil, bErr
	}
	return false, started, lockErr
}

func hasTerminalPriorReviewForRevision(rv *domain.RequestReview, revision string) bool {
	return rv != nil && rv.HeadRevision == revision &&
		rv.State != domain.RequestReviewPassed &&
		rv.State != domain.RequestReviewPending &&
		rv.State != domain.RequestReviewRunning
}

func (w *ACPWorkers) handleDirectUnchangedPriorReviewRevision(
	ctx context.Context,
	st store.DirectRequestState,
	card domain.RequestCard,
	maxRounds int,
	detail string,
) (gateSatisfied, progressed bool, err error) {
	shortRev := card.Revision
	if len(shortRev) > 12 {
		shortRev = shortRev[:12]
	}
	// Allow at most one automatic warning rework since the latest review
	// (bounded by both per-review rework count and global rework cap).
	if st.UsedReviewRounds < maxRounds && st.ReworksSinceLatestReview <= 1 && st.ReworkCount < store.DefaultTechOpMaxAutoReworks {
		didRework, rErr := w.Database.DirectReworkCard(ctx, st.Request.ID, card.ID, card.Version,
			fmt.Sprintf("Resubmitted unchanged revision %s which %s.", shortRev, detail))
		return false, didRework, rErr
	}
	if st.UsedReviewRounds >= maxRounds {
		bErr := w.Database.DirectBlockReviewLimit(ctx, st.Request.ID, card.ID, card.Version, card.Revision, maxRounds,
			fmt.Sprintf("direct-mode resubmitted unchanged revision %s (%s) with shared review round limit (%d) reached; owner rework required", shortRev, detail, maxRounds))
		return false, bErr == nil, bErr
	}
	bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, card.Version, card.Revision, domain.RequestBlockSourceACP,
		fmt.Sprintf("direct-mode resubmitted unchanged revision %s (%s); owner intervention required", shortRev, detail))
	return false, bErr == nil, bErr
}

func missingRequiredAcceptanceProfile(outcomes []domain.AcceptanceCheckOutcome, policy *store.AcceptanceCheckPolicy) string {
	if policy == nil {
		return ""
	}
	// Match store validateRunChecksPolicy: check all unwaived required criteria
	// on the target revision so waiving a missing-profile check allows remaining
	// configured checks to run cleanly.
	for _, o := range outcomes {
		if o.Status == "waived" || o.Profile == "" {
			continue
		}
		if !policy.Profiles[o.Profile] {
			return o.Profile
		}
	}
	return ""
}

func verifiedCardsEqual(a, b []domain.VerifiedCard) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].CardID != b[i].CardID || a[i].Version != b[i].Version || a[i].Revision != b[i].Revision {
			return false
		}
	}
	return true
}

func collectFailedAcceptanceOutcomeRunIDs(outcomes []domain.AcceptanceCheckOutcome) []string {
	var ids []string
	for _, o := range outcomes {
		if o.Status == "passed" || o.Status == "waived" || o.RunID == "" {
			continue
		}
		ids = append(ids, o.RunID)
	}
	return ids
}

func formatAcceptanceFailureForRework(outcomes []domain.AcceptanceCheckOutcome) string {
	var b strings.Builder
	b.WriteString("Pre-close acceptance checks failed; please fix and resubmit:")
	for _, o := range outcomes {
		if o.Status == "passed" || o.Status == "waived" {
			continue
		}
		fmt.Fprintf(&b, "\n- [%s] %s (%s): %s", o.Status, o.CheckID, o.Profile, strings.TrimSpace(o.Summary))
	}
	return truncateUTF8AppBytes(b.String(), 4000)
}

func truncateUTF8AppBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}
