package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/store"
)

func TestKanbanAndOverviewClosedFilterContractAndValidation(t *testing.T) {
	_, raw := fixture(t)
	pBody, _ := json.Marshal(map[string]any{"name": "ClosedFilterProj", "root_path": t.TempDir()})
	_ = request(t, raw, http.MethodPost, "/v1/projects", string(pBody), uuid.NewV4().String(), http.StatusCreated)

	for _, valid := range []string{
		"/v1/kanban/tasks",
		"/v1/kanban/tasks?closed=recent",
		"/v1/kanban/tasks?closed=all",
		"/v1/overview",
		"/v1/overview?closed=recent",
		"/v1/overview?closed=all",
	} {
		request(t, raw, http.MethodGet, valid, "", "", http.StatusOK)
	}

	for _, bad := range []string{
		"/v1/kanban/tasks?closed=7d",
		"/v1/kanban/tasks?closed=RECENT",
		"/v1/kanban/tasks?closed=true",
		"/v1/overview?closed=7d",
		"/v1/overview?closed=all&closed=recent",
	} {
		body := request(t, raw, http.MethodGet, bad, "", "", http.StatusBadRequest)
		if errMap := decodeRawErrorMap(t, body); errMap["code"] != "invalid_request" {
			t.Fatalf("%s: expected invalid_request, got %s", bad, body)
		}
	}

	// Verify closed=recent vs closed=all on empty project returns valid schemas.
	kbBody := request(t, raw, http.MethodGet, "/v1/kanban/tasks?closed=recent", "", "", http.StatusOK)
	var kb store.KanbanTasksReport
	if err := json.Unmarshal(kbBody, &kb); err != nil {
		t.Fatal(err)
	}
}
