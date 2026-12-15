package domain

import (
	"strings"
	"time"
	"unicode/utf8"
	"uuid"
)

const (
	CallbackClientCodex = "codex"

	CallbackBindingActive  = "active"
	CallbackBindingRevoked = "revoked"

	CallbackKindDecisionRequested = "decision_requested"
	CallbackKindWorkBlocked       = "work_blocked"
	CallbackKindRequestCompleted  = "request_completed"

	CallbackStatePending     = "pending"
	CallbackStateDispatching = "dispatching"
	CallbackStateUnknown     = "unknown"
	CallbackStateAccepted    = "accepted"
	CallbackStateProcessing  = "processing"
	CallbackStateReplied     = "replied"
	CallbackStateSuperseded  = "superseded"
	CallbackStateDismissed   = "dismissed"

	CallbackAttemptDispatching       = "dispatching"
	CallbackAttemptRetryableFailure  = "retryable_failure"
	CallbackAttemptUnsupportedClient = "unsupported_client"
	CallbackAttemptUnknown           = "unknown"
	CallbackAttemptAccepted          = "accepted"

	CallbackFailureSessionBusy        = "session_busy"
	CallbackFailureSessionClosed      = "session_closed"
	CallbackFailureSessionUnavailable = "session_unavailable"
	CallbackFailureClientUnavailable  = "client_unavailable"
	CallbackFailureUnsupportedClient  = "unsupported_client"
	CallbackFailureTemporaryError     = "temporary_error"

	CallbackUnknownTimeout               = "timeout"
	CallbackUnknownInterrupted           = "interrupted"
	CallbackUnknownAmbiguousResponse     = "ambiguous_response"
	CallbackUnknownTransportDisconnected = "transport_disconnected"
	CallbackUnknownDaemonRestart         = "daemon_restart"
	CallbackUnknownAbandonedAttempt      = "abandoned_attempt"

	CallbackResolveUnknown    = "unknown"
	CallbackResolvePending    = "pending"
	CallbackResolveAccepted   = "accepted"
	CallbackResolveProcessing = "processing"
	CallbackResolveReplied    = "replied"
	CallbackResolveDismissed  = "dismissed"

	CallbackSupersededDecisionAnswered = "decision_answered"
	CallbackSupersededBlockCleared     = "block_cleared"
	CallbackSupersededReviewSuperseded = "review_superseded"
	CallbackSupersededRequestClosed    = "request_closed"
	CallbackSupersededBindingRevoked   = "binding_revoked"
	CallbackSupersededBindingChanged   = "binding_changed"
	CallbackSupersededSourceInactive   = "source_inactive"
)

// CallbackBinding records an explicit owner-enabled binding from one autonomous
// request to one concrete external initiator dialogue/thread UUID.
type CallbackBinding struct {
	ID             string  `json:"id"`
	RequestID      string  `json:"request_id"`
	ProjectID      string  `json:"project_id"`
	Client         string  `json:"client"`
	ConversationID string  `json:"conversation_id"`
	Status         string  `json:"status"`
	Version        int64   `json:"version"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
	RevokedAt      *string `json:"revoked_at"`
}

// RequestCallback tracks durable, deduplicated post-turn initiator callback
// delivery for one autonomous request attention event, separating client
// acceptance, explicit processing confirmation, and explicit reply confirmation.
type RequestCallback struct {
	Seq                   int64   `json:"seq"`
	ID                    string  `json:"id"`
	RequestID             string  `json:"request_id"`
	ProjectID             string  `json:"project_id"`
	BindingID             string  `json:"binding_id"`
	BindingVersion        int64   `json:"binding_version"`
	Client                string  `json:"client"`
	ConversationID        string  `json:"conversation_id"`
	Kind                  string  `json:"kind"`
	SourceID              string  `json:"source_id"`
	State                 string  `json:"state"`
	Version               int64   `json:"version"`
	AttemptCount          int     `json:"attempt_count"`
	ActiveAttemptID       string  `json:"active_attempt_id,omitempty"`
	DecisionID            string  `json:"decision_id,omitempty"`
	BlockSource           string  `json:"block_source,omitempty"`
	Participant           string  `json:"participant,omitempty"`
	ReviewID              string  `json:"review_id,omitempty"`
	ReviewState           string  `json:"review_state,omitempty"`
	Revision              string  `json:"revision,omitempty"`
	EventID               string  `json:"event_id,omitempty"`
	EventSeq              int64   `json:"event_seq,omitempty"`
	EventCreatedAt        string  `json:"event_created_at,omitempty"`
	ClientRef             string  `json:"client_ref,omitempty"`
	LastFailureReason     string  `json:"last_failure_reason,omitempty"`
	UnknownReason         string  `json:"unknown_reason,omitempty"`
	Resolution            string  `json:"resolution,omitempty"`
	SupersededReason      string  `json:"superseded_reason,omitempty"`
	ReplacementCallbackID string  `json:"replacement_callback_id,omitempty"`
	CreatedAt             string  `json:"created_at"`
	UpdatedAt             string  `json:"updated_at"`
	LastAttemptAt         *string `json:"last_attempt_at"`
	AcceptedAt            *string `json:"accepted_at"`
	ProcessingConfirmedAt *string `json:"processing_confirmed_at"`
	RepliedAt             *string `json:"replied_at"`
	SupersededAt          *string `json:"superseded_at"`
	DismissedAt           *string `json:"dismissed_at"`
	ResolvedAt            *string `json:"resolved_at"`
}

// CallbackAttempt records one discrete client dispatch attempt for a callback.
type CallbackAttempt struct {
	ID             string  `json:"id"`
	CallbackID     string  `json:"callback_id"`
	BindingID      string  `json:"binding_id"`
	ConversationID string  `json:"conversation_id"`
	AttemptNumber  int     `json:"attempt_number"`
	ReceiverID     string  `json:"receiver_id,omitempty"`
	State          string  `json:"state"`
	ClientRef      string  `json:"client_ref,omitempty"`
	FailureReason  string  `json:"failure_reason,omitempty"`
	UnknownReason  string  `json:"unknown_reason,omitempty"`
	StartedAt      string  `json:"started_at"`
	FinishedAt     *string `json:"finished_at"`
	Resolution     string  `json:"resolution,omitempty"`
	ResolvedAt     *string `json:"resolved_at"`
}

// CallbackTiming exposes nullable elapsed millisecond durations between
// recorded lifecycle milestones so missing confirmations remain null, never 0.
type CallbackTiming struct {
	EventToSavedMs      *int64 `json:"event_to_saved_ms"`
	EventToAcceptedMs   *int64 `json:"event_to_accepted_ms"`
	EventToProcessingMs *int64 `json:"event_to_processing_ms"`
	EventToRepliedMs    *int64 `json:"event_to_replied_ms"`
	AcceptedToProcessMs *int64 `json:"accepted_to_processing_ms"`
	ProcessToRepliedMs  *int64 `json:"processing_to_replied_ms"`
	AcceptedToRepliedMs *int64 `json:"accepted_to_replied_ms"`
}

// RequestCallbackDetail returns one callback alongside bounded attempt history and computed timing.
type RequestCallbackDetail struct {
	Callback          RequestCallback   `json:"callback"`
	Attempts          []CallbackAttempt `json:"attempts"`
	NextAttemptsAfter int               `json:"next_attempts_after"`
	HasMoreAttempts   bool              `json:"has_more_attempts"`
	Timing            CallbackTiming    `json:"timing"`
}

// CallbackClaimResult returns the claimed callback and its newly created attempt.
type CallbackClaimResult struct {
	Callback RequestCallback `json:"callback"`
	Attempt  CallbackAttempt `json:"attempt"`
}

// ValidCallbackClient reports whether client is a supported initiator callback adapter.
func ValidCallbackClient(client string) bool {
	return client == CallbackClientCodex
}

// NormalizeCallbackConversationID validates and canonicalizes an external
// conversation/thread UUID (full 36-char hyphenated non-nil UUID, lowercase).
func NormalizeCallbackConversationID(raw string) (string, bool) {
	if len(raw) != 36 {
		return "", false
	}
	lower := strings.ToLower(raw)
	u, err := uuid.Parse(lower)
	if err != nil || u == uuid.Nil() || u.String() != lower {
		return "", false
	}
	return lower, true
}

// ValidCallbackKind reports whether kind is a supported attention callback event kind.
func ValidCallbackKind(kind string) bool {
	switch kind {
	case CallbackKindDecisionRequested,
		CallbackKindWorkBlocked,
		CallbackKindRequestCompleted:
		return true
	default:
		return false
	}
}

// ValidCallbackState reports whether state is a supported callback lifecycle state.
func ValidCallbackState(state string) bool {
	switch state {
	case CallbackStatePending,
		CallbackStateDispatching,
		CallbackStateUnknown,
		CallbackStateAccepted,
		CallbackStateProcessing,
		CallbackStateReplied,
		CallbackStateSuperseded,
		CallbackStateDismissed:
		return true
	default:
		return false
	}
}

// ValidCallbackAttemptOutcome reports whether outcome is valid when closing a dispatch attempt.
func ValidCallbackAttemptOutcome(outcome string) bool {
	switch outcome {
	case CallbackAttemptRetryableFailure,
		CallbackAttemptUnsupportedClient,
		CallbackAttemptUnknown,
		CallbackAttemptAccepted:
		return true
	default:
		return false
	}
}

// ValidCallbackFailureReason reports whether reason is valid for a retryable or unsupported failure.
func ValidCallbackFailureReason(reason string) bool {
	switch reason {
	case CallbackFailureSessionBusy,
		CallbackFailureSessionClosed,
		CallbackFailureSessionUnavailable,
		CallbackFailureClientUnavailable,
		CallbackFailureUnsupportedClient,
		CallbackFailureTemporaryError:
		return true
	default:
		return false
	}
}

// ValidCallbackUnknownReason reports whether reason is valid in a client-reported unknown outcome.
func ValidCallbackUnknownReason(reason string) bool {
	switch reason {
	case CallbackUnknownTimeout,
		CallbackUnknownInterrupted,
		CallbackUnknownAmbiguousResponse,
		CallbackUnknownTransportDisconnected:
		return true
	default:
		return false
	}
}

// ValidCallbackResolveAction reports whether action is valid on the resolve endpoint.
func ValidCallbackResolveAction(action string) bool {
	switch action {
	case CallbackResolveUnknown,
		CallbackResolvePending,
		CallbackResolveAccepted,
		CallbackResolveProcessing,
		CallbackResolveReplied,
		CallbackResolveDismissed:
		return true
	default:
		return false
	}
}

// ValidCallbackClientRef checks an optional opaque client-returned reference (e.g., turn ID):
// up to 128 printable ASCII non-whitespace bytes so prose or control chars never leak.
func ValidCallbackClientRef(ref string) bool {
	if ref == "" {
		return true
	}
	if len(ref) > 128 || !utf8.ValidString(ref) {
		return false
	}
	for i := range len(ref) {
		if ref[i] <= 0x20 || ref[i] >= 0x7f {
			return false
		}
	}
	return true
}

func elapsedNonNegMs(startRaw, endRaw string) *int64 {
	if startRaw == "" || endRaw == "" {
		return nil
	}
	start, err := time.Parse(time.RFC3339Nano, startRaw)
	if err != nil {
		return nil
	}
	end, err := time.Parse(time.RFC3339Nano, endRaw)
	if err != nil {
		return nil
	}
	delta := end.Sub(start)
	if delta < 0 {
		return nil
	}
	ms := delta.Milliseconds()
	return &ms
}

func ptrStrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ComputeCallbackTiming derives non-negative millisecond latency intervals
// from recorded timestamps on cb.
func ComputeCallbackTiming(cb RequestCallback) CallbackTiming {
	evAt := cb.EventCreatedAt
	accAt := ptrStrVal(cb.AcceptedAt)
	procAt := ptrStrVal(cb.ProcessingConfirmedAt)
	repAt := ptrStrVal(cb.RepliedAt)
	return CallbackTiming{
		EventToSavedMs:      elapsedNonNegMs(evAt, cb.CreatedAt),
		EventToAcceptedMs:   elapsedNonNegMs(evAt, accAt),
		EventToProcessingMs: elapsedNonNegMs(evAt, procAt),
		EventToRepliedMs:    elapsedNonNegMs(evAt, repAt),
		AcceptedToProcessMs: elapsedNonNegMs(accAt, procAt),
		ProcessToRepliedMs:  elapsedNonNegMs(procAt, repAt),
		AcceptedToRepliedMs: elapsedNonNegMs(accAt, repAt),
	}
}
