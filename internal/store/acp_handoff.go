package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"uuid"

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
	if err := requireSchemaQueries(ctx, tx, []string{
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
	}, "invalid ACP handoff v38 schema"); err != nil {
		return err
	}
	return requireHandoffSchemaMetadata(ctx, tx)
}

// requireHandoffSchemaMetadata checks index uniqueness/columns and foreign-key
// mappings through SQLite metadata. Name-only probes accept a non-unique index
// with the expected name or correctly shaped tables without required links.
func requireHandoffSchemaMetadata(ctx context.Context, tx *sql.Tx) error {
	for _, want := range []struct {
		table   string
		name    string
		unique  bool
		columns []string
	}{
		{"acp_claim_receipts", "acp_claim_receipts_receipt", true, []string{"receipt_key"}},
		{"acp_claim_receipts", "acp_claim_receipts_claim", false, []string{"request_id", "claim", "participant"}},
		{"acp_turn_starts", "acp_turn_starts_claim", true, []string{"claim_id"}},
		{"acp_handoff_fact_messages", "acp_handoff_fact_messages_claim", true, []string{"claim_id"}},
		{"acp_handoff_fact_messages", "acp_handoff_fact_messages_message", true, []string{"message_id"}},
		{"acp_handoff_fact_messages", "acp_handoff_fact_messages_receipt", true, []string{"receipt_key"}},
		{"acp_handoff_fact_messages", "acp_handoff_fact_messages_request", false, []string{"request_id"}},
	} {
		if err := requireHandoffIndex(ctx, tx, want.table, want.name, want.unique, want.columns); err != nil {
			return err
		}
	}
	for _, want := range []struct {
		table, parent string
		from, to      []string
	}{
		{"acp_claim_receipts", "mutation_receipts", []string{"receipt_key"}, []string{"key"}},
		{"acp_claim_receipts", "work_requests", []string{"request_id"}, []string{"id"}},
		{"acp_claim_receipts", "acp_assignments", []string{"request_id", "participant"}, []string{"request_id", "participant"}},
		{"acp_turn_starts", "acp_turns", []string{"claim_id"}, []string{"claim_id"}},
		{"acp_turn_starts", "work_requests", []string{"request_id"}, []string{"id"}},
		{"acp_turn_starts", "acp_assignments", []string{"request_id", "participant"}, []string{"request_id", "participant"}},
		{"acp_handoff_fact_messages", "acp_turns", []string{"claim_id"}, []string{"claim_id"}},
		{"acp_handoff_fact_messages", "work_requests", []string{"request_id"}, []string{"id"}},
		{"acp_handoff_fact_messages", "request_channel", []string{"message_id"}, []string{"id"}},
		{"acp_handoff_fact_messages", "mutation_receipts", []string{"receipt_key"}, []string{"key"}},
		{"acp_handoff_fact_messages", "acp_assignments", []string{"request_id", "participant"}, []string{"request_id", "participant"}},
	} {
		if err := requireHandoffForeignKey(ctx, tx, want.table, want.parent, want.from, want.to); err != nil {
			return err
		}
	}
	return nil
}

func requireHandoffIndex(ctx context.Context, tx *sql.Tx, table, name string, wantUnique bool, wantColumns []string) error {
	invalid := errors.New("invalid ACP handoff v38 schema")
	rows, err := tx.QueryContext(ctx, `SELECT "unique" FROM pragma_index_list(?) WHERE name=?`, table, name)
	if err != nil {
		return invalid
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return invalid
	}
	var unique int
	if err := rows.Scan(&unique); err != nil || rows.Next() || rows.Err() != nil {
		return invalid
	}
	if (unique == 1) != wantUnique {
		return invalid
	}
	_ = rows.Close()
	colRows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, name)
	if err != nil {
		return invalid
	}
	defer func() { _ = colRows.Close() }()
	var columns []string
	for colRows.Next() {
		var column string
		if err := colRows.Scan(&column); err != nil {
			return invalid
		}
		columns = append(columns, column)
	}
	if err := colRows.Err(); err != nil || !slices.Equal(columns, wantColumns) {
		return invalid
	}
	return nil
}

func requireHandoffForeignKey(ctx context.Context, tx *sql.Tx, table, parent string, wantFrom, wantTo []string) error {
	invalid := errors.New("invalid ACP handoff v38 schema")
	rows, err := tx.QueryContext(ctx, `SELECT id, seq, "table", "from", "to" FROM pragma_foreign_key_list(?) ORDER BY id, seq`, table)
	if err != nil {
		return invalid
	}
	defer func() { _ = rows.Close() }()
	type foreignKey struct {
		parent   string
		from, to []string
	}
	keys := make(map[int64]*foreignKey)
	var order []int64
	for rows.Next() {
		var id, seq int64
		var parentName, fromColumn string
		var toColumn sql.NullString
		if err := rows.Scan(&id, &seq, &parentName, &fromColumn, &toColumn); err != nil {
			return invalid
		}
		key := keys[id]
		if key == nil {
			key = &foreignKey{parent: parentName}
			keys[id] = key
			order = append(order, id)
		}
		key.from = append(key.from, fromColumn)
		if toColumn.Valid {
			key.to = append(key.to, toColumn.String)
		}
	}
	if err := rows.Err(); err != nil {
		return invalid
	}
	for _, id := range order {
		key := keys[id]
		if key.parent == parent && slices.Equal(key.from, wantFrom) && slices.Equal(key.to, wantTo) {
			return nil
		}
	}
	return invalid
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

// ACPHandoffFinishEvidence carries workspace facts verified by the caller under
// VerifiedWorkspace.WithLockedTip immediately before FinishACPWithObservation.
// Store never runs Git. Missing or incomplete evidence keeps server-side
// handoff recovery unavailable.
type ACPHandoffFinishEvidence struct {
	Branch               string
	StartHead            string
	HeadRevision         string
	CleanTree            bool
	StartHeadIsAncestor  bool
	VerifiedUnderTipLock bool
}

const acpHandoffFactOperation = "handoff_fact"

// acpHandoffFactReceiptKey derives the single stable canonical UUID receipt key
// for one server-side handoff fact operation from claim and operation kind.
func acpHandoffFactReceiptKey(claim, operation string) string {
	sum := sha256.Sum256([]byte("artel/acp-handoff-fact/v1\x00" + operation + "\x00" + claim))
	var u uuid.UUID
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x50
	u[8] = (u[8] & 0x3f) | 0x80
	return u.String()
}

// acpHandoffFactMessageText is the fixed server template. It never contains
// model output, commands, or claims about tests, readiness, or acceptance.
func acpHandoffFactMessageText(participant, headRevision string) string {
	return fmt.Sprintf("Server-side handoff recovery: developer %s ended its turn without a handoff after moving its card from planned to development. Verified HEAD revision at finish: %s. Inspect existing card, channel, workspace, and existing results before deciding the next step.", participant, headRevision)
}

type acpHandoffFactReceipt struct {
	Operation    string `json:"operation"`
	RequestID    string `json:"request_id"`
	Participant  string `json:"participant"`
	MessageID    string `json:"message_id"`
	StartHead    string `json:"start_head"`
	HeadRevision string `json:"head_revision"`
}

type acpHandoffFactPlan struct {
	message      domain.ChannelMessage
	receipt      Mutation
	receiptBody  []byte
	startHead    string
	headRevision string
}

func handoffClearanceAllowed(clearance string) bool {
	switch clearance {
	case "", HandoffClearanceUnknown, HandoffClearanceClear:
		return true
	default:
		return false
	}
}

func handoffOwnerIntervenedTx(ctx context.Context, tx *sql.Tx, requestID, participant string, mark sql.NullInt64) (bool, error) {
	var intervened bool
	var err error
	if mark.Valid {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM request_channel
 WHERE request_id=? AND rowid>? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?)`,
			requestID, mark.Int64, domain.RequestOwner, participant).Scan(&intervened)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM request_channel
 WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?)`,
			requestID, domain.RequestOwner, participant).Scan(&intervened)
	}
	return intervened, err
}

func handoffLatestTransitionTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (domain.CardTransition, bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM request_transitions WHERE request_id=? AND card_id=? ORDER BY rowid DESC LIMIT 1", requestID, cardID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardTransition{}, false, nil
	}
	if err != nil {
		return domain.CardTransition{}, false, err
	}
	var tr domain.CardTransition
	if err := json.Unmarshal(raw, &tr); err != nil {
		return domain.CardTransition{}, false, nil
	}
	return tr, true, nil
}

type handoffReceiptCandidate struct {
	method, path string
	status       int
	body         []byte
}

func handoffTransitionProvesDevelopment(a *ACPAssignment, card domain.RequestCard, tr domain.CardTransition) bool {
	if tr.RequestID != a.RequestID {
		return false
	}
	if tr.CardID != card.ID {
		return false
	}
	if tr.From != "planned" || tr.To != "development" {
		return false
	}
	if tr.Author != a.Participant {
		return false
	}
	if tr.Version != card.Version {
		return false
	}
	if tr.Revision != card.Revision {
		return false
	}
	return true
}

func handoffReceiptResultProvesDevelopment(a *ACPAssignment, card domain.RequestCard, c handoffReceiptCandidate) bool {
	if c.method != "ACP" || c.path != "move" || c.status != 200 {
		return false
	}
	var result domain.RequestCard
	if json.Unmarshal(c.body, &result) != nil {
		return false
	}
	if result.ID != a.Participant || result.RequestID != a.RequestID {
		return false
	}
	if result.Developer != a.Participant || result.State != "development" {
		return false
	}
	if result.Version != card.Version || result.Revision != card.Revision {
		return false
	}
	return true
}

func handoffClaimReceiptCandidatesTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment) ([]handoffReceiptCandidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.method,m.path,m.status,m.body
 FROM acp_claim_receipts cr
 JOIN mutation_receipts m ON m.key=cr.receipt_key
 WHERE cr.request_id=? AND cr.claim=? AND cr.participant=?
 ORDER BY cr.rowid`, a.RequestID, a.Claim, a.Participant)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []handoffReceiptCandidate
	for rows.Next() {
		var c handoffReceiptCandidate
		if err := rows.Scan(&c.method, &c.path, &c.status, &c.body); err != nil {
			return nil, err
		}
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

// handoffDevelopmentReceiptTx verifies that this claim recorded a move receipt
// for the participant's own card into development and that the card has not
// changed since that transition.
func handoffDevelopmentReceiptTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, card domain.RequestCard) (bool, error) {
	tr, hasTr, err := handoffLatestTransitionTx(ctx, tx, a.RequestID, card.ID)
	if err != nil || !hasTr {
		return false, err
	}
	if !handoffTransitionProvesDevelopment(a, card, tr) {
		return false, nil
	}
	candidates, err := handoffClaimReceiptCandidatesTx(ctx, tx, a)
	if err != nil {
		return false, err
	}
	for _, c := range candidates {
		if handoffReceiptResultProvesDevelopment(a, card, c) {
			return true, nil
		}
	}
	return false, nil
}

func handoffEvidenceValid(ev *ACPHandoffFinishEvidence) bool {
	if ev == nil || !ev.CleanTree || !ev.StartHeadIsAncestor || !ev.VerifiedUnderTipLock {
		return false
	}
	if !domain.ValidDeliveryBranchName(ev.Branch) {
		return false
	}
	if !domain.ValidGitRevision(ev.StartHead) || !domain.ValidGitRevision(ev.HeadRevision) {
		return false
	}
	if ev.StartHead == ev.HeadRevision {
		return false
	}
	return true
}

func handoffQuietEndTurn(row acpAssignmentFinishRow, a *ACPAssignment, setupReason string, obs ACPTurnFinish) (*ACPHandoffFinishEvidence, bool) {
	if setupReason != "" || obs.IsRecovery {
		return nil, false
	}
	if !obs.PromptFinished || obs.FailureKind != "" {
		return nil, false
	}
	if obs.StopReason == nil || *obs.StopReason != "end_turn" {
		return nil, false
	}
	if !handoffClearanceAllowed(obs.HandoffClearance) {
		return nil, false
	}
	if row.phase != "running" || row.handedOff != 0 {
		return nil, false
	}
	if a.Claim == "" || a.Participant == domain.Coordinator || a.Participant == domain.RequestOwner {
		return nil, false
	}
	ev := obs.HandoffEvidence
	if !handoffEvidenceValid(ev) {
		return nil, false
	}
	return ev, true
}

func handoffRecoveryRequestTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment) (string, bool, error) {
	var protocol, state, projectRoot, queueWorkspace, executionMode string
	var archived bool
	err := tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(r.record,'$.protocol_version'),''),
 json_extract(r.record,'$.state'),p.archived,p.root_path,coalesce(q.workspace,''),
 coalesce(json_extract(r.record,'$.execution_mode'),'coordinator')
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, a.RequestID).Scan(&protocol, &state, &archived, &projectRoot, &queueWorkspace, &executionMode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if executionMode == domain.ExecutionModeDirect {
		return "", false, nil
	}
	if !domain.ProtocolUsesReviewFlow(protocol) {
		return "", false, nil
	}
	if state != "in_progress" || archived {
		return "", false, nil
	}
	if projectRoot != a.Workspace || queueWorkspace == "" || queueWorkspace != a.Workspace {
		return "", false, nil
	}
	var activeReview bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM request_reviews WHERE request_id=? AND state IN ('pending','running'))", a.RequestID).Scan(&activeReview); err != nil {
		return "", false, err
	}
	if activeReview {
		return "", false, nil
	}
	if domain.ProtocolUsesTaskResult(protocol) && a.Participant != domain.Coordinator {
		if hasCardRev, err := hasTable(ctx, tx, "card_reviews"); err != nil {
			return "", false, err
		} else if hasCardRev {
			var activeCardReview bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM card_reviews WHERE request_id=? AND card_id=? AND state IN ('pending','running'))", a.RequestID, a.Participant).Scan(&activeCardReview); err != nil {
				return "", false, err
			}
			if activeCardReview {
				return "", false, nil
			}
		}
	}
	return projectRoot, true, nil
}

func handoffRecoveryProfileActual(row acpAssignmentFinishRow, obs ACPTurnFinish, turnProfile sql.NullString) bool {
	if row.profileKey == "" || !turnProfile.Valid || turnProfile.String != row.profileKey {
		return false
	}
	if obs.ProfileKey != "" && obs.ProfileKey != row.profileKey {
		return false
	}
	return true
}

func handoffRecoveryTurnActualTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, row acpAssignmentFinishRow, obs ACPTurnFinish) (bool, error) {
	var status, phase, role, reqID, participant, cardID, profileKey sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT status,phase,role,request_id,participant,card_id,profile_key
 FROM acp_turns WHERE claim_id=?`, a.Claim).Scan(&status, &phase, &role, &reqID, &participant, &cardID, &profileKey)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status.String != "open" || phase.String != "running" || role.String != "developer" {
		return false, nil
	}
	if reqID.String != a.RequestID || participant.String != a.Participant {
		return false, nil
	}
	if !cardID.Valid || cardID.String != a.Participant {
		return false, nil
	}
	return handoffRecoveryProfileActual(row, obs, profileKey), nil
}

func handoffRecoveryBindingActualTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, projectRoot string, ws RequestWorkspace) (bool, error) {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil {
		return false, err
	}
	if !hasBindings {
		return true, nil
	}
	var bindingRoot, bindingRepo string
	err = tx.QueryRowContext(ctx, "SELECT canonical_root,repo_common_dir FROM project_acp_bindings WHERE project_id=?", a.ProjectID).Scan(&bindingRoot, &bindingRepo)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if bindingRoot != projectRoot || bindingRoot != a.Workspace {
		return false, nil
	}
	if bindingRepo != ws.RepoCommonDir {
		return false, nil
	}
	return true, nil
}

func handoffRecoveryWorkspaceActualTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, projectRoot string) (RequestWorkspace, bool, error) {
	var ws RequestWorkspace
	var hasWS bool
	var err error
	if domain.ProtocolUsesTaskResult(a.ProtocolVersion) && a.Participant != domain.Coordinator {
		ws, hasWS, err = loadCardWorkspace(ctx, tx, a.Participant)
	} else {
		ws, hasWS, err = loadRequestWorkspace(ctx, tx, a.RequestID)
	}
	if err != nil {
		return RequestWorkspace{}, false, err
	}
	if !hasWS || ws.State != RequestWorkspaceReady {
		return RequestWorkspace{}, false, nil
	}
	if ws.ProjectRoot != a.Workspace || ws.RepoCommonDir == "" {
		return RequestWorkspace{}, false, nil
	}
	if ws.Branch != ws.ExpectedBranch() {
		return RequestWorkspace{}, false, nil
	}
	actual, err := handoffRecoveryBindingActualTx(ctx, tx, a, projectRoot, ws)
	if err != nil || !actual {
		return RequestWorkspace{}, false, err
	}
	return ws, true, nil
}

func handoffRecoverySnapshotTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, ev *ACPHandoffFinishEvidence, ws RequestWorkspace) (string, bool, error) {
	var snapReq, snapPart, snapBranch, snapHead string
	var snapMark sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT request_id,participant,branch,start_head,owner_channel_mark
 FROM acp_turn_starts WHERE claim_id=?`, a.Claim).Scan(&snapReq, &snapPart, &snapBranch, &snapHead, &snapMark)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if snapReq != a.RequestID || snapPart != a.Participant {
		return "", false, nil
	}
	if snapBranch != ev.Branch || snapHead != ev.StartHead || snapBranch != ws.Branch {
		return "", false, nil
	}
	intervened, err := handoffOwnerIntervenedTx(ctx, tx, a.RequestID, a.Participant, snapMark)
	if err != nil {
		return "", false, err
	}
	if intervened {
		return "", false, nil
	}
	var already bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM acp_handoff_fact_messages WHERE claim_id=?)", a.Claim).Scan(&already); err != nil {
		return "", false, err
	}
	if already {
		return "", false, nil
	}
	return snapHead, true, nil
}

func handoffRecoveryCardTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment) (domain.RequestCard, bool, error) {
	var rawCard []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", a.RequestID, a.Participant).Scan(&rawCard)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestCard{}, false, nil
	}
	if err != nil {
		return domain.RequestCard{}, false, err
	}
	var card domain.RequestCard
	if err := json.Unmarshal(rawCard, &card); err != nil {
		return domain.RequestCard{}, false, nil
	}
	if card.ID != a.Participant || card.RequestID != a.RequestID {
		return domain.RequestCard{}, false, nil
	}
	if card.Developer != a.Participant || card.State != "development" {
		return domain.RequestCard{}, false, nil
	}
	if card.InConsultation() {
		return domain.RequestCard{}, false, nil
	}
	ok, err := handoffDevelopmentReceiptTx(ctx, tx, a, card)
	if err != nil || !ok {
		return domain.RequestCard{}, false, err
	}
	return card, true, nil
}

func buildACPHandoffFactPlan(a *ACPAssignment, ev *ACPHandoffFinishEvidence, startHead, nowStr string) (acpHandoffFactPlan, error) {
	message := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: a.RequestID,
		Author:    a.Participant,
		Recipient: domain.Coordinator,
		Text:      acpHandoffFactMessageText(a.Participant, ev.HeadRevision),
		CreatedAt: nowStr,
	}
	payload := acpHandoffFactReceipt{
		Operation:    acpHandoffFactOperation,
		RequestID:    a.RequestID,
		Participant:  a.Participant,
		MessageID:    message.ID,
		StartHead:    startHead,
		HeadRevision: ev.HeadRevision,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return acpHandoffFactPlan{}, err
	}
	return acpHandoffFactPlan{
		message:      message,
		receipt:      Mutation{Key: acpHandoffFactReceiptKey(a.Claim, acpHandoffFactOperation), Method: "ACP", Path: acpHandoffFactOperation, Hash: observerHash(payload)},
		receiptBody:  body,
		startHead:    startHead,
		headRevision: ev.HeadRevision,
	}, nil
}

func prepareACPServerHandoffFactTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, row acpAssignmentFinishRow, setupReason string, obs ACPTurnFinish, nowStr string) (acpHandoffFactPlan, bool, error) {
	var zero acpHandoffFactPlan
	if ctx.Err() != nil {
		return zero, false, nil
	}
	ev, ok := handoffQuietEndTurn(row, a, setupReason, obs)
	if !ok {
		return zero, false, nil
	}
	projectRoot, ok, err := handoffRecoveryRequestTx(ctx, tx, a)
	if err != nil || !ok {
		return zero, false, err
	}
	actual, err := handoffRecoveryTurnActualTx(ctx, tx, a, row, obs)
	if err != nil || !actual {
		return zero, false, err
	}
	ws, ok, err := handoffRecoveryWorkspaceActualTx(ctx, tx, a, projectRoot)
	if err != nil || !ok {
		return zero, false, err
	}
	startHead, ok, err := handoffRecoverySnapshotTx(ctx, tx, a, ev, ws)
	if err != nil || !ok {
		return zero, false, err
	}
	_, ok, err = handoffRecoveryCardTx(ctx, tx, a)
	if err != nil || !ok {
		return zero, false, err
	}
	plan, err := buildACPHandoffFactPlan(a, ev, startHead, nowStr)
	if err != nil {
		return zero, false, err
	}
	return plan, true, nil
}

func writeACPServerHandoffFactTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, plan acpHandoffFactPlan, nowStr string) error {
	messageTx := requestTx{ctx: ctx, tx: tx, RequestTarget: RequestTarget{RequestID: a.RequestID, Actor: a.Participant, Action: "message"}, now: nowStr}
	if err := messageTx.appendChannelMessageTx(plan.message); err != nil {
		return err
	}
	if err := resultReceipt(ctx, tx, plan.receipt, Result{Status: 200, Body: plan.receiptBody}); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`,
		a.Claim, a.RequestID, a.Participant, plan.message.ID, plan.receipt.Key, plan.startHead, plan.headRevision, nowStr)
	return err
}

// recordACPServerHandoffFactTx writes the server-side handoff fact message,
// its operation receipt and v38 marker inside a savepoint of the finish
// transaction. If any write fails, the savepoint is rolled back completely and
// the caller keeps the previous stalled/no_handoff path.
func recordACPServerHandoffFactTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, row acpAssignmentFinishRow, setupReason string, obs ACPTurnFinish, nowStr string) (bool, error) {
	plan, ok, err := prepareACPServerHandoffFactTx(ctx, tx, a, row, setupReason, obs, nowStr)
	if err != nil || !ok {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT acp_handoff_fact"); err != nil {
		return false, err
	}
	if err := writeACPServerHandoffFactTx(ctx, tx, a, plan, nowStr); err != nil {
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT acp_handoff_fact"); rbErr != nil {
			return false, rbErr
		}
		if _, relErr := tx.ExecContext(ctx, "RELEASE SAVEPOINT acp_handoff_fact"); relErr != nil {
			return false, relErr
		}
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT acp_handoff_fact"); err != nil {
		return false, err
	}
	return true, nil
}
