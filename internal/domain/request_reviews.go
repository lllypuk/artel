package domain

// RequestReviewState represents the lifecycle state of an autonomous request's
// final revmux review round.
type RequestReviewState string

const (
	RequestReviewPending     RequestReviewState = "pending"
	RequestReviewRunning     RequestReviewState = "running"
	RequestReviewPassed      RequestReviewState = "passed"
	RequestReviewFailed      RequestReviewState = "failed"
	RequestReviewDegraded    RequestReviewState = "degraded"
	RequestReviewError       RequestReviewState = "error"
	RequestReviewInterrupted RequestReviewState = "interrupted"
)

// ValidRequestReviewState reports whether s is a supported request review state.
func ValidRequestReviewState(s RequestReviewState) bool {
	switch s {
	case RequestReviewPending,
		RequestReviewRunning,
		RequestReviewPassed,
		RequestReviewFailed,
		RequestReviewDegraded,
		RequestReviewError,
		RequestReviewInterrupted:
		return true
	}
	return false
}

// RequestReviewSources summarizes source completeness reported by revmux.
type RequestReviewSources struct {
	Expected int      `json:"expected"`
	Reported int      `json:"reported"`
	Degraded []string `json:"degraded"`
}

// RequestReviewFinding stores a bounded finding produced by revmux.
type RequestReviewFinding struct {
	ID         string   `json:"id"`
	File       string   `json:"file"`
	Line       int      `json:"line"`
	EndLine    int      `json:"end_line"`
	Severity   string   `json:"severity"`
	Confidence int      `json:"confidence"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Fix        string   `json:"fix"`
	Verdict    string   `json:"verdict"`
	Reason     string   `json:"reason"`
	Sources    []string `json:"sources"`
	Lenses     []string `json:"lenses"`
}

// RequestReviewOpenQuestion stores an open question emitted by revmux synthesis.
type RequestReviewOpenQuestion struct {
	ID       string   `json:"id,omitempty"`
	File     string   `json:"file,omitempty"`
	Line     int      `json:"line,omitempty"`
	Question string   `json:"question,omitempty"`
	Title    string   `json:"title,omitempty"`
	Body     string   `json:"body,omitempty"`
	Sources  []string `json:"sources,omitempty"`
	Lenses   []string `json:"lenses,omitempty"`
}

// RequestReview records one revmux review round for an autonomous request,
// bound to its pinned base revision, target tip revision, card versions, and
// coordinator verification summary.
type RequestReview struct {
	ID                string                      `json:"id"`
	RequestID         string                      `json:"request_id"`
	Round             int                         `json:"round"`
	Cycle             int                         `json:"cycle"`
	RevmuxTask        string                      `json:"revmux_task"`
	RevmuxRun         string                      `json:"revmux_run"`
	Profile           string                      `json:"profile"`
	State             RequestReviewState          `json:"state"`
	BaseRevision      string                      `json:"base_revision"`
	HeadRevision      string                      `json:"head_revision"`
	Cards             []VerifiedCard              `json:"cards"`
	Verification      string                      `json:"verification"`
	RequestedBy       string                      `json:"requested_by"`
	RetryOf           string                      `json:"retry_of,omitempty"`
	ExitCode          *int                        `json:"exit_code,omitempty"`
	GatePassed        bool                        `json:"gate_passed"`
	GatingCount       int                         `json:"gating_count"`
	Sources           *RequestReviewSources       `json:"sources,omitempty"`
	Findings          []RequestReviewFinding      `json:"findings"`
	OpenQuestions     []RequestReviewOpenQuestion `json:"open_questions,omitempty"`
	FindingsTruncated bool                        `json:"findings_truncated,omitempty"`
	StopReason        string                      `json:"stop_reason,omitempty"`
	CreatedAt         string                      `json:"created_at"`
	StartedAt         string                      `json:"started_at,omitempty"`
	FinishedAt        string                      `json:"finished_at,omitempty"`
}

// RequestReviewTelemetryStatus classifies the completeness of stored revmux
// run-level telemetry for a review round.
type RequestReviewTelemetryStatus string

const (
	RequestReviewTelemetryComplete    RequestReviewTelemetryStatus = "complete"
	RequestReviewTelemetryPartial     RequestReviewTelemetryStatus = "partial"
	RequestReviewTelemetryUnavailable RequestReviewTelemetryStatus = "unavailable"
	RequestReviewTelemetryUnknown     RequestReviewTelemetryStatus = "unknown"
)

// ValidRequestReviewTelemetryStatus reports whether s is a supported telemetry status.
func ValidRequestReviewTelemetryStatus(s RequestReviewTelemetryStatus) bool {
	switch s {
	case RequestReviewTelemetryComplete,
		RequestReviewTelemetryPartial,
		RequestReviewTelemetryUnavailable,
		RequestReviewTelemetryUnknown:
		return true
	}
	return false
}

// RequestReviewTelemetrySource identifies which verified revmux artifact(s)
// supplied a round's run-level telemetry.
type RequestReviewTelemetrySource string

const (
	RequestReviewTelemetrySourceNone              RequestReviewTelemetrySource = "none"
	RequestReviewTelemetrySourceReport            RequestReviewTelemetrySource = "report"
	RequestReviewTelemetrySourceManifest          RequestReviewTelemetrySource = "manifest"
	RequestReviewTelemetrySourceReportAndManifest RequestReviewTelemetrySource = "report_and_manifest"
)

// ValidRequestReviewTelemetrySource reports whether s is a supported telemetry source.
func ValidRequestReviewTelemetrySource(s RequestReviewTelemetrySource) bool {
	switch s {
	case RequestReviewTelemetrySourceNone,
		RequestReviewTelemetrySourceReport,
		RequestReviewTelemetrySourceManifest,
		RequestReviewTelemetrySourceReportAndManifest:
		return true
	}
	return false
}

// RequestReviewTelemetry holds safe, whole-run revmux aggregates captured by
// the daemon for one review round. It never stores prompts, paths, dialogue,
// logs, tool payloads, or re-summed stage/agent totals.
//
// Nil DurationMS or Tokens means missing/unknown, never zero; an explicit 0 is
// represented by a non-nil pointer to 0.
type RequestReviewTelemetry struct {
	Status           RequestReviewTelemetryStatus `json:"status"`
	Source           RequestReviewTelemetrySource `json:"source"`
	DurationMS       *int64                       `json:"duration_ms"`
	Tokens           *int64                       `json:"tokens"`
	RevmuxStartedAt  *string                      `json:"revmux_started_at"`
	RevmuxFinishedAt *string                      `json:"revmux_finished_at"`
	RecordedAt       *string                      `json:"recorded_at"`
}

// RequestReviewMetricsRecord binds one round's revmux telemetry to its
// canonical Artel review round identity.
type RequestReviewMetricsRecord struct {
	ReviewID     string                 `json:"review_id"`
	RequestID    string                 `json:"request_id"`
	Round        int                    `json:"round"`
	Cycle        int                    `json:"cycle"`
	RevmuxTask   string                 `json:"revmux_task"`
	RevmuxRun    string                 `json:"revmux_run"`
	BaseRevision string                 `json:"base_revision"`
	HeadRevision string                 `json:"head_revision"`
	Telemetry    RequestReviewTelemetry `json:"telemetry"`
}
