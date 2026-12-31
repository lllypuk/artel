package api

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestAPIBoundaries(t *testing.T) {
	s, h := fixture(t)
	p := eventProject(t, s)
	project := "/v1/projects/" + p
	request(t, h, "PATCH", project, `{"expected_version":1}`, uuid.NewV4().String(), 200)
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snap.EventSeq != 1 {
		t.Fatal("no-op emitted events")
	}
	request(t, h, "PATCH", "/v1/projects/"+uuid.NewV4().String(), `{"name":"Missing","expected_version":1}`, uuid.NewV4().String(), 404)
	for _, body := range []string{`{"name":"` + strings.Repeat("я", 121) + `","expected_version":1}`, `{"description":"` + strings.Repeat("x", 16385) + `","expected_version":1}`} {
		request(t, h, "PATCH", project, body, uuid.NewV4().String(), 400)
	}
	request(t, h, "PATCH", project, `{"description":"`+strings.Repeat("x", MaxBody)+`","expected_version":1}`, uuid.NewV4().String(), 413)
}

func TestOversizedRealSnapshot(t *testing.T) {
	s, h := fixture(t)
	p := eventProject(t, s)
	// Seed legal-sized project records in one store transaction exceeding MaxSnapshot (32 MiB).
	_, err := s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "fixture", Path: "fixture", Hash: "fixture"}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		desc := strings.Repeat("x", 16384)
		for i := range 2100 {
			id := uuid.NewV4().String()
			snap.Projects = append(snap.Projects, domain.Project{
				ID: id, Name: "Large fixture", RootPath: "/oversized/" + id, Description: desc,
				ReviewMode: domain.ReviewModeCoordinator, Version: 1, QueueVersion: 1, CreatedAt: now, UpdatedAt: now,
			})
			_ = i
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "fixture", ProjectID: p, Source: "owner_manual", Timestamp: now, Changes: []store.Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request(t, h, "GET", "/v1/snapshot", "", "", 413)
}

func TestInternalErrorsAreSanitized(t *testing.T) {
	s, h := fixture(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	body := request(t, h, "GET", "/v1/snapshot", "", "", 500)
	if strings.Contains(string(body), "sql") || strings.Contains(string(body), "sqlite") {
		t.Fatal("internal detail leaked")
	}
	w := httptest.NewRecorder()
	publicError(w, domain.Invalid("safe"))
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}
