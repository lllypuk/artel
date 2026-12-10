package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// Open through the normal upgrade path after populating the historical v8
// tables. In particular there is no acp_request_queue when these rows are written.
func upgradeV8Board(t *testing.T, data string, args ...any) workBoard {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v8.sqlite")
	snapshot, _, _ := populatedV1(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{observerSchema, deliverySchema, questionsSchema, resultsSchema, currentReviewsSchema, requestsSchema, acpSchema} {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), data, args...); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return workBoard{t, s, snapshot.Projects[0].ID}
}

func TestACPV8MigrationContinuesProjectRotation(t *testing.T) {
	a1, a2, b1 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	b := upgradeV8Board(t, `
INSERT INTO work_requests SELECT 'A',id,json_object('id','A','project_id',id,'state','in_progress') FROM projects;
INSERT INTO work_requests SELECT 'B',id,json_object('id','B','project_id',id,'state','in_progress') FROM projects;
INSERT INTO request_cards VALUES
 (?1,'A','{"state":"development"}'),
 ('dependent','A',json_object('state','planned','depends_on',json_array(?2))),
 (?2,'A','{"state":"planned"}'),
 (?3,'B','{"state":"planned"}');
INSERT INTO acp_assignments(request_id,participant,wake,consumed,directed) VALUES
 ('A','coordinator',1,1,0), ('B','coordinator',1,1,0),
 ('A',?1,3,3,3), ('A','dependent',1,0,0), ('A',?2,1,0,0), ('B',?3,1,0,0);
INSERT INTO acp_cursors SELECT project_id,rowid FROM work_requests WHERE id='A';`, a1, a2, b1)
	// A1 has handed off and is waiting. B1 became ready during A1.
	for _, next := range []struct{ request, card string }{{"B", b1}, {"A", a2}} {
		a := b.start(next.request, next.card)
		b.act(next.request, next.card, "", "message", RequestInput{Recipient: "owner", Text: "waiting for input"})
		b.end(a)
	}
	b.idle() // Neither the consumed A1 message nor the blocked dependency is fresh work.
}

func TestACPV8MigrationRestoresOnlyActionableReview(t *testing.T) {
	for _, tc := range []struct {
		name, change, phase, claim string
		wake                       int
	}{
		{name: "backlog", phase: "idle", wake: 4},
		{name: "pending owner choice", change: `INSERT INTO request_decisions VALUES('choice','R','{"choice":""}')`, phase: "idle", wake: 3},
		{name: "blocked developer", change: `UPDATE acp_assignments SET phase='blocked' WHERE participant='two'`, phase: "idle", wake: 3},
		{name: "already returned for correction", change: `UPDATE acp_assignments SET wake=2,directed=2 WHERE participant='two'`, phase: "idle", wake: 3},
		{name: "active coordinator", change: `UPDATE acp_assignments SET phase='running',claim='original' WHERE participant='coordinator'`, phase: "running", claim: "original", wake: 3},
		{name: "finished reviews", change: `UPDATE request_cards SET record='{"state":"done"}' WHERE id='two'`, phase: "idle", wake: 3},
		{name: "closed", change: `UPDATE work_requests SET record='{"state":"done"}'`, phase: "idle", wake: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := upgradeV8Board(t, `
INSERT INTO work_requests SELECT 'R',id,json_object('id','R','project_id',id,'state','in_progress') FROM projects;
INSERT INTO request_cards VALUES ('one','R','{"state":"done"}'),('two','R','{"state":"review"}');
INSERT INTO acp_assignments(request_id,participant,wake,consumed) VALUES
 ('R','coordinator',3,3),('R','one',1,1),('R','two',1,1);`+tc.change)
			var wake int
			var phase, claim string
			if err := b.db.QueryRowContext(t.Context(), "SELECT wake,phase,claim FROM acp_assignments WHERE participant='coordinator'").Scan(&wake, &phase, &claim); err != nil {
				t.Fatal(err)
			}
			if wake != tc.wake || phase != tc.phase || claim != tc.claim {
				t.Fatalf("migrated coordinator wake=%d phase=%q claim=%q", wake, phase, claim)
			}
			switch tc.name {
			case "backlog":
				a := b.start("R", "coordinator")
				b.act("R", "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "inspected remaining review"})
				b.end(a)
			case "already returned for correction":
				b.start("R", "two")
			}
			b.idle()
		})
	}
}
