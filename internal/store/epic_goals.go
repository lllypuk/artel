package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	epicGoalReceiptMethod = "EPIC_GOAL"
	epicGoalActionCreate  = "create"
	epicGoalActionRevise  = "revise"
	epicGoalActionLink    = "link"
	epicGoalActionDecide  = "decide"
)

// EpicGoalRequestBinding links one work request to an epic goal, optionally
// associating it with a delivery scope item key from the current version.
type EpicGoalRequestBinding struct {
	RequestID       string `json:"request_id"`
	DeliveryItemKey string `json:"delivery_item_key,omitempty"`
}

// CreateEpicGoalInput creates an epic goal, its immutable version 1, and any
// initial request links inside one immediate SQLite transaction.
type CreateEpicGoalInput struct {
	ProjectID     string                        `json:"project_id"`
	EpicKey       string                        `json:"epic_key,omitempty"`
	Goal          string                        `json:"goal"`
	Criteria      []domain.EpicGoalCriterion    `json:"criteria"`
	Boundaries    []string                      `json:"boundaries"`
	DeliveryScope []domain.EpicGoalDeliveryItem `json:"delivery_scope"`
	Requests      []EpicGoalRequestBinding      `json:"requests,omitempty"`
}

// ReviseEpicGoalVersionInput appends a new immutable condition version to an
// existing epic goal using optimistic concurrency on ExpectedVersion.
type ReviseEpicGoalVersionInput struct {
	ProjectID       string                        `json:"project_id"`
	ExpectedVersion int64                         `json:"expected_version"`
	Goal            string                        `json:"goal"`
	Criteria        []domain.EpicGoalCriterion    `json:"criteria"`
	Boundaries      []string                      `json:"boundaries"`
	DeliveryScope   []domain.EpicGoalDeliveryItem `json:"delivery_scope"`
}

// LinkRequestToEpicGoalInput explicitly binds an existing work request to an
// epic goal in the same project before the expected version has been decided.
type LinkRequestToEpicGoalInput struct {
	ProjectID       string `json:"project_id"`
	GoalID          string `json:"goal_id"`
	ExpectedVersion int64  `json:"expected_version"`
	RequestID       string `json:"request_id"`
	DeliveryItemKey string `json:"delivery_item_key,omitempty"`
}

// DecideEpicGoalInput records the owner's decision for one exact epic goal version.
type DecideEpicGoalInput struct {
	ProjectID       string                      `json:"project_id"`
	ExpectedVersion int64                       `json:"expected_version"`
	Decision        domain.EpicGoalDecisionKind `json:"decision"`
	Comment         string                      `json:"comment,omitempty"`
}

// EpicGoalBindingSnapshot pins a request's epic goal binding and approved
// version observed during PrepareRequestMutationWithPolicy so
// MutateRequestVerified can reject TOCTOU drift between prepare and commit.
type EpicGoalBindingSnapshot struct {
	Linked          bool
	GoalID          string
	ApprovedVersion int64
}

// readyEpicVersion is the shared eligibility predicate for linked work in
// queue scans, prompt start, direct mutations and acceptance. Ordinary v3
// requests bypass it. Legacy links require the latest owner approval.
// Managed links pin the effective version of the item. Revision invalidation
// includes the transitive closure, so only immediate results are needed here.
const readyEpicVersion = `(
 SELECT d.goal_version FROM epic_goal_requests l
 JOIN epic_goals g ON g.id=l.goal_id AND g.project_id=r.project_id AND l.project_id=r.project_id
 JOIN epic_goal_decisions d ON d.goal_id=g.id AND d.actor='owner' AND d.decision='approved'
 AND d.goal_version=CASE WHEN json_extract(g.record,'$.brief') IS NULL
 THEN (SELECT max(version) FROM epic_goal_versions WHERE goal_id=g.id)
 ELSE json_extract(r.record,'$.epic_work.version') END
 JOIN epic_goal_versions v ON v.goal_id=g.id AND v.version=d.goal_version
 JOIN json_each(v.record,'$.delivery_scope') item ON json_extract(item.value,'$.key')=l.delivery_item_key
 WHERE l.request_id=r.id AND l.delivery_item_key!=''
 AND NOT EXISTS (
   SELECT 1 FROM json_each(item.value,'$.depends_on') dep WHERE NOT EXISTS (
     SELECT 1 FROM epic_goal_requests parent JOIN work_requests p ON p.id=parent.request_id
     WHERE parent.goal_id=g.id AND parent.delivery_item_key=dep.value AND p.project_id=g.project_id
       AND json_extract(p.record,'$.state')='done'
       AND json_extract(p.record,'$.epic_work.version')>0
       AND json_extract(p.record,'$.result.epic_goal_version')=json_extract(p.record,'$.epic_work.version')
   )
 )
 AND (json_extract(g.record,'$.brief') IS NULL OR json_extract(r.record,'$.state') IN ('todo','in_progress')
      OR json_extract(r.record,'$.result.epic_goal_version')=d.goal_version)
)`

const requestEpicGoalApproved = `(
 NOT EXISTS (SELECT 1 FROM epic_goal_requests WHERE request_id=r.id)
 OR ` + readyEpicVersion + ` IS NOT NULL
)`

// eligibleACP already requires requestEpicGoalApproved.
const assignmentEpicGoalMatches = `(
 (a.approved_goal_id IS NULL AND a.approved_goal_version IS NULL
 AND NOT EXISTS(SELECT 1 FROM epic_goal_requests WHERE request_id=r.id))
 OR (a.approved_goal_id=(SELECT goal_id FROM epic_goal_requests WHERE request_id=r.id)
 AND a.approved_goal_version=` + readyEpicVersion + `)
)`

func migrateEpicGoals(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 28 {
		cols := []struct {
			table, column, ddl string
		}{
			{"acp_assignments", "approved_goal_id", "ALTER TABLE acp_assignments ADD COLUMN approved_goal_id TEXT"},
			{"acp_assignments", "approved_goal_version", "ALTER TABLE acp_assignments ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
			{"acp_turns", "approved_goal_id", "ALTER TABLE acp_turns ADD COLUMN approved_goal_id TEXT"},
			{"acp_turns", "approved_goal_version", "ALTER TABLE acp_turns ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
			{"request_cards", "submitted_goal_id", "ALTER TABLE request_cards ADD COLUMN submitted_goal_id TEXT"},
			{"request_cards", "submitted_goal_version", "ALTER TABLE request_cards ADD COLUMN submitted_goal_version INTEGER CHECK(submitted_goal_version IS NULL OR submitted_goal_version >= 1)"},
			{"request_reviews", "approved_goal_id", "ALTER TABLE request_reviews ADD COLUMN approved_goal_id TEXT"},
			{"request_reviews", "approved_goal_version", "ALTER TABLE request_reviews ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
		}
		for _, c := range cols {
			ok, err := hasColumn(ctx, tx, c.table, c.column)
			if err != nil {
				return fmt.Errorf("check epic goal column %s.%s: %w", c.table, c.column, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
					return fmt.Errorf("add epic goal column %s.%s: %w", c.table, c.column, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, epicGoalsSchema); err != nil {
			return fmt.Errorf("upgrade epic goals schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,epic_key,created_at,record FROM epic_goals LIMIT 0",
		"SELECT goal_id,version,created_by,created_at,record FROM epic_goal_versions LIMIT 0",
		"SELECT id,goal_id,goal_version,decision,actor,created_at,record FROM epic_goal_decisions LIMIT 0",
		"SELECT request_id,goal_id,project_id,delivery_item_key,linked_at FROM epic_goal_requests LIMIT 0",
		"SELECT request_id,participant,approved_goal_id,approved_goal_version FROM acp_assignments LIMIT 0",
		"SELECT claim_id,approved_goal_id,approved_goal_version FROM acp_turns LIMIT 0",
		"SELECT request_id,id,submitted_goal_id,submitted_goal_version FROM request_cards LIMIT 0",
		"SELECT id,approved_goal_id,approved_goal_version FROM request_reviews LIMIT 0",
	}, "invalid epic goals schema")
}

func epicGoalMutation(action, actor, goalID, key string, input any) Mutation {
	return Mutation{
		Key:    key,
		Method: epicGoalReceiptMethod,
		Path:   action,
		Hash: observerHash(struct {
			Action string
			Actor  string
			GoalID string
			Input  any
		}{action, actor, goalID, input}),
	}
}

func validateEpicGoalProposalActor(actor string) error {
	if actor != domain.RequestOwner && actor != domain.Coordinator {
		return &domain.Error{Code: "forbidden", Message: "only owner or coordinator may propose epic goal versions"}
	}
	return nil
}

func writableProjectTx(ctx context.Context, tx *sql.Tx, projectID string) error {
	var archived bool
	err := tx.QueryRowContext(ctx, "SELECT archived FROM projects WHERE id=?", projectID).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err == nil && archived {
		return domain.Conflict("project is archived")
	}
	return err
}

func hasDeliveryItemKey(items []domain.EpicGoalDeliveryItem, key string) bool {
	for _, item := range items {
		if item.Key == key {
			return true
		}
	}
	return false
}

func loadEpicGoalRowTx(ctx context.Context, tx *sql.Tx, goalID string) (domain.EpicGoal, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM epic_goals WHERE id=?", goalID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EpicGoal{}, &domain.Error{Code: "not_found", Message: "epic goal not found"}
	}
	if err != nil {
		return domain.EpicGoal{}, err
	}
	var g domain.EpicGoal
	if err := json.Unmarshal(raw, &g); err != nil {
		return domain.EpicGoal{}, err
	}
	return g, nil
}

func loadLatestEpicGoalVersionTx(ctx context.Context, tx *sql.Tx, goalID string) (domain.EpicGoalVersion, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx,
		`SELECT record FROM epic_goal_versions WHERE goal_id=? ORDER BY version DESC LIMIT 1`,
		goalID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EpicGoalVersion{}, &domain.Error{Code: "not_found", Message: "epic goal version not found"}
	}
	if err != nil {
		return domain.EpicGoalVersion{}, err
	}
	var v domain.EpicGoalVersion
	if err := json.Unmarshal(raw, &v); err != nil {
		return domain.EpicGoalVersion{}, err
	}
	return v, nil
}

func loadEpicGoalLinksTx(ctx context.Context, tx *sql.Tx, goalID string) ([]domain.EpicGoalRequestLink, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT l.goal_id,l.project_id,l.request_id,l.delivery_item_key,l.linked_at,
 coalesce(json_extract(r.record,'$.epic_work.version'),0),coalesce(json_extract(r.record,'$.result.epic_goal_version'),0)
 FROM epic_goal_requests l JOIN work_requests r ON l.request_id=r.id WHERE l.goal_id=? ORDER BY l.request_id`,
		goalID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.EpicGoalRequestLink{}
	for rows.Next() {
		var link domain.EpicGoalRequestLink
		if err := rows.Scan(&link.GoalID, &link.ProjectID, &link.RequestID, &link.DeliveryItemKey, &link.LinkedAt, &link.GoalVersion, &link.ResultVersion); err != nil {
			return nil, err
		}
		out = append(out, link)
	}
	return out, rows.Err()
}

func linkRequestToEpicGoalTx(
	ctx context.Context,
	tx *sql.Tx,
	goal domain.EpicGoal,
	latest domain.EpicGoalVersion,
	binding EpicGoalRequestBinding,
	now string,
) (domain.EpicGoalRequestLink, error) {
	if !observerUUID(binding.RequestID) {
		return domain.EpicGoalRequestLink{}, domain.Invalid("canonical request UUID required")
	}
	if !domain.ValidEpicGoalKey(binding.DeliveryItemKey) || !hasDeliveryItemKey(latest.DeliveryScope, binding.DeliveryItemKey) {
		return domain.EpicGoalRequestLink{}, domain.Invalid("delivery_item_key must match current epic goal delivery scope")
	}
	var itemTaken bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM epic_goal_requests WHERE goal_id=? AND delivery_item_key=?)",
		goal.ID, binding.DeliveryItemKey).Scan(&itemTaken); err != nil {
		return domain.EpicGoalRequestLink{}, err
	}
	if itemTaken {
		return domain.EpicGoalRequestLink{}, domain.Conflict("delivery_item_key is already linked to another request")
	}
	var reqProjectID, reqState string
	err := tx.QueryRowContext(ctx, "SELECT project_id, json_extract(record,'$.state') FROM work_requests WHERE id=?", binding.RequestID).
		Scan(&reqProjectID, &reqState)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.EpicGoalRequestLink{}, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return domain.EpicGoalRequestLink{}, err
	}
	if reqProjectID != goal.ProjectID {
		return domain.EpicGoalRequestLink{}, &domain.Error{Code: "forbidden", Message: "request belongs to a different project"}
	}
	if domain.IsRequestClosed(reqState) {
		return domain.EpicGoalRequestLink{}, domain.Conflict("closed request cannot be linked to epic goal")
	}
	var existingGoalID string
	err = tx.QueryRowContext(ctx, "SELECT goal_id FROM epic_goal_requests WHERE request_id=?", binding.RequestID).Scan(&existingGoalID)
	if err == nil {
		return domain.EpicGoalRequestLink{}, domain.Conflict("request is already linked to an epic goal")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.EpicGoalRequestLink{}, err
	}
	var busy bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND phase IN ('setup','running'))
		 OR EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state='running')`,
		binding.RequestID, binding.RequestID).Scan(&busy); err != nil {
		return domain.EpicGoalRequestLink{}, err
	}
	if busy {
		return domain.EpicGoalRequestLink{}, domain.Conflict("active execution cannot be linked to epic goal")
	}
	link := domain.EpicGoalRequestLink{
		GoalID:          goal.ID,
		ProjectID:       goal.ProjectID,
		RequestID:       binding.RequestID,
		DeliveryItemKey: binding.DeliveryItemKey,
		LinkedAt:        now,
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,?,?)",
		link.RequestID, link.GoalID, link.ProjectID, link.DeliveryItemKey, link.LinkedAt); err != nil {
		return domain.EpicGoalRequestLink{}, err
	}
	if err := invalidateStalePendingReviewsForRequestTx(ctx, tx, link.RequestID, "", 0, "request linked to unapproved epic goal before review execution", now); err != nil {
		return domain.EpicGoalRequestLink{}, err
	}
	return link, nil
}

func validateCreateEpicGoalInput(actor, key string, in CreateEpicGoalInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if err := validateEpicGoalProposalActor(actor); err != nil {
		return err
	}
	if !observerUUID(in.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	if in.EpicKey != "" && !domain.ValidEpicKey(in.EpicKey) {
		return domain.Invalid("invalid epic_key")
	}
	return nil
}

func insertEpicGoalWithLinksTx(ctx context.Context, tx *sql.Tx, actor string, in CreateEpicGoalInput, now string) (domain.EpicGoalView, error) {
	goalID := uuid.NewV4().String()
	goal := domain.EpicGoal{
		ID:             goalID,
		ProjectID:      in.ProjectID,
		EpicKey:        in.EpicKey,
		CurrentVersion: 1,
		CreatedAt:      now,
	}
	v1 := domain.EpicGoalVersion{
		GoalID:        goalID,
		ProjectID:     in.ProjectID,
		Version:       1,
		Goal:          in.Goal,
		Criteria:      in.Criteria,
		Boundaries:    in.Boundaries,
		DeliveryScope: in.DeliveryScope,
		CreatedBy:     actor,
		CreatedAt:     now,
	}
	if err := domain.ValidateEpicGoalVersion(v1, nil); err != nil {
		return domain.EpicGoalView{}, err
	}
	goalBody, err := json.Marshal(goal)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)",
		goal.ID, goal.ProjectID, goal.EpicKey, goal.CreatedAt, string(goalBody)); err != nil {
		return domain.EpicGoalView{}, err
	}
	seenReq := make(map[string]bool, len(in.Requests))
	for _, binding := range in.Requests {
		if seenReq[binding.RequestID] {
			return domain.EpicGoalView{}, domain.Invalid("duplicate request link")
		}
		seenReq[binding.RequestID] = true
		if _, err := linkRequestToEpicGoalTx(ctx, tx, goal, v1, binding, now); err != nil {
			return domain.EpicGoalView{}, err
		}
	}
	links, err := loadEpicGoalLinksTx(ctx, tx, goalID)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	v1.Requests = links
	v1Body, err := json.Marshal(v1)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO epic_goal_versions(goal_id,version,created_by,created_at,record) VALUES(?,?,?,?,?)",
		v1.GoalID, v1.Version, v1.CreatedBy, v1.CreatedAt, string(v1Body)); err != nil {
		return domain.EpicGoalView{}, err
	}
	return loadEpicGoalViewTx(ctx, tx, goal, epicCursor{})
}

// CreateEpicGoal creates an immutable epic goal proposal (version 1) and any
// initial request links within one project in a single immediate transaction.
func (s *Store) CreateEpicGoal(ctx context.Context, actor, key string, in CreateEpicGoalInput) (Result, error) {
	if err := validateCreateEpicGoalInput(actor, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicGoalMutation(epicGoalActionCreate, actor, "", key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if err := writableProjectTx(ctx, tx, in.ProjectID); err != nil {
		return Result{}, err
	}
	view, err := insertEpicGoalWithLinksTx(ctx, tx, actor, in, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return Result{}, err
	}
	body, err := json.Marshal(view)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func verifyLinkedDeliveryItemsPreservedTx(ctx context.Context, tx *sql.Tx, goalID string, scope []domain.EpicGoalDeliveryItem) error {
	links, err := loadEpicGoalLinksTx(ctx, tx, goalID)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link.DeliveryItemKey != "" && !hasDeliveryItemKey(scope, link.DeliveryItemKey) {
			return domain.Conflict("linked delivery scope item cannot be removed")
		}
	}
	return nil
}

func persistNextEpicGoalVersionTx(ctx context.Context, tx *sql.Tx, goal domain.EpicGoal, next domain.EpicGoalVersion, now string) ([]byte, error) {
	goal.CurrentVersion = next.Version
	goalBody, err := json.Marshal(goal)
	if err != nil {
		return nil, err
	}
	nextBody, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO epic_goal_versions(goal_id,version,created_by,created_at,record) VALUES(?,?,?,?,?)",
		next.GoalID, next.Version, next.CreatedBy, next.CreatedAt, string(nextBody)); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE epic_goals SET record=? WHERE id=?", string(goalBody), goal.ID); err != nil {
		return nil, err
	}
	if goal.Brief != "" {
		return nextBody, suspendEpicItems(ctx, tx, next)
	}
	if err := invalidateStalePendingReviewsForGoalTx(ctx, tx, goal.ID, next.Version, now); err != nil {
		return nil, err
	}
	return nextBody, nil
}

func linkRequestToGoalForVersionTx(ctx context.Context, tx *sql.Tx, actor string, in LinkRequestToEpicGoalInput) ([]byte, error) {
	goal, err := loadEpicGoalRowTx(ctx, tx, in.GoalID)
	if err != nil {
		return nil, err
	}
	if goal.Brief != "" {
		return nil, domain.Conflict("managed goals create their own requests")
	}
	if goal.ProjectID != in.ProjectID {
		return nil, &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	if err := writableProjectTx(ctx, tx, goal.ProjectID); err != nil {
		return nil, err
	}
	latest, err := loadLatestEpicGoalVersionTx(ctx, tx, goal.ID)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckEpicGoalVersion(in.ExpectedVersion, latest.Version); err != nil {
		return nil, err
	}
	var alreadyDecided bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM epic_goal_decisions WHERE goal_id=? AND goal_version=?)",
		goal.ID, latest.Version).Scan(&alreadyDecided); err != nil {
		return nil, err
	}
	if alreadyDecided {
		return nil, domain.Conflict("cannot link request after epic goal version decision")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	link, err := linkRequestToEpicGoalTx(ctx, tx, goal, latest, EpicGoalRequestBinding{
		RequestID:       in.RequestID,
		DeliveryItemKey: in.DeliveryItemKey,
	}, now)
	if err != nil {
		return nil, err
	}
	links, err := loadEpicGoalLinksTx(ctx, tx, goal.ID)
	if err != nil {
		return nil, err
	}
	next := domain.EpicGoalVersion{
		GoalID:        goal.ID,
		ProjectID:     goal.ProjectID,
		Version:       latest.Version + 1,
		Goal:          latest.Goal,
		Criteria:      latest.Criteria,
		Boundaries:    latest.Boundaries,
		DeliveryScope: latest.DeliveryScope,
		Requests:      links,
		CreatedBy:     actor,
		CreatedAt:     now,
	}
	if _, err := persistNextEpicGoalVersionTx(ctx, tx, goal, next, now); err != nil {
		return nil, err
	}
	link.GoalVersion = next.Version
	return json.Marshal(link)
}

// LinkRequestToEpicGoal explicitly associates an existing work request with an
// epic goal delivery scope item in the same project before the expected version
// has been decided, atomically advancing the goal to the next immutable version
// so any prior unread/unreviewed owner decision on the older version conflicts.
func (s *Store) LinkRequestToEpicGoal(ctx context.Context, actor, key string, in LinkRequestToEpicGoalInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if err := validateEpicGoalProposalActor(actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(in.ProjectID) || !observerUUID(in.GoalID) || !observerUUID(in.RequestID) {
		return Result{}, domain.Invalid("canonical project, goal and request UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicGoalMutation(epicGoalActionLink, actor, in.GoalID, key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	body, err := linkRequestToGoalForVersionTx(ctx, tx, actor, in)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

const epicResearchResultReceiptPrefix = "epic-research-result:"

func reviseEpicGoalVersionTx(ctx context.Context, tx *sql.Tx, actor, goalID string, in ReviseEpicGoalVersionInput, turn *EpicResearchTurn) ([]byte, int64, error) {
	goal, err := loadEpicGoalRowTx(ctx, tx, goalID)
	if err != nil {
		return nil, 0, err
	}
	if goal.ProjectID != in.ProjectID {
		return nil, 0, &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	if err := writableProjectTx(ctx, tx, goal.ProjectID); err != nil {
		return nil, 0, err
	}
	if (goal.Brief != "" && actor != domain.RequestOwner && turn == nil) || (turn != nil && goal.Brief == "") {
		return nil, 0, domain.Conflict("managed proposal requires owner or verified research")
	}
	var prev domain.EpicGoalVersion
	if goal.CurrentVersion > 0 {
		prev, err = loadLatestEpicGoalVersionTx(ctx, tx, goal.ID)
		if err != nil {
			return nil, 0, err
		}
	}
	if err := domain.CheckEpicGoalVersion(in.ExpectedVersion, prev.Version); err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	links, err := loadEpicGoalLinksTx(ctx, tx, goal.ID)
	if err != nil {
		return nil, 0, err
	}
	next := domain.EpicGoalVersion{
		GoalID:        goal.ID,
		ProjectID:     goal.ProjectID,
		Version:       prev.Version + 1,
		Goal:          in.Goal,
		Criteria:      in.Criteria,
		Boundaries:    in.Boundaries,
		DeliveryScope: in.DeliveryScope,
		Requests:      links,
		CreatedBy:     actor,
		CreatedAt:     now,
	}
	if goal.Brief != "" {
		if err := domain.ValidateEpicProposal(next, &prev); err != nil {
			return nil, 0, err
		}
		next.Diff = domain.DiffEpicProposal(prev, next)
		for i, link := range next.Requests {
			if slices.Contains(next.Diff.AffectedItems, link.DeliveryItemKey) {
				next.Requests[i].GoalVersion = 0
			}
		}
		if turn != nil {
			next.ResearchTurnID = turn.TurnID
			next.ResearchBaseSHA = turn.BaseSHA
		}
	} else if err := domain.ValidateEpicGoalVersion(next, &prev); err != nil {
		return nil, 0, err
	}
	if err := verifyLinkedDeliveryItemsPreservedTx(ctx, tx, goal.ID, next.DeliveryScope); err != nil {
		return nil, 0, err
	}
	body, err := persistNextEpicGoalVersionTx(ctx, tx, goal, next, now)
	return body, next.Version, err
}

// ReviseEpicGoalVersion records a new immutable condition version for goalID,
// requiring optimistic concurrency on ExpectedVersion and preserving every
// mandatory criterion and linked delivery scope item from the previous version.
// Pending reviews are invalidated only for affected managed items or legacy links.
func (s *Store) ReviseEpicGoalVersion(ctx context.Context, actor, goalID, key string, in ReviseEpicGoalVersionInput) (Result, error) {
	return s.reviseEpicGoal(ctx, actor, goalID, key, in, nil)
}

func (s *Store) reviseEpicGoal(ctx context.Context, actor, goalID, key string, in ReviseEpicGoalVersionInput, turn *EpicResearchTurn) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if err := validateEpicGoalProposalActor(actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(goalID) || !observerUUID(in.ProjectID) {
		return Result{}, domain.Invalid("canonical goal and project UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicGoalMutation(epicGoalActionRevise, actor, goalID, key, in)
	if turn != nil {
		// Scope the research result receipt under an internal non-UUID prefix so
		// a client reusing the visible attempt_id as X-Idempotency-Key cannot
		// collide with or block result persistence.
		m = epicGoalMutation("research", actor, goalID, epicResearchResultReceiptPrefix+key, struct {
			Turn     EpicResearchTurn
			Proposal ReviseEpicGoalVersionInput
		}{*turn, in})
	}
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if turn != nil {
		if !observerUUID(turn.Claim) {
			return Result{}, domain.Conflict("verified isolated research required")
		}
		if err := verifyRunningEpicResearchAttemptTx(ctx, tx, *turn); err != nil {
			return Result{}, err
		}
	}
	nextBody, nextVersion, err := reviseEpicGoalVersionTx(ctx, tx, actor, goalID, in, turn)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: nextBody}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	if turn != nil {
		now := s.acpNow().UTC().Format(time.RFC3339Nano)
		if err := finishBackgroundOperationWithClaimTx(ctx, tx, turn.TurnID, domain.BackgroundOperationEpicResearch,
			domain.BackgroundOperationRunning, turn.Claim, domain.BackgroundOperationSucceeded, "", now, &nextVersion); err != nil {
			return Result{}, err
		}
	}
	return res, tx.Commit()
}

func validateDecideEpicGoalInput(actor, goalID, key string, in DecideEpicGoalInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if err := domain.ValidateEpicGoalDecisionActor(actor); err != nil {
		return err
	}
	if !observerUUID(goalID) || !observerUUID(in.ProjectID) {
		return domain.Invalid("canonical goal and project UUIDs required")
	}
	if !domain.ValidEpicGoalDecision(in.Decision) {
		return domain.Invalid("invalid epic goal decision")
	}
	if !validResultText(in.Comment, domain.EpicGoalMaxCommentBytes, false) {
		return domain.Invalid("invalid epic goal decision comment")
	}
	return nil
}

func recordEpicGoalDecisionTx(ctx context.Context, tx *sql.Tx, actor, goalID string, in DecideEpicGoalInput) ([]byte, error) {
	goal, err := loadEpicGoalRowTx(ctx, tx, goalID)
	if err != nil {
		return nil, err
	}
	if goal.ProjectID != in.ProjectID {
		return nil, &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	if err := writableProjectTx(ctx, tx, goal.ProjectID); err != nil {
		return nil, err
	}
	latest, err := loadLatestEpicGoalVersionTx(ctx, tx, goal.ID)
	if err != nil {
		return nil, err
	}
	if err := domain.CheckEpicGoalVersion(in.ExpectedVersion, latest.Version); err != nil {
		return nil, err
	}
	var alreadyDecided bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM epic_goal_decisions WHERE goal_id=? AND goal_version=?)",
		goal.ID, latest.Version).Scan(&alreadyDecided); err != nil {
		return nil, err
	}
	if alreadyDecided {
		return nil, domain.Conflict("epic goal version already decided")
	}
	dec := domain.EpicGoalDecision{
		ID:          uuid.NewV4().String(),
		GoalID:      goal.ID,
		ProjectID:   goal.ProjectID,
		GoalVersion: latest.Version,
		Decision:    in.Decision,
		Actor:       actor,
		Comment:     in.Comment,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
	if goal.Brief != "" && dec.Decision == domain.EpicGoalDecisionApproved {
		dec.Requests, err = materializeEpicItems(ctx, tx, goal, latest, dec.CreatedAt)
		if err != nil {
			return nil, err
		}
	}
	body, err := json.Marshal(dec)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO epic_goal_decisions(id,goal_id,goal_version,decision,actor,created_at,record) VALUES(?,?,?,?,?,?,?)",
		dec.ID, dec.GoalID, dec.GoalVersion, string(dec.Decision), dec.Actor, dec.CreatedAt, string(body)); err != nil {
		return nil, err
	}
	if dec.Decision == domain.EpicGoalDecisionApproved {
		if err := wakeIdleLinkedRequestsForGoalTx(ctx, tx, goal.ID, latest.Version); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// DecideEpicGoal records the owner's decision for the exact current version of
// goalID. Owner authority is verified before idempotency receipt replay so no
// agent can record or replay an owner decision.
func (s *Store) DecideEpicGoal(ctx context.Context, actor, goalID, key string, in DecideEpicGoalInput) (Result, error) {
	if err := validateDecideEpicGoalInput(actor, goalID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicGoalMutation(epicGoalActionDecide, actor, goalID, key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	body, err := recordEpicGoalDecisionTx(ctx, tx, actor, goalID, in)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// ReadEpicGoal reads the first history page, including the current links.
func (s *Store) ReadEpicGoal(ctx context.Context, projectID, goalID string) (domain.EpicGoalView, error) {
	return s.ReadEpicGoalPage(ctx, projectID, goalID, "")
}

func (s *Store) ReadEpicGoalPage(ctx context.Context, projectID, goalID, after string) (domain.EpicGoalView, error) {
	cursor, err := parseEpicCursor(after)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	if !observerUUID(projectID) || !observerUUID(goalID) {
		return domain.EpicGoalView{}, domain.Invalid("canonical project and goal UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	goal, err := loadEpicGoalRowTx(ctx, tx, goalID)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	if goal.ProjectID != projectID {
		return domain.EpicGoalView{}, &domain.Error{Code: "forbidden", Message: "epic goal belongs to a different project"}
	}
	return loadEpicGoalViewTx(ctx, tx, goal, cursor)
}

// wakeIdleLinkedRequestsForGoalTx issues at most one coordinator wake for
// linked unfinished requests whose previous wakes were all consumed and that
// are neither blocked nor actively running. Fresh requests that already have a
// pending wake or directed turn are untouched.
func wakeIdleLinkedRequestsForGoalTx(ctx context.Context, tx *sql.Tx, goalID string, version int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET wake = consumed + 1
 WHERE participant = 'coordinator'
  AND phase = 'idle'
  AND wake <= consumed
  AND directed = 0
  AND request_id IN (
   SELECT egr.request_id
   FROM epic_goal_requests egr
   JOIN work_requests r ON r.id = egr.request_id
   WHERE egr.goal_id = ?
    AND coalesce(json_extract(r.record,'$.epic_work.version'),?)=?
    AND json_extract(r.record, '$.state') IN ('todo','in_progress')
    AND NOT EXISTS (SELECT 1 FROM acp_assignments b WHERE b.request_id = r.id AND b.phase IN ('setup','running','blocked'))
    AND NOT EXISTS (SELECT 1 FROM request_reviews rv WHERE rv.request_id = r.id AND rv.state IN ('pending','running'))
    AND NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id = r.id AND json_extract(d.record,'$.choice') = '')
    AND NOT EXISTS (
     SELECT 1 FROM acp_assignments p
     LEFT JOIN request_cards c ON c.request_id = r.id AND c.id = p.participant
     WHERE p.request_id = r.id
      AND p.phase = 'idle'
      AND (
       p.directed = 1
       OR (
        p.wake > p.consumed
        AND (
         p.participant = 'coordinator'
         OR (json_extract(r.record,'$.state')='in_progress' AND json_extract(c.record,'$.state') IN ('planned','development') AND NOT (`+cardConsultationPending+`) AND `+dependenciesReady+`)
        )
       )
      )
    )
  )`, goalID, version, version)
	return err
}

func invalidateStalePendingReviewsForGoalTx(ctx context.Context, tx *sql.Tx, goalID string, newVersion int64, now string) error {
	rows, err := tx.QueryContext(ctx, "SELECT request_id FROM epic_goal_requests WHERE goal_id=? ORDER BY request_id", goalID)
	if err != nil {
		return err
	}
	var reqIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		reqIDs = append(reqIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, reqID := range reqIDs {
		if err := invalidateStalePendingReviewsForRequestTx(ctx, tx, reqID, goalID, newVersion, "epic goal version changed before review execution", now); err != nil {
			return err
		}
	}
	return nil
}

func invalidateStalePendingReviewsForRequestTx(ctx context.Context, tx *sql.Tx, requestID, goalID string, version int64, reason, now string) error {
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id, record, coalesce(approved_goal_id,''), coalesce(approved_goal_version,0)
 FROM request_reviews WHERE request_id=? AND state='pending' ORDER BY round`,
		requestID)
	if err != nil {
		return err
	}
	type staleRow struct {
		rv domain.RequestReview
	}
	var stale []staleRow
	for rows.Next() {
		var id string
		var raw []byte
		var rvGoalID string
		var rvGoalVer int64
		if err := rows.Scan(&id, &raw, &rvGoalID, &rvGoalVer); err != nil {
			_ = rows.Close()
			return err
		}
		if goalID != "" && rvGoalID == goalID && rvGoalVer == version {
			continue
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			_ = rows.Close()
			return err
		}
		stale = append(stale, staleRow{rv: rv})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range stale {
		item.rv.State = domain.RequestReviewError
		item.rv.GatePassed = false
		item.rv.StopReason = reason
		item.rv.FinishedAt = now
		rec, err := json.Marshal(item.rv)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE request_reviews SET state='error', claim='', record=? WHERE id=? AND state='pending'", string(rec), item.rv.ID); err != nil {
			return err
		}
		if err := insertRequestReviewMetricsTx(ctx, tx, item.rv, nil, now); err != nil {
			return err
		}
	}
	return nil
}

type requestEpicGoalState struct {
	Linked          bool
	GoalID          string
	ProjectMatches  bool
	LatestVersion   int64
	Approved        bool
	ApprovedVersion int64
}

func loadRequestEpicGoalStateTx(ctx context.Context, tx *sql.Tx, requestID string) (requestEpicGoalState, error) {
	hasEpicGoals, err := hasTable(ctx, tx, "epic_goal_requests")
	if err != nil || !hasEpicGoals {
		return requestEpicGoalState{}, err
	}
	var goalID, linkProjectID, reqProjectID, goalProjectID, deliveryItemKey string
	err = tx.QueryRowContext(ctx, `SELECT egr.goal_id, egr.project_id, r.project_id, eg.project_id, egr.delivery_item_key
 FROM epic_goal_requests egr
 JOIN work_requests r ON r.id = egr.request_id
 JOIN epic_goals eg ON eg.id = egr.goal_id
 WHERE egr.request_id = ?`, requestID).Scan(&goalID, &linkProjectID, &reqProjectID, &goalProjectID, &deliveryItemKey)
	if errors.Is(err, sql.ErrNoRows) {
		return requestEpicGoalState{}, nil
	}
	if err != nil {
		return requestEpicGoalState{}, err
	}
	st := requestEpicGoalState{
		Linked:         true,
		GoalID:         goalID,
		ProjectMatches: linkProjectID == reqProjectID && goalProjectID == reqProjectID,
	}
	latest, err := loadLatestEpicGoalVersionTx(ctx, tx, goalID)
	if err != nil {
		var domErr *domain.Error
		if errors.As(err, &domErr) && domErr.Code == "not_found" {
			return st, nil
		}
		return requestEpicGoalState{}, err
	}
	st.LatestVersion = latest.Version
	if st.LatestVersion <= 0 || !st.ProjectMatches {
		return st, nil
	}
	if deliveryItemKey == "" || !hasDeliveryItemKey(latest.DeliveryScope, deliveryItemKey) {
		return st, nil
	}
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(`+readyEpicVersion+`,0) FROM work_requests r WHERE r.id=?`, requestID).Scan(&st.ApprovedVersion); err != nil {
		return requestEpicGoalState{}, err
	}
	st.Approved = st.ApprovedVersion > 0
	return st, nil
}

func checkRequestEpicGoalApprovedTx(ctx context.Context, tx *sql.Tx, requestID string) (requestEpicGoalState, error) {
	st, err := loadRequestEpicGoalStateTx(ctx, tx, requestID)
	if err != nil || !st.Linked {
		return st, err
	}
	if !st.ProjectMatches {
		return requestEpicGoalState{}, domain.Conflict("request epic goal project mismatch")
	}
	if !st.Approved {
		return requestEpicGoalState{}, domain.Conflict("owner approval of current epic goal version required")
	}
	return st, nil
}

// checkEpicWriteBinding runs after authorization and before receipt lookup in
// both preparation and commit. The request loaded in this transaction pins
// the effective item version, which may predate the latest goal proposal.
// Static actors must supply the version they worked against. Claim holders
// already have a server-side pin. Owner messages and answers remain available
// while work is suspended.
func (t *requestTx) checkEpicWriteBinding(expected *int64) error {
	if err := checkClaimEpicGoalBindingTx(t.ctx, t.tx, t.RequestID, t.Actor, t.Claim); err != nil {
		return err
	}
	work := t.request.EpicWork
	if expected == nil {
		if work != nil && t.Actor != domain.RequestOwner && t.Claim == "" {
			return domain.Conflict("expected_epic_version required for direct epic work")
		}
		return nil
	}
	if *expected < 1 {
		return domain.Invalid("positive expected_epic_version required")
	}
	if work == nil || *expected != work.Version {
		return domain.Conflict("epic work version changed")
	}
	return nil
}

func checkClaimEpicGoalBindingTx(ctx context.Context, tx *sql.Tx, requestID, participant, claim string) error {
	if claim == "" {
		return nil
	}
	hasEpicGoals, err := hasTable(ctx, tx, "epic_goal_requests")
	if err != nil || !hasEpicGoals {
		return err
	}
	hasGoalCols, err := hasColumn(ctx, tx, "acp_assignments", "approved_goal_id")
	if err != nil || !hasGoalCols {
		return err
	}
	var pinnedGoal sql.NullString
	var pinnedVersion sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT approved_goal_id, approved_goal_version FROM acp_assignments
 WHERE request_id=? AND participant=? AND claim=? AND phase='running'`,
		requestID, participant, claim).Scan(&pinnedGoal, &pinnedVersion)
	if err != nil {
		return err
	}
	st, err := loadRequestEpicGoalStateTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	if !st.Linked {
		if pinnedGoal.Valid || pinnedVersion.Valid {
			return domain.Conflict("assignment epic goal binding is stale")
		}
		return nil
	}
	if !st.ProjectMatches || !st.Approved {
		return domain.Conflict("owner approval of current epic goal version required")
	}
	if !pinnedGoal.Valid || !pinnedVersion.Valid || pinnedGoal.String != st.GoalID || pinnedVersion.Int64 != st.ApprovedVersion {
		return domain.Conflict("assignment is bound to a stale epic goal version")
	}
	return nil
}

func isAssignmentEpicGoalStaleTx(ctx context.Context, tx *sql.Tx, requestID string, pinnedGoal sql.NullString, pinnedVersion sql.NullInt64) (bool, error) {
	st, err := loadRequestEpicGoalStateTx(ctx, tx, requestID)
	if err != nil {
		return false, err
	}
	if !st.Linked {
		return pinnedGoal.Valid || pinnedVersion.Valid, nil
	}
	if !st.ProjectMatches || !st.Approved {
		return true, nil
	}
	if !pinnedGoal.Valid || !pinnedVersion.Valid {
		return true, nil
	}
	return pinnedGoal.String != st.GoalID || pinnedVersion.Int64 != st.ApprovedVersion, nil
}

func checkCardSubmissionEpicGoalTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, st requestEpicGoalState) error {
	if !st.Linked {
		return nil
	}
	hasCols, err := hasColumn(ctx, tx, "request_cards", "submitted_goal_id")
	if err != nil || !hasCols {
		return err
	}
	var goalID sql.NullString
	var goalVersion sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT submitted_goal_id, submitted_goal_version FROM request_cards WHERE request_id=? AND id=?",
		requestID, cardID).Scan(&goalID, &goalVersion); err != nil {
		return err
	}
	if !goalID.Valid || !goalVersion.Valid || goalID.String != st.GoalID || goalVersion.Int64 != st.ApprovedVersion {
		return domain.Conflict("card submission is stale for current approved epic goal version")
	}
	return nil
}

func checkAllCardsSubmissionEpicGoalTx(ctx context.Context, tx *sql.Tx, requestID string, st requestEpicGoalState) error {
	if !st.Linked {
		return nil
	}
	hasCols, err := hasColumn(ctx, tx, "request_cards", "submitted_goal_id")
	if err != nil || !hasCols {
		return err
	}
	var hasStale bool
	err = tx.QueryRowContext(ctx,
		`SELECT EXISTS(
  SELECT 1 FROM request_cards
  WHERE request_id=? AND (
   submitted_goal_id IS NULL OR submitted_goal_version IS NULL
   OR submitted_goal_id != ? OR submitted_goal_version != ?
  )
 )`, requestID, st.GoalID, st.ApprovedVersion).Scan(&hasStale)
	if err != nil {
		return err
	}
	if hasStale {
		return domain.Conflict("request contains card submission from a stale epic goal version")
	}
	return nil
}

func checkReviewEpicGoalMatchesTx(ctx context.Context, tx *sql.Tx, reviewID string, st requestEpicGoalState) (bool, error) {
	if !st.Linked {
		return true, nil
	}
	if !st.ProjectMatches || !st.Approved {
		return false, nil
	}
	hasCols, err := hasColumn(ctx, tx, "request_reviews", "approved_goal_id")
	if err != nil || !hasCols {
		return true, err
	}
	var goalID sql.NullString
	var goalVersion sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT approved_goal_id, approved_goal_version FROM request_reviews WHERE id=?",
		reviewID).Scan(&goalID, &goalVersion); err != nil {
		return false, err
	}
	return goalID.Valid && goalVersion.Valid && goalID.String == st.GoalID && goalVersion.Int64 == st.ApprovedVersion, nil
}

// canParticipantRunOnOrdinaryWakeTx reports whether participant can actually be
// claimed via an ordinary (non-directed) wake after returning to idle.
func canParticipantRunOnOrdinaryWakeTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (bool, error) {
	if participant == domain.Coordinator {
		var openDec bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')",
			requestID).Scan(&openDec); err != nil {
			return false, err
		}
		return !openDec, nil
	}
	var ready bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_cards c
 JOIN work_requests r ON r.id = c.request_id
 WHERE c.request_id = ? AND c.id = ?
  AND json_extract(r.record,'$.state') = 'in_progress'
  AND json_extract(c.record,'$.state') IN ('planned','development')
  AND NOT (`+cardConsultationPending+`)
  AND `+dependenciesReady+`
)`, requestID, participant).Scan(&ready)
	return ready, err
}

// ensureLinkedRequestHasRunnableWakeTx wakes the request coordinator once if no
// participant in requestID can currently be claimed after a safe stale-turn
// finish, preserving independent blocks, open owner decisions, and active work.
func ensureLinkedRequestHasRunnableWakeTx(ctx context.Context, tx *sql.Tx, requestID string) error {
	_, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET wake = consumed + 1
 WHERE request_id = ?
  AND participant = 'coordinator'
  AND phase = 'idle'
  AND wake <= consumed
  AND directed = 0
  AND EXISTS (
   SELECT 1 FROM work_requests r
   WHERE r.id = acp_assignments.request_id
    AND json_extract(r.record, '$.state') IN ('todo','in_progress')
    AND NOT EXISTS (SELECT 1 FROM acp_assignments b WHERE b.request_id = r.id AND b.phase IN ('setup','running','blocked'))
    AND NOT EXISTS (SELECT 1 FROM request_reviews rv WHERE rv.request_id = r.id AND rv.state IN ('pending','running'))
    AND NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id = r.id AND json_extract(d.record,'$.choice') = '')
    AND NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id = r.id AND json_extract(d.record,'$.choice') = '')
    AND NOT EXISTS (
     SELECT 1 FROM acp_assignments p
     LEFT JOIN request_cards c ON c.request_id = r.id AND c.id = p.participant
     WHERE p.request_id = r.id
      AND p.phase = 'idle'
      AND (
       (p.participant = 'coordinator' AND (p.directed = 1 OR p.wake > p.consumed))
       OR (
        p.participant != 'coordinator'
        AND json_extract(r.record,'$.state') = 'in_progress'
        AND (
         p.directed = 1
         OR (p.wake > p.consumed AND json_extract(c.record,'$.state') IN ('planned','development') AND NOT (`+cardConsultationPending+`) AND `+dependenciesReady+`)
        )
       )
      )
    )
  )`, requestID)
	return err
}

// loadUnapprovedEpicGoalRequestIDsTx uses the same approval, dependency and
// result freshness checks as the work queue for both kinds of links.
func loadUnapprovedEpicGoalRequestIDsTx(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	hasEpicGoals, err := hasTable(ctx, tx, "epic_goal_requests")
	if err != nil || !hasEpicGoals {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.id
 FROM epic_goal_requests egr
 JOIN work_requests r ON r.id = egr.request_id
 WHERE NOT (`+requestEpicGoalApproved+`)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}
