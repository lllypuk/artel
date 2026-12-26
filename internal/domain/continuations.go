package domain

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	MaxFollowUpCarriedNotes = 24
	MaxFollowUpNoteBytes    = 512
	MaxFollowUpChainDepth   = 64
)

// ContinuationTeamRole records one role observed on a parent request and, when
// evaluated live, whether that role's profile is currently permitted and
// available without copying assignments or credentials.
type ContinuationTeamRole struct {
	Role             string      `json:"role"`
	SuggestedProfile *ProfileRef `json:"suggested_profile,omitempty"`
	ObservedAdapter  string      `json:"observed_adapter,omitempty"`
	ObservedModel    string      `json:"observed_model,omitempty"`
	Available        bool        `json:"available"`
	PermissionsOK    bool        `json:"permissions_ok"`
	Issues           []string    `json:"issues,omitempty"`
}

// ContinuationTeamSnapshot records the original team observed on the parent
// request when a follow-up request is created.
type ContinuationTeamSnapshot struct {
	Coordinator ContinuationTeamRole `json:"coordinator"`
	Developer   ContinuationTeamRole `json:"developer"`
}

// ContinuationTeamSuggestion is a live re-checked recommendation of the parent
// request's team against current project permissions and daemon readiness.
type ContinuationTeamSuggestion struct {
	Coordinator ContinuationTeamRole `json:"coordinator"`
	Developer   ContinuationTeamRole `json:"developer"`
	CanReuseAll bool                 `json:"can_reuse_all"`
}

// RequestContinuation links a follow-up request to its verified parent
// result.revision while preserving immutable parent history and carried context.
type RequestContinuation struct {
	ParentRequestID    string                    `json:"parent_request_id"`
	RootRequestID      string                    `json:"root_request_id"`
	ChainDepth         int                       `json:"chain_depth"`
	PinnedBaseRevision string                    `json:"pinned_base_revision"`
	CarriedUnmetChecks []string                  `json:"carried_unmet_checks,omitempty"`
	CarriedNotes       []string                  `json:"carried_notes,omitempty"`
	ParentTeam         *ContinuationTeamSnapshot `json:"parent_team,omitempty"`
	CreatedAt          string                    `json:"created_at"`
}

// FollowUpCreateResult is returned when creating a follow-up request from a
// verified completed request revision.
type FollowUpCreateResult struct {
	Request                      Request                     `json:"request"`
	Continuation                 RequestContinuation         `json:"continuation"`
	TeamSuggestion               *ContinuationTeamSuggestion `json:"team_suggestion,omitempty"`
	DeliveryPermissionsInherited bool                        `json:"delivery_permissions_inherited"`
}

// RequestChainNode summarizes one request in a continuation lineage.
type RequestChainNode struct {
	RequestID          string                  `json:"request_id"`
	ParentRequestID    string                  `json:"parent_request_id,omitempty"`
	ChainDepth         int                     `json:"chain_depth"`
	State              string                  `json:"state"`
	Goal               string                  `json:"goal"`
	BaseRevision       string                  `json:"base_revision,omitempty"`
	HeadRevision       string                  `json:"head_revision,omitempty"`
	ResultRevision     string                  `json:"result_revision,omitempty"`
	WorkspaceState     string                  `json:"workspace_state,omitempty"`
	AcceptanceStatus   RequestAcceptanceStatus `json:"acceptance_status,omitempty"`
	Progress           *RequestProgressSummary `json:"progress,omitempty"`
	LocalDiffRange     string                  `json:"local_diff_range,omitempty"`
	CarriedUnmetChecks []string                `json:"carried_unmet_checks,omitempty"`
	CarriedNotes       []string                `json:"carried_notes,omitempty"`
	CreatedAt          string                  `json:"created_at"`
}

// ChainDiffSummary describes a bounded, read-only Git diff range for either
// one request or a full continuation chain toward a single delivery.
type ChainDiffSummary struct {
	BaseRevision      string   `json:"base_revision"`
	HeadRevision      string   `json:"head_revision"`
	Range             string   `json:"range"`
	Available         bool     `json:"available"`
	UnavailableReason string   `json:"unavailable_reason,omitempty"`
	CommitCount       int      `json:"commit_count"`
	Files             []string `json:"files"`
	Truncated         bool     `json:"truncated,omitempty"`
}

// RequestChain presents the ordered continuation lineage, per-request diff,
// combined delivery diff from the root base revision, and live team suggestion.
type RequestChain struct {
	RootRequestID   string                      `json:"root_request_id"`
	TargetRequestID string                      `json:"target_request_id"`
	ProjectID       string                      `json:"project_id"`
	Nodes           []RequestChainNode          `json:"nodes"`
	LocalDiff       *ChainDiffSummary           `json:"local_diff,omitempty"`
	CombinedDiff    *ChainDiffSummary           `json:"combined_diff,omitempty"`
	TeamSuggestion  *ContinuationTeamSuggestion `json:"team_suggestion,omitempty"`
}

// DenyAllDeliveryLimit returns a RequestDeliveryLimit that explicitly disables
// every remote delivery permission so follow-up requests never inherit publish,
// PR, merge, or release rights from either the parent request or later project
// policy expansions.
func DenyAllDeliveryLimit() RequestDeliveryLimit {
	f1, f2, f3, f4 := false, false, false, false
	return RequestDeliveryLimit{
		PublishBranch:     &f1,
		CreatePullRequest: &f2,
		MergeTargetBranch: &f3,
		Release:           &f4,
	}
}

// ValidateFollowUpNotes validates and trims optional owner notes attached when
// creating a follow-up request.
func ValidateFollowUpNotes(notes []string) ([]string, error) {
	if len(notes) == 0 {
		return nil, nil
	}
	if len(notes) > MaxFollowUpCarriedNotes {
		return nil, Invalid(fmt.Sprintf("at most %d follow-up notes allowed", MaxFollowUpCarriedNotes))
	}
	out := make([]string, 0, len(notes))
	for _, raw := range notes {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || len(trimmed) > MaxFollowUpNoteBytes || !utf8.ValidString(trimmed) {
			return nil, Invalid(fmt.Sprintf("follow-up note must be valid UTF-8 between 1 and %d bytes", MaxFollowUpNoteBytes))
		}
		for _, r := range trimmed {
			if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
				return nil, Invalid("follow-up note contains unsupported control characters")
			}
		}
		out = append(out, trimmed)
	}
	return out, nil
}
