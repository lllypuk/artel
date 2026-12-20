package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// Proposals and plan snapshots advance independently. A cursor names the
// last emitted entry in each stream, never the first omitted entry.
type epicCursor struct {
	version, plan int64
}

func (c epicCursor) String() string {
	return strconv.FormatInt(c.version, 10) + ":" + strconv.FormatInt(c.plan, 10)
}

func parseEpicCursor(raw string) (epicCursor, error) {
	if raw == "" {
		return epicCursor{}, nil
	}
	a, b, _ := strings.Cut(raw, ":")
	version, errV := strconv.ParseInt(a, 10, 64)
	plan, errP := strconv.ParseInt(b, 10, 64)
	c := epicCursor{version, plan}
	if errV != nil || errP != nil || version < 0 || plan < 0 || c.String() != raw {
		return epicCursor{}, domain.Invalid("invalid epic history cursor")
	}
	return c, nil
}

func loadEpicGoalViewTx(ctx context.Context, tx *sql.Tx, goal domain.EpicGoal, cursor epicCursor) (domain.EpicGoalView, error) {
	links, err := loadEpicGoalLinksTx(ctx, tx, goal.ID)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	latestResearch, err := loadLatestEpicResearchAttemptTx(ctx, tx, goal.ID)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	view := domain.EpicGoalView{
		Goal:      goal,
		Research:  latestResearch,
		Requests:  links,
		Versions:  []domain.EpicGoalVersion{},
		Decisions: []domain.EpicGoalDecision{},
	}
	morePlans, err := loadEpicPlanPage(ctx, tx, &view, &cursor)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	header, err := json.Marshal(view)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	moreVersions, err := loadEpicVersionsPage(ctx, tx, &view, &cursor, requestResponseBytes-len(header)-64)
	if err != nil {
		return domain.EpicGoalView{}, err
	}
	if morePlans || moreVersions {
		view.NextAfter = cursor.String()
	}
	return view, nil
}

func loadEpicPlanPage(ctx context.Context, tx *sql.Tx, view *domain.EpicGoalView, cursor *epicCursor) (bool, error) {
	const limit = 256
	rows, err := tx.QueryContext(ctx, `SELECT p.rowid,p.request_id,p.version,json_extract(p.record,'$.epic_goal_version')
 FROM epic_goal_requests l JOIN request_plan_versions p ON p.request_id=l.request_id
 WHERE l.goal_id=? AND p.rowid>? AND json_extract(p.record,'$.epic_goal_version') IS NOT NULL
 ORDER BY p.rowid LIMIT ?`, view.Goal.ID, cursor.plan, limit+1)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(view.Plans) == limit {
			return true, nil
		}
		var ref domain.EpicPlanRef
		if err := rows.Scan(&cursor.plan, &ref.RequestID, &ref.Version, &ref.GoalVersion); err != nil {
			return false, err
		}
		view.Plans = append(view.Plans, ref)
	}
	return false, rows.Err()
}

func loadEpicVersionsPage(ctx context.Context, tx *sql.Tx, view *domain.EpicGoalView, cursor *epicCursor, remaining int) (bool, error) {
	const limit = 100
	// Keep each immutable version and its decision together. The records are
	// stored as encoding/json output, including any escaped characters.
	rows, err := tx.QueryContext(ctx, `SELECT v.record,d.record FROM epic_goal_versions v
 LEFT JOIN epic_goal_decisions d ON d.goal_id=v.goal_id AND d.goal_version=v.version
 WHERE v.goal_id=? AND v.version>? ORDER BY v.version LIMIT ?`, view.Goal.ID, cursor.version, limit+1)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(view.Versions) == limit {
			return true, nil
		}
		var proposal, decision []byte
		if err := rows.Scan(&proposal, &decision); err != nil {
			return false, err
		}
		remaining -= len(proposal) + len(decision) + 2
		if remaining < 0 {
			if len(view.Versions) == 0 {
				return false, domain.Invalid("epic proposal exceeds page size")
			}
			return true, nil
		}
		var v domain.EpicGoalVersion
		if err := json.Unmarshal(proposal, &v); err != nil {
			return false, err
		}
		view.Versions = append(view.Versions, v)
		cursor.version = v.Version
		if decision != nil {
			var d domain.EpicGoalDecision
			if err := json.Unmarshal(decision, &d); err != nil {
				return false, err
			}
			view.Decisions = append(view.Decisions, d)
		}
	}
	return false, rows.Err()
}
