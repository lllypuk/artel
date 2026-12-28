package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// stepDirectProjectRequests advances deterministic Go orchestration for
// execution_mode='direct' requests belonging to projectID without ever running
// an LLM coordinator turn. It respects admission checks, concurrency bounds,
// candidate_check verification, trusted card acceptance, mandatory pre-close
// acceptance checks and revmux review, rework loops preserving round budgets,
// and single atomic close.
func (w *ACPWorkers) stepDirectProjectRequests(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	workspaces *RequestWorkspaces,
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
		didStep, startedTodo, stepErr := w.stepSingleDirectRequest(ctx, snap, projectID, proj, st, runnableDirect, maxConc, workspaces)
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
		if st.Request.State == "in_progress" && !st.HasOpenDecision && !st.HasBlocked && !st.Request.PlanApprovalPending() {
			n++
		}
	}
	return n
}

func directRequestBusyOrPaused(st store.DirectRequestState) bool {
	return st.HasOpenDecision || st.HasBlocked || st.HasActiveExecutor ||
		st.HasOpenCandidate || st.HasActiveTechOp || st.HasActiveReview ||
		st.HasActiveAcceptance || st.Request.PlanApprovalPending()
}

func (w *ACPWorkers) stepSingleDirectRequest(
	ctx context.Context,
	snap *ACPRuntimeSnapshot,
	projectID string,
	proj acp.Project,
	st store.DirectRequestState,
	runnableDirect, maxConc int,
	workspaces *RequestWorkspaces,
) (progressed, startedTodo bool, err error) {
	if directRequestBusyOrPaused(st) {
		return false, false, nil
	}
	if st.Request.State == "todo" {
		if runnableDirect >= maxConc {
			return false, false, nil
		}
		didStart, stepErr := w.stepDirectTodoRequest(ctx, snap, projectID, st, workspaces)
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
) (bool, error) {
	projRoot := ""
	if snap != nil {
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
		// Workspace preparation failures are surfaced cleanly without crashing the pool.
		return false, nil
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
		op := st.LatestCheckOp
		matchesTarget := op != nil && op.CardVersion == card.Version && op.Revision == card.Revision
		if matchesTarget && op.Status == domain.TechOpStatusPassed {
			if curName, curDigest, ok := currentCandidateCheckProfile(snap, projectID, proj); ok {
				if op.ProfileName != curName || op.ProfileVersion != curDigest {
					// Verifier profile changed after the earlier passed run; re-check before accepting.
					matchesTarget = false
				}
			}
		}
		if !matchesTarget {
			_, queued, err := w.Database.DirectEnqueueCandidateCheck(ctx, st.Request.ID, card.ID, card.Version, card.Revision)
			return queued, err
		}
		if op.Status != domain.TechOpStatusPassed {
			// Failed ops within budget already auto-reworked the card; exhausted/unavailable/interrupted ops already blocked it.
			return false, nil
		}
	}
	verified, vErr := workspaces.currentManager().ValidateCloseRevisions(ctx, *st.Workspace, card.Revision, []string{card.Revision})
	if vErr != nil {
		if err := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceACP,
			"direct-mode candidate revision validation failed: "+SafeWorkspaceReason(vErr)); err != nil {
			return false, err
		}
		return true, nil
	}
	var accepted bool
	lockErr := verified.WithLockedTip(ctx, func() error {
		var aErr error
		accepted, aErr = w.Database.DirectAcceptCard(ctx, st.Request.ID, card.ID, card.Version, card.Revision, &verified.Binding)
		return aErr
	})
	if lockErr != nil {
		return false, lockErr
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
	verified, vErr := workspaces.currentManager().ValidateCloseRevisions(ctx, *st.Workspace, card.Revision, []string{card.Revision})
	if vErr != nil {
		if err := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceACP,
			"direct-mode candidate revision validation failed: "+SafeWorkspaceReason(vErr)); err != nil {
			return false, err
		}
		return true, nil
	}
	verifiedCards := []domain.VerifiedCard{{
		CardID:   card.ID,
		Version:  card.Version,
		Revision: card.Revision,
	}}

	// Gate 1: Mandatory pre-close external revmux review (plan §2B:145-149).
	if st.Request.ReviewRequired {
		revDone, revProgressed, revErr := w.stepDirectReviewGate(ctx, projectID, proj, st, card, verifiedCards, verified, &verified.Binding, workspaces)
		if revErr != nil || revProgressed || !revDone {
			return revProgressed, revErr
		}
	}

	// Gate 2: Mandatory pre-close acceptance checks on the exact same final SHA.
	checksDone, accStatus, progressed, err := w.stepDirectAcceptanceGate(ctx, projectID, st, card, verified, &verified.Binding, workspaces)
	if err != nil || progressed || !checksDone {
		return progressed, err
	}

	// Gate 3: Single atomic close enforcing all pre-close gates in requestTx.
	checksPolicy := workspaces.acceptanceCheckPolicyForProject(projectID)
	verification := formatDirectCloseVerification(st, card, accStatus)
	var closed bool
	lockErr := verified.WithLockedTip(ctx, func() error {
		var cErr error
		closed, cErr = w.Database.DirectCloseRequest(ctx, st.Request.ID, card.Revision, verifiedCards, verification, "", checksPolicy, &verified.Binding)
		return cErr
	})
	if lockErr != nil {
		return false, lockErr
	}
	return closed, nil
}

func formatDirectCloseVerification(st store.DirectRequestState, card domain.RequestCard, accStatus domain.RequestAcceptanceStatus) string {
	var verified []string
	if st.LatestCheckOp != nil && st.LatestCheckOp.Status == domain.TechOpStatusPassed &&
		st.LatestCheckOp.CardVersion == card.Version && st.LatestCheckOp.Revision == card.Revision {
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
		return "direct mode: no automated delivery_checks or revmux configured; clean candidate revision verified in isolated worktree"
	}
	return "direct mode verified: " + strings.Join(verified, ", ")
}

func (w *ACPWorkers) stepDirectAcceptanceGate(
	ctx context.Context,
	projectID string,
	st store.DirectRequestState,
	card domain.RequestCard,
	verified interface {
		WithLockedTip(context.Context, func() error) error
	},
	expectedWS *store.RequestWorkspace,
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
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceAcceptanceCheck,
				"trusted verifier profile is unavailable for direct-mode acceptance checks")
			return false, snap.Status, bErr == nil, bErr
		}
		var started bool
		lockErr := verified.WithLockedTip(ctx, func() error {
			_, okRun, sErr := w.Database.DirectStartAcceptanceChecks(ctx, st.Request.ID, card.Revision, policy, expectedWS)
			started = okRun
			return sErr
		})
		return false, snap.Status, started, lockErr
	case domain.AcceptanceStatusChecksFailed:
		if st.FailedAcceptanceAttempts >= store.DefaultTechOpMaxAutoReworks {
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceAcceptanceCheck,
				fmt.Sprintf("direct-mode acceptance checks failed and automatic rework limit (%d) reached", store.DefaultTechOpMaxAutoReworks))
			return false, snap.Status, bErr == nil, bErr
		}
		feedback := formatAcceptanceFailureForRework(snap.Checks)
		didRework, rErr := w.Database.DirectReworkCard(ctx, st.Request.ID, card.ID, card.Version, feedback)
		return false, snap.Status, didRework, rErr
	default: // AcceptanceStatusChecksUnavailable
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceAcceptanceCheck,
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
	verified interface {
		WithLockedTip(context.Context, func() error) error
	},
	expectedWS *store.RequestWorkspace,
	workspaces *RequestWorkspaces,
) (gateSatisfied, progressed bool, err error) {
	maxRounds := projectReviewMaxRounds(proj)
	rv := st.LatestReview
	matchesCurrent := rv != nil && rv.HeadRevision == card.Revision && verifiedCardsEqual(rv.Cards, verifiedCards)
	if matchesCurrent {
		switch rv.State {
		case domain.RequestReviewPassed:
			return true, false, nil
		case domain.RequestReviewPending, domain.RequestReviewRunning:
			return false, false, nil
		case domain.RequestReviewFailed:
			if st.UsedReviewRounds < maxRounds {
				didRework, rErr := w.Database.DirectReworkCard(ctx, st.Request.ID, card.ID, card.Version, store.FormatReviewFindingsForRework(*rv))
				return false, didRework, rErr
			}
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceReview,
				fmt.Sprintf("direct-mode final review failed and shared review round limit (%d) reached", maxRounds))
			return false, bErr == nil, bErr
		default: // degraded, error, interrupted, superseded -> fail closed, never auto-retry in a loop
			reason := strings.TrimSpace(rv.StopReason)
			if reason == "" {
				reason = string(rv.State)
			}
			bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceReview,
				fmt.Sprintf("direct-mode final review stopped (%s): %s", rv.State, reason))
			return false, bErr == nil, bErr
		}
	}

	policy := workspaces.reviewPolicyForProject(projectID)
	if policy == nil || policy.Unavailable {
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceReview,
			"trusted revmux profile is unavailable for direct-mode mandatory review")
		return false, bErr == nil, bErr
	}
	if st.UsedReviewRounds >= policy.MaxRounds {
		bErr := w.Database.DirectBlockRequest(ctx, st.Request.ID, card.ID, domain.RequestBlockSourceReview,
			fmt.Sprintf("direct-mode shared review round limit (%d) reached before final review", policy.MaxRounds))
		return false, bErr == nil, bErr
	}
	var started bool
	lockErr := verified.WithLockedTip(ctx, func() error {
		_, okRev, sErr := w.Database.DirectStartFinalReview(ctx, st.Request.ID, card.Revision, verifiedCards, *policy, expectedWS)
		started = okRev
		return sErr
	})
	return false, started, lockErr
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
