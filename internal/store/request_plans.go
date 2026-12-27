package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	requestPlanActionSave = "request-plan-save"
	requestPlanActionRead = "request-plan-read"
)

// SaveRequestPlanInput is the coordinator-supplied payload for recording an
// immutable version of one work request's shared plan.
type SaveRequestPlanInput struct {
	ExpectedVersion int64    `json:"expected_version"`
	Text            string   `json:"text"`
	CardIDs         []string `json:"card_ids"`
}

func migrateRequestPlans(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 27 {
		if _, err := tx.ExecContext(ctx, requestPlansSchema); err != nil {
			return fmt.Errorf("upgrade request plans schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,version,author,created_at,record FROM request_plan_versions LIMIT 0",
	}, "invalid request plan schema")
}

func normalizeRequestPlanTarget(action string, target RequestTarget) RequestTarget {
	return RequestTarget{
		Action:    action,
		Actor:     target.Actor,
		RequestID: target.RequestID,
		Claim:     target.Claim,
	}
}

func requestPlanMutation(target RequestTarget, key string, in SaveRequestPlanInput) Mutation {
	return Mutation{
		Key:    key,
		Method: "ACP",
		Path:   target.Action,
		Hash: observerHash(struct {
			Target RequestTarget
			Input  SaveRequestPlanInput
		}{target, in}),
	}
}

func (t *requestTx) authorizeRequestPlanWrite() error {
	if err := t.authorizeClaim(); err != nil {
		return err
	}
	if t.Actor != domain.Coordinator {
		return requestDenied()
	}
	var err error
	t.request, err = requestRecord[domain.Request](t.tx.QueryRowContext(t.ctx, "SELECT record FROM work_requests WHERE id=?", t.RequestID))
	return err
}

func (t *requestTx) authorizeRequestPlanRead() error {
	if err := t.authorizeClaim(); err != nil {
		return err
	}
	if err := t.participant(t.Actor); err != nil {
		return err
	}
	var err error
	t.request, err = requestRecord[domain.Request](t.tx.QueryRowContext(t.ctx, "SELECT record FROM work_requests WHERE id=?", t.RequestID))
	return err
}

func validateSaveRequestPlanInput(in SaveRequestPlanInput) error {
	if in.ExpectedVersion < 0 {
		return domain.Invalid("non-negative expected version required")
	}
	if !validResultText(in.Text, domain.RequestPlanMaxTextBytes, true) {
		return domain.Invalid("plan text required")
	}
	if len(in.CardIDs) < 1 || len(in.CardIDs) > domain.RequestPlanMaxCards {
		return domain.Invalid("1 to 100 unique card_ids required")
	}
	seen := make(map[string]bool, len(in.CardIDs))
	for _, id := range in.CardIDs {
		if !observerUUID(id) || seen[id] {
			return domain.Invalid("invalid or duplicate card_id")
		}
		seen[id] = true
	}
	return nil
}

func canonicalPlanDeps(deps []string) []string {
	if len(deps) == 0 {
		return []string{}
	}
	out := slices.Clone(deps)
	slices.Sort(out)
	return slices.Compact(out)
}

func (t *requestTx) snapshotPlanCards(cardIDs []string) ([]domain.RequestPlanCard, error) {
	cards := make([]domain.RequestPlanCard, 0, len(cardIDs))
	for _, cardID := range cardIDs {
		c, err := t.card(cardID)
		if err != nil {
			return nil, err
		}
		cards = append(cards, domain.RequestPlanCard{
			CardID:    c.ID,
			DependsOn: canonicalPlanDeps(c.DependsOn),
		})
	}
	return cards, nil
}

// SaveRequestPlan records a new immutable version of the shared request plan
// for target.RequestID. Only the request coordinator may write plans, while
// the request is in_progress and has no active review. It verifies any
// non-empty Claim before checking idempotency receipts, snapshots only card_id
// and depends_on from request_cards inside the same SQLite transaction, and
// produces no side effects on cards, transitions, events, or ACP scheduling.
func (s *Store) SaveRequestPlan(ctx context.Context, target RequestTarget, key string, in SaveRequestPlanInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	target = normalizeRequestPlanTarget(requestPlanActionSave, target)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: time.Now().UTC().Format(time.RFC3339Nano)}
	if err := t.authorizeRequestPlanWrite(); err != nil {
		return Result{}, err
	}
	m := requestPlanMutation(t.RequestTarget, key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if err := t.checkRequestPlanWritable(); err != nil {
		return Result{}, err
	}
	if err := validateSaveRequestPlanInput(in); err != nil {
		return Result{}, err
	}
	var currentVersion int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM request_plan_versions WHERE request_id=?",
		t.RequestID).Scan(&currentVersion); err != nil {
		return Result{}, err
	}
	if err := domain.CheckPlanVersion(in.ExpectedVersion, currentVersion); err != nil {
		return Result{}, err
	}
	cards, err := t.snapshotPlanCards(in.CardIDs)
	if err != nil {
		return Result{}, err
	}
	plan := domain.RequestPlanVersion{
		RequestID: t.RequestID,
		Version:   currentVersion + 1,
		Text:      in.Text,
		Cards:     cards,
		Author:    t.Actor,
		CreatedAt: t.now,
	}
	body, err := json.Marshal(plan)
	if err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO request_plan_versions(request_id,version,author,created_at,record)
 VALUES(?,?,?,?,?)`,
		plan.RequestID, plan.Version, plan.Author, plan.CreatedAt, string(body)); err != nil {
		return Result{}, err
	}
	result := Result{Status: 200, Body: body}
	if err := resultReceiptWithClaim(ctx, tx, m, result, t.RequestTarget); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func (t *requestTx) checkRequestPlanWritable() error {
	if err := t.requireSupportedProtocol(); err != nil {
		return err
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return err
	}
	if domain.IsRequestClosed(t.request.State) {
		return domain.Conflict("request is closed")
	}
	if t.request.PlanApprovalPending() {
		return domain.Conflict("request plan approval is required before implementation")
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	active, err := t.hasActiveReview()
	if err != nil {
		return err
	}
	if active {
		return domain.Conflict("request review is in progress")
	}
	if activeChk, err := t.hasActiveAcceptanceChecks(); err != nil {
		return err
	} else if activeChk {
		return domain.Conflict("request acceptance checks are in progress")
	}
	return nil
}

// ReadRequestPlan returns the latest (version == 0) or specific (version > 0)
// immutable plan version for target.RequestID together with its immediate
// predecessor and deterministic diff when a predecessor exists. When version
// is 0 and no plan versions have been recorded yet, Current, Previous and Diff
// are nil. Reading never touches live rows of other cards.
func (s *Store) ReadRequestPlan(ctx context.Context, target RequestTarget, version int64) (domain.RequestPlanView, error) {
	target = normalizeRequestPlanTarget(requestPlanActionRead, target)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestPlanView{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	if err := t.authorizeRequestPlanRead(); err != nil {
		return domain.RequestPlanView{}, err
	}
	if version < 0 {
		return domain.RequestPlanView{}, domain.Invalid("non-negative plan version required")
	}
	if version == 0 {
		return t.readLatestRequestPlan()
	}
	return t.readSpecificRequestPlan(version)
}

func decodePlanVersion(raw []byte) (domain.RequestPlanVersion, error) {
	var plan domain.RequestPlanVersion
	if err := json.Unmarshal(raw, &plan); err != nil {
		return domain.RequestPlanVersion{}, err
	}
	if plan.Cards == nil {
		plan.Cards = []domain.RequestPlanCard{}
	}
	for i := range plan.Cards {
		if plan.Cards[i].DependsOn == nil {
			plan.Cards[i].DependsOn = []string{}
		}
	}
	return plan, nil
}

func (t *requestTx) readLatestRequestPlan() (domain.RequestPlanView, error) {
	rows, err := t.tx.QueryContext(t.ctx,
		`SELECT record FROM request_plan_versions
 WHERE request_id=?
 ORDER BY version DESC
 LIMIT 2`,
		t.RequestID)
	if err != nil {
		return domain.RequestPlanView{}, err
	}
	defer func() { _ = rows.Close() }()
	var versions []domain.RequestPlanVersion
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return domain.RequestPlanView{}, err
		}
		plan, err := decodePlanVersion(raw)
		if err != nil {
			return domain.RequestPlanView{}, err
		}
		versions = append(versions, plan)
	}
	if err := rows.Err(); err != nil {
		return domain.RequestPlanView{}, err
	}
	return buildRequestPlanView(t.RequestID, versions), nil
}

func (t *requestTx) readSpecificRequestPlan(version int64) (domain.RequestPlanView, error) {
	rows, err := t.tx.QueryContext(t.ctx,
		`SELECT version, record FROM request_plan_versions
 WHERE request_id=? AND version IN (?, ?)
 ORDER BY version DESC`,
		t.RequestID, version, version-1)
	if err != nil {
		return domain.RequestPlanView{}, err
	}
	defer func() { _ = rows.Close() }()
	var versions []domain.RequestPlanVersion
	var foundRequested bool
	for rows.Next() {
		var rowVersion int64
		var raw []byte
		if err := rows.Scan(&rowVersion, &raw); err != nil {
			return domain.RequestPlanView{}, err
		}
		plan, err := decodePlanVersion(raw)
		if err != nil {
			return domain.RequestPlanView{}, err
		}
		if rowVersion == version {
			foundRequested = true
		}
		versions = append(versions, plan)
	}
	if err := rows.Err(); err != nil {
		return domain.RequestPlanView{}, err
	}
	if !foundRequested {
		return domain.RequestPlanView{}, &domain.Error{Code: "not_found", Message: "request plan version not found"}
	}
	return buildRequestPlanView(t.RequestID, versions), nil
}

func buildRequestPlanView(requestID string, descVersions []domain.RequestPlanVersion) domain.RequestPlanView {
	view := domain.RequestPlanView{RequestID: requestID}
	if len(descVersions) == 0 {
		return view
	}
	curr := descVersions[0]
	view.Current = &curr
	if len(descVersions) > 1 {
		prev := descVersions[1]
		view.Previous = &prev
		diff := domain.DiffRequestPlans(prev, curr)
		view.Diff = &diff
	}
	return view
}
