package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultOverviewOpenLimit     = 200
	MaxOverviewOpenLimit         = 500
	DefaultOverviewQueueLimit    = 50
	MaxOverviewQueueLimit        = 200
	DefaultOverviewDoneLimit     = 50
	MaxOverviewDoneLimit         = 200
	DefaultOverviewQuestionLimit = 200
	MaxOverviewQuestionLimit     = 500

	overviewGoalPreviewRunes     = 512
	overviewQuestionPreviewRunes = 256
)

func migrateOverviewIndexes(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 21 {
		if _, err := tx.ExecContext(ctx, overviewIndexesSchema); err != nil {
			return fmt.Errorf("upgrade overview indexes schema: %w", err)
		}
	}
	return nil
}

// OverviewQuery bounds the current-state owner overview read.
type OverviewQuery struct {
	OpenLimit     int
	QueueLimit    int
	OmitQueue     bool
	DoneLimit     int
	QuestionLimit int
	OmitQuestions bool
	OpenAfter     string
	QuestionAfter int64
	Closed        string
	AsOf          time.Time
}

// OverviewProject summarizes one active project without scanning closed history.
type OverviewProject struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	ReviewMode        domain.ReviewMode `json:"review_mode"`
	HasRequests       bool              `json:"has_requests"`
	OpenCount         int               `json:"open_count"`
	OpenQuestionCount int               `json:"open_question_count"`
}

// OverviewRunning describes an active ACP turn on an open request.
type OverviewRunning struct {
	ClaimID         string            `json:"claim_id"`
	Participant     string            `json:"participant"`
	Role            string            `json:"role"`
	CardID          *string           `json:"card_id"`
	CardShortID     int64             `json:"card_short_id,omitempty"`
	CardTitle       *string           `json:"card_title"`
	CardStage       *string           `json:"card_stage"`
	TurnPhase       string            `json:"turn_phase"`
	Adapter         *string           `json:"adapter"`
	ConfiguredModel *string           `json:"configured_model"`
	ElapsedMS       *int64            `json:"elapsed_ms"`
	LastActivity    *OverviewActivity `json:"last_activity,omitempty"`
}

type OverviewActivity struct {
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	ObservedAt string `json:"observed_at"`
	AgeMS      int64  `json:"age_ms"`
}

// OverviewQueued describes an idle eligible assignment waiting for a slot or setup retry backoff.
type OverviewQueued struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          *string `json:"card_id"`
	CardShortID     int64   `json:"card_short_id,omitempty"`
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
	Revision    string                    `json:"revision,omitempty"`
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
	ID             string                      `json:"id"`
	ShortID        int64                       `json:"short_id,omitempty"`
	ProjectID      string                      `json:"project_id"`
	Goal           string                      `json:"goal"`
	State          string                      `json:"state"`
	ReviewRequired bool                        `json:"review_required"`
	CreatedAt      string                      `json:"created_at"`
	ElapsedMS      *int64                      `json:"elapsed_ms"`
	CardsTotal     int                         `json:"cards_total"`
	CardsDone      int                         `json:"cards_done"`
	CardVersionSum int64                       `json:"card_version_sum"`
	Running        *OverviewRunning            `json:"running"`
	Queued         *OverviewQueued             `json:"queued"`
	ActiveReview   *OverviewReview             `json:"active_review"`
	LatestReview   *OverviewReview             `json:"latest_review"`
	Usage          OverviewUsage               `json:"usage"`
	OpenQuestions  int                         `json:"open_questions"`
	ActiveBlockers int                         `json:"active_blockers"`
	PlanApproval   *domain.RequestPlanApproval `json:"plan_approval,omitempty"`
}

// OverviewDoneRequest describes one recent completed request.
type OverviewDoneRequest struct {
	ID         string `json:"id"`
	ShortID    int64  `json:"short_id,omitempty"`
	ProjectID  string `json:"project_id"`
	Goal       string `json:"goal"`
	State      string `json:"state"`
	HasSummary bool   `json:"has_summary"`
	CreatedAt  string `json:"created_at"`
}

// OverviewQuestion is a compact summary of one unanswered owner decision on an
// open request. Full options, scope, and recommendation are loaded on demand
// via GET /acp/v1/requests/{id}/decisions so many large decisions on one request
// can never overflow the overview response cap.
type OverviewQuestion struct {
	DecisionID     string  `json:"decision_id"`
	ProjectID      string  `json:"project_id"`
	RequestID      string  `json:"request_id"`
	RequestShortID int64   `json:"request_short_id,omitempty"`
	RequestGoal    string  `json:"request_goal"`
	Author         string  `json:"author"`
	AuthorModel    *string `json:"author_model"`
	Question       string  `json:"question"`
	CreatedAt      string  `json:"created_at"`
	ElapsedMS      int64   `json:"elapsed_ms"`
}

// OverviewBlocker describes an active ACP or revmux review blocker on an open request.
type OverviewBlocker struct {
	ProjectID       string          `json:"project_id"`
	RequestID       string          `json:"request_id"`
	RequestShortID  int64           `json:"request_short_id,omitempty"`
	RequestGoal     string          `json:"request_goal"`
	Participant     string          `json:"participant"`
	Role            string          `json:"role"`
	CardID          *string         `json:"card_id"`
	CardShortID     int64           `json:"card_short_id,omitempty"`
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
	AsOf               string                `json:"as_of"`
	Projects           []OverviewProject     `json:"projects"`
	OpenRequests       []OverviewOpenRequest `json:"open_requests"`
	QueuedRequests     []OverviewOpenRequest `json:"queued_requests"`
	DoneRequests       []OverviewDoneRequest `json:"done_requests"`
	OpenQuestions      []OverviewQuestion    `json:"open_questions"`
	Blockers           []OverviewBlocker     `json:"blockers"`
	TotalOpenQuestions int                   `json:"total_open_questions"`
	OpenTruncated      bool                  `json:"open_truncated"`
	AttentionTruncated bool                  `json:"attention_truncated"`
	ActiveTruncated    bool                  `json:"active_truncated"`
	QuestionsTruncated bool                  `json:"questions_truncated"`
	QueuedTruncated    bool                  `json:"queued_truncated"`
	OpenNextAfter      string                `json:"open_next_after,omitempty"`
	QuestionNextAfter  int64                 `json:"question_next_after,omitempty"`
	DoneTruncated      bool                  `json:"done_truncated"`
}

type overviewCursor struct {
	tier   int
	rowid  int64
	active bool
}

type ovPickedRow struct {
	tier  int
	rowid int64
}

type ovCardInfo struct {
	id              string
	shortID         int64
	version         int64
	title           string
	state           string
	developer       string
	consultation    string
	reviewStatus    string
	reviewRound     int
	revision        string
	deliverableKind string
	acceptance      *domain.CardAcceptance
	dependsOn       []string
}

func ovCardsToDomainMap(cards map[string]ovCardInfo) map[string]domain.RequestCard {
	out := make(map[string]domain.RequestCard, len(cards))
	for id, c := range cards {
		cid := c.id
		if cid == "" {
			cid = id
		}
		out[cid] = domain.RequestCard{
			ID:           cid,
			Title:        c.title,
			Developer:    c.developer,
			DependsOn:    c.dependsOn,
			State:        c.state,
			Consultation: c.consultation,
			ReviewStatus: c.reviewStatus,
			ReviewRound:  c.reviewRound,
			Acceptance:   c.acceptance,
			Revision:     c.revision,
			Version:      c.version,
		}
	}
	return out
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
	activity        domain.ACPActivity
	activityAt      string
}

type ovRawQuestion struct {
	rowid       int64
	requestID   string
	projectID   string
	requestGoal string
	decision    domain.RequestDecision
}

type normalizedOverviewQuery struct {
	openLimit     int
	queueLimit    int
	doneLimit     int
	questionLimit int
	cur           overviewCursor
	questionAfter int64
	closed        string
}

// ValidOverviewCursor reports whether raw is a valid canonical open_after cursor ("<tier>:<rowid>").
func ValidOverviewCursor(raw string) bool {
	if raw == "" {
		return false
	}
	_, err := parseOverviewCursor(raw)
	return err == nil
}

func parseOverviewCursor(raw string) (overviewCursor, error) {
	if raw == "" {
		return overviewCursor{}, nil
	}
	tierStr, rowStr, ok := strings.Cut(raw, ":")
	if !ok || strings.Contains(rowStr, ":") {
		return overviewCursor{}, domain.Invalid("invalid open_after cursor")
	}
	if tierStr != "1" && tierStr != "2" && tierStr != "3" {
		return overviewCursor{}, domain.Invalid("invalid open_after cursor")
	}
	rowid, err := strconv.ParseInt(rowStr, 10, 64)
	if err != nil || rowid < 1 || strconv.FormatInt(rowid, 10) != rowStr {
		return overviewCursor{}, domain.Invalid("invalid open_after cursor")
	}
	return overviewCursor{
		tier:   int(tierStr[0] - '0'),
		rowid:  rowid,
		active: true,
	}, nil
}

func truncateOverviewPreview(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx] + "…"
		}
		count++
	}
	return s
}

// Overview computes a bounded current-state overview across all active projects
// using partial indexes so refresh cost never grows with closed request history.
// Open requests (tiers 1..3: attention, live executors, other in_progress),
// queued todo requests (independent reserved slice), compact open questions
// (independent cursor pagination), and recent done requests are each bounded
// independently so neither many questions on one request nor many in_progress
// items can hide live executors, other projects, or queued todo items.
func (s *Store) Overview(ctx context.Context, q OverviewQuery) (OverviewReport, error) {
	nq, err := normalizeOverviewQuery(q)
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
		AsOf:           asOf.Format(time.RFC3339Nano),
		Projects:       []OverviewProject{},
		OpenRequests:   []OverviewOpenRequest{},
		QueuedRequests: []OverviewOpenRequest{},
		DoneRequests:   []OverviewDoneRequest{},
		OpenQuestions:  []OverviewQuestion{},
		Blockers:       []OverviewBlocker{},
	}

	projIndex, err := loadOverviewProjects(ctx, tx, &report)
	if err != nil {
		return OverviewReport{}, err
	}
	if len(report.Projects) == 0 {
		return report, nil
	}

	if err := loadOverviewProjectOpenCounts(ctx, tx, &report, projIndex); err != nil {
		return OverviewReport{}, err
	}

	openQByReq, totalOpenQ, err := loadOverviewOpenQuestionCounts(ctx, tx, &report, projIndex)
	if err != nil {
		return OverviewReport{}, err
	}
	report.TotalOpenQuestions = totalOpenQ

	tier1Set, tier2LiveSet, err := loadOverviewPrioritySets(ctx, tx)
	if err != nil {
		return OverviewReport{}, err
	}

	openReqs, openTrunc, attnTrunc, activeTrunc, nextAfter, err := loadOverviewOpenRequests(ctx, tx, nq.openLimit, nq.cur, tier1Set, tier2LiveSet)
	if err != nil {
		return OverviewReport{}, err
	}
	report.OpenTruncated = openTrunc
	report.AttentionTruncated = attnTrunc
	report.ActiveTruncated = activeTrunc
	report.OpenNextAfter = nextAfter

	queuedReqs, queuedTrunc, err := loadOverviewQueuedRequests(ctx, tx, nq.queueLimit, tier1Set, tier2LiveSet)
	if err != nil {
		return OverviewReport{}, err
	}
	report.QueuedTruncated = queuedTrunc

	rawQuestions, qTrunc, qNextAfter, err := loadOverviewOpenQuestionsPage(ctx, tx, nq.questionLimit, nq.questionAfter)
	if err != nil {
		return OverviewReport{}, err
	}
	report.QuestionsTruncated = qTrunc
	report.QuestionNextAfter = qNextAfter

	doneReqs, doneTrunc, err := loadOverviewDoneRequests(ctx, tx, nq.doneLimit, nq.closed, asOf)
	if err != nil {
		return OverviewReport{}, err
	}
	report.DoneRequests = doneReqs
	report.DoneTruncated = doneTrunc

	if err := enrichOverviewSections(ctx, tx, asOf, openReqs, queuedReqs, rawQuestions, openQByReq, &report); err != nil {
		return OverviewReport{}, err
	}
	return report, nil
}

func normalizeOverviewQuery(q OverviewQuery) (normalizedOverviewQuery, error) {
	openLimit := q.OpenLimit
	if openLimit == 0 {
		openLimit = DefaultOverviewOpenLimit
	}
	if openLimit < 1 || openLimit > MaxOverviewOpenLimit {
		return normalizedOverviewQuery{}, domain.Invalid("open_limit must be between 1 and 500")
	}
	queueLimit := q.QueueLimit
	if q.OmitQueue {
		queueLimit = 0
	} else if queueLimit == 0 {
		queueLimit = DefaultOverviewQueueLimit
	}
	if queueLimit < 0 || queueLimit > MaxOverviewQueueLimit {
		return normalizedOverviewQuery{}, domain.Invalid("queue_limit must be between 0 and 200")
	}
	doneLimit := q.DoneLimit
	if doneLimit < 0 || doneLimit > MaxOverviewDoneLimit {
		return normalizedOverviewQuery{}, domain.Invalid("done_limit must be between 0 and 200")
	}
	questionLimit := q.QuestionLimit
	if q.OmitQuestions {
		questionLimit = 0
	} else if questionLimit == 0 {
		questionLimit = DefaultOverviewQuestionLimit
	}
	if questionLimit < 0 || questionLimit > MaxOverviewQuestionLimit {
		return normalizedOverviewQuery{}, domain.Invalid("question_limit must be between 0 and 500")
	}
	if q.QuestionAfter < 0 {
		return normalizedOverviewQuery{}, domain.Invalid("invalid question_after cursor")
	}
	cur, err := parseOverviewCursor(q.OpenAfter)
	if err != nil {
		return normalizedOverviewQuery{}, err
	}
	closed, err := normalizeClosedFilter(q.Closed)
	if err != nil {
		return normalizedOverviewQuery{}, err
	}
	return normalizedOverviewQuery{
		openLimit:     openLimit,
		queueLimit:    queueLimit,
		doneLimit:     doneLimit,
		questionLimit: questionLimit,
		cur:           cur,
		questionAfter: q.QuestionAfter,
		closed:        closed,
	}, nil
}

func loadOverviewProjects(ctx context.Context, tx *sql.Tx, report *OverviewReport) (map[string]int, error) {
	hasMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	query := `SELECT p.id, p.record, 'coordinator',
		       EXISTS(SELECT 1 FROM work_requests r WHERE r.project_id=p.id)
		FROM projects p
		WHERE p.archived=0
		ORDER BY lower(coalesce(json_extract(p.record,'$.name'),'')), p.id`
	if hasMode {
		query = `SELECT p.id, p.record, p.review_mode,
			       EXISTS(SELECT 1 FROM work_requests r WHERE r.project_id=p.id)
			FROM projects p
			WHERE p.archived=0
			ORDER BY lower(coalesce(json_extract(p.record,'$.name'),'')), p.id`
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
		var hasReqs bool
		if err := rows.Scan(&id, &raw, &mode, &hasReqs); err != nil {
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
			ID:          id,
			Name:        proj.Name,
			ReviewMode:  rm,
			HasRequests: hasReqs,
		})
	}
	return idx, rows.Err()
}

// loadOverviewProjectOpenCounts counts open requests per active project using the
// partial covering index work_requests_open_project without touching closed rows.
func loadOverviewProjectOpenCounts(ctx context.Context, tx *sql.Tx, report *OverviewReport, idx map[string]int) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT r.project_id, count(*)
		FROM work_requests r
		CROSS JOIN projects p ON p.id=r.project_id
		WHERE p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')
		GROUP BY r.project_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var pid string
		var openCount int
		if err := rows.Scan(&pid, &openCount); err != nil {
			return err
		}
		if i, ok := idx[pid]; ok {
			report.Projects[i].OpenCount = openCount
		}
	}
	return rows.Err()
}

// loadOverviewOpenQuestionCounts counts unanswered decisions per open request
// and per active project via partial index request_decisions_open.
func loadOverviewOpenQuestionCounts(ctx context.Context, tx *sql.Tx, report *OverviewReport, idx map[string]int) (map[string]int, int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.request_id, r.project_id, count(*)
		FROM request_decisions d
		JOIN work_requests r ON r.id=d.request_id
		JOIN projects p ON p.id=r.project_id
		WHERE coalesce(json_extract(d.record,'$.choice'),'')=''
		  AND p.archived=0
		  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
		GROUP BY d.request_id, r.project_id`)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string]int)
	total := 0
	for rows.Next() {
		var rid, pid string
		var cnt int
		if err := rows.Scan(&rid, &pid, &cnt); err != nil {
			return nil, 0, err
		}
		byReq[rid] = cnt
		total += cnt
		if i, ok := idx[pid]; ok {
			report.Projects[i].OpenQuestionCount += cnt
		}
	}
	return byReq, total, rows.Err()
}

func loadOverviewPrioritySets(ctx context.Context, tx *sql.Tx) (tier1Set, tier2LiveSet map[int64]bool, err error) {
	tier1Set, err = loadOverviewTier1RowIDs(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	tier2LiveSet, err = loadOverviewTier2LiveRowIDs(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	return tier1Set, tier2LiveSet, nil
}

func loadOverviewOpenRequests(
	ctx context.Context,
	tx *sql.Tx,
	limit int,
	cur overviewCursor,
	tier1Set, tier2LiveSet map[int64]bool,
) (reqs []domain.Request, openTrunc, attnTrunc, activeTrunc bool, nextAfter string, err error) {
	picked, openTrunc, attnTrunc, activeTrunc, nextAfter, err := selectOverviewOpenRowIDs(ctx, tx, limit, cur, tier1Set, tier2LiveSet)
	if err != nil || len(picked) == 0 {
		return nil, openTrunc, attnTrunc, activeTrunc, nextAfter, err
	}
	reqs, err = loadOverviewRequestsByRowIDs(ctx, tx, picked)
	if err != nil {
		return nil, false, false, false, "", err
	}
	return reqs, openTrunc, attnTrunc, activeTrunc, nextAfter, nil
}

func loadOverviewQueuedRequests(
	ctx context.Context,
	tx *sql.Tx,
	limit int,
	tier1Set, tier2LiveSet map[int64]bool,
) ([]domain.Request, bool, error) {
	if limit == 0 {
		return nil, false, nil
	}
	rowIDs, err := loadOverviewQueuedRowIDs(ctx, tx, limit+1, tier1Set, tier2LiveSet)
	if err != nil {
		return nil, false, err
	}
	truncated := false
	if len(rowIDs) > limit {
		truncated = true
		rowIDs = rowIDs[:limit]
	}
	if len(rowIDs) == 0 {
		return nil, false, nil
	}
	picked := make([]ovPickedRow, len(rowIDs))
	for i, rid := range rowIDs {
		picked[i] = ovPickedRow{tier: 4, rowid: rid}
	}
	reqs, err := loadOverviewRequestsByRowIDs(ctx, tx, picked)
	if err != nil {
		return nil, false, err
	}
	return reqs, truncated, nil
}

func appendOverviewPickedTier(picked []ovPickedRow, tier int, rowIDs []int64, limit int) []ovPickedRow {
	for _, rid := range rowIDs {
		picked = append(picked, ovPickedRow{tier: tier, rowid: rid})
		if len(picked) > limit {
			break
		}
	}
	return picked
}

func selectOverviewTier2RowIDs(tier1Set, tier2LiveSet map[int64]bool, cur overviewCursor) []int64 {
	tier2Only := make(map[int64]bool, len(tier2LiveSet))
	for rid := range tier2LiveSet {
		if !tier1Set[rid] {
			tier2Only[rid] = true
		}
	}
	return sortedRowIDsDescAfter(tier2Only, cur, 2)
}

// selectOverviewOpenRowIDs partitions active/attention open requests into 3 disjoint priority tiers:
//
//	tier 1: attention (unanswered owner decisions or blocked ACP assignments)
//	tier 2: live executors (setup/running ACP turns or pending/running revmux reviews)
//	tier 3: other in_progress requests
//
// Plain queued todo requests are served in a separate reserved slice (queued_requests).
// ActiveTruncated is true whenever tier 1 or tier 2 still has unreturned items beyond limit.
func selectOverviewOpenRowIDs(
	ctx context.Context,
	tx *sql.Tx,
	limit int,
	cur overviewCursor,
	tier1Set, tier2LiveSet map[int64]bool,
) (picked []ovPickedRow, openTrunc, attnTrunc, activeTrunc bool, nextAfter string, err error) {
	if !cur.active || cur.tier == 1 {
		picked = appendOverviewPickedTier(picked, 1, sortedRowIDsDescAfter(tier1Set, cur, 1), limit)
	}

	if len(picked) <= limit && (!cur.active || cur.tier <= 2) {
		picked = appendOverviewPickedTier(picked, 2, selectOverviewTier2RowIDs(tier1Set, tier2LiveSet, cur), limit)
	}

	if len(picked) <= limit && (!cur.active || cur.tier <= 3) {
		tier3, err := loadOverviewTier3InProgressRowIDs(ctx, tx, (limit+1)-len(picked), cur, tier1Set, tier2LiveSet)
		if err != nil {
			return nil, false, false, false, "", err
		}
		picked = appendOverviewPickedTier(picked, 3, tier3, limit)
	}

	if len(picked) > limit {
		overflow := picked[limit]
		picked = picked[:limit]
		return picked, true, overflow.tier == 1, overflow.tier <= 2, formatOverviewCursor(picked[limit-1]), nil
	}
	return picked, false, false, false, "", nil
}

func formatOverviewCursor(row ovPickedRow) string {
	return fmt.Sprintf("%d:%d", row.tier, row.rowid)
}

func sortedRowIDsDescAfter(set map[int64]bool, cur overviewCursor, tier int) []int64 {
	if len(set) == 0 {
		return nil
	}
	out := make([]int64, 0, len(set))
	for rid := range set {
		if cur.active && cur.tier == tier && rid >= cur.rowid {
			continue
		}
		out = append(out, rid)
	}
	slices.SortFunc(out, func(a, b int64) int {
		switch {
		case a > b:
			return -1
		case a < b:
			return 1
		default:
			return 0
		}
	})
	return out
}

func scanRowIDSet(ctx context.Context, tx *sql.Tx, query string, dst map[int64]bool, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			return err
		}
		dst[rid] = true
	}
	return rows.Err()
}

// loadOverviewTier1RowIDs finds all open requests in active projects with either
// an unanswered owner decision or a blocked ACP assignment, using partial indexes.
func loadOverviewTier1RowIDs(ctx context.Context, tx *sql.Tx) (map[int64]bool, error) {
	set := make(map[int64]bool)
	if err := scanRowIDSet(ctx, tx, `
		SELECT DISTINCT r.rowid
		FROM request_decisions d
		JOIN work_requests r ON r.id=d.request_id
		JOIN projects p ON p.id=r.project_id
		WHERE coalesce(json_extract(d.record,'$.choice'),'')=''
		  AND p.archived=0
		  AND json_extract(r.record,'$.state') IN ('todo','in_progress')`, set); err != nil {
		return nil, err
	}
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil {
		return nil, err
	}
	if hasACP {
		if err := scanRowIDSet(ctx, tx, `
			SELECT DISTINCT r.rowid
			FROM acp_assignments a
			JOIN work_requests r ON r.id=a.request_id
			JOIN projects p ON p.id=r.project_id
			WHERE a.phase!='idle' AND a.phase='blocked'
			  AND p.archived=0
			  AND json_extract(r.record,'$.state') IN ('todo','in_progress')`, set); err != nil {
			return nil, err
		}
	}
	if err := scanRowIDSet(ctx, tx, `
		SELECT r.rowid
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id
		WHERE p.archived=0
		  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
		  AND json_extract(r.record,'$.plan_approval.required') = 1
		  AND json_extract(r.record,'$.plan_approval.status') IN ('awaiting_approval','research_blocked')`, set); err != nil {
		return nil, err
	}
	return set, nil
}

// loadOverviewTier2LiveRowIDs finds open requests with an active ACP turn
// (setup/running) or an active revmux review (pending/running) via partial indexes.
func loadOverviewTier2LiveRowIDs(ctx context.Context, tx *sql.Tx) (map[int64]bool, error) {
	set := make(map[int64]bool)
	hasACP, err := hasTable(ctx, tx, "acp_assignments")
	if err != nil {
		return nil, err
	}
	if hasACP {
		if err := scanRowIDSet(ctx, tx, `
			SELECT DISTINCT r.rowid
			FROM acp_assignments a
			JOIN work_requests r ON r.id=a.request_id
			JOIN projects p ON p.id=r.project_id
			WHERE a.phase!='idle' AND a.phase IN ('setup','running')
			  AND p.archived=0
			  AND json_extract(r.record,'$.state') IN ('todo','in_progress')`, set); err != nil {
			return nil, err
		}
	}
	hasRev, err := hasTable(ctx, tx, "request_reviews")
	if err != nil {
		return nil, err
	}
	if hasRev {
		if err := scanRowIDSet(ctx, tx, `
			SELECT DISTINCT r.rowid
			FROM request_reviews rv
			JOIN work_requests r ON r.id=rv.request_id
			JOIN projects p ON p.id=r.project_id
			WHERE rv.state IN ('pending','running')
			  AND p.archived=0
			  AND json_extract(r.record,'$.state') IN ('todo','in_progress')`, set); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func loadOverviewTier3InProgressRowIDs(ctx context.Context, tx *sql.Tx, need int, cur overviewCursor, tier1Set, tier2LiveSet map[int64]bool) ([]int64, error) {
	if need <= 0 {
		return nil, nil
	}
	var rows *sql.Rows
	var err error
	if cur.active && cur.tier == 3 {
		rows, err = tx.QueryContext(ctx, `
			SELECT r.rowid
			FROM work_requests r
			CROSS JOIN projects p ON p.id=r.project_id
			WHERE (json_extract(r.record,'$.state')='in_progress')=1
			  AND json_extract(r.record,'$.state')='in_progress'
			  AND p.archived=0
			  AND r.rowid < ?
			ORDER BY r.rowid DESC`, cur.rowid)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT r.rowid
			FROM work_requests r
			CROSS JOIN projects p ON p.id=r.project_id
			WHERE (json_extract(r.record,'$.state')='in_progress')=1
			  AND json_extract(r.record,'$.state')='in_progress'
			  AND p.archived=0
			ORDER BY r.rowid DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			return nil, err
		}
		if tier1Set[rid] || tier2LiveSet[rid] {
			continue
		}
		out = append(out, rid)
		if len(out) >= need {
			break
		}
	}
	return out, rows.Err()
}

func loadOverviewQueuedRowIDs(ctx context.Context, tx *sql.Tx, need int, tier1Set, tier2LiveSet map[int64]bool) ([]int64, error) {
	if need <= 0 {
		return nil, nil
	}
	hasMT, err := hasTable(ctx, tx, "merge_train_items")
	if err != nil {
		return nil, err
	}
	query := `
		SELECT r.rowid
		FROM work_requests r
		CROSS JOIN projects p ON p.id=r.project_id
		WHERE (json_extract(r.record,'$.state') IN ('todo','in_progress'))=1
		  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
		  AND json_extract(r.record,'$.state')!='in_progress'
		  AND p.archived=0`
	if hasMT {
		query += `
		  AND NOT ` + legacyFrozenMergeTrainTodoSQL
	}
	query += `
		ORDER BY r.rowid DESC`
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			return nil, err
		}
		if tier1Set[rid] || tier2LiveSet[rid] {
			continue
		}
		out = append(out, rid)
		if len(out) >= need {
			break
		}
	}
	return out, rows.Err()
}

const overviewQuestionPageSQL = `SELECT d.rowid, d.request_id, r.project_id,
       coalesce(json_extract(r.record,'$.goal'),''),
       d.record
FROM request_decisions d
JOIN work_requests r ON r.id=d.request_id
JOIN projects p ON p.id=r.project_id
WHERE coalesce(json_extract(d.record,'$.choice'),'')=''
  AND (coalesce(json_extract(d.record,'$.choice'),'')='')=1
  AND p.archived=0
  AND json_extract(r.record,'$.state') IN ('todo','in_progress')
  AND d.rowid > ?
ORDER BY d.rowid ASC
LIMIT ?`

func loadOverviewOpenQuestionsPage(ctx context.Context, tx *sql.Tx, limit int, after int64) ([]ovRawQuestion, bool, int64, error) {
	if limit == 0 {
		return nil, false, 0, nil
	}
	rows, err := tx.QueryContext(ctx, overviewQuestionPageSQL, after, limit+1)
	if err != nil {
		return nil, false, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []ovRawQuestion
	truncated := false
	for rows.Next() {
		var item ovRawQuestion
		var raw []byte
		if err := rows.Scan(&item.rowid, &item.requestID, &item.projectID, &item.requestGoal, &raw); err != nil {
			return nil, false, 0, err
		}
		if err := json.Unmarshal(raw, &item.decision); err != nil {
			return nil, false, 0, err
		}
		if strings.TrimSpace(item.decision.Choice) != "" {
			continue
		}
		if len(out) == limit {
			truncated = true
			break
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}
	var nextAfter int64
	if truncated && len(out) > 0 {
		nextAfter = out[len(out)-1].rowid
	}
	return out, truncated, nextAfter, nil
}

func sqlInt64InClause(ids []int64) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return "(" + strings.Join(placeholders, ",") + ")", args
}

func loadOverviewRequestsByRowIDs(ctx context.Context, tx *sql.Tx, picked []ovPickedRow) ([]domain.Request, error) {
	hasReqCol, err := hasColumn(ctx, tx, "work_requests", "review_required")
	if err != nil {
		return nil, err
	}
	hasProjMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	hasNumbers, err := hasTable(ctx, tx, "request_numbers")
	if err != nil {
		return nil, err
	}
	numExpr, numJoin := "0", ""
	if hasNumbers {
		numExpr = "coalesce(rn.short_id, 0)"
		numJoin = " LEFT JOIN request_numbers rn ON rn.request_id=r.id"
	}
	rowIDs := make([]int64, len(picked))
	for i, p := range picked {
		rowIDs[i] = p.rowid
	}
	inSQL, args := sqlInt64InClause(rowIDs)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	query := `SELECT r.rowid, r.record, 0, 'coordinator', ` + numExpr + `
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id` + numJoin + `
		WHERE r.rowid IN ` + inSQL
	if hasReqCol && hasProjMode {
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		query = `SELECT r.rowid, r.record, r.review_required, p.review_mode, ` + numExpr + `
			FROM work_requests r
			JOIN projects p ON p.id=r.project_id` + numJoin + `
			WHERE r.rowid IN ` + inSQL
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	byRowID := make(map[int64]domain.Request, len(picked))
	for rows.Next() {
		var rid, shortID int64
		var raw []byte
		var reqRequired bool
		var projMode string
		if err := rows.Scan(&rid, &raw, &reqRequired, &projMode, &shortID); err != nil {
			return nil, err
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, err
		}
		req.ShortID = shortID
		if hasReqCol && hasProjMode {
			req.ReviewRequired = reqRequired || projMode == string(domain.ReviewModeRevmux)
		}
		byRowID[rid] = req
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]domain.Request, 0, len(picked))
	for _, p := range picked {
		if req, ok := byRowID[p.rowid]; ok {
			out = append(out, req)
		}
	}
	return out, nil
}

func loadOverviewDoneRequests(ctx context.Context, tx *sql.Tx, limit int, closed string, asOf time.Time) ([]OverviewDoneRequest, bool, error) {
	if limit == 0 {
		return []OverviewDoneRequest{}, false, nil
	}
	hasNumbers, err := hasTable(ctx, tx, "request_numbers")
	if err != nil {
		return nil, false, err
	}
	numExpr, numJoin := "0", ""
	if hasNumbers {
		numExpr = "coalesce(rn.short_id, 0)"
		numJoin = " LEFT JOIN request_numbers rn ON rn.request_id=r.id"
	}
	conds := []string{
		"(json_extract(r.record,'$.state') IN ('done','closed_external','rejected'))=1",
		"json_extract(r.record,'$.state') IN ('done','closed_external','rejected')",
		"p.archived=0",
	}
	var args []any
	if closed == ClosedFilterRecent {
		pred, predArgs, err := recentClosedRequestPredicateTx(ctx, tx, asOf)
		if err != nil {
			return nil, false, err
		}
		if pred != "" {
			conds = append(conds, pred)
			args = append(args, predArgs...)
		}
	}
	args = append(args, limit+1)
	// #nosec G202 -- numExpr, numJoin, and conds are fixed constants with placeholders.
	rows, err := tx.QueryContext(ctx, `
		SELECT r.record, `+numExpr+`
		FROM work_requests r
		CROSS JOIN projects p ON p.id=r.project_id`+numJoin+`
		WHERE `+strings.Join(conds, " AND ")+`
		ORDER BY r.rowid DESC
		LIMIT ?`, args...)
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
		var shortID int64
		if err := rows.Scan(&raw, &shortID); err != nil {
			return nil, false, err
		}
		var req domain.Request
		if err := json.Unmarshal(raw, &req); err != nil {
			return nil, false, err
		}
		hasSummary := req.Result != nil && strings.TrimSpace(req.Result.Summary) != ""
		out = append(out, OverviewDoneRequest{
			ID:         req.ID,
			ShortID:    shortID,
			ProjectID:  req.ProjectID,
			Goal:       truncateOverviewPreview(req.Goal, overviewGoalPreviewRunes),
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

func collectOverviewQuestionShortIDs(ctx context.Context, tx *sql.Tx, openReqs, queuedReqs []domain.Request, rawQuestions []ovRawQuestion) (map[string]int64, error) {
	shortIDByReq := make(map[string]int64, len(openReqs)+len(queuedReqs)+len(rawQuestions))
	for _, list := range [][]domain.Request{openReqs, queuedReqs} {
		for _, r := range list {
			if r.ShortID > 0 {
				shortIDByReq[r.ID] = r.ShortID
			}
		}
	}
	seenMissing := make(map[string]bool, len(rawQuestions))
	var missing []string
	for _, rq := range rawQuestions {
		if _, ok := shortIDByReq[rq.requestID]; !ok && !seenMissing[rq.requestID] {
			seenMissing[rq.requestID] = true
			missing = append(missing, rq.requestID)
		}
	}
	if len(missing) > 0 {
		extraNums, err := loadRequestNumbersMapTx(ctx, tx, missing)
		if err != nil {
			return nil, err
		}
		for rid, num := range extraNums {
			shortIDByReq[rid] = num
		}
	}
	return shortIDByReq, nil
}

func enrichOverviewSections(
	ctx context.Context,
	tx *sql.Tx,
	asOf time.Time,
	openReqs, queuedReqs []domain.Request,
	rawQuestions []ovRawQuestion,
	openQByReq map[string]int,
	report *OverviewReport,
) error {
	reqIDSet := make(map[string]bool, len(openReqs)+len(queuedReqs))
	reqIDs := make([]string, 0, len(openReqs)+len(queuedReqs))
	for _, list := range [][]domain.Request{openReqs, queuedReqs} {
		for _, r := range list {
			if !reqIDSet[r.ID] {
				reqIDSet[r.ID] = true
				reqIDs = append(reqIDs, r.ID)
			}
		}
	}
	turnIDSet := make(map[string]bool, len(reqIDs)+len(rawQuestions))
	turnIDs := make([]string, 0, len(reqIDs)+len(rawQuestions))
	for _, id := range reqIDs {
		turnIDSet[id] = true
		turnIDs = append(turnIDs, id)
	}
	for _, q := range rawQuestions {
		if !turnIDSet[q.requestID] {
			turnIDSet[q.requestID] = true
			turnIDs = append(turnIDs, q.requestID)
		}
	}

	var (
		cardsByReq           map[string]map[string]ovCardInfo
		cardTotals           map[string]int
		cardDone             map[string]int
		assignsByReq         map[string][]ovAssignment
		activeRevByReq       map[string]*OverviewReview
		latestRevByReq       map[string]*OverviewReview
		activeChecksByReq    map[string]bool
		coordCheckBlockByReq map[string]*ovAcceptanceBlock
		queueSuppressedByReq map[string]bool
		turnsByReq           map[string][]ovTurn
		err                  error
	)
	if len(reqIDs) > 0 {
		cardsByReq, cardTotals, cardDone, err = loadOverviewCards(ctx, tx, reqIDs)
		if err != nil {
			return err
		}
		assignsByReq, err = loadOverviewAssignments(ctx, tx, reqIDs)
		if err != nil {
			return err
		}
		activeRevByReq, latestRevByReq, err = loadOverviewReviews(ctx, tx, reqIDs)
		if err != nil {
			return err
		}
		activeChecksByReq, coordCheckBlockByReq, err = loadOverviewAcceptanceState(ctx, tx, reqIDs)
		if err != nil {
			return err
		}
		queueSuppressedByReq, err = loadOverviewQueueSuppressedTx(ctx, tx, reqIDs)
		if err != nil {
			return err
		}
	}
	if len(turnIDs) > 0 {
		turnsByReq, err = loadOverviewTurns(ctx, tx, turnIDs)
		if err != nil {
			return err
		}
	}

	for _, req := range openReqs {
		or := buildOverviewOpenRequest(req, asOf, cardsByReq[req.ID], cardTotals[req.ID], cardDone[req.ID],
			assignsByReq[req.ID], turnsByReq[req.ID], activeRevByReq[req.ID], latestRevByReq[req.ID], activeChecksByReq[req.ID], coordCheckBlockByReq[req.ID], openQByReq[req.ID], queueSuppressedByReq[req.ID], report)
		report.OpenRequests = append(report.OpenRequests, or)
	}
	for _, req := range queuedReqs {
		or := buildOverviewOpenRequest(req, asOf, cardsByReq[req.ID], cardTotals[req.ID], cardDone[req.ID],
			assignsByReq[req.ID], turnsByReq[req.ID], activeRevByReq[req.ID], latestRevByReq[req.ID], activeChecksByReq[req.ID], coordCheckBlockByReq[req.ID], openQByReq[req.ID], queueSuppressedByReq[req.ID], nil)
		report.QueuedRequests = append(report.QueuedRequests, or)
	}
	shortIDByReq, err := collectOverviewQuestionShortIDs(ctx, tx, openReqs, queuedReqs, rawQuestions)
	if err != nil {
		return err
	}
	for _, rq := range rawQuestions {
		el := int64(0)
		if created, parseErr := time.Parse(time.RFC3339Nano, rq.decision.CreatedAt); parseErr == nil {
			el = max(int64(0), asOf.Sub(created).Milliseconds())
		}
		report.OpenQuestions = append(report.OpenQuestions, OverviewQuestion{
			DecisionID:     rq.decision.ID,
			ProjectID:      rq.projectID,
			RequestID:      rq.requestID,
			RequestShortID: shortIDByReq[rq.requestID],
			RequestGoal:    truncateOverviewPreview(rq.requestGoal, overviewQuestionPreviewRunes),
			Author:         rq.decision.Author,
			AuthorModel:    unambiguousAuthorModel(turnsByReq[rq.requestID], rq.decision.Author),
			Question:       truncateOverviewPreview(rq.decision.Question, overviewQuestionPreviewRunes),
			CreatedAt:      rq.decision.CreatedAt,
			ElapsedMS:      el,
		})
	}
	return nil
}

func loadOverviewQueueSuppressedTx(ctx context.Context, tx *sql.Tx, ids []string) (map[string]bool, error) {
	out, err := loadHardPausedRequestIDsTx(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	frozen, err := loadFrozenMergeTrainRequestIDsTx(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for rid, ok := range frozen {
		if ok {
			out[rid] = true
		}
	}
	return out, nil
}

func loadOverviewCards(ctx context.Context, tx *sql.Tx, ids []string) (map[string]map[string]ovCardInfo, map[string]int, map[string]int, error) {
	hasCardNums, err := hasCardNumbersColumnTx(ctx, tx)
	if err != nil {
		return nil, nil, nil, err
	}
	numExpr, numJoin := "0", ""
	if hasCardNums {
		numExpr = "coalesce(rn.short_id, 0)"
		numJoin = " LEFT JOIN request_numbers rn ON rn.card_id=c.id"
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		"SELECT c.request_id, c.id, c.record, "+numExpr+" FROM request_cards c"+numJoin+" WHERE c.request_id IN "+inSQL,
		args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	byReq := make(map[string]map[string]ovCardInfo)
	totals := make(map[string]int)
	done := make(map[string]int)
	for rows.Next() {
		var rid, cid string
		var raw []byte
		var shortID int64
		if err := rows.Scan(&rid, &cid, &raw, &shortID); err != nil {
			return nil, nil, nil, err
		}
		var card domain.RequestCard
		if err := json.Unmarshal(raw, &card); err != nil {
			return nil, nil, nil, fmt.Errorf("decode overview card: %w", err)
		}
		if card.ID == "" {
			card.ID = cid
		}
		if byReq[rid] == nil {
			byReq[rid] = make(map[string]ovCardInfo)
		}
		byReq[rid][cid] = ovCardInfo{
			id:              card.ID,
			shortID:         shortID,
			version:         card.Version,
			title:           card.Title,
			state:           card.State,
			developer:       card.Developer,
			consultation:    card.Consultation,
			reviewStatus:    card.ReviewStatus,
			reviewRound:     card.ReviewRound,
			revision:        card.Revision,
			deliverableKind: card.Spec.EffectiveDeliverableKind(),
			acceptance:      card.Acceptance,
			dependsOn:       card.DependsOn,
		}
		totals[rid]++
		if card.State == "done" {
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
		       adapter, configured_model, usage_total_tokens,
		       coalesce(activity_kind, ''), coalesce(activity_status, ''), coalesce(activity_observed_at, '')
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
			&adapter, &model, &tok, &t.activity.Kind, &t.activity.Status, &t.activityAt); err != nil {
			return nil, err
		}
		if t.claimedAt, err = parseRequiredRFC3339(claimedStr); err != nil {
			return nil, fmt.Errorf("overview turn claimed_at: %w", err)
		}
		if t.endedAt, err = parseNullRFC3339(endedStr); err != nil {
			return nil, fmt.Errorf("overview turn ended_at: %w", err)
		}
		if t.reconciledAt, err = parseNullRFC3339(reconStr); err != nil {
			return nil, fmt.Errorf("overview turn reconciled_at: %w", err)
		}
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
			Revision:    rv.HeadRevision,
			GatingCount: rv.GatingCount,
			StopReason:  truncateOverviewPreview(rv.StopReason, overviewQuestionPreviewRunes),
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

func buildOverviewOpenRequest(
	req domain.Request,
	asOf time.Time,
	cards map[string]ovCardInfo,
	cardsTotal, cardsDone int,
	assigns []ovAssignment,
	turns []ovTurn,
	activeRev, latestRev *OverviewReview,
	activeChecks bool,
	accBlock *ovAcceptanceBlock,
	openDecCount int,
	hardPaused bool,
	report *OverviewReport,
) OverviewOpenRequest {
	or := OverviewOpenRequest{
		ID:             req.ID,
		ShortID:        req.ShortID,
		ProjectID:      req.ProjectID,
		Goal:           truncateOverviewPreview(req.Goal, overviewGoalPreviewRunes),
		State:          req.State,
		ReviewRequired: req.ReviewRequired,
		CreatedAt:      req.CreatedAt,
		CardsTotal:     cardsTotal,
		CardsDone:      cardsDone,
		ActiveReview:   activeRev,
		LatestReview:   latestRev,
		Usage:          computeOverviewUsage(turns, asOf),
		OpenQuestions:  openDecCount,
	}
	if req.PlanApproval != nil && req.PlanApproval.Required {
		pa := *req.PlanApproval
		or.PlanApproval = &pa
	}
	if createdAt, err := time.Parse(time.RFC3339Nano, req.CreatedAt); err == nil {
		el := max(int64(0), asOf.Sub(createdAt).Milliseconds())
		or.ElapsedMS = &el
	}

	for _, card := range cards {
		or.CardVersionSum += card.version
	}
	openByClaim := make(map[string]ovTurn)
	for _, t := range turns {
		if t.status == "open" && t.claimID != "" {
			openByClaim[t.claimID] = t
		}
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
			if report != nil {
				blk := buildOverviewBlocker(req, a, turns, cards, latestRev, accBlock, asOf)
				report.Blockers = append(report.Blockers, blk)
			}
		}
	}
	if !hasBlocked && !hardPaused && or.Running == nil && activeRev == nil && !activeChecks {
		or.Queued = selectOverviewQueued(assigns, req, cards, openDecCount, asOf)
	}
	return or
}

func selectOverviewQueued(assigns []ovAssignment, req domain.Request, cards map[string]ovCardInfo, openDecCount int, asOf time.Time) *OverviewQueued {
	var best *ovAssignment
	bestRank := -1
	for i := range assigns {
		a := assigns[i]
		if a.phase != "idle" || !isOverviewQueued(a, req, cards, openDecCount) {
			continue
		}
		rank := overviewQueueRank(a, asOf)
		if best == nil || rank > bestRank {
			cp := a
			best = &cp
			bestRank = rank
		}
	}
	if best == nil {
		return nil
	}
	return buildOverviewQueued(*best, cards, asOf)
}

// overviewQueueRank matches ClaimACPWithProfile ordering: coordinator first, then directed, then rowid order.
func overviewQueueRank(a ovAssignment, asOf time.Time) int {
	rank := 0
	// A deferred assignment is only a fallback if nothing is runnable.
	if !a.deferred(asOf) {
		rank += 4
	}
	if a.participant == domain.Coordinator {
		rank += 2
	}
	if a.directed {
		rank++
	}
	return rank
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
	if turn.claimID != a.claim || turn.participant != a.participant || turn.status != "open" {
		turn = ovTurn{}
	}
	role, cardID, cardShortID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	r := &OverviewRunning{
		ClaimID:         a.claim,
		Participant:     a.participant,
		Role:            role,
		CardID:          cardID,
		CardShortID:     cardShortID,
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
	if a.phase == "running" && turn.phase == "running" && turn.participant == a.participant && turn.activity.Valid() {
		if observedAt, err := time.Parse(time.RFC3339Nano, turn.activityAt); err == nil {
			r.LastActivity = &OverviewActivity{
				Kind:       turn.activity.Kind,
				Status:     turn.activity.Status,
				ObservedAt: turn.activityAt,
				AgeMS:      max(int64(0), asOf.Sub(observedAt).Milliseconds()),
			}
		}
	}
	return r
}

func (a ovAssignment) deferred(asOf time.Time) bool {
	return a.setupRetryAfter != nil && *a.setupRetryAfter > asOf.UnixMilli()
}

func buildOverviewQueued(a ovAssignment, cards map[string]ovCardInfo, asOf time.Time) *OverviewQueued {
	role, cardID, cardShortID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	reason := "ready_for_slot"
	if a.deferred(asOf) {
		reason = "setup_retry_backoff"
	}
	return &OverviewQueued{
		Participant:     a.participant,
		Role:            role,
		CardID:          cardID,
		CardShortID:     cardShortID,
		CardTitle:       cardTitle,
		CardStage:       cardStage,
		QueueReason:     reason,
		SetupRetryCount: a.setupRetryCount,
	}
}

// isOverviewQueued matches eligibleACP in internal/store/acp.go, including
// protocol fail-closed gating, review-flow intermediate acceptance / rework
// eligibility, and the directed-message exception.
func isOverviewQueued(a ovAssignment, req domain.Request, cards map[string]ovCardInfo, openDecCount int) bool {
	if !req.HasSupportedProtocol() || req.PlanApprovalPending() {
		return false
	}
	if req.State != "todo" && req.State != "in_progress" {
		return false
	}
	if a.participant == domain.Coordinator {
		if openDecCount > 0 {
			return false
		}
		return a.directed || a.wake > a.consumed
	}
	if req.State != "in_progress" {
		return false
	}
	c, ok := cards[a.participant]
	if !ok {
		return false
	}
	if a.directed {
		return true
	}
	if a.wake <= a.consumed {
		return false
	}
	if !ovCardWorkStageRunnable(req, c) {
		return false
	}
	return cardDependenciesReady(req, c, cards)
}

func ovCardWorkStageRunnable(req domain.Request, c ovCardInfo) bool {
	if (c.state == "planned" || c.state == "development") && c.consultation != domain.CardConsultationPending {
		return true
	}
	return req.UsesReviewFlow() && domain.CardReviewStage(c.state) && c.reviewStatus == domain.CardReviewStatusReworkRequested
}

func cardDependenciesReady(req domain.Request, c ovCardInfo, cards map[string]ovCardInfo) bool {
	if !req.HasSupportedProtocol() {
		return false
	}
	if len(c.dependsOn) == 0 {
		return true
	}
	if req.UsesReviewFlow() {
		domainCards := ovCardsToDomainMap(cards)
		memo := make(map[string]bool, len(domainCards))
		visiting := make(map[string]bool, len(domainCards))
		for _, depID := range c.dependsOn {
			if !cardAcceptanceValidForProtocol(req.ProtocolVersion, depID, domainCards, memo, visiting) {
				return false
			}
		}
		return true
	}
	for _, depID := range c.dependsOn {
		dep, ok := cards[depID]
		if !ok || dep.state != "done" {
			return false
		}
	}
	return true
}

type ovAcceptanceBlock struct {
	checkState string
	occurredAt string
	summary    string
}

func loadOverviewAcceptanceState(ctx context.Context, tx *sql.Tx, ids []string) (map[string]bool, map[string]*ovAcceptanceBlock, error) {
	active := make(map[string]bool)
	blocks := make(map[string]*ovAcceptanceBlock)
	hasRuns, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil || !hasRuns || len(ids) == 0 {
		return active, blocks, err
	}
	inSQL, args := sqlInClause(ids)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		"SELECT DISTINCT request_id FROM request_acceptance_runs WHERE request_id IN "+inSQL+" AND state IN ('queued','running') AND superseded_by=''",
		args...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		active[rid] = true
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return active, blocks, err
	}
	hasExecMode, err := hasColumn(ctx, tx, "work_requests", "execution_mode")
	if err != nil {
		return nil, nil, err
	}
	evQuery := `SELECT coalesce(json_extract(record,'$.block_source'),''), coalesce(json_extract(record,'$.check_run_id'),''), coalesce(json_extract(record,'$.check_state'),''), occurred_at
 FROM request_events WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=? ORDER BY seq DESC LIMIT 1`
	if hasExecMode {
		evQuery = `SELECT coalesce(json_extract(record,'$.block_source'),''), coalesce(json_extract(record,'$.check_run_id'),''), coalesce(json_extract(record,'$.check_state'),''), occurred_at
 FROM request_events WHERE request_id=? AND kind='work_blocked'
   AND (json_extract(record,'$.participant')=? OR EXISTS(SELECT 1 FROM work_requests w WHERE w.id=request_events.request_id AND w.execution_mode='direct'))
 ORDER BY seq DESC LIMIT 1`
	}
	for _, rid := range ids {
		var blockSource, checkRunID, checkState, occurredAt string
		err := tx.QueryRowContext(ctx, evQuery, rid, domain.Coordinator).Scan(&blockSource, &checkRunID, &checkState, &occurredAt)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if blockSource != domain.RequestBlockSourceAcceptanceCheck {
			continue
		}
		var summary string
		if checkRunID != "" {
			var raw []byte
			if rErr := tx.QueryRowContext(ctx, "SELECT record FROM request_acceptance_runs WHERE request_id=? AND id=?", rid, checkRunID).Scan(&raw); rErr == nil {
				var run domain.AcceptanceCheckRun
				if json.Unmarshal(raw, &run) == nil {
					summary = run.Summary
				}
			}
		}
		blocks[rid] = &ovAcceptanceBlock{checkState: checkState, occurredAt: occurredAt, summary: summary}
	}
	return active, blocks, nil
}

func applyOverviewAcceptanceBlocker(b OverviewBlocker, accBlock *ovAcceptanceBlock, asOf time.Time) OverviewBlocker {
	b.BlockSource = domain.RequestBlockSourceAcceptanceCheck
	if accBlock.checkState != "" {
		b.BlockerKind = "acceptance_check_" + accBlock.checkState
	} else {
		b.BlockerKind = "acceptance_check_blocked"
	}
	if accBlock.summary != "" {
		sr := truncateOverviewPreview(accBlock.summary, overviewQuestionPreviewRunes)
		b.StopReason = &sr
	}
	if accBlock.occurredAt != "" {
		sinceStr := accBlock.occurredAt
		b.BlockedSince = &sinceStr
		if ts, err := time.Parse(time.RFC3339Nano, sinceStr); err == nil {
			el := max(int64(0), asOf.Sub(ts).Milliseconds())
			b.ElapsedMS = &el
		}
	}
	return b
}

func buildOverviewBlocker(
	req domain.Request,
	a ovAssignment,
	turns []ovTurn,
	cards map[string]ovCardInfo,
	latestRev *OverviewReview,
	accBlock *ovAcceptanceBlock,
	asOf time.Time,
) OverviewBlocker {
	role, cardID, cardShortID, cardTitle, _ := overviewRoleCard(a.participant, cards)
	var blkTurn *ovTurn
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].participant == a.participant && turns[i].blocked && turns[i].unblockedAt == nil {
			t := turns[i]
			blkTurn = &t
			break
		}
	}

	b := OverviewBlocker{
		ProjectID:      req.ProjectID,
		RequestID:      req.ID,
		RequestShortID: req.ShortID,
		RequestGoal:    truncateOverviewPreview(req.Goal, overviewQuestionPreviewRunes),
		Participant:    a.participant,
		Role:           role,
		CardID:         cardID,
		CardShortID:    cardShortID,
		CardTitle:      cardTitle,
		BlockSource:    domain.RequestBlockSourceACP,
		BlockerKind:    "assignment_blocked",
	}

	isRequestGateOwner := a.participant == domain.Coordinator || req.EffectiveExecutionMode() == domain.ExecutionModeDirect
	if isRequestGateOwner && accBlock != nil {
		return applyOverviewAcceptanceBlocker(b, accBlock, asOf)
	}

	if isRequestGateOwner && isReviewBlockerNewer(latestRev, blkTurn) {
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
		if blkTurn.stopReason != nil {
			sr := truncateOverviewPreview(*blkTurn.stopReason, overviewQuestionPreviewRunes)
			b.StopReason = &sr
		}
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

func overviewRoleCard(participant string, cards map[string]ovCardInfo) (role string, cardID *string, cardShortID int64, cardTitle, cardStage *string) {
	if participant == domain.Coordinator {
		return domain.Coordinator, nil, 0, nil, nil
	}
	cid := participant
	var title, stage *string
	var shortID int64
	if c, ok := cards[participant]; ok {
		shortID = c.shortID
		if c.title != "" {
			t := truncateOverviewPreview(c.title, overviewQuestionPreviewRunes)
			title = &t
		}
		if c.state != "" {
			s := c.state
			stage = &s
		}
	}
	return "developer", &cid, shortID, title, stage
}
