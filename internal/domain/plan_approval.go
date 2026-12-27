package domain

const (
	PlanApprovalPendingProposal  = "pending_proposal"
	PlanApprovalAwaitingApproval = "awaiting_approval"
	PlanApprovalResearchBlocked  = "research_blocked"
	PlanApprovalApproved         = "approved"
	PlanApprovalRejected         = "rejected"

	PlanDecisionApprove = "approve"
	PlanDecisionRevise  = "revise"
	PlanDecisionReject  = "reject"

	RequestProposalMaxTextBytes     = 65536
	RequestPlanDecisionMaxNoteBytes = 8192
)

// ValidPlanDecision reports whether decision is a supported owner plan-approval decision.
func ValidPlanDecision(decision string) bool {
	switch decision {
	case PlanDecisionApprove, PlanDecisionRevise, PlanDecisionReject:
		return true
	default:
		return false
	}
}

// RequestPlanApproval tracks optional pre-implementation owner approval on one Request.
type RequestPlanApproval struct {
	Required               bool   `json:"required"`
	Status                 string `json:"status"`
	CurrentProposalVersion int64  `json:"current_proposal_version"`
	ApprovedVersion        int64  `json:"approved_version,omitempty"`
	ApprovedBaseRevision   string `json:"approved_base_revision,omitempty"`
	ApprovedAt             string `json:"approved_at,omitempty"`
	RejectedVersion        int64  `json:"rejected_version,omitempty"`
	RejectedAt             string `json:"rejected_at,omitempty"`
	RejectedReason         string `json:"rejected_reason,omitempty"`
	LastRevisionNote       string `json:"last_revision_note,omitempty"`
	BlockReasonCode        string `json:"block_reason_code,omitempty"`
	BlockID                string `json:"block_id,omitempty"`
	ActiveOperationID      string `json:"active_operation_id,omitempty"`
}

// RequestProposal is one immutable read-only research proposal version prepared
// for owner plan approval before implementation starts.
type RequestProposal struct {
	RequestID    string `json:"request_id"`
	Version      int64  `json:"version"`
	BaseRevision string `json:"base_revision"`
	ProposalText string `json:"proposal_text"`
	OperationID  string `json:"operation_id,omitempty"`
	Decision     string `json:"decision,omitempty"`
	DecisionNote string `json:"decision_note,omitempty"`
	DecidedAt    string `json:"decided_at,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// RequestProposalList is returned by GET /acp/v1/requests/{request}/proposals.
type RequestProposalList struct {
	RequestID    string               `json:"request_id"`
	PlanApproval *RequestPlanApproval `json:"plan_approval"`
	Proposals    []RequestProposal    `json:"proposals"`
}

// PlanApprovalPending reports whether the request requires owner plan approval
// that is not currently in the approved state.
func (r Request) PlanApprovalPending() bool {
	return r.PlanApproval != nil && r.PlanApproval.Required && r.PlanApproval.Status != PlanApprovalApproved
}

// RequestPlanDecisionResult is returned by POST /acp/v1/requests/{request}/plan-decision.
type RequestPlanDecisionResult struct {
	Request  Request          `json:"request"`
	Proposal *RequestProposal `json:"proposal"`
}
