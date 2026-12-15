package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultOverviewOpenLimit = 200
	MaxOverviewOpenLimit     = 500
	DefaultOverviewDoneLimit = 50
	MaxOverviewDoneLimit     = 200
)

// OverviewQuery bounds the current-state owner overview read.
type OverviewQuery struct {
	OpenLimit int
	DoneLimit int
	AsOf      time.Time
}

// OverviewProject summarizes one active project and its request counts.
type OverviewProject struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	ReviewMode domain.ReviewMode `json:"review_mode"`
	OpenCount  int               `json:"open_count"`
	DoneCount  int               `json:"done_count"`
}

// OverviewRunning describes an active ACP turn on an open request.
type OverviewRunning struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          *string `json:"card_id"`
	CardTitle       *string `json:"card_title"`
	CardStage       *string `json:"card_stage"`
	TurnPhase       string  `json:"turn_phase"`
	Adapter         *string `json:"adapter"`
	ConfiguredModel *string `json:"configured_model"`
	ElapsedMS       *int64  `json:"elapsed_ms"`
}

// OverviewQueued describes an idle eligible assignment waiting for a slot or setup retry backoff.
type OverviewQueued struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          *string `json:"card_id"`
	CardTitle       *string `json:"card_title"`
	CardStage       *string `json:"card_stage"`
	QueueReason     string  `json:"queue_reason"`
	SetupRetryCount int     `json:"setup_retry_count"`
}

// OverviewReview summarizes an active or latest external revmux review round.
type OverviewReview struct {
	ID          string                    `json:"id"`
	Round       int                       `json:"round"`
	Profile     string                    `json:"profile"`
	State       domain.RequestReviewState `json:"state"`
	GatingCount int                       `json:"gating_count"`
	StopReason  string                    `json:"stop_reason,omitempty"`
	CreatedAt   string                    `json:"created_at"`
	StartedAt   string                    `json:"started_at,omitempty"`
	FinishedAt  string                    `json:"finished_at,omitempty"`
}

// OverviewUsage reports bounded per-open-request ACP turn effort and token completeness.
type OverviewUsage struct {
	ACPTurns             int    `json:"acp_turns"`
	TotalTokens          *int64 `json:"total_tokens"`
	ReportedTurns        int    `json:"reported_turns"`
	MissingTurns         int    `json:"missing_turns"`
	Overflow             bool   `json:"overflow"`
	ActiveMS             *int64 `json:"active_ms"`
	UnknownDurationTurns int    `json:"unknown_duration_turns"`
}

// OverviewOpenRequest describes one unfinished request across active projects.
type OverviewOpenRequest struct {
	ID             string           `json:"id"`
	ProjectID      string           `json:"project_id"`
	Goal           string           `json:"goal"`
	State          string           `json:"state"`
	ReviewRequired bool             `json:"review_required"`
	CreatedAt      string           `json:"created_at"`
	ElapsedMS      *int64           `json:"elapsed_ms"`
	CardsTotal     int              `json:"cards_total"`
	CardsDone      int              `json:"cards_done"`
	Running        *OverviewRunning `json:"running"`
	Queued         *OverviewQueued  `json:"queued"`
	ActiveReview   *OverviewReview  `json:"active_review"`
	LatestReview   *OverviewReview  `json:"latest_review"`
	Usage          OverviewUsage    `json:"usage"`
	OpenQuestions  int              `json:"open_questions"`
	ActiveBlockers int              `json:"active_blockers"`
}

// OverviewDoneRequest describes one recent completed request.
type OverviewDoneRequest struct {
	ID         string `json:"id"`
	ProjectID  string `json:"project_id"`
	Goal       string `json:"goal"`
	State      string `json:"state"`
	HasSummary bool   `json:"has_summary"`
	CreatedAt  string `json:"created_at"`
}

// OverviewQuestion describes an unanswered owner decision on an open request.
type OverviewQuestion struct {
	DecisionID     string   `json:"decision_id"`
	ProjectID      string   `json:"project_id"`
	RequestID      string   `json:"request_id"`
	RequestGoal    string   `json:"request_goal"`
	Author         string   `json:"author"`
	AuthorModel    *string  `json:"author_model"`
	Question       string   `json:"question"`
	Scope          string   `json:"scope"`
	Options        []string `json:"options"`
	Recommendation string   `json:"recommendation"`
	CreatedAt      string   `json:"created_at"`
	ElapsedMS      int64    `json:"elapsed_ms"`
}

// OverviewBlocker describes an active ACP or revmux review blocker on an open request.
type OverviewBlocker struct {
	ProjectID       string          `json:"project_id"`
	RequestID       string          `json:"request_id"`
	RequestGoal     string          `json:"request_goal"`
	Participant     string          `json:"participant"`
	Role            string          `json:"role"`
	CardID          *string         `json:"card_id"`
	CardTitle       *string         `json:"card_title"`
	BlockSource     string          `json:"block_source"`
	BlockerKind     string          `json:"blocker_kind"`
	Outcome         *string         `json:"outcome"`
	FailureKind     *string         `json:"failure_kind"`
	StopReason      *string         `json:"stop_reason"`
	TurnPhase       *string         `json:"turn_phase"`
	Adapter         *string         `json:"adapter"`
	ConfiguredModel *string         `json:"configured_model"`
	Review          *OverviewReview `json:"review"`
	BlockedSince    *string         `json:"blocked_since"`
	ElapsedMS       *int64          `json:"elapsed_ms"`
}

// OverviewReport is the bounded current-state projection served by GET /v1/overview.
type OverviewReport struct {
	AsOf          string                `json:"as_of"`
	Projects      []OverviewProject     `json:"projects"`
	OpenRequests  []OverviewOpenRequest `json:"open_requests"`
	DoneRequests  []OverviewDoneRequest `json:"done_requests"`
	OpenQuestions []OverviewQuestion    `json:"open_questions"`
	Blockers      []OverviewBlocker     `json:"blockers"`
	OpenTruncated bool                  `json:"open_truncated"`
	DoneTruncated bool                  `json:"done_truncated"`
}

type ovCardInfo struct {
	title string
	state string
}

type ovAssignment struct {
	requestID       string
	participant     string
	wake            int64
	consumed        int64
	directed        bool
	phase           string
	claim           string
	setupRetryCount int
	setupRetryAfter *int64
}

type ovTurn struct {
	claimID         string
	requestID       string
	participant     string
	role            string
	status          string
	phase           string
	claimedAt       time.Time
	endedAt         *time.Time
	reconciledAt    *time.Time
	durationMS      *int64
	outcome         *string
	failureKind     *string
	stopReason      *string
	blocked         bool
	unblockedAt     *string
	adapter         *string
	configuredModel *string
	totalTokens     *int64
}

// Overview computes a bounded current-state overview across all active projects
// without scanning closed requests' turn, transition, decision, or channel history.
func (s *Store) Overview(ctx context.Context, q OverviewQuery) (OverviewReport, error) {
	openLimit, doneLimit, err := normalizeOverviewLimits(q)
	if err != nil {
		return OverviewReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return OverviewReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	asOf := q.AsOf.UTC()
	if asOf.IsZero() {
		asOf = time.Now().UTC()
	}
	report := OverviewReport{
		AsOf:          asOf.Format(time.RFC3339Nano),
		Projects:      []OverviewProject{},
		OpenRequests:  []OverviewOpenRequest{},
		DoneRequests:  []OverviewDoneRequest{},
		OpenQuestions: []OverviewQuestion{},
		Blockers:      []OverviewBlocker{},
	}

	projIndex, err := loadOverviewProjects(ctx, tx, &report)
	if err != nil {
		return OverviewReport{}, err
	}
	if len(report.Projects) == 0 {
		return report, nil
	}

	openReqs, openTrunc, err := loadOverviewOpenRequests(ctx, tx, openLimit)
	if err != nil {
		return OverviewReport{}, err
	}
	report.OpenTruncated = openTrunc

	doneReqs, doneTrunc, err := loadOverviewDoneRequests(ctx, tx, doneLimit)
	if err != nil {
		return OverviewReport{}, err
	}
	report.DoneRequests = doneReqs
	report.DoneTruncated = doneTrunc

	if err := countOverviewRequestsByProject(ctx, tx, &report, projIndex); err != nil {
		return OverviewReport{}, err
	}
	if len(openReqs) == 0 {
		return report, nil
	}
	if err := enrichOverviewOpenRequests(ctx, tx, asOf, openReqs, &report); err != nil {
		return OverviewReport{}, err
	}
	return report, nil
}

func normalizeOverviewLimits(q OverviewQuery) (openLimit, doneLimit int, err error) {
	openLimit = q.OpenLimit
	if openLimit == 0 {
		openLimit = DefaultOverviewOpenLimit
	}
	if openLimit < 1 || openLimit > MaxOverviewOpenLimit {
		return 0, 0, domain.Invalid("open_limit must be between 1 and 500")
	}
	doneLimit = q.DoneLimit
	if doneLimit < 0 || doneLimit > MaxOverviewDoneLimit {
		return 0, 0, domain.Invalid("done_limit must be between 0 and 200")
	}
	return openLimit, doneLimit, nil
}

func loadOverviewProjects(ctx context.Context, tx *sql.Tx, report *OverviewReport) (map[string]int, error) {
	hasMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	query := "SELECT id, record, 'coordinator' FROM projects WHERE archived=0 ORDER BY lower(coalesce(json_extract(record,'$.name'),'')), id"
	if hasMode {
		query = "SELECT id, record, review_mode FROM projects WHERE archived=0 ORDER BY lower(coalesce(json_extract(record,'$.name'),'')), id"
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	idx := make(map[string]int)
	for rows.Next() {
		var id, mode string
		var raw []byte
		if err := rows.Scan(&id, &raw, &mode); err != nil {
			return nil, err
		}
		var proj domain.Project
		if err := json.Unmarshal(raw, &proj); err != nil {
			return nil, err
		}
		rm := domain.ReviewMode(mode)
		if !domain.ValidReviewMode(rm) {
			rm = domain.ReviewModeCoordinator
		}
		idx[id] = len(report.Projects)
		report.Projects = append(report.Projects, OverviewProject{
			ID:         id,
			Name:       proj.Name,
			ReviewMode: rm,
		})
	}
	return idx, rows.Err()
}

func countOverviewRequestsByProject(ctx context.Context, tx *sql.Tx, report *OverviewReport, idx map[string]int) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT r.project_id,
		       SUM(CASE WHEN json_extract(r.record,'$.state')='done' THEN 0 ELSE 1 END),
		       SUM(CASE WHEN json_extract(r.record,'$.state')='done' THEN 1 ELSE 0 END)
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id
		WHERE p.archived=0
		GROUP BY r.project_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid string
		var openCount, doneCount int
		if err := rows.Scan(&pid, &openCount, &doneCount); err != nil {
			return err
		}
		if i, ok := idx[pid]; ok {
			report.Projects[i].OpenCount = openCount
			report.Projects[i].DoneCount = doneCount
		}
	}
	return rows.Err()
}

func loadOverviewOpenRequests(ctx context.Context, tx *sql.Tx, limit int) ([]domain.Request, bool, error) {
	hasReqCol, err := hasColumn(ctx, tx, "work_requests", "review_required")
	if err != nil {
		return nil, false, err
	}
	hasProjMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, false, err
	}
	query := `SELECT r.record, 0, 'coordinator'
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id
		WHERE p.archived=0 AND json_extract(r.record,'$.state')!='done'
		ORDER BY r.rowid DESC LIMIT ?`
	if hasReqCol && hasProjMode {
		query = `SELECT r.record, r.review_required, p.review_mode
			FROM work_requests r
			JOIN projects p ON p.id=r.project_id
			WHERE p.archived=0 AND json_extract(r.record,'$.state')!='done'
			ORDER BY r.rowid DESC LIMIT ?`
	}
	rows, err := tx.QueryContext(ctx, query, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.Request
	truncated := false
	for rows.Next() {
		if len(out) == limit {
			truncated = true
			break
		}
		var raw []byte
		var reqRequired bool
		var projMode string
		if err := rows.Scan(&raw, &reqRequired, &projMode); err != nil {
			return nil, false, err
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, false, err
		}
		if hasReqCol && hasProjMode {
			req.ReviewRequired = reqRequired || projMode == string(domain.ReviewModeRevmux)
		}
		out = append(out, req)
	}
	return out, truncated, rows.Err()
}

func loadOverviewDoneRequests(ctx context.Context, tx *sql.Tx, limit int) ([]OverviewDoneRequest, bool, error) {
	if limit == 0 {
		return []OverviewDoneRequest{}, false, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT r.record
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id
		WHERE p.archived=0 AND json_extract(r.record,'$.state')='done'
		ORDER BY r.rowid DESC LIMIT ?`, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	out := []OverviewDoneRequest{}
	truncated := false
	for rows.Next() {
		if len(out) == limit {
			truncated = true
			break
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, false, err
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, false, err
		}
		hasSummary := req.Result != nil && strings.TrimSpace(req.Result.Summary) != ""
		out = append(out, OverviewDoneRequest{
			ID:         req.ID,
			ProjectID:  req.ProjectID,
			Goal:       req.Goal,
			State:      req.State,
			HasSummary: hasSummary,
			CreatedAt:  req.CreatedAt,
		})
	}
	return out, truncated, rows.Err()
}

func sqlInClause(ids []string) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return "(" + strings.Join(placeholders, ",") + ")", args
}

func enrichOverviewOpenRequests(ctx context.Context, tx *sql.Tx, asOf time.Time, reqs []domain.Request, report *OverviewReport) error {
	ids := make([]string, len(reqs))
	reqByID := make(map[string]domain.Request, len(reqs))
	for i, r := range reqs {
		ids[i] = r.ID
		reqByID[r.ID] = r
	}
	cardsByReq, cardTotals, cardDone, err := loadOverviewCards(ctx, tx, ids)
	if err != nil {
		return err
	}
	assignsByReq, err := loadOverviewAssignments(ctx, tx, ids)
	if err != nil {
		return err
	}
	turnsByReq, err := loadOverviewTurns(ctx, tx, ids)
	if err != nil {
		return err
	}
	activeRevByReq, latestRevByReq, err := loadOverviewReviews(ctx, tx, ids)
	if err != nil {
		return err
	}
	decsByReq, err := loadOverviewOpenDecisions(ctx, tx, ids)
	if err != nil {
		return err
	}

	for _, req := range reqs {
		or := buildOverviewOpenRequest(req, asOf, cardsByReq[req.ID], cardTotals[req.ID], cardDone[req.ID],
			assignsByReq[req.ID], turnsByReq[req.ID], activeRevByReq[req.ID], latestRevByReq[req.ID], decsByReq[req.ID], report)
		report.OpenRequests = append(report.OpenRequests, or)
	}
	_ = reqByID
	return nil
}

func loadOverviewCards(ctx context.Context, tx *sql.Tx, ids []string) (map[string]map[string]ovCardInfo, map[string]int, map[string]int, error) {
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		"SELECT request_id, id, coalesce(json_extract(record,'$.title'),''), coalesce(json_extract(record,'$.state'),'') FROM request_cards WHERE request_id IN "+inSQL,
		args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string]map[string]ovCardInfo)
	totals := make(map[string]int)
	done := make(map[string]int)
	for rows.Next() {
		var rid, cid, title, state string
		if err := rows.Scan(&rid, &cid, &title, &state); err != nil {
			return nil, nil, nil, err
		}
		if byReq[rid] == nil {
			byReq[rid] = make(map[string]ovCardInfo)
		}
		byReq[rid][cid] = ovCardInfo{title: title, state: state}
		totals[rid]++
		if state == "done" {
			done[rid]++
		}
	}
	return byReq, totals, done, rows.Err()
}

func loadOverviewAssignments(ctx context.Context, tx *sql.Tx, ids []string) (map[string][]ovAssignment, error) {
	exists, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil || !exists {
		return map[string][]ovAssignment{}, err
	}
	hasRetry, err := hasColumn(ctx, tx, "acp_assignments", "setup_retry_count")
	if err != nil {
		return nil, err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	query := "SELECT request_id, participant, wake, consumed, directed, phase, claim, 0, NULL FROM acp_assignments WHERE request_id IN " + inSQL + " ORDER BY rowid"
	if hasRetry {
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		query = "SELECT request_id, participant, wake, consumed, directed, phase, claim, setup_retry_count, setup_retry_after_ms FROM acp_assignments WHERE request_id IN " + inSQL + " ORDER BY rowid"
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string][]ovAssignment)
	for rows.Next() {
		var a ovAssignment
		var directed int
		var retryAfter sql.NullInt64
		if err := rows.Scan(&a.requestID, &a.participant, &a.wake, &a.consumed, &directed, &a.phase, &a.claim, &a.setupRetryCount, &retryAfter); err != nil {
			return nil, err
		}
		a.directed = directed != 0
		if retryAfter.Valid {
			v := retryAfter.Int64
			a.setupRetryAfter = &v
		}
		byReq[a.requestID] = append(byReq[a.requestID], a)
	}
	return byReq, rows.Err()
}

func loadOverviewTurns(ctx context.Context, tx *sql.Tx, ids []string) (map[string][]ovTurn, error) {
	exists, err := hasTable(ctx, tx, "acp_turns")
	if err != nil || !exists {
		return map[string][]ovTurn{}, err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx, `
		SELECT claim_id, request_id, participant, role, status, phase,
		       claimed_at, ended_at, reconciled_at, duration_ms,
		       outcome, failure_kind, stop_reason, blocked, unblocked_at,
		       adapter, configured_model, usage_total_tokens
		FROM acp_turns
		WHERE request_id IN `+inSQL+`
		ORDER BY claimed_at, claim_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string][]ovTurn)
	for rows.Next() {
		var t ovTurn
		var claimedStr string
		var endedStr, reconStr, outcome, failKind, stopReason, unblocked, adapter, model sql.NullString
		var durMS, tok sql.NullInt64
		var blocked int
		if err := rows.Scan(&t.claimID, &t.requestID, &t.participant, &t.role, &t.status, &t.phase,
			&claimedStr, &endedStr, &reconStr, &durMS,
			&outcome, &failKind, &stopReason, &blocked, &unblocked,
			&adapter, &model, &tok); err != nil {
			return nil, err
		}
		t.claimedAt, _ = time.Parse(time.RFC3339Nano, claimedStr)
		t.endedAt = ovParseNullTime(endedStr)
		t.reconciledAt = ovParseNullTime(reconStr)
		t.durationMS = ovNullInt64Ptr(durMS)
		t.outcome = ovNullStringPtr(outcome)
		t.failureKind = ovNullStringPtr(failKind)
		t.stopReason = ovNullStringPtr(stopReason)
		t.blocked = blocked != 0
		t.unblockedAt = ovNullStringPtr(unblocked)
		t.adapter = ovNullStringPtr(adapter)
		t.configuredModel = ovNullStringPtr(model)
		t.totalTokens = ovNullInt64Ptr(tok)
		byReq[t.requestID] = append(byReq[t.requestID], t)
	}
	return byReq, rows.Err()
}

func ovParseNullTime(ns sql.NullString) *time.Time {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, ns.String)
	if err != nil {
		return nil
	}
	return &t
}

func ovNullStringPtr(ns sql.NullString) *string {
	if !ns.Valid || ns.String == "" {
		return nil
	}
	v := ns.String
	return &v
}

func ovNullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func loadOverviewReviews(ctx context.Context, tx *sql.Tx, ids []string) (active, latest map[string]*OverviewReview, err error) {
	active = make(map[string]*OverviewReview)
	latest = make(map[string]*OverviewReview)
	exists, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !exists {
		return active, latest, err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		"SELECT request_id, record FROM request_reviews WHERE request_id IN "+inSQL+" ORDER BY request_id, round ASC",
		args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid string
		var raw []byte
		if err := rows.Scan(&rid, &raw); err != nil {
			return nil, nil, err
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, nil, err
		}
		ov := &OverviewReview{
			ID:          rv.ID,
			Round:       rv.Round,
			Profile:     rv.Profile,
			State:       rv.State,
			GatingCount: rv.GatingCount,
			StopReason:  rv.StopReason,
			CreatedAt:   rv.CreatedAt,
			StartedAt:   rv.StartedAt,
			FinishedAt:  rv.FinishedAt,
		}
		latest[rid] = ov
		if rv.State == domain.RequestReviewPending || rv.State == domain.RequestReviewRunning {
			active[rid] = ov
		}
	}
	return active, latest, rows.Err()
}

func loadOverviewOpenDecisions(ctx context.Context, tx *sql.Tx, ids []string) (map[string][]domain.RequestDecision, error) {
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		"SELECT request_id, record FROM request_decisions WHERE request_id IN "+inSQL+" AND coalesce(json_extract(record,'$.choice'),'')='' ORDER BY rowid ASC",
		args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string][]domain.RequestDecision)
	for rows.Next() {
		var rid string
		var raw []byte
		if err := rows.Scan(&rid, &raw); err != nil {
			return nil, err
		}
		var dec domain.RequestDecision
		if err := json.Unmarshal(raw, &dec); err != nil {
			return nil, err
		}
		if strings.TrimSpace(dec.Choice) != "" {
			continue
		}
		byReq[rid] = append(byReq[rid], dec)
	}
	return byReq, rows.Err()
}

func buildOverviewOpenRequest(
	req domain.Request,
	asOf time.Time,
	cards map[string]ovCardInfo,
	cardsTotal, cardsDone int,
	assigns []ovAssignment,
	turns []ovTurn,
	activeRev, latestRev *OverviewReview,
	openDecs []domain.RequestDecision,
	report *OverviewReport,
) OverviewOpenRequest {
	or := OverviewOpenRequest{
		ID:             req.ID,
		ProjectID:      req.ProjectID,
		Goal:           req.Goal,
		State:          req.State,
		ReviewRequired: req.ReviewRequired,
		CreatedAt:      req.CreatedAt,
		CardsTotal:     cardsTotal,
		CardsDone:      cardsDone,
		ActiveReview:   activeRev,
		LatestReview:   latestRev,
		Usage:          computeOverviewUsage(turns, asOf),
		OpenQuestions:  len(openDecs),
	}
	if createdAt, err := time.Parse(time.RFC3339Nano, req.CreatedAt); err == nil {
		el := max(int64(0), asOf.Sub(createdAt).Milliseconds())
		or.ElapsedMS = &el
	}

	openByClaim := make(map[string]ovTurn)
	for _, t := range turns {
		if t.status == "open" {
			openByClaim[t.claimID] = t
		}
	}

	for _, dec := range openDecs {
		el := int64(0)
		if created, err := time.Parse(time.RFC3339Nano, dec.CreatedAt); err == nil {
			el = max(int64(0), asOf.Sub(created).Milliseconds())
		}
		opts := dec.Options
		if opts == nil {
			opts = []string{}
		}
		report.OpenQuestions = append(report.OpenQuestions, OverviewQuestion{
			DecisionID:     dec.ID,
			ProjectID:      req.ProjectID,
			RequestID:      req.ID,
			RequestGoal:    req.Goal,
			Author:         dec.Author,
			AuthorModel:    unambiguousAuthorModel(turns, dec.Author),
			Question:       dec.Question,
			Scope:          dec.Scope,
			Options:        opts,
			Recommendation: dec.Recommendation,
			CreatedAt:      dec.CreatedAt,
			ElapsedMS:      el,
		})
	}

	hasBlocked := false
	for _, a := range assigns {
		switch a.phase {
		case "setup", "running":
			if or.Running == nil {
				or.Running = buildOverviewRunning(a, openByClaim[a.claim], cards, asOf)
			}
		case "blocked":
			hasBlocked = true
			or.ActiveBlockers++
			blk := buildOverviewBlocker(req, a, turns, cards, latestRev, asOf)
			report.Blockers = append(report.Blockers, blk)
		case "idle":
			if or.Queued == nil && !hasBlocked && len(openDecs) == 0 && isOverviewQueued(a, req.State, cards) {
				or.Queued = buildOverviewQueued(a, cards)
			}
		}
	}
	return or
}

func computeOverviewUsage(turns []ovTurn, asOf time.Time) OverviewUsage {
	u := OverviewUsage{ACPTurns: len(turns)}
	var tokSum int64
	hasTok := false
	var activeSum int64
	hasActive := false
	for _, t := range turns {
		if t.totalTokens != nil {
			hasTok = true
			u.ReportedTurns++
			if !u.Overflow {
				if *t.totalTokens > math.MaxInt64-tokSum {
					u.Overflow = true
				} else {
					tokSum += *t.totalTokens
				}
			}
		} else {
			u.MissingTurns++
		}
		switch {
		case t.durationMS != nil:
			hasActive = true
			activeSum += *t.durationMS
		case t.status == "open" && !t.claimedAt.IsZero():
			hasActive = true
			activeSum += max(int64(0), asOf.Sub(t.claimedAt).Milliseconds())
		default:
			u.UnknownDurationTurns++
		}
	}
	if hasTok && !u.Overflow {
		u.TotalTokens = &tokSum
	}
	if hasActive {
		u.ActiveMS = &activeSum
	}
	return u
}

func unambiguousAuthorModel(turns []ovTurn, author string) *string {
	var found string
	for _, t := range turns {
		if t.participant != author {
			continue
		}
		if t.configuredModel == nil || *t.configuredModel == "" {
			continue
		}
		if found == "" {
			found = *t.configuredModel
		} else if found != *t.configuredModel {
			return nil
		}
	}
	if found == "" {
		return nil
	}
	return &found
}

func buildOverviewRunning(a ovAssignment, turn ovTurn, cards map[string]ovCardInfo, asOf time.Time) *OverviewRunning {
	role, cardID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	r := &OverviewRunning{
		Participant:     a.participant,
		Role:            role,
		CardID:          cardID,
		CardTitle:       cardTitle,
		CardStage:       cardStage,
		TurnPhase:       a.phase,
		Adapter:         turn.adapter,
		ConfiguredModel: turn.configuredModel,
	}
	if !turn.claimedAt.IsZero() {
		el := max(int64(0), asOf.Sub(turn.claimedAt).Milliseconds())
		r.ElapsedMS = &el
	}
	return r
}

func buildOverviewQueued(a ovAssignment, cards map[string]ovCardInfo) *OverviewQueued {
	role, cardID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	reason := "ready_for_slot"
	if a.setupRetryAfter != nil {
		reason = "setup_retry_backoff"
	}
	return &OverviewQueued{
		Participant:     a.participant,
		Role:            role,
		CardID:          cardID,
		CardTitle:       cardTitle,
		CardStage:       cardStage,
		QueueReason:     reason,
		SetupRetryCount: a.setupRetryCount,
	}
}

func isOverviewQueued(a ovAssignment, reqState string, cards map[string]ovCardInfo) bool {
	if a.setupRetryAfter != nil {
		return true
	}
	if a.participant == domain.Coordinator {
		return a.directed || a.wake > a.consumed
	}
	if reqState != "in_progress" {
		return false
	}
	c, ok := cards[a.participant]
	if !ok {
		return false
	}
	return a.directed || (a.wake > a.consumed && (c.state == "planned" || c.state == "development"))
}

func buildOverviewBlocker(
	req domain.Request,
	a ovAssignment,
	turns []ovTurn,
	cards map[string]ovCardInfo,
	latestRev *OverviewReview,
	asOf time.Time,
) OverviewBlocker {
	role, cardID, cardTitle, _ := overviewRoleCard(a.participant, cards)
	var blkTurn *ovTurn
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].participant == a.participant && turns[i].blocked && turns[i].unblockedAt == nil {
			t := turns[i]
			blkTurn = &t
			break
		}
	}

	b := OverviewBlocker{
		ProjectID:   req.ProjectID,
		RequestID:   req.ID,
		RequestGoal: req.Goal,
		Participant: a.participant,
		Role:        role,
		CardID:      cardID,
		CardTitle:   cardTitle,
		BlockSource: domain.RequestBlockSourceACP,
		BlockerKind: "assignment_blocked",
	}

	if a.participant == domain.Coordinator && isReviewBlockerNewer(latestRev, blkTurn) {
		b.BlockSource = domain.RequestBlockSourceReview
		b.BlockerKind = "review_" + string(latestRev.State)
		b.Review = latestRev
		if latestRev.StopReason != "" {
			sr := latestRev.StopReason
			b.StopReason = &sr
		}
		sinceStr := latestRev.FinishedAt
		if sinceStr == "" {
			sinceStr = latestRev.CreatedAt
		}
		if sinceStr != "" {
			b.BlockedSince = &sinceStr
			if ts, err := time.Parse(time.RFC3339Nano, sinceStr); err == nil {
				el := max(int64(0), asOf.Sub(ts).Milliseconds())
				b.ElapsedMS = &el
			}
		}
		return b
	}

	if blkTurn != nil {
		b.BlockerKind = classifyOverviewBlockerKind(blkTurn)
		b.Outcome = blkTurn.outcome
		b.FailureKind = blkTurn.failureKind
		b.StopReason = blkTurn.stopReason
		ph := blkTurn.phase
		b.TurnPhase = &ph
		b.Adapter = blkTurn.adapter
		b.ConfiguredModel = blkTurn.configuredModel
		since := blkTurn.endedAt
		if since == nil {
			since = blkTurn.reconciledAt
		}
		if since != nil {
			s := since.Format(time.RFC3339Nano)
			b.BlockedSince = &s
			el := max(int64(0), asOf.Sub(*since).Milliseconds())
			b.ElapsedMS = &el
		}
	}
	return b
}

func isReviewBlockerNewer(rev *OverviewReview, blkTurn *ovTurn) bool {
	if rev == nil || !domain.ValidRequestBlockReviewState(string(rev.State)) {
		return false
	}
	if blkTurn == nil {
		return true
	}
	revTimeStr := rev.FinishedAt
	if revTimeStr == "" {
		revTimeStr = rev.CreatedAt
	}
	revTime, err := time.Parse(time.RFC3339Nano, revTimeStr)
	if err != nil {
		return false
	}
	turnTime := blkTurn.endedAt
	if turnTime == nil {
		turnTime = blkTurn.reconciledAt
	}
	if turnTime == nil {
		return true
	}
	return !revTime.Before(*turnTime)
}

func classifyOverviewBlockerKind(t *ovTurn) string {
	if t.failureKind != nil && *t.failureKind == "daemon_restart" {
		return "daemon_restart"
	}
	if t.outcome != nil {
		switch *t.outcome {
		case "timeout":
			return "timeout"
		case "failed_start":
			return "setup_failure"
		case "stalled":
			return "stalled"
		case "interrupted":
			return "turn_interrupted"
		}
	}
	return "assignment_blocked"
}

func overviewRoleCard(participant string, cards map[string]ovCardInfo) (role string, cardID, cardTitle, cardStage *string) {
	if participant == domain.Coordinator {
		return domain.Coordinator, nil, nil, nil
	}
	cid := participant
	var title, stage *string
	if c, ok := cards[participant]; ok {
		if c.title != "" {
			t := c.title
			title = &t
		}
		if c.state != "" {
			s := c.state
			stage = &s
		}
	}
	return "developer", &cid, title, stage
}
