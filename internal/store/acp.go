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
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,participant,wake,consumed,claim_wake,directed,phase,claim,handed_off,session,profile_key FROM acp_assignments LIMIT 0",
		"SELECT project_id,request_row FROM acp_cursors LIMIT 0",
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
		completed = (t.Actor == v.ID && v.State == "review") || v.State == "done"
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
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,directed) VALUES(?,?,?)
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1,
   directed=CASE WHEN excluded.directed=1 THEN wake+1 ELSE directed END,
   phase=CASE WHEN phase='blocked' AND ? THEN 'idle' ELSE phase END`, t.RequestID, recipient, t.Action == "message", t.Actor == domain.RequestOwner && t.Action == "message")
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
	case t.Actor != domain.Coordinator && v.State != "development":
		return domain.Coordinator, nil
	case t.Actor == domain.Coordinator && v.State == "done":
		var remaining bool
		err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND json_extract(record,'$.state')!='done')", t.RequestID).Scan(&remaining)
		if err != nil {
			return "", err
		}
		if !remaining {
			return domain.Coordinator, nil
		}
	}
	return "", nil
}

type ACPAssignment struct {
	ProjectID, RequestID, Participant, Workspace, Claim, Session, ProfileKey string
}

const eligibleACP = ` FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN request_cards c ON c.request_id=r.id AND c.id=a.participant
 LEFT JOIN acp_cursors last ON last.project_id=p.id
 WHERE p.id=? AND p.archived=0 AND json_extract(r.record,'$.state')!='done'
 AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked')
 AND (a.participant!='coordinator' OR NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id=r.id AND json_extract(d.record,'$.choice')=''))
 AND (a.participant='coordinator' OR (json_extract(r.record,'$.state')='in_progress'
 AND (json_extract(c.record,'$.state') IN ('planned','development') OR a.directed>a.consumed)
 AND NOT EXISTS (SELECT 1 FROM json_each(c.record,'$.depends_on') dep JOIN request_cards dc ON dc.id=dep.value
                 WHERE json_extract(dc.record,'$.state')!='done')))`

// ClaimACP selects one ready request strictly after the project's last served
// request, wrapping at the end. Card insertion order is the coordinator's
// declared order among ready cards; unfinished dependencies take precedence.
func (s *Store) ClaimACP(ctx context.Context, project string) (*ACPAssignment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	a := ACPAssignment{ProjectID: project, Claim: uuid.NewString()}
	var row int64
	err = tx.QueryRowContext(ctx, `SELECT r.rowid,r.id,a.participant,p.root_path,a.session,a.profile_key
`+eligibleACP+`
 AND a.phase='idle' AND a.wake>a.consumed
 AND NOT EXISTS (SELECT 1 FROM acp_assignments busy JOIN work_requests br ON br.id=busy.request_id
                 WHERE br.project_id=p.id AND busy.phase IN ('setup','running'))
 ORDER BY r.rowid<=coalesce(last.request_row,0),r.rowid,(a.participant='coordinator') DESC,(a.directed>a.consumed) DESC,a.rowid LIMIT 1`, project).
		Scan(&row, &a.RequestID, &a.Participant, &a.Workspace, &a.Session, &a.ProfileKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='setup',claim=?,claim_wake=wake,handed_off=0 WHERE request_id=? AND participant=?`, a.Claim, a.RequestID, a.Participant)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO acp_cursors VALUES(?,?) ON CONFLICT(project_id) DO UPDATE SET request_row=excluded.request_row`, project, row)
	if err != nil {
		return nil, err
	}
	return &a, tx.Commit()
}

var ErrACPNoLongerReady = errors.New("assignment is no longer ready")

func (s *Store) StartACPPrompt(ctx context.Context, a *ACPAssignment, session, profileKey string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET phase='running',session=?,profile_key=?,consumed=claim_wake
 WHERE request_id=? AND participant=? AND claim=? AND phase='setup'
 AND EXISTS(SELECT 1 `+eligibleACP+` AND r.id=? AND a.participant=? AND p.root_path=?)`, session, profileKey, a.RequestID, a.Participant, a.Claim, a.ProjectID, a.RequestID, a.Participant, a.Workspace)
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
