package domain

// CardDelivery is the durable record of one external delivery execution
// attempt lifecycle bound to a single task card's accepted Git CardResult.
type CardDelivery struct {
	Seq                  int64          `json:"seq"`
	ID                   string         `json:"id"`
	RequestID            string         `json:"request_id"`
	CardID               string         `json:"card_id"`
	ResultVersion        int64          `json:"result_version"`
	ProjectID            string         `json:"project_id"`
	Action               DeliveryAction `json:"action"`
	TargetBranch         string         `json:"target_branch,omitempty"`
	VerifiedRevision     string         `json:"verified_revision"`
	BaseRevision         string         `json:"base_revision"`
	Branch               string         `json:"branch"`
	State                string         `json:"state"`
	Version              int64          `json:"version"`
	AttemptCount         int            `json:"attempt_count"`
	ActiveAttemptID      string         `json:"active_attempt_id,omitempty"`
	ProjectPolicyVersion int64          `json:"project_policy_version"`
	RequestLimitVersion  int64          `json:"request_limit_version"`
	ExternalRef          string         `json:"external_ref,omitempty"`
	OutcomeSummary       string         `json:"outcome_summary,omitempty"`
	UnknownReason        string         `json:"unknown_reason,omitempty"`
	FailureReason        string         `json:"failure_reason,omitempty"`
	Resolution           string         `json:"resolution,omitempty"`
	ResolutionReason     string         `json:"resolution_reason,omitempty"`
	CreatedAt            string         `json:"created_at"`
	UpdatedAt            string         `json:"updated_at"`
	FinishedAt           *string        `json:"finished_at"`
	ResolvedAt           *string        `json:"resolved_at"`
}

// CardDeliveryDetail pairs a durable per-card delivery record with its
// attempts and optional recovery instructions when the outcome is uncertain.
type CardDeliveryDetail struct {
	Delivery CardDelivery                   `json:"delivery"`
	Attempts []RevisionDeliveryAttempt      `json:"attempts"`
	Recovery *RevisionDeliveryRecoveryGuide `json:"recovery,omitempty"`
}

// BuildCardDeliveryRecoveryGuide constructs actionable reconciliation steps
// when a per-card delivery is in unknown or in_progress state.
func BuildCardDeliveryRecoveryGuide(d CardDelivery) *RevisionDeliveryRecoveryGuide {
	if d.State == RevisionDeliveryStateInProgress {
		return &RevisionDeliveryRecoveryGuide{
			State:          d.State,
			Action:         string(d.Action),
			VerifyRevision: d.VerifiedRevision,
			VerifyBranch:   d.Branch,
			Steps: []string{
				"An attempt is currently in_progress; do not repeat this card delivery action.",
				"Wait for the active attempt to complete, or wait for daemon restart recovery to transition an interrupted in_progress record to unknown.",
				"Owner reconciliation via artelctl requests delivery-resolve --card is only permitted once the delivery state is unknown.",
			},
		}
	}
	if d.State != RevisionDeliveryStateUnknown {
		return nil
	}
	return &RevisionDeliveryRecoveryGuide{
		State:          d.State,
		UnknownReason:  d.UnknownReason,
		Action:         string(d.Action),
		VerifyRevision: d.VerifiedRevision,
		VerifyBranch:   d.Branch,
		Steps: []string{
			"Do not repeat this card delivery action automatically while outcome is uncertain.",
			"Inspect the target system for action " + string(d.Action) + " matching card branch " + d.Branch + " and verified revision " + d.VerifiedRevision + ".",
			"If the target already reflects this verified revision, reconcile with: artelctl requests delivery-resolve --request " + d.RequestID + " --card " + d.CardID + " --delivery " + d.ID + " --expected-version <VERSION> --resolution confirm_succeeded --reason \"<evidence>\" [--external-ref <ref>].",
			"If you confirmed nothing was applied externally, reconcile with: artelctl requests delivery-resolve --request " + d.RequestID + " --card " + d.CardID + " --delivery " + d.ID + " --expected-version <VERSION> --resolution confirm_not_applied --reason \"<evidence>\".",
		},
	}
}
