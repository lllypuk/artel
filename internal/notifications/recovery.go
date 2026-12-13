package notifications

import (
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
)

// RecoveryGuide describes safe owner recovery options for delivering or unknown
// notifications without blind retries.
type RecoveryGuide struct {
	State          string   `json:"state"`
	Reason         string   `json:"reason,omitempty"`
	Obsolete       bool     `json:"obsolete,omitempty"`
	Warning        string   `json:"warning"`
	InspectCommand string   `json:"inspect_command"`
	Steps          []string `json:"steps"`
}

// BuildRecoveryGuide returns actionable, static recovery commands when n is in
// delivering or unknown state, and nil otherwise.
func BuildRecoveryGuide(n domain.RequestNotification) *RecoveryGuide {
	if !isCanonicalUUID(n.ID) || !isCanonicalUUID(n.RequestID) || !isCanonicalUUID(n.BindingID) || !isCanonicalUUID(n.SessionID) || n.Version < 1 {
		return nil
	}
	inspect := fmt.Sprintf("artelctl notifications show --notification %s", n.ID)
	switch n.State {
	case domain.NotificationStateDelivering:
		return buildDeliveringRecovery(n, inspect)
	case domain.NotificationStateUnknown:
		return buildUnknownRecovery(n, inspect)
	default:
		return nil
	}
}

func buildDeliveringRecovery(n domain.RequestNotification, inspect string) *RecoveryGuide {
	return &RecoveryGuide{
		State:          n.State,
		Reason:         "stuck_delivering",
		Obsolete:       n.SupersededAt != nil,
		Warning:        fmt.Sprintf("Delivery attempt may still be in progress or orphaned. Fence to unknown before inspecting Codex session %s; never run codex queue blindly.", n.SessionID),
		InspectCommand: inspect,
		Steps: []string{
			fmt.Sprintf("1. Fence active attempt to unknown: artelctl notifications resolve --notification %s --action unknown --expected-version %d", n.ID, n.Version),
			fmt.Sprintf("2. Inspect Codex session %s manually to verify whether notification %s was already queued.", n.SessionID, n.ID),
			fmt.Sprintf("3. Refresh current version with (%s) and resolve unknown to pending (only after confirming non-delivery), queued, confirmed, or dismissed.", inspect),
		},
	}
}

func buildUnknownRecovery(n domain.RequestNotification, inspect string) *RecoveryGuide {
	reason := sanitizeInlineText(n.UnknownReason)
	if reason == "" {
		reason = domain.NotificationUnknownAmbiguousExit
	}
	obsolete := n.SupersededAt != nil
	steps := buildUnknownRecoverySteps(n, inspect, obsolete)
	return &RecoveryGuide{
		State:          n.State,
		Reason:         reason,
		Obsolete:       obsolete,
		Warning:        fmt.Sprintf("Delivery outcome is unknown. Inspect Codex session %s before running --action pending; never blindly resend if delivery may have occurred.", n.SessionID),
		InspectCommand: inspect,
		Steps:          steps,
	}
}

func buildUnknownRecoverySteps(n domain.RequestNotification, inspect string, obsolete bool) []string {
	if obsolete {
		supReason := sanitizeInlineText(n.SupersededReason)
		if supReason == "" {
			supReason = "superseded"
		}
		return []string{
			fmt.Sprintf("Source is already obsolete (%s); --action pending is disabled.", supReason),
			fmt.Sprintf("If verified never queued in session %s and no longer needed: artelctl notifications resolve --notification %s --action dismissed --expected-version %d", n.SessionID, n.ID, n.Version),
			fmt.Sprintf("If verified already queued in session %s: artelctl notifications resolve --notification %s --action queued --expected-version %d", n.SessionID, n.ID, n.Version),
			fmt.Sprintf("If verified seen by owner: artelctl notifications resolve --notification %s --action confirmed --expected-version %d", n.ID, n.Version),
		}
	}
	return []string{
		fmt.Sprintf("ONLY after verifying non-delivery in Codex session %s while binding %s remains active: artelctl notifications resolve --notification %s --action pending --expected-version %d", n.SessionID, n.BindingID, n.ID, n.Version),
		fmt.Sprintf("If unbound or rebound to another session after verifying non-delivery in %s: bind the active session first (artelctl notifications bind --request %s --client codex --session <ACTIVE_SESSION_UUID>), then run resolve --notification %s --action pending --expected-version %d to supersede this record and create one replacement on the active binding.", n.SessionID, n.RequestID, n.ID, n.Version),
		fmt.Sprintf("If verified already queued in session %s: artelctl notifications resolve --notification %s --action queued --expected-version %d", n.SessionID, n.ID, n.Version),
		fmt.Sprintf("If verified seen by owner: artelctl notifications resolve --notification %s --action confirmed --expected-version %d", n.ID, n.Version),
		fmt.Sprintf("To dismiss without retrying (inspect %s first): artelctl notifications resolve --notification %s --action dismissed --expected-version %d", inspect, n.ID, n.Version),
	}
}
