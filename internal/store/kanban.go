package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultKanbanGoalsLimit = 50
	MaxKanbanGoalsLimit     = 200
	DefaultKanbanTasksLimit = 100
	MaxKanbanTasksLimit     = 200

	// Reserve room for the envelope and projects list so a single page never
	// exceeds the 4 MiB TUI/CLI HTTP response budget.
	kanbanPageMaxBytes = requestResponseBytes - 64*1024
	kanbanInChunkSize  = 500

	KanbanWorksCompletedNotice = "Работы завершены · общая проверка не подтверждена"
)

// KanbanGoalsQuery bounds the read-only owner Upstream kanban page.
type KanbanGoalsQuery struct {
	ProjectID string
	Limit     int
	After     string
	AsOf      time.Time
	maxBytes  int // test hook; defaults to kanbanPageMaxBytes
}

// KanbanTasksQuery bounds the read-only owner Downstream kanban page.
type KanbanTasksQuery struct {
	ProjectID string
	GoalID    string
	Limit     int
	After     string
	AsOf      time.Time
	maxBytes  int // test hook; defaults to kanbanPageMaxBytes
}

// KanbanProject is a compact active-project entry for board filters.
type KanbanProject struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	ReviewMode domain.ReviewMode `json:"review_mode"`
}

// KanbanGoalResearch summarizes the latest isolated research attempt for a goal.
type KanbanGoalResearch struct {
	AttemptID       string                   `json:"attempt_id"`
	State           domain.EpicResearchState `json:"state"`
	ExpectedVersion int64                    `json:"expected_version"`
	DecisionID      string                   `json:"decision_id,omitempty"`
	BaseSHA         string                   `json:"base_sha"`
	ReasonCode      string                   `json:"reason_code,omitempty"`
	ProducedVersion int64                    `json:"produced_version,omitempty"`
	Current         bool                     `json:"current"`
	CreatedAt       string                   `json:"created_at"`
	UpdatedAt       string                   `json:"updated_at"`
	StartedAt       string                   `json:"started_at,omitempty"`
	FinishedAt      string                   `json:"finished_at,omitempty"`
}

// KanbanGoalWork describes one delivery item in an Upstream goal and its linked request state.
type KanbanGoalWork struct {
	DeliveryItemKey        string           `json:"delivery_item_key"`
	DeliveryItemTitle      string           `json:"delivery_item_title"`
	RequestID              *string          `json:"request_id"`
	RequestState           *string          `json:"request_state"`
	EffectiveVersion       int64            `json:"effective_version"`
	ResultVersion          int64            `json:"result_version"`
	Suspended              bool             `json:"suspended"`
	ResultFresh            bool             `json:"result_fresh"`
	ClosedExternal         bool             `json:"closed_external"`
	WaitReason             string           `json:"wait_reason,omitempty"`
	UnfinishedDependencies []string         `json:"unfinished_dependencies"`
	CardsTotal             int              `json:"cards_total"`
	CardsDone              int              `json:"cards_done"`
	OpenQuestions          int              `json:"open_questions"`
	ActiveBlockers         int              `json:"active_blockers"`
	HasActiveReview        bool             `json:"has_active_review"`
	Running                *OverviewRunning `json:"running,omitempty"`
}

// KanbanGoalWorksSummary aggregates delivery work progress for an Upstream goal.
type KanbanGoalWorksSummary struct {
	ScopeTotal          int  `json:"scope_total"`
	LinkedTotal         int  `json:"linked_total"`
	FreshDone           int  `json:"fresh_done"`
	StaleDone           int  `json:"stale_done"`
	ClosedExternal      int  `json:"closed_external"`
	InProgress          int  `json:"in_progress"`
	Todo                int  `json:"todo"`
	Suspended           int  `json:"suspended"`
	WaitingDependencies int  `json:"waiting_dependencies"`
	Blocked             int  `json:"blocked"`
	OpenQuestions       int  `json:"open_questions"`
	AllWorksCompleted   bool `json:"all_works_completed"`
	AcceptanceConfirmed bool `json:"acceptance_confirmed"`
}

// KanbanGoalItem is one Upstream goal card on GET /v1/kanban/goals.
type KanbanGoalItem struct {
	ID                     string                       `json:"id"`
	ProjectID              string                       `json:"project_id"`
	ProjectName            string                       `json:"project_name"`
	Managed                bool                         `json:"managed"`
	Title                  string                       `json:"title"`
	Brief                  string                       `json:"brief,omitempty"`
	EpicKey                string                       `json:"epic_key,omitempty"`
	Stage                  string                       `json:"stage"`
	CompletionNotice       string                       `json:"completion_notice,omitempty"`
	CurrentVersion         int64                        `json:"current_version"`
	ApprovedVersion        int64                        `json:"approved_version"`
	CurrentDecision        *domain.EpicGoalDecisionKind `json:"current_decision"`
	CurrentDecisionID      string                       `json:"current_decision_id,omitempty"`
	CurrentDecisionAt      string                       `json:"current_decision_at,omitempty"`
	CurrentDecisionComment string                       `json:"current_decision_comment,omitempty"`
	Research               *KanbanGoalResearch          `json:"research,omitempty"`
	WorksSummary           KanbanGoalWorksSummary       `json:"works_summary"`
	Works                  []KanbanGoalWork             `json:"works"`
	CreatedAt              string                       `json:"created_at"`
}

// KanbanGoalsReport is the bounded response for GET /v1/kanban/goals.
type KanbanGoalsReport struct {
	AsOf      string           `json:"as_of"`
	Projects  []KanbanProject  `json:"projects"`
	Goals     []KanbanGoalItem `json:"goals"`
	Truncated bool             `json:"truncated"`
	NextAfter string           `json:"next_after,omitempty"`
}

// KanbanCardDependency describes an intra-request card dependency.
type KanbanCardDependency struct {
	CardID    string `json:"card_id"`
	CardTitle string `json:"card_title,omitempty"`
	CardStage string `json:"card_stage"`
	Satisfied bool   `json:"satisfied"`
}

// KanbanEpicDependency describes a cross-work delivery item dependency within an epic goal.
type KanbanEpicDependency struct {
	DeliveryItemKey   string  `json:"delivery_item_key"`
	DeliveryItemTitle string  `json:"delivery_item_title,omitempty"`
	RequestID         *string `json:"request_id"`
	RequestState      *string `json:"request_state"`
	EffectiveVersion  int64   `json:"effective_version"`
	ResultVersion     int64   `json:"result_version"`
	Satisfied         bool    `json:"satisfied"`
}

// KanbanQueued describes an idle eligible assignment waiting for a slot or setup retry backoff.
type KanbanQueued struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          *string `json:"card_id"`
	CardTitle       *string `json:"card_title"`
	CardStage       *string `json:"card_stage"`
	QueueReason     string  `json:"queue_reason"`
	SetupRetryCount int     `json:"setup_retry_count"`
	RetryAfter      *string `json:"retry_after,omitempty"`
}

// KanbanBlocker describes an active ACP or revmux blocker on a task or parent request.
type KanbanBlocker struct {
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

// KanbanTaskItem is one Downstream row on GET /v1/kanban/tasks (either a card or a cardless request).
type KanbanTaskItem struct {
	ID                   string                 `json:"id"`
	Kind                 string                 `json:"kind"`
	ProjectID            string                 `json:"project_id"`
	ProjectName          string                 `json:"project_name"`
	RequestID            string                 `json:"request_id"`
	RequestGoal          string                 `json:"request_goal"`
	RequestState         string                 `json:"request_state"`
	GoalID               *string                `json:"goal_id"`
	GoalTitle            *string                `json:"goal_title"`
	GoalCurrentVersion   int64                  `json:"goal_current_version"`
	EffectiveGoalVersion int64                  `json:"effective_goal_version"`
	DeliveryItemKey      *string                `json:"delivery_item_key"`
	DeliveryItemTitle    *string                `json:"delivery_item_title"`
	CardID               *string                `json:"card_id"`
	CardTitle            *string                `json:"card_title"`
	CardStage            *string                `json:"card_stage"`
	CardVersion          int64                  `json:"card_version"`
	Title                string                 `json:"title"`
	BoardStage           string                 `json:"board_stage"`
	StageDetail          string                 `json:"stage_detail"`
	ClosedExternal       bool                   `json:"closed_external"`
	UnknownStage         bool                   `json:"unknown_stage"`
	InConsultation       bool                   `json:"in_consultation"`
	VersionSuspended     bool                   `json:"version_suspended"`
	WaitReason           string                 `json:"wait_reason,omitempty"`
	CardDependencies     []KanbanCardDependency `json:"card_dependencies"`
	EpicDependencies     []KanbanEpicDependency `json:"epic_dependencies"`
	Running              *OverviewRunning       `json:"running"`
	RequestRunning       *OverviewRunning       `json:"request_running,omitempty"`
	Queued               *KanbanQueued          `json:"queued"`
	Blocked              *KanbanBlocker         `json:"blocked"`
	RequestBlocked       bool                   `json:"request_blocked"`
	RequestBlocker       *KanbanBlocker         `json:"request_blocker,omitempty"`
	ActiveReview         *OverviewReview        `json:"active_review"`
	LatestReview         *OverviewReview        `json:"latest_review"`
	OpenQuestions        int                    `json:"open_questions"`
	CreatedAt            string                 `json:"created_at"`
}

// KanbanTasksReport is the bounded response for GET /v1/kanban/tasks.
type KanbanTasksReport struct {
	AsOf      string           `json:"as_of"`
	Projects  []KanbanProject  `json:"projects"`
	Tasks     []KanbanTaskItem `json:"tasks"`
	Truncated bool             `json:"truncated"`
	NextAfter string           `json:"next_after,omitempty"`
}

type kanbanTaskCursor struct {
	tier      int
	reqRowID  int64
	cardRowID int64
	active    bool
}

type kanbanPickedTask struct {
	tier      int
	reqRowID  int64
	cardRowID int64
	reqID     string
	cardID    string
}

type kanbanGoalRow struct {
	rowid int64
	goal  domain.EpicGoal
}

type kanbanGoalLinkReq struct {
	link domain.EpicGoalRequestLink
	req  domain.Request
}

type kanbanCardGoalSub struct {
	goalID  string
	version int64
}

type kanbanGoalBundle struct {
	goal          domain.EpicGoal
	versions      map[int64]domain.EpicGoalVersion
	versionOrder  []int64
	decisions     map[int64]domain.EpicGoalDecision
	latestVersion *domain.EpicGoalVersion
	approvedVer   int64
	research      *domain.EpicResearchAttempt
	linksByKey    map[string]kanbanGoalLinkReq
	linksOrder    []kanbanGoalLinkReq
}

type kanbanReqEnrich struct {
	cards        map[string]map[string]ovCardInfo
	cardTotals   map[string]int
	cardDone     map[string]int
	cardSubs     map[string]map[string]kanbanCardGoalSub
	assigns      map[string][]ovAssignment
	turns        map[string][]ovTurn
	activeRev    map[string]*OverviewReview
	latestRev    map[string]*OverviewReview
	openQuestion map[string]int
}

// ValidKanbanGoalCursor reports whether raw is a canonical positive rowid cursor.
func ValidKanbanGoalCursor(raw string) bool {
	if raw == "" {
		return false
	}
	_, err := parseKanbanGoalCursor(raw)
	return err == nil
}

func parseKanbanGoalCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 || strconv.FormatInt(v, 10) != raw {
		return 0, domain.Invalid("invalid kanban goals cursor")
	}
	return v, nil
}

// ValidKanbanTaskCursor reports whether raw is a canonical "<tier>:<req_rowid>:<card_rowid>" cursor.
func ValidKanbanTaskCursor(raw string) bool {
	if raw == "" {
		return false
	}
	_, err := parseKanbanTaskCursor(raw)
	return err == nil
}

func parseKanbanTaskCursor(raw string) (kanbanTaskCursor, error) {
	if raw == "" {
		return kanbanTaskCursor{}, nil
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return kanbanTaskCursor{}, domain.Invalid("invalid kanban tasks cursor")
	}
	if parts[0] != "1" && parts[0] != "2" {
		return kanbanTaskCursor{}, domain.Invalid("invalid kanban tasks cursor")
	}
	reqRowID, errReq := strconv.ParseInt(parts[1], 10, 64)
	cardRowID, errCard := strconv.ParseInt(parts[2], 10, 64)
	if errReq != nil || errCard != nil || reqRowID < 1 || cardRowID < 0 ||
		strconv.FormatInt(reqRowID, 10) != parts[1] || strconv.FormatInt(cardRowID, 10) != parts[2] {
		return kanbanTaskCursor{}, domain.Invalid("invalid kanban tasks cursor")
	}
	return kanbanTaskCursor{
		tier:      int(parts[0][0] - '0'),
		reqRowID:  reqRowID,
		cardRowID: cardRowID,
		active:    true,
	}, nil
}

func formatKanbanTaskCursor(p kanbanPickedTask) string {
	return fmt.Sprintf("%d:%d:%d", p.tier, p.reqRowID, p.cardRowID)
}

func kanbanPageBudget(override int) int {
	if override > 0 {
		return override
	}
	return kanbanPageMaxBytes
}

func kanbanAsOf(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func normalizeKanbanGoalsQuery(q KanbanGoalsQuery) (limit int, afterRowID int64, err error) {
	limit = q.Limit
	if limit == 0 {
		limit = DefaultKanbanGoalsLimit
	}
	if limit < 1 || limit > MaxKanbanGoalsLimit {
		return 0, 0, domain.Invalid("limit must be between 1 and 200")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return 0, 0, domain.Invalid("canonical project UUID required")
	}
	afterRowID, err = parseKanbanGoalCursor(q.After)
	return limit, afterRowID, err
}

func appendKanbanGoalsWithinBudget(
	report *KanbanGoalsReport,
	picked []kanbanGoalRow,
	hasMore bool,
	bundles map[string]*kanbanGoalBundle,
	projNames map[string]string,
	enrich kanbanReqEnrich,
	asOf time.Time,
	maxBytes int,
) error {
	projBytes, err := json.Marshal(report.Projects)
	if err != nil {
		return err
	}
	remaining := kanbanPageBudget(maxBytes) - len(projBytes) - 256
	var lastRowID int64
	for _, row := range picked {
		item := buildKanbanGoalItem(bundles[row.goal.ID], projNames[row.goal.ProjectID], enrich, asOf)
		encoded, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if len(encoded)+1 > remaining && len(report.Goals) > 0 {
			report.Truncated = true
			report.NextAfter = strconv.FormatInt(lastRowID, 10)
			return nil
		}
		remaining -= len(encoded) + 1
		lastRowID = row.rowid
		report.Goals = append(report.Goals, item)
	}
	if hasMore && lastRowID > 0 {
		report.Truncated = true
		report.NextAfter = strconv.FormatInt(lastRowID, 10)
	}
	return nil
}

// KanbanGoals returns a bounded, stably ordered page of Upstream epic goals
// across active (non-archived) projects without N+1 SQL queries.
func (s *Store) KanbanGoals(ctx context.Context, q KanbanGoalsQuery) (KanbanGoalsReport, error) {
	limit, afterRowID, err := normalizeKanbanGoalsQuery(q)
	if err != nil {
		return KanbanGoalsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return KanbanGoalsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	asOf := kanbanAsOf(q.AsOf)
	report := KanbanGoalsReport{
		AsOf:     asOf.Format(time.RFC3339Nano),
		Projects: []KanbanProject{},
		Goals:    []KanbanGoalItem{},
	}
	projNames, err := loadKanbanProjects(ctx, tx, &report.Projects)
	if err != nil || len(report.Projects) == 0 {
		return report, err
	}
	if q.ProjectID != "" {
		if _, active := projNames[q.ProjectID]; !active {
			return report, nil
		}
	}
	hasGoals, err := hasTable(ctx, tx, "epic_goals")
	if err != nil || !hasGoals {
		return report, err
	}
	picked, hasMore, err := loadKanbanGoalPageRows(ctx, tx, q.ProjectID, afterRowID, limit)
	if err != nil || len(picked) == 0 {
		return report, err
	}
	goalIDs := make([]string, len(picked))
	for i, g := range picked {
		goalIDs[i] = g.goal.ID
	}
	bundles, linkedReqIDs, err := loadKanbanGoalBundles(ctx, tx, picked, goalIDs)
	if err != nil {
		return KanbanGoalsReport{}, err
	}
	enrich, err := loadKanbanReqEnrich(ctx, tx, linkedReqIDs, true)
	if err != nil {
		return KanbanGoalsReport{}, err
	}
	if err := appendKanbanGoalsWithinBudget(&report, picked, hasMore, bundles, projNames, enrich, asOf, q.maxBytes); err != nil {
		return KanbanGoalsReport{}, err
	}
	return report, nil
}

func normalizeKanbanTasksQuery(q KanbanTasksQuery) (limit int, cur kanbanTaskCursor, err error) {
	limit = q.Limit
	if limit == 0 {
		limit = DefaultKanbanTasksLimit
	}
	if limit < 1 || limit > MaxKanbanTasksLimit {
		return 0, kanbanTaskCursor{}, domain.Invalid("limit must be between 1 and 200")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return 0, kanbanTaskCursor{}, domain.Invalid("canonical project UUID required")
	}
	if q.GoalID != "" && !observerUUID(q.GoalID) {
		return 0, kanbanTaskCursor{}, domain.Invalid("canonical goal UUID required")
	}
	cur, err = parseKanbanTaskCursor(q.After)
	return limit, cur, err
}

func appendKanbanTasksWithinBudget(
	report *KanbanTasksReport,
	picked []kanbanPickedTask,
	hasMore bool,
	reqsByID map[string]domain.Request,
	projNames map[string]string,
	reqToGoal map[string]domain.EpicGoalRequestLink,
	goalBundles map[string]*kanbanGoalBundle,
	enrich kanbanReqEnrich,
	asOf time.Time,
	maxBytes int,
) error {
	projBytes, err := json.Marshal(report.Projects)
	if err != nil {
		return err
	}
	remaining := kanbanPageBudget(maxBytes) - len(projBytes) - 256
	var lastPicked kanbanPickedTask
	for _, p := range picked {
		req, ok := reqsByID[p.reqID]
		if !ok {
			continue
		}
		var link *domain.EpicGoalRequestLink
		var bundle *kanbanGoalBundle
		if l, linked := reqToGoal[p.reqID]; linked {
			cp := l
			link = &cp
			bundle = goalBundles[l.GoalID]
		}
		item := buildKanbanTaskItem(p, req, projNames[req.ProjectID], link, bundle, enrich, asOf)
		encoded, err := json.Marshal(item)
		if err != nil {
			return err
		}
		if len(encoded)+1 > remaining && len(report.Tasks) > 0 {
			report.Truncated = true
			report.NextAfter = formatKanbanTaskCursor(lastPicked)
			return nil
		}
		remaining -= len(encoded) + 1
		lastPicked = p
		report.Tasks = append(report.Tasks, item)
	}
	if hasMore && lastPicked.reqRowID > 0 {
		report.Truncated = true
		report.NextAfter = formatKanbanTaskCursor(lastPicked)
	}
	return nil
}

// KanbanTasks returns a bounded, stably ordered page of Downstream task rows
// (one row per card, or one row for a cardless request) across active projects
// without N+1 SQL queries.
func (s *Store) KanbanTasks(ctx context.Context, q KanbanTasksQuery) (KanbanTasksReport, error) {
	limit, cur, err := normalizeKanbanTasksQuery(q)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return KanbanTasksReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	asOf := kanbanAsOf(q.AsOf)
	report := KanbanTasksReport{
		AsOf:     asOf.Format(time.RFC3339Nano),
		Projects: []KanbanProject{},
		Tasks:    []KanbanTaskItem{},
	}
	projNames, err := loadKanbanProjects(ctx, tx, &report.Projects)
	if err != nil || len(report.Projects) == 0 {
		return report, err
	}
	if q.ProjectID != "" {
		if _, active := projNames[q.ProjectID]; !active {
			return report, nil
		}
	}
	if q.GoalID != "" {
		hasEpic, err := hasTable(ctx, tx, "epic_goal_requests")
		if err != nil || !hasEpic {
			return report, err
		}
	}
	picked, hasMore, err := loadKanbanTaskPageRows(ctx, tx, q.ProjectID, q.GoalID, cur, limit)
	if err != nil || len(picked) == 0 {
		return report, err
	}
	reqIDs := uniquePickedRequestIDs(picked)
	reqsByID, err := loadKanbanRequestsByIDs(ctx, tx, reqIDs)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	enrich, err := loadKanbanReqEnrich(ctx, tx, reqIDs, false)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	reqToGoal, goalBundles, err := loadKanbanEpicContextForRequests(ctx, tx, reqIDs)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	if err := appendKanbanTasksWithinBudget(&report, picked, hasMore, reqsByID, projNames, reqToGoal, goalBundles, enrich, asOf, q.maxBytes); err != nil {
		return KanbanTasksReport{}, err
	}
	return report, nil
}

func loadKanbanProjects(ctx context.Context, tx *sql.Tx, dst *[]KanbanProject) (map[string]string, error) {
	hasMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	query := `SELECT id, record, 'coordinator' FROM projects WHERE archived=0 ORDER BY lower(coalesce(json_extract(record,'$.name'),'')), id`
	if hasMode {
		query = `SELECT id, record, review_mode FROM projects WHERE archived=0 ORDER BY lower(coalesce(json_extract(record,'$.name'),'')), id`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	names := make(map[string]string)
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
		names[id] = proj.Name
		*dst = append(*dst, KanbanProject{ID: id, Name: proj.Name, ReviewMode: rm})
	}
	return names, rows.Err()
}

func loadKanbanGoalPageRows(ctx context.Context, tx *sql.Tx, projectID string, afterRowID int64, limit int) ([]kanbanGoalRow, bool, error) {
	var conds []string
	var args []any
	conds = append(conds, "p.archived=0")
	if projectID != "" {
		conds = append(conds, "g.project_id=?")
		args = append(args, projectID)
	}
	if afterRowID > 0 {
		conds = append(conds, "g.rowid<?")
		args = append(args, afterRowID)
	}
	args = append(args, limit+1)
	// #nosec G202 -- conds are fixed literal SQL predicates using placeholders.
	query := `SELECT g.rowid, g.record
		FROM epic_goals g
		JOIN projects p ON p.id=g.project_id
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY g.rowid DESC
		LIMIT ?`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var out []kanbanGoalRow
	hasMore := false
	for rows.Next() {
		if len(out) == limit {
			hasMore = true
			break
		}
		var rowID int64
		var raw []byte
		if err := rows.Scan(&rowID, &raw); err != nil {
			return nil, false, err
		}
		var g domain.EpicGoal
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, false, err
		}
		out = append(out, kanbanGoalRow{rowid: rowID, goal: g})
	}
	return out, hasMore, rows.Err()
}

func loadKanbanTaskPageRows(
	ctx context.Context,
	tx *sql.Tx,
	projectID, goalID string,
	cur kanbanTaskCursor,
	limit int,
) ([]kanbanPickedTask, bool, error) {
	var picked []kanbanPickedTask
	if !cur.active || cur.tier == 1 {
		rows, err := queryKanbanTaskTier(ctx, tx, 1, projectID, goalID, cur, limit+1)
		if err != nil {
			return nil, false, err
		}
		picked = append(picked, rows...)
	}
	if len(picked) <= limit && (!cur.active || cur.tier <= 2) {
		need := (limit + 1) - len(picked)
		rows, err := queryKanbanTaskTier(ctx, tx, 2, projectID, goalID, cur, need)
		if err != nil {
			return nil, false, err
		}
		picked = append(picked, rows...)
	}
	hasMore := len(picked) > limit
	if hasMore {
		picked = picked[:limit]
	}
	return picked, hasMore, nil
}

func queryKanbanTaskTier(
	ctx context.Context,
	tx *sql.Tx,
	tier int,
	projectID, goalID string,
	cur kanbanTaskCursor,
	limit int,
) ([]kanbanPickedTask, error) {
	if limit <= 0 {
		return nil, nil
	}
	var joins string
	var conds []string
	var args []any
	conds = append(conds, "p.archived=0")
	if tier == 1 {
		conds = append(conds, "coalesce(json_extract(r.record,'$.state'),'') NOT IN ('done','closed_external')")
	} else {
		conds = append(conds, "coalesce(json_extract(r.record,'$.state'),'') IN ('done','closed_external')")
	}
	if projectID != "" {
		conds = append(conds, "r.project_id=?")
		args = append(args, projectID)
	}
	if goalID != "" {
		joins = ` JOIN epic_goal_requests l ON l.request_id=r.id AND l.project_id=r.project_id
		          JOIN epic_goals g ON g.id=l.goal_id AND g.project_id=r.project_id`
		conds = append(conds, "l.goal_id=?")
		args = append(args, goalID)
	}
	if cur.active && cur.tier == tier {
		conds = append(conds, "(r.rowid<? OR (r.rowid=? AND coalesce(c.rowid,0)>?))")
		args = append(args, cur.reqRowID, cur.reqRowID, cur.cardRowID)
	}
	args = append(args, limit)
	// #nosec G202 -- joins and conds are fixed literal SQL fragments using placeholders.
	query := `SELECT r.rowid, coalesce(c.rowid,0), r.id, coalesce(c.id,'')
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id` + joins + `
		LEFT JOIN request_cards c ON c.request_id=r.id
		WHERE ` + strings.Join(conds, " AND ") + `
		ORDER BY r.rowid DESC, coalesce(c.rowid,0) ASC
		LIMIT ?`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []kanbanPickedTask
	for rows.Next() {
		var item kanbanPickedTask
		item.tier = tier
		if err := rows.Scan(&item.reqRowID, &item.cardRowID, &item.reqID, &item.cardID); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func uniquePickedRequestIDs(picked []kanbanPickedTask) []string {
	seen := make(map[string]bool, len(picked))
	out := make([]string, 0, len(picked))
	for _, p := range picked {
		if !seen[p.reqID] {
			seen[p.reqID] = true
			out = append(out, p.reqID)
		}
	}
	return out
}

func forEachIDChunk(ids []string, fn func([]string) error) error {
	for start := 0; start < len(ids); start += kanbanInChunkSize {
		end := min(start+kanbanInChunkSize, len(ids))
		if err := fn(ids[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func loadKanbanRequestsByIDs(ctx context.Context, tx *sql.Tx, ids []string) (map[string]domain.Request, error) {
	out := make(map[string]domain.Request, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	hasReqCol, err := hasColumn(ctx, tx, "work_requests", "review_required")
	if err != nil {
		return nil, err
	}
	hasProjMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, err
	}
	err = forEachIDChunk(ids, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		query := `SELECT r.record, 0, 'coordinator' FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id IN ` + inSQL
		if hasReqCol && hasProjMode {
			// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
			query = `SELECT r.record, r.review_required, p.review_mode FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id IN ` + inSQL
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw []byte
			var reqRequired bool
			var projMode string
			if err := rows.Scan(&raw, &reqRequired, &projMode); err != nil {
				return err
			}
			var req domain.Request
			if err := json.Unmarshal(raw, &req); err != nil {
				return err
			}
			if hasReqCol && hasProjMode {
				if domain.IsRequestClosed(req.State) {
					req.ReviewRequired = reqRequired
				} else {
					req.ReviewRequired = reqRequired || projMode == string(domain.ReviewModeRevmux)
				}
			}
			out[req.ID] = req
		}
		return rows.Err()
	})
	return out, err
}

func loadKanbanReqEnrich(ctx context.Context, tx *sql.Tx, reqIDs []string, includeGoalSubs bool) (kanbanReqEnrich, error) {
	e := kanbanReqEnrich{
		cards:        make(map[string]map[string]ovCardInfo),
		cardTotals:   make(map[string]int),
		cardDone:     make(map[string]int),
		cardSubs:     make(map[string]map[string]kanbanCardGoalSub),
		assigns:      make(map[string][]ovAssignment),
		turns:        make(map[string][]ovTurn),
		activeRev:    make(map[string]*OverviewReview),
		latestRev:    make(map[string]*OverviewReview),
		openQuestion: make(map[string]int),
	}
	if len(reqIDs) == 0 {
		return e, nil
	}
	err := forEachIDChunk(reqIDs, func(chunk []string) error {
		cards, totals, done, err := loadOverviewCards(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, m := range cards {
			e.cards[rid] = m
		}
		for rid, n := range totals {
			e.cardTotals[rid] = n
		}
		for rid, n := range done {
			e.cardDone[rid] = n
		}
		if includeGoalSubs {
			if err := loadKanbanCardGoalSubsChunk(ctx, tx, chunk, e.cardSubs); err != nil {
				return err
			}
		}
		assigns, err := loadOverviewAssignments(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, list := range assigns {
			e.assigns[rid] = list
		}
		turns, err := loadOverviewTurns(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, list := range turns {
			e.turns[rid] = list
		}
		active, latest, err := loadOverviewReviews(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, rv := range active {
			e.activeRev[rid] = rv
		}
		for rid, rv := range latest {
			e.latestRev[rid] = rv
		}
		return loadKanbanOpenQuestionCountsChunk(ctx, tx, chunk, e.openQuestion)
	})
	return e, err
}

func loadKanbanCardGoalSubsChunk(ctx context.Context, tx *sql.Tx, chunk []string, dst map[string]map[string]kanbanCardGoalSub) error {
	hasCols, err := hasColumn(ctx, tx, "request_cards", "submitted_goal_id")
	if err != nil || !hasCols {
		return err
	}
	inSQL, args := sqlInClause(chunk)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, id, coalesce(submitted_goal_id,''), coalesce(submitted_goal_version,0)
		 FROM request_cards WHERE request_id IN `+inSQL, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid, cid, gid string
		var ver int64
		if err := rows.Scan(&rid, &cid, &gid, &ver); err != nil {
			return err
		}
		if dst[rid] == nil {
			dst[rid] = make(map[string]kanbanCardGoalSub)
		}
		dst[rid][cid] = kanbanCardGoalSub{goalID: gid, version: ver}
	}
	return rows.Err()
}

func loadKanbanOpenQuestionCountsChunk(ctx context.Context, tx *sql.Tx, chunk []string, dst map[string]int) error {
	inSQL, args := sqlInClause(chunk)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, count(*) FROM request_decisions
		 WHERE request_id IN `+inSQL+` AND coalesce(json_extract(record,'$.choice'),'')=''
		 GROUP BY request_id`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid string
		var cnt int
		if err := rows.Scan(&rid, &cnt); err != nil {
			return err
		}
		dst[rid] = cnt
	}
	return rows.Err()
}

func loadKanbanGoalBundles(
	ctx context.Context,
	tx *sql.Tx,
	picked []kanbanGoalRow,
	goalIDs []string,
) (map[string]*kanbanGoalBundle, []string, error) {
	bundles := make(map[string]*kanbanGoalBundle, len(picked))
	for _, row := range picked {
		bundles[row.goal.ID] = &kanbanGoalBundle{
			goal:       row.goal,
			versions:   make(map[int64]domain.EpicGoalVersion),
			decisions:  make(map[int64]domain.EpicGoalDecision),
			linksByKey: make(map[string]kanbanGoalLinkReq),
		}
	}
	if err := loadKanbanGoalVersionsAndDecisions(ctx, tx, goalIDs, bundles); err != nil {
		return nil, nil, err
	}
	if err := loadKanbanLatestResearch(ctx, tx, goalIDs, bundles); err != nil {
		return nil, nil, err
	}
	linkedReqIDs, err := loadKanbanGoalLinksAndRequests(ctx, tx, goalIDs, bundles)
	if err != nil {
		return nil, nil, err
	}
	return bundles, linkedReqIDs, nil
}

func loadKanbanEpicContextForRequests(
	ctx context.Context,
	tx *sql.Tx,
	reqIDs []string,
) (map[string]domain.EpicGoalRequestLink, map[string]*kanbanGoalBundle, error) {
	reqToGoal := make(map[string]domain.EpicGoalRequestLink)
	bundles := make(map[string]*kanbanGoalBundle)
	hasEpic, err := hasTable(ctx, tx, "epic_goal_requests")
	if err != nil || !hasEpic || len(reqIDs) == 0 {
		return reqToGoal, bundles, err
	}
	goalIDSet := make(map[string]bool)
	var goalIDs []string
	err = forEachIDChunk(reqIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx,
			`SELECT l.goal_id, l.project_id, l.request_id, l.delivery_item_key, l.linked_at, g.record
			 FROM epic_goal_requests l
			 JOIN work_requests r ON r.id=l.request_id AND r.project_id=l.project_id
			 JOIN epic_goals g ON g.id=l.goal_id AND g.project_id=r.project_id
			 WHERE l.request_id IN `+inSQL, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var link domain.EpicGoalRequestLink
			var rawGoal []byte
			if err := rows.Scan(&link.GoalID, &link.ProjectID, &link.RequestID, &link.DeliveryItemKey, &link.LinkedAt, &rawGoal); err != nil {
				return err
			}
			var g domain.EpicGoal
			if err := json.Unmarshal(rawGoal, &g); err != nil {
				return err
			}
			reqToGoal[link.RequestID] = link
			if !goalIDSet[g.ID] {
				goalIDSet[g.ID] = true
				goalIDs = append(goalIDs, g.ID)
				bundles[g.ID] = &kanbanGoalBundle{
					goal:       g,
					versions:   make(map[int64]domain.EpicGoalVersion),
					decisions:  make(map[int64]domain.EpicGoalDecision),
					linksByKey: make(map[string]kanbanGoalLinkReq),
				}
			}
		}
		return rows.Err()
	})
	if err != nil || len(goalIDs) == 0 {
		return reqToGoal, bundles, err
	}
	if err := loadKanbanGoalVersionsAndDecisions(ctx, tx, goalIDs, bundles); err != nil {
		return nil, nil, err
	}
	if _, err := loadKanbanGoalLinksAndRequests(ctx, tx, goalIDs, bundles); err != nil {
		return nil, nil, err
	}
	return reqToGoal, bundles, nil
}

func loadKanbanGoalVersionsAndDecisions(ctx context.Context, tx *sql.Tx, goalIDs []string, bundles map[string]*kanbanGoalBundle) error {
	if err := forEachIDChunk(goalIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx,
			`SELECT goal_id, version, record FROM epic_goal_versions WHERE goal_id IN `+inSQL+` ORDER BY goal_id, version ASC`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var gid string
			var ver int64
			var raw []byte
			if err := rows.Scan(&gid, &ver, &raw); err != nil {
				return err
			}
			b := bundles[gid]
			if b == nil {
				continue
			}
			var v domain.EpicGoalVersion
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			b.versions[ver] = v
			b.versionOrder = append(b.versionOrder, ver)
			cp := v
			b.latestVersion = &cp
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	return forEachIDChunk(goalIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx,
			`SELECT goal_id, goal_version, record FROM epic_goal_decisions WHERE goal_id IN `+inSQL+` ORDER BY goal_id, goal_version ASC`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var gid string
			var ver int64
			var raw []byte
			if err := rows.Scan(&gid, &ver, &raw); err != nil {
				return err
			}
			b := bundles[gid]
			if b == nil {
				continue
			}
			var dec domain.EpicGoalDecision
			if err := json.Unmarshal(raw, &dec); err != nil {
				return err
			}
			b.decisions[ver] = dec
			if dec.Decision == domain.EpicGoalDecisionApproved && ver > b.approvedVer {
				b.approvedVer = ver
			}
		}
		return rows.Err()
	})
}

func loadKanbanLatestResearch(ctx context.Context, tx *sql.Tx, goalIDs []string, bundles map[string]*kanbanGoalBundle) error {
	hasRes, err := hasTable(ctx, tx, "epic_research_attempts")
	if err != nil || !hasRes {
		return err
	}
	return forEachIDChunk(goalIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx, `
			SELECT a.operation_id, a.goal_id, a.project_id, o.state, a.expected_version, a.decision_id,
			       a.base_sha, o.reason_code, a.produced_version, o.created_at, o.updated_at, o.started_at, o.finished_at
			FROM epic_research_attempts a
			JOIN background_operations o ON o.id=a.operation_id
			WHERE a.rowid IN (SELECT max(rowid) FROM epic_research_attempts WHERE goal_id IN `+inSQL+` GROUP BY goal_id)`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a domain.EpicResearchAttempt
			var opState string
			var producedVersion sql.NullInt64
			var startedAt, finishedAt sql.NullString
			if err := rows.Scan(&a.AttemptID, &a.GoalID, &a.ProjectID, &opState, &a.ExpectedVersion, &a.DecisionID,
				&a.BaseSHA, &a.ReasonCode, &producedVersion, &a.CreatedAt, &a.UpdatedAt, &startedAt, &finishedAt); err != nil {
				return err
			}
			a.State = domain.EpicResearchStateFromOperation(domain.BackgroundOperationState(opState))
			if producedVersion.Valid {
				a.ProducedVersion = producedVersion.Int64
			}
			if startedAt.Valid {
				a.StartedAt = startedAt.String
			}
			if finishedAt.Valid {
				a.FinishedAt = finishedAt.String
			}
			if b := bundles[a.GoalID]; b != nil {
				cp := a
				b.research = &cp
			}
		}
		return rows.Err()
	})
}

func loadKanbanGoalLinksAndRequests(ctx context.Context, tx *sql.Tx, goalIDs []string, bundles map[string]*kanbanGoalBundle) ([]string, error) {
	seenReq := make(map[string]bool)
	var reqIDs []string
	err := forEachIDChunk(goalIDs, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		rows, err := tx.QueryContext(ctx, `
			SELECT l.goal_id, l.project_id, l.request_id, l.delivery_item_key, l.linked_at, r.record
			FROM epic_goal_requests l
			JOIN work_requests r ON r.id=l.request_id AND r.project_id=l.project_id
			JOIN epic_goals g ON g.id=l.goal_id AND g.project_id=r.project_id
			WHERE l.goal_id IN `+inSQL+`
			ORDER BY l.goal_id, l.delivery_item_key, l.request_id`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var link domain.EpicGoalRequestLink
			var rawReq []byte
			if err := rows.Scan(&link.GoalID, &link.ProjectID, &link.RequestID, &link.DeliveryItemKey, &link.LinkedAt, &rawReq); err != nil {
				return err
			}
			var req domain.Request
			if err := json.Unmarshal(rawReq, &req); err != nil {
				return err
			}
			if req.EpicWork != nil {
				link.GoalVersion = req.EpicWork.Version
			}
			if req.Result != nil {
				link.ResultVersion = req.Result.EpicGoalVersion
			}
			if b := bundles[link.GoalID]; b != nil {
				entry := kanbanGoalLinkReq{link: link, req: req}
				b.linksByKey[link.DeliveryItemKey] = entry
				b.linksOrder = append(b.linksOrder, entry)
			}
			if !seenReq[req.ID] {
				seenReq[req.ID] = true
				reqIDs = append(reqIDs, req.ID)
			}
		}
		return rows.Err()
	})
	return reqIDs, err
}

func (b *kanbanGoalBundle) managed() bool {
	return strings.TrimSpace(b.goal.Brief) != ""
}

func (b *kanbanGoalBundle) currentVersion() int64 {
	if b.latestVersion != nil {
		return b.latestVersion.Version
	}
	return b.goal.CurrentVersion
}

func (b *kanbanGoalBundle) currentDecision() *domain.EpicGoalDecision {
	ver := b.currentVersion()
	if ver <= 0 {
		return nil
	}
	if dec, ok := b.decisions[ver]; ok {
		cp := dec
		return &cp
	}
	return nil
}

func (b *kanbanGoalBundle) isVersionApproved(version int64) bool {
	if version <= 0 {
		return false
	}
	dec, ok := b.decisions[version]
	return ok && dec.Decision == domain.EpicGoalDecisionApproved
}

func (b *kanbanGoalBundle) itemAffectedAfter(key string, sinceVersion, upToVersion int64) bool {
	for _, ver := range b.versionOrder {
		if ver <= sinceVersion || ver > upToVersion {
			continue
		}
		v := b.versions[ver]
		if v.Diff != nil && slices.Contains(v.Diff.AffectedItems, key) {
			return true
		}
	}
	return false
}

func (b *kanbanGoalBundle) deliveryItemForVersion(key string, version int64) (domain.EpicGoalDeliveryItem, bool) {
	if v, ok := b.versions[version]; ok {
		for _, item := range v.DeliveryScope {
			if item.Key == key {
				return item, true
			}
		}
	}
	if b.latestVersion != nil {
		for _, item := range b.latestVersion.DeliveryScope {
			if item.Key == key {
				return item, true
			}
		}
	}
	return domain.EpicGoalDeliveryItem{}, false
}

func (b *kanbanGoalBundle) effectiveVersionForRequest(req domain.Request) (effective int64, suspended bool) {
	if b.managed() {
		if req.EpicWork == nil {
			return 0, false
		}
		if req.EpicWork.Version == 0 {
			return 0, true
		}
		return req.EpicWork.Version, false
	}
	cur := b.currentVersion()
	if b.isVersionApproved(cur) {
		return cur, false
	}
	return 0, false
}

func (b *kanbanGoalBundle) epicDependenciesForRequest(itemKey string, req domain.Request) []KanbanEpicDependency {
	out := []KanbanEpicDependency{}
	if !b.managed() {
		return out
	}
	effVer, _ := b.effectiveVersionForRequest(req)
	item, ok := b.deliveryItemForVersion(itemKey, effVer)
	if !ok || len(item.DependsOn) == 0 {
		return out
	}
	for _, depKey := range item.DependsOn {
		dep := KanbanEpicDependency{DeliveryItemKey: depKey}
		if depItem, found := b.deliveryItemForVersion(depKey, effVer); found {
			dep.DeliveryItemTitle = truncateOverviewPreview(depItem.Title, overviewQuestionPreviewRunes)
		}
		if parent, linked := b.linksByKey[depKey]; linked {
			rid := parent.req.ID
			st := parent.req.State
			dep.RequestID = &rid
			dep.RequestState = &st
			if parent.req.EpicWork != nil {
				dep.EffectiveVersion = parent.req.EpicWork.Version
			}
			if parent.req.Result != nil {
				dep.ResultVersion = parent.req.Result.EpicGoalVersion
			}
			dep.Satisfied = parent.req.State == "done" &&
				dep.EffectiveVersion > 0 &&
				dep.ResultVersion == dep.EffectiveVersion
		}
		out = append(out, dep)
	}
	return out
}

func (b *kanbanGoalBundle) epicWaitForRequest(itemKey string, req domain.Request, deps []KanbanEpicDependency) string {
	if domain.IsRequestClosed(req.State) {
		return ""
	}
	effVer, suspended := b.effectiveVersionForRequest(req)
	if suspended {
		return "version_suspended"
	}
	if effVer <= 0 || !b.isVersionApproved(effVer) {
		return "goal_unapproved"
	}
	if !b.managed() && (b.latestVersion == nil || !hasDeliveryItemKey(b.latestVersion.DeliveryScope, itemKey)) {
		return "goal_unapproved"
	}
	for _, dep := range deps {
		if !dep.Satisfied {
			return "epic_dependency"
		}
	}
	return ""
}

func legacyCardsFreshForVersion(subs map[string]kanbanCardGoalSub, goalID string, approvedVer int64) bool {
	if len(subs) == 0 {
		return true
	}
	for _, sub := range subs {
		if sub.goalID != goalID || sub.version != approvedVer {
			return false
		}
	}
	return true
}

func resultNotBeforeVersion(resultCreatedAt, versionCreatedAt string) bool {
	if resultCreatedAt == "" || versionCreatedAt == "" {
		return false
	}
	resTS, err1 := time.Parse(time.RFC3339Nano, resultCreatedAt)
	verTS, err2 := time.Parse(time.RFC3339Nano, versionCreatedAt)
	if err1 != nil || err2 != nil {
		return false
	}
	return !resTS.Before(verTS)
}

func (b *kanbanGoalBundle) isWorkResultFresh(
	itemKey string,
	req domain.Request,
	effVer int64,
	suspended bool,
	cardSubs map[string]kanbanCardGoalSub,
) bool {
	cur := b.currentVersion()
	if cur <= 0 || !b.isVersionApproved(cur) {
		return false
	}
	if req.State != "done" || req.Result == nil || suspended || effVer <= 0 {
		return false
	}
	resVer := req.Result.EpicGoalVersion
	if b.managed() {
		if effVer > cur || !b.isVersionApproved(effVer) || resVer != effVer {
			return false
		}
		return !b.itemAffectedAfter(itemKey, effVer, cur)
	}
	if resVer == cur {
		return true
	}
	if resVer != 0 {
		return false
	}
	return legacyCardsFreshForVersion(cardSubs, b.goal.ID, cur) &&
		b.latestVersion != nil && resultNotBeforeVersion(req.Result.CreatedAt, b.latestVersion.CreatedAt)
}

func classifyKanbanResearch(b *kanbanGoalBundle, curDec *domain.EpicGoalDecision) (*KanbanGoalResearch, bool, bool) {
	if b.research == nil {
		return nil, false, false
	}
	a := b.research
	curVer := b.currentVersion()
	active := a.State == domain.EpicResearchQueued || a.State == domain.EpicResearchSetup || a.State == domain.EpicResearchRunning
	failedOrUnknown := a.State == domain.EpicResearchFailed || a.State == domain.EpicResearchUnknown
	matchesCur := a.ExpectedVersion == curVer && (curVer == 0 || (curDec != nil && curDec.Decision == domain.EpicGoalDecisionChangesRequested && a.DecisionID == curDec.ID))
	isBlockingResearch := active || (failedOrUnknown && matchesCur)
	isProducedCurrent := a.State == domain.EpicResearchProposed && curVer > 0 && a.ProducedVersion == curVer
	kr := &KanbanGoalResearch{
		AttemptID:       a.AttemptID,
		State:           a.State,
		ExpectedVersion: a.ExpectedVersion,
		DecisionID:      a.DecisionID,
		BaseSHA:         a.BaseSHA,
		ReasonCode:      a.ReasonCode,
		ProducedVersion: a.ProducedVersion,
		Current:         isBlockingResearch || isProducedCurrent,
		CreatedAt:       a.CreatedAt,
		UpdatedAt:       a.UpdatedAt,
		StartedAt:       a.StartedAt,
		FinishedAt:      a.FinishedAt,
	}
	return kr, active, failedOrUnknown && matchesCur
}

func buildKanbanGoalItem(b *kanbanGoalBundle, projectName string, enrich kanbanReqEnrich, asOf time.Time) KanbanGoalItem {
	curVer := b.currentVersion()
	curDec := b.currentDecision()
	title := b.goal.Brief
	if b.latestVersion != nil && strings.TrimSpace(b.latestVersion.Goal) != "" {
		title = b.latestVersion.Goal
	}
	item := KanbanGoalItem{
		ID:              b.goal.ID,
		ProjectID:       b.goal.ProjectID,
		ProjectName:     projectName,
		Managed:         b.managed(),
		Title:           truncateOverviewPreview(title, overviewGoalPreviewRunes),
		Brief:           truncateOverviewPreview(b.goal.Brief, overviewGoalPreviewRunes),
		EpicKey:         b.goal.EpicKey,
		CurrentVersion:  curVer,
		ApprovedVersion: b.approvedVer,
		Works:           []KanbanGoalWork{},
		CreatedAt:       b.goal.CreatedAt,
	}
	if curDec != nil {
		kind := curDec.Decision
		item.CurrentDecision = &kind
		item.CurrentDecisionID = curDec.ID
		item.CurrentDecisionAt = curDec.CreatedAt
		item.CurrentDecisionComment = truncateOverviewPreview(curDec.Comment, overviewQuestionPreviewRunes)
	}
	research, activeRes, failedCurrentRes := classifyKanbanResearch(b, curDec)
	item.Research = research
	item.Works, item.WorksSummary = buildKanbanGoalWorks(b, curDec, enrich, asOf)
	item.Stage = resolveKanbanGoalStage(curVer, curDec, activeRes, failedCurrentRes, item.WorksSummary.AllWorksCompleted)
	if item.Stage == "works_completed" {
		item.CompletionNotice = KanbanWorksCompletedNotice
	}
	return item
}

func resolveKanbanGoalStage(curVer int64, curDec *domain.EpicGoalDecision, activeRes, failedCurrentRes, allCompleted bool) string {
	if activeRes {
		return "research"
	}
	if curVer == 0 {
		if failedCurrentRes {
			return "research"
		}
		return "idea"
	}
	if curDec == nil {
		return "awaiting_decision"
	}
	switch curDec.Decision {
	case domain.EpicGoalDecisionChangesRequested:
		if failedCurrentRes {
			return "research"
		}
		return "changes_requested"
	case domain.EpicGoalDecisionDeferred:
		return "deferred"
	case domain.EpicGoalDecisionRejected:
		return "rejected"
	case domain.EpicGoalDecisionApproved:
		if allCompleted {
			return "works_completed"
		}
		return "in_progress"
	default:
		return "awaiting_decision"
	}
}

func buildKanbanGoalWorks(
	b *kanbanGoalBundle,
	curDec *domain.EpicGoalDecision,
	enrich kanbanReqEnrich,
	asOf time.Time,
) ([]KanbanGoalWork, KanbanGoalWorksSummary) {
	works := []KanbanGoalWork{}
	var sum KanbanGoalWorksSummary
	if b.latestVersion == nil {
		return works, sum
	}
	scope := b.latestVersion.DeliveryScope
	sum.ScopeTotal = len(scope)
	seenKeys := make(map[string]bool, len(scope))
	allScopeFresh := len(scope) > 0 && curDec != nil && curDec.Decision == domain.EpicGoalDecisionApproved

	for _, sc := range scope {
		seenKeys[sc.Key] = true
		entry, linked := b.linksByKey[sc.Key]
		w := buildKanbanGoalWorkRow(b, sc.Key, sc.Title, entry, linked, enrich, asOf)
		works = append(works, w)
		accumulateKanbanGoalWorkSummary(&sum, w, linked)
		if !linked || !w.ResultFresh {
			allScopeFresh = false
		}
	}
	for _, entry := range b.linksOrder {
		if seenKeys[entry.link.DeliveryItemKey] {
			continue
		}
		w := buildKanbanGoalWorkRow(b, entry.link.DeliveryItemKey, entry.link.DeliveryItemKey, entry, true, enrich, asOf)
		works = append(works, w)
		accumulateKanbanGoalWorkSummary(&sum, w, true)
	}
	sum.AllWorksCompleted = allScopeFresh
	sum.AcceptanceConfirmed = false
	return works, sum
}

func buildKanbanGoalWorkRow(
	b *kanbanGoalBundle,
	key, title string,
	entry kanbanGoalLinkReq,
	linked bool,
	enrich kanbanReqEnrich,
	asOf time.Time,
) KanbanGoalWork {
	w := KanbanGoalWork{
		DeliveryItemKey:        key,
		DeliveryItemTitle:      truncateOverviewPreview(title, overviewQuestionPreviewRunes),
		UnfinishedDependencies: []string{},
	}
	if !linked {
		if b.approvedVer == 0 {
			w.WaitReason = "not_materialized"
		} else {
			w.WaitReason = "missing_request"
		}
		return w
	}
	req := entry.req
	rid := req.ID
	st := req.State
	w.RequestID = &rid
	w.RequestState = &st
	w.ClosedExternal = req.State == domain.RequestClosedExternal
	w.EffectiveVersion, w.Suspended = b.effectiveVersionForRequest(req)
	if req.Result != nil {
		w.ResultVersion = req.Result.EpicGoalVersion
	}
	w.ResultFresh = b.isWorkResultFresh(key, req, w.EffectiveVersion, w.Suspended, enrich.cardSubs[req.ID])
	w.CardsTotal = enrich.cardTotals[req.ID]
	w.CardsDone = enrich.cardDone[req.ID]
	w.OpenQuestions = enrich.openQuestion[req.ID]
	w.HasActiveReview = enrich.activeRev[req.ID] != nil

	deps := b.epicDependenciesForRequest(key, req)
	for _, dep := range deps {
		if !dep.Satisfied {
			w.UnfinishedDependencies = append(w.UnfinishedDependencies, dep.DeliveryItemKey)
		}
	}

	assigns := enrich.assigns[req.ID]
	openByClaim := indexOpenTurnsByClaim(enrich.turns[req.ID])
	for _, a := range assigns {
		switch a.phase {
		case "setup", "running":
			if w.Running == nil {
				w.Running = buildKanbanRunning(a, openByClaim, enrich.cards[req.ID], asOf)
			}
		case "blocked":
			w.ActiveBlockers++
		}
	}
	w.WaitReason = resolveKanbanGoalWorkWaitReason(b, key, req, deps, w, assigns, enrich.cards[req.ID], asOf)
	return w
}

func resolveKanbanGoalWorkWaitReason(
	b *kanbanGoalBundle,
	key string,
	req domain.Request,
	deps []KanbanEpicDependency,
	w KanbanGoalWork,
	assigns []ovAssignment,
	cards map[string]ovCardInfo,
	asOf time.Time,
) string {
	if domain.IsRequestClosed(req.State) || w.Running != nil || w.ActiveBlockers > 0 || w.HasActiveReview {
		return ""
	}
	if reason := b.epicWaitForRequest(key, req, deps); reason != "" {
		return reason
	}
	if w.OpenQuestions > 0 {
		return "owner_question"
	}
	if q := selectOverviewQueued(assigns, req.State, cards, w.OpenQuestions, asOf); q != nil {
		return q.QueueReason
	}
	return ""
}

func accumulateKanbanGoalWorkSummary(sum *KanbanGoalWorksSummary, w KanbanGoalWork, linked bool) {
	if !linked {
		return
	}
	sum.LinkedTotal++
	sum.OpenQuestions += w.OpenQuestions
	if w.ActiveBlockers > 0 {
		sum.Blocked++
	}
	if w.ClosedExternal {
		sum.ClosedExternal++
		return
	}
	if w.RequestState != nil && *w.RequestState == "done" {
		if w.ResultFresh {
			sum.FreshDone++
		} else {
			sum.StaleDone++
		}
		return
	}
	if w.Suspended {
		sum.Suspended++
	} else if w.WaitReason == "epic_dependency" {
		sum.WaitingDependencies++
	}
	if w.RequestState != nil {
		switch *w.RequestState {
		case "in_progress":
			sum.InProgress++
		case "todo":
			sum.Todo++
		}
	}
}

func indexOpenTurnsByClaim(turns []ovTurn) map[string]ovTurn {
	out := make(map[string]ovTurn)
	for _, t := range turns {
		if t.status == "open" && t.claimID != "" {
			out[t.claimID] = t
		}
	}
	return out
}

// buildKanbanRunning strictly binds 3A attempt metadata and last_activity to the
// exact open claim_id and matching participant. Stale or cross-participant turns
// are never attached.
func buildKanbanRunning(a ovAssignment, openByClaim map[string]ovTurn, cards map[string]ovCardInfo, asOf time.Time) *OverviewRunning {
	if (a.phase != "setup" && a.phase != "running") || a.claim == "" {
		return nil
	}
	role, cardID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	r := &OverviewRunning{
		ClaimID:     a.claim,
		Participant: a.participant,
		Role:        role,
		CardID:      cardID,
		CardTitle:   cardTitle,
		CardStage:   cardStage,
		TurnPhase:   a.phase,
	}
	turn, ok := openByClaim[a.claim]
	if !ok || turn.claimID != a.claim || turn.participant != a.participant || turn.status != "open" {
		return r
	}
	r.Adapter = turn.adapter
	r.ConfiguredModel = turn.configuredModel
	if !turn.claimedAt.IsZero() {
		el := max(int64(0), asOf.Sub(turn.claimedAt).Milliseconds())
		r.ElapsedMS = &el
	}
	if a.phase == "running" && turn.phase == "running" && turn.activity.Valid() {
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

func buildKanbanQueuedForParticipant(a ovAssignment, cards map[string]ovCardInfo, asOf time.Time) *KanbanQueued {
	role, cardID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
	reason := "ready_for_slot"
	var retryAfter *string
	if a.deferred(asOf) {
		reason = "setup_retry_backoff"
		ts := time.UnixMilli(*a.setupRetryAfter).UTC().Format(time.RFC3339Nano)
		retryAfter = &ts
	} else if a.directed {
		reason = "directed_message"
	}
	return &KanbanQueued{
		Participant:     a.participant,
		Role:            role,
		CardID:          cardID,
		CardTitle:       cardTitle,
		CardStage:       cardStage,
		QueueReason:     reason,
		SetupRetryCount: a.setupRetryCount,
		RetryAfter:      retryAfter,
	}
}

func buildKanbanBlockerFromOverview(b OverviewBlocker) *KanbanBlocker {
	return &KanbanBlocker{
		Participant:     b.Participant,
		Role:            b.Role,
		CardID:          b.CardID,
		CardTitle:       b.CardTitle,
		BlockSource:     b.BlockSource,
		BlockerKind:     b.BlockerKind,
		Outcome:         b.Outcome,
		FailureKind:     b.FailureKind,
		StopReason:      b.StopReason,
		TurnPhase:       b.TurnPhase,
		Adapter:         b.Adapter,
		ConfiguredModel: b.ConfiguredModel,
		Review:          b.Review,
		BlockedSince:    b.BlockedSince,
		ElapsedMS:       b.ElapsedMS,
	}
}

func mapKanbanCardStage(reqState, cardState string) (boardStage, stageDetail string, closedExternal, unknownStage bool) {
	if reqState == domain.RequestClosedExternal {
		detail := cardState
		if detail == "" {
			detail = domain.RequestClosedExternal
		}
		return domain.RequestClosedExternal, detail, true, false
	}
	switch cardState {
	case "planned":
		return "waiting", "planned", false, false
	case "development":
		return "development", "development", false, false
	case "review":
		return "review", "review", false, false
	case "testing":
		return "testing", "testing", false, false
	case "pull_request":
		return "delivery", "pull_request", false, false
	case "release":
		return "delivery", "release", false, false
	case "done":
		return "done", "done", false, false
	default:
		detail := cardState
		if detail == "" {
			detail = "unknown"
		}
		return "unknown", detail, false, true
	}
}

func mapKanbanRequestStage(reqState string, activeReview *OverviewReview, epicWait string) (boardStage, stageDetail string, closedExternal, unknownStage bool) {
	switch reqState {
	case domain.RequestClosedExternal:
		return domain.RequestClosedExternal, domain.RequestClosedExternal, true, false
	case "done":
		return "done", "done", false, false
	case "todo":
		return "waiting", "todo", false, false
	case "in_progress":
		if activeReview != nil {
			return "review", "request_review", false, false
		}
		if epicWait != "" {
			return "waiting", "in_progress", false, false
		}
		return "development", "in_progress", false, false
	default:
		detail := reqState
		if detail == "" {
			detail = "unknown"
		}
		return "unknown", detail, false, true
	}
}

func buildKanbanTaskItem(
	p kanbanPickedTask,
	req domain.Request,
	projectName string,
	link *domain.EpicGoalRequestLink,
	bundle *kanbanGoalBundle,
	enrich kanbanReqEnrich,
	asOf time.Time,
) KanbanTaskItem {
	cards := enrich.cards[req.ID]
	assigns := enrich.assigns[req.ID]
	turns := enrich.turns[req.ID]
	activeRev := enrich.activeRev[req.ID]
	latestRev := enrich.latestRev[req.ID]
	openQ := enrich.openQuestion[req.ID]

	item := KanbanTaskItem{
		ProjectID:        req.ProjectID,
		ProjectName:      projectName,
		RequestID:        req.ID,
		RequestGoal:      truncateOverviewPreview(req.Goal, overviewGoalPreviewRunes),
		RequestState:     req.State,
		CardDependencies: []KanbanCardDependency{},
		EpicDependencies: []KanbanEpicDependency{},
		ActiveReview:     activeRev,
		LatestReview:     latestRev,
		OpenQuestions:    openQ,
		CreatedAt:        req.CreatedAt,
	}

	epicWait := populateKanbanTaskEpicFields(&item, req, link, bundle)

	openByClaim := indexOpenTurnsByClaim(turns)
	var coordAssign *ovAssignment
	var targetAssign *ovAssignment
	targetParticipant := domain.Coordinator
	if p.cardID != "" {
		targetParticipant = p.cardID
	}
	for i := range assigns {
		a := assigns[i]
		if a.phase == "blocked" {
			item.RequestBlocked = true
			if a.participant == domain.Coordinator {
				item.RequestBlocker = buildKanbanBlockerFromOverview(buildOverviewBlocker(req, a, turns, cards, latestRev, asOf))
			}
		}
		if a.participant == domain.Coordinator {
			cp := a
			coordAssign = &cp
		}
		if a.participant == targetParticipant {
			cp := a
			targetAssign = &cp
		}
	}

	if p.cardID != "" {
		populateKanbanCardTask(&item, p.cardID, req, cards, turns, latestRev, openByClaim, targetAssign, coordAssign, epicWait, asOf)
	} else {
		populateKanbanCardlessTask(&item, req, cards, turns, latestRev, openByClaim, targetAssign, epicWait, asOf)
	}
	return item
}

func populateKanbanTaskEpicFields(item *KanbanTaskItem, req domain.Request, link *domain.EpicGoalRequestLink, bundle *kanbanGoalBundle) string {
	if link == nil || bundle == nil {
		return ""
	}
	gid := link.GoalID
	item.GoalID = &gid
	gTitle := bundle.goal.Brief
	if bundle.latestVersion != nil && strings.TrimSpace(bundle.latestVersion.Goal) != "" {
		gTitle = bundle.latestVersion.Goal
	}
	gTitle = truncateOverviewPreview(gTitle, overviewGoalPreviewRunes)
	item.GoalTitle = &gTitle
	item.GoalCurrentVersion = bundle.currentVersion()
	itemKey := link.DeliveryItemKey
	item.DeliveryItemKey = &itemKey
	effVer, suspended := bundle.effectiveVersionForRequest(req)
	item.EffectiveGoalVersion = effVer
	item.VersionSuspended = suspended
	if di, ok := bundle.deliveryItemForVersion(itemKey, effVer); ok {
		dt := truncateOverviewPreview(di.Title, overviewQuestionPreviewRunes)
		item.DeliveryItemTitle = &dt
	}
	item.EpicDependencies = bundle.epicDependenciesForRequest(itemKey, req)
	return bundle.epicWaitForRequest(itemKey, req, item.EpicDependencies)
}

func buildKanbanCardDependencies(dependsOn []string, cards map[string]ovCardInfo) ([]KanbanCardDependency, bool) {
	deps := make([]KanbanCardDependency, 0, len(dependsOn))
	hasUnsatisfied := false
	for _, depID := range dependsOn {
		dep := KanbanCardDependency{CardID: depID, CardStage: "unknown"}
		if dc, ok := cards[depID]; ok {
			dep.CardTitle = truncateOverviewPreview(dc.title, overviewQuestionPreviewRunes)
			if dc.state != "" {
				dep.CardStage = dc.state
			}
			dep.Satisfied = dc.state == "done"
		}
		if !dep.Satisfied {
			hasUnsatisfied = true
		}
		deps = append(deps, dep)
	}
	return deps, hasUnsatisfied
}

func applyKanbanTargetAssignment(
	item *KanbanTaskItem,
	req domain.Request,
	cards map[string]ovCardInfo,
	turns []ovTurn,
	latestRev *OverviewReview,
	openByClaim map[string]ovTurn,
	targetAssign *ovAssignment,
	epicWait string,
	asOf time.Time,
) {
	if targetAssign == nil {
		return
	}
	switch targetAssign.phase {
	case "setup", "running":
		item.Running = buildKanbanRunning(*targetAssign, openByClaim, cards, asOf)
	case "blocked":
		item.Blocked = buildKanbanBlockerFromOverview(buildOverviewBlocker(req, *targetAssign, turns, cards, latestRev, asOf))
	case "idle":
		if !item.RequestBlocked && item.ActiveReview == nil && epicWait == "" &&
			isOverviewQueued(*targetAssign, req.State, cards, item.OpenQuestions) {
			item.Queued = buildKanbanQueuedForParticipant(*targetAssign, cards, asOf)
		}
	}
}

func populateKanbanCardTask(
	item *KanbanTaskItem,
	cardID string,
	req domain.Request,
	cards map[string]ovCardInfo,
	turns []ovTurn,
	latestRev *OverviewReview,
	openByClaim map[string]ovTurn,
	targetAssign, coordAssign *ovAssignment,
	epicWait string,
	asOf time.Time,
) {
	c := cards[cardID]
	cid := cardID
	ctitle := truncateOverviewPreview(c.title, overviewQuestionPreviewRunes)
	cstage := c.state
	item.ID = "card:" + cardID
	item.Kind = "card"
	item.CardID = &cid
	item.CardTitle = &ctitle
	item.CardStage = &cstage
	item.CardVersion = c.version
	item.InConsultation = c.consultation == domain.CardConsultationPending
	item.Title = ctitle
	if item.Title == "" {
		item.Title = item.RequestGoal
	}
	item.BoardStage, item.StageDetail, item.ClosedExternal, item.UnknownStage = mapKanbanCardStage(req.State, c.state)

	var hasUnsatisfiedCardDep bool
	item.CardDependencies, hasUnsatisfiedCardDep = buildKanbanCardDependencies(c.dependsOn, cards)
	if coordAssign != nil && (coordAssign.phase == "setup" || coordAssign.phase == "running") {
		item.RequestRunning = buildKanbanRunning(*coordAssign, openByClaim, cards, asOf)
	}
	applyKanbanTargetAssignment(item, req, cards, turns, latestRev, openByClaim, targetAssign, epicWait, asOf)
	if !domain.IsRequestClosed(req.State) && c.state != "done" && item.Running == nil && item.Blocked == nil {
		item.WaitReason = resolveKanbanCardWaitReason(c.state, item.VersionSuspended, epicWait, item.InConsultation, hasUnsatisfiedCardDep, item.Queued)
	}
}

func resolveKanbanCardWaitReason(cardState string, suspended bool, epicWait string, inConsult, hasUnsatisfiedCardDep bool, queued *KanbanQueued) string {
	if suspended {
		return "version_suspended"
	}
	if epicWait != "" {
		return epicWait
	}
	if cardState == "planned" || cardState == "development" {
		if inConsult {
			return "consultation"
		}
		if hasUnsatisfiedCardDep {
			return "card_dependency"
		}
	}
	if queued != nil {
		return queued.QueueReason
	}
	return ""
}

func populateKanbanCardlessTask(
	item *KanbanTaskItem,
	req domain.Request,
	cards map[string]ovCardInfo,
	turns []ovTurn,
	latestRev *OverviewReview,
	openByClaim map[string]ovTurn,
	coordAssign *ovAssignment,
	epicWait string,
	asOf time.Time,
) {
	item.ID = "req:" + req.ID
	item.Kind = "request"
	if item.DeliveryItemTitle != nil && *item.DeliveryItemTitle != "" {
		item.Title = *item.DeliveryItemTitle
	} else {
		item.Title = item.RequestGoal
	}
	item.BoardStage, item.StageDetail, item.ClosedExternal, item.UnknownStage = mapKanbanRequestStage(req.State, item.ActiveReview, epicWait)

	if coordAssign != nil {
		switch coordAssign.phase {
		case "setup", "running":
			item.Running = buildKanbanRunning(*coordAssign, openByClaim, cards, asOf)
		case "blocked":
			item.Blocked = buildKanbanBlockerFromOverview(buildOverviewBlocker(req, *coordAssign, turns, cards, latestRev, asOf))
		case "idle":
			if !item.RequestBlocked && item.ActiveReview == nil && epicWait == "" &&
				isOverviewQueued(*coordAssign, req.State, cards, item.OpenQuestions) {
				item.Queued = buildKanbanQueuedForParticipant(*coordAssign, cards, asOf)
			}
		}
	}
	if !domain.IsRequestClosed(req.State) && item.Running == nil && item.Blocked == nil && item.ActiveReview == nil {
		switch {
		case item.VersionSuspended:
			item.WaitReason = "version_suspended"
		case epicWait != "":
			item.WaitReason = epicWait
		case item.OpenQuestions > 0:
			item.WaitReason = "owner_question"
		case item.Queued != nil:
			item.WaitReason = item.Queued.QueueReason
		}
	}
}
