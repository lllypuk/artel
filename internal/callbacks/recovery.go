package callbacks

import (
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
)

// RecoveryGuide describes safe owner recovery options for dispatching or unknown
// callbacks without blind retries.
type RecoveryGuide struct {
	State          string   `json:"state"`
	Reason         string   `json:"reason,omitempty"`
	Obsolete       bool     `json:"obsolete,omitempty"`
	Warning        string   `json:"warning"`
	InspectCommand string   `json:"inspect_command"`
	Steps          []string `json:"steps"`
}

// BuildRecoveryGuide returns actionable static recovery commands when cb is in
// dispatching or unknown state using the default production callback client
// registry, and nil otherwise.
func BuildRecoveryGuide(cb domain.RequestCallback) *RecoveryGuide {
	return BuildRecoveryGuideWithRegistry(nil, cb)
}

// BuildRecoveryGuideWithRegistry returns actionable static recovery commands
// when cb is in dispatching or unknown state and valid in clients, and nil otherwise.
func BuildRecoveryGuideWithRegistry(clients *domain.CallbackClientRegistry, cb domain.RequestCallback) *RecoveryGuide {
	if !isCanonicalUUID(cb.ID) || !isCanonicalUUID(cb.RequestID) || !isCanonicalUUID(cb.BindingID) || !clients.IsCanonicalConversationID(cb.Client, cb.ConversationID) || cb.Version < 1 {
		return nil
	}
	inspect := fmt.Sprintf("artelctl callbacks show --callback %s", cb.ID)
	switch cb.State {
	case domain.CallbackStateDispatching:
		return buildDispatchingRecovery(cb, inspect)
	case domain.CallbackStateUnknown:
		return buildUnknownRecovery(cb, inspect)
	default:
		return nil
	}
}

func buildDispatchingRecovery(cb domain.RequestCallback, inspect string) *RecoveryGuide {
	attemptLabel := "this attempt"
	if isCanonicalUUID(cb.ActiveAttemptID) {
		attemptLabel = "attempt " + cb.ActiveAttemptID
	}
	return &RecoveryGuide{
		State:          cb.State,
		Reason:         "in_flight_attempt",
		Obsolete:       cb.SupersededAt != nil,
		Warning:        fmt.Sprintf("Callback dispatch %s is still marked dispatching and may be executing in another receiver for conversation %s. Confirm the original receiver has exited before fencing to unknown (resolve --action unknown does NOT terminate a live receiver or close its active socket); never resend blindly.", attemptLabel, cb.ConversationID),
		InspectCommand: inspect,
		Steps: []string{
			fmt.Sprintf("1. Inspect (%s) and stop or confirm the original artelctl callbacks receive process for %s has exited (resolve does not interrupt a live socket).", inspect, attemptLabel),
			fmt.Sprintf("2. Fence the attempt to unknown: artelctl callbacks resolve --callback %s --action unknown --expected-version %d", cb.ID, cb.Version),
			fmt.Sprintf("3. Inspect conversation %s to verify whether a turn or reply already occurred, then resolve to processing, replied, dismissed, accepted (only while this binding and source remain active), or (ONLY after confirming non-delivery) pending.", cb.ConversationID),
		},
	}
}

func buildUnknownRecovery(cb domain.RequestCallback, inspect string) *RecoveryGuide {
	reason := cb.UnknownReason
	if reason == "" {
		reason = domain.CallbackUnknownAmbiguousResponse
	}
	obsolete := cb.SupersededAt != nil
	var steps []string
	if obsolete {
		steps = []string{
			fmt.Sprintf("Source is already obsolete (%s); --action pending is disabled.", cb.SupersededReason),
			fmt.Sprintf("Confirm original receiver exited (inspect %s) and check conversation %s manually.", inspect, cb.ConversationID),
			fmt.Sprintf("If never delivered: artelctl callbacks resolve --callback %s --action dismissed --expected-version %d", cb.ID, cb.Version),
			fmt.Sprintf("If already replied in dialogue: artelctl callbacks resolve --callback %s --action replied --expected-version %d", cb.ID, cb.Version),
		}
	} else {
		steps = []string{
			fmt.Sprintf("Inspect full owner details safely: artelctl callbacks details --callback %s", cb.ID),
			fmt.Sprintf("Confirm the original receiver exited (inspect %s) and verify whether conversation %s already received the callback turn.", inspect, cb.ConversationID),
			fmt.Sprintf("ONLY after confirming non-delivery in conversation %s (moves to the current active binding if rebound): artelctl callbacks resolve --callback %s --action pending --expected-version %d", cb.ConversationID, cb.ID, cb.Version),
			fmt.Sprintf("If verified accepted by client (only while this binding and source are still active): artelctl callbacks resolve --callback %s --action accepted --expected-version %d", cb.ID, cb.Version),
			fmt.Sprintf("If verified processing in dialogue: artelctl callbacks resolve --callback %s --action processing --expected-version %d", cb.ID, cb.Version),
			fmt.Sprintf("If verified replied in dialogue: artelctl callbacks resolve --callback %s --action replied --expected-version %d", cb.ID, cb.Version),
			fmt.Sprintf("To dismiss without retrying: artelctl callbacks resolve --callback %s --action dismissed --expected-version %d", cb.ID, cb.Version),
		}
	}
	return &RecoveryGuide{
		State:          cb.State,
		Reason:         reason,
		Obsolete:       obsolete,
		Warning:        fmt.Sprintf("Callback outcome is unknown (%s). Automatic retry is halted to prevent duplicate replies in conversation %s. Verify conversation state before taking action.", reason, cb.ConversationID),
		InspectCommand: inspect,
		Steps:          steps,
	}
}

// BuildConversationBlockedRecovery builds safe diagnostics when another callback
// holds the global (client, conversation_id) reservation, using the default
// production callback client registry.
func BuildConversationBlockedRecovery(cb domain.RequestCallback, blockingID string) *RecoveryGuide {
	return BuildConversationBlockedRecoveryWithRegistry(nil, cb, blockingID)
}

// BuildConversationBlockedRecoveryWithRegistry builds safe diagnostics when
// another callback holds the global (client, conversation_id) reservation and
// cb is valid in clients.
func BuildConversationBlockedRecoveryWithRegistry(clients *domain.CallbackClientRegistry, cb domain.RequestCallback, blockingID string) *RecoveryGuide {
	if !isCanonicalUUID(cb.ID) || !clients.IsCanonicalConversationID(cb.Client, cb.ConversationID) || !isCanonicalUUID(blockingID) {
		return nil
	}
	inspect := fmt.Sprintf("artelctl callbacks show --callback %s", blockingID)
	return &RecoveryGuide{
		State:          cb.State,
		Reason:         "conversation_reserved",
		InspectCommand: inspect,
		Warning:        fmt.Sprintf("Conversation %s currently has a reservation held by callback %s (active dispatching attempt or unresolved daemon_restart). Do not resend blindly.", cb.ConversationID, blockingID),
		Steps: []string{
			fmt.Sprintf("1. Inspect the blocking callback: %s", inspect),
			fmt.Sprintf("2. Wait if another healthy receiver is still dispatching %s; callback %s remains pending with backoff.", blockingID, cb.ID),
			fmt.Sprintf("3. After confirming the prior receiver exited and checking conversation %s, resolve %s explicitly.", cb.ConversationID, blockingID),
		},
	}
}
