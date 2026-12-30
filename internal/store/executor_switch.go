package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// SwitchExecutorResolvedProfile carries the catalog-verified profile name and
// 64-hex version digest resolved from the daemon's loaded ACP runtime snapshot.
type SwitchExecutorResolvedProfile struct {
	Name    string
	Version string
}

type participantBlockOrigin struct {
	Known       bool
	BlockSource string
	ReviewID    string
	EventID     string
	ReasonCode  string
}

func lookupLatestParticipantBlockOriginTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (participantBlockOrigin, error) {
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return participantBlockOrigin{}, err
	}
	var out participantBlockOrigin
	err = tx.QueryRowContext(ctx,
		`SELECT event_id, coalesce(json_extract(record,'$.block_source'),''), coalesce(json_extract(record,'$.review_id'),''), coalesce(json_extract(record,'$.reason_code'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`,
		requestID, participant).Scan(&out.EventID, &out.BlockSource, &out.ReviewID, &out.ReasonCode)
	if errors.Is(err, sql.ErrNoRows) {
		return participantBlockOrigin{}, nil
	}
	if err != nil {
		return participantBlockOrigin{}, err
	}
	out.Known = true
	return out, nil
}

// resolveEffectiveProfileOverrideTx loads the highest-precedence per-request
// ACP profile override for (requestID, participant):
//  1. participant-specific override (scope_kind='participant', scope_value=participant)
//  2. role-level override (scope_kind='role', scope_value='coordinator'|'developer')
//  3. nil (use project default binding)
func resolveEffectiveProfileOverrideTx(ctx context.Context, tx *sql.Tx, requestID, participant string) (*domain.RequestProfileOverride, error) {
	hasTbl, err := hasTable(ctx, tx, "request_profile_overrides")
	if err != nil || !hasTbl {
		return nil, err
	}
	role := domain.ExecutorRoleDeveloper
	if participant == domain.Coordinator {
		role = domain.ExecutorRoleCoordinator
	}
	var out domain.RequestProfileOverride
	err = tx.QueryRowContext(ctx, `SELECT request_id,scope_kind,scope_value,profile_name,profile_version,attempt_no,updated_at
 FROM request_profile_overrides
 WHERE request_id=? AND ((scope_kind='participant' AND scope_value=?) OR (scope_kind='role' AND scope_value=?))
 ORDER BY CASE WHEN scope_kind='participant' THEN 0 ELSE 1 END
 LIMIT 1`, requestID, participant, role).Scan(
		&out.RequestID, &out.ScopeKind, &out.ScopeValue,
		&out.ProfileName, &out.ProfileVersion, &out.AttemptNo, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// EffectiveProfileOverride returns the highest-precedence per-request ACP
// profile override currently active for (requestID, participant), or nil when
// the participant uses the project binding default.
func (s *Store) EffectiveProfileOverride(ctx context.Context, requestID, participant string) (*domain.RequestProfileOverride, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	ov, err := resolveEffectiveProfileOverrideTx(ctx, tx, requestID, participant)
	if err != nil {
		return nil, err
	}
	return ov, tx.Commit()
}

// RequestProfileOverrides lists every per-request ACP profile override stored
// for requestID ordered by scope kind and scope value.
func (s *Store) RequestProfileOverrides(ctx context.Context, requestID string) ([]domain.RequestProfileOverride, error) {
	if !observerUUID(requestID) {
		return nil, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out, err := loadRequestProfileOverridesTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func loadRequestProfileOverridesTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestProfileOverride, error) {
	hasTbl, err := hasTable(ctx, tx, "request_profile_overrides")
	if err != nil || !hasTbl {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT request_id,scope_kind,scope_value,profile_name,profile_version,attempt_no,updated_at
 FROM request_profile_overrides WHERE request_id=? ORDER BY scope_kind, scope_value`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.RequestProfileOverride
	for rows.Next() {
		var item domain.RequestProfileOverride
		if err := rows.Scan(&item.RequestID, &item.ScopeKind, &item.ScopeValue, &item.ProfileName, &item.ProfileVersion, &item.AttemptNo, &item.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func validateSwitchExecutorArgs(target RequestTarget, key string, in domain.SwitchExecutorInput) (scopeKind, scopeValue string, err error) {
	if target.Actor != domain.RequestOwner {
		return "", "", requestDenied()
	}
	if !observerUUID(key) {
		return "", "", domain.Invalid("canonical idempotency UUID required")
	}
	if !observerUUID(target.RequestID) {
		return "", "", domain.Invalid("canonical request UUID required")
	}
	if !domain.ValidProfileName(in.Profile) {
		return "", "", domain.Invalid("valid profile name required")
	}
	if in.Version != "" && !domain.ValidProfileVersion(in.Version) {
		return "", "", domain.Invalid("valid 64-hex profile version required")
	}
	if in.ExpectedBlockEventID != "" && !observerUUID(in.ExpectedBlockEventID) {
		return "", "", domain.Invalid("canonical expected_block_event_id UUID required")
	}
	if in.Role != "" && in.CardID != "" {
		return "", "", domain.Invalid("specify either role or card_id, not both")
	}
	if in.CardID != "" {
		if !observerUUID(in.CardID) {
			return "", "", domain.Invalid("canonical card_id UUID required")
		}
		return domain.ProfileOverrideScopeParticipant, in.CardID, nil
	}
	role := in.Role
	if role == "" {
		role = domain.ExecutorRoleDeveloper
	}
	if role != domain.ExecutorRoleDeveloper && role != domain.ExecutorRoleCoordinator {
		return "", "", domain.Invalid("role must be developer or coordinator")
	}
	return domain.ProfileOverrideScopeRole, role, nil
}

func switchExecutorMutation(target RequestTarget, key string, in domain.SwitchExecutorInput) Mutation {
	return Mutation{
		Key:    key,
		Method: "ACP",
		Path:   "switch-executor",
		Hash: observerHash(struct {
			Target RequestTarget
			Input  domain.SwitchExecutorInput
		}{target, in}),
	}
}

type switchParticipantState struct {
	participant string
	phase       string
}

func loadAffectedSwitchParticipantsTx(ctx context.Context, tx *sql.Tx, requestID, scopeKind, scopeValue string) ([]switchParticipantState, error) {
	if scopeKind == domain.ProfileOverrideScopeParticipant {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND id=?)`, requestID, scopeValue).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, &domain.Error{Code: "not_found", Message: "card not found in request"}
		}
		var phase string
		err := tx.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, requestID, scopeValue).Scan(&phase)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []switchParticipantState{{participant: scopeValue, phase: phase}}, nil
	}
	if scopeValue == domain.ExecutorRoleCoordinator {
		var phase string
		err := tx.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, requestID, domain.Coordinator).Scan(&phase)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []switchParticipantState{{participant: domain.Coordinator, phase: phase}}, nil
	}
	// Role-level developer switch affects ONLY developer cards without a dedicated card-level override.
	rows, err := tx.QueryContext(ctx, `SELECT a.participant, a.phase
 FROM acp_assignments a
 WHERE a.request_id=? AND a.participant!=?
   AND NOT EXISTS (
     SELECT 1 FROM request_profile_overrides o
     WHERE o.request_id=a.request_id AND o.scope_kind='participant' AND o.scope_value=a.participant
   )
 ORDER BY a.rowid`, requestID, domain.Coordinator)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []switchParticipantState
	for rows.Next() {
		var st switchParticipantState
		if err := rows.Scan(&st.participant, &st.phase); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

func checkSwitchExecutorFencesTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, scopeKind, scopeValue string,
	affected []switchParticipantState,
) error {
	for _, st := range affected {
		if st.phase == "setup" || st.phase == "running" {
			return domain.Conflict("targeted executor turn is currently active; wait for it to stop before switching")
		}
	}
	var openIntent bool
	switch {
	case scopeKind == domain.ProfileOverrideScopeParticipant:
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM candidate_commit_intents WHERE request_id=? AND card_id=? AND status IN ('submitted','prepared'))`, requestID, scopeValue).Scan(&openIntent)
		if err != nil {
			return err
		}
	case scopeValue == domain.ExecutorRoleCoordinator:
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM candidate_commit_intents WHERE request_id=? AND status IN ('submitted','prepared'))`, requestID).Scan(&openIntent)
		if err != nil {
			return err
		}
	default:
		// Role-level developer switch fences open candidate commits on non-overridden cards.
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM candidate_commit_intents ci
 WHERE ci.request_id=? AND ci.status IN ('submitted','prepared')
   AND NOT EXISTS (
     SELECT 1 FROM request_profile_overrides o
     WHERE o.request_id=ci.request_id AND o.scope_kind='participant' AND o.scope_value=ci.card_id
   )
)`, requestID).Scan(&openIntent)
		if err != nil {
			return err
		}
	}
	if openIntent {
		return domain.Conflict("an open candidate commit intent is in progress; wait for completion before switching")
	}
	return nil
}

type switchUnblockTarget struct {
	participant  string
	blockEventID string
}

func planSwitchExecutorUnblocksTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, expectedBlockEventID string,
	affected []switchParticipantState,
) (unblock []switchUnblockTarget, resetOnly []string, err error) {
	matchedExpected := false
	for _, st := range affected {
		if st.phase != "blocked" {
			resetOnly = append(resetOnly, st.participant)
			continue
		}
		origin, oErr := lookupLatestParticipantBlockOriginTx(ctx, tx, requestID, st.participant)
		if oErr != nil {
			return nil, nil, oErr
		}
		if !origin.Known || origin.BlockSource != domain.RequestBlockSourceACP {
			src := origin.BlockSource
			if src == "" {
				src = "unknown"
			}
			return nil, nil, domain.Conflict("cannot unblock participant blocked by non-ACP gate (" + src + ")")
		}
		if origin.ReasonCode == domain.RequestBlockReasonReviewRoundLimit {
			return nil, nil, domain.Conflict("cannot unblock participant blocked by review round limit; use review-continue or close-external")
		}
		if isTechOpBlock, tErr := eventOwnedByTechOpTx(ctx, tx, requestID, origin.EventID); tErr != nil {
			return nil, nil, tErr
		} else if isTechOpBlock {
			return nil, nil, domain.Conflict("cannot unblock participant blocked by technical operation; retry the technical operation explicitly")
		}
		if expectedBlockEventID == "" {
			return nil, nil, domain.Conflict("expected_block_event_id required to unblock active ACP block")
		}
		if origin.EventID != expectedBlockEventID {
			return nil, nil, domain.Conflict("expected_block_event_id does not match current active ACP block")
		}
		matchedExpected = true
		unblock = append(unblock, switchUnblockTarget{participant: st.participant, blockEventID: origin.EventID})
	}
	if expectedBlockEventID != "" && !matchedExpected {
		return nil, nil, domain.Conflict("expected_block_event_id is not an active ACP block for targeted participant")
	}
	return unblock, resetOnly, nil
}

func nextOverrideAttemptNoTx(ctx context.Context, tx *sql.Tx, requestID, scopeKind, scopeValue string) (int64, error) {
	var maxAttempt int64 = 1
	bump := func(v int64) {
		if v > maxAttempt {
			maxAttempt = v
		}
	}
	var cur int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(attempt_no,0) FROM request_profile_overrides WHERE request_id=? AND scope_kind=? AND scope_value=?`,
		requestID, scopeKind, scopeValue).Scan(&cur); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	bump(cur)
	if scopeKind == domain.ProfileOverrideScopeParticipant {
		role := domain.ExecutorRoleDeveloper
		if scopeValue == domain.Coordinator {
			role = domain.ExecutorRoleCoordinator
		}
		var roleAttempt int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(attempt_no,0) FROM request_profile_overrides WHERE request_id=? AND scope_kind='role' AND scope_value=?`,
			requestID, role).Scan(&roleAttempt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		bump(roleAttempt)
		var turnAttempt int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(attempt_no),0) FROM acp_turns WHERE request_id=? AND participant=?`,
			requestID, scopeValue).Scan(&turnAttempt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		bump(turnAttempt)
	} else {
		var turnAttempt int64
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(attempt_no),0) FROM acp_turns WHERE request_id=? AND role=?`,
			requestID, scopeValue).Scan(&turnAttempt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		bump(turnAttempt)
	}
	return maxAttempt + 1, nil
}

func upsertRequestProfileOverrideTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, scopeKind, scopeValue string,
	resolved SwitchExecutorResolvedProfile,
	now string,
) (domain.RequestProfileOverride, error) {
	nextAttempt, err := nextOverrideAttemptNoTx(ctx, tx, requestID, scopeKind, scopeValue)
	if err != nil {
		return domain.RequestProfileOverride{}, err
	}
	override := domain.RequestProfileOverride{
		RequestID:      requestID,
		ScopeKind:      scopeKind,
		ScopeValue:     scopeValue,
		ProfileName:    resolved.Name,
		ProfileVersion: resolved.Version,
		AttemptNo:      nextAttempt,
		UpdatedAt:      now,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO request_profile_overrides(
 request_id,scope_kind,scope_value,profile_name,profile_version,attempt_no,updated_at
) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(request_id, scope_kind, scope_value) DO UPDATE SET
 profile_name=excluded.profile_name,
 profile_version=excluded.profile_version,
 attempt_no=excluded.attempt_no,
 updated_at=excluded.updated_at`,
		override.RequestID, override.ScopeKind, override.ScopeValue,
		override.ProfileName, override.ProfileVersion, override.AttemptNo, override.UpdatedAt,
	)
	return override, err
}

func applySwitchExecutorAssignmentsTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, now string,
	unblock []switchUnblockTarget,
	resetOnly []string,
) error {
	for _, u := range unblock {
		res, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET phase='idle', claim='', session='', profile_key='',
     wake=wake+1, directed=1, handed_off=0,
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='blocked'`, requestID, u.participant)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return domain.Conflict("participant block state changed concurrently")
		}
		if err := recordRequestBlockResolutionTx(ctx, tx, requestID, u.blockEventID, u.participant, now, domain.RequestOwner, "switch_executor"); err != nil {
			return err
		}
		if err := clearParticipantBlockBookkeepingTx(ctx, tx, requestID, u.participant, now); err != nil {
			return err
		}
	}
	for _, p := range resetOnly {
		res, err := tx.ExecContext(ctx, `UPDATE acp_assignments
 SET session='', profile_key='',
     setup_retry_count=0, setup_retry_after_ms=NULL, setup_missing_model_retries=0
 WHERE request_id=? AND participant=? AND phase='idle'`, requestID, p)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return domain.Conflict("participant state changed concurrently")
		}
	}
	return nil
}

func clearParticipantBlockBookkeepingTx(ctx context.Context, tx *sql.Tx, requestID, participant, now string) error {
	if err := supersedeParticipantBlockNotificationsTx(ctx, tx, requestID, participant, now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockReactionsTx(ctx, tx, requestID, participant, now, domain.BlockReactionSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockCallbacksTx(ctx, tx, requestID, participant, now, domain.CallbackSupersededBlockCleared); err != nil {
		return err
	}
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil || !hasTurns {
		return err
	}
	hasRecoveryCol, err := hasColumn(ctx, tx, "acp_turns", "recovery_mode")
	if err != nil {
		return err
	}
	if hasRecoveryCol {
		_, err = tx.ExecContext(ctx, "UPDATE acp_turns SET unblocked_at=?, recovery_mode='owner_unblock' WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL", now, requestID, participant)
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE acp_turns SET unblocked_at=? WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL", now, requestID, participant)
	return err
}

func validateSwitchTargetAndFencesTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	target RequestTarget,
	scopeKind, scopeValue, expectedBlockEventID, now string,
) (t requestTx, unblock []switchUnblockTarget, resetOnly []string, err error) {
	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", target.RequestID))
	if err != nil {
		return requestTx{}, nil, nil, err
	}
	t = requestTx{ctx: ctx, tx: tx, RequestTarget: target, request: req, now: now, callbackClients: clients}
	if err := t.requireSupportedProtocol(); err != nil {
		return requestTx{}, nil, nil, err
	}
	if err := t.writableProject(req.ProjectID); err != nil {
		return requestTx{}, nil, nil, err
	}
	if req.State != "todo" && req.State != "in_progress" {
		return requestTx{}, nil, nil, domain.Conflict("request must be todo or in_progress to switch executor")
	}
	affected, err := loadAffectedSwitchParticipantsTx(ctx, tx, target.RequestID, scopeKind, scopeValue)
	if err != nil {
		return requestTx{}, nil, nil, err
	}
	if err := checkSwitchExecutorFencesTx(ctx, tx, target.RequestID, scopeKind, scopeValue, affected); err != nil {
		return requestTx{}, nil, nil, err
	}
	unblock, resetOnly, err = planSwitchExecutorUnblocksTx(ctx, tx, target.RequestID, expectedBlockEventID, affected)
	if err != nil {
		return requestTx{}, nil, nil, err
	}
	return t, unblock, resetOnly, nil
}

// SwitchRequestExecutor records a per-request (role-level or card-level) ACP
// profile override inside an active Request, resets sessions for affected
// participants, and selectively unblocks ONLY affected participants whose
// latest active block originated from ACP (never clearing revmux or acceptance
// check blocks, and guarding against ABA blocks via expected_block_event_id).
func (s *Store) SwitchRequestExecutor(
	ctx context.Context,
	target RequestTarget,
	key string,
	in domain.SwitchExecutorInput,
	resolveProfile func() (SwitchExecutorResolvedProfile, error),
) (Result, error) {
	scopeKind, scopeValue, err := validateSwitchExecutorArgs(target, key, in)
	if err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := switchExecutorMutation(target, key, in)
	if replay, found, rErr := resultReplay(ctx, tx, m, false); rErr != nil {
		return Result{}, rErr
	} else if found {
		return replay, nil
	}
	if resolveProfile == nil {
		return Result{}, domain.Conflict("ACP profile catalog is unavailable")
	}
	resolved, err := resolveProfile()
	if err != nil {
		return Result{}, err
	}
	if resolved.Name != in.Profile || !domain.ValidProfileVersion(resolved.Version) {
		return Result{}, domain.Conflict("resolved ACP profile does not match requested profile/version")
	}

	now := s.acpNow().UTC().Format(time.RFC3339Nano)
	t, unblock, resetOnly, err := validateSwitchTargetAndFencesTx(ctx, tx, s.CallbackClients(), target, scopeKind, scopeValue, in.ExpectedBlockEventID, now)
	if err != nil {
		return Result{}, err
	}
	override, err := upsertRequestProfileOverrideTx(ctx, tx, target.RequestID, scopeKind, scopeValue, resolved, now)
	if err != nil {
		return Result{}, err
	}
	if err := applySwitchExecutorAssignmentsTx(ctx, tx, target.RequestID, now, unblock, resetOnly); err != nil {
		return Result{}, err
	}
	unblockParticipants := make([]string, len(unblock))
	for i, u := range unblock {
		unblockParticipants[i] = u.participant
	}
	return commitSwitchExecutorReceiptTx(ctx, tx, &t, m, override, unblockParticipants, resetOnly, now)
}

func commitSwitchExecutorReceiptTx(
	ctx context.Context,
	tx *sql.Tx,
	t *requestTx,
	m Mutation,
	override domain.RequestProfileOverride,
	unblock, resetOnly []string,
	now string,
) (Result, error) {
	note := domain.ChannelMessage{
		ID:        uuid.NewV4().String(),
		RequestID: t.RequestID,
		Author:    "arteld",
		Recipient: domain.RequestOwner,
		Text:      fmt.Sprintf("Switched ACP executor (%s=%s) to profile %s (attempt %d); unblocked=%d reset=%d.", override.ScopeKind, override.ScopeValue, override.ProfileName, override.AttemptNo, len(unblock), len(resetOnly)),
		CreatedAt: now,
	}
	if err := t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, t.RequestID); err != nil {
		return Result{}, err
	}
	out := domain.SwitchExecutorResult{
		ID:                    note.ID,
		Override:              override,
		UnblockedParticipants: slices.Clone(unblock),
		ResetParticipants:     slices.Clone(resetOnly),
	}
	if out.UnblockedParticipants == nil {
		out.UnblockedParticipants = []string{}
	}
	if out.ResetParticipants == nil {
		out.ResetParticipants = []string{}
	}
	body, err := json.Marshal(out)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusOK, Body: body}
	if err := resultReceipt(ctx, tx, m, res); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}
