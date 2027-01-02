package blockreactions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// AnalyzeResult captures the outcome returned by an Analyzer for one active
// analyzing attempt.
type AnalyzeResult struct {
	Outcome        string
	Recommendation *domain.BlockRecommendation
	FailureReason  string
	UnknownReason  string
}

// Analyzer inspects strictly sanitized, typed block context and returns a
// strictly advisory recommendation or explicit failure/unknown outcome.
//
// Analyze is invoked synchronously by Agent with a context carrying both
// AnalyzeTimeout and agent shutdown cancellation; implementations MUST observe
// ctx.Done() promptly so timeouts and graceful shutdown (SIGINT/SIGTERM) cannot
// block or outlive the attempt.
type Analyzer interface {
	Analyze(ctx context.Context, reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult
}

// DeterministicAnalyzer evaluates the sanitized typed BlockReactionContext
// using explicit, deterministic rules without invoking nested models, shell
// commands, or mutating any request state.
type DeterministicAnalyzer struct{}

// Analyze inspects blockCtx and produces a strictly advisory recommendation
// tailored to the exact review or ACP block cause.
func (DeterministicAnalyzer) Analyze(ctx context.Context, reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
	if err := ctx.Err(); err != nil {
		if err == context.DeadlineExceeded {
			return AnalyzeResult{
				Outcome:       domain.BlockReactionAttemptUnknown,
				UnknownReason: domain.BlockReactionUnknownTimeout,
			}
		}
		return AnalyzeResult{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: domain.BlockReactionUnknownInterrupted,
		}
	}
	var rec domain.BlockRecommendation
	switch blockCtx.BlockSource {
	case domain.RequestBlockSourceReview:
		rec = analyzeReviewBlock(reaction, blockCtx)
	case domain.RequestBlockSourceACP:
		rec = analyzeACPBlock(reaction, blockCtx)
	case domain.RequestBlockSourceAcceptanceCheck:
		rec = analyzeAcceptanceCheckBlock(reaction, blockCtx)
	default:
		rec = analyzeFallbackBlock(reaction, blockCtx)
	}
	if err := domain.NormalizeAndValidateBlockRecommendation(&rec); err != nil {
		return AnalyzeResult{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: domain.BlockReactionUnknownAmbiguousOutcome,
		}
	}
	return AnalyzeResult{
		Outcome:        domain.BlockReactionAttemptRecommended,
		Recommendation: &rec,
	}
}

func shortRevision(rev string) string {
	rev = strings.TrimSpace(rev)
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

func formatSeverityCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "none"
	}
	order := []string{"critical", "major", "minor", "nit", "info", "other"}
	parts := make([]string, 0, len(order))
	for _, sev := range order {
		if n := counts[sev]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", sev, n))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func buildEvidenceRefs(reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) []string {
	refs := make([]string, 0, 8)
	add := func(prefix, val string) {
		val = strings.TrimSpace(val)
		if val == "" || len(refs) >= domain.MaxBlockEvidenceRefs {
			return
		}
		ref := prefix + ":" + val
		if len(ref) <= domain.MaxBlockEvidenceRefBytes {
			refs = append(refs, ref)
		}
	}
	add("request", blockCtx.RequestID)
	add("reaction", reaction.ID)
	add("source", blockCtx.BlockSource)
	add("cause", blockCtx.CauseCode)
	add("event", blockCtx.EventID)
	if blockCtx.Review != nil {
		add("review", blockCtx.Review.ReviewID)
		if blockCtx.Review.Round > 0 {
			add("round", fmt.Sprintf("%d", blockCtx.Review.Round))
		}
		add("head", shortRevision(blockCtx.Review.HeadRevision))
	}
	if blockCtx.ACP != nil {
		add("participant", blockCtx.ACP.Participant)
		add("card", blockCtx.ACP.CardID)
	}
	if blockCtx.AcceptanceCheck != nil {
		add("check_run", blockCtx.AcceptanceCheck.CheckRunID)
		add("check", blockCtx.AcceptanceCheck.CheckID)
		add("revision", shortRevision(blockCtx.AcceptanceCheck.Revision))
	}
	return refs
}

func analyzeAcceptanceCheckBlock(reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) domain.BlockRecommendation {
	classification := validClassificationOrDefault(blockCtx.CauseCode, domain.BlockCauseAcceptanceCheckError)
	refs := buildEvidenceRefs(reaction, blockCtx)
	ac := blockCtx.AcceptanceCheck
	summary := fmt.Sprintf("Acceptance-check block recorded for request %s (cause=%s).", blockCtx.RequestID, classification)
	if ac != nil {
		summary = fmt.Sprintf("Required acceptance check %s (%s) ended in %s on %s (profile %s).", ac.CheckID, ac.CheckKind, ac.CheckState, shortRevision(ac.Revision), ac.Profile)
	}
	return domain.BlockRecommendation{
		AdvisoryOnly:      true,
		Classification:    classification,
		CauseSummary:      summary,
		RecommendedAction: domain.BlockActionInspectAcceptanceChecks,
		ActionSummary:     "Inspect required acceptance check outcomes via artelctl requests checks, fix code or verifier runtime configuration and re-run checks, or record an explicit owner waiver if appropriate.",
		Options: []domain.BlockRecommendationOption{
			{Label: "Fix and re-run checks", Summary: "Resolve the underlying code or verifier issue and queue a fresh run-checks attempt on the verified revision."},
			{Label: "Record explicit owner waiver", Summary: "Use artelctl requests waive-check for the exact criteria_version, check_id, and revision when manual verification is warranted."},
		},
		EvidenceRefs: refs,
	}
}

func validClassificationOrDefault(code, fallback string) string {
	if domain.ValidBlockCauseCode(code) {
		return code
	}
	return fallback
}

func analyzeReviewBlock(reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) domain.BlockRecommendation {
	classification := validClassificationOrDefault(blockCtx.CauseCode, domain.BlockCauseReviewError)
	refs := buildEvidenceRefs(reaction, blockCtx)
	rv := blockCtx.Review
	if rv == nil {
		return domain.BlockRecommendation{
			AdvisoryOnly:      true,
			Classification:    classification,
			CauseSummary:      fmt.Sprintf("Review-sourced block recorded for request %s (cause=%s), but typed review metadata is unavailable.", blockCtx.RequestID, classification),
			RecommendedAction: domain.BlockActionInspectReviewError,
			ActionSummary:     "Inspect the request review history via owner CLI before choosing the next action. Do not bypass mandatory revmux verification.",
			Options: []domain.BlockRecommendationOption{
				{Label: "Inspect review history", Summary: fmt.Sprintf("Run artelctl requests reviews --request %s to review all recorded rounds.", blockCtx.RequestID)},
				{Label: "Decide manually", Summary: "Inspect local git state and record an explicit owner follow-up."},
			},
			EvidenceRefs: refs,
		}
	}

	sevText := formatSeverityCounts(rv.FindingSeverityCounts)
	head := shortRevision(rv.HeadRevision)
	if head == "" {
		head = "unknown"
	}
	cardFlag := ""
	if rv.CardID != "" {
		cardFlag = " --card " + rv.CardID
	}

	switch classification {
	case domain.BlockCauseReviewRepeatStopped:
		priorHead := shortRevision(rv.PriorHeadRevision)
		if priorHead == "" {
			priorHead = "unknown"
		}
		strategies := "rework_new_approach"
		if len(rv.StrategyOptions) > 0 {
			strategies = strings.Join(rv.StrategyOptions, ", ")
		}
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"MVP review repeat-stop triggered on card review %s (v%d head=%s) matching prior review %s (v%d head=%s, basis=%s, gating_count=%d, findings=%d [%s], groups=%d, remaining_rounds=%d/%d).",
				rv.ReviewID, rv.ResultVersion, head, rv.PriorReviewID, rv.PriorResultVersion, priorHead, rv.RepeatProofBasis,
				rv.GatingCount, rv.FindingsCount, sevText, rv.CauseGroupsCount, rv.RemainingRounds, rv.EffectiveMaxRounds,
			),
			RecommendedAction: domain.BlockActionInspectReviewFindings,
			ActionSummary: fmt.Sprintf(
				"Inspect the repeat-stop context via owner review-budget and review details (stop_id=%s, remaining_rounds=%d, available_strategies=[%s]), then choose an explicit strategy on review-repeat-clear. This technical analysis is advisory only and does NOT approve scope/product changes, spend review budget, or clear the stop automatically.",
				rv.RepeatStopID, rv.RemainingRounds, strategies,
			),
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect repeat-stop budget & evidence",
					Summary: fmt.Sprintf("Run artelctl requests review-budget --request %s%s and artelctl requests review --request %s%s --review %s to inspect criterion, rule, control, counterexample, and what changed.", blockCtx.RequestID, cardFlag, blockCtx.RequestID, cardFlag, rv.ReviewID),
				},
				{
					Label:   "Clear stop with explicit strategy",
					Summary: fmt.Sprintf("After technical review, owner may run artelctl requests review-repeat-clear --request %s%s with --strategy (%s) and --reason (never bypasses revmux gate or changes product scope).", blockCtx.RequestID, cardFlag, strategies),
				},
				{
					Label:   "Escalate product or scope change to owner",
					Summary: "If resolving the repeat requires changing TaskSpec, manual_fallback contract, or budget, keep the stop active and request explicit owner approval.",
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseReviewRoundLimitFailed:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"Review round limit reached: round %d of %d failed (cycle=%d, gate_passed=%t, gating_count=%d, findings=%d [%s], open_questions=%d, sources=%d/%d degraded=%d, head=%s).",
				rv.Round, rv.TotalRounds, rv.Cycle, rv.GatePassed, rv.GatingCount, rv.FindingsCount, sevText,
				rv.OpenQuestionsCount, rv.SourcesReported, rv.SourcesExpected, rv.SourcesDegradedCount, head,
			),
			RecommendedAction: domain.BlockActionInspectReviewFindings,
			ActionSummary: fmt.Sprintf(
				"Inspect the final revmux review %s (%d gating finding(s) at round %d of %d) and the local request worktree, then choose the next safe owner step (such as fixing the remaining issue locally and starting a fresh follow-up request or handling manually). Artel enforces a hard review round ceiling and will not bypass revmux, auto-restart development, or close without a passing review.",
				rv.ReviewID, rv.GatingCount, rv.Round, rv.TotalRounds,
			),
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect final review findings",
					Summary: fmt.Sprintf("Run artelctl requests review --request %s%s --review %s to read the %d gating finding(s) from round %d.", blockCtx.RequestID, cardFlag, rv.ReviewID, rv.GatingCount, rv.Round),
				},
				{
					Label:   "Inspect branch and fix locally",
					Summary: "Inspect the local request worktree and git diff, fix the remaining blocking finding locally, and verify before deciding on a fresh follow-up.",
				},
				{
					Label:   "Record an explicit owner decision",
					Summary: "Keep this request blocked without bypassing revmux or closing unverified, and decide whether to continue via a new request or manual handling.",
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseReviewRoundLimitDegraded:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"Review round limit reached with a degraded final review: round %d of %d ended degraded (sources=%d/%d, degraded_sources=%d, gating_count=%d, findings=%d [%s], head=%s).",
				rv.Round, rv.TotalRounds, rv.SourcesReported, rv.SourcesExpected, rv.SourcesDegradedCount,
				rv.GatingCount, rv.FindingsCount, sevText, head,
			),
			RecommendedAction: domain.BlockActionManualOwnerDecision,
			ActionSummary: fmt.Sprintf(
				"Inspect the degraded final review %s (round %d of %d) and verify local review tooling health and worktree state, then decide the next safe owner step (such as resolving the tooling issue and opening a fresh follow-up request). Artel will not bypass revmux or close on an incomplete review.",
				rv.ReviewID, rv.Round, rv.TotalRounds,
			),
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect degraded final review",
					Summary: fmt.Sprintf("Run artelctl requests review --request %s%s --review %s to inspect degraded sources and any recorded findings.", blockCtx.RequestID, cardFlag, rv.ReviewID),
				},
				{
					Label:   "Check review tooling health",
					Summary: fmt.Sprintf("Run artelctl projects readiness --project %s and verify local review adapters before planning any follow-up.", blockCtx.ProjectID),
				},
				{
					Label:   "Record an explicit owner decision",
					Summary: "Inspect the request worktree locally and decide whether to continue via a fresh follow-up request or manual handling without closing on an incomplete review.",
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseReviewDegraded:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"Review round %d of %d ended degraded (sources=%d/%d, degraded_sources=%d, gate_passed=%t, gating_count=%d, findings=%d [%s], head=%s).",
				rv.Round, rv.TotalRounds, rv.SourcesReported, rv.SourcesExpected, rv.SourcesDegradedCount,
				rv.GatePassed, rv.GatingCount, rv.FindingsCount, sevText, head,
			),
			RecommendedAction: domain.BlockActionRetryDegradedReview,
			ActionSummary:     "Inspect the degraded review report and confirm review tool availability before authorizing an explicit --retry-of review round. Closure remains blocked until a complete review passes.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect degraded review",
					Summary: fmt.Sprintf("Run artelctl requests review --request %s%s --review %s to inspect missing or degraded review sources.", blockCtx.RequestID, cardFlag, rv.ReviewID),
				},
				{
					Label:   "Allow explicit degraded retry",
					Summary: "After checking review environment health, let the coordinator request an explicit retry with --retry-of.",
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseReviewInterrupted:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"Review round %d of %d was interrupted with an uncertain outcome (state=%s, head=%s).",
				rv.Round, rv.TotalRounds, rv.State, head,
			),
			RecommendedAction: domain.BlockActionInspectReviewError,
			ActionSummary:     "Inspect the interrupted review record and verify no stale review process remains active before deciding whether to request a fresh review round.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect interrupted review",
					Summary: fmt.Sprintf("Run artelctl requests review --request %s%s --review %s to verify recorded status and head revision.", blockCtx.RequestID, cardFlag, rv.ReviewID),
				},
				{
					Label:   "Confirm clean state then decide",
					Summary: "Confirm daemon and worktree state are clean before explicitly messaging the coordinator.",
				},
			},
			EvidenceRefs: refs,
		}

	default:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"Review round %d of %d failed with a review tool or contract error (state=%s, gate_passed=%t, gating_count=%d, findings=%d [%s], head=%s).",
				rv.Round, rv.TotalRounds, rv.State, rv.GatePassed, rv.GatingCount, rv.FindingsCount, sevText, head,
			),
			RecommendedAction: domain.BlockActionInspectReviewError,
			ActionSummary:     "Inspect the review record and local revmux configuration before deciding whether to trigger another review round.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect review error",
					Summary: fmt.Sprintf("Run artelctl requests review --request %s%s --review %s and artelctl projects readiness --project %s.", blockCtx.RequestID, cardFlag, rv.ReviewID, blockCtx.ProjectID),
				},
				{
					Label:   "Decide manually after inspection",
					Summary: "Fix the underlying review tool issue locally before explicitly messaging the coordinator.",
				},
			},
			EvidenceRefs: refs,
		}
	}
}

func analyzeACPBlock(reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) domain.BlockRecommendation {
	classification := validClassificationOrDefault(blockCtx.CauseCode, domain.BlockCauseACPBlockedUnknown)
	refs := buildEvidenceRefs(reaction, blockCtx)
	acp := blockCtx.ACP
	if acp == nil {
		return domain.BlockRecommendation{
			AdvisoryOnly:      true,
			Classification:    classification,
			CauseSummary:      fmt.Sprintf("ACP-sourced block recorded for request %s (participant=%s, cause=%s), but typed ACP turn metadata is unavailable.", blockCtx.RequestID, blockCtx.Participant, classification),
			RecommendedAction: domain.BlockActionInspectACPBlock,
			ActionSummary:     "Inspect request status, channel, and workspace state via owner CLI before sending an explicit wake message.",
			Options: []domain.BlockRecommendationOption{
				{Label: "Inspect request state", Summary: fmt.Sprintf("Run artelctl requests show --request %s and artelctl requests channel --request %s.", blockCtx.RequestID, blockCtx.RequestID)},
				{Label: "Check workspace and git", Summary: "Inspect the request worktree and git status before resuming."},
			},
			EvidenceRefs: refs,
		}
	}

	target := fmt.Sprintf("%s (%s)", acp.Role, acp.Participant)
	cardDetail := ""
	if acp.CardID != "" {
		cardDetail = fmt.Sprintf(", card_state=%s", acp.CardState)
	}

	switch classification {
	case domain.BlockCauseACPSetupFailed:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"ACP setup failed for %s before prompt execution (assignment_phase=%s, turn_phase=%s, outcome=%s, failure_kind=%s%s).",
				target, acp.AssignmentPhase, acp.TurnPhase, acp.TurnOutcome, acp.FailureKind, cardDetail,
			),
			RecommendedAction: domain.BlockActionInspectACPBlock,
			ActionSummary:     "Check project readiness and ACP adapter configuration before explicitly waking the blocked participant. Do not restart development blindly.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Check project readiness",
					Summary: fmt.Sprintf("Run artelctl projects readiness --project %s to verify local Git, ACP adapter, and profile preconditions.", blockCtx.ProjectID),
				},
				{
					Label:   "Inspect request channel",
					Summary: fmt.Sprintf("Run artelctl requests channel --request %s to review the daemon's recorded block notice.", blockCtx.RequestID),
				},
				{
					Label:   "Wake explicitly after fixing setup",
					Summary: fmt.Sprintf("Once setup is confirmed healthy, send an explicit owner message to %s via artelctl requests message.", acp.Participant),
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseACPTurnStalled:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"ACP turn stalled for %s without completing a handoff (assignment_phase=%s, outcome=%s, failure_kind=%s, stop_reason=%s, handed_off=%d%s).",
				target, acp.AssignmentPhase, acp.TurnOutcome, acp.FailureKind, acp.StopReason, acp.HandedOff, cardDetail,
			),
			RecommendedAction: domain.BlockActionInspectACPBlock,
			ActionSummary:     "Inspect the request channel, card state, and worktree to determine what the participant completed before messaging it with confirmed state and the next step.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect channel and cards",
					Summary: fmt.Sprintf("Run artelctl requests channel --request %s and artelctl requests cards --request %s.", blockCtx.RequestID, blockCtx.RequestID),
				},
				{
					Label:   "Inspect worktree git state",
					Summary: "Check git status and recent commits in the request worktree so follow-up instructions match actual local state.",
				},
				{
					Label:   "Send explicit owner follow-up",
					Summary: fmt.Sprintf("Message %s explicitly with confirmed state and next instruction.", acp.Participant),
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseACPTurnTimeout:
		promptStarted := acp.PromptStartedAt != nil && strings.TrimSpace(*acp.PromptStartedAt) != "" && acp.TurnPhase != "setup"
		if !promptStarted {
			return domain.BlockRecommendation{
				AdvisoryOnly:   true,
				Classification: classification,
				CauseSummary: fmt.Sprintf(
					"ACP setup timed out for %s before prompt delivery (assignment_phase=%s, turn_phase=%s, outcome=%s, failure_kind=%s%s); no prompt start was recorded.",
					target, acp.AssignmentPhase, acp.TurnPhase, acp.TurnOutcome, acp.FailureKind, cardDetail,
				),
				RecommendedAction: domain.BlockActionInspectACPBlock,
				ActionSummary:     "Check project readiness, ACP adapter startup configuration, and request channel diagnostics before explicitly waking the blocked participant. Because no prompt start was recorded, do not assume local edits began without verifying.",
				Options: []domain.BlockRecommendationOption{
					{
						Label:   "Check project readiness",
						Summary: fmt.Sprintf("Run artelctl projects readiness --project %s to verify local Git, ACP adapter, and profile preconditions.", blockCtx.ProjectID),
					},
					{
						Label:   "Inspect request channel",
						Summary: fmt.Sprintf("Run artelctl requests channel --request %s to review the daemon's recorded setup timeout notice.", blockCtx.RequestID),
					},
					{
						Label:   "Wake explicitly after verifying setup",
						Summary: fmt.Sprintf("Once adapter startup is confirmed healthy, send an explicit owner message to %s via artelctl requests message.", acp.Participant),
					},
				},
				EvidenceRefs: refs,
			}
		}
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"ACP turn timed out for %s after prompt start (assignment_phase=%s, turn_phase=%s, outcome=%s, handed_off=%d%s); local worktree changes may be partial.",
				target, acp.AssignmentPhase, acp.TurnPhase, acp.TurnOutcome, acp.HandedOff, cardDetail,
			),
			RecommendedAction: domain.BlockActionInspectWorkspaceAndGit,
			ActionSummary:     "Inspect the request worktree, git status/log, and card state before deciding whether to keep, commit, revert, or resume work. Never blindly re-run an uncertain timed-out turn.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect worktree and git log",
					Summary: "Verify uncommitted edits and commits in the request worktree before taking action.",
				},
				{
					Label:   "Inspect channel and cards",
					Summary: fmt.Sprintf("Run artelctl requests channel --request %s and artelctl requests cards --request %s.", blockCtx.RequestID, blockCtx.RequestID),
				},
				{
					Label:   "Resume with confirmed state",
					Summary: fmt.Sprintf("After verifying local git state, message %s explicitly with confirmed progress.", acp.Participant),
				},
			},
			EvidenceRefs: refs,
		}

	case domain.BlockCauseACPTurnInterrupted:
		promptStarted := acp.PromptStartedAt != nil && strings.TrimSpace(*acp.PromptStartedAt) != "" && acp.TurnPhase != "setup"
		if !promptStarted {
			return domain.BlockRecommendation{
				AdvisoryOnly:   true,
				Classification: classification,
				CauseSummary: fmt.Sprintf(
					"ACP setup for %s was interrupted before prompt delivery (assignment_phase=%s, turn_phase=%s, outcome=%s, failure_kind=%s%s); no prompt start was recorded.",
					target, acp.AssignmentPhase, acp.TurnPhase, acp.TurnOutcome, acp.FailureKind, cardDetail,
				),
				RecommendedAction: domain.BlockActionInspectACPBlock,
				ActionSummary:     "Inspect project readiness, request status, and channel diagnostics before sending an explicit follow-up message. Do not assume workspace edits started without checking.",
				Options: []domain.BlockRecommendationOption{
					{
						Label:   "Inspect request channel and readiness",
						Summary: fmt.Sprintf("Run artelctl requests channel --request %s and artelctl projects readiness --project %s.", blockCtx.RequestID, blockCtx.ProjectID),
					},
					{
						Label:   "Send explicit owner follow-up",
						Summary: fmt.Sprintf("After confirming setup health, message %s explicitly via artelctl requests message.", acp.Participant),
					},
				},
				EvidenceRefs: refs,
			}
		}
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"ACP turn for %s was interrupted after prompt start with an uncertain execution outcome (assignment_phase=%s, outcome=%s, failure_kind=%s, handed_off=%d%s).",
				target, acp.AssignmentPhase, acp.TurnOutcome, acp.FailureKind, acp.HandedOff, cardDetail,
			),
			RecommendedAction: domain.BlockActionInspectWorkspaceAndGit,
			ActionSummary:     "Verify local worktree and git state to confirm what completed before sending an explicit follow-up message.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect worktree and git state",
					Summary: "Check whether changes were committed or left modified before interrupting.",
				},
				{
					Label:   "Send confirmed follow-up",
					Summary: fmt.Sprintf("After verification, message %s explicitly via artelctl requests message.", acp.Participant),
				},
			},
			EvidenceRefs: refs,
		}

	default:
		return domain.BlockRecommendation{
			AdvisoryOnly:   true,
			Classification: classification,
			CauseSummary: fmt.Sprintf(
				"ACP participant %s is blocked (assignment_phase=%s, turn_phase=%s, outcome=%s, failure_kind=%s, handed_off=%d%s).",
				target, acp.AssignmentPhase, acp.TurnPhase, acp.TurnOutcome, acp.FailureKind, acp.HandedOff, cardDetail,
			),
			RecommendedAction: domain.BlockActionManualOwnerDecision,
			ActionSummary:     "Inspect the request status, channel, and worktree manually to confirm the cause and decide on the next safe action.",
			Options: []domain.BlockRecommendationOption{
				{
					Label:   "Inspect request details",
					Summary: fmt.Sprintf("Run artelctl requests show --request %s and artelctl requests channel --request %s.", blockCtx.RequestID, blockCtx.RequestID),
				},
				{
					Label:   "Inspect workspace and decide",
					Summary: "Check local git state in the request worktree and choose whether to wake a participant or resolve manually.",
				},
			},
			EvidenceRefs: refs,
		}
	}
}

func analyzeFallbackBlock(reaction domain.BlockReaction, blockCtx domain.BlockReactionContext) domain.BlockRecommendation {
	classification := validClassificationOrDefault(blockCtx.CauseCode, domain.BlockCauseACPBlockedUnknown)
	return domain.BlockRecommendation{
		AdvisoryOnly:      true,
		Classification:    classification,
		CauseSummary:      fmt.Sprintf("Work block recorded for request %s (source=%s, cause=%s).", blockCtx.RequestID, blockCtx.BlockSource, classification),
		RecommendedAction: domain.BlockActionManualOwnerDecision,
		ActionSummary:     "Inspect the request state, reviews, and channel via owner CLI to determine the safe next step.",
		Options: []domain.BlockRecommendationOption{
			{Label: "Inspect request state", Summary: fmt.Sprintf("Run artelctl requests show --request %s.", blockCtx.RequestID)},
		},
		EvidenceRefs: buildEvidenceRefs(reaction, blockCtx),
	}
}
