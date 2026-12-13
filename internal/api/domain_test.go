package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func fixture(t *testing.T) (*store.Store, http.Handler) {
	t.Helper()
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, New(t.Context(), s)
}

func request(t *testing.T, h http.Handler, method, path, body, key string, status int) []byte {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewBufferString(body))
	r.Header.Set("Idempotency-Key", key)
	r.Header.Set("Content-Type", "application/json")
	original := r.Clone(r.Context())
	original.Body = io.NopCloser(bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, status, w.Body)
	}
	checkContract(t, original, w)
	return w.Body.Bytes()
}

func TestManualWorkflow(t *testing.T) {
	s, h := fixture(t)
	body, _ := json.Marshal(map[string]any{"name": "Проект", "root_path": t.TempDir()})
	key := uuid.NewV4().String()
	pbody := request(t, h, "POST", "/v1/projects", string(body), key, 201)
	if !bytes.Equal(pbody, request(t, h, "POST", "/v1/projects", string(body), key, 201)) {
		t.Fatal("receipt changed")
	}
	var p struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(pbody, &p)
	request(t, h, "POST", "/v1/projects", `{}`, key, 409)
	tdata := request(t, h, "POST", "/v1/projects/"+p.ID+"/tasks", `{"title":"Task"}`, uuid.NewV4().String(), 201)
	var task struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(tdata, &task)
	request(t, h, "PATCH", "/v1/tasks/"+task.ID, `{"title":"Edited","expected_version":1}`, uuid.NewV4().String(), 200)
	request(t, h, "PATCH", "/v1/tasks/"+task.ID, `{"title":"Stale","expected_version":1}`, uuid.NewV4().String(), 409)
	q := `/v1/projects/` + p.ID + `/queue`
	request(t, h, "PUT", q, `{"task_ids":["`+task.ID+`"],"expected_queue_version":1}`, uuid.NewV4().String(), 200)
	request(t, h, "POST", "/v1/tasks/"+task.ID+"/transition", `{"state":"in_progress","expected_version":3,"expected_queue_version":2}`, uuid.NewV4().String(), 200)
	request(t, h, "POST", "/v1/tasks/"+task.ID+"/transition", `{"state":"done","expected_version":4}`, uuid.NewV4().String(), 200)
	request(t, h, "PATCH", "/v1/projects/"+p.ID, `{"archived":true,"expected_version":1}`, uuid.NewV4().String(), 200)
	request(t, h, "POST", "/v1/projects/"+p.ID+"/tasks", `{"title":"Denied"}`, uuid.NewV4().String(), 409)
	snap, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.EventSeq != 7 {
		t.Fatalf("seq %d", snap.EventSeq)
	}
	request(t, h, "GET", "/v1/snapshot", "", "", 200)
	request(t, h, "GET", "/v1/events?instance_id="+snap.InstanceID+"&after=0&limit=1", "", "", 200)
	request(t, h, "GET", "/v1/events?instance_id="+uuid.NewV4().String()+"&after=0", "", "", 409)
	request(t, h, "GET", "/v1/events?instance_id="+snap.InstanceID+"&after=999", "", "", 409)
}

func TestInvalidMutations(t *testing.T) {
	_, h := fixture(t)
	for _, body := range []string{``, `null`, `[]`, `{`, `{} {}`, `{"name":"x","root_path":"/","extra":1}`, `{"name":null,"root_path":"/"}`, `{"name":"x","name":"y","root_path":"/"}`} {
		t.Run(body, func(t *testing.T) { request(t, h, "POST", "/v1/projects", body, uuid.NewV4().String(), 400) })
	}
	request(t, h, "POST", "/v1/projects", `{"name":"x","root_path":"/"}`, "", 400)
	request(t, h, "PATCH", "/v1/tasks/"+uuid.NewV4().String(), `{"title":"x"}`, uuid.NewV4().String(), 400)
	request(t, h, "PUT", "/v1/projects/"+uuid.NewV4().String()+"/queue", `{"expected_queue_version":1}`, uuid.NewV4().String(), 400)
	request(t, h, "GET", "/v1/events?after=-1", "", "", 400)
}

func TestProjectReviewModeHTTPAndSnapshot(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h := New(t.Context(), s)

	p1Raw := request(t, h, "POST", "/v1/projects", mustMarshalString(t, map[string]any{"name": "Default", "root_path": t.TempDir()}), uuid.NewV4().String(), 201)
	if !strings.Contains(string(p1Raw), `"review_mode":"coordinator"`) {
		t.Fatalf("expected explicit coordinator review_mode on create: %s", p1Raw)
	}
	p1 := decodeJSON[domain.Project](t, p1Raw)
	if p1.ReviewMode != domain.ReviewModeCoordinator {
		t.Fatalf("unexpected p1 review_mode: %+v", p1)
	}

	p2Raw := request(t, h, "POST", "/v1/projects", mustMarshalString(t, map[string]any{"name": "Revmux", "root_path": t.TempDir(), "review_mode": "revmux"}), uuid.NewV4().String(), 201)
	p2 := decodeJSON[domain.Project](t, p2Raw)
	if p2.ReviewMode != domain.ReviewModeRevmux {
		t.Fatalf("unexpected p2 review_mode: %+v", p2)
	}
	request(t, h, "POST", "/v1/projects", mustMarshalString(t, map[string]any{"name": "Bad", "root_path": t.TempDir(), "review_mode": "manual"}), uuid.NewV4().String(), 400)

	noop := decodeJSON[domain.Project](t, request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"review_mode":"coordinator","expected_version":1}`, uuid.NewV4().String(), 200))
	if noop.Version != 1 || noop.ReviewMode != domain.ReviewModeCoordinator {
		t.Fatalf("expected no-op version 1 coordinator, got %+v", noop)
	}
	upgraded := decodeJSON[domain.Project](t, request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"review_mode":"revmux","expected_version":1}`, uuid.NewV4().String(), 200))
	if upgraded.Version != 2 || upgraded.ReviewMode != domain.ReviewModeRevmux {
		t.Fatalf("expected upgraded v2 revmux, got %+v", upgraded)
	}
	request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"review_mode":"bad","expected_version":2}`, uuid.NewV4().String(), 400)
	request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"archived":true,"expected_version":2}`, uuid.NewV4().String(), 200)
	request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"review_mode":"coordinator","expected_version":3}`, uuid.NewV4().String(), 409)
	request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"archived":false,"expected_version":3}`, uuid.NewV4().String(), 200)
	downgraded := decodeJSON[domain.Project](t, request(t, h, "PATCH", "/v1/projects/"+p1.ID, `{"review_mode":"coordinator","expected_version":4}`, uuid.NewV4().String(), 200))
	if downgraded.Version != 5 || downgraded.ReviewMode != domain.ReviewModeCoordinator {
		t.Fatalf("expected downgraded v5 coordinator, got %+v", downgraded)
	}

	snap := decodeJSON[snapshotDTO](t, request(t, h, "GET", "/v1/snapshot", "", "", 200))
	if len(snap.Projects) != 2 {
		t.Fatalf("unexpected project count: %d", len(snap.Projects))
	}
	modes := map[string]domain.ReviewMode{}
	for _, p := range snap.Projects {
		modes[p.ID] = p.ReviewMode
	}
	if modes[p1.ID] != domain.ReviewModeCoordinator || modes[p2.ID] != domain.ReviewModeRevmux {
		t.Fatalf("snapshot review modes mismatch: %+v", modes)
	}
	assertPreV13ProjectReceiptReplay(t, s, h, dbPath)
}

func assertPreV13ProjectReceiptReplay(t *testing.T, s *store.Store, h http.Handler, dbPath string) {
	t.Helper()
	// Simulate byte-exact replay of a pre-v13 ProjectReceipt omitting review_mode.
	legacyKey := uuid.NewV4().String()
	legacyBody := mustMarshalString(t, map[string]any{"name": "LegacyReceipt", "root_path": t.TempDir()})
	legacyCreated := request(t, h, "POST", "/v1/projects", legacyBody, legacyKey, 201)
	var legacyMap map[string]any
	if err := json.Unmarshal(legacyCreated, &legacyMap); err != nil {
		t.Fatal(err)
	}
	delete(legacyMap, "review_mode")
	stripped, err := json.Marshal(legacyMap)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE mutation_receipts SET body=? WHERE key=?", stripped, legacyKey); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	replayed := request(t, New(t.Context(), reopened), "POST", "/v1/projects", legacyBody, legacyKey, 201)
	if !bytes.Equal(replayed, stripped) {
		t.Fatalf("expected byte-exact pre-v13 receipt replay, got %s", replayed)
	}
}

func mustMarshalString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func decodeJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}
