package domain

import (
	"strings"
	"time"
	"unicode/utf8"
)

type FlowBoundary string

const (
	FlowBoundaryLocalAcceptance FlowBoundary = "local_acceptance"
	FlowBoundaryTargetBranch    FlowBoundary = "target_branch"
)

func ValidFlowBoundary(b FlowBoundary) bool {
	return b == FlowBoundaryLocalAcceptance || b == FlowBoundaryTargetBranch
}

type FlowOutcome string

const (
	FlowOutcomeOpen      FlowOutcome = ""
	FlowOutcomeDelivered FlowOutcome = "delivered"
	FlowOutcomeCancelled FlowOutcome = "cancelled"
)

type FlowDeliverySource string

const (
	FlowDeliverySourceNone                 FlowDeliverySource = ""
	FlowDeliverySourceLocalClose           FlowDeliverySource = "local_close"
	FlowDeliverySourceOwnerConfirmDone     FlowDeliverySource = "owner_confirm_done"
	FlowDeliverySourceOwnerConfirmExternal FlowDeliverySource = "owner_confirm_external"
)

type FlowCheckKind string

const (
	FlowCheckKindPreMR FlowCheckKind = "pre_mr"
	FlowCheckKindCI    FlowCheckKind = "ci"
	FlowCheckKindOther FlowCheckKind = "other"
)

func ValidFlowCheckKind(k FlowCheckKind) bool {
	switch k {
	case FlowCheckKindPreMR, FlowCheckKindCI, FlowCheckKindOther:
		return true
	default:
		return false
	}
}

type FlowCheckOutcome string

const (
	FlowCheckOutcomeOpen      FlowCheckOutcome = ""
	FlowCheckOutcomePassed    FlowCheckOutcome = "passed"
	FlowCheckOutcomeFailed    FlowCheckOutcome = "failed"
	FlowCheckOutcomeCancelled FlowCheckOutcome = "cancelled"
	FlowCheckOutcomeUnknown   FlowCheckOutcome = "unknown"
)

func ValidFlowCheckOutcome(o FlowCheckOutcome) bool {
	switch o {
	case FlowCheckOutcomePassed, FlowCheckOutcomeFailed, FlowCheckOutcomeCancelled, FlowCheckOutcomeUnknown:
		return true
	default:
		return false
	}
}

// ValidFlowTimezone validates an explicit IANA timezone name while rejecting
// machine-dependent "Local", leading/trailing whitespace, relative paths, and
// control characters.
func ValidFlowTimezone(tz string) bool {
	if tz == "" || len(tz) > 128 || !utf8.ValidString(tz) || strings.TrimSpace(tz) != tz {
		return false
	}
	if strings.EqualFold(tz, "local") || strings.HasPrefix(tz, "/") || strings.HasSuffix(tz, "/") || strings.Contains(tz, "..") {
		return false
	}
	for _, r := range tz {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return false
		}
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

type FlowProjectCalendar struct {
	ProjectID string `json:"project_id"`
	Timezone  string `json:"timezone"`
	CreatedAt string `json:"created_at"`
}

type FlowUnit struct {
	ID                      string             `json:"id"`
	ProjectID               string             `json:"project_id"`
	Boundary                FlowBoundary       `json:"boundary"`
	TargetBranch            string             `json:"target_branch,omitempty"`
	Timezone                string             `json:"timezone"`
	ArrivedAt               string             `json:"arrived_at"`
	CommittedAt             *string            `json:"committed_at"`
	CurrentAttemptSeq       int                `json:"current_attempt_seq"`
	CurrentRequestID        string             `json:"current_request_id"`
	Outcome                 FlowOutcome        `json:"outcome,omitempty"`
	DeliverySource          FlowDeliverySource `json:"delivery_source,omitempty"`
	DeliveredAt             *string            `json:"delivered_at,omitempty"`
	DeliveredRecordedAt     *string            `json:"delivered_recorded_at,omitempty"`
	DeliveredRequestID      *string            `json:"delivered_request_id,omitempty"`
	DeliveredRevision       string             `json:"delivered_revision,omitempty"`
	DeliveredTargetBranch   string             `json:"delivered_target_branch,omitempty"`
	DeliveredTargetRevision string             `json:"delivered_target_revision,omitempty"`
	CancelledAt             *string            `json:"cancelled_at,omitempty"`
	CancelledRequestID      *string            `json:"cancelled_request_id,omitempty"`
	CancelledReason         string             `json:"cancelled_reason,omitempty"`
	CreatedAt               string             `json:"created_at"`
	UpdatedAt               string             `json:"updated_at"`
}

type FlowAttempt struct {
	UnitID            string  `json:"unit_id"`
	AttemptSeq        int     `json:"attempt_seq"`
	RequestID         string  `json:"request_id"`
	PreviousRequestID *string `json:"previous_request_id,omitempty"`
	LinkedAt          string  `json:"linked_at"`
}

type FlowCheck struct {
	ID           string           `json:"id"`
	ProjectID    string           `json:"project_id"`
	UnitID       string           `json:"unit_id"`
	RequestID    string           `json:"request_id"`
	Kind         FlowCheckKind    `json:"kind"`
	Attempt      int              `json:"attempt"`
	BaseRevision string           `json:"base_revision"`
	HeadRevision string           `json:"head_revision"`
	StartedAt    string           `json:"started_at"`
	FinishedAt   *string          `json:"finished_at,omitempty"`
	Outcome      FlowCheckOutcome `json:"outcome,omitempty"`
}

type FlowCancelResult struct {
	Unit               FlowUnit `json:"unit"`
	RequestStillOpen   bool     `json:"request_still_open"`
	RequestState       string   `json:"request_state"`
	AccountingOnlyNote string   `json:"accounting_only_note"`
}
