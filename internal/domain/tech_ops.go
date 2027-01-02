package domain

const (
	ExecutionModeCoordinator = "coordinator"
	ExecutionModeDirect      = "direct"
)

// ValidExecutionMode reports whether mode is empty (defaulting to coordinator)
// or one of the supported request execution modes.
func ValidExecutionMode(mode string) bool {
	return mode == "" || mode == ExecutionModeCoordinator || mode == ExecutionModeDirect
}

// NormalizeExecutionMode returns the canonical execution mode for storage and
// scheduling, defaulting empty values to coordinator for backward compatibility.
func NormalizeExecutionMode(mode string) string {
	if mode == ExecutionModeDirect {
		return ExecutionModeDirect
	}
	return ExecutionModeCoordinator
}

// TechOpKind identifies a typed iterative technical operation performed on a
// candidate revision during implementation (distinct from pre-close gates).
type TechOpKind string

const (
	TechOpKindCandidateCheck  TechOpKind = "candidate_check"
	TechOpKindCandidateReview TechOpKind = "candidate_review"
)

// ValidTechOpKind reports whether kind is a supported request_tech_ops kind.
func ValidTechOpKind(kind TechOpKind) bool {
	return kind == TechOpKindCandidateCheck || kind == TechOpKindCandidateReview
}

// TechOpStatus tracks the durable lifecycle of one request_tech_ops record.
type TechOpStatus string

const (
	TechOpStatusQueued      TechOpStatus = "queued"
	TechOpStatusRunning     TechOpStatus = "running"
	TechOpStatusPassed      TechOpStatus = "passed"
	TechOpStatusFailed      TechOpStatus = "failed"
	TechOpStatusUnavailable TechOpStatus = "unavailable"
	TechOpStatusInterrupted TechOpStatus = "interrupted"
	TechOpStatusSuperseded  TechOpStatus = "superseded"
)

// TechOpFinding is one bounded structured finding produced by a candidate check
// or candidate review operation and returned to the developer on auto-rework.
// Optional FindingID/Body/Reason/Sources/Lenses preserve native revmux finding
// identity and structured cause evidence across candidate_review -> card_review.
type TechOpFinding struct {
	FindingID string   `json:"finding_id,omitempty"`
	Severity  string   `json:"severity,omitempty"`
	File      string   `json:"file,omitempty"`
	Line      int      `json:"line,omitempty"`
	Title     string   `json:"title,omitempty"`
	Body      string   `json:"body,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Sources   []string `json:"sources,omitempty"`
	Lenses    []string `json:"lenses,omitempty"`
	Message   string   `json:"message"`
}

// RequestTechOp is a durable record of one iterative candidate_check or
// candidate_review execution bound to an exact (card_id, card_version, revision).
// Passing a candidate op never satisfies pre-close acceptance checks or final review.
type RequestTechOp struct {
	ID                 string          `json:"id"`
	RequestID          string          `json:"request_id"`
	CardID             string          `json:"card_id"`
	CardVersion        int64           `json:"card_version"`
	Revision           string          `json:"revision"`
	Kind               TechOpKind      `json:"kind"`
	AttemptNo          int             `json:"attempt_no"`
	ProfileName        string          `json:"profile_name,omitempty"`
	ProfileVersion     string          `json:"profile_version,omitempty"`
	Claim              string          `json:"-"`
	BlockEventID       string          `json:"-"`
	BlockedParticipant string          `json:"-"`
	Status             TechOpStatus    `json:"status"`
	BudgetConsumed     bool            `json:"budget_consumed"`
	Summary            string          `json:"summary,omitempty"`
	Findings           []TechOpFinding `json:"findings,omitempty"`
	ErrorCode          string          `json:"error_code,omitempty"`
	CreatedAt          string          `json:"created_at"`
	StartedAt          string          `json:"started_at,omitempty"`
	FinishedAt         string          `json:"finished_at,omitempty"`
	UpdatedAt          string          `json:"updated_at"`
}

// CreateTechOpInput requests queuing a typed candidate_check or candidate_review
// on one card at its exact current version and candidate revision.
type CreateTechOpInput struct {
	CardID          string     `json:"card_id"`
	ExpectedVersion int64      `json:"expected_version"`
	Revision        string     `json:"revision"`
	Kind            TechOpKind `json:"kind"`
	Profile         string     `json:"profile,omitempty"`
}

// KanbanTechOpSummary is the compact read-only Kanban projection of the latest
// active or failed technical operation for a card/request.
type KanbanTechOpSummary struct {
	ID             string       `json:"id"`
	Kind           TechOpKind   `json:"kind"`
	Status         TechOpStatus `json:"status"`
	AttemptNo      int          `json:"attempt_no"`
	BudgetConsumed bool         `json:"budget_consumed,omitempty"`
	Summary        string       `json:"summary,omitempty"`
	ErrorCode      string       `json:"error_code,omitempty"`
}
