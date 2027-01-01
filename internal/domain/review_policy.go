package domain

const (
	// FindingFingerprintVersionV1 identifies the deterministic v1 heuristic
	// finding cause-key algorithm (normalized relative path preserving case +
	// normalized title preserving meaningful identifiers, excluding line
	// numbers, SHAs, rounds, source order, and lenses).
	FindingFingerprintVersionV1 = "v1"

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

// ReviewContractBoundary explicitly documents the contract split between native
// external revmux JSON outputs and Artel-side deterministic heuristics so
// callers never mistake heuristic annotations for native external schema proofs.
type ReviewContractBoundary struct {
	ExternalRevmuxSchema string   `json:"external_revmux_schema"`
	NativeFields         []string `json:"native_fields"`
	HeuristicFields      []string `json:"heuristic_fields"`
	GateAuthoritative    bool     `json:"gate_authoritative"`
	FindingsTruncated    bool     `json:"findings_truncated,omitempty"`
}

// CardReviewRepeatFindingMatch links one gating finding from a repeated failed
// review round back to its matching prior-round finding under the versioned
// heuristic cause_key algorithm.
type CardReviewRepeatFindingMatch struct {
	FindingID      string `json:"finding_id,omitempty"`
	PriorFindingID string `json:"prior_finding_id,omitempty"`
	File           string `json:"file,omitempty"`
	Title          string `json:"title,omitempty"`
	CauseKey       string `json:"cause_key"`
}

// CardReviewRepeatStop records a durable stop triggered when two consecutive
// verified failed revmux rounds on different result versions share a blocking
// heuristic cause_key under explicit review_policy=mvp.
type CardReviewRepeatStop struct {
	StopID             string                         `json:"stop_id"`
	RequestID          string                         `json:"request_id"`
	CardID             string                         `json:"card_id"`
	ReviewID           string                         `json:"review_id"`
	PriorReviewID      string                         `json:"prior_review_id"`
	ResultVersion      int64                          `json:"result_version"`
	PriorResultVersion int64                          `json:"prior_result_version"`
	HeadRevision       string                         `json:"head_revision"`
	State              string                         `json:"state"`
	FingerprintVersion string                         `json:"fingerprint_version"`
	CauseKeys          []string                       `json:"cause_keys"`
	CauseSummary       string                         `json:"cause_summary"`
	MatchedFindings    []CardReviewRepeatFindingMatch `json:"matched_findings"`
	VerifiedControls   []ReviewContractCheckFact      `json:"verified_controls"`
	NextStep           string                         `json:"next_step"`
	BlockEventID       string                         `json:"block_event_id,omitempty"`
	CreatedAt          string                         `json:"created_at"`
	ClearedAt          string                         `json:"cleared_at,omitempty"`
	ClearedBy          string                         `json:"cleared_by,omitempty"`
	ClearReason        string                         `json:"clear_reason,omitempty"`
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
// round for the same task card, carrying original finding identity and Artel's
// versioned heuristic cause key when available.
type ReviewContractPriorFinding struct {
	ID                 string `json:"id,omitempty"`
	File               string `json:"file,omitempty"`
	Severity           string `json:"severity"`
	Title              string `json:"title,omitempty"`
	CauseKey           string `json:"cause_key,omitempty"`
	FingerprintVersion string `json:"fingerprint_version,omitempty"`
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
