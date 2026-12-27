package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Open through the normal upgrade path after populating the historical v8
// tables. In particular there is no acp_request_queue when these rows are written.
func newV8Board(t *testing.T) (workBoard, func() workBoard) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v8.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{v1Schema, observerSchema, deliverySchema, questionsSchema, resultsSchema, currentReviewsSchema, requestsSchema, acpSchema} {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{db: db}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	project, _ := seedAt(t, s, t.TempDir())
	old := workBoard{t, s, project.ID}
	t.Cleanup(func() { _ = db.Close() })
	return old, func() workBoard {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		s, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return workBoard{t, s, old.project}
	}
}

func TestACPV8MigrationContinuesProjectRotation(t *testing.T) {
	a1, a2, b1 := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	old, upgrade := newV8Board(t)
	old.sql(`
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
	b := upgrade()
	// A1 has handed off and is waiting. B1 became ready during A1.
	for _, next := range []struct{ request, card string }{{"B", b1}, {"A", a2}} {
		a := b.start(next.request, next.card)
		b.act(next.request, next.card, "", "message", RequestInput{Recipient: "owner", Text: "waiting for input"})
		b.end(a)
	}
	b.idle() // Neither the consumed A1 message nor the blocked dependency is fresh work.
}

func (b workBoard) sql(query string, args ...any) {
	b.Helper()
	if _, err := b.db.ExecContext(b.Context(), query, args...); err != nil {
		b.Fatal(err)
	}
}

// Use the shared v8/v9 request mutator and receipt writer on the original v8
// schema. The scheduler counters at each checkpoint are the v8 values: a
// developer submission incremented wake, a claim consumed all current wakes,
// and completing a card while another was unfinished did not increment wake.
func (b workBoard) legacyAction(r, actor, card, action string, in RequestInput) string {
	b.Helper()
	tx, err := b.db.BeginTx(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	target := RequestTarget{RequestID: r, Actor: actor, CardID: card, Action: action}
	// A tied clock across all actions forces the migration to use transaction order.
	t := requestTx{ctx: b.Context(), tx: tx, RequestTarget: target, now: "2026-11-17T00:00:00Z", skipFlow: true}
	if err := t.authorize(); err != nil {
		b.Fatal(err)
	}
	value, err := t.mutate(in)
	if err != nil {
		b.Fatal(err)
	}
	body, err := json.Marshal(value)
	if err != nil {
		b.Fatal(err)
	}
	m := Mutation{Key: uuid.NewV4().String(), Method: "ACP", Path: action, Hash: observerHash(struct {
		Target RequestTarget
		Input  RequestInput
	}{target, in})}
	if err := resultReceipt(b.Context(), tx, m, Result{Status: 200, Body: body}); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	var out struct{ ID string }
	if err := json.Unmarshal(body, &out); err != nil {
		b.Fatal(err)
	}
	return out.ID
}

type v8Review struct {
	workBoard
	request, first, second string
}

func legacyReviews(b workBoard, laterReview bool, beforeDone func(v8Review)) v8Review {
	b.Helper()
	r := b.legacyAction("", "owner", "", "create", RequestInput{ProjectID: b.project, Goal: "review both changes"})
	b.sql(`UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?`, r)
	b.legacyAction(r, "coordinator", "", "start", RequestInput{})
	add := func(title string) string {
		return b.legacyAction(r, "coordinator", "", "add-card", RequestInput{Title: title})
	}
	v := v8Review{b, r, add("first"), add("second")}
	submit := func(card string) {
		b.legacyAction(r, card, card, "move", RequestInput{ExpectedVersion: 1, State: "development"})
		b.legacyAction(r, card, card, "move", RequestInput{ExpectedVersion: 2, State: "review", Revision: strings.Repeat("a", 40)})
	}
	submit(v.first)
	if !laterReview {
		submit(v.second)
	}
	if beforeDone != nil {
		beforeDone(v)
	}
	b.legacyAction(r, "coordinator", v.first, "move", RequestInput{ExpectedVersion: 3, State: "done", Reason: "verified first revision"})
	if laterReview {
		submit(v.second)
	}
	b.sql(`INSERT INTO acp_assignments(request_id,participant,wake,consumed,claim_wake) VALUES
	 (?, 'coordinator',3,3,3),(?, ?,1,1,1),(?, ?,1,1,1)`, r, r, v.first, r, v.second)
	b.sql("INSERT OR REPLACE INTO acp_cursors SELECT project_id,rowid FROM work_requests WHERE id=?", r)
	return v
}

func (v v8Review) message(actor, recipient string) {
	v.Helper()
	v.legacyAction(v.request, actor, "", "message", RequestInput{Recipient: recipient, Text: "status update requested"})
	v.sql(`UPDATE acp_assignments SET directed=wake+1,wake=wake+1 WHERE request_id=? AND participant=?`, v.request, recipient)
}

func (v v8Review) checkAssignment(b workBoard, wake, wantConsumed int, phase, claim string) {
	v.Helper()
	var gotWake, consumed int
	var gotPhase, gotClaim string
	if err := b.db.QueryRowContext(b.Context(), `SELECT wake,consumed,phase,claim FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, v.request).
		Scan(&gotWake, &consumed, &gotPhase, &gotClaim); err != nil {
		v.Fatal(err)
	}
	if gotWake != wake || consumed != wantConsumed || gotPhase != phase || gotClaim != claim {
		v.Fatalf("coordinator wake=%d consumed=%d phase=%q claim=%q", gotWake, consumed, gotPhase, gotClaim)
	}
}

func (v v8Review) finishReview(b workBoard) {
	v.Helper()
	a := b.start(v.request, "coordinator")
	b.act(v.request, "coordinator", v.second, "move", RequestInput{ExpectedVersion: 3, State: "done", Reason: "verified second revision"})
	b.end(a)
}

func TestACPV8MigrationRecoversCompletionAcrossArchive(t *testing.T) {
	old, upgrade := newV8Board(t)
	v := legacyReviews(old, false, nil)
	claim := uuid.NewV4().String()
	old.sql("UPDATE acp_assignments SET phase='running',handed_off=2,claim=? WHERE participant='coordinator'", claim)
	archiveProject(t, old.Store, old.project, true)
	b := upgrade()
	v.checkAssignment(b, 4, 3, "running", claim)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.checkAssignment(b, 4, 3, "idle", "")
	b.idle()
	archiveProject(t, b.Store, b.project, false)
	v.finishReview(b)
}

func TestACPV8MigrationKeepsIndependentDeveloperConversation(t *testing.T) {
	for _, replied := range []bool{false, true} {
		t.Run(map[bool]string{false: "pending inquiry", true: "developer replied to owner"}[replied], func(t *testing.T) {
			old, upgrade := newV8Board(t)
			v := legacyReviews(old, false, nil)
			v.message("owner", v.second)
			if replied {
				old.sql("UPDATE acp_assignments SET claim_wake=wake,consumed=wake WHERE participant=?", v.second)
				v.message(v.second, "owner")
			}
			b := upgrade()
			v.checkAssignment(b, 4, 3, "idle", "")
			a := b.start(v.request, "coordinator")
			b.act(v.request, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "confirmed review status"})
			b.end(a)
			if !replied {
				d := b.start(v.request, v.second)
				b.act(v.request, v.second, "", "message", RequestInput{Recipient: "owner", Text: "candidate unchanged"})
				b.end(d)
			}
			b.idle()
		})
	}
}

func TestACPV8MigrationRespectsLaterCoordinatorHandoff(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		laterReview, toOwner bool
	}{
		{"older completion then owner question", true, true},
		{"submitted together then owner question", false, true},
		{"submitted together then correction request", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old, upgrade := newV8Board(t)
			v := legacyReviews(old, tc.laterReview, nil)
			recipient := v.second
			if tc.toOwner {
				recipient = "owner"
			}
			v.message("coordinator", recipient)
			// A different request in this project has its own later completion.
			other := legacyReviews(old, false, nil)
			b := upgrade()
			v.checkAssignment(b, 3, 3, "idle", "")
			other.checkAssignment(b, 4, 3, "idle", "")
			if !tc.toOwner {
				d := b.start(v.request, v.second)
				b.act(v.request, v.second, "", "message", RequestInput{Recipient: "owner", Text: "correction in progress"})
				b.end(d)
			}
			a := b.start(other.request, "coordinator")
			b.act(other.request, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "waiting on details"})
			b.end(a)
			b.idle()
			b.act(v.request, recipient, "", "message", RequestInput{Recipient: "coordinator", Text: "verified answer"})
			v.finishReview(b)
		})
	}
}

func TestACPV8MigrationPreservesWakeBehindBlockAndDecision(t *testing.T) {
	old, upgrade := newV8Board(t)
	v := legacyReviews(old, false, nil)
	id := old.legacyAction(v.request, "coordinator", "", "ask", RequestInput{Question: "which option?", Scope: "project", Options: []string{"A", "B"}, Recommendation: "A"})
	v.message("owner", v.second)
	claim := uuid.NewV4().String()
	old.sql("UPDATE acp_assignments SET phase='running',claim=?,claim_wake=wake,consumed=wake WHERE participant=?", claim, v.second)
	if err := old.FinishACP(t.Context(), &ACPAssignment{RequestID: v.request, Participant: v.second, Claim: claim}, unknownACP); err != nil {
		t.Fatal(err)
	}
	b := upgrade()
	v.checkAssignment(b, 4, 3, "idle", "")
	b.idle()
	b.act(v.request, "owner", "", "message", RequestInput{Recipient: v.second, Text: "inspected the candidate; answer my question"})
	d := b.start(v.request, v.second)
	b.act(v.request, v.second, "", "message", RequestInput{Recipient: "owner", Text: "candidate confirmed"})
	b.end(d)
	b.idle()
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: v.request, Actor: "owner", DecisionID: id, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "A"}); err != nil {
		t.Fatal(err)
	}
	v.finishReview(b)
}

func TestACPV8MigrationReportsAmbiguousReview(t *testing.T) {
	old, upgrade := newV8Board(t)
	// V8 has no card link on an owner question. Completing the first card
	// afterwards does not tell us which question was resolved.
	v := legacyReviews(old, false, func(v v8Review) { v.message("coordinator", "owner") })
	b := upgrade()
	v.checkAssignment(b, 3, 3, "idle", "")
	b.idle()
	v.checkDiagnostic(b)
	b.act(v.request, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "review the second candidate; verified first is done"})
	v.finishReview(b)
}

func (v v8Review) checkDiagnostic(b workBoard) {
	v.Helper()
	page, err := b.ReadRequest(v.Context(), RequestTarget{RequestID: v.request, Actor: "owner", Action: "channel"}, RequestQuery{})
	if err != nil {
		v.Fatal(err)
	}
	items := page.(RequestPage).Items
	if len(items) == 0 {
		v.Fatal("missing upgrade diagnostic")
	}
	var note struct{ Author, Recipient, Text string }
	if err := json.Unmarshal(items[len(items)-1], &note); err != nil || note.Author != "arteld" || note.Recipient != "owner" || !strings.Contains(note.Text, "message the coordinator") {
		v.Fatalf("missing owner recovery instruction: %+v %v", note, err)
	}
}

func TestACPV8MigrationLeavesUncertainRunningTurnToRecovery(t *testing.T) {
	old, upgrade := newV8Board(t)
	v := legacyReviews(old, false, nil)
	v.message("owner", "coordinator")
	claim := uuid.NewV4().String()
	old.sql("UPDATE acp_assignments SET phase='running',consumed=wake,claim_wake=wake,claim=? WHERE participant='coordinator'", claim)
	v.message("coordinator", "owner")
	old.sql("UPDATE acp_assignments SET handed_off=1 WHERE participant='coordinator'")
	b := upgrade()
	v.checkAssignment(b, 4, 4, "running", claim)
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	v.checkAssignment(b, 4, 4, "blocked", "")
	b.idle()
	b.act(v.request, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "inspected the interrupted turn; continue review"})
	v.finishReview(b)
}

func TestACPV8MigrationHandoffWithSeveralReviews(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "delegated before completion", true: "delegated after completion"}[late], func(t *testing.T) {
			old, upgrade := newV8Board(t)
			var third string
			v := legacyReviews(old, false, func(v v8Review) {
				third = old.legacyAction(v.request, "coordinator", "", "add-card", RequestInput{Title: "third"})
				old.legacyAction(v.request, third, third, "move", RequestInput{ExpectedVersion: 1, State: "development"})
				old.legacyAction(v.request, third, third, "move", RequestInput{ExpectedVersion: 2, State: "review", Revision: strings.Repeat("c", 40)})
				old.sql("INSERT INTO acp_assignments(request_id,participant,wake,consumed,claim_wake) VALUES(?,?,1,1,1)", v.request, third)
				if !late {
					v.message("coordinator", third)
				}
			})
			old.sql("UPDATE acp_assignments SET wake=4,consumed=4,claim_wake=4 WHERE participant='coordinator'")
			if late {
				v.message("coordinator", third)
			}
			b := upgrade()
			if !late {
				v.checkAssignment(b, 5, 4, "idle", "")
				// The outstanding second review survived the earlier delegation of the third.
				v.finishReview(b)
				return
			}
			// The coordinator's latest handoff went to the third developer. The
			// channel gives no evidence that it concerns the second review.
			v.checkAssignment(b, 4, 4, "idle", "")
			v.checkDiagnostic(b)
			d := b.start(v.request, third)
			b.act(v.request, third, "", "message", RequestInput{Recipient: "coordinator", Text: "reply to coordinator"})
			b.end(d)
			v.finishReview(b)
		})
	}
}

func TestACPV8MigrationAvoidsAssumingDeveloperAcknowledgment(t *testing.T) {
	old, upgrade := newV8Board(t)
	v := legacyReviews(old, false, func(v v8Review) {
		v.message("coordinator", v.second)
		v.message(v.second, "coordinator")
	})
	// The second developer consumed the question and sent an addressed
	// message. A coordinator prompt consumed that fourth wake and finished
	// the first card. V8 never recorded which question the message answered.
	old.sql("UPDATE acp_assignments SET directed=2,wake=2,consumed=2,claim_wake=2 WHERE participant=?", v.second)
	old.sql("UPDATE acp_assignments SET directed=4,wake=4,consumed=4,claim_wake=4 WHERE participant='coordinator'")
	b := upgrade()
	v.checkAssignment(b, 4, 4, "idle", "")
	v.checkDiagnostic(b)
	b.idle()
	b.act(v.request, "owner", "", "message", RequestInput{Recipient: "coordinator", Text: "the developer clarified the second revision; review it"})
	v.finishReview(b)
}

// Observable failure: old schema migrations could fail once v38 tables exist
// in a historical fixture, or historical v8 receipts could be retroactively
// linked or fail to replay after the upgrade.
func TestHandoffRecoveryV8MigrationLeavesHistoricalRowsWithoutV38Links(t *testing.T) {
	old, upgrade := newV8Board(t)
	r := old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: old.project, Goal: "v8 historical request"})
	key := uuid.NewV4().String()
	in := RequestInput{ProjectID: old.project, Goal: "v8 replayable request"}
	old.sql(`INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'ACP','create',?,200,?)`,
		key, observerHash(struct {
			Target RequestTarget
			Input  RequestInput
		}{RequestTarget{Action: "create", Actor: domain.RequestOwner}, in}), `{"id":"legacy"}`)
	b := upgrade()
	var ver int
	if err := b.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("v8 upgrade version=%d want %d err=%v", ver, schemaVersion, err)
	}
	for _, table := range []string{"acp_claim_receipts", "acp_turn_starts", "acp_handoff_fact_messages"} {
		if n := handoffCount(t, b.Store, "SELECT count(*) FROM "+table); n != 0 {
			t.Fatalf("v8 upgrade backfilled %s rows=%d", table, n)
		}
	}
	replay, err := b.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, key, in)
	if err != nil || string(replay.Body) != `{"id":"legacy"}` {
		t.Fatalf("v8 receipt replay failed: err=%v body=%s", err, replay.Body)
	}
	if n := handoffCount(t, b.Store, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", key); n != 0 {
		t.Fatalf("v8 replay created v38 link=%d", n)
	}
	if r == "" {
		t.Fatal("missing historical request")
	}
}
