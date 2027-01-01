package domain

import (
	"encoding/hex"
	"strings"
	"time"
	"uuid"
)

const (
	RequestEventDecisionRequested     = "decision_requested"
	RequestEventDecisionAnswered      = "decision_answered"
	RequestEventWorkBlocked           = "work_blocked"
	RequestEventRequestCompleted      = "request_completed"
	RequestEventClosedExternal        = "request_closed_external"
	RequestEventCardDone              = "card_done"
	RequestEventPlanProposalReady     = "plan_proposal_ready"
	RequestEventPlanApproved          = "plan_approved"
	RequestEventPlanRevisionRequested = "plan_revision_requested"
	RequestEventPlanRejected          = "plan_rejected"
	RequestEventPlanResearchBlocked   = "plan_research_blocked"
	RequestEventReviewCandidateReady  = "review_candidate_ready"
	RequestEventCardResultAccepted    = "card_result_accepted"
	RequestEventCardDeliveryUpdated   = "card_delivery_updated"

	RequestBlockSourceACP             = "acp"
	RequestBlockSourceReview          = "review"
	RequestBlockSourceAcceptanceCheck = "acceptance_check"

	RequestBlockReasonReviewRoundLimit = "review_round_limit_reached"

	EventDeliveryStateUnconfirmed = "unconfirmed"
	EventDeliveryStateConfirmed   = "confirmed"
	EventDeliveryStateAll         = "all"
)

// RequestEventDelivery pairs one durable autonomous request event with an
// explicit per-consumer external delivery confirmation state, keeping internal
// event recording strictly separate from initiator-confirmed delivery.
type RequestEventDelivery struct {
	RequestEvent
	DeliveryKey   string  `json:"delivery_key"`
	Consumer      string  `json:"consumer"`
	DeliveryState string  `json:"delivery_state"`
	ConfirmedAt   *string `json:"confirmed_at"`
	DeliveryRef   string  `json:"delivery_ref,omitempty"`
	DeliveryLagMs *int64  `json:"delivery_lag_ms"`
}

// EventDeliveryConfirmation is returned when an initiator confirms external
// delivery of one durable event identified by (instance_id, event_id).
type EventDeliveryConfirmation struct {
	Delivery         RequestEventDelivery `json:"delivery"`
	AlreadyConfirmed bool                 `json:"already_confirmed"`
}

// ValidEventConsumer reports whether name is a canonical privacy-safe
// initiator/consumer identifier (^[a-z][a-z0-9._-]{0,63}$).
func ValidEventConsumer(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	if name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// ValidEventDeliveryState reports whether state is a supported delivery filter.
func ValidEventDeliveryState(state string) bool {
	switch state {
	case EventDeliveryStateUnconfirmed, EventDeliveryStateConfirmed, EventDeliveryStateAll:
		return true
	default:
		return false
	}
}

// RequestEventDeliveryKey constructs the canonical deduplication key tying an
// event to its database instance identity.
func RequestEventDeliveryKey(instanceID, eventID string) string {
	return instanceID + ":" + eventID
}

// ComputeEventDeliveryLagMs returns the non-negative millisecond interval from
// event recording to initiator delivery confirmation, or nil when unconfirmed.
func ComputeEventDeliveryLagMs(occurredAt string, confirmedAt *string) *int64 {
	if confirmedAt == nil {
		return nil
	}
	return elapsedNonNegMs(occurredAt, *confirmedAt)
}

// RequestEvent represents a durable, replayable, privacy-safe lifecycle event
// emitted atomically with autonomous work request mutations.
type RequestEvent struct {
	EventID            string   `json:"event_id"`
	Seq                int64    `json:"seq"`
	InstanceID         string   `json:"instance_id"`
	Kind               string   `json:"kind"`
	RequestID          string   `json:"request_id"`
	ProjectID          string   `json:"project_id"`
	OccurredAt         string   `json:"occurred_at"`
	DecisionID         string   `json:"decision_id,omitempty"`
	CardID             string   `json:"card_id,omitempty"`
	CardVersion        int64    `json:"card_version,omitempty"`
	CardVersions       []string `json:"card_versions,omitempty"`
	ResultVersion      int64    `json:"result_version,omitempty"`
	DeliverableKind    string   `json:"deliverable_kind,omitempty"`
	DeliveryTarget     string   `json:"delivery_target,omitempty"`
	PublicationState   string   `json:"publication_state,omitempty"`
	ArtifactID         string   `json:"artifact_id,omitempty"`
	ArtifactDigest     string   `json:"artifact_digest,omitempty"`
	Revision           string   `json:"revision,omitempty"`
	BlockSource        string   `json:"block_source,omitempty"`
	Participant        string   `json:"participant,omitempty"`
	ReviewID           string   `json:"review_id,omitempty"`
	ReviewState        string   `json:"review_state,omitempty"`
	ConsumedRounds     int      `json:"consumed_rounds,omitempty"`
	EffectiveMaxRounds int      `json:"effective_max_rounds,omitempty"`
	CheckRunID         string   `json:"check_run_id,omitempty"`
	CheckState         string   `json:"check_state,omitempty"`
	ProposalVersion    int64    `json:"proposal_version,omitempty"`
	ReasonCode         string   `json:"reason_code,omitempty"`
}

// ValidRequestEventKind reports whether kind is a supported autonomous request event kind.
func ValidRequestEventKind(kind string) bool {
	switch kind {
	case RequestEventDecisionRequested,
		RequestEventDecisionAnswered,
		RequestEventWorkBlocked,
		RequestEventRequestCompleted,
		RequestEventClosedExternal,
		RequestEventCardDone,
		RequestEventPlanProposalReady,
		RequestEventPlanApproved,
		RequestEventPlanRevisionRequested,
		RequestEventPlanRejected,
		RequestEventPlanResearchBlocked,
		RequestEventReviewCandidateReady,
		RequestEventCardResultAccepted,
		RequestEventCardDeliveryUpdated:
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

func isCanonicalSHA256(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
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
	case RequestEventCardResultAccepted:
		return e.validateCardResultAccepted()
	case RequestEventCardDeliveryUpdated:
		return e.validateCardDeliveryUpdated()
	case RequestEventRequestCompleted:
		return e.validateCompleted()
	case RequestEventClosedExternal:
		return e.validateClosedExternal()
	case RequestEventPlanProposalReady, RequestEventPlanApproved, RequestEventPlanRevisionRequested, RequestEventPlanRejected:
		return e.validatePlanProposalEvent()
	case RequestEventPlanResearchBlocked:
		return e.validatePlanResearchBlockedEvent()
	case RequestEventWorkBlocked:
		return e.validateBlocked()
	case RequestEventReviewCandidateReady:
		return e.validateReviewCandidateReady()
	default:
		return Invalid("unsupported request event kind")
	}
}

func (e RequestEvent) hasCandidateReadyMetadata() bool {
	return len(e.CardVersions) > 0 || e.ConsumedRounds != 0 || e.EffectiveMaxRounds != 0
}

func (e RequestEvent) hasTaskResultMetadata() bool {
	return e.ResultVersion != 0 || e.DeliverableKind != "" || e.DeliveryTarget != "" ||
		e.PublicationState != "" || e.ArtifactID != "" || e.ArtifactDigest != ""
}

func (e RequestEvent) validateClosedExternal() error {
	if e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" ||
		e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" ||
		e.CheckRunID != "" || e.CheckState != "" || e.ProposalVersion != 0 || e.ReasonCode != "" ||
		e.hasCandidateReadyMetadata() || e.hasTaskResultMetadata() {
		return Invalid("invalid request_closed_external event metadata")
	}
	return nil
}

func (e RequestEvent) validateReviewCandidateReady() error {
	if !isCanonicalRevision(e.Revision) || len(e.CardVersions) == 0 ||
		!isCanonicalUUID(e.ReviewID) || e.ConsumedRounds < 1 || e.EffectiveMaxRounds < 1 {
		return Invalid("invalid review_candidate_ready event metadata")
	}
	if e.hasDisallowedCandidateReadyFields() {
		return Invalid("invalid review_candidate_ready event metadata")
	}
	for _, ref := range e.CardVersions {
		if !validCardVersionRef(ref) {
			return Invalid("invalid review_candidate_ready card_versions metadata")
		}
	}
	return nil
}

func (e RequestEvent) hasDisallowedCandidateReadyFields() bool {
	if e.CardID != "" && !isCanonicalUUID(e.CardID) {
		return true
	}
	if e.ResultVersion < 0 || (e.ResultVersion > 0 && e.CardID == "") {
		return true
	}
	return e.DecisionID != "" || e.CardVersion != 0 ||
		e.BlockSource != "" || e.Participant != "" || e.ReviewState != "" ||
		e.CheckRunID != "" || e.CheckState != "" || e.ProposalVersion != 0 || e.ReasonCode != "" ||
		e.DeliverableKind != "" || e.DeliveryTarget != "" || e.PublicationState != "" ||
		e.ArtifactID != "" || e.ArtifactDigest != ""
}

func validCardVersionRef(ref string) bool {
	cardID, ver, ok := strings.Cut(ref, "@")
	if !ok || !isCanonicalUUID(cardID) || len(ver) == 0 {
		return false
	}
	for i := range len(ver) {
		if ver[i] < '0' || ver[i] > '9' {
			return false
		}
	}
	return true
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
	if !isCanonicalUUID(e.DecisionID) || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" || e.ProposalVersion != 0 || e.ReasonCode != "" || e.hasCandidateReadyMetadata() || e.hasTaskResultMetadata() {
		return Invalid("invalid decision event metadata")
	}
	if e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" {
		return Invalid("invalid decision event metadata")
	}
	return nil
}

func (e RequestEvent) hasNonCardLifecycleFields() bool {
	return e.DecisionID != "" || e.BlockSource != "" || e.Participant != "" ||
		e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" ||
		e.ProposalVersion != 0 || e.ReasonCode != "" || e.hasCandidateReadyMetadata()
}

func (e RequestEvent) validDeliverableRef(kind string) bool {
	if kind == DeliverableKindArtifact {
		return e.Revision == "" && e.ArtifactID != "" && isCanonicalSHA256(e.ArtifactDigest)
	}
	return isCanonicalRevision(e.Revision) && e.ArtifactID == "" && e.ArtifactDigest == ""
}

func (e RequestEvent) validateCardDone() error {
	validRef := e.validDeliverableRef(DeliverableKindGit) || e.validDeliverableRef(DeliverableKindArtifact)
	if !isCanonicalUUID(e.CardID) || e.CardVersion < 1 || !validRef ||
		e.DeliverableKind != "" || e.DeliveryTarget != "" || e.PublicationState != "" ||
		e.hasNonCardLifecycleFields() {
		return Invalid("invalid card_done event metadata")
	}
	return nil
}

func (e RequestEvent) validateCardResultAccepted() error {
	if !isCanonicalUUID(e.CardID) || e.CardVersion < 1 || e.ResultVersion < 1 ||
		e.DeliverableKind == "" || !ValidDeliverableKind(e.DeliverableKind) ||
		e.DeliveryTarget == "" || !ValidDeliveryTarget(e.DeliveryTarget) ||
		!ValidCardPublicationState(e.PublicationState) ||
		!e.validDeliverableRef(e.DeliverableKind) || e.hasNonCardLifecycleFields() {
		return Invalid("invalid card_result_accepted event metadata")
	}
	return nil
}

func (e RequestEvent) validateCardDeliveryUpdated() error {
	if !isCanonicalUUID(e.CardID) || e.ResultVersion < 1 || !ValidCardPublicationState(e.PublicationState) {
		return Invalid("invalid card_delivery_updated event metadata")
	}
	if e.Revision != "" && !isCanonicalRevision(e.Revision) {
		return Invalid("invalid card_delivery_updated revision")
	}
	if e.DecisionID != "" || e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" ||
		e.CheckRunID != "" || e.CheckState != "" || e.ProposalVersion != 0 || e.ReasonCode != "" || e.hasCandidateReadyMetadata() ||
		e.ArtifactID != "" || e.ArtifactDigest != "" {
		return Invalid("invalid card_delivery_updated event metadata")
	}
	return nil
}

func (e RequestEvent) validateCompleted() error {
	if (e.Revision != "" && !isCanonicalRevision(e.Revision)) || e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 || e.ProposalVersion != 0 || e.ReasonCode != "" || e.hasCandidateReadyMetadata() || e.hasTaskResultMetadata() {
		return Invalid("invalid request_completed event metadata")
	}
	if e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" {
		return Invalid("invalid request_completed event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlocked() error {
	if e.CardID != "" && !isCanonicalUUID(e.CardID) {
		return Invalid("invalid work_blocked card_id")
	}
	if e.ResultVersion < 0 || (e.ResultVersion > 0 && e.CardID == "") {
		return Invalid("invalid work_blocked result_version")
	}
	if e.DecisionID != "" || e.CardVersion != 0 || e.Revision != "" || e.ProposalVersion != 0 || e.hasCandidateReadyMetadata() ||
		e.DeliverableKind != "" || e.DeliveryTarget != "" || e.PublicationState != "" || e.ArtifactID != "" || e.ArtifactDigest != "" {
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
	if e.ReasonCode != "" && e.ReasonCode != RequestBlockReasonReviewRoundLimit {
		return Invalid("invalid acp work_blocked event metadata")
	}
	if e.ReviewID != "" || e.ReviewState != "" || e.CheckRunID != "" || e.CheckState != "" || (e.Participant != Coordinator && !isCanonicalUUID(e.Participant)) {
		return Invalid("invalid acp work_blocked event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlockedReview() error {
	if e.ReasonCode != "" || e.CheckRunID != "" || e.CheckState != "" || !isCanonicalUUID(e.ReviewID) || !ValidRequestBlockReviewState(e.ReviewState) || (e.Participant != "" && e.Participant != Coordinator && !isCanonicalUUID(e.Participant)) {
		return Invalid("invalid review work_blocked event metadata")
	}
	return nil
}

func (e RequestEvent) validateBlockedAcceptanceCheck() error {
	if e.ReasonCode != "" || e.ReviewID != "" || e.ReviewState != "" || !isCanonicalUUID(e.CheckRunID) || !ValidRequestBlockCheckState(e.CheckState) || (e.Participant != "" && e.Participant != Coordinator && !isCanonicalUUID(e.Participant)) {
		return Invalid("invalid acceptance_check work_blocked event metadata")
	}
	return nil
}

func (e RequestEvent) hasNonPlanMetadata() bool {
	return e.DecisionID != "" || e.CardID != "" || e.CardVersion != 0 || e.Revision != "" ||
		e.BlockSource != "" || e.Participant != "" || e.ReviewID != "" || e.ReviewState != "" ||
		e.CheckRunID != "" || e.CheckState != "" || e.hasCandidateReadyMetadata() || e.hasTaskResultMetadata()
}

func (e RequestEvent) validatePlanProposalEvent() error {
	minVersion := int64(1)
	if e.Kind == RequestEventPlanRejected {
		minVersion = 0
	}
	if e.hasNonPlanMetadata() || e.ProposalVersion < minVersion || e.ReasonCode != "" {
		return Invalid("invalid plan approval event metadata")
	}
	return nil
}

func (e RequestEvent) validatePlanResearchBlockedEvent() error {
	if e.hasNonPlanMetadata() || e.ProposalVersion != 0 || strings.TrimSpace(e.ReasonCode) == "" {
		return Invalid("invalid plan_research_blocked event metadata")
	}
	return nil
}
