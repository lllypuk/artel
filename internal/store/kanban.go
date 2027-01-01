package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultKanbanTasksLimit = 100
	MaxKanbanTasksLimit     = 200

	// Reserve room for the envelope and projects list so a single page never
	// exceeds the 4 MiB TUI/CLI HTTP response budget.
	kanbanPageMaxBytes = requestResponseBytes - 64*1024
	kanbanInChunkSize  = 500
)

// KanbanTasksQuery bounds the read-only owner Kanban tasks page.
type KanbanTasksQuery struct {
	ProjectID              string
	Limit                  int
	After                  string
	Closed                 string
	AsOf                   time.Time
	ProjectReviewMaxRounds map[string]int
	maxBytes               int // test hook; defaults to kanbanPageMaxBytes
}

// KanbanProject is a compact active-project entry for board filters.
type KanbanProject struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	ReviewMode domain.ReviewMode `json:"review_mode"`
}

// KanbanCardDependency describes an intra-request card dependency.
type KanbanCardDependency struct {
	CardID           string `json:"card_id"`
	CardShortID      int64  `json:"card_short_id,omitempty"`
	CardTitle        string `json:"card_title,omitempty"`
	CardStage        string `json:"card_stage"`
	CardReviewStatus string `json:"card_review_status,omitempty"`
	Satisfied        bool   `json:"satisfied"`
}

// KanbanQueued describes an idle eligible assignment waiting for a slot or setup retry backoff.
type KanbanQueued struct {
	Participant     string  `json:"participant"`
	Role            string  `json:"role"`
	CardID          *string `json:"card_id"`
	CardShortID     int64   `json:"card_short_id,omitempty"`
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

// KanbanTaskItem is one Kanban task row on GET /v1/kanban/tasks (either a card or a cardless request).
type KanbanTaskItem struct {
	ID                         string                            `json:"id"`
	Kind                       string                            `json:"kind"`
	ProjectID                  string                            `json:"project_id"`
	ProjectName                string                            `json:"project_name"`
	RequestID                  string                            `json:"request_id"`
	RequestShortID             int64                             `json:"request_short_id,omitempty"`
	RequestGoal                string                            `json:"request_goal"`
	RequestState               string                            `json:"request_state"`
	ProtocolVersion            string                            `json:"protocol_version,omitempty"`
	ExecutionMode              string                            `json:"execution_mode,omitempty"`
	UnknownProtocol            bool                              `json:"unknown_protocol,omitempty"`
	CardID                     *string                           `json:"card_id"`
	CardShortID                int64                             `json:"card_short_id,omitempty"`
	CardTitle                  *string                           `json:"card_title"`
	CardStage                  *string                           `json:"card_stage"`
	CardVersion                int64                             `json:"card_version"`
	CardReviewStatus           string                            `json:"card_review_status,omitempty"`
	CardReviewRound            int                               `json:"card_review_round,omitempty"`
	CardRevision               string                            `json:"card_revision,omitempty"`
	ResponsibleRole            string                            `json:"responsible_role,omitempty"`
	ResponsibleActor           string                            `json:"responsible_actor,omitempty"`
	Title                      string                            `json:"title"`
	BoardStage                 string                            `json:"board_stage"`
	StageDetail                string                            `json:"stage_detail"`
	ClosedExternal             bool                              `json:"closed_external"`
	ExternalCompletionRecorded bool                              `json:"external_completion_recorded,omitempty"`
	ExternalCompletionRevision string                            `json:"external_completion_revision,omitempty"`
	ActiveAcceptanceChecks     bool                              `json:"active_acceptance_checks,omitempty"`
	DeliveryStage              string                            `json:"delivery_stage,omitempty"`
	UnknownStage               bool                              `json:"unknown_stage"`
	InConsultation             bool                              `json:"in_consultation"`
	WaitReason                 string                            `json:"wait_reason,omitempty"`
	CardDependencies           []KanbanCardDependency            `json:"card_dependencies"`
	Running                    *OverviewRunning                  `json:"running"`
	RequestRunning             *OverviewRunning                  `json:"request_running,omitempty"`
	Queued                     *KanbanQueued                     `json:"queued"`
	Blocked                    *KanbanBlocker                    `json:"blocked"`
	RequestBlocked             bool                              `json:"request_blocked"`
	RequestBlocker             *KanbanBlocker                    `json:"request_blocker,omitempty"`
	ActiveReview               *OverviewReview                   `json:"active_review"`
	LatestReview               *OverviewReview                   `json:"latest_review"`
	ReviewBudget               *domain.KanbanReviewBudgetSummary `json:"review_budget,omitempty"`
	ActiveTechOp               *domain.KanbanTechOpSummary       `json:"active_tech_op,omitempty"`
	CardResultState            *domain.CardResultState           `json:"card_result_state,omitempty"`
	RequestTaskProgress        *domain.RequestTaskProgress       `json:"request_task_progress,omitempty"`
	OpenQuestions              int                               `json:"open_questions"`
	PlanApproval               *domain.RequestPlanApproval       `json:"plan_approval,omitempty"`
	CreatedAt                  string                            `json:"created_at"`
}

// DisplayShortID returns the card's unique monotonic short_id when present,
// falling back to the parent request's short_id for cardless and direct-mode tasks.
func (it KanbanTaskItem) DisplayShortID() int64 {
	if it.CardShortID > 0 {
		return it.CardShortID
	}
	return it.RequestShortID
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

type kanbanReqEnrich struct {
	cards            map[string]map[string]ovCardInfo
	assigns          map[string][]ovAssignment
	turns            map[string][]ovTurn
	activeRev        map[string]*OverviewReview
	latestRev        map[string]*OverviewReview
	reviewBudget     map[string]*domain.KanbanReviewBudgetSummary
	activeChecks     map[string]bool
	accBlock         map[string]*ovAcceptanceBlock
	openQuestion     map[string]int
	techOps          map[string]kanbanTechOpEntry
	delivered        map[string]bool
	externalComp     map[string]string
	frozenMT         map[string]bool
	cardResultStates map[string]domain.CardResultState
	cardActiveRev    map[string]*OverviewReview
	cardLatestRev    map[string]*OverviewReview
	cardReviewBudget map[string]*domain.KanbanReviewBudgetSummary
	cardActiveChecks map[string]bool
	taskProgress     map[string]*domain.RequestTaskProgress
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

func normalizeKanbanTasksQuery(q KanbanTasksQuery) (limit int, cur kanbanTaskCursor, closed string, err error) {
	limit = q.Limit
	if limit == 0 {
		limit = DefaultKanbanTasksLimit
	}
	if limit < 1 || limit > MaxKanbanTasksLimit {
		return 0, kanbanTaskCursor{}, "", domain.Invalid("limit must be between 1 and 200")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return 0, kanbanTaskCursor{}, "", domain.Invalid("canonical project UUID required")
	}
	closed, err = normalizeClosedFilter(q.Closed)
	if err != nil {
		return 0, kanbanTaskCursor{}, "", err
	}
	cur, err = parseKanbanTaskCursor(q.After)
	return limit, cur, closed, err
}

func appendKanbanTasksWithinBudget(
	report *KanbanTasksReport,
	picked []kanbanPickedTask,
	hasMore bool,
	reqsByID map[string]domain.Request,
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
	var lastPicked kanbanPickedTask
	for _, p := range picked {
		req, ok := reqsByID[p.reqID]
		if !ok {
			continue
		}
		item := buildKanbanTaskItem(p, req, projNames[req.ProjectID], enrich, asOf)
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

// KanbanTasks returns a bounded, stably ordered page of Kanban task rows
// (one row per card, or one row for a cardless request) across active projects
// without N+1 SQL queries.
func (s *Store) KanbanTasks(ctx context.Context, q KanbanTasksQuery) (KanbanTasksReport, error) {
	limit, cur, closed, err := normalizeKanbanTasksQuery(q)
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
	picked, hasMore, err := loadKanbanTaskPageRows(ctx, tx, q.ProjectID, cur, closed, asOf, limit)
	if err != nil || len(picked) == 0 {
		return report, err
	}
	reqIDs := uniquePickedRequestIDs(picked)
	reqsByID, err := loadKanbanRequestsByIDs(ctx, tx, reqIDs)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	enrich, err := loadKanbanReqEnrich(ctx, tx, reqIDs, reqsByID, q.ProjectReviewMaxRounds)
	if err != nil {
		return KanbanTasksReport{}, err
	}
	if err := appendKanbanTasksWithinBudget(&report, picked, hasMore, reqsByID, projNames, enrich, asOf, q.maxBytes); err != nil {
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

func loadKanbanTaskPageRows(
	ctx context.Context,
	tx *sql.Tx,
	projectID string,
	cur kanbanTaskCursor,
	closed string,
	asOf time.Time,
	limit int,
) ([]kanbanPickedTask, bool, error) {
	var picked []kanbanPickedTask
	if !cur.active || cur.tier == 1 {
		rows, err := queryKanbanTaskTier(ctx, tx, 1, projectID, cur, ClosedFilterAll, asOf, limit+1)
		if err != nil {
			return nil, false, err
		}
		picked = append(picked, rows...)
	}
	if len(picked) <= limit && (!cur.active || cur.tier <= 2) {
		need := (limit + 1) - len(picked)
		rows, err := queryKanbanTaskTier(ctx, tx, 2, projectID, cur, closed, asOf, need)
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
	projectID string,
	cur kanbanTaskCursor,
	closed string,
	asOf time.Time,
	limit int,
) ([]kanbanPickedTask, error) {
	if limit <= 0 {
		return nil, nil
	}
	var conds []string
	var args []any
	conds = append(conds, "p.archived=0")
	if tier == 1 {
		conds = append(conds, "coalesce(json_extract(r.record,'$.state'),'') NOT IN ('done','closed_external','rejected')")
	} else {
		conds = append(conds, "coalesce(json_extract(r.record,'$.state'),'') IN ('done','closed_external','rejected')")
		if closed == ClosedFilterRecent {
			pred, predArgs, err := recentClosedRequestPredicateTx(ctx, tx, asOf)
			if err != nil {
				return nil, err
			}
			if pred != "" {
				conds = append(conds, pred)
				args = append(args, predArgs...)
			}
		}
	}
	if projectID != "" {
		conds = append(conds, "r.project_id=?")
		args = append(args, projectID)
	}
	if cur.active && cur.tier == tier {
		conds = append(conds, "(r.rowid<? OR (r.rowid=? AND coalesce(c.rowid,0)>?))")
		args = append(args, cur.reqRowID, cur.reqRowID, cur.cardRowID)
	}
	args = append(args, limit)
	// #nosec G202 -- conds are fixed literal SQL fragments using placeholders.
	query := `SELECT r.rowid, coalesce(c.rowid,0), r.id, coalesce(c.id,'')
		FROM work_requests r
		JOIN projects p ON p.id=r.project_id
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
	hasNumbers, err := hasTable(ctx, tx, "request_numbers")
	if err != nil {
		return nil, err
	}
	numExpr, numJoin := "0", ""
	if hasNumbers {
		numExpr = "coalesce(rn.short_id, 0)"
		numJoin = " LEFT JOIN request_numbers rn ON rn.request_id=r.id"
	}
	err = forEachIDChunk(ids, func(chunk []string) error {
		inSQL, args := sqlInClause(chunk)
		// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
		query := `SELECT r.record, 0, 'coordinator', ` + numExpr + ` FROM work_requests r JOIN projects p ON p.id=r.project_id` + numJoin + ` WHERE r.id IN ` + inSQL
		if hasReqCol && hasProjMode {
			// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
			query = `SELECT r.record, r.review_required, p.review_mode, ` + numExpr + ` FROM work_requests r JOIN projects p ON p.id=r.project_id` + numJoin + ` WHERE r.id IN ` + inSQL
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
			var shortID int64
			if err := rows.Scan(&raw, &reqRequired, &projMode, &shortID); err != nil {
				return err
			}
			var req domain.Request
			if err := json.Unmarshal(raw, &req); err != nil {
				return err
			}
			req.ShortID = shortID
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

func loadKanbanReqEnrich(ctx context.Context, tx *sql.Tx, reqIDs []string, reqsByID map[string]domain.Request, projectMaxRounds map[string]int) (kanbanReqEnrich, error) {
	e := kanbanReqEnrich{
		cards:            make(map[string]map[string]ovCardInfo),
		assigns:          make(map[string][]ovAssignment),
		turns:            make(map[string][]ovTurn),
		activeRev:        make(map[string]*OverviewReview),
		latestRev:        make(map[string]*OverviewReview),
		reviewBudget:     make(map[string]*domain.KanbanReviewBudgetSummary),
		activeChecks:     make(map[string]bool),
		accBlock:         make(map[string]*ovAcceptanceBlock),
		openQuestion:     make(map[string]int),
		techOps:          make(map[string]kanbanTechOpEntry),
		delivered:        make(map[string]bool),
		externalComp:     make(map[string]string),
		frozenMT:         make(map[string]bool),
		cardResultStates: make(map[string]domain.CardResultState),
		cardActiveRev:    make(map[string]*OverviewReview),
		cardLatestRev:    make(map[string]*OverviewReview),
		cardReviewBudget: make(map[string]*domain.KanbanReviewBudgetSummary),
		cardActiveChecks: make(map[string]bool),
		taskProgress:     make(map[string]*domain.RequestTaskProgress),
	}
	if len(reqIDs) == 0 {
		return e, nil
	}
	err := forEachIDChunk(reqIDs, func(chunk []string) error {
		cards, _, _, err := loadOverviewCards(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, m := range cards {
			e.cards[rid] = m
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
		actChk, accBlk, err := loadOverviewAcceptanceState(ctx, tx, chunk)
		if err != nil {
			return err
		}
		for rid, ok := range actChk {
			e.activeChecks[rid] = ok
		}
		for rid, blk := range accBlk {
			e.accBlock[rid] = blk
		}
		if err := loadKanbanOpenQuestionCountsChunk(ctx, tx, chunk, e.openQuestion); err != nil {
			return err
		}
		if err := loadKanbanReviewBudgetChunkTx(ctx, tx, chunk, reqsByID, projectMaxRounds, e.reviewBudget); err != nil {
			return err
		}
		if err := loadKanbanTaskResultEnrichChunkTx(ctx, tx, chunk, reqsByID, projectMaxRounds, &e); err != nil {
			return err
		}
		return enrichKanbanDeliveryAndTechOpsChunkTx(ctx, tx, chunk, &e)
	})
	return e, err
}

func enrichKanbanDeliveryAndTechOpsChunkTx(ctx context.Context, tx *sql.Tx, chunk []string, e *kanbanReqEnrich) error {
	delivMap, err := loadKanbanDeliveredRequestMapTx(ctx, tx, chunk)
	if err != nil {
		return err
	}
	for rid, ok := range delivMap {
		if ok {
			e.delivered[rid] = true
		}
	}
	if err := loadKanbanExternalCompletionsChunkTx(ctx, tx, chunk, e.externalComp); err != nil {
		return err
	}
	ops, err := loadKanbanActiveTechOpsTx(ctx, tx, chunk)
	if err != nil {
		return err
	}
	for cid, op := range ops {
		e.techOps[cid] = op
	}
	frozen, err := loadFrozenMergeTrainRequestIDsTx(ctx, tx, chunk)
	if err != nil {
		return err
	}
	for rid, ok := range frozen {
		if ok {
			e.frozenMT[rid] = true
		}
	}
	return nil
}

func loadKanbanExternalCompletionsChunkTx(ctx context.Context, tx *sql.Tx, chunk []string, dst map[string]string) error {
	if len(chunk) == 0 {
		return nil
	}
	hasTbl, err := hasTable(ctx, tx, "request_external_completions")
	if err != nil || !hasTbl {
		return err
	}
	inSQL, args := sqlInClause(chunk)
	// #nosec G202 -- inSQL consists strictly of parameter placeholders "?,?".
	rows, err := tx.QueryContext(ctx,
		`SELECT request_id, claimed_revision FROM request_external_completions WHERE request_id IN `+inSQL,
		args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid, rev string
		if err := rows.Scan(&rid, &rev); err != nil {
			return err
		}
		dst[rid] = rev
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
	var matched ovTurn
	if turn, ok := openByClaim[a.claim]; ok && turn.claimID == a.claim && turn.participant == a.participant && turn.status == "open" {
		matched = turn
	}
	return buildOverviewRunning(a, matched, cards, asOf)
}

func buildKanbanQueuedForParticipant(a ovAssignment, cards map[string]ovCardInfo, asOf time.Time) *KanbanQueued {
	role, cardID, cardShortID, cardTitle, cardStage := overviewRoleCard(a.participant, cards)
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
		CardShortID:     cardShortID,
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
		CardShortID:     b.CardShortID,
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
	if reqState == domain.RequestPlanRejected {
		detail := cardState
		if detail == "" {
			detail = domain.RequestPlanRejected
		}
		return domain.RequestPlanRejected, detail, false, false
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

func mapKanbanRequestStage(reqState string, activeReview *OverviewReview) (boardStage, stageDetail string, closedExternal, unknownStage bool) {
	switch reqState {
	case domain.RequestClosedExternal:
		return domain.RequestClosedExternal, domain.RequestClosedExternal, true, false
	case domain.RequestPlanRejected:
		return domain.RequestPlanRejected, domain.RequestPlanRejected, false, false
	case "done":
		return "done", "done", false, false
	case "todo":
		return "waiting", "todo", false, false
	case "in_progress":
		if activeReview != nil {
			return "review", "request_review", false, false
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

func resolveKanbanItemReviewEnrichment(p kanbanPickedTask, req domain.Request, enrich kanbanReqEnrich, terminal bool) (
	activeRev, latestRev *OverviewReview,
	reviewBudget *domain.KanbanReviewBudgetSummary,
	activeChecks bool,
	accBlock *ovAcceptanceBlock,
	openQ int,
) {
	activeRev = enrich.activeRev[req.ID]
	latestRev = enrich.latestRev[req.ID]
	reviewBudget = enrich.reviewBudget[req.ID]
	activeChecks = enrich.activeChecks[req.ID]
	accBlock = enrich.accBlock[req.ID]
	openQ = enrich.openQuestion[req.ID]
	if req.UsesTaskResult() && p.cardID != "" {
		activeRev = enrich.cardActiveRev[p.cardID]
		latestRev = enrich.cardLatestRev[p.cardID]
		reviewBudget = enrich.cardReviewBudget[p.cardID]
		activeChecks = enrich.cardActiveChecks[p.cardID]
	}
	if terminal {
		return nil, latestRev, reviewBudget, false, nil, 0
	}
	return activeRev, latestRev, reviewBudget, activeChecks, accBlock, openQ
}

func attachKanbanTaskCardMetadata(item *KanbanTaskItem, p kanbanPickedTask, req domain.Request, enrich kanbanReqEnrich, cards map[string]ovCardInfo, terminal bool) {
	if req.UsesTaskResult() && p.cardID != "" {
		if st, ok := enrich.cardResultStates[p.cardID]; ok {
			stCopy := st
			item.CardResultState = &stCopy
		}
	}
	if !terminal && p.cardID != "" {
		if entry, ok := enrich.techOps[p.cardID]; ok {
			info, hasCard := cards[p.cardID]
			isActive := entry.Summary.Status == domain.TechOpStatusQueued || entry.Summary.Status == domain.TechOpStatusRunning
			matchesCard := hasCard && entry.CardVersion == info.version && entry.Revision == info.revision
			if isActive || matchesCard {
				opCopy := entry.Summary
				item.ActiveTechOp = &opCopy
			}
		}
	}
	if req.PlanApproval != nil && req.PlanApproval.Required {
		pa := *req.PlanApproval
		item.PlanApproval = &pa
	}
}

func buildKanbanTaskItem(
	p kanbanPickedTask,
	req domain.Request,
	projectName string,
	enrich kanbanReqEnrich,
	asOf time.Time,
) KanbanTaskItem {
	cards := enrich.cards[req.ID]
	assigns := enrich.assigns[req.ID]
	turns := enrich.turns[req.ID]
	terminal := domain.IsRequestClosed(req.State)
	activeRev, latestRev, reviewBudget, activeChecks, accBlock, openQ := resolveKanbanItemReviewEnrichment(p, req, enrich, terminal)

	item := KanbanTaskItem{
		ProjectID:              req.ProjectID,
		ProjectName:            projectName,
		RequestID:              req.ID,
		RequestShortID:         req.ShortID,
		RequestGoal:            truncateOverviewPreview(req.Goal, overviewGoalPreviewRunes),
		RequestState:           req.State,
		ProtocolVersion:        req.ProtocolVersion,
		ExecutionMode:          req.ExecutionMode,
		UnknownProtocol:        !req.HasSupportedProtocol(),
		CardDependencies:       []KanbanCardDependency{},
		ActiveReview:           activeRev,
		LatestReview:           latestRev,
		ActiveAcceptanceChecks: activeChecks,
		ReviewBudget:           reviewBudget,
		RequestTaskProgress:    enrich.taskProgress[req.ID],
		OpenQuestions:          openQ,
		CreatedAt:              req.CreatedAt,
	}
	attachKanbanTaskCardMetadata(&item, p, req, enrich, cards, terminal)

	openByClaim := indexOpenTurnsByClaim(turns)
	var coordAssign *ovAssignment
	var targetAssign *ovAssignment
	targetParticipant := domain.Coordinator
	if p.cardID != "" {
		targetParticipant = p.cardID
	}
	for i := range assigns {
		a := assigns[i]
		if !terminal && a.phase == "blocked" && (!req.UsesTaskResult() || a.participant == domain.Coordinator) {
			item.RequestBlocked = true
			if isKanbanRequestGateParticipant(a.participant, req) {
				item.RequestBlocker = buildKanbanBlockerFromOverview(buildOverviewBlocker(req, a, turns, cards, latestRev, accBlock, asOf))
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
		populateKanbanCardTask(&item, p.cardID, req, cards, turns, latestRev, activeChecks, accBlock, openByClaim, targetAssign, coordAssign, enrich.frozenMT[req.ID], asOf)
	} else {
		populateKanbanCardlessTask(&item, req, cards, turns, latestRev, activeChecks, accBlock, openByClaim, targetAssign, enrich.frozenMT[req.ID], asOf)
	}
	item.DeliveryStage = resolveKanbanDoneDeliveryStage(req, latestRev, enrich.delivered[req.ID])
	if extRev, hasExt := enrich.externalComp[req.ID]; hasExt && extRev != "" {
		item.ExternalCompletionRecorded = true
		item.ExternalCompletionRevision = extRev
	}
	return item
}

func isKanbanRequestGateParticipant(participant string, req domain.Request) bool {
	return participant == domain.Coordinator || req.EffectiveExecutionMode() == domain.ExecutionModeDirect
}

func resolveKanbanDoneDeliveryStage(req domain.Request, latestRev *OverviewReview, confirmedDelivered bool) string {
	if req.State != "done" || req.Result == nil {
		return ""
	}
	if req.Result.Revision == "" && !req.UsesTaskResult() {
		return ""
	}
	return classifyKanbanDoneDeliveryStage(req, latestRev, confirmedDelivered)
}

func classifyKanbanDoneDeliveryStage(req domain.Request, latestRev *OverviewReview, confirmedDelivered bool) string {
	if confirmedDelivered {
		return domain.KanbanDeliveryStageDelivered
	}
	if isKanbanRequestIndependentlyVerified(req, latestRev) {
		return domain.KanbanDeliveryStageVerified
	}
	return domain.KanbanDeliveryStageLocal
}

// isKanbanRequestIndependentlyVerified returns true only when an independent
// revmux review passed for the exact result revision (with 0 gating issues) AND
// configured acceptance checks were executed and passed without waivers (#632, docs+tests-5).
func isKanbanRequestIndependentlyVerified(req domain.Request, latestRev *OverviewReview) bool {
	if req.Result == nil || req.Result.Revision == "" {
		return false
	}
	if !req.ReviewRequired || len(req.Result.AcceptanceChecks) == 0 {
		return false
	}
	if latestRev == nil || latestRev.State != domain.RequestReviewPassed || latestRev.GatingCount != 0 || latestRev.Revision != req.Result.Revision {
		return false
	}
	for _, chk := range req.Result.AcceptanceChecks {
		if chk.Status != string(domain.AcceptanceCheckPassed) {
			return false
		}
	}
	return true
}

// loadKanbanDeliveredRequestMapTx checks confirmed delivery for completed
// requests matching the request's exact result revision via flow_units
// owner_confirm_done (never local_close, plain done, or another revision).
func loadKanbanDeliveredRequestMapTx(ctx context.Context, tx *sql.Tx, reqIDs []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(reqIDs) == 0 {
		return out, nil
	}
	rawInSQL, rawArgs := sqlInClause(reqIDs)
	// Restrict to done requests with a recorded result revision (or task_result_v1
	// done requests whose confirmed delivery matches an accepted card/target revision)
	// so pages of open requests skip flow_units completely.
	// #nosec G202 -- rawInSQL consists strictly of parameter placeholders.
	doneRows, err := tx.QueryContext(ctx,
		`SELECT id FROM work_requests
		 WHERE id IN `+rawInSQL+`
		   AND coalesce(json_extract(record,'$.state'),'') = 'done'
		   AND (
		     coalesce(json_extract(record,'$.result.revision'),'') != ''
		     OR (coalesce(json_extract(record,'$.protocol_version'),'') = 'task_result_v1' AND json_extract(record,'$.result') IS NOT NULL)
		   )`, rawArgs...)
	if err != nil {
		return nil, err
	}
	var doneIDs []string
	for doneRows.Next() {
		var id string
		if err := doneRows.Scan(&id); err != nil {
			_ = doneRows.Close()
			return nil, err
		}
		doneIDs = append(doneIDs, id)
	}
	if err := doneRows.Err(); err != nil {
		_ = doneRows.Close()
		return nil, err
	}
	_ = doneRows.Close()
	if len(doneIDs) == 0 {
		return out, nil
	}
	inSQL, args := sqlInClause(doneIDs)
	if hasFlow, err := hasTable(ctx, tx, "flow_units"); err != nil {
		return nil, err
	} else if hasFlow {
		// #nosec G202 -- inSQL consists strictly of parameter placeholders.
		rows, err := tx.QueryContext(ctx, `SELECT r.id, r.record, fu.delivered_revision, coalesce(fu.delivered_target_revision,'')
			FROM work_requests r
			JOIN flow_units fu ON fu.current_request_id = r.id
			WHERE r.id IN `+inSQL+`
			  AND fu.outcome = 'delivered'
			  AND fu.delivery_source = 'owner_confirm_done'
			  AND fu.delivered_revision != ''`, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, delivRev, delivTargetRev string
			var rawRec []byte
			if err := rows.Scan(&id, &rawRec, &delivRev, &delivTargetRev); err != nil {
				return nil, err
			}
			var req domain.Request
			if err := json.Unmarshal(rawRec, &req); err != nil || req.Result == nil {
				continue
			}
			if req.Result.Revision != "" {
				if req.Result.Revision == delivRev {
					out[id] = true
				}
				continue
			}
			if req.UsesTaskResult() && matchesTaskResultFlowRevision(req.Result.Cards, validatedConfirmFlow{
				revision:       delivRev,
				targetRevision: delivTargetRev,
			}) {
				out[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func buildKanbanCardDependencies(req domain.Request, dependsOn []string, cards map[string]ovCardInfo) ([]KanbanCardDependency, bool) {
	deps := make([]KanbanCardDependency, 0, len(dependsOn))
	hasUnsatisfied := false
	var domainCards map[string]domain.RequestCard
	var memo, visiting map[string]bool
	if req.UsesReviewFlow() && req.State != "done" && len(dependsOn) > 0 {
		domainCards = ovCardsToDomainMap(cards)
		memo = make(map[string]bool, len(domainCards))
		visiting = make(map[string]bool, len(domainCards))
	}
	for _, depID := range dependsOn {
		dep := KanbanCardDependency{CardID: depID, CardStage: "unknown"}
		if dc, ok := cards[depID]; ok {
			dep.CardShortID = dc.shortID
			dep.CardTitle = truncateOverviewPreview(dc.title, overviewQuestionPreviewRunes)
			if dc.state != "" {
				dep.CardStage = dc.state
			}
			dep.CardReviewStatus = dc.reviewStatus
			switch {
			case !req.HasSupportedProtocol():
				dep.Satisfied = false
			case req.UsesReviewFlow() && req.State == "done":
				dep.Satisfied = dc.state == "done"
			case req.UsesReviewFlow():
				dep.Satisfied = cardAcceptanceValidForProtocol(req.ProtocolVersion, depID, domainCards, memo, visiting)
			default:
				dep.Satisfied = dc.state == "done"
			}
		}
		if !dep.Satisfied {
			hasUnsatisfied = true
		}
		deps = append(deps, dep)
	}
	return deps, hasUnsatisfied
}

func resolveDirectKanbanResponsible(req domain.Request, c *ovCardInfo) (role, actor string) {
	if c == nil {
		return "developer", ""
	}
	if c.state == "done" || !domain.CardStage(c.state) {
		return "", ""
	}
	devActor := c.developer
	if devActor == "" {
		devActor = c.id
	}
	if c.state == "planned" || c.state == "development" {
		return "developer", devActor
	}
	if req.UsesReviewFlow() && domain.CardReviewStage(c.state) && c.reviewStatus == domain.CardReviewStatusReworkRequested {
		return "developer", devActor
	}
	return "orchestrator", "arteld"
}

func resolveKanbanResponsible(req domain.Request, c *ovCardInfo) (role, actor string) {
	if !req.HasSupportedProtocol() || domain.IsRequestClosed(req.State) {
		return "", ""
	}
	if req.IsDirectMode() {
		return resolveDirectKanbanResponsible(req, c)
	}
	coord := req.Coordinator
	if coord == "" {
		coord = domain.Coordinator
	}
	if c == nil {
		return domain.Coordinator, coord
	}
	if c.state == "done" || !domain.CardStage(c.state) {
		return "", ""
	}
	if c.consultation == domain.CardConsultationPending {
		return domain.Coordinator, coord
	}
	devActor := c.developer
	if devActor == "" {
		devActor = c.id
	}
	if c.state == "planned" || c.state == "development" {
		return "developer", devActor
	}
	if req.UsesReviewFlow() && domain.CardReviewStage(c.state) && c.reviewStatus == domain.CardReviewStatusReworkRequested {
		return "developer", devActor
	}
	return domain.Coordinator, coord
}

func applyKanbanTargetAssignment(
	item *KanbanTaskItem,
	req domain.Request,
	cards map[string]ovCardInfo,
	turns []ovTurn,
	latestRev *OverviewReview,
	activeChecks bool,
	accBlock *ovAcceptanceBlock,
	openByClaim map[string]ovTurn,
	targetAssign *ovAssignment,
	frozenMT bool,
	asOf time.Time,
) {
	if targetAssign == nil {
		return
	}
	terminal := domain.IsRequestClosed(req.State)
	switch targetAssign.phase {
	case "setup", "running":
		if !terminal || (req.State == "done" && targetAssign.participant == domain.Coordinator) {
			item.Running = buildKanbanRunning(*targetAssign, openByClaim, cards, asOf)
		}
	case "blocked":
		if !terminal {
			item.Blocked = buildKanbanBlockerFromOverview(buildOverviewBlocker(req, *targetAssign, turns, cards, latestRev, accBlock, asOf))
		}
	case "idle":
		hardPaused := item.ReviewBudget != nil && item.ReviewBudget.PauseMode == domain.ReviewPauseModePaused
		if !terminal && !hardPaused && !frozenMT && !item.RequestBlocked && item.ActiveReview == nil && !activeChecks &&
			isOverviewQueued(*targetAssign, req, cards, item.OpenQuestions) {
			item.Queued = buildKanbanQueuedForParticipant(*targetAssign, cards, asOf)
		}
	}
}

func applyKanbanTechOpAndDirectStage(item *KanbanTaskItem, req domain.Request, activeChecks bool) {
	if domain.IsRequestClosed(req.State) || item.UnknownStage || item.BoardStage == "done" {
		return
	}
	if item.ActiveTechOp != nil && (item.ActiveTechOp.Status == domain.TechOpStatusQueued || item.ActiveTechOp.Status == domain.TechOpStatusRunning) {
		switch item.ActiveTechOp.Kind {
		case domain.TechOpKindCandidateCheck:
			item.BoardStage = "testing"
			item.StageDetail = "candidate_check"
		case domain.TechOpKindCandidateReview:
			item.BoardStage = "review"
			item.StageDetail = "candidate_review"
		}
		return
	}
	if req.UsesTaskResult() {
		if item.ActiveReview != nil {
			item.BoardStage = "review"
			item.StageDetail = "card_review"
		} else if activeChecks {
			item.BoardStage = "testing"
			item.StageDetail = "card_check"
		}
		return
	}
	if !req.IsDirectMode() {
		return
	}
	if item.ActiveReview != nil {
		item.BoardStage = "review"
		item.StageDetail = "final_review"
	} else if activeChecks {
		item.BoardStage = "testing"
		item.StageDetail = "final_check"
	}
}

func populateKanbanCardTask(
	item *KanbanTaskItem,
	cardID string,
	req domain.Request,
	cards map[string]ovCardInfo,
	turns []ovTurn,
	latestRev *OverviewReview,
	activeChecks bool,
	accBlock *ovAcceptanceBlock,
	openByClaim map[string]ovTurn,
	targetAssign, coordAssign *ovAssignment,
	frozenMT bool,
	asOf time.Time,
) {
	c := cards[cardID]
	if c.id == "" {
		c.id = cardID
	}
	cid := cardID
	ctitle := truncateOverviewPreview(c.title, overviewQuestionPreviewRunes)
	cstage := c.state
	item.ID = "card:" + cardID
	item.Kind = "card"
	item.CardID = &cid
	item.CardShortID = c.shortID
	item.CardTitle = &ctitle
	item.CardStage = &cstage
	item.CardVersion = c.version
	item.CardReviewStatus = c.reviewStatus
	item.CardReviewRound = c.reviewRound
	item.CardRevision = c.revision
	item.ResponsibleRole, item.ResponsibleActor = resolveKanbanResponsible(req, &c)
	item.InConsultation = c.consultation == domain.CardConsultationPending
	item.Title = ctitle
	if req.IsDirectMode() && item.RequestGoal != "" {
		item.Title = item.RequestGoal
	}
	if item.Title == "" {
		item.Title = item.RequestGoal
	}
	item.BoardStage, item.StageDetail, item.ClosedExternal, item.UnknownStage = mapKanbanCardStage(req.State, c.state)
	applyKanbanTechOpAndDirectStage(item, req, activeChecks)

	var hasUnsatisfiedCardDep bool
	item.CardDependencies, hasUnsatisfiedCardDep = buildKanbanCardDependencies(req, c.dependsOn, cards)
	if coordAssign != nil && (coordAssign.phase == "setup" || coordAssign.phase == "running") &&
		(!domain.IsRequestClosed(req.State) || req.State == "done") {
		item.RequestRunning = buildKanbanRunning(*coordAssign, openByClaim, cards, asOf)
	}
	applyKanbanTargetAssignment(item, req, cards, turns, latestRev, activeChecks, accBlock, openByClaim, targetAssign, frozenMT, asOf)
	if !domain.IsRequestClosed(req.State) && c.state != "done" && item.Running == nil && item.Blocked == nil {
		item.WaitReason = resolveKanbanCardWaitReason(req, c, item.InConsultation, hasUnsatisfiedCardDep, item.Queued)
		if item.WaitReason == "" && req.UsesTaskResult() && item.CardResultState != nil &&
			item.CardResultState.AcceptanceState == domain.CardAcceptanceStateAccepted &&
			item.CardResultState.DeliveryTarget == domain.DeliveryTargetMR &&
			item.CardResultState.PublicationState != domain.CardPublicationStatePublished {
			item.WaitReason = item.CardResultState.PublicationState
		}
	}
}

func resolveKanbanCardWaitReason(req domain.Request, c ovCardInfo, inConsult, hasUnsatisfiedCardDep bool, queued *KanbanQueued) string {
	if !req.HasSupportedProtocol() {
		return "unsupported_protocol"
	}
	if c.state == "planned" || c.state == "development" {
		if inConsult {
			return "consultation"
		}
		if hasUnsatisfiedCardDep {
			return "card_dependency"
		}
	}
	if req.UsesReviewFlow() && domain.CardReviewStage(c.state) {
		if hasUnsatisfiedCardDep && (c.reviewStatus == domain.CardReviewStatusReworkRequested || c.reviewStatus == domain.CardReviewStatusReverifyRequired) {
			return "card_dependency"
		}
		if c.reviewStatus == domain.CardReviewStatusReverifyRequired {
			return "reverify_required"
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
	activeChecks bool,
	accBlock *ovAcceptanceBlock,
	openByClaim map[string]ovTurn,
	coordAssign *ovAssignment,
	frozenMT bool,
	asOf time.Time,
) {
	item.ID = "req:" + req.ID
	item.Kind = "request"
	item.Title = item.RequestGoal
	item.ResponsibleRole, item.ResponsibleActor = resolveKanbanResponsible(req, nil)
	item.BoardStage, item.StageDetail, item.ClosedExternal, item.UnknownStage = mapKanbanRequestStage(req.State, item.ActiveReview)

	applyKanbanTargetAssignment(item, req, cards, turns, latestRev, activeChecks, accBlock, openByClaim, coordAssign, frozenMT, asOf)
	if !domain.IsRequestClosed(req.State) && item.Running == nil && item.Blocked == nil && item.ActiveReview == nil {
		switch {
		case !req.HasSupportedProtocol():
			item.WaitReason = "unsupported_protocol"
		case item.OpenQuestions > 0:
			item.WaitReason = "owner_question"
		case item.Queued != nil:
			item.WaitReason = item.Queued.QueueReason
		}
	}
}
