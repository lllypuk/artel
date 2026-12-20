package acp

import (
	"encoding/json"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	maxActivityCalls       = 1024
	maxActivityCallIDBytes = 256
)

type promptActivity struct {
	emit func(domain.ACPActivity)
	// A zero value marks an ambiguous ID and still occupies its cache entry.
	calls map[string]domain.ACPActivity
}

type activityUpdate struct {
	Type   string `json:"sessionUpdate"`
	ID     string `json:"toolCallId"`
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

func activityChildContext(ctx strictJSONContext, key string) strictJSONContext {
	switch ctx {
	case jsonCtxActivityFrame:
		if key == "params" {
			return jsonCtxActivityParams
		}
	case jsonCtxActivityParams:
		switch key {
		case "update":
			return jsonCtxActivityUpdate
		case "sessionId":
			return jsonCtxNonEmptyString
		}
	case jsonCtxActivityUpdate:
		switch key {
		case "sessionUpdate", "toolCallId", "kind", "status":
			return jsonCtxNonEmptyString
		}
	}
	return jsonCtxAny
}

func (a *promptActivity) observe(raw, params json.RawMessage, sessionID string) {
	var p struct {
		SessionID string         `json:"sessionId"`
		Update    activityUpdate `json:"update"`
	}
	if json.Unmarshal(params, &p) != nil || p.SessionID == "" || p.SessionID != sessionID {
		return
	}
	next, ok := a.next(p.Update)
	if !ok || !validStrictFrameJSON(raw, jsonCtxActivityFrame) {
		return
	}
	a.calls[p.Update.ID] = next
	if next.Status != "" {
		a.emit(next)
	}
}

func (a *promptActivity) next(u activityUpdate) (domain.ACPActivity, bool) {
	if u.ID == "" || len(u.ID) > maxActivityCallIDBytes {
		return domain.ACPActivity{}, false
	}
	before, known := a.calls[u.ID]
	if known && before.Kind == "" {
		return domain.ACPActivity{}, false
	}
	next := domain.ACPActivity{Kind: u.Kind, Status: u.Status}
	switch u.Type {
	case "tool_call":
		if known && before.Kind == next.Kind || !known && len(a.calls) == maxActivityCalls {
			return domain.ACPActivity{}, false
		}
		if !next.Valid() && (next.Status != "" || !next.ValidKind()) {
			return domain.ACPActivity{}, false
		}
		if known {
			return domain.ACPActivity{}, true
		}
		return next, true
	case "tool_call_update":
		if !known || (u.Kind != "" && u.Kind != before.Kind) || !advancesActivity(before.Status, u.Status) {
			return domain.ACPActivity{}, false
		}
		next.Kind = before.Kind
	default:
		return domain.ACPActivity{}, false
	}
	return next, next.Valid()
}

func advancesActivity(before, after string) bool {
	return before != after && (before == "" || before == "pending" || (before == "in_progress" && after != "pending"))
}
