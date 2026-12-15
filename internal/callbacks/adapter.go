// Package callbacks implements the client-agnostic post-turn initiator callback
// contract, fixed privacy-safe service payloads, the Codex App Server Unix
// WebSocket adapter, owner detail inspection, recovery guidance, and the
// long-lived SSE + reconcile callback receiver.
package callbacks

import (
	"context"
	"errors"

	"github.com/lllypuk/artel/internal/store"
)

// ErrUnsupportedClient indicates the target client or endpoint does not support
// the required post-turn callback protocol.
var ErrUnsupportedClient = errors.New("callback client or endpoint is unsupported")

// CapabilityReport captures the result of checking client support on connect.
type CapabilityReport struct {
	Client         string `json:"client"`
	ConversationID string `json:"conversation_id,omitempty"`
	Supported      bool   `json:"supported"`
	Reason         string `json:"reason,omitempty"`
	Diagnostic     string `json:"diagnostic,omitempty"`
	TargetState    string `json:"target_state,omitempty"`
}

// DispatchResult captures the strictly classified outcome of one callback
// dispatch attempt toward an external initiator client.
type DispatchResult struct {
	Outcome       string
	ClientRef     string
	FailureReason string
	UnknownReason string
	Diagnostic    string
}

// AttemptInput converts r into the HTTP/store payload for recording an attempt outcome.
func (r DispatchResult) AttemptInput() store.RecordCallbackAttemptInput {
	return store.RecordCallbackAttemptInput{
		Outcome:       r.Outcome,
		ClientRef:     r.ClientRef,
		FailureReason: r.FailureReason,
		UnknownReason: r.UnknownReason,
	}
}

// PreSendGuard verifies immediately before an adapter performs the irreversible
// external launch (such as Codex turn/start) that the claimed callback attempt,
// binding, and underlying source are still active and authorized. Returning a
// non-nil error MUST abort the launch without writing or sending the external turn.
type PreSendGuard func(ctx context.Context) error

// Adapter is the client-agnostic initiator callback transport interface.
// CodexAppServerAdapter is the first concrete implementation.
type Adapter interface {
	Client() string
	Check(ctx context.Context, conversationID string) CapabilityReport
	Dispatch(ctx context.Context, conversationID, payload string, beforeSend PreSendGuard) DispatchResult
}
