package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const blockReactionMethod = "ACP_BLOCK_REACTION"

// CreateBlockReactionBindingInput creates an explicit owner-approved opt-in
// binding for one external block-reaction recipient on one request.
type CreateBlockReactionBindingInput struct {
	RecipientID   string `json:"recipient_id"`
	TokenVerifier string `json:"token_verifier"`
}

// BlockReactionBindingQuery filters bindings for one request after a sequence cursor.
type BlockReactionBindingQuery struct {
	Status      string
	RecipientID string
	After       int64
	Limit       int
}

// BlockReactionBindingPage is a bounded, chronologically ordered slice of bindings.
type BlockReactionBindingPage struct {
	InstanceID string                        `json:"instance_id"`
	Bindings   []domain.BlockReactionBinding `json:"bindings"`
	NextAfter  int64                         `json:"next_after"`
	HasMore    bool                          `json:"has_more"`
}

// BlockReactionQuery filters durable block reactions after a sequence cursor.
type BlockReactionQuery struct {
	RequestID   string
	ProjectID   string
	BindingID   string
	RecipientID string
	State       string
	ActiveOnly  bool
	After       int64
	Limit       int
}

// BlockReactionPage is a bounded, chronologically ordered slice of block reactions.
type BlockReactionPage struct {
	InstanceID string                 `json:"instance_id"`
	Reactions  []domain.BlockReaction `json:"reactions"`
	NextAfter  int64                  `json:"next_after"`
	HasMore    bool                   `json:"has_more"`
}

// BlockReactionDetailQuery configures bounded chronological attempt pagination.
type BlockReactionDetailQuery struct {
	AttemptsAfter    int
	AttemptsLimit    int
	HasAttemptsLimit bool
}

// AckBlockReactionInput acknowledges receipt of a work_blocked signal before analysis starts.
type AckBlockReactionInput struct {
	ExpectedVersion int64  `json:"expected_version"`
	HandlerID       string `json:"handler_id,omitempty"`
}

// StartBlockReactionInput transitions a received reaction into active analysis.
type StartBlockReactionInput struct {
	ExpectedVersion int64  `json:"expected_version"`
	HandlerID       string `json:"handler_id,omitempty"`
}

// RecordBlockReactionAttemptInput records the outcome of an active analyzing attempt.
type RecordBlockReactionAttemptInput struct {
	Outcome        string                      `json:"outcome"`
	Recommendation *domain.BlockRecommendation `json:"recommendation,omitempty"`
	FailureReason  string                      `json:"failure_reason,omitempty"`
	UnknownReason  string                      `json:"unknown_reason,omitempty"`
}

// ResolveBlockReactionInput explicitly fences an analyzing attempt or resolves an unknown reaction.
type ResolveBlockReactionInput struct {
	Action          string `json:"action"`
	ExpectedVersion int64  `json:"expected_version"`
}

type blockReactionCandidate struct {
	SourceID    string
	BlockSource string
	Participant string
	ReviewID    string
	ReviewState string
	EventID     string
	ACPClaimID  string
}

type blockReactionRecord struct {
	reaction   domain.BlockReaction
	acpClaimID string
}

var blockReactionSchemaQueries = []string{
	"SELECT seq,id,request_id,project_id,recipient_id,verifier,status,version,created_at,updated_at,revoked_at FROM block_reaction_bindings LIMIT 0",
	"SELECT seq,id,request_id,project_id,binding_id,recipient_id,source_id,block_source,participant,review_id,review_state,event_id,acp_claim_id,state,version,attempt_count,active_attempt_id,received_by,last_failure_reason,unknown_reason,resolution,superseded_reason,replacement_reaction_id,recommendation_json,created_at,updated_at,received_at,analysis_started_at,last_attempt_at,recommended_at,superseded_at,dismissed_at,resolved_at FROM block_reactions LIMIT 0",
	"SELECT id,reaction_id,binding_id,attempt_number,handler_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at FROM block_reaction_attempts LIMIT 0",
}

func migrateBlockReactions(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 18 {
		if _, err := tx.ExecContext(ctx, blockReactionsSchema); err != nil {
			return fmt.Errorf("upgrade block reactions schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, blockReactionSchemaQueries, "invalid block reactions schema")
}

func blockReactionMutation(action, key string, scope any) Mutation {
	return Mutation{
		Key:    key,
		Method: blockReactionMethod,
		Path:   action,
		Hash:   observerHash(scope),
	}
}

const blockReactionBindingCols = `seq,id,request_id,project_id,recipient_id,status,version,created_at,updated_at,revoked_at`

func scanBlockReactionBinding(row rowScanner) (domain.BlockReactionBinding, error) {
	var b domain.BlockReactionBinding
	var revokedAt sql.NullString
	err := row.Scan(
		&b.Seq, &b.ID, &b.RequestID, &b.ProjectID, &b.RecipientID,
		&b.Status, &b.Version, &b.CreatedAt, &b.UpdatedAt, &revokedAt,
	)
	if err != nil {
		return b, err
	}
	b.RevokedAt = nullStringPtr(revokedAt)
	return b, nil
}

func loadBlockReactionBindingByIDTx(ctx context.Context, tx *sql.Tx, bindingID string) (domain.BlockReactionBinding, error) {
	b, err := scanBlockReactionBinding(tx.QueryRowContext(ctx,
		"SELECT "+blockReactionBindingCols+" FROM block_reaction_bindings WHERE id=?", bindingID))
	if errors.Is(err, sql.ErrNoRows) {
		return b, &domain.Error{Code: "not_found", Message: "block reaction binding not found"}
	}
	return b, err
}

func authBlockReactionBindingTx(ctx context.Context, tx *sql.Tx, bindingID, verifier string) (domain.BlockReactionBinding, error) {
	denied := &domain.Error{Code: "unauthorized", Message: "valid block reaction credential required"}
	if !observerUUID(bindingID) || !observerVerifier(verifier) {
		return domain.BlockReactionBinding{}, denied
	}
	var b domain.BlockReactionBinding
	var storedVerifier string
	var revokedAt sql.NullString
	err := tx.QueryRowContext(ctx,
		"SELECT seq,id,request_id,project_id,recipient_id,verifier,status,version,created_at,updated_at,revoked_at FROM block_reaction_bindings WHERE id=?",
		bindingID).Scan(
		&b.Seq, &b.ID, &b.RequestID, &b.ProjectID, &b.RecipientID,
		&storedVerifier, &b.Status, &b.Version, &b.CreatedAt, &b.UpdatedAt, &revokedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BlockReactionBinding{}, denied
	}
	if err != nil {
		return domain.BlockReactionBinding{}, err
	}
	if b.Status != domain.BlockReactionBindingActive || subtle.ConstantTimeCompare([]byte(storedVerifier), []byte(verifier)) != 1 {
		return domain.BlockReactionBinding{}, denied
	}
	b.RevokedAt = nullStringPtr(revokedAt)
	return b, nil
}

// AuthenticateBlockReactionBinding verifies that bindingID is active and matches verifier.
func (s *Store) AuthenticateBlockReactionBinding(ctx context.Context, bindingID, verifier string) (domain.BlockReactionBinding, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.BlockReactionBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
}

const blockReactionCols = `r.seq,r.id,r.request_id,r.project_id,r.binding_id,r.recipient_id,r.source_id,
 r.block_source,r.participant,r.review_id,r.review_state,r.event_id,r.acp_claim_id,
 r.state,r.version,r.attempt_count,r.active_attempt_id,r.received_by,
 r.last_failure_reason,r.unknown_reason,r.resolution,r.superseded_reason,r.replacement_reaction_id,r.recommendation_json,
 r.created_at,r.updated_at,r.received_at,r.analysis_started_at,r.last_attempt_at,
 r.recommended_at,r.superseded_at,r.dismissed_at,r.resolved_at`

func scanBlockReactionRecord(row rowScanner) (blockReactionRecord, error) {
	var recOut blockReactionRecord
	r := &recOut.reaction
	var recJSON, receivedAt, analysisStartedAt, lastAttemptAt, recommendedAt, supersededAt, dismissedAt, resolvedAt sql.NullString
	err := row.Scan(
		&r.Seq, &r.ID, &r.RequestID, &r.ProjectID, &r.BindingID, &r.RecipientID, &r.SourceID,
		&r.BlockSource, &r.Participant, &r.ReviewID, &r.ReviewState, &r.EventID, &recOut.acpClaimID,
		&r.State, &r.Version, &r.AttemptCount, &r.ActiveAttemptID, &r.ReceivedBy,
		&r.LastFailureReason, &r.UnknownReason, &r.Resolution, &r.SupersededReason, &r.ReplacementReactionID, &recJSON,
		&r.CreatedAt, &r.UpdatedAt, &receivedAt, &analysisStartedAt, &lastAttemptAt,
		&recommendedAt, &supersededAt, &dismissedAt, &resolvedAt,
	)
	if err != nil {
		return recOut, err
	}
	if recJSON.Valid && recJSON.String != "" {
		var rec domain.BlockRecommendation
		if err := json.Unmarshal([]byte(recJSON.String), &rec); err != nil {
			return recOut, err
		}
		if rec.Options == nil {
			rec.Options = []domain.BlockRecommendationOption{}
		}
		if rec.EvidenceRefs == nil {
			rec.EvidenceRefs = []string{}
		}
		r.Recommendation = &rec
	}
	r.ReceivedAt = nullStringPtr(receivedAt)
	r.AnalysisStartedAt = nullStringPtr(analysisStartedAt)
	r.LastAttemptAt = nullStringPtr(lastAttemptAt)
	r.RecommendedAt = nullStringPtr(recommendedAt)
	r.SupersededAt = nullStringPtr(supersededAt)
	r.DismissedAt = nullStringPtr(dismissedAt)
	r.ResolvedAt = nullStringPtr(resolvedAt)
	return recOut, nil
}

func scanBlockReaction(row rowScanner) (domain.BlockReaction, error) {
	rec, err := scanBlockReactionRecord(row)
	return rec.reaction, err
}

func loadBlockReactionRecordByIDTx(ctx context.Context, tx *sql.Tx, reactionID string) (blockReactionRecord, error) {
	rec, err := scanBlockReactionRecord(tx.QueryRowContext(ctx,
		"SELECT "+blockReactionCols+" FROM block_reactions r WHERE r.id=?", reactionID))
	if errors.Is(err, sql.ErrNoRows) {
		return rec, &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	return rec, err
}

func loadBlockReactionByIDTx(ctx context.Context, tx *sql.Tx, reactionID string) (domain.BlockReaction, error) {
	rec, err := loadBlockReactionRecordByIDTx(ctx, tx, reactionID)
	return rec.reaction, err
}

func scanBlockReactionAttempt(row rowScanner) (domain.BlockReactionAttempt, error) {
	var a domain.BlockReactionAttempt
	var finishedAt, resolvedAt sql.NullString
	err := row.Scan(
		&a.ID, &a.ReactionID, &a.BindingID, &a.AttemptNumber, &a.HandlerID,
		&a.State, &a.FailureReason, &a.UnknownReason, &a.StartedAt, &finishedAt,
		&a.Resolution, &resolvedAt,
	)
	if err != nil {
		return a, err
	}
	a.FinishedAt = nullStringPtr(finishedAt)
	a.ResolvedAt = nullStringPtr(resolvedAt)
	return a, nil
}

func loadBlockReactionAttemptByIDTx(ctx context.Context, tx *sql.Tx, reactionID, attemptID string) (domain.BlockReactionAttempt, error) {
	a, err := scanBlockReactionAttempt(tx.QueryRowContext(ctx,
		`SELECT id,reaction_id,binding_id,attempt_number,handler_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM block_reaction_attempts WHERE reaction_id=? AND id=?`, reactionID, attemptID))
	if errors.Is(err, sql.ErrNoRows) {
		return a, &domain.Error{Code: "not_found", Message: "block reaction attempt not found"}
	}
	return a, err
}

func loadBlockReactionAttemptsPageTx(ctx context.Context, tx *sql.Tx, reactionID string, after, limit int) ([]domain.BlockReactionAttempt, int, bool, error) {
	out := []domain.BlockReactionAttempt{}
	if limit == 0 {
		var exists int
		err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM block_reaction_attempts WHERE reaction_id=? AND attempt_number>?)",
			reactionID, after).Scan(&exists)
		if err != nil {
			return nil, 0, false, err
		}
		return out, after, exists != 0, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id,reaction_id,binding_id,attempt_number,handler_id,state,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
 FROM block_reaction_attempts WHERE reaction_id=? AND attempt_number>? ORDER BY attempt_number LIMIT ?`,
		reactionID, after, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	hasMore := false
	for rows.Next() {
		if len(out) == limit {
			hasMore = true
			break
		}
		a, err := scanBlockReactionAttempt(rows)
		if err != nil {
			return nil, 0, false, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	nextAfter := after
	if len(out) > 0 {
		nextAfter = out[len(out)-1].AttemptNumber
	}
	return out, nextAfter, hasMore, nil
}

func insertBlockReactionIfAbsentReturningIDTx(ctx context.Context, tx *sql.Tx, b domain.BlockReactionBinding, cand blockReactionCandidate, now string) (string, bool, error) {
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM block_reactions
 WHERE request_id=? AND recipient_id=? AND source_id=?
   AND state IN ('pending','received','analyzing','unknown','recommended','dismissed')
)`, b.RequestID, b.RecipientID, cand.SourceID).Scan(&exists); err != nil {
		return "", false, err
	}
	if exists {
		return "", false, nil
	}
	id := uuid.NewV4().String()
	_, err := tx.ExecContext(ctx,
		`INSERT INTO block_reactions(
 id,request_id,project_id,binding_id,recipient_id,source_id,
 block_source,participant,review_id,review_state,event_id,acp_claim_id,
 state,version,attempt_count,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,'pending',1,0,?,?)`,
		id, b.RequestID, b.ProjectID, b.ID, b.RecipientID, cand.SourceID,
		cand.BlockSource, cand.Participant, cand.ReviewID, cand.ReviewState, cand.EventID, cand.ACPClaimID,
		now, now)
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

func insertBlockReactionIfAbsentTx(ctx context.Context, tx *sql.Tx, b domain.BlockReactionBinding, cand blockReactionCandidate, now string) error {
	_, _, err := insertBlockReactionIfAbsentReturningIDTx(ctx, tx, b, cand, now)
	return err
}

func resolveActiveACPClaimIDTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (string, error) {
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil || !hasTurns {
		return "", err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT claim_id FROM acp_turns
 WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL
 ORDER BY rowid DESC LIMIT 2`,
		requestID, participant)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	var claimID string
	count := 0
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return "", err
		}
		claimID = c
		count++
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if count != 1 {
		return "", nil
	}
	return claimID, nil
}

func loadActiveBlockReactionBindingsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.BlockReactionBinding, error) {
	rows, err := tx.QueryContext(ctx,
		"SELECT "+blockReactionBindingCols+" FROM block_reaction_bindings WHERE request_id=? AND status='active' ORDER BY seq",
		requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.BlockReactionBinding
	for rows.Next() {
		b, err := scanBlockReactionBinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func materializeBlockReactionsForActiveBindingsTx(ctx context.Context, tx *sql.Tx, requestID, now string, cand blockReactionCandidate) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	bindings, err := loadActiveBlockReactionBindingsTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if err := insertBlockReactionIfAbsentTx(ctx, tx, b, cand, now); err != nil {
			return err
		}
	}
	return nil
}

func materializeLateBlockReactionsTx(ctx context.Context, tx *sql.Tx, requestID string, b domain.BlockReactionBinding, now string) error {
	blockedList, blockedSet, err := loadBlockedParticipantsTx(ctx, tx, requestID)
	if err != nil {
		return err
	}
	rvCand, rvActive, reviewCoversCoord, err := resolveActiveReviewBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return err
	}
	if rvActive {
		if err := insertBlockReactionIfAbsentTx(ctx, tx, b, blockReactionCandidate{
			SourceID:    rvCand.SourceID,
			BlockSource: rvCand.BlockSource,
			Participant: rvCand.Participant,
			ReviewID:    rvCand.ReviewID,
			ReviewState: rvCand.ReviewState,
			EventID:     rvCand.EventID,
		}, now); err != nil {
			return err
		}
	}
	acCand, acActive, acceptanceCoversCoord, err := resolveActiveAcceptanceBlockCandidateTx(ctx, tx, requestID, blockedSet)
	if err != nil {
		return err
	}
	if acActive {
		if err := insertBlockReactionIfAbsentTx(ctx, tx, b, blockReactionCandidate{
			SourceID:    acCand.SourceID,
			BlockSource: acCand.BlockSource,
			Participant: acCand.Participant,
			EventID:     acCand.EventID,
		}, now); err != nil {
			return err
		}
	}
	for _, participant := range blockedList {
		if participant == domain.Coordinator && (reviewCoversCoord || acceptanceCoversCoord) {
			continue
		}
		sourceID, evID, err := resolveACPBlockSourceTx(ctx, tx, requestID, participant)
		if err != nil {
			return err
		}
		acpClaimID, err := resolveActiveACPClaimIDTx(ctx, tx, requestID, participant)
		if err != nil {
			return err
		}
		if err := insertBlockReactionIfAbsentTx(ctx, tx, b, blockReactionCandidate{
			SourceID:    sourceID,
			BlockSource: domain.RequestBlockSourceACP,
			Participant: participant,
			EventID:     evID,
			ACPClaimID:  acpClaimID,
		}, now); err != nil {
			return err
		}
	}
	return nil
}

func supersedeParticipantBlockReactionsTx(ctx context.Context, tx *sql.Tx, requestID, participant, now, reason string) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND participant=? AND state IN ('pending','received')`,
		now, reason, now, requestID, participant); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND participant=? AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
		now, reason, now, requestID, participant, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func supersedeReviewBlockReactionsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND state IN ('pending','received')`,
		now, reason, now, requestID, domain.RequestBlockSourceReview); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
		now, reason, now, requestID, domain.RequestBlockSourceReview, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func supersedeAcceptanceBlockReactionsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string, participantlessOnly bool) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	partClause := ""
	if participantlessOnly {
		partClause = " AND participant=''"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND state IN ('pending','received')`+partClause,
		now, reason, now, requestID, domain.RequestBlockSourceAcceptanceCheck); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND block_source=? AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`+partClause,
		now, reason, now, requestID, domain.RequestBlockSourceAcceptanceCheck, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func supersedeRequestBlockReactionsTx(ctx context.Context, tx *sql.Tx, requestID, now, reason string) error {
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND state IN ('pending','received')`,
		now, reason, now, requestID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions SET superseded_at=COALESCE(superseded_at,?), superseded_reason=?, version=version+1, updated_at=?
 WHERE request_id=? AND state IN ('analyzing','unknown','recommended')
   AND (superseded_at IS NULL OR superseded_reason=?)`,
		now, reason, now, requestID, domain.BlockReactionSupersededBindingRevoked)
	return err
}

func validateCreateBlockReactionBinding(requestID, key string, in CreateBlockReactionBindingInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(requestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if !domain.ValidBlockReactionRecipientID(in.RecipientID) {
		return domain.Invalid("canonical lowercase recipient_id required")
	}
	if !observerVerifier(in.TokenVerifier) {
		return domain.Invalid("canonical 64-hex token_verifier required")
	}
	return nil
}

// tokenVerifierRegisteredTx checks whether verifier is already recorded in any
// credentialed channel table (active or revoked) inside the current immediate
// transaction, enforcing "one credential, one channel" without reusing revoked
// secrets or disclosing which channel owns the verifier.
func tokenVerifierRegisteredTx(ctx context.Context, tx *sql.Tx, verifier string) (bool, error) {
	checks := []struct {
		table string
		query string
	}{
		{"observers", "SELECT EXISTS(SELECT 1 FROM observers WHERE verifier=?)"},
		{"delivery_bindings", "SELECT EXISTS(SELECT 1 FROM delivery_bindings WHERE verifier=?)"},
		{"block_reaction_bindings", "SELECT EXISTS(SELECT 1 FROM block_reaction_bindings WHERE verifier=?)"},
	}
	for _, c := range checks {
		exists, err := hasTable(ctx, tx, c.table)
		if err != nil {
			return false, err
		}
		if !exists {
			continue
		}
		var used bool
		if err := tx.QueryRowContext(ctx, c.query, verifier).Scan(&used); err != nil {
			return false, err
		}
		if used {
			return true, nil
		}
	}
	return false, nil
}

// CreateBlockReactionBinding creates an explicit owner-approved opt-in binding
// for one recipient on one open request and atomically materializes any
// currently active unresolved blocks without duplicating cleared blocks.
func (s *Store) CreateBlockReactionBinding(ctx context.Context, requestID, key string, in CreateBlockReactionBindingInput) (Result, error) {
	if err := validateCreateBlockReactionBinding(requestID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := blockReactionMutation("create_binding", key, struct {
		RequestID string
		Input     CreateBlockReactionBindingInput
	}{requestID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	req, err := loadWorkRequestTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if domain.IsRequestClosed(req.State) {
		return Result{}, domain.Conflict("cannot bind block reaction to closed request")
	}
	t := requestTx{ctx: ctx, tx: tx}
	if err := t.writableProject(req.ProjectID); err != nil {
		return Result{}, err
	}
	var activeExists bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM block_reaction_bindings WHERE request_id=? AND recipient_id=? AND status='active')",
		requestID, in.RecipientID).Scan(&activeExists); err != nil {
		return Result{}, err
	}
	if activeExists {
		return Result{}, domain.Conflict("active block reaction binding already exists for this recipient")
	}
	verifierUsed, err := tokenVerifierRegisteredTx(ctx, tx, in.TokenVerifier)
	if err != nil {
		return Result{}, err
	}
	if verifierUsed {
		return Result{}, domain.Conflict("token verifier already registered")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	id := uuid.NewV4().String()
	resExec, err := tx.ExecContext(ctx,
		`INSERT INTO block_reaction_bindings(
 id,request_id,project_id,recipient_id,verifier,status,version,created_at,updated_at,revoked_at
) VALUES(?,?,?,?,?,'active',1,?,?,NULL)`,
		id, req.ID, req.ProjectID, in.RecipientID, in.TokenVerifier, now, now)
	if err != nil {
		return Result{}, err
	}
	seq, err := resExec.LastInsertId()
	if err != nil {
		return Result{}, err
	}
	binding := domain.BlockReactionBinding{
		Seq:         seq,
		ID:          id,
		RequestID:   req.ID,
		ProjectID:   req.ProjectID,
		RecipientID: in.RecipientID,
		Status:      domain.BlockReactionBindingActive,
		Version:     1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := materializeLateBlockReactionsTx(ctx, tx, req.ID, binding, now); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, binding)
}

func validateBlockReactionBindingQuery(q *BlockReactionBindingQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid binding cursor or limit")
	}
	if q.Status != "" && !domain.ValidBlockReactionBindingStatus(q.Status) {
		return domain.Invalid("invalid binding status filter")
	}
	if q.RecipientID != "" && !domain.ValidBlockReactionRecipientID(q.RecipientID) {
		return domain.Invalid("invalid recipient_id filter")
	}
	return nil
}

// ListBlockReactionBindings returns a bounded chronological page of block-reaction
// bindings for requestID (owner-only).
func (s *Store) ListBlockReactionBindings(ctx context.Context, requestID string, q BlockReactionBindingQuery) (BlockReactionBindingPage, error) {
	page := BlockReactionBindingPage{Bindings: []domain.BlockReactionBinding{}, NextAfter: q.After}
	if !observerUUID(requestID) {
		return page, domain.Invalid("canonical request UUID required")
	}
	if err := validateBlockReactionBindingQuery(&q); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := loadWorkRequestTx(ctx, tx, requestID); err != nil {
		return page, err
	}
	var high int64
	if err := tx.QueryRowContext(ctx,
		"SELECT instance_id,(SELECT coalesce(max(seq),0) FROM block_reaction_bindings WHERE request_id=?) FROM metadata WHERE id=1",
		requestID).Scan(&page.InstanceID, &high); err != nil {
		return page, err
	}
	if q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "binding cursor ahead of server"}
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+blockReactionBindingCols+` FROM block_reaction_bindings
 WHERE request_id=? AND seq>?
   AND (? = '' OR status = ?)
   AND (? = '' OR recipient_id = ?)
 ORDER BY seq LIMIT ?`,
		requestID, q.After, q.Status, q.Status, q.RecipientID, q.RecipientID, q.Limit+1)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Bindings) == q.Limit {
			page.HasMore = true
			break
		}
		b, err := scanBlockReactionBinding(rows)
		if err != nil {
			return page, err
		}
		page.Bindings = append(page.Bindings, b)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Bindings[len(page.Bindings)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	return page, nil
}

// GetBlockReactionBinding returns one block-reaction binding by ID (owner-only).
func (s *Store) GetBlockReactionBinding(ctx context.Context, bindingID string) (domain.BlockReactionBinding, error) {
	if !observerUUID(bindingID) {
		return domain.BlockReactionBinding{}, domain.Invalid("canonical binding UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.BlockReactionBinding{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return loadBlockReactionBindingByIDTx(ctx, tx, bindingID)
}

// RevokeBlockReactionBinding revokes an active binding, immediately fencing all
// scoped recipient access and superseding unstarted pending/received reactions
// while preserving completed recommendations and in-flight/unknown audit state.
func (s *Store) RevokeBlockReactionBinding(ctx context.Context, bindingID, key string, expectedVersion *int64) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(bindingID) {
		return Result{}, domain.Invalid("canonical binding UUID required")
	}
	if expectedVersion != nil && *expectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := blockReactionMutation("revoke_binding", key, struct {
		BindingID       string
		ExpectedVersion *int64
	}{bindingID, expectedVersion})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	b, err := loadBlockReactionBindingByIDTx(ctx, tx, bindingID)
	if err != nil {
		return Result{}, err
	}
	if expectedVersion != nil && *expectedVersion != b.Version {
		return Result{}, &domain.Error{Code: "conflict", Message: "version conflict", CurrentVersion: b.Version}
	}
	if b.Status != domain.BlockReactionBindingActive {
		return Result{}, domain.Conflict("block reaction binding already revoked")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	b.Status = domain.BlockReactionBindingRevoked
	b.Version++
	b.UpdatedAt = now
	b.RevokedAt = &now
	if _, err := tx.ExecContext(ctx,
		"UPDATE block_reaction_bindings SET status=?, version=?, updated_at=?, revoked_at=? WHERE id=? AND status='active'",
		b.Status, b.Version, b.UpdatedAt, now, b.ID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET state='superseded', superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state IN ('pending','received')`,
		now, domain.BlockReactionSupersededBindingRevoked, now, b.ID); err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET superseded_at=?, superseded_reason=?, version=version+1, updated_at=?
 WHERE binding_id=? AND state IN ('analyzing','unknown') AND superseded_at IS NULL`,
		now, domain.BlockReactionSupersededBindingRevoked, now, b.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, b)
}

func validateBlockReactionQuery(q *BlockReactionQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid reaction cursor or limit")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	if q.BindingID != "" && !observerUUID(q.BindingID) {
		return domain.Invalid("canonical binding UUID required")
	}
	if q.RecipientID != "" && !domain.ValidBlockReactionRecipientID(q.RecipientID) {
		return domain.Invalid("invalid recipient_id filter")
	}
	if q.State != "" && !domain.ValidBlockReactionState(q.State) {
		return domain.Invalid("invalid reaction state filter")
	}
	return nil
}

func queryBlockReactionsPageTx(ctx context.Context, tx *sql.Tx, q BlockReactionQuery, high int64, instanceID string) (BlockReactionPage, error) {
	page := BlockReactionPage{InstanceID: instanceID, Reactions: []domain.BlockReaction{}, NextAfter: q.After}
	if q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "reaction cursor ahead of server"}
	}
	activeOnly := 0
	if q.ActiveOnly {
		activeOnly = 1
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT `+blockReactionCols+` FROM block_reactions r
 LEFT JOIN block_reaction_bindings b ON b.id=r.binding_id
 WHERE r.seq > ?
   AND (? = '' OR r.request_id = ?)
   AND (? = '' OR r.project_id = ?)
   AND (? = '' OR r.binding_id = ?)
   AND (? = '' OR r.recipient_id = ?)
   AND (? = '' OR r.state = ?)
   AND (? = 0 OR (b.status = 'active' AND r.superseded_at IS NULL AND r.state NOT IN ('superseded','dismissed')))
 ORDER BY r.seq LIMIT ?`,
		q.After,
		q.RequestID, q.RequestID,
		q.ProjectID, q.ProjectID,
		q.BindingID, q.BindingID,
		q.RecipientID, q.RecipientID,
		q.State, q.State,
		activeOnly,
		q.Limit+1)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Reactions) == q.Limit {
			page.HasMore = true
			break
		}
		rec, err := scanBlockReaction(rows)
		if err != nil {
			return page, err
		}
		page.Reactions = append(page.Reactions, rec)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Reactions[len(page.Reactions)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	return page, nil
}

// ListBlockReactions returns a bounded chronological page of block reactions (owner-only).
func (s *Store) ListBlockReactions(ctx context.Context, q BlockReactionQuery) (BlockReactionPage, error) {
	if err := validateBlockReactionQuery(&q); err != nil {
		return BlockReactionPage{Reactions: []domain.BlockReaction{}, NextAfter: q.After}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return BlockReactionPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var instanceID string
	var high int64
	if err := tx.QueryRowContext(ctx, "SELECT instance_id,(SELECT coalesce(max(seq),0) FROM block_reactions) FROM metadata WHERE id=1").Scan(&instanceID, &high); err != nil {
		return BlockReactionPage{}, err
	}
	return queryBlockReactionsPageTx(ctx, tx, q, high, instanceID)
}

// ListScopedBlockReactions returns a bounded chronological page of block reactions
// strictly scoped to the authenticated active binding.
func (s *Store) ListScopedBlockReactions(ctx context.Context, bindingID, verifier string, q BlockReactionQuery) (BlockReactionPage, error) {
	if !observerUUID(bindingID) {
		return BlockReactionPage{Reactions: []domain.BlockReaction{}, NextAfter: q.After}, domain.Invalid("canonical binding UUID required")
	}
	q.BindingID = bindingID
	q.RequestID = ""
	q.ProjectID = ""
	q.RecipientID = ""
	if err := validateBlockReactionQuery(&q); err != nil {
		return BlockReactionPage{Reactions: []domain.BlockReaction{}, NextAfter: q.After}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return BlockReactionPage{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return BlockReactionPage{}, err
	}
	q.RequestID = b.RequestID
	var instanceID string
	var high int64
	if err := tx.QueryRowContext(ctx,
		"SELECT instance_id,(SELECT coalesce(max(seq),0) FROM block_reactions WHERE binding_id=?) FROM metadata WHERE id=1",
		b.ID).Scan(&instanceID, &high); err != nil {
		return BlockReactionPage{}, err
	}
	return queryBlockReactionsPageTx(ctx, tx, q, high, instanceID)
}

func normalizeBlockReactionDetailQuery(q BlockReactionDetailQuery) (int, int, error) {
	if q.AttemptsAfter < 0 {
		return 0, 0, domain.Invalid("non-negative attempts_after required")
	}
	limit := q.AttemptsLimit
	if !q.HasAttemptsLimit && limit == 0 {
		limit = defaultNotificationAttemptsLimit
	}
	if limit < 0 || limit > maxNotificationAttemptsLimit {
		return 0, 0, domain.Invalid("attempts_limit must be between 0 and 500")
	}
	return q.AttemptsAfter, limit, nil
}

// GetBlockReactionPage returns one reaction and a bounded page of its attempt history (owner-only).
func (s *Store) GetBlockReactionPage(ctx context.Context, reactionID string, q BlockReactionDetailQuery) (domain.BlockReactionDetail, error) {
	if !observerUUID(reactionID) {
		return domain.BlockReactionDetail{}, domain.Invalid("canonical reaction UUID required")
	}
	after, limit, err := normalizeBlockReactionDetailQuery(q)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	r, err := loadBlockReactionByIDTx(ctx, tx, reactionID)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	attempts, nextAfter, hasMore, err := loadBlockReactionAttemptsPageTx(ctx, tx, reactionID, after, limit)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	return domain.BlockReactionDetail{
		Reaction:          r,
		Attempts:          attempts,
		NextAttemptsAfter: nextAfter,
		HasMoreAttempts:   hasMore,
	}, nil
}

// GetScopedBlockReactionPage returns one reaction and its attempt history only if
// the reaction belongs to the authenticated active binding.
func (s *Store) GetScopedBlockReactionPage(ctx context.Context, bindingID, verifier, reactionID string, q BlockReactionDetailQuery) (domain.BlockReactionDetail, error) {
	if !observerUUID(bindingID) || !observerUUID(reactionID) {
		return domain.BlockReactionDetail{}, domain.Invalid("canonical binding and reaction UUIDs required")
	}
	after, limit, err := normalizeBlockReactionDetailQuery(q)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	r, err := loadBlockReactionByIDTx(ctx, tx, reactionID)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	if r.BindingID != b.ID || r.RequestID != b.RequestID {
		return domain.BlockReactionDetail{}, &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	attempts, nextAfter, hasMore, err := loadBlockReactionAttemptsPageTx(ctx, tx, reactionID, after, limit)
	if err != nil {
		return domain.BlockReactionDetail{}, err
	}
	return domain.BlockReactionDetail{
		Reaction:          r,
		Attempts:          attempts,
		NextAttemptsAfter: nextAfter,
		HasMoreAttempts:   hasMore,
	}, nil
}

func hasBlockingPriorRecipientReactionTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (bool, error) {
	var blocking bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM block_reactions
 WHERE request_id=? AND recipient_id=? AND source_id=? AND id!=?
   AND state IN ('analyzing','unknown')
)`, r.RequestID, r.RecipientID, r.SourceID, r.ID).Scan(&blocking)
	return blocking, err
}

func checkAckBlockReactionPreconditionsTx(ctx context.Context, tx *sql.Tx, b domain.BlockReactionBinding, r domain.BlockReaction, expectedVersion int64) error {
	if r.BindingID != b.ID || r.RequestID != b.RequestID {
		return &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	if err := domain.CheckVersion(expectedVersion, r.Version); err != nil {
		return err
	}
	if r.State != domain.BlockReactionStatePending || r.SupersededAt != nil {
		return domain.Conflict("block reaction is not pending")
	}
	blocking, err := hasBlockingPriorRecipientReactionTx(ctx, tx, r)
	if err != nil {
		return err
	}
	if blocking {
		return domain.Conflict("unresolved prior reaction exists for this recipient and block source")
	}
	active, err := workBlockReactionSourceActiveTx(ctx, tx, r)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("block source is no longer active")
	}
	return nil
}

// AckBlockReaction records receipt of a pending work_blocked signal by the bound
// external handler without starting analysis.
func (s *Store) AckBlockReaction(ctx context.Context, bindingID, verifier, reactionID, key string, in AckBlockReactionInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(bindingID) || !observerUUID(reactionID) {
		return Result{}, domain.Invalid("canonical binding and reaction UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	if !domain.ValidBlockHandlerID(in.HandlerID) {
		return Result{}, domain.Invalid("invalid handler_id")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return Result{}, err
	}
	m := blockReactionMutation("ack", key, struct {
		BindingID  string
		ReactionID string
		Input      AckBlockReactionInput
	}{b.ID, reactionID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	r, err := loadBlockReactionByIDTx(ctx, tx, reactionID)
	if err != nil {
		return Result{}, err
	}
	if err := checkAckBlockReactionPreconditionsTx(ctx, tx, b, r, in.ExpectedVersion); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	r.State = domain.BlockReactionStateReceived
	r.Version++
	r.ReceivedBy = in.HandlerID
	r.ReceivedAt = &now
	r.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		"UPDATE block_reactions SET state=?, version=?, received_by=?, received_at=?, updated_at=? WHERE id=? AND state='pending'",
		r.State, r.Version, r.ReceivedBy, now, now, r.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, r)
}

func validateStartBlockReactionInput(bindingID, reactionID, key string, in StartBlockReactionInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(bindingID) || !observerUUID(reactionID) {
		return domain.Invalid("canonical binding and reaction UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if !domain.ValidBlockHandlerID(in.HandlerID) {
		return domain.Invalid("invalid handler_id")
	}
	return nil
}

func checkStartBlockReactionPreconditionsTx(ctx context.Context, tx *sql.Tx, b domain.BlockReactionBinding, r domain.BlockReaction, expectedVersion int64) error {
	if r.BindingID != b.ID || r.RequestID != b.RequestID {
		return &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	if err := domain.CheckVersion(expectedVersion, r.Version); err != nil {
		return err
	}
	if r.State != domain.BlockReactionStateReceived || r.SupersededAt != nil {
		return domain.Conflict("block reaction must be received before starting analysis")
	}
	blocking, err := hasBlockingPriorRecipientReactionTx(ctx, tx, r)
	if err != nil {
		return err
	}
	if blocking {
		return domain.Conflict("unresolved prior reaction exists for this recipient and block source")
	}
	active, err := workBlockReactionSourceActiveTx(ctx, tx, r)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("block source is no longer active")
	}
	return nil
}

// StartBlockReactionAnalysis transitions a received reaction into analyzing and
// creates a unique attempt record after re-checking binding and live block freshness.
func (s *Store) StartBlockReactionAnalysis(ctx context.Context, bindingID, verifier, reactionID, key string, in StartBlockReactionInput) (Result, error) {
	if err := validateStartBlockReactionInput(bindingID, reactionID, key, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return Result{}, err
	}
	m := blockReactionMutation("start", key, struct {
		BindingID  string
		ReactionID string
		Input      StartBlockReactionInput
	}{b.ID, reactionID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	r, err := loadBlockReactionByIDTx(ctx, tx, reactionID)
	if err != nil {
		return Result{}, err
	}
	if err := checkStartBlockReactionPreconditionsTx(ctx, tx, b, r, in.ExpectedVersion); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	attempt := domain.BlockReactionAttempt{
		ID:            uuid.NewV4().String(),
		ReactionID:    r.ID,
		BindingID:     b.ID,
		AttemptNumber: r.AttemptCount + 1,
		HandlerID:     in.HandlerID,
		State:         domain.BlockReactionAttemptAnalyzing,
		StartedAt:     now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO block_reaction_attempts(id,reaction_id,binding_id,attempt_number,handler_id,state,started_at)
 VALUES(?,?,?,?,?,?,?)`,
		attempt.ID, attempt.ReactionID, attempt.BindingID, attempt.AttemptNumber, attempt.HandlerID, attempt.State, attempt.StartedAt); err != nil {
		return Result{}, err
	}
	r.State = domain.BlockReactionStateAnalyzing
	r.Version++
	r.AttemptCount = attempt.AttemptNumber
	r.ActiveAttemptID = attempt.ID
	if r.AnalysisStartedAt == nil {
		r.AnalysisStartedAt = &now
	}
	r.LastAttemptAt = &now
	r.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET state=?, version=?, attempt_count=?, active_attempt_id=?, analysis_started_at=?, last_attempt_at=?, updated_at=?
 WHERE id=? AND state='received'`,
		r.State, r.Version, r.AttemptCount, r.ActiveAttemptID, r.AnalysisStartedAt, now, now, r.ID); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.BlockReactionStartResult{Reaction: r, Attempt: attempt})
}

func validateRecordBlockReactionAttemptInput(bindingID, reactionID, attemptID, key string, in *RecordBlockReactionAttemptInput) error {
	if !observerUUID(key) {
		return domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(bindingID) || !observerUUID(reactionID) || !observerUUID(attemptID) {
		return domain.Invalid("canonical binding, reaction, and attempt UUIDs required")
	}
	if !domain.ValidBlockReactionAttemptOutcome(in.Outcome) {
		return domain.Invalid("invalid attempt outcome")
	}
	switch in.Outcome {
	case domain.BlockReactionAttemptRecommended:
		if in.FailureReason != "" || in.UnknownReason != "" {
			return domain.Invalid("failure_reason and unknown_reason are invalid for recommended outcome")
		}
		return domain.NormalizeAndValidateBlockRecommendation(in.Recommendation)
	case domain.BlockReactionAttemptRetryableFailure:
		if in.Recommendation != nil || in.UnknownReason != "" || !domain.ValidBlockReactionFailureReason(in.FailureReason) {
			return domain.Invalid("valid failure_reason required and recommendation/unknown_reason invalid for retryable_failure")
		}
	case domain.BlockReactionAttemptUnknown:
		if in.Recommendation != nil || in.FailureReason != "" {
			return domain.Invalid("recommendation and failure_reason are invalid for unknown outcome")
		}
		if in.UnknownReason == "" {
			in.UnknownReason = domain.BlockReactionUnknownAmbiguousOutcome
		} else if !domain.ValidBlockReactionUnknownReason(in.UnknownReason) {
			return domain.Invalid("invalid unknown_reason")
		}
	}
	return nil
}

// RecordBlockReactionAttempt closes an active analyzing attempt with an advisory
// recommendation, a proven pre-analysis retryable_failure, or an unknown outcome.
// It never mutates the underlying request, cards, reviews, channel, or assignments.
func (s *Store) RecordBlockReactionAttempt(ctx context.Context, bindingID, verifier, reactionID, attemptID, key string, in RecordBlockReactionAttemptInput) (Result, error) {
	if err := validateRecordBlockReactionAttemptInput(bindingID, reactionID, attemptID, key, &in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return Result{}, err
	}
	m := blockReactionMutation("record_attempt", key, struct {
		BindingID  string
		ReactionID string
		AttemptID  string
		Input      RecordBlockReactionAttemptInput
	}{b.ID, reactionID, attemptID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	r, err := loadBlockReactionByIDTx(ctx, tx, reactionID)
	if err != nil {
		return Result{}, err
	}
	if r.BindingID != b.ID || r.RequestID != b.RequestID {
		return Result{}, &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	a, err := loadBlockReactionAttemptByIDTx(ctx, tx, reactionID, attemptID)
	if err != nil {
		return Result{}, err
	}
	if r.State != domain.BlockReactionStateAnalyzing || r.ActiveAttemptID != attemptID || a.State != domain.BlockReactionAttemptAnalyzing {
		return Result{}, domain.Conflict("block reaction attempt is no longer active")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if err := applyBlockReactionAttemptOutcomeTx(ctx, tx, &r, &a, in, now); err != nil {
		return Result{}, err
	}
	return commitNotificationResult(ctx, tx, m, 200, domain.BlockReactionStartResult{Reaction: r, Attempt: a})
}

func markBlockReactionSuperseded(r *domain.BlockReaction, now string) {
	r.State = domain.BlockReactionStateSuperseded
	if r.SupersededAt == nil {
		r.SupersededAt = &now
	}
	if r.SupersededReason == "" {
		r.SupersededReason = domain.BlockReactionSupersededSourceInactive
	}
}

func applyBlockReactionAttemptOutcomeTx(ctx context.Context, tx *sql.Tx, r *domain.BlockReaction, a *domain.BlockReactionAttempt, in RecordBlockReactionAttemptInput, now string) error {
	sourceActive, err := workBlockReactionSourceActiveTx(ctx, tx, *r)
	if err != nil {
		return err
	}
	var recJSON sql.NullString
	a.FinishedAt = &now
	r.ActiveAttemptID = ""
	r.Version++
	r.UpdatedAt = now
	switch in.Outcome {
	case domain.BlockReactionAttemptRecommended:
		if r.SupersededAt != nil || !sourceActive {
			a.State = domain.BlockReactionAttemptSuperseded
			markBlockReactionSuperseded(r, now)
		} else {
			a.State = domain.BlockReactionAttemptRecommended
			rec := *in.Recommendation
			rec.AdvisoryOnly = true
			rec.CreatedAt = now
			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			recJSON = sql.NullString{String: string(raw), Valid: true}
			r.State = domain.BlockReactionStateRecommended
			r.Recommendation = &rec
			r.RecommendedAt = &now
			r.LastFailureReason = ""
			r.UnknownReason = ""
		}
	case domain.BlockReactionAttemptRetryableFailure:
		a.State = domain.BlockReactionAttemptRetryableFailure
		a.FailureReason = in.FailureReason
		r.LastFailureReason = in.FailureReason
		if r.SupersededAt != nil || !sourceActive {
			markBlockReactionSuperseded(r, now)
		} else {
			r.State = domain.BlockReactionStateReceived
		}
	case domain.BlockReactionAttemptUnknown:
		a.State = domain.BlockReactionAttemptUnknown
		a.UnknownReason = in.UnknownReason
		r.State = domain.BlockReactionStateUnknown
		r.UnknownReason = in.UnknownReason
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE block_reaction_attempts SET state=?, failure_reason=?, unknown_reason=?, finished_at=? WHERE id=? AND state='analyzing'",
		a.State, a.FailureReason, a.UnknownReason, now, a.ID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET state=?, version=?, active_attempt_id='', last_failure_reason=?, unknown_reason=?,
     recommendation_json=COALESCE(?, recommendation_json),
     updated_at=?, recommended_at=?, superseded_at=?, superseded_reason=?
 WHERE id=?`,
		r.State, r.Version, r.LastFailureReason, r.UnknownReason,
		recJSON,
		r.UpdatedAt, r.RecommendedAt, r.SupersededAt, r.SupersededReason, r.ID)
	return err
}

// ResolveBlockReaction explicitly fences a stuck analyzing reaction into unknown,
// or resolves an unknown reaction to received (only when binding and block remain
// active and unsuperseded) or dismissed without automatic blind retries.
func (s *Store) ResolveBlockReaction(ctx context.Context, reactionID, key string, in ResolveBlockReactionInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(reactionID) {
		return Result{}, domain.Invalid("canonical reaction UUID required")
	}
	if !domain.ValidBlockReactionResolveAction(in.Action) {
		return Result{}, domain.Invalid("invalid resolve action")
	}
	if in.ExpectedVersion < 1 {
		return Result{}, domain.Invalid("positive expected_version required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	m := blockReactionMutation("resolve", key, struct {
		ReactionID string
		Input      ResolveBlockReactionInput
	}{reactionID, in})
	if res, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		return res, err
	}
	rec, err := loadBlockReactionRecordByIDTx(ctx, tx, reactionID)
	if err != nil {
		return Result{}, err
	}
	r := rec.reaction
	if err := domain.CheckVersion(in.ExpectedVersion, r.Version); err != nil {
		return Result{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	switch r.State {
	case domain.BlockReactionStateAnalyzing:
		if err := resolveAnalyzingBlockReactionTx(ctx, tx, &r, in.Action, now); err != nil {
			return Result{}, err
		}
	case domain.BlockReactionStateUnknown:
		if err := resolveUnknownBlockReactionTx(ctx, tx, &r, rec.acpClaimID, in.Action, now); err != nil {
			return Result{}, err
		}
	default:
		return Result{}, domain.Conflict("block reaction cannot be resolved from current state")
	}
	return commitNotificationResult(ctx, tx, m, 200, r)
}

func resolveAnalyzingBlockReactionTx(ctx context.Context, tx *sql.Tx, r *domain.BlockReaction, action, now string) error {
	if action != domain.BlockReactionResolveUnknown {
		return domain.Conflict("analyzing reaction must transition to unknown first")
	}
	if r.ActiveAttemptID != "" {
		if _, err := tx.ExecContext(ctx,
			"UPDATE block_reaction_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE id=? AND reaction_id=? AND state='analyzing'",
			domain.BlockReactionUnknownAbandonedAttempt, now, r.ActiveAttemptID, r.ID); err != nil {
			return err
		}
	}
	r.State = domain.BlockReactionStateUnknown
	r.ActiveAttemptID = ""
	r.UnknownReason = domain.BlockReactionUnknownAbandonedAttempt
	r.Version++
	r.UpdatedAt = now
	_, err := tx.ExecContext(ctx,
		"UPDATE block_reactions SET state=?, active_attempt_id='', unknown_reason=?, version=?, updated_at=? WHERE id=? AND state='analyzing'",
		r.State, r.UnknownReason, r.Version, now, r.ID)
	return err
}

func markUnknownBlockAttemptsResolvedTx(ctx context.Context, tx *sql.Tx, reactionID, action, now string) error {
	_, err := tx.ExecContext(ctx,
		"UPDATE block_reaction_attempts SET resolution=?, resolved_at=? WHERE reaction_id=? AND state='unknown' AND resolved_at IS NULL",
		action, now, reactionID)
	return err
}

func resolveUnknownBlockReactionTx(ctx context.Context, tx *sql.Tx, r *domain.BlockReaction, acpClaimID, action, now string) error {
	switch action {
	case domain.BlockReactionResolveUnknown:
		return domain.Conflict("block reaction is already in unknown state")
	case domain.BlockReactionResolveReceived:
		return resolveUnknownBlockReactionReceivedTx(ctx, tx, r, acpClaimID, now)
	case domain.BlockReactionResolveDismissed:
		r.State = domain.BlockReactionStateDismissed
		r.DismissedAt = &now
	default:
		return domain.Invalid("invalid resolve action")
	}
	r.UnknownReason = ""
	r.Resolution = action
	r.ResolvedAt = &now
	r.Version++
	r.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, dismissed_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		r.State, r.Resolution, now, r.DismissedAt, r.Version, now, r.ID); err != nil {
		return err
	}
	return markUnknownBlockAttemptsResolvedTx(ctx, tx, r.ID, action, now)
}

func resolveUnknownBlockReactionReceivedTx(ctx context.Context, tx *sql.Tx, r *domain.BlockReaction, acpClaimID, now string) error {
	if r.SupersededAt != nil && r.SupersededReason != domain.BlockReactionSupersededBindingRevoked {
		return domain.Conflict("cannot requeue obsolete block reaction")
	}
	active, err := workBlockReactionSourceActiveTx(ctx, tx, *r)
	if err != nil {
		return err
	}
	if !active {
		return domain.Conflict("block source is no longer active")
	}
	b, err := loadBlockReactionBindingByIDTx(ctx, tx, r.BindingID)
	if err != nil {
		return err
	}
	if b.Status == domain.BlockReactionBindingActive {
		if r.SupersededAt != nil {
			return domain.Conflict("cannot requeue obsolete block reaction")
		}
		r.State = domain.BlockReactionStateReceived
		r.UnknownReason = ""
		r.Resolution = domain.BlockReactionResolveReceived
		r.ResolvedAt = &now
		r.Version++
		r.UpdatedAt = now
		if _, err := tx.ExecContext(ctx,
			`UPDATE block_reactions
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
			r.State, r.Resolution, now, r.Version, now, r.ID); err != nil {
			return err
		}
		return markUnknownBlockAttemptsResolvedTx(ctx, tx, r.ID, domain.BlockReactionResolveReceived, now)
	}
	return resolveUnknownBlockReactionOnRevokedBindingTx(ctx, tx, r, acpClaimID, now)
}

func loadActiveBlockReactionBindingForRecipientTx(ctx context.Context, tx *sql.Tx, requestID, recipientID string) (domain.BlockReactionBinding, bool, error) {
	b, err := scanBlockReactionBinding(tx.QueryRowContext(ctx,
		"SELECT "+blockReactionBindingCols+" FROM block_reaction_bindings WHERE request_id=? AND recipient_id=? AND status='active' LIMIT 1",
		requestID, recipientID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BlockReactionBinding{}, false, nil
	}
	if err != nil {
		return domain.BlockReactionBinding{}, false, err
	}
	return b, true, nil
}

func resolveUnknownBlockReactionOnRevokedBindingTx(ctx context.Context, tx *sql.Tx, r *domain.BlockReaction, acpClaimID, now string) error {
	activeB, hasActive, err := loadActiveBlockReactionBindingForRecipientTx(ctx, tx, r.RequestID, r.RecipientID)
	if err != nil {
		return err
	}
	if !hasActive {
		return domain.Conflict("no active block reaction binding for recipient")
	}
	var dupExists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(
 SELECT 1 FROM block_reactions
 WHERE request_id=? AND recipient_id=? AND source_id=? AND id!=?
   AND state IN ('pending','received','analyzing','unknown','recommended','dismissed')
)`, r.RequestID, r.RecipientID, r.SourceID, r.ID).Scan(&dupExists); err != nil {
		return err
	}
	if dupExists {
		return domain.Conflict("another reaction already exists for this recipient and block source")
	}
	r.State = domain.BlockReactionStateSuperseded
	r.UnknownReason = ""
	r.Resolution = domain.BlockReactionResolveReceived
	r.ResolvedAt = &now
	if r.SupersededAt == nil {
		r.SupersededAt = &now
	}
	r.SupersededReason = domain.BlockReactionSupersededBindingRevoked
	r.Version++
	r.UpdatedAt = now
	if _, err := tx.ExecContext(ctx,
		`UPDATE block_reactions
 SET state=?, unknown_reason='', resolution=?, resolved_at=?, superseded_at=?, superseded_reason=?, version=?, updated_at=?
 WHERE id=? AND state='unknown'`,
		r.State, r.Resolution, now, r.SupersededAt, r.SupersededReason, r.Version, now, r.ID); err != nil {
		return err
	}
	if err := markUnknownBlockAttemptsResolvedTx(ctx, tx, r.ID, domain.BlockReactionResolveReceived, now); err != nil {
		return err
	}
	repID, inserted, err := insertBlockReactionIfAbsentReturningIDTx(ctx, tx, activeB, blockReactionCandidate{
		SourceID:    r.SourceID,
		BlockSource: r.BlockSource,
		Participant: r.Participant,
		ReviewID:    r.ReviewID,
		ReviewState: r.ReviewState,
		EventID:     r.EventID,
		ACPClaimID:  acpClaimID,
	}, now)
	if err != nil {
		return err
	}
	if !inserted || repID == "" {
		return domain.Conflict("another reaction already exists for this recipient and block source")
	}
	r.ReplacementReactionID = repID
	_, err = tx.ExecContext(ctx, "UPDATE block_reactions SET replacement_reaction_id=? WHERE id=?", repID, r.ID)
	return err
}

// RecoverBlockReactions reconciles any analyzing block reaction attempts left
// open across a daemon crash or restart into unknown without blind retries.
func (s *Store) RecoverBlockReactions(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	exists, err := hasTable(ctx, tx, "block_reactions")
	if err != nil || !exists {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		"UPDATE block_reaction_attempts SET state='unknown', unknown_reason=?, finished_at=? WHERE state='analyzing'",
		domain.BlockReactionUnknownDaemonRestart, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"UPDATE block_reactions SET state='unknown', active_attempt_id='', unknown_reason=?, version=version+1, updated_at=? WHERE state='analyzing'",
		domain.BlockReactionUnknownDaemonRestart, now); err != nil {
		return err
	}
	return tx.Commit()
}
