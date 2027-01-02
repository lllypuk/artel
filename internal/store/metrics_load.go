package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

type loadedProject struct {
	ID               string
	Archived         bool
	LastUnarchivedAt *time.Time
}

type loadedRequest struct {
	ID                   string
	ProjectID            string
	ProtocolVersion      string
	State                string
	CreatedAt            time.Time
	StartedAt            *time.Time
	CompletedAt          *time.Time
	ExternalClosedAt     *time.Time
	RejectedAt           *time.Time
	PlanApprovalRequired bool
	PlanApprovalStatus   string
	PlanApprovedAt       *time.Time
}

func (r loadedRequest) PlanApprovalPending() bool {
	return r.PlanApprovalRequired && r.PlanApprovalStatus != domain.PlanApprovalApproved
}

func (r loadedRequest) UsesReviewFlow() bool {
	return domain.ProtocolUsesReviewFlow(r.ProtocolVersion)
}

func (r loadedRequest) UsesTaskResult() bool {
	return domain.ProtocolUsesTaskResult(r.ProtocolVersion)
}

func (r loadedRequest) HasSupportedProtocol() bool {
	return domain.SupportedRequestProtocol(r.ProtocolVersion)
}

func (r loadedRequest) terminalNonDoneAt() *time.Time {
	if r.ExternalClosedAt != nil {
		return r.ExternalClosedAt
	}
	return r.RejectedAt
}

func (r loadedRequest) externalClosureHorizon(asOf time.Time) time.Time {
	if t := r.terminalNonDoneAt(); t != nil && t.Before(asOf) {
		return *t
	}
	return asOf
}

type loadedCard struct {
	ID           string
	RequestID    string
	Title        string
	Developer    string
	State        string
	Consultation string
	ReviewStatus string
	ReviewRound  int
	Revision     string
	Version      int64
	Acceptance   *domain.CardAcceptance
	DependsOn    []string
	CreatedAt    *time.Time
}

func (c loadedCard) toDomainCard() domain.RequestCard {
	return domain.RequestCard{
		ID:           c.ID,
		RequestID:    c.RequestID,
		Title:        c.Title,
		Developer:    c.Developer,
		DependsOn:    c.DependsOn,
		State:        c.State,
		Consultation: c.Consultation,
		ReviewStatus: c.ReviewStatus,
		ReviewRound:  c.ReviewRound,
		Acceptance:   c.Acceptance,
		Revision:     c.Revision,
		Version:      c.Version,
	}
}

type loadedTransition struct {
	RowID             int64
	RequestID         string
	CardID            string
	From              string
	To                string
	Action            string
	Revision          string
	Version           int64
	Author            string
	CreatedAt         time.Time
	HasPreviousDeps   bool
	PreviousDependsOn []string
}

type loadedMessage struct {
	RowID             int64
	ID                string
	RequestID         string
	Author            string
	Recipient         string
	ResponderKind     domain.ExternalAssistanceSource
	Text              string
	CreatedAt         time.Time
	ReleasedBlock     bool
	NonBlockingNotice bool
}

type loadedDecision struct {
	RowID         int64
	ID            string
	RequestID     string
	Author        string
	Recipient     string
	ResponderKind domain.ExternalAssistanceSource
	CreatedAt     time.Time
	AnsweredAt    *time.Time
	Answered      bool
}

type loadedNotificationAttempt struct {
	NotificationID string
	AttemptNumber  int
	State          string
	StartedAt      time.Time
	FinishedAt     *time.Time
	Resolution     string
	ResolvedAt     *time.Time
}

type loadedDecisionNotification struct {
	ID            string
	RequestID     string
	DecisionID    string
	State         string
	Resolution    string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	LastAttemptAt *time.Time
	QueuedAt      *time.Time
	ConfirmedAt   *time.Time
	SupersededAt  *time.Time
	DismissedAt   *time.Time
	ResolvedAt    *time.Time
	Attempts      []loadedNotificationAttempt
}

type loadedAssignment struct {
	RowID           int64
	ProjectID       string
	RequestID       string
	Participant     string
	Wake            int64
	Consumed        int64
	Directed        bool
	Phase           string
	Claim           string
	ProfileKey      string
	SetupRetryCount int
	SetupRetryAfter *time.Time
}

type loadedTurn struct {
	RowID                int64
	ClaimID              string
	ProjectID            string
	RequestID            string
	Participant          string
	Role                 string
	CardID               *string
	Status               string
	Phase                string
	ClaimedAt            time.Time
	PromptStartedAt      *time.Time
	EndedAt              *time.Time
	ReconciledAt         *time.Time
	Outcome              *string
	FailureKind          *string
	StopReason           *string
	HandedOff            int
	Blocked              bool
	UnblockedAt          *time.Time
	RecoveryMode         *string
	Adapter              *string
	AdapterVersion       *string
	ProfileKey           *string
	ConfiguredModel      *string
	ConfiguredLevelID    *string
	ConfiguredLevelValue *string
	Usage                ACPTurnUsage
	AfterFailure         bool
	AfterSetupRetry      bool
	AfterAutoRequeue     bool
	AfterOwnerUnblock    bool
	HandoffFact          bool
}

type loadedReview struct {
	ID                  string
	RequestID           string
	CardID              string
	ResultVersion       int64
	Round               int
	Cycle               int
	BaseRevision        string
	HeadRevision        string
	State               domain.RequestReviewState
	CreatedAt           time.Time
	StartedAt           *time.Time
	FinishedAt          *time.Time
	StopReason          string
	TelemetryStatus     domain.RequestReviewTelemetryStatus
	TelemetryDurationMS *int64
	TelemetryTokens     *int64
}

type loadedBlockEvent struct {
	Seq         int64
	EventID     string
	RequestID   string
	OccurredAt  time.Time
	ResolvedAt  *time.Time
	BlockSource string
	Participant string
	ReviewID    string
	ReviewState string
	CheckRunID  string
	CheckState  string
}

type loadedExternalCompletion struct {
	RequestID        string
	Revision         string
	AssistanceSource domain.ExternalAssistanceSource
	RecordedAt       time.Time
}

type loadedAcceptanceRun struct {
	ID              string
	RunGroupID      string
	RequestID       string
	CardID          string
	ResultVersion   int64
	Attempt         int
	CheckID         string
	CriteriaVersion int64
	Revision        string
	State           domain.AcceptanceCheckRunState
	Summary         string
	RequestedBy     string
	SupersededBy    string
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

type loadedAcceptanceWaiver struct {
	ID              string
	RequestID       string
	CriteriaVersion int64
	CheckID         string
	Revision        string
	CreatedAt       time.Time
}

type metricsDataset struct {
	projects            map[string]loadedProject
	requests            []loadedRequest
	requestByID         map[string]loadedRequest
	cards               []loadedCard
	cardByID            map[string]loadedCard
	cardsByReq          map[string][]loadedCard
	transitions         map[string][]loadedTransition           // keyed by cardID
	messages            map[string][]loadedMessage              // keyed by requestID
	decisions           map[string][]loadedDecision             // keyed by requestID
	decisionNotifs      map[string][]loadedDecisionNotification // keyed by decisionID
	reviews             map[string][]loadedReview               // keyed by requestID
	acceptanceRuns      map[string][]loadedAcceptanceRun        // keyed by requestID
	acceptanceWaivers   map[string][]loadedAcceptanceWaiver     // keyed by requestID
	blockEvents         map[string][]loadedBlockEvent           // keyed by requestID
	externalCompletions map[string]loadedExternalCompletion     // keyed by requestID
	hardPaused          map[string]bool                         // requestID -> active mode='paused' review pause
	frozenMT            map[string]bool                         // requestID -> frozen legacy merge-train todo request
	assignments         []loadedAssignment
	turns               []loadedTurn
}

func newMetricsDataset() metricsDataset {
	return metricsDataset{
		projects:            make(map[string]loadedProject),
		requestByID:         make(map[string]loadedRequest),
		cardByID:            make(map[string]loadedCard),
		cardsByReq:          make(map[string][]loadedCard),
		transitions:         make(map[string][]loadedTransition),
		messages:            make(map[string][]loadedMessage),
		decisions:           make(map[string][]loadedDecision),
		decisionNotifs:      make(map[string][]loadedDecisionNotification),
		reviews:             make(map[string][]loadedReview),
		acceptanceRuns:      make(map[string][]loadedAcceptanceRun),
		acceptanceWaivers:   make(map[string][]loadedAcceptanceWaiver),
		blockEvents:         make(map[string][]loadedBlockEvent),
		externalCompletions: make(map[string]loadedExternalCompletion),
		hardPaused:          make(map[string]bool),
		frozenMT:            make(map[string]bool),
	}
}

func parseRequiredRFC3339(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func parseNullRFC3339(v sql.NullString) (*time.Time, error) {
	if !v.Valid || v.String == "" {
		return nil, nil
	}
	t, err := parseRequiredRFC3339(v.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func parseOptionalRFC3339(v *string) (*time.Time, error) {
	if v == nil || *v == "" {
		return nil, nil
	}
	t, err := parseRequiredRFC3339(*v)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func loadProjectUnarchivedTimes(ctx context.Context, tx *sql.Tx, projectID string) (map[string]*time.Time, error) {
	var rows *sql.Rows
	var err error
	if projectID != "" {
		rows, err = tx.QueryContext(ctx, "SELECT project_id, timestamp, changes FROM events WHERE project_id=? ORDER BY seq", projectID)
	} else {
		rows, err = tx.QueryContext(ctx, "SELECT project_id, timestamp, changes FROM events ORDER BY seq")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]*time.Time)
	for rows.Next() {
		var pID, tsRaw, changesRaw string
		if err := rows.Scan(&pID, &tsRaw, &changesRaw); err != nil {
			return nil, err
		}
		var changes []Change
		if err := json.Unmarshal([]byte(changesRaw), &changes); err != nil {
			return nil, err
		}
		for _, ch := range changes {
			if ch.Object != "project" {
				continue
			}
			beforeArch, hasBefore := ch.Before["archived"].(bool)
			afterArch, hasAfter := ch.After["archived"].(bool)
			if hasBefore && beforeArch && hasAfter && !afterArch {
				ts, err := parseRequiredRFC3339(tsRaw)
				if err != nil {
					return nil, err
				}
				out[pID] = &ts
			}
		}
	}
	return out, rows.Err()
}

func loadProjectRow(ctx context.Context, tx *sql.Tx, projectID string) (loadedProject, error) {
	var p loadedProject
	var archived int
	err := tx.QueryRowContext(ctx, "SELECT id, archived FROM projects WHERE id=?", projectID).Scan(&p.ID, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		return loadedProject{}, &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err != nil {
		return loadedProject{}, err
	}
	p.Archived = archived != 0
	unarch, err := loadProjectUnarchivedTimes(ctx, tx, projectID)
	if err != nil {
		return loadedProject{}, err
	}
	p.LastUnarchivedAt = unarch[projectID]
	return p, nil
}

func loadAllProjects(ctx context.Context, tx *sql.Tx) (map[string]loadedProject, error) {
	unarch, err := loadProjectUnarchivedTimes(ctx, tx, "")
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id, archived FROM projects")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]loadedProject)
	for rows.Next() {
		var p loadedProject
		var archived int
		if err := rows.Scan(&p.ID, &archived); err != nil {
			return nil, err
		}
		p.Archived = archived != 0
		p.LastUnarchivedAt = unarch[p.ID]
		out[p.ID] = p
	}
	return out, rows.Err()
}

func scanLoadedRequest(row rowScanner) (loadedRequest, error) {
	var raw []byte
	var started sql.NullString
	if err := row.Scan(&raw, &started); err != nil {
		return loadedRequest{}, err
	}
	var r domain.Request
	if err := json.Unmarshal(raw, &r); err != nil {
		return loadedRequest{}, err
	}
	createdAt, err := parseRequiredRFC3339(r.CreatedAt)
	if err != nil {
		return loadedRequest{}, err
	}
	startedAt, err := parseNullRFC3339(started)
	if err != nil {
		return loadedRequest{}, err
	}
	var completedAt *time.Time
	if r.State == "done" && r.Result != nil && r.Result.CreatedAt != "" {
		t, err := parseRequiredRFC3339(r.Result.CreatedAt)
		if err != nil {
			return loadedRequest{}, err
		}
		completedAt = &t
	}
	var externalClosedAt *time.Time
	if r.ExternalClosure != nil {
		t, err := parseRequiredRFC3339(r.ExternalClosure.ClosedAt)
		if err != nil {
			return loadedRequest{}, err
		}
		externalClosedAt = &t
	}
	var rejectedAt, planApprovedAt *time.Time
	var planRequired bool
	var planStatus string
	if r.PlanApproval != nil {
		planRequired = r.PlanApproval.Required
		planStatus = r.PlanApproval.Status
		if r.State == domain.RequestPlanRejected && r.PlanApproval.RejectedAt != "" {
			t, err := parseRequiredRFC3339(r.PlanApproval.RejectedAt)
			if err != nil {
				return loadedRequest{}, err
			}
			rejectedAt = &t
		}
		if r.PlanApproval.ApprovedAt != "" {
			t, err := parseRequiredRFC3339(r.PlanApproval.ApprovedAt)
			if err != nil {
				return loadedRequest{}, err
			}
			planApprovedAt = &t
		}
	}
	return loadedRequest{
		ID:                   r.ID,
		ProjectID:            r.ProjectID,
		ProtocolVersion:      r.ProtocolVersion,
		State:                r.State,
		CreatedAt:            createdAt,
		StartedAt:            startedAt,
		CompletedAt:          completedAt,
		ExternalClosedAt:     externalClosedAt,
		RejectedAt:           rejectedAt,
		PlanApprovalRequired: planRequired,
		PlanApprovalStatus:   planStatus,
		PlanApprovedAt:       planApprovedAt,
	}, nil
}

func loadRequestsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) ([]loadedRequest, error) {
	var rows *sql.Rows
	var err error
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, "SELECT record, started_at FROM work_requests WHERE id=?", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, "SELECT record, started_at FROM work_requests WHERE project_id=? ORDER BY rowid", projectID)
	default:
		rows, err = tx.QueryContext(ctx, "SELECT record, started_at FROM work_requests ORDER BY rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []loadedRequest
	for rows.Next() {
		req, err := scanLoadedRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, req)
	}
	return out, rows.Err()
}

func loadCardsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) ([]loadedCard, error) {
	var rows *sql.Rows
	var err error
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, "SELECT record, created_at FROM request_cards WHERE request_id=? ORDER BY rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, `SELECT c.record, c.created_at
 FROM request_cards c JOIN work_requests r ON r.id=c.request_id
 WHERE r.project_id=? ORDER BY c.rowid`, projectID)
	default:
		rows, err = tx.QueryContext(ctx, "SELECT record, created_at FROM request_cards ORDER BY rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []loadedCard
	for rows.Next() {
		var raw []byte
		var created sql.NullString
		if err := rows.Scan(&raw, &created); err != nil {
			return nil, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		createdAt, err := parseNullRFC3339(created)
		if err != nil {
			return nil, err
		}
		out = append(out, loadedCard{
			ID:           c.ID,
			RequestID:    c.RequestID,
			Title:        c.Title,
			Developer:    c.Developer,
			State:        c.State,
			Consultation: c.Consultation,
			ReviewStatus: c.ReviewStatus,
			ReviewRound:  c.ReviewRound,
			Revision:     c.Revision,
			Version:      c.Version,
			Acceptance:   c.Acceptance,
			DependsOn:    append([]string{}, c.DependsOn...),
			CreatedAt:    createdAt,
		})
	}
	return out, rows.Err()
}

func loadTransitionsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedTransition, error) {
	hasPrevDeps, err := hasColumn(ctx, tx, "request_transitions", "previous_depends_on")
	if err != nil {
		return nil, err
	}
	prevCol := "NULL"
	if hasPrevDeps {
		prevCol = "t.previous_depends_on"
	}
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, "SELECT t.rowid, t.record, "+prevCol+" FROM request_transitions t WHERE t.request_id=? ORDER BY t.rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, `SELECT t.rowid, t.record, `+prevCol+`
 FROM request_transitions t JOIN work_requests r ON r.id=t.request_id
 WHERE r.project_id=? ORDER BY t.rowid`, projectID)
	default:
		rows, err = tx.QueryContext(ctx, "SELECT t.rowid, t.record, "+prevCol+" FROM request_transitions t ORDER BY t.rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string][]loadedTransition)
	for rows.Next() {
		var rowID int64
		var raw []byte
		var prevDepsRaw sql.NullString
		if err := rows.Scan(&rowID, &raw, &prevDepsRaw); err != nil {
			return nil, err
		}
		var tr domain.CardTransition
		if err := json.Unmarshal(raw, &tr); err != nil {
			return nil, err
		}
		ts, err := parseRequiredRFC3339(tr.CreatedAt)
		if err != nil {
			return nil, err
		}
		lt := loadedTransition{
			RowID:     rowID,
			RequestID: tr.RequestID,
			CardID:    tr.CardID,
			From:      tr.From,
			To:        tr.To,
			Action:    tr.Action,
			Revision:  tr.Revision,
			Version:   tr.Version,
			Author:    tr.Author,
			CreatedAt: ts,
		}
		if prevDepsRaw.Valid {
			var prev []string
			if err := json.Unmarshal([]byte(prevDepsRaw.String), &prev); err != nil {
				return nil, err
			}
			lt.HasPreviousDeps = true
			lt.PreviousDependsOn = prev
		}
		out[tr.CardID] = append(out[tr.CardID], lt)
	}
	return out, rows.Err()
}

func loadMessagesForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedMessage, error) {
	var rows *sql.Rows
	var err error
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, "SELECT rowid, record, released_block FROM request_channel WHERE request_id=? ORDER BY rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, `SELECT m.rowid, m.record, m.released_block
 FROM request_channel m JOIN work_requests r ON r.id=m.request_id
 WHERE r.project_id=? ORDER BY m.rowid`, projectID)
	default:
		rows, err = tx.QueryContext(ctx, "SELECT rowid, record, released_block FROM request_channel ORDER BY rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string][]loadedMessage)
	for rows.Next() {
		var rowID int64
		var raw []byte
		var released int
		if err := rows.Scan(&rowID, &raw, &released); err != nil {
			return nil, err
		}
		var m domain.ChannelMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		ts, err := parseRequiredRFC3339(m.CreatedAt)
		if err != nil {
			return nil, err
		}
		nonBlocking := m.Author == "arteld" &&
			(strings.HasPrefix(m.Text, "Required acceptance checks failed on ") ||
				strings.HasPrefix(m.Text, "Owner waived blocking infrastructure checks on "))
		out[m.RequestID] = append(out[m.RequestID], loadedMessage{
			RowID:             rowID,
			ID:                m.ID,
			RequestID:         m.RequestID,
			Author:            m.Author,
			Recipient:         m.Recipient,
			ResponderKind:     m.ResponderKind,
			Text:              m.Text,
			CreatedAt:         ts,
			ReleasedBlock:     released != 0,
			NonBlockingNotice: nonBlocking,
		})
	}
	return out, rows.Err()
}

func loadDecisionsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedDecision, error) {
	var rows *sql.Rows
	var err error
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, "SELECT rowid, record FROM request_decisions WHERE request_id=? ORDER BY rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, `SELECT d.rowid, d.record
 FROM request_decisions d JOIN work_requests r ON r.id=d.request_id
 WHERE r.project_id=? ORDER BY d.rowid`, projectID)
	default:
		rows, err = tx.QueryContext(ctx, "SELECT rowid, record FROM request_decisions ORDER BY rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string][]loadedDecision)
	for rows.Next() {
		var rowID int64
		var raw []byte
		if err := rows.Scan(&rowID, &raw); err != nil {
			return nil, err
		}
		var d domain.RequestDecision
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		createdAt, err := parseRequiredRFC3339(d.CreatedAt)
		if err != nil {
			return nil, err
		}
		var answeredAt *time.Time
		if d.Choice != "" && d.AnsweredAt != "" {
			t, err := parseRequiredRFC3339(d.AnsweredAt)
			if err != nil {
				return nil, err
			}
			answeredAt = &t
		}
		out[d.RequestID] = append(out[d.RequestID], loadedDecision{
			RowID:         rowID,
			ID:            d.ID,
			RequestID:     d.RequestID,
			Author:        d.Author,
			Recipient:     d.Recipient,
			ResponderKind: d.ResponderKind,
			CreatedAt:     createdAt,
			AnsweredAt:    answeredAt,
			Answered:      d.Choice != "",
		})
	}
	return out, rows.Err()
}

func loadAssignmentsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) ([]loadedAssignment, error) {
	var rows *sql.Rows
	var err error
	const cols = `SELECT a.rowid, r.project_id, a.request_id, a.participant, a.wake, a.consumed, a.directed, a.phase, a.claim, a.profile_key, a.setup_retry_count, a.setup_retry_after_ms
 FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id`
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, cols+" WHERE a.request_id=? ORDER BY r.rowid, (a.participant='coordinator') DESC, a.rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, cols+" WHERE r.project_id=? ORDER BY r.rowid, (a.participant='coordinator') DESC, a.rowid", projectID)
	default:
		rows, err = tx.QueryContext(ctx, cols+" ORDER BY r.rowid, (a.participant='coordinator') DESC, a.rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []loadedAssignment
	for rows.Next() {
		var a loadedAssignment
		var directed int
		var retryAfterMS sql.NullInt64
		if err := rows.Scan(&a.RowID, &a.ProjectID, &a.RequestID, &a.Participant, &a.Wake, &a.Consumed, &directed, &a.Phase, &a.Claim, &a.ProfileKey, &a.SetupRetryCount, &retryAfterMS); err != nil {
			return nil, err
		}
		a.Directed = directed != 0
		if retryAfterMS.Valid {
			ts := time.UnixMilli(retryAfterMS.Int64).UTC()
			a.SetupRetryAfter = &ts
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func scanLoadedTurn(row rowScanner) (loadedTurn, error) {
	var rowID int64
	var hasHandoffFact int
	raw, err := scanACPTurnCore(row, []any{&rowID}, []any{&hasHandoffFact})
	if err != nil {
		return loadedTurn{}, err
	}
	claimedAt, err := parseRequiredRFC3339(raw.ClaimedAt)
	if err != nil {
		return loadedTurn{}, err
	}
	promptStartedAt, err := parseOptionalRFC3339(raw.PromptStartedAt)
	if err != nil {
		return loadedTurn{}, err
	}
	endedTime, err := parseOptionalRFC3339(raw.EndedAt)
	if err != nil {
		return loadedTurn{}, err
	}
	reconciledTime, err := parseOptionalRFC3339(raw.ReconciledAt)
	if err != nil {
		return loadedTurn{}, err
	}
	unblockedTime, err := parseOptionalRFC3339(raw.UnblockedAt)
	if err != nil {
		return loadedTurn{}, err
	}
	return loadedTurn{
		RowID:                rowID,
		ClaimID:              raw.ClaimID,
		ProjectID:            raw.ProjectID,
		RequestID:            raw.RequestID,
		Participant:          raw.Participant,
		Role:                 raw.Role,
		CardID:               raw.CardID,
		Status:               raw.Status,
		Phase:                raw.Phase,
		ClaimedAt:            claimedAt,
		PromptStartedAt:      promptStartedAt,
		EndedAt:              endedTime,
		ReconciledAt:         reconciledTime,
		Outcome:              raw.Outcome,
		FailureKind:          raw.FailureKind,
		StopReason:           raw.StopReason,
		HandedOff:            raw.HandedOff,
		Blocked:              raw.Blocked,
		UnblockedAt:          unblockedTime,
		RecoveryMode:         raw.RecoveryMode,
		Adapter:              raw.Adapter,
		AdapterVersion:       raw.AdapterVersion,
		ProfileKey:           raw.ProfileKey,
		ConfiguredModel:      raw.ConfiguredModel,
		ConfiguredLevelID:    raw.ConfiguredLevelID,
		ConfiguredLevelValue: raw.ConfiguredLevelValue,
		Usage:                raw.Usage,
		HandoffFact:          hasHandoffFact != 0,
	}, nil
}

func loadTurnsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) ([]loadedTurn, error) {
	var rows *sql.Rows
	var err error
	base := `SELECT rowid,` + acpTurnCoreColumns + `,
 EXISTS(SELECT 1 FROM acp_handoff_fact_messages f WHERE f.claim_id=acp_turns.claim_id) FROM acp_turns`
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE request_id=? ORDER BY claimed_at, rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE project_id=? ORDER BY claimed_at, rowid", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY claimed_at, rowid")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []loadedTurn
	for rows.Next() {
		t, err := scanLoadedTurn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	computeTurnPredecessors(out)
	return out, nil
}

func computeTurnPredecessors(turns []loadedTurn) {
	type partKey struct {
		requestID, participant string
	}
	slices.SortStableFunc(turns, func(a, b loadedTurn) int {
		if a.ClaimedAt.Before(b.ClaimedAt) {
			return -1
		}
		if a.ClaimedAt.After(b.ClaimedAt) {
			return 1
		}
		if a.RowID < b.RowID {
			return -1
		}
		if a.RowID > b.RowID {
			return 1
		}
		return 0
	})
	lastByPart := make(map[partKey]loadedTurn)
	for i := range turns {
		key := partKey{turns[i].RequestID, turns[i].Participant}
		if prev, ok := lastByPart[key]; ok {
			if prev.Status == "closed" && prev.Outcome != nil && *prev.Outcome != "completed" {
				turns[i].AfterFailure = true
				switch effectiveRecoveryMode(prev) {
				case ACPRecoveryModeSetupRetry, ACPRecoveryModeSetupMissingModelRetry:
					turns[i].AfterSetupRetry = true
				case ACPRecoveryModeRestartRequeue:
					turns[i].AfterAutoRequeue = true
				case ACPRecoveryModeOwnerUnblock:
					turns[i].AfterOwnerUnblock = true
				}
			}
		}
		lastByPart[key] = turns[i]
	}
}

func loadMetricsDataset(ctx context.Context, tx *sql.Tx, projectID, requestID string) (metricsDataset, error) {
	ds := newMetricsDataset()
	if projectID != "" {
		p, err := loadProjectRow(ctx, tx, projectID)
		if err != nil {
			return ds, err
		}
		ds.projects[p.ID] = p
	} else {
		var err error
		ds.projects, err = loadAllProjects(ctx, tx)
		if err != nil {
			return ds, err
		}
	}
	var err error
	ds.requests, err = loadRequestsForScope(ctx, tx, projectID, requestID)
	if err != nil {
		return ds, err
	}
	for _, r := range ds.requests {
		ds.requestByID[r.ID] = r
	}
	if requestID != "" {
		r, ok := ds.requestByID[requestID]
		if !ok || (projectID != "" && r.ProjectID != projectID) {
			return ds, &domain.Error{Code: "not_found", Message: "request not found"}
		}
	}
	ds.cards, err = loadCardsForScope(ctx, tx, projectID, requestID)
	if err != nil {
		return ds, err
	}
	for _, c := range ds.cards {
		ds.cardByID[c.ID] = c
		ds.cardsByReq[c.RequestID] = append(ds.cardsByReq[c.RequestID], c)
	}
	if ds.transitions, err = loadTransitionsForScope(ctx, tx, projectID, requestID); err != nil {
		return ds, err
	}
	if ds.messages, err = loadMessagesForScope(ctx, tx, projectID, requestID); err != nil {
		return ds, err
	}
	if ds.decisions, err = loadDecisionsForScope(ctx, tx, projectID, requestID); err != nil {
		return ds, err
	}
	if ds.decisionNotifs, err = loadDecisionNotificationsForScope(ctx, tx, projectID, requestID); err != nil {
		return ds, err
	}
	if err := loadMetricsAuxScopes(ctx, tx, projectID, requestID, &ds); err != nil {
		return ds, err
	}
	ds.turns, err = loadTurnsForScope(ctx, tx, projectID, requestID)
	return ds, err
}

func loadMetricsAuxScopes(ctx context.Context, tx *sql.Tx, projectID, requestID string, ds *metricsDataset) error {
	var err error
	if ds.reviews, err = loadReviewsForScope(ctx, tx, projectID, requestID); err != nil {
		return err
	}
	if ds.acceptanceRuns, err = loadAcceptanceRunsForScope(ctx, tx, projectID, requestID); err != nil {
		return err
	}
	if ds.acceptanceWaivers, err = loadAcceptanceWaiversForScope(ctx, tx, projectID, requestID); err != nil {
		return err
	}
	if ds.blockEvents, err = loadBlockEventsForScope(ctx, tx, projectID, requestID); err != nil {
		return err
	}
	if ds.externalCompletions, err = loadExternalCompletionsForScope(ctx, tx, projectID, requestID); err != nil {
		return err
	}
	ds.assignments, err = loadAssignmentsForScope(ctx, tx, projectID, requestID)
	if err != nil {
		return err
	}
	inProgressIDs := make([]string, 0, len(ds.requests))
	todoIDs := make([]string, 0, len(ds.requests))
	for _, r := range ds.requests {
		switch r.State {
		case "in_progress":
			inProgressIDs = append(inProgressIDs, r.ID)
		case "todo":
			todoIDs = append(todoIDs, r.ID)
		}
	}
	ds.hardPaused, err = loadHardPausedRequestIDsTx(ctx, tx, inProgressIDs)
	if err != nil {
		return err
	}
	ds.frozenMT, err = loadFrozenMergeTrainRequestIDsTx(ctx, tx, todoIDs)
	return err
}

func loadReviewsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedReview, error) {
	out := make(map[string][]loadedReview)
	exists, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !exists {
		return out, err
	}
	hasMetrics, err := hasTable(ctx, tx, "request_review_metrics")
	if err != nil {
		return out, err
	}
	var base string
	if hasMetrics {
		base = `SELECT rv.request_id, rv.round, rv.cycle, rv.base_revision, rv.head_revision, rv.state, rv.record,
 coalesce(rm.telemetry_status,''), rm.duration_ms, rm.tokens
 FROM request_reviews rv
 JOIN work_requests w ON w.id=rv.request_id
 LEFT JOIN request_review_metrics rm ON rm.review_id=rv.id`
	} else {
		base = `SELECT rv.request_id, rv.round, rv.cycle, rv.base_revision, rv.head_revision, rv.state, rv.record,
 '', NULL, NULL
 FROM request_reviews rv
 JOIN work_requests w ON w.id=rv.request_id`
	}
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE rv.request_id=? ORDER BY rv.round, rv.rowid", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE w.project_id=? ORDER BY rv.round, rv.rowid", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY rv.round, rv.rowid")
	}
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		lr, err := scanLoadedReview(rows)
		if err != nil {
			return out, err
		}
		out[lr.RequestID] = append(out[lr.RequestID], lr)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := loadCardReviewsIntoScopeTx(ctx, tx, projectID, requestID, out); err != nil {
		return out, err
	}
	for reqID, list := range out {
		slices.SortStableFunc(list, compareLoadedReviews)
		out[reqID] = list
	}
	return out, nil
}

func compareLoadedReviews(a, b loadedReview) int {
	if a.CreatedAt.Before(b.CreatedAt) {
		return -1
	}
	if a.CreatedAt.After(b.CreatedAt) {
		return 1
	}
	if c := strings.Compare(a.CardID, b.CardID); c != 0 {
		return c
	}
	if a.Round != b.Round {
		if a.Round < b.Round {
			return -1
		}
		return 1
	}
	return strings.Compare(a.ID, b.ID)
}

func loadCardReviewsIntoScopeTx(ctx context.Context, tx *sql.Tx, projectID, requestID string, out map[string][]loadedReview) error {
	exists, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !exists {
		return err
	}
	const base = `SELECT cr.request_id, cr.card_id, cr.result_version, cr.round, cr.cycle, cr.base_revision, cr.head_revision, cr.state, cr.record
 FROM card_reviews cr
 JOIN work_requests w ON w.id=cr.request_id`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE cr.request_id=? ORDER BY cr.rowid ASC", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE w.project_id=? ORDER BY cr.rowid ASC", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY cr.rowid ASC")
	}
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		lr, err := scanLoadedCardReview(rows)
		if err != nil {
			return err
		}
		out[lr.RequestID] = append(out[lr.RequestID], lr)
	}
	return rows.Err()
}

func scanLoadedCardReview(row rowScanner) (loadedReview, error) {
	var reqID, cardID, baseRev, headRev, state string
	var resultVer int64
	var round, cycle int
	var raw []byte
	if err := row.Scan(&reqID, &cardID, &resultVer, &round, &cycle, &baseRev, &headRev, &state, &raw); err != nil {
		return loadedReview{}, err
	}
	var cr domain.CardReview
	if err := json.Unmarshal(raw, &cr); err != nil {
		return loadedReview{}, err
	}
	createdAt, err := parseRequiredRFC3339(cr.CreatedAt)
	if err != nil {
		return loadedReview{}, err
	}
	var startedAt, finishedAt *time.Time
	if cr.StartedAt != "" {
		ts, err := parseRequiredRFC3339(cr.StartedAt)
		if err != nil {
			return loadedReview{}, err
		}
		startedAt = &ts
	}
	if cr.FinishedAt != "" {
		ts, err := parseRequiredRFC3339(cr.FinishedAt)
		if err != nil {
			return loadedReview{}, err
		}
		finishedAt = &ts
	}
	lr := loadedReview{
		ID:              cr.ID,
		RequestID:       reqID,
		CardID:          cardID,
		ResultVersion:   resultVer,
		Round:           round,
		Cycle:           cycle,
		BaseRevision:    baseRev,
		HeadRevision:    headRev,
		State:           domain.RequestReviewState(state),
		CreatedAt:       createdAt,
		StartedAt:       startedAt,
		FinishedAt:      finishedAt,
		StopReason:      cr.StopReason,
		TelemetryStatus: domain.RequestReviewTelemetryUnknown,
	}
	if cr.Telemetry != nil && cr.State != domain.RequestReviewPending && cr.State != domain.RequestReviewRunning && cr.State != domain.RequestReviewInterrupted {
		if domain.ValidRequestReviewTelemetryStatus(cr.Telemetry.Status) {
			lr.TelemetryStatus = cr.Telemetry.Status
		}
		if cr.Telemetry.DurationMS != nil && *cr.Telemetry.DurationMS >= 0 {
			v := *cr.Telemetry.DurationMS
			lr.TelemetryDurationMS = &v
		}
		if cr.Telemetry.Tokens != nil && *cr.Telemetry.Tokens >= 0 {
			v := *cr.Telemetry.Tokens
			lr.TelemetryTokens = &v
		}
	}
	return lr, nil
}

func scanLoadedReview(row rowScanner) (loadedReview, error) {
	var reqID, baseRev, headRev, state, telStatus string
	var round, cycle int
	var raw []byte
	var telDur, telTok sql.NullInt64
	if err := row.Scan(&reqID, &round, &cycle, &baseRev, &headRev, &state, &raw, &telStatus, &telDur, &telTok); err != nil {
		return loadedReview{}, err
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(raw, &rv); err != nil {
		return loadedReview{}, err
	}
	createdAt, err := parseRequiredRFC3339(rv.CreatedAt)
	if err != nil {
		return loadedReview{}, err
	}
	var startedAt, finishedAt *time.Time
	if rv.StartedAt != "" {
		ts, err := parseRequiredRFC3339(rv.StartedAt)
		if err != nil {
			return loadedReview{}, err
		}
		startedAt = &ts
	}
	if rv.FinishedAt != "" {
		ts, err := parseRequiredRFC3339(rv.FinishedAt)
		if err != nil {
			return loadedReview{}, err
		}
		finishedAt = &ts
	}
	lr := loadedReview{
		ID:              rv.ID,
		RequestID:       reqID,
		Round:           round,
		Cycle:           cycle,
		BaseRevision:    baseRev,
		HeadRevision:    headRev,
		State:           domain.RequestReviewState(state),
		CreatedAt:       createdAt,
		StartedAt:       startedAt,
		FinishedAt:      finishedAt,
		StopReason:      rv.StopReason,
		TelemetryStatus: domain.RequestReviewTelemetryStatus(telStatus),
	}
	if telDur.Valid {
		v := telDur.Int64
		lr.TelemetryDurationMS = &v
	}
	if telTok.Valid {
		v := telTok.Int64
		lr.TelemetryTokens = &v
	}
	return lr, nil
}

func loadBlockEventsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedBlockEvent, error) {
	out := make(map[string][]loadedBlockEvent)
	exists, err := hasTable(ctx, tx, "request_events")
	if err != nil || !exists {
		return out, err
	}
	const base = `SELECT seq, event_id, request_id, occurred_at, record FROM request_events WHERE kind='work_blocked'`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" AND request_id=? ORDER BY seq", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" AND project_id=? ORDER BY seq", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY seq")
	}
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seq int64
		var eventID, reqID, occurredRaw string
		var raw []byte
		if err := rows.Scan(&seq, &eventID, &reqID, &occurredRaw, &raw); err != nil {
			return out, err
		}
		occ, err := parseRequiredRFC3339(occurredRaw)
		if err != nil {
			return out, err
		}
		var ev domain.RequestEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			return out, err
		}
		out[reqID] = append(out[reqID], loadedBlockEvent{
			Seq:         seq,
			EventID:     eventID,
			RequestID:   reqID,
			OccurredAt:  occ,
			BlockSource: ev.BlockSource,
			Participant: ev.Participant,
			ReviewID:    ev.ReviewID,
			ReviewState: ev.ReviewState,
			CheckRunID:  ev.CheckRunID,
			CheckState:  ev.CheckState,
		})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := attachAcceptanceBlockResolutionsTx(ctx, tx, projectID, requestID, out); err != nil {
		return out, err
	}
	if err := attachRequestBlockResolutionsTx(ctx, tx, projectID, requestID, out); err != nil {
		return out, err
	}
	return out, nil
}

func loadAcceptanceRunsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedAcceptanceRun, error) {
	out := make(map[string][]loadedAcceptanceRun)
	exists, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !exists {
		return out, err
	}
	const base = `SELECT request_id, state, superseded_by, record FROM request_acceptance_runs`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE request_id=? ORDER BY attempt ASC, rowid ASC", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE project_id=? ORDER BY attempt ASC, rowid ASC", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY attempt ASC, rowid ASC")
	}
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, state, supersededBy string
		var raw []byte
		if err := rows.Scan(&reqID, &state, &supersededBy, &raw); err != nil {
			return out, err
		}
		var run domain.AcceptanceCheckRun
		if err := json.Unmarshal(raw, &run); err != nil {
			return out, err
		}
		createdAt, err := parseRequiredRFC3339(run.CreatedAt)
		if err != nil {
			return out, err
		}
		var startedAt, finishedAt *time.Time
		if run.StartedAt != "" {
			st, err := parseRequiredRFC3339(run.StartedAt)
			if err != nil {
				return out, err
			}
			startedAt = &st
		}
		if run.FinishedAt != "" {
			ft, err := parseRequiredRFC3339(run.FinishedAt)
			if err != nil {
				return out, err
			}
			finishedAt = &ft
		}
		out[reqID] = append(out[reqID], loadedAcceptanceRun{
			ID:              run.ID,
			RunGroupID:      run.RunGroupID,
			RequestID:       reqID,
			CheckID:         run.CheckID,
			CriteriaVersion: run.CriteriaVersion,
			Revision:        run.Revision,
			State:           domain.AcceptanceCheckRunState(state),
			Summary:         run.Summary,
			RequestedBy:     run.RequestedBy,
			SupersededBy:    supersededBy,
			CreatedAt:       createdAt,
			StartedAt:       startedAt,
			FinishedAt:      finishedAt,
		})
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := loadCardAcceptanceRunsIntoScopeTx(ctx, tx, projectID, requestID, out); err != nil {
		return out, err
	}
	return out, nil
}

func loadCardAcceptanceRunsIntoScopeTx(ctx context.Context, tx *sql.Tx, projectID, requestID string, out map[string][]loadedAcceptanceRun) error {
	exists, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !exists {
		return err
	}
	const base = `SELECT id, request_id, card_id, result_version, attempt, criteria_version, check_id, revision, state, summary, started_at, finished_at, superseded_by, created_at
 FROM card_acceptance_runs`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE request_id=? ORDER BY created_at ASC, rowid ASC", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE project_id=? ORDER BY created_at ASC, rowid ASC", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY created_at ASC, rowid ASC")
	}
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id, reqID, cardID, checkID, rev, state, summary, startRaw, finRaw, supBy, createdRaw string
			resultVer, critVer                                                                   int64
			attempt                                                                              int
		)
		if err := rows.Scan(&id, &reqID, &cardID, &resultVer, &attempt, &critVer, &checkID, &rev, &state, &summary, &startRaw, &finRaw, &supBy, &createdRaw); err != nil {
			return err
		}
		createdAt, err := parseRequiredRFC3339(createdRaw)
		if err != nil {
			return err
		}
		var startedAt, finishedAt *time.Time
		if startRaw != "" {
			st, err := parseRequiredRFC3339(startRaw)
			if err != nil {
				return err
			}
			startedAt = &st
		}
		if finRaw != "" {
			ft, err := parseRequiredRFC3339(finRaw)
			if err != nil {
				return err
			}
			finishedAt = &ft
		}
		out[reqID] = append(out[reqID], loadedAcceptanceRun{
			ID:              id,
			RequestID:       reqID,
			CardID:          cardID,
			ResultVersion:   resultVer,
			Attempt:         attempt,
			CheckID:         checkID,
			CriteriaVersion: critVer,
			Revision:        rev,
			State:           domain.AcceptanceCheckRunState(state),
			Summary:         summary,
			SupersededBy:    supBy,
			CreatedAt:       createdAt,
			StartedAt:       startedAt,
			FinishedAt:      finishedAt,
		})
	}
	return rows.Err()
}

func loadAcceptanceWaiversForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedAcceptanceWaiver, error) {
	out := make(map[string][]loadedAcceptanceWaiver)
	exists, err := hasTable(ctx, tx, "request_acceptance_waivers")
	if err != nil || !exists {
		return out, err
	}
	const base = `SELECT request_id, record FROM request_acceptance_waivers`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE request_id=? ORDER BY rowid ASC", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE project_id=? ORDER BY rowid ASC", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY rowid ASC")
	}
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID string
		var raw []byte
		if err := rows.Scan(&reqID, &raw); err != nil {
			return out, err
		}
		var w domain.AcceptanceCheckWaiver
		if err := json.Unmarshal(raw, &w); err != nil {
			return out, err
		}
		createdAt, err := parseRequiredRFC3339(w.CreatedAt)
		if err != nil {
			return out, err
		}
		out[reqID] = append(out[reqID], loadedAcceptanceWaiver{
			ID:              w.ID,
			RequestID:       reqID,
			CriteriaVersion: w.CriteriaVersion,
			CheckID:         w.CheckID,
			Revision:        w.Revision,
			CreatedAt:       createdAt,
		})
	}
	return out, rows.Err()
}

func attachAcceptanceBlockResolutionsTx(ctx context.Context, tx *sql.Tx, projectID, requestID string, events map[string][]loadedBlockEvent) error {
	if len(events) == 0 {
		return nil
	}
	exists, err := hasTable(ctx, tx, "request_acceptance_block_resolutions")
	if err != nil || !exists {
		return err
	}
	const base = `SELECT r.request_id, r.block_event_id, r.resolved_at
 FROM request_acceptance_block_resolutions r
 JOIN work_requests w ON w.id=r.request_id`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE r.request_id=?", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE w.project_id=?", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base)
	}
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	resByEvent := make(map[string]time.Time)
	for rows.Next() {
		var reqID, evID, resolvedRaw string
		if err := rows.Scan(&reqID, &evID, &resolvedRaw); err != nil {
			return err
		}
		rt, err := parseRequiredRFC3339(resolvedRaw)
		if err != nil {
			return err
		}
		resByEvent[reqID+"\x00"+evID] = rt
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for reqID, list := range events {
		for i := range list {
			if rt, ok := resByEvent[reqID+"\x00"+list[i].EventID]; ok {
				copied := rt
				list[i].ResolvedAt = &copied
			}
		}
		events[reqID] = list
	}
	return nil
}

func loadExternalCompletionsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string]loadedExternalCompletion, error) {
	out := make(map[string]loadedExternalCompletion)
	exists, err := hasTable(ctx, tx, "request_external_completions")
	if err != nil || !exists {
		return out, err
	}
	const base = `SELECT ec.request_id, ec.claimed_revision, ec.claimed_assistance_source, ec.recorded_at
 FROM request_external_completions ec
 JOIN work_requests w ON w.id=ec.request_id`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE ec.request_id=?", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" WHERE w.project_id=?", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base)
	}
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reqID, rev, src, recRaw string
		if err := rows.Scan(&reqID, &rev, &src, &recRaw); err != nil {
			return out, err
		}
		recAt, err := parseRequiredRFC3339(recRaw)
		if err != nil {
			return out, err
		}
		out[reqID] = loadedExternalCompletion{
			RequestID:        reqID,
			Revision:         rev,
			AssistanceSource: domain.ExternalAssistanceSource(src),
			RecordedAt:       recAt,
		}
	}
	return out, rows.Err()
}

func loadDecisionNotificationsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedDecisionNotification, error) {
	out := make(map[string][]loadedDecisionNotification)
	exists, err := hasTable(ctx, tx, "request_notifications")
	if err != nil || !exists {
		return out, err
	}
	attemptsByNotif, err := loadDecisionNotificationAttemptsForScope(ctx, tx, projectID, requestID)
	if err != nil {
		return nil, err
	}
	const base = `SELECT id,request_id,decision_id,state,resolution,created_at,updated_at,last_attempt_at,queued_at,confirmed_at,superseded_at,dismissed_at,resolved_at
 FROM request_notifications WHERE kind='decision_requested' AND decision_id!=''`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" AND request_id=? ORDER BY seq", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" AND project_id=? ORDER BY seq", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY seq")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		n, err := scanLoadedDecisionNotification(rows)
		if err != nil {
			return nil, err
		}
		n.Attempts = attemptsByNotif[n.ID]
		out[n.DecisionID] = append(out[n.DecisionID], n)
	}
	return out, rows.Err()
}

func loadDecisionNotificationAttemptsForScope(ctx context.Context, tx *sql.Tx, projectID, requestID string) (map[string][]loadedNotificationAttempt, error) {
	out := make(map[string][]loadedNotificationAttempt)
	exists, err := hasTable(ctx, tx, "request_notification_attempts")
	if err != nil || !exists {
		return out, err
	}
	const base = `SELECT a.notification_id,a.attempt_number,a.state,a.started_at,a.finished_at,a.resolution,a.resolved_at
 FROM request_notification_attempts a
 JOIN request_notifications n ON n.id=a.notification_id
 WHERE n.kind='decision_requested' AND n.decision_id!=''`
	var rows *sql.Rows
	switch {
	case requestID != "":
		rows, err = tx.QueryContext(ctx, base+" AND n.request_id=? ORDER BY a.notification_id, a.attempt_number", requestID)
	case projectID != "":
		rows, err = tx.QueryContext(ctx, base+" AND n.project_id=? ORDER BY a.notification_id, a.attempt_number", projectID)
	default:
		rows, err = tx.QueryContext(ctx, base+" ORDER BY a.notification_id, a.attempt_number")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		a, err := scanLoadedNotificationAttempt(rows)
		if err != nil {
			return nil, err
		}
		out[a.NotificationID] = append(out[a.NotificationID], a)
	}
	return out, rows.Err()
}

func scanLoadedNotificationAttempt(row rowScanner) (loadedNotificationAttempt, error) {
	var a loadedNotificationAttempt
	var startedRaw string
	var finished, resolved sql.NullString
	if err := row.Scan(
		&a.NotificationID, &a.AttemptNumber, &a.State, &startedRaw, &finished, &a.Resolution, &resolved,
	); err != nil {
		return a, err
	}
	var err error
	if a.StartedAt, err = parseRequiredRFC3339(startedRaw); err != nil {
		return a, err
	}
	if a.FinishedAt, err = parseNullRFC3339(finished); err != nil {
		return a, err
	}
	if a.ResolvedAt, err = parseNullRFC3339(resolved); err != nil {
		return a, err
	}
	return a, nil
}

func scanLoadedDecisionNotification(row rowScanner) (loadedDecisionNotification, error) {
	var n loadedDecisionNotification
	var createdRaw, updatedRaw string
	var lastAttempt, queued, confirmed, superseded, dismissed, resolved sql.NullString
	if err := row.Scan(
		&n.ID, &n.RequestID, &n.DecisionID, &n.State, &n.Resolution, &createdRaw, &updatedRaw,
		&lastAttempt, &queued, &confirmed, &superseded, &dismissed, &resolved,
	); err != nil {
		return n, err
	}
	var err error
	if n.CreatedAt, err = parseRequiredRFC3339(createdRaw); err != nil {
		return n, err
	}
	if n.UpdatedAt, err = parseRequiredRFC3339(updatedRaw); err != nil {
		return n, err
	}
	if n.LastAttemptAt, err = parseNullRFC3339(lastAttempt); err != nil {
		return n, err
	}
	if n.QueuedAt, err = parseNullRFC3339(queued); err != nil {
		return n, err
	}
	if n.ConfirmedAt, err = parseNullRFC3339(confirmed); err != nil {
		return n, err
	}
	if n.SupersededAt, err = parseNullRFC3339(superseded); err != nil {
		return n, err
	}
	if n.DismissedAt, err = parseNullRFC3339(dismissed); err != nil {
		return n, err
	}
	if n.ResolvedAt, err = parseNullRFC3339(resolved); err != nil {
		return n, err
	}
	return n, nil
}

func resolveCardRequestID(ctx context.Context, tx *sql.Tx, cardID string) (string, error) {
	var reqID string
	err := tx.QueryRowContext(ctx, "SELECT request_id FROM request_cards WHERE id=?", cardID).Scan(&reqID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &domain.Error{Code: "not_found", Message: "card not found"}
	}
	return reqID, err
}
