package domain

import (
	"strings"
	"unicode/utf8"
	"uuid"
)

const (
	NotificationClientAgterm   = "agterm"
	NotificationModeNotifyOnly = "notify_only"

	NotificationBindingActive  = "active"
	NotificationBindingRevoked = "revoked"

	NotificationKindDecisionRequested = "decision_requested"
	NotificationKindWorkBlocked       = "work_blocked"
	NotificationKindRequestCompleted  = "request_completed"

	NotificationStatePending    = "pending"
	NotificationStateDelivering = "delivering"
	NotificationStateUnknown    = "unknown"
	NotificationStateQueued     = "queued"
	NotificationStateConfirmed  = "confirmed"
	NotificationStateSuperseded = "superseded"
	NotificationStateDismissed  = "dismissed"

	NotificationAttemptDelivering       = "delivering"
	NotificationAttemptRetryableFailure = "retryable_failure"
	NotificationAttemptUnknown          = "unknown"
	NotificationAttemptQueued           = "queued"
	NotificationAttemptConfirmed        = "confirmed"

	NotificationFailureSessionBusy        = "session_busy"
	NotificationFailureSessionClosed      = "session_closed"
	NotificationFailureSessionUnavailable = "session_unavailable"
	NotificationFailureClientUnavailable  = "client_unavailable"
	NotificationFailureTemporaryError     = "temporary_error"

	NotificationUnknownTimeout              = "timeout"
	NotificationUnknownInterrupted          = "interrupted"
	NotificationUnknownAmbiguousExit        = "ambiguous_exit"
	NotificationUnknownReceiverDisconnected = "receiver_disconnected"
	NotificationUnknownDaemonRestart        = "daemon_restart"
	NotificationUnknownAbandonedAttempt     = "abandoned_attempt"

	NotificationResolveUnknown   = "unknown"
	NotificationResolvePending   = "pending"
	NotificationResolveQueued    = "queued"
	NotificationResolveConfirmed = "confirmed"
	NotificationResolveDismissed = "dismissed"

	NotificationSupersededDecisionAnswered = "decision_answered"
	NotificationSupersededBlockCleared     = "block_cleared"
	NotificationSupersededReviewSuperseded = "review_superseded"
	NotificationSupersededRequestClosed    = "request_closed"
	NotificationSupersededBindingRevoked   = "binding_revoked"
	NotificationSupersededBindingChanged   = "binding_changed"
	NotificationSupersededSourceInactive   = "source_inactive"
)

// NotificationBinding records an explicit owner-approved notify-only link from an
// autonomous request to one concrete external client session UUID.
type NotificationBinding struct {
	ID           string  `json:"id"`
	RequestID    string  `json:"request_id"`
	ProjectID    string  `json:"project_id"`
	Client       string  `json:"client"`
	SessionID    string  `json:"session_id"`
	DeliveryMode string  `json:"delivery_mode"`
	Status       string  `json:"status"`
	Version      int64   `json:"version"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
	RevokedAt    *string `json:"revoked_at"`
}

// RequestNotification tracks durable, deduplicated delivery state for one
// autonomous request lifecycle event toward an explicitly bound session.
type RequestNotification struct {
	Seq                       int64   `json:"seq"`
	ID                        string  `json:"id"`
	RequestID                 string  `json:"request_id"`
	ProjectID                 string  `json:"project_id"`
	BindingID                 string  `json:"binding_id"`
	BindingVersion            int64   `json:"binding_version"`
	Client                    string  `json:"client"`
	SessionID                 string  `json:"session_id"`
	DeliveryMode              string  `json:"delivery_mode"`
	Kind                      string  `json:"kind"`
	SourceID                  string  `json:"source_id"`
	State                     string  `json:"state"`
	Version                   int64   `json:"version"`
	AttemptCount              int     `json:"attempt_count"`
	ActiveAttemptID           string  `json:"active_attempt_id,omitempty"`
	DecisionID                string  `json:"decision_id,omitempty"`
	BlockSource               string  `json:"block_source,omitempty"`
	Participant               string  `json:"participant,omitempty"`
	ReviewID                  string  `json:"review_id,omitempty"`
	ReviewState               string  `json:"review_state,omitempty"`
	Revision                  string  `json:"revision,omitempty"`
	EventID                   string  `json:"event_id,omitempty"`
	LastFailureReason         string  `json:"last_failure_reason,omitempty"`
	UnknownReason             string  `json:"unknown_reason,omitempty"`
	ConfirmedBy               string  `json:"confirmed_by,omitempty"`
	Resolution                string  `json:"resolution,omitempty"`
	SupersededReason          string  `json:"superseded_reason,omitempty"`
	ReplacementNotificationID string  `json:"replacement_notification_id,omitempty"`
	CreatedAt                 string  `json:"created_at"`
	UpdatedAt                 string  `json:"updated_at"`
	LastAttemptAt             *string `json:"last_attempt_at"`
	QueuedAt                  *string `json:"queued_at"`
	ConfirmedAt               *string `json:"confirmed_at"`
	SupersededAt              *string `json:"superseded_at"`
	DismissedAt               *string `json:"dismissed_at"`
	ResolvedAt                *string `json:"resolved_at"`
}

// NotificationAttempt records one discrete delivery attempt against a binding.
type NotificationAttempt struct {
	ID             string  `json:"id"`
	NotificationID string  `json:"notification_id"`
	BindingID      string  `json:"binding_id"`
	SessionID      string  `json:"session_id"`
	AttemptNumber  int     `json:"attempt_number"`
	ReceiverID     string  `json:"receiver_id,omitempty"`
	State          string  `json:"state"`
	FailureReason  string  `json:"failure_reason,omitempty"`
	UnknownReason  string  `json:"unknown_reason,omitempty"`
	StartedAt      string  `json:"started_at"`
	FinishedAt     *string `json:"finished_at"`
	Resolution     string  `json:"resolution,omitempty"`
	ResolvedAt     *string `json:"resolved_at"`
}

// RequestNotificationDetail returns one notification alongside a bounded page of its attempt history.
type RequestNotificationDetail struct {
	Notification      RequestNotification   `json:"notification"`
	Attempts          []NotificationAttempt `json:"attempts"`
	NextAttemptsAfter int                   `json:"next_attempts_after"`
	HasMoreAttempts   bool                  `json:"has_more_attempts"`
}

// NotificationClaimResult returns the claimed notification and its newly created attempt.
type NotificationClaimResult struct {
	Notification RequestNotification `json:"notification"`
	Attempt      NotificationAttempt `json:"attempt"`
}

// ValidNotificationClient reports whether client is a supported external notification target.
func ValidNotificationClient(client string) bool {
	return client == NotificationClientAgterm
}

// NormalizeNotificationSessionID validates and canonicalizes an external client
// session UUID (full 36-char hyphenated non-nil UUID, case-insensitive -> lowercase).
func NormalizeNotificationSessionID(raw string) (string, bool) {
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

// ValidNotificationKind reports whether kind is a supported notification event kind.
func ValidNotificationKind(kind string) bool {
	switch kind {
	case NotificationKindDecisionRequested,
		NotificationKindWorkBlocked,
		NotificationKindRequestCompleted:
		return true
	default:
		return false
	}
}

// ValidNotificationState reports whether state is a supported notification delivery state.
func ValidNotificationState(state string) bool {
	switch state {
	case NotificationStatePending,
		NotificationStateDelivering,
		NotificationStateUnknown,
		NotificationStateQueued,
		NotificationStateConfirmed,
		NotificationStateSuperseded,
		NotificationStateDismissed:
		return true
	default:
		return false
	}
}

// ValidNotificationAttemptOutcome reports whether outcome is valid when closing an attempt.
func ValidNotificationAttemptOutcome(outcome string) bool {
	switch outcome {
	case NotificationAttemptRetryableFailure,
		NotificationAttemptUnknown,
		NotificationAttemptQueued,
		NotificationAttemptConfirmed:
		return true
	default:
		return false
	}
}

// ValidNotificationFailureReason reports whether reason is valid for a retryable failure.
func ValidNotificationFailureReason(reason string) bool {
	switch reason {
	case NotificationFailureSessionBusy,
		NotificationFailureSessionClosed,
		NotificationFailureSessionUnavailable,
		NotificationFailureClientUnavailable,
		NotificationFailureTemporaryError:
		return true
	default:
		return false
	}
}

// ValidNotificationUnknownReason reports whether reason is valid in a client-reported unknown outcome.
func ValidNotificationUnknownReason(reason string) bool {
	switch reason {
	case NotificationUnknownTimeout,
		NotificationUnknownInterrupted,
		NotificationUnknownAmbiguousExit,
		NotificationUnknownReceiverDisconnected:
		return true
	default:
		return false
	}
}

// ValidNotificationResolveAction reports whether action is valid on the resolve endpoint.
func ValidNotificationResolveAction(action string) bool {
	switch action {
	case NotificationResolveUnknown,
		NotificationResolvePending,
		NotificationResolveQueued,
		NotificationResolveConfirmed,
		NotificationResolveDismissed:
		return true
	default:
		return false
	}
}

// ValidReceiverID checks an optional receiver identifier token (no control chars, <= 128 bytes).
func ValidReceiverID(id string) bool {
	if id == "" {
		return true
	}
	if len(id) > 128 || !utf8.ValidString(id) {
		return false
	}
	for i := range len(id) {
		if id[i] < 0x20 || id[i] == 0x7f {
			return false
		}
	}
	return true
}
