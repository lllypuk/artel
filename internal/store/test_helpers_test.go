package store

import (
	"database/sql"
	_ "embed"
	"encoding/json"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

//go:embed testdata/v1.sql
var v1Schema string

func populatedV1(t *testing.T, path string) (Snapshot, []Event, []byte) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(t.Context(), v1Schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	old := &Store{db: db}
	p, _ := seed(t, old)
	taskID := uuid.NewV4().String()
	taskRecord := `{"id":"` + taskID + `","project_id":"` + p.ID + `","title":"test","state":"queued","version":1}`
	if _, err := db.ExecContext(t.Context(), "INSERT INTO tasks(id,project_id,state,record) VALUES(?,?,'queued',?)", taskID, p.ID, taskRecord); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO queue_entries(project_id,position,task_id) VALUES(?,0,?)", p.ID, taskID); err != nil {
		t.Fatal(err)
	}
	snap, err := old.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	events, err := old.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	receipts := receiptDump(t, old)
	return snap, events, receipts
}

// legacyTaskQueueDump captures raw historical tasks and queue_entries rows via
// SQL so migration upgrade and rollback tests verify non-destructive
// preservation even though Snapshot no longer emits manual tasks/queues.
func legacyTaskQueueDump(t *testing.T, db *sql.DB) []byte {
	t.Helper()
	tasks := dumpTableRows(t, db, "SELECT id,project_id,state,record FROM tasks ORDER BY id")
	queue := dumpTableRows(t, db, "SELECT project_id,position,task_id FROM queue_entries ORDER BY project_id,position")
	var out []byte
	out = append(out, tasks...)
	out = append(out, '\n')
	out = append(out, queue...)
	return out
}

func seedAt(t *testing.T, s *Store, root string) (domain.Project, string) {
	t.Helper()
	p := domain.Project{ID: uuid.NewV4().String(), RootPath: root, Name: "test", Version: 1, QueueVersion: 1}
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		return Result{Status: 201, Body: []byte(`{}`)}, &Event{Action: "seed", ProjectID: p.ID, Timestamp: "2026-11-17T00:00:00Z", Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, ""
}

func archiveProject(t *testing.T, s *Store, projectID string, archived bool) {
	t.Helper()
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		for i := range snap.Projects {
			if snap.Projects[i].ID == projectID {
				snap.Projects[i].Archived = archived
			}
		}
		return Result{Status: 200, Body: []byte(`{}`)},
			&Event{Action: "project.edit", ProjectID: projectID, Timestamp: "2026-11-19T00:00:00Z", Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func countRows(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func receiptDump(t *testing.T, s *Store) []byte {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "SELECT key,method,path,payload_hash,status,body FROM mutation_receipts ORDER BY key")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var all []any
	for rows.Next() {
		var key, method, path, hash string
		var status int
		var body []byte
		if err := rows.Scan(&key, &method, &path, &hash, &status, &body); err != nil {
			t.Fatal(err)
		}
		all = append(all, []any{key, method, path, hash, status, body})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
