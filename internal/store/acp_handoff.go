package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lllypuk/artel/internal/domain"
)

// migrateACPHandoffV38 installs the additive claim receipt link, verified turn
// start snapshot, and server-side handoff fact message marker. Historical rows
// are never reconstructed or marked.
func migrateACPHandoffV38(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 38 {
		if _, err := tx.ExecContext(ctx, acpHandoffSchema); err != nil {
			return fmt.Errorf("upgrade ACP handoff schema v38: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT receipt_key FROM acp_claim_receipts INDEXED BY acp_claim_receipts_receipt LIMIT 0",
		"SELECT r.receipt_key,r.request_id,r.claim,r.participant FROM acp_claim_receipts r INDEXED BY acp_claim_receipts_claim LIMIT 0",
		"SELECT r.receipt_key,r.request_id,r.claim,r.participant FROM acp_claim_receipts r JOIN mutation_receipts m ON m.key=r.receipt_key JOIN work_requests w ON w.id=r.request_id JOIN acp_assignments a ON a.request_id=r.request_id AND a.participant=r.participant LIMIT 0",
		"SELECT claim_id FROM acp_turn_starts INDEXED BY acp_turn_starts_claim LIMIT 0",
		"SELECT s.claim_id,s.request_id,s.participant,s.branch,s.start_head,s.owner_channel_mark,s.created_at FROM acp_turn_starts s LIMIT 0",
		"SELECT s.claim_id,s.request_id,s.participant,s.branch,s.start_head,s.owner_channel_mark,s.created_at FROM acp_turn_starts s JOIN acp_turns t ON t.claim_id=s.claim_id JOIN work_requests w ON w.id=s.request_id JOIN acp_assignments a ON a.request_id=s.request_id AND a.participant=s.participant LIMIT 0",
		"SELECT claim_id FROM acp_handoff_fact_messages INDEXED BY acp_handoff_fact_messages_claim LIMIT 0",
		"SELECT message_id FROM acp_handoff_fact_messages INDEXED BY acp_handoff_fact_messages_message LIMIT 0",
		"SELECT receipt_key FROM acp_handoff_fact_messages INDEXED BY acp_handoff_fact_messages_receipt LIMIT 0",
		"SELECT f.claim_id,f.request_id,f.participant,f.message_id,f.receipt_key,f.start_head,f.head_revision,f.created_at FROM acp_handoff_fact_messages f INDEXED BY acp_handoff_fact_messages_request LIMIT 0",
		"SELECT f.claim_id,f.request_id,f.participant,f.message_id,f.receipt_key,f.start_head,f.head_revision,f.created_at FROM acp_handoff_fact_messages f JOIN acp_turns t ON t.claim_id=f.claim_id JOIN request_channel c ON c.id=f.message_id JOIN mutation_receipts m ON m.key=f.receipt_key JOIN work_requests w ON w.id=f.request_id JOIN acp_assignments a ON a.request_id=f.request_id AND a.participant=f.participant LIMIT 0",
	}, "invalid ACP handoff v38 schema")
}

// validVerifiedTurnStart documents that a start snapshot is only recorded when
// the caller supplies both verified workspace values. Missing verification is
// compatible with older callers and simply leaves the positive path unavailable.
func validVerifiedTurnStart(meta ACPTurnStart) (string, string, bool, error) {
	if meta.VerifiedBranch == nil && meta.VerifiedHead == nil {
		return "", "", false, nil
	}
	if meta.VerifiedBranch == nil || meta.VerifiedHead == nil {
		return "", "", false, domain.Invalid("verified branch and HEAD must be provided together")
	}
	if !domain.ValidDeliveryBranchName(*meta.VerifiedBranch) || !domain.ValidGitRevision(*meta.VerifiedHead) {
		return "", "", false, domain.Invalid("invalid verified branch or HEAD")
	}
	return *meta.VerifiedBranch, *meta.VerifiedHead, true, nil
}

// recordACPClaimReceiptTx links a claim-scoped request mutation receipt to its
// (request_id, claim, participant) in the same transaction as the receipt.
// Manual mutations without a claim never write a link.
func recordACPClaimReceiptTx(ctx context.Context, tx *sql.Tx, target RequestTarget, key string) error {
	if target.Claim == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_claim_receipts(
 receipt_key,request_id,claim,participant
) VALUES(?,?,?,?)`, key, target.RequestID, target.Claim, target.Actor)
	return err
}

// ownerChannelMarkTx returns the insertion-order mark of the latest owner
// addressed message to participant. NULL means no such message existed.
func ownerChannelMarkTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (sql.NullInt64, error) {
	var mark sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT max(rowid) FROM request_channel
 WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?`,
		requestID, domain.RequestOwner, participant).Scan(&mark)
	return mark, err
}

// insertACPTurnStartTx stores the verified start snapshot only when the caller
// provided both verified workspace values.
func insertACPTurnStartTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, meta ACPTurnStart, nowStr string) error {
	branch, head, ok, err := validVerifiedTurnStart(meta)
	if err != nil || !ok {
		return err
	}
	mark, err := ownerChannelMarkTx(ctx, tx, a.RequestID, a.Participant)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO acp_turn_starts(
 claim_id,request_id,participant,branch,start_head,owner_channel_mark,created_at
) VALUES(?,?,?,?,?,?,?)`,
		a.Claim, a.RequestID, a.Participant, branch, head, mark, nowStr)
	return err
}
