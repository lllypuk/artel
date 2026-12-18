package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type RequestEpicGoalInput struct {
	ProjectID string `json:"project_id"`
	Brief     string `json:"brief"`
	EpicKey   string `json:"epic_key,omitempty"`
}

// RequestEpicGoal records intent only. No ordinary request, assignment or
// implementation branch is created for the research phase.
func (s *Store) RequestEpicGoal(ctx context.Context, actor, key string, in RequestEpicGoalInput) (Result, error) {
	if err := domain.ValidateEpicGoalDecisionActor(actor); err != nil {
		return Result{}, err
	}
	if !observerUUID(key) || !observerUUID(in.ProjectID) || !validResultText(in.Brief, domain.EpicGoalMaxTextBytes, true) ||
		(in.EpicKey != "" && !domain.ValidEpicKey(in.EpicKey)) {
		return Result{}, domain.Invalid("invalid goal brief, project, epic key or idempotency key")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := epicGoalMutation("request", actor, "", key, in)
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	if err := writableProjectTx(ctx, tx, in.ProjectID); err != nil {
		return Result{}, err
	}
	g := domain.EpicGoal{ID: uuid.NewV4().String(), ProjectID: in.ProjectID, Brief: in.Brief, EpicKey: in.EpicKey, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	body, err := json.Marshal(g)
	if err != nil {
		return Result{}, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)", g.ID, g.ProjectID, g.EpicKey, g.CreatedAt, string(body)); err != nil {
		return Result{}, err
	}
	res := Result{Status: 200, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// EpicResearchTurn is supplied by the kernel that owns the isolated run.
// The verifier loads the checked artifact itself. No agent-supplied payload
// or assertion of success crosses this boundary.
type EpicResearchTurn struct {
	ProjectID, GoalID, TurnID, BaseSHA string
	ExpectedVersion                    int64
}
type EpicResearchVerifier interface {
	VerifiedProposal(context.Context, EpicResearchTurn) (EpicResearchTurn, ReviseEpicGoalVersionInput, error)
}

func (s *Store) AcceptEpicResearch(ctx context.Context, turn EpicResearchTurn, verifier EpicResearchVerifier) (Result, error) {
	if verifier == nil || !observerUUID(turn.ProjectID) || !observerUUID(turn.GoalID) || turn.ExpectedVersion < 0 || !observerUUID(turn.TurnID) || !validRevision(turn.BaseSHA) || strings.Trim(turn.BaseSHA, "0") == "" {
		return Result{}, domain.Conflict("verified isolated research required")
	}
	checked, in, err := verifier.VerifiedProposal(ctx, turn)
	if err != nil {
		return Result{}, err
	}
	if checked != turn || in.ProjectID != turn.ProjectID || in.ExpectedVersion != turn.ExpectedVersion {
		return Result{}, domain.Conflict("research turn mismatch")
	}
	return s.reviseEpicGoal(ctx, domain.Coordinator, turn.GoalID, turn.TurnID, in, &turn)
}

func suspendEpicItems(ctx context.Context, tx *sql.Tx, v domain.EpicGoalVersion) error {
	for _, key := range v.Diff.AffectedItems {
		for _, link := range v.Requests {
			if key != link.DeliveryItemKey {
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE work_requests SET record=json_set(record,'$.epic_work.version',0) WHERE id=?`, link.RequestID); err != nil {
				return err
			}
			if err := invalidateStalePendingReviewsForRequestTx(ctx, tx, link.RequestID, v.GoalID, v.Version, "epic item conditions changed", v.CreatedAt); err != nil {
				return err
			}
		}
	}
	return nil
}

func materializeEpicItems(ctx context.Context, tx *sql.Tx, g domain.EpicGoal, v domain.EpicGoalVersion, now string) ([]domain.EpicGoalRequestLink, error) {
	links, err := loadEpicGoalLinksTx(ctx, tx, g.ID)
	if err != nil {
		return nil, err
	}
	byKey := map[string]domain.EpicGoalRequestLink{}
	for _, link := range links {
		byKey[link.DeliveryItemKey] = link
	}
	for _, item := range v.DeliveryScope {
		link := byKey[item.Key]
		// Independent items retain their claim, submitted cards and accepted result.
		if link.GoalVersion > 0 {
			continue
		}
		t := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{Actor: domain.RequestOwner, Action: "create"}, now: now}
		if err := t.activateEpicItem(g, v, item, link.RequestID); err != nil {
			return nil, err
		}
	}
	return loadEpicGoalLinksTx(ctx, tx, g.ID)
}

func (t *requestTx) activateEpicItem(g domain.EpicGoal, v domain.EpicGoalVersion, item domain.EpicGoalDeliveryItem, id string) error {
	title := strings.TrimSpace(item.Title + "\n" + item.Summary)
	if id == "" {
		value, err := t.createRequest(RequestInput{ProjectID: g.ProjectID, Goal: title, EpicKey: g.EpicKey, DeliveryGoalID: g.ID})
		if err != nil {
			return err
		}
		id = value.(domain.Request).ID
		if _, err = linkRequestToEpicGoalTx(t.ctx, t.tx, g, v, EpicGoalRequestBinding{RequestID: id, DeliveryItemKey: item.Key}, t.now); err != nil {
			return err
		}
		if err = t.schedule(value); err != nil {
			return err
		}
	}
	body, err := json.Marshal(v.WorkFor(item))
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, `UPDATE work_requests SET record=json_set(record,'$.goal',?,'$.epic_work',json(?)) WHERE id=?`, title, string(body), id)
	return err
}

func epicPlanRefs(ctx context.Context, tx *sql.Tx, goalID string) ([]domain.EpicPlanRef, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.request_id,p.version,json_extract(p.record,'$.epic_goal_version')
 FROM epic_goal_requests l JOIN request_plan_versions p ON p.request_id=l.request_id
 WHERE l.goal_id=? AND json_extract(p.record,'$.epic_goal_version') IS NOT NULL ORDER BY p.request_id,p.version`, goalID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var refs []domain.EpicPlanRef
	for rows.Next() {
		var ref domain.EpicPlanRef
		if err := rows.Scan(&ref.RequestID, &ref.Version, &ref.GoalVersion); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}
