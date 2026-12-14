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
		attemptLabel := "this attempt"
		if isCanonicalUUID(r.ActiveAttemptID) {
			attemptLabel = "attempt " + r.ActiveAttemptID
		}
		return &RecoveryGuide{
			State:          r.State,
			Reason:         "in_flight_attempt",
			Obsolete:       r.SupersededAt != nil,
			Warning:        fmt.Sprintf("An analysis attempt (%s) is still marked analyzing and may be running in an external block-reaction agent process. Fencing to unknown does NOT stop a running process; confirm the handler process has exited before fencing.", attemptLabel),
			InspectCommand: inspect,
			Steps: []string{
				fmt.Sprintf("1. Inspect (%s) for handler_id and attempt start time, and confirm the external block-reaction agent process for %s has exited.", inspect, attemptLabel),
				fmt.Sprintf("2. ONLY after confirming no handler is still executing %s, fence it to unknown: artelctl block-reactions resolve --reaction %s --action unknown --expected-version %d", attemptLabel, r.ID, r.Version),
				fmt.Sprintf("3. Refresh (%s) and explicitly resolve unknown to received (only if the binding and block are still active and re-analysis is desired) or dismissed.", inspect),
			},
		}
	case domain.BlockReactionStateUnknown:
		reason := sanitizeReason(r.UnknownReason)
		if reason == "" {
			reason = domain.BlockReactionUnknownAmbiguousOutcome
		}
		steps := []string{
			fmt.Sprintf("1. Inspect (%s) and verify whether the original external handler process exited cleanly and whether the underlying block is still active.", inspect),
		}
		if r.SupersededAt == nil {
			steps = append(steps,
				fmt.Sprintf("2. To explicitly allow one new analysis attempt while the binding and block remain active: artelctl block-reactions resolve --reaction %s --action received --expected-version %d", r.ID, r.Version),
				fmt.Sprintf("3. Or dismiss this unknown reaction without re-running analysis: artelctl block-reactions resolve --reaction %s --action dismissed --expected-version %d", r.ID, r.Version),
			)
		} else {
			steps = append(steps,
				fmt.Sprintf("2. This reaction is already superseded (%s); dismiss it to close out the unknown state: artelctl block-reactions resolve --reaction %s --action dismissed --expected-version %d", sanitizeReason(r.SupersededReason), r.ID, r.Version),
			)
		}
		return &RecoveryGuide{
			State:          r.State,
			Reason:         reason,
			Obsolete:       r.SupersededAt != nil,
			Warning:        fmt.Sprintf("Block reaction %s is in unknown state (%s) and will NOT retry automatically. Confirm prior handler exit and underlying block status before resolving.", r.ID, reason),
			InspectCommand: inspect,
			Steps:          steps,
		}
	default:
		return nil
	}
}
