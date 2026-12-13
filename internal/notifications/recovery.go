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
	attemptLabel := "this attempt"
	if isCanonicalUUID(n.ActiveAttemptID) {
		attemptLabel = "attempt " + n.ActiveAttemptID
	}
	return &RecoveryGuide{
		State:          n.State,
		Reason:         "in_flight_attempt",
		Obsolete:       n.SupersededAt != nil,
		Warning:        fmt.Sprintf("A delivery attempt is marked delivering and may still be running in another receiver or codex queue child process. Fencing to unknown does NOT stop a running process; confirm the original receiver and codex queue child have exited before fencing, and never run codex queue blindly for session %s.", n.SessionID),
		InspectCommand: inspect,
		Steps: []string{
			fmt.Sprintf("1. Inspect (%s) for receiver_id and attempt start time, and confirm the original artelctl notifications receive process and any codex queue child for %s have exited (fencing does not stop a running process).", inspect, attemptLabel),
			fmt.Sprintf("2. ONLY after confirming no receiver or codex queue child is still executing this attempt, fence it to unknown: artelctl notifications resolve --notification %s --action unknown --expected-version %d", n.ID, n.Version),
			fmt.Sprintf("3. Inspect Codex session %s manually to verify whether notification %s was already queued, then refresh (%s) and resolve unknown to queued, confirmed, dismissed, or (ONLY after confirming non-delivery) pending.", n.SessionID, n.ID, inspect),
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
		Warning:        fmt.Sprintf("Delivery outcome is unknown, and the original artelctl notifications receive process or its codex queue child may still be running (for example after daemon_restart or interruption). First confirm the original receiver and codex queue child have exited, THEN inspect Codex session %s before running --action pending; never blindly resend if delivery may have occurred.", n.SessionID),
		InspectCommand: inspect,
		Steps:          steps,
	}
}

// BuildSessionBlockedRecovery constructs safe inspection guidance when a notification
// remains pending because another notification holds the target session reservation.
func BuildSessionBlockedRecovery(n domain.RequestNotification, blockingNotifID string) *RecoveryGuide {
	if !isCanonicalUUID(n.ID) || !isCanonicalUUID(n.SessionID) || !isCanonicalUUID(blockingNotifID) {
		return nil
	}
	inspect := fmt.Sprintf("artelctl notifications show --notification %s", blockingNotifID)
	return &RecoveryGuide{
		State:          n.State,
		Reason:         "session_reserved",
		InspectCommand: inspect,
		Warning:        fmt.Sprintf("Target Codex session %s currently has a reservation held by notification %s (active delivering attempt or unresolved unknown/daemon_restart). Do not assume it is abandoned and do not interrupt or auto-resolve it: only inspect or resolve manually after confirming the original artelctl notifications receive process and any codex queue child have exited and then checking Codex session state.", n.SessionID, blockingNotifID),
		Steps: []string{
			fmt.Sprintf("1. Inspect the blocking notification (without widening receiver filters): %s", inspect),
			fmt.Sprintf("2. If notification %s is still actively delivering in a healthy receiver, wait for it to finish; notification %s remains pending and will retry automatically with backoff.", blockingNotifID, n.ID),
			fmt.Sprintf("3. If manual recovery is needed (orphaned delivering or unresolved unknown/daemon_restart), FIRST confirm the original artelctl notifications receive process and any codex queue child for %s have exited, THEN inspect Codex session %s manually to verify whether %s was already queued, and only then run artelctl notifications resolve on %s following its show recovery guide.", blockingNotifID, n.SessionID, blockingNotifID, blockingNotifID),
		},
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
			fmt.Sprintf("First confirm the original artelctl notifications receive process and any codex queue child have exited (inspect %s for receiver_id and attempt history), then verify session %s state manually.", inspect, n.SessionID),
			fmt.Sprintf("If verified never queued in session %s and no longer needed: artelctl notifications resolve --notification %s --action dismissed --expected-version %d", n.SessionID, n.ID, n.Version),
			fmt.Sprintf("If verified already queued in session %s: artelctl notifications resolve --notification %s --action queued --expected-version %d", n.SessionID, n.ID, n.Version),
			fmt.Sprintf("If verified seen by owner: artelctl notifications resolve --notification %s --action confirmed --expected-version %d", n.ID, n.Version),
		}
	}
	return []string{
		fmt.Sprintf("ONLY after confirming the original artelctl notifications receive process and any codex queue child have exited (inspect %s for receiver_id and attempt history) AND then verifying non-delivery in Codex session %s while binding %s remains active: artelctl notifications resolve --notification %s --action pending --expected-version %d", inspect, n.SessionID, n.BindingID, n.ID, n.Version),
		fmt.Sprintf("If unbound or rebound to another session, ONLY after confirming the original artelctl notifications receive process and any codex queue child have exited (inspect %s for receiver_id and attempt history) AND then verifying non-delivery in %s: bind the active session first (artelctl notifications bind --request %s --client codex --session <ACTIVE_SESSION_UUID>), then run resolve --notification %s --action pending --expected-version %d to supersede this record and create one replacement on the active binding.", inspect, n.SessionID, n.RequestID, n.ID, n.Version),
		fmt.Sprintf("If verified already queued in session %s (after confirming prior process exited): artelctl notifications resolve --notification %s --action queued --expected-version %d", n.SessionID, n.ID, n.Version),
		fmt.Sprintf("If verified seen by owner: artelctl notifications resolve --notification %s --action confirmed --expected-version %d", n.ID, n.Version),
		fmt.Sprintf("To dismiss without retrying (confirm prior process exited and inspect %s first): artelctl notifications resolve --notification %s --action dismissed --expected-version %d", inspect, n.ID, n.Version),
	}
}
