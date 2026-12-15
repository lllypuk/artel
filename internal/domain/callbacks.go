package domain

import (
	"errors"
	"maps"
	"slices"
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
// request to one concrete external initiator dialogue address validated by the
// registered callback client.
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

const (
	maxCallbackClientNameLen     = 64
	maxCallbackConversationIDLen = 256
)

// CallbackClientSpec defines the identity and external conversation address
// validation/normalization contract for one registered initiator callback client.
type CallbackClientSpec struct {
	Name                    string
	NormalizeConversationID func(raw string) (string, bool)
}

// CallbackClientRegistry is an immutable registry of supported initiator
// callback clients and their client-specific conversation address rules.
type CallbackClientRegistry struct {
	specs map[string]CallbackClientSpec
	names []string
}

// ValidCallbackClientName reports whether name follows the canonical client
// identifier grammar (^[a-z][a-z0-9_-]{0,63}$).
func ValidCallbackClientName(name string) bool {
	if len(name) == 0 || len(name) > maxCallbackClientNameLen {
		return false
	}
	if name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ValidCallbackConversationID enforces universal syntactic safety bounds on any
// external conversation address: non-empty, up to 256 bytes, printable ASCII
// without whitespace or control characters (0x21..0x7e).
func ValidCallbackConversationID(raw string) bool {
	if len(raw) == 0 || len(raw) > maxCallbackConversationIDLen || !utf8.ValidString(raw) {
		return false
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return false
		}
	}
	return true
}

// NormalizeCodexConversationID validates and canonicalizes a Codex external
// conversation/thread UUID (full 36-char hyphenated non-nil UUID, lowercase).
func NormalizeCodexConversationID(raw string) (string, bool) {
	if !ValidCallbackConversationID(raw) || len(raw) != 36 {
		return "", false
	}
	lower := strings.ToLower(raw)
	u, err := uuid.Parse(lower)
	if err != nil || u == uuid.Nil() || u.String() != lower {
		return "", false
	}
	return lower, true
}

// NewCallbackClientRegistry validates and constructs an immutable callback client registry.
func NewCallbackClientRegistry(specs ...CallbackClientSpec) (*CallbackClientRegistry, error) {
	reg := &CallbackClientRegistry{
		specs: make(map[string]CallbackClientSpec, len(specs)),
		names: make([]string, 0, len(specs)),
	}
	for _, spec := range specs {
		if !ValidCallbackClientName(spec.Name) {
			return nil, errors.New("invalid callback client name")
		}
		if spec.NormalizeConversationID == nil {
			return nil, errors.New("callback client conversation normalizer required")
		}
		if _, dup := reg.specs[spec.Name]; dup {
			return nil, errors.New("duplicate callback client registration")
		}
		reg.specs[spec.Name] = spec
		reg.names = append(reg.names, spec.Name)
	}
	slices.Sort(reg.names)
	return reg, nil
}

var defaultCallbackClients = mustNewDefaultCallbackClientRegistry()

func mustNewDefaultCallbackClientRegistry() *CallbackClientRegistry {
	reg, err := NewCallbackClientRegistry(CallbackClientSpec{
		Name:                    CallbackClientCodex,
		NormalizeConversationID: NormalizeCodexConversationID,
	})
	if err != nil {
		panic(err)
	}
	return reg
}

// DefaultCallbackClientRegistry returns the immutable production registry of
// supported initiator callback clients (currently only "codex").
func DefaultCallbackClientRegistry() *CallbackClientRegistry {
	return defaultCallbackClients
}

func (r *CallbackClientRegistry) effective() *CallbackClientRegistry {
	if r == nil {
		return defaultCallbackClients
	}
	return r
}

// With returns a new immutable registry containing all clients in r plus specs.
func (r *CallbackClientRegistry) With(specs ...CallbackClientSpec) (*CallbackClientRegistry, error) {
	base := r.effective()
	combined := make([]CallbackClientSpec, 0, len(base.specs)+len(specs))
	for spec := range maps.Values(base.specs) {
		combined = append(combined, spec)
	}
	combined = append(combined, specs...)
	return NewCallbackClientRegistry(combined...)
}

// Lookup returns the client specification registered for client, if any.
func (r *CallbackClientRegistry) Lookup(client string) (CallbackClientSpec, bool) {
	spec, ok := r.effective().specs[client]
	return spec, ok
}

// Supports reports whether client is registered in r.
func (r *CallbackClientRegistry) Supports(client string) bool {
	_, ok := r.Lookup(client)
	return ok
}

// Clients returns a sorted copy of registered client identifiers.
func (r *CallbackClientRegistry) Clients() []string {
	return slices.Clone(r.effective().names)
}

// NormalizeConversationID validates universal safety bounds on raw (printable
// non-whitespace ASCII, 1..256 bytes) before invoking the client normalizer,
// then enforces universal safety and idempotency on the normalized result.
func (r *CallbackClientRegistry) NormalizeConversationID(client, raw string) (string, bool) {
	spec, ok := r.Lookup(client)
	if !ok {
		return "", false
	}
	if !ValidCallbackConversationID(raw) {
		return "", false
	}
	norm, ok := spec.NormalizeConversationID(raw)
	if !ok || !ValidCallbackConversationID(norm) {
		return "", false
	}
	again, ok := spec.NormalizeConversationID(norm)
	if !ok || again != norm {
		return "", false
	}
	return norm, true
}

// IsCanonicalConversationID reports whether client is registered and raw is
// already in canonical normalized form for that client.
func (r *CallbackClientRegistry) IsCanonicalConversationID(client, raw string) bool {
	norm, ok := r.NormalizeConversationID(client, raw)
	return ok && norm == raw
}

// ValidCallbackClient reports whether client is in the default production callback registry.
func ValidCallbackClient(client string) bool {
	return defaultCallbackClients.Supports(client)
}

// NormalizeCallbackConversationID validates and canonicalizes an external
// conversation address using the default production callback client registry.
func NormalizeCallbackConversationID(client, raw string) (string, bool) {
	return defaultCallbackClients.NormalizeConversationID(client, raw)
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
