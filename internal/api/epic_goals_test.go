package api

import (
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
)

func TestManagedGoalOwnerScope(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-epic-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	project, _, _ := gitEventProject(t, f.store)
	path := "/acp/v1/projects/" + project + "/epic-goals"
	goal := workDecode[domain.EpicGoal](t, f.call(f.owner, "POST", path, uuid.NewV4().String(), map[string]string{"brief": "live access"}, 200))
	path += "/" + goal.ID
	proposal := map[string]any{"expected_version": 0, "goal": "deny", "boundaries": []string{"local"},
		"criteria":       []domain.EpicGoalCriterion{{ID: "deny", Description: "old session", Required: true, Check: "request denied"}},
		"delivery_scope": []domain.EpicGoalDeliveryItem{{Key: "roles", Title: "roles", CriteriaIDs: []string{"deny"}}}}
	proposal["verified"] = true
	f.call(f.owner, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 400)
	delete(proposal, "verified")
	f.call(f.owner, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 200)
	key := uuid.NewV4().String()
	decision := map[string]any{"expected_version": 1, "decision": "approved"}
	approved := workDecode[domain.EpicGoalDecision](t, f.call(f.owner, "POST", path+"/decisions", key, decision, 200))
	id := approved.Requests[0].RequestID
	_, grant := claimRunningAPIGrant(t, &f, project, id, domain.Coordinator, "implementation")
	f.call(grant, "POST", path+"/decisions", key, decision, 401)
	f.call(grant, "POST", path+"/proposals", uuid.NewV4().String(), proposal, 401)
	f.call(grant, "GET", path, "", nil, 401)
	req := workDecode[domain.Request](t, f.call(grant, "GET", "/acp/v1/requests/"+id, "", nil, 200))
	if req.EpicWork == nil || req.EpicWork.Version != 1 || req.EpicWork.Criteria[0].Check != "request denied" {
		t.Fatal("effective conditions unavailable to participant")
	}
}
