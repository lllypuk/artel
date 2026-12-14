package blockreactions

import (
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// RecoveryGuide describes safe owner reconciliation steps for analyzing or
// unknown block reactions without blind retries.
type RecoveryGuide struct {
	State          string   `json:"state"`
	Reason         string   `json:"reason,omitempty"`
	Obsolete       bool     `json:"obsolete,omitempty"`
	Warning        string   `json:"warning"`
	InspectCommand string   `json:"inspect_command"`
	Steps          []string `json:"steps"`
}

func sanitizeReason(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// BuildRecoveryGuide returns actionable static owner recovery commands when r
// is in analyzing or unknown state, and nil otherwise.
func BuildRecoveryGuide(r domain.BlockReaction) *RecoveryGuide {
	if !isCanonicalUUID(r.ID) || !isCanonicalUUID(r.RequestID) || !isCanonicalUUID(r.BindingID) || r.Version < 1 {
		return nil
	}
	inspect := fmt.Sprintf("artelctl block-reactions show --reaction %s", r.ID)
	switch r.State {
	case domain.BlockReactionStateAnalyzing:
		return buildAnalyzingRecovery(r, inspect)
	case domain.BlockReactionStateUnknown:
		return buildUnknownRecovery(r, inspect)
	default:
		return nil
	}
}

func buildAnalyzingRecovery(r domain.BlockReaction, inspect string) *RecoveryGuide {
	attemptLabel := "this attempt"
	if isCanonicalUUID(r.ActiveAttemptID) {
		attemptLabel = "attempt " + r.ActiveAttemptID
	}
	warning := fmt.Sprintf("An analysis attempt (%s) is still marked analyzing and may be running in an external block-reaction agent process. Fencing to unknown does NOT stop a running process; confirm the handler process has exited before fencing.", attemptLabel)
	step3 := fmt.Sprintf("3. Refresh (%s) and explicitly resolve unknown to received (only if the binding and block are still active and re-analysis is desired) or dismissed.", inspect)
	if r.SupersededReason == domain.BlockReactionSupersededBindingRevoked {
		warning = fmt.Sprintf("An analysis attempt (%s) on a revoked binding is still marked analyzing and blocks re-materialization for recipient %s on this block source. Confirm the prior handler process has exited before fencing.", attemptLabel, sanitizeReason(r.RecipientID))
		step3 = fmt.Sprintf("3. Refresh (%s). While the underlying block remains active, either bind a new active binding for recipient %s and resolve unknown to received (superseding this reaction with replacement_reaction_id and creating one fresh pending reaction) or resolve to dismissed.", inspect, sanitizeReason(r.RecipientID))
	} else if r.SupersededAt != nil {
		step3 = fmt.Sprintf("3. Refresh (%s) and dismiss the fenced unknown reaction because the underlying block is no longer active (%s).", inspect, sanitizeReason(r.SupersededReason))
	}
	return &RecoveryGuide{
		State:          r.State,
		Reason:         "in_flight_attempt",
		Obsolete:       r.SupersededAt != nil,
		Warning:        warning,
		InspectCommand: inspect,
		Steps: []string{
			fmt.Sprintf("1. Inspect (%s) for handler_id and attempt start time, and confirm the external block-reaction agent process for %s has exited.", inspect, attemptLabel),
			fmt.Sprintf("2. ONLY after confirming no handler is still executing %s, fence it to unknown: artelctl block-reactions resolve --reaction %s --action unknown --expected-version %d", attemptLabel, r.ID, r.Version),
			step3,
		},
	}
}

func buildUnknownRecovery(r domain.BlockReaction, inspect string) *RecoveryGuide {
	reason := sanitizeReason(r.UnknownReason)
	if reason == "" {
		reason = domain.BlockReactionUnknownAmbiguousOutcome
	}
	steps := []string{
		fmt.Sprintf("1. Inspect (%s) and verify whether the original external handler process exited cleanly and whether the underlying block is still active.", inspect),
	}
	warning := fmt.Sprintf("Block reaction %s is in unknown state (%s) and will NOT retry automatically. Confirm prior handler exit and underlying block status before resolving.", r.ID, reason)

	switch {
	case r.SupersededAt == nil:
		steps = append(steps,
			fmt.Sprintf("2. To explicitly allow one new analysis attempt while the binding and block remain active: artelctl block-reactions resolve --reaction %s --action received --expected-version %d", r.ID, r.Version),
			fmt.Sprintf("3. Or dismiss this unknown reaction without re-running analysis: artelctl block-reactions resolve --reaction %s --action dismissed --expected-version %d", r.ID, r.Version),
		)
	case r.SupersededReason == domain.BlockReactionSupersededBindingRevoked:
		recipient := sanitizeReason(r.RecipientID)
		warning = fmt.Sprintf("Block reaction %s is in unknown state (%s) on a revoked binding (binding_revoked) and blocks automatic re-materialization for recipient %s on this block source. Confirm the prior handler exited before resolving.", r.ID, reason, recipient)
		steps = append(steps,
			fmt.Sprintf("2. If the underlying block is still active and you want re-analysis on a replacement binding: bind recipient %s on request %s (artelctl block-reactions bind --request %s --recipient %s --binding-token-file <NEW_TOKEN_PATH>), then resolve this old reaction (artelctl block-reactions resolve --reaction %s --action received --expected-version %d) to supersede it with replacement_reaction_id and create one fresh pending reaction on the active binding.", recipient, r.RequestID, r.RequestID, recipient, r.ID, r.Version),
			fmt.Sprintf("3. Or dismiss this unknown reaction without creating a replacement: artelctl block-reactions resolve --reaction %s --action dismissed --expected-version %d", r.ID, r.Version),
		)
	default:
		steps = append(steps,
			fmt.Sprintf("2. The underlying block is no longer active (%s); dismiss this unknown reaction to close it out: artelctl block-reactions resolve --reaction %s --action dismissed --expected-version %d", sanitizeReason(r.SupersededReason), r.ID, r.Version),
		)
	}
	return &RecoveryGuide{
		State:          r.State,
		Reason:         reason,
		Obsolete:       r.SupersededAt != nil,
		Warning:        warning,
		InspectCommand: inspect,
		Steps:          steps,
	}
}
