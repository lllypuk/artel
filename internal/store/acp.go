package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lllypuk/artel/internal/domain"
)

func migrateACP(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 8 {
		if _, err := tx.ExecContext(ctx, acpSchema); err != nil {
			return err
		}
	}
	if version < 9 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS acp_request_queue (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id), project_id TEXT NOT NULL REFERENCES projects(id),
 workspace TEXT NOT NULL, last_turn INTEGER NOT NULL DEFAULT 0, served INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS acp_project_turn ON acp_request_queue(project_id,last_turn);
-- Preserve v8's rotation: rows after the cursor first, then wrap to the
-- beginning. Only the cursor itself should yield its place to a new arrival.
INSERT OR IGNORE INTO acp_request_queue(request_id,project_id,workspace,last_turn,served)
 SELECT r.id,p.id,p.root_path,coalesce(r.rowid<=last.request_row,0),coalesce(r.rowid=last.request_row,0)
 FROM work_requests r JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_cursors last ON last.project_id=p.id;
-- V8 counted messages and work together. Keep outstanding wakes, including
-- pending developer work that a directed turn may service before its dependencies.
UPDATE acp_assignments SET directed=directed>consumed;
-- A v8 coordinator could finish one review and consume the wakes for the
-- others in the same prompt. Restore a single wake for outstanding review.
UPDATE acp_assignments AS a SET wake=consumed+1
 WHERE participant='coordinator' AND phase='idle' AND wake=consumed
 AND EXISTS (SELECT 1 FROM work_requests r JOIN projects p ON p.id=r.project_id
             WHERE r.id=a.request_id AND p.archived=0 AND json_extract(r.record,'$.state')='in_progress')
 AND NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id=a.request_id AND json_extract(d.record,'$.choice')='')
 AND NOT EXISTS (SELECT 1 FROM acp_assignments b WHERE b.request_id=a.request_id AND b.phase='blocked')
 AND EXISTS (SELECT 1 FROM request_cards c WHERE c.request_id=a.request_id AND json_extract(c.record,'$.state')='done')
 AND EXISTS (SELECT 1 FROM request_cards c WHERE c.request_id=a.request_id AND json_extract(c.record,'$.state')='review'
             AND NOT EXISTS (SELECT 1 FROM acp_assignments d WHERE d.request_id=c.request_id AND d.participant=c.id
                             AND (d.directed=1 OR d.phase IN ('setup','running'))));
PRAGMA user_version=9;`); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,participant,wake,consumed,claim_wake,directed,phase,claim,handed_off,session,profile_key FROM acp_assignments LIMIT 0",
		"SELECT request_id,project_id,workspace,last_turn,served FROM acp_request_queue LIMIT 0",
	}, "invalid ACP assignment schema")
}

// schedule runs in the same transaction as the authenticated action and receipt.
// Duplicate deliveries therefore neither double-wake nor release another claim.
func (t *requestTx) schedule(value any) error {
	var recipient string
	var handoff bool
	var completed bool
	switch v := value.(type) {
	case domain.Request:
		if t.Action == "create" {
			t.RequestID = v.ID
			// New arrivals join behind waiting requests, ahead of the most
			// recently served request when both have the same turn number.
			if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_request_queue(request_id,project_id,workspace,last_turn)
 SELECT ?,p.id,p.root_path,coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=p.id),0)
 FROM projects p WHERE p.id=?`, v.ID, v.ProjectID); err != nil {
				return err
			}
			recipient = domain.Coordinator
		}
		handoff = t.Action == "close"
		completed = handoff
	case domain.RequestCard:
		var err error
		recipient, err = t.cardWake(v)
		if err != nil {
			return err
		}
		handoff = recipient != "" || v.State == "done"
		completed = v.State == "review" || v.State == "done"
	case domain.ChannelMessage:
		recipient = v.Recipient
		handoff = true
	case domain.RequestDecision:
		if t.Action == "answer" {
			recipient = v.Author
		}
		handoff = true
	}
	if recipient != "" && recipient != domain.RequestOwner {
		// Only an owner's addressed message releases a blocked assignment.
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,directed) VALUES(?,?,?,?)
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+excluded.wake,
   directed=max(directed,excluded.directed),
   phase=CASE WHEN phase='blocked' AND ? THEN 'idle' ELSE phase END`, t.RequestID, recipient, t.Action != "message", t.Action == "message", t.Actor == domain.RequestOwner && t.Action == "message")
		if err != nil {
			return err
		}
	}
	if handoff {
		_, err := t.tx.ExecContext(t.ctx, "UPDATE acp_assignments SET handed_off=max(handed_off,1+?) WHERE request_id=? AND participant=? AND phase='running'", completed, t.RequestID, t.Actor)
		return err
	}
	return nil
}

func (t *requestTx) cardWake(v domain.RequestCard) (string, error) {
	switch {
	case t.Action == "add-card", t.Actor == domain.Coordinator && (v.State == "planned" || v.State == "development"):
		return v.ID, nil
	case v.State == "review", t.Actor != domain.Coordinator && v.State != "development":
		return domain.Coordinator, nil
	case t.Actor == domain.Coordinator && v.State == "done":
		var needsReview bool
		err := t.tx.QueryRowContext(t.ctx, "SELECT NOT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND json_extract(record,'$.state')!='done') OR EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND json_extract(record,'$.state')='review')", t.RequestID, t.RequestID).Scan(&needsReview)
		if err != nil {
			return "", err
		}
		if needsReview {
			return domain.Coordinator, nil
		}
	}
	return "", nil
}

type ACPAssignment struct {
	ProjectID, RequestID, Participant, Workspace, Claim, Session, ProfileKey string
}

const dependenciesReady = `NOT EXISTS (SELECT 1 FROM json_each(c.record,'$.depends_on') dep JOIN request_cards dc ON dc.id=dep.value
 WHERE json_extract(dc.record,'$.state')!='done')`

const eligibleACP = ` FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id
 JOIN projects p ON p.id=r.project_id JOIN acp_request_queue q ON q.request_id=r.id
 LEFT JOIN request_cards c ON c.request_id=r.id AND c.id=a.participant
 WHERE p.id=? AND p.archived=0 AND json_extract(r.record,'$.state')!='done'
 AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
 AND (a.participant!='coordinator' OR NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id=r.id AND json_extract(d.record,'$.choice')=''))
 AND (a.participant='coordinator' OR json_extract(r.record,'$.state')='in_progress')
 AND (a.directed=1 OR (a.wake>a.consumed AND (a.participant='coordinator'
 OR (json_extract(c.record,'$.state') IN ('planned','development') AND ` + dependenciesReady + `))))`

// ClaimACP rotates requests by least recent turn. Within a request the
// coordinator goes first, then addressed developers, then ready cards in
// insertion order. A directed turn may answer while development is blocked.
func (s *Store) ClaimACP(ctx context.Context, project string) (*ACPAssignment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	a := ACPAssignment{ProjectID: project, Claim: uuid.NewString()}
	err = tx.QueryRowContext(ctx, `SELECT r.id,a.participant,q.workspace,a.session,a.profile_key
`+eligibleACP+`
 AND a.phase='idle'
 AND NOT EXISTS (SELECT 1 FROM acp_assignments busy JOIN acp_request_queue bq ON bq.request_id=busy.request_id
                 WHERE (bq.project_id=p.id OR bq.workspace=q.workspace) AND busy.phase IN ('setup','running'))
 ORDER BY q.last_turn,q.served,r.rowid,(a.participant='coordinator') DESC,a.directed DESC,a.rowid LIMIT 1`, project).
		Scan(&a.RequestID, &a.Participant, &a.Workspace, &a.Session, &a.ProfileKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='setup',claim=?,handed_off=0 WHERE request_id=? AND participant=?`, a.Claim, a.RequestID, a.Participant)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_request_queue SET served=1,last_turn=1+(SELECT max(last_turn) FROM acp_request_queue WHERE project_id=?) WHERE request_id=?`, project, a.RequestID)
	if err != nil {
		return nil, err
	}
	return &a, tx.Commit()
}

var ErrACPNoLongerReady = errors.New("assignment is no longer ready")

func (s *Store) StartACPPrompt(ctx context.Context, a *ACPAssignment, session, profileKey string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running',session=?,profile_key=?,directed=0,
 consumed=CASE WHEN EXISTS(SELECT 1 FROM request_cards c WHERE c.request_id=acp_assignments.request_id
 AND c.id=acp_assignments.participant AND NOT `+dependenciesReady+`) THEN consumed ELSE wake END
 WHERE request_id=? AND participant=? AND claim=? AND phase='setup'
 AND EXISTS(SELECT 1 `+eligibleACP+` AND r.id=? AND a.participant=? AND q.workspace=?)`, session, profileKey, a.RequestID, a.Participant, a.Claim, a.ProjectID, a.RequestID, a.Participant, a.Workspace)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		_, err = s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle',claim='' WHERE request_id=? AND participant=? AND claim=? AND phase='setup'", a.RequestID, a.Participant, a.Claim)
		if err != nil {
			return err
		}
		return ErrACPNoLongerReady
	}
	return err
}

const unknownACP = "turn outcome unknown; inspect the workspace, card, channel and any external outcome before resuming"
const stalledACP = "turn ended without a recorded handoff; inspect the card and channel before resuming"

// FinishACP uses the same durable evidence for a lost prompt response and for
// restart. A committed candidate/result resolves an interrupted turn. An
// interim message proves a handoff only when the adapter confirms end_turn.
func (s *Store) FinishACP(ctx context.Context, a *ACPAssignment, setupReason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var phase string
	var handedOff int
	err = tx.QueryRowContext(ctx, `SELECT phase,handed_off FROM acp_assignments
 WHERE request_id=? AND participant=? AND claim=?`, a.RequestID, a.Participant, a.Claim).Scan(&phase, &handedOff)
	if err != nil {
		return err
	}
	reason := setupReason
	if phase == "running" {
		switch {
		case handedOff == 2 || handedOff == 1 && reason == "":
			reason = ""
		case reason == "":
			reason = stalledACP
		default:
			reason = unknownACP
		}
	}
	next := "idle"
	if reason != "" {
		next = "blocked"
		note := domain.ChannelMessage{ID: uuid.NewString(), RequestID: a.RequestID, Author: "arteld", Recipient: domain.RequestOwner, Text: fmt.Sprintf("ACP assignment %s blocked: %s. After checking, send this assignment an owner message with instructions to resume.", a.Participant, reason), CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
		t := requestTx{ctx: ctx, tx: tx}
		if err := t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, a.RequestID); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?,claim='',handed_off=0 WHERE request_id=? AND participant=? AND claim=?`, next, a.RequestID, a.Participant, a.Claim)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RecoverACP runs under the daemon's exclusive data lock before its workers.
// A setup claim could never have received a prompt; it is safe to requeue.
func (s *Store) RecoverACP(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle',claim='' WHERE phase='setup'"); err != nil {
		return err
	}
	for {
		var a ACPAssignment
		err := s.db.QueryRowContext(ctx, "SELECT request_id,participant,claim FROM acp_assignments WHERE phase='running' LIMIT 1").Scan(&a.RequestID, &a.Participant, &a.Claim)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.FinishACP(ctx, &a, unknownACP); err != nil {
			return err
		}
	}
}
