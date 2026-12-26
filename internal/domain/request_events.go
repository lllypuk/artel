package domain

import (
	"encoding/hex"
	"strings"
	"time"
	"uuid"
)

const (
	RequestEventDecisionRequested = "decision_requested"
	RequestEventDecisionAnswered  = "decision_answered"
	RequestEventWorkBlocked       = "work_blocked"
	RequestEventRequestCompleted  = "request_completed"
	RequestEventClosedExternal    = "request_closed_external"
	RequestEventCardDone          = "card_done"

	RequestBlockSourceACP             = "acp"
	RequestBlockSourceReview          = "review"
	RequestBlockSourceAcceptanceCheck = "acceptance_check"
)

// RequestEvent represents a durable, replayable, privacy-safe lifecycle event
// emitted atomically with autonomous work request mutations.
type RequestEvent struct {
	EventID     string `json:"event_id"`
	Seq         int64  `json:"seq"`
	InstanceID  string `json:"instance_id"`
	Kind        string `json:"kind"`
	RequestID   string `json:"request_id"`
	ProjectID   string `json:"project_id"`
	OccurredAt  string `json:"occurred_at"`
	DecisionID  string `json:"decision_id,omitempty"`
	CardID      string `json:"card_id,omitempty"`
	CardVersion int64  `json:"card_version,omitempty"`
	Revision    string `json:"revision,omitempty"`
	BlockSource string `json:"block_source,omitempty"`
	Participant string `json:"participant,omitempty"`
	ReviewID    string `json:"review_id,omitempty"`
	ReviewState string `json:"review_state,omitempty"`
	CheckRunID  string `json:"check_run_id,omitempty"`
	CheckState  string `json:"check_state,omitempty"`
}

// ValidRequestEventKind reports whether kind is a supported autonomous request event kind.
func ValidRequestEventKind(kind string) bool {
	switch kind {
	case RequestEventDecisionRequested,
		RequestEventDecisionAnswered,
		RequestEventWorkBlocked,
		RequestEventRequestCompleted,
		RequestEventClosedExternal,
		RequestEventCardDone:
		return true
	default:
		return false
	}
}

// ValidRequestBlockReviewState reports whether state is a valid review block state.
func ValidRequestBlockReviewState(state string) bool {
	switch RequestReviewState(state) {
	case RequestReviewFailed,
		RequestReviewDegraded,
		RequestReviewError,
		RequestReviewInterrupted:
		return true
	default:
		return false
	}
}

// ValidRequestBlockCheckState reports whether state is a valid acceptance check block state.
func ValidRequestBlockCheckState(state string) bool {
	return AcceptanceCheckRunState(state).IsBlocking()
}

func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

func isCanonicalRevision(s string) bool {
	if (len(s) != 40 && len(s) != 64) || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// Validate checks that the event contains canonical identifiers, a valid
// timestamp, and strictly only the typed metadata allowed for its kind.
func (e RequestEvent) Validate() error {
	if err := e.validateEnvelope(); err != nil {
		return err
	}
	switch e.Kind {
	case RequestEventDecisionRequested, RequestEventDecisionAnswered:
		return e.validateDecision()
	case RequestEventCardDone:
		return e.validateCardDone()
	case RequestEventRequestCompleted:
		return e.validateCompleted()
	case RequestEventClosedExternal:
		if e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" ||
			e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" ||
			e.CheckRunID != "" || e.CheckState != "" {
			return Invalid("invalid request_closed_external event metadata")
		}
		return nil
	case RequestEventWorkBlocked:
		return e.validateBlocked()
	default:
		return Invalid("unsupported request event kind")
	}
}

func (e RequestEvent) validateEnvelope() error {
	if !isCanonicalUUID(e.EventID) || !isCanonicalUUID(e.InstanceID) {
		return Invalid("canonical event and instance identifiers required")
	}
	if !isCanonicalUUID(e.RequestID) || !isCanonicalUUID(e.ProjectID) {
		return Invalid("canonical request and project identifiers required")
	}
	if e.Seq < 1 {
		return Invalid("positive event sequence required")
	}
	if _, err := time.Parse(time.RFC3339Nano, e.OccurredAt); err != nil {
		return Invalid("canonical event timestamp required")
	}
	return nil
}

func (e RequestEvent) validateDecision() error {
	if !isCanonicalUUID(e.DecisionID) || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" {
		return Invalid("invalid decision event metadata")
	}
	if e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" {
		return Invalid("invalid decision event metadata")
	}
	return nil
}

func (e RequestEvent) validateCardDone() error {
	if !isCanonicalUUID(e.CardID) || e.CardVersion < 1 || !isCanonicalRevision(e.Revision) {
		return Invalid("invalid card_done event metadata")
	}
	if e.DecisionID != "" || e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" {
		return Invalid("invalid card_done event metadata")
	}
	return nil
}

func (e RequestEvent) validateCompleted() error {
	if !isCanonicalRevision(e.Revision) || e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 {
		return Invalid("invalid request_completed event metadata")
	}
	if e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" {
		return Invalid("invalid request_completed event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlocked() error {
	if e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" {
		return Invalid("invalid work_blocked event metadata")
	}
	switch e.BlockSource {
	case RequestBlockSourceACP:
		return e.validateBlockedACP()
	case RequestBlockSourceReview:
		return e.validateBlockedReview()
	case RequestBlockSourceAcceptanceCheck:
		return e.validateBlockedAcceptanceCheck()
	default:
		return Invalid("invalid work_blocked block_source")
	}
}

func (e RequestEvent) validateBlockedACP() error {
	if e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" || (e.Participant != Coordinator && !isCanonicalUUID(e.Participant)) {
		return Invalid("invalid acp work_blocked event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlockedReview() error {
	if e.CheckRunID != "" || e.CheckState != "" || !isCanonicalUUID(e.ReviewID) || !ValidRequestBlockReviewState(e.ReviewState) || (e.Participant != "" && e.Participant != Coordinator) {
		return Invalid("invalid review work_blocked event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlockedAcceptanceCheck() error {
	if e.ReviewID != "" || e.ReviewState != "" || !isCanonicalUUID(e.CheckRunID) || !ValidRequestBlockCheckState(e.CheckState) || (e.Participant != "" && e.Participant != Coordinator) {
		return Invalid("invalid acceptance_check work_blocked event metadata")
	}
	return nil
}
