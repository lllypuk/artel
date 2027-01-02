package domain

import "strings"

const (
	// FindingFingerprintVersionV1 identifies the legacy v1 heuristic finding
	// cause-key algorithm (normalized relative path preserving case +
	// normalized title). Under LM-MVP-REVIEW-02, v1 is retained only for
	// historical rows and non-gating uncertain hints and MUST NOT trigger new
	// MVP repeat-stops on its own.
	FindingFingerprintVersionV1 = "v1"

	// FindingFingerprintVersionV2 identifies the grounded v2 cause-key
	// algorithm bound strictly to a structured (criterion, mechanism, effect)
	// triple or a validated coordinator prior-evidence link. File path, title,
	// line numbers, source order, and concrete control/counterexample inputs
	// are excluded from the v2 hash.
	FindingFingerprintVersionV2 = "v2"

	RepeatProofBasisCriterionMechanismEffect = "criterion_mechanism_effect"
	RepeatProofBasisCoordinatorEvidenceLink  = "coordinator_evidence_link"

	UncertainLinkBasisCriterionMechanismEffectMismatch = "criterion_mechanism_effect_mismatch"
	UncertainLinkBasisUnverifiedPriorFindingRef        = "unverified_prior_finding_ref"
	UncertainLinkBasisHeuristicFileTitleV1             = "heuristic_file_title_v1"

	UncertainLinkScopeCrossRound = "cross_round"
	UncertainLinkScopeIntraRound = "intra_round"

	RepeatClearStrategyReworkNewApproach      = "rework_new_approach"
	RepeatClearStrategyNarrowToManualFallback = "narrow_to_manual_fallback"

	FindingClassBlockingBreakage = "blocking_breakage"
	FindingClassDeferredDebt     = "deferred_debt"
	FindingClassRecommendation   = "recommendation"
	FindingClassUnknown          = "unknown"

	FindingSurfaceProduct     = "product"
	FindingSurfaceTestHarness = "test_harness"
	FindingSurfaceUnknown     = "unknown"

	FindingEvidenceReproduced = "reproduced"
	FindingEvidenceStatic     = "static"
	FindingEvidenceUnknown    = "unknown"

	FindingLineageNew      = "new"
	FindingLineageRepeated = "repeated"

	CardReviewRepeatStopActive  = "active"
	CardReviewRepeatStopCleared = "cleared"
)

// ValidRepeatClearStrategy reports whether strategy is an explicit supported
// recovery strategy when clearing an MVP card repeat-stop.
func ValidRepeatClearStrategy(strategy string) bool {
	return strategy == RepeatClearStrategyReworkNewApproach ||
		strategy == RepeatClearStrategyNarrowToManualFallback
}

// FindingCauseEvidence holds deterministically extracted structured cause
// fields from a revmux finding without fuzzy lexical guessing.
type FindingCauseEvidence struct {
	Criterion       string `json:"criterion,omitempty"`
	Mechanism       string `json:"mechanism,omitempty"`
	Effect          string `json:"effect,omitempty"`
	ControlCase     string `json:"control_case,omitempty"`
	Counterexample  string `json:"counterexample,omitempty"`
	PriorFindingRef string `json:"prior_finding_ref,omitempty"`
	Ambiguous       bool   `json:"-"`
}

// CardReworkCauseLink records an explicit coordinator-authored binding from a
// rework transition to a specific prior verified failed review finding and its
// violated criterion/mechanism.
type CardReworkCauseLink struct {
	PriorReviewID  string `json:"prior_review_id"`
	PriorFindingID string `json:"prior_finding_id"`
	Criterion      string `json:"criterion"`
	Mechanism      string `json:"mechanism"`
	Effect         string `json:"effect,omitempty"`
	CardVersion    int64  `json:"card_version,omitempty"`
	LinkedAt       string `json:"linked_at,omitempty"`
}

// Validate checks syntactic bounds on a coordinator-provided rework cause link.
func (l *CardReworkCauseLink) Validate() error {
	if l == nil {
		return nil
	}
	if strings.TrimSpace(l.PriorReviewID) == "" || strings.TrimSpace(l.PriorFindingID) == "" {
		return Invalid("cause_link requires prior_review_id and prior_finding_id")
	}
	for _, fld := range []struct {
		name     string
		val      string
		maxBytes int
		required bool
	}{
		{"prior_finding_id", l.PriorFindingID, 200, true},
		{"criterion", l.Criterion, 512, true},
		{"mechanism", l.Mechanism, 512, true},
		{"effect", l.Effect, 512, false},
	} {
		if !fld.required && strings.TrimSpace(fld.val) == "" {
			continue
		}
		if err := ValidateText(fld.val, 1, fld.maxBytes); err != nil {
			return Invalid("invalid cause_link " + fld.name)
		}
	}
	return nil
}

// CardReviewCauseGroup aggregates one or more gating findings within a single
// review round that share a proven cause key, preserving all finding links
// without altering the raw findings slice, gating_count, verdict, or budget.
type CardReviewCauseGroup struct {
	CauseKey           string   `json:"cause_key,omitempty"`
	FingerprintVersion string   `json:"fingerprint_version,omitempty"`
	ProofBasis         string   `json:"proof_basis,omitempty"`
	Criterion          string   `json:"criterion,omitempty"`
	Mechanism          string   `json:"mechanism,omitempty"`
	Effect             string   `json:"effect,omitempty"`
	Lineage            string   `json:"lineage"`
	FindingIDs         []string `json:"finding_ids"`
	PriorFindingIDs    []string `json:"prior_finding_ids,omitempty"`
	Files              []string `json:"files,omitempty"`
	Titles             []string `json:"titles,omitempty"`
	ControlCase        string   `json:"control_case,omitempty"`
	Counterexample     string   `json:"counterexample,omitempty"`
}

// CardReviewUncertainLink surfaces a partial or unverified potential cause link
// for human/initiator inspection without declaring a proven repeat or firing
// an automatic repeat-stop.
type CardReviewUncertainLink struct {
	Basis            string `json:"basis"`
	Scope            string `json:"scope"`
	FindingID        string `json:"finding_id"`
	RelatedFindingID string `json:"related_finding_id,omitempty"`
	RelatedReviewID  string `json:"related_review_id,omitempty"`
	Criterion        string `json:"criterion,omitempty"`
	Mechanism        string `json:"mechanism,omitempty"`
	Summary          string `json:"summary"`
}

// CardReviewVersionChange records server-persisted facts describing what was
// submitted or requested between the two failed versions, tagged with its
// exact stored source rather than inferred prose.
type CardReviewVersionChange struct {
	Source   string `json:"source"`
	Version  int64  `json:"version,omitempty"`
	Revision string `json:"revision,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Evidence string `json:"evidence,omitempty"`
}

// CardReviewRepeatStrategyOption describes one explicit owner strategy choice
// available (or unavailable with reason) when resolving a repeat-stop.
type CardReviewRepeatStrategyOption struct {
	Strategy          string `json:"strategy"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	Summary           string `json:"summary"`
}

// ReviewContractBoundary explicitly documents the contract split between native
// external revmux JSON outputs and Artel-side deterministic analysis so
// callers never mistake derived annotations for native external schema proofs.
type ReviewContractBoundary struct {
	ExternalRevmuxSchema string   `json:"external_revmux_schema"`
	NativeFields         []string `json:"native_fields"`
	HeuristicFields      []string `json:"heuristic_fields"`
	GateAuthoritative    bool     `json:"gate_authoritative"`
	FindingsTruncated    bool     `json:"findings_truncated,omitempty"`
}

// CardReviewRepeatFindingMatch links one proven repeated cause group from a
// failed review round back to ALL matching prior-round findings.
type CardReviewRepeatFindingMatch struct {
	FindingID       string   `json:"finding_id,omitempty"`
	FindingIDs      []string `json:"finding_ids,omitempty"`
	PriorFindingID  string   `json:"prior_finding_id,omitempty"`
	PriorFindingIDs []string `json:"prior_finding_ids,omitempty"`
	File            string   `json:"file,omitempty"`
	Title           string   `json:"title,omitempty"`
	CauseKey        string   `json:"cause_key"`
	ProofBasis      string   `json:"proof_basis,omitempty"`
	Criterion       string   `json:"criterion,omitempty"`
	Mechanism       string   `json:"mechanism,omitempty"`
	Effect          string   `json:"effect,omitempty"`
	ControlCase     string   `json:"control_case,omitempty"`
	Counterexample  string   `json:"counterexample,omitempty"`
}

// CardReviewRepeatStop records a durable stop triggered when two consecutive
// verified failed revmux rounds on different result versions share a proven
// blocking cause under explicit review_policy=mvp.
type CardReviewRepeatStop struct {
	StopID                   string                           `json:"stop_id"`
	RequestID                string                           `json:"request_id"`
	CardID                   string                           `json:"card_id"`
	ReviewID                 string                           `json:"review_id"`
	PriorReviewID            string                           `json:"prior_review_id"`
	ResultVersion            int64                            `json:"result_version"`
	PriorResultVersion       int64                            `json:"prior_result_version"`
	HeadRevision             string                           `json:"head_revision"`
	PriorHeadRevision        string                           `json:"prior_head_revision,omitempty"`
	State                    string                           `json:"state"`
	FingerprintVersion       string                           `json:"fingerprint_version"`
	ProofBasis               string                           `json:"proof_basis,omitempty"`
	CauseKeys                []string                         `json:"cause_keys"`
	CauseSummary             string                           `json:"cause_summary"`
	Criterion                string                           `json:"criterion,omitempty"`
	Mechanism                string                           `json:"mechanism,omitempty"`
	Effect                   string                           `json:"effect,omitempty"`
	ControlCase              string                           `json:"control_case,omitempty"`
	Counterexample           string                           `json:"counterexample,omitempty"`
	WhatChanged              []CardReviewVersionChange        `json:"what_changed,omitempty"`
	RemainingRoundsAtStop    int                              `json:"remaining_rounds_at_stop,omitempty"`
	EffectiveMaxRoundsAtStop int                              `json:"effective_max_rounds_at_stop,omitempty"`
	BudgetRemainingAtStop    bool                             `json:"budget_remaining_at_stop,omitempty"`
	StrategyOptions          []CardReviewRepeatStrategyOption `json:"strategy_options,omitempty"`
	MatchedFindings          []CardReviewRepeatFindingMatch   `json:"matched_findings"`
	VerifiedControls         []ReviewContractCheckFact        `json:"verified_controls"`
	NextStep                 string                           `json:"next_step"`
	BlockEventID             string                           `json:"block_event_id,omitempty"`
	CreatedAt                string                           `json:"created_at"`
	ClearedAt                string                           `json:"cleared_at,omitempty"`
	ClearedBy                string                           `json:"cleared_by,omitempty"`
	ClearStrategy            string                           `json:"clear_strategy,omitempty"`
	ClearReason              string                           `json:"clear_reason,omitempty"`
}

// CardReviewRepeatClearResult is returned by
// POST /acp/v1/requests/{id}/cards/{card}/reviews/repeat-stop/clear.
type CardReviewRepeatClearResult struct {
	Cleared bool                 `json:"cleared"`
	Stop    CardReviewRepeatStop `json:"stop"`
	Budget  CardReviewBudget     `json:"budget"`
}

// ReviewContractCheckFact records one server-persisted acceptance check run
// attached to the reviewed task result version (never fabricated from agent prose).
type ReviewContractCheckFact struct {
	CheckID         string                  `json:"check_id"`
	VerifierProfile string                  `json:"verifier_profile"`
	State           AcceptanceCheckRunState `json:"state"`
	Attempt         int                     `json:"attempt"`
	ExitCode        *int                    `json:"exit_code,omitempty"`
	Summary         string                  `json:"summary,omitempty"`
	Revision        string                  `json:"revision,omitempty"`
}

// ReviewContractPriorFinding summarizes one gating finding from a prior review
// round for the same task card, carrying original finding identity and grounded
// cause identifiers when available.
type ReviewContractPriorFinding struct {
	ID                 string `json:"id,omitempty"`
	File               string `json:"file,omitempty"`
	Severity           string `json:"severity"`
	Title              string `json:"title,omitempty"`
	CauseKey           string `json:"cause_key,omitempty"`
	FingerprintVersion string `json:"fingerprint_version,omitempty"`
	Criterion          string `json:"criterion,omitempty"`
	Mechanism          string `json:"mechanism,omitempty"`
	Effect             string `json:"effect,omitempty"`
	ControlCase        string `json:"control_case,omitempty"`
	Counterexample     string `json:"counterexample,omitempty"`
}

// ReviewContractPriorRound carries server-persisted metadata and gating
// findings from an earlier review round of the same task card so subsequent
// rounds verify fixes and regressions across the full range.
type ReviewContractPriorRound struct {
	ReviewID      string                       `json:"review_id"`
	Round         int                          `json:"round"`
	ResultVersion int64                        `json:"result_version"`
	HeadRevision  string                       `json:"head_revision"`
	State         RequestReviewState           `json:"state"`
	GatingCount   int                          `json:"gating_count"`
	Findings      []ReviewContractPriorFinding `json:"findings,omitempty"`
}

// ReviewTaskContract carries the authoritative server-persisted contract,
// pinned dependency versions, verified checks, and prior review lineage for
// one task card version handed to revmux (both card_reviews and candidate_review).
type ReviewTaskContract struct {
	ReviewPolicy      string                     `json:"review_policy"`
	ReviewRequired    bool                       `json:"review_required,omitempty"`
	BaseRevision      string                     `json:"base_revision,omitempty"`
	CardID            string                     `json:"card_id"`
	CardShortID       int64                      `json:"card_short_id,omitempty"`
	CardTitle         string                     `json:"card_title"`
	CardVersion       int64                      `json:"card_version"`
	ResultVersion     int64                      `json:"result_version"`
	ResultCardVersion int64                      `json:"result_card_version,omitempty"`
	DeliverableKind   string                     `json:"deliverable_kind"`
	DeliveryTarget    string                     `json:"delivery_target"`
	Spec              *TaskSpec                  `json:"spec,omitempty"`
	ResultSummary     string                     `json:"result_summary,omitempty"`
	ResultEvidence    string                     `json:"result_evidence,omitempty"`
	Dependencies      []CardResultDependency     `json:"dependencies,omitempty"`
	VerifiedChecks    []ReviewContractCheckFact  `json:"verified_checks,omitempty"`
	PriorRounds       []ReviewContractPriorRound `json:"prior_rounds,omitempty"`
}
