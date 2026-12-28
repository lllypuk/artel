package domain

// CandidateCommitStatus tracks the durable write-ahead lifecycle of a
// daemon-committed candidate snapshot.
type CandidateCommitStatus string

const (
	CandidateCommitSubmitted  CandidateCommitStatus = "submitted"
	CandidateCommitPrepared   CandidateCommitStatus = "prepared"
	CandidateCommitApplied    CandidateCommitStatus = "applied"
	CandidateCommitReconciled CandidateCommitStatus = "reconciled"
	CandidateCommitAborted    CandidateCommitStatus = "aborted"
)

// CandidateCommitIntent represents an explicit candidate submission recorded
// during a developer turn and finalized atomically by arteld after writer stop.
type CandidateCommitIntent struct {
	ID            string                `json:"id"`
	RequestID     string                `json:"request_id"`
	CardID        string                `json:"card_id"`
	CardVersion   int64                 `json:"card_version"`
	Claim         string                `json:"-"`
	AttemptNo     int                   `json:"attempt_no"`
	Summary       string                `json:"summary"`
	ExpectedTip   string                `json:"expected_tip,omitempty"`
	IndexTreeOID  string                `json:"-"`
	TreeOID       string                `json:"tree_oid,omitempty"`
	TargetSHA     string                `json:"target_sha,omitempty"`
	Status        CandidateCommitStatus `json:"status"`
	FailureReason string                `json:"failure_reason,omitempty"`
	CreatedAt     string                `json:"created_at"`
	UpdatedAt     string                `json:"updated_at"`
}
