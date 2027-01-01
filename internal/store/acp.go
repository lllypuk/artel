package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	DefaultACPSetupMaxRetries       = 2
	MaxACPMissingModelOptionRetries = 1
	DefaultACPSetupRetryDelay       = 2 * time.Second
	MaxACPSetupRetryDelay           = 30 * time.Second

	ACPRecoveryModeSetupRetry             = "automatic_setup_retry"
	ACPRecoveryModeSetupMissingModelRetry = "automatic_setup_missing_model_retry"
	ACPRecoveryModeRestartRequeue         = "automatic_restart_requeue"
	ACPRecoveryModeOwnerUnblock           = "owner_unblock"
)

func isAutomaticSetupRetryMode(mode string) bool {
	return mode == ACPRecoveryModeSetupRetry || mode == ACPRecoveryModeSetupMissingModelRetry
}

// ACPSetupRetryPolicy bounds live and restart setup recovery strictly before
// StartACPPrompt transitions an assignment from setup to running.
type ACPSetupRetryPolicy struct {
	MaxRetries int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
}

// DefaultACPSetupRetryPolicy returns the conservative finite retry budget and
// exponential backoff shared across coordinator and developer ACP profiles.
func DefaultACPSetupRetryPolicy() ACPSetupRetryPolicy {
	return ACPSetupRetryPolicy{
		MaxRetries: DefaultACPSetupMaxRetries,
		BaseDelay:  DefaultACPSetupRetryDelay,
		MaxDelay:   MaxACPSetupRetryDelay,
	}
}

func (p ACPSetupRetryPolicy) normalize() ACPSetupRetryPolicy {
	if p.MaxRetries < 0 {
		p.MaxRetries = 0
	}
	if p.BaseDelay < 0 {
		p.BaseDelay = 0
	}
	if p.MaxDelay < p.BaseDelay {
		p.MaxDelay = p.BaseDelay
	}
	return p
}

func (p ACPSetupRetryPolicy) delayForRetry(retryNum int) time.Duration {
	p = p.normalize()
	if p.BaseDelay <= 0 || retryNum <= 0 {
		return 0
	}
	delay := p.BaseDelay
	for i := 1; i < retryNum; i++ {
		if delay >= p.MaxDelay/2 {
			return p.MaxDelay
		}
		delay *= 2
	}
	if delay > p.MaxDelay {
		return p.MaxDelay
	}
	return delay
}

// SetACPSetupRetryPolicy overrides the store's pre-prompt retry policy.
func (s *Store) SetACPSetupRetryPolicy(policy ACPSetupRetryPolicy) {
	s.acpMu.Lock()
	defer s.acpMu.Unlock()
	s.acpRetryPolicy = policy.normalize()
}

// SetACPClock overrides the UTC clock used for ACP claim and retry backoff.
func (s *Store) SetACPClock(clock func() time.Time) {
	s.acpMu.Lock()
	defer s.acpMu.Unlock()
	if clock == nil {
		s.acpClock = time.Now
		return
	}
	s.acpClock = clock
}

func (s *Store) acpNow() time.Time {
	s.acpMu.Lock()
	clock := s.acpClock
	s.acpMu.Unlock()
	if clock == nil {
		return time.Now().UTC()
	}
	return clock().UTC()
}

func (s *Store) acpSetupRetryPolicy() ACPSetupRetryPolicy {
	s.acpMu.Lock()
	p := s.acpRetryPolicy
	s.acpMu.Unlock()
	return p.normalize()
}

func migrateACPRecovery(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 17 {
		cols := []struct {
			table, column, ddl string
		}{
			{"acp_assignments", "setup_retry_count", "ALTER TABLE acp_assignments ADD COLUMN setup_retry_count INTEGER NOT NULL DEFAULT 0 CHECK(setup_retry_count >= 0)"},
			{"acp_assignments", "setup_retry_after_ms", "ALTER TABLE acp_assignments ADD COLUMN setup_retry_after_ms INTEGER CHECK(setup_retry_after_ms IS NULL OR setup_retry_after_ms >= 0)"},
			{"acp_turns", "recovery_mode", "ALTER TABLE acp_turns ADD COLUMN recovery_mode TEXT CHECK(recovery_mode IS NULL OR recovery_mode IN ('automatic_setup_retry','automatic_restart_requeue','owner_unblock'))"},
		}
		for _, c := range cols {
			ok, err := hasColumn(ctx, tx, c.table, c.column)
			if err != nil {
				return fmt.Errorf("check ACP recovery column %s.%s: %w", c.table, c.column, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
					return fmt.Errorf("add ACP recovery column %s.%s: %w", c.table, c.column, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE acp_turns SET recovery_mode='automatic_restart_requeue'
 WHERE recovery_mode IS NULL AND phase='setup' AND outcome='interrupted' AND failure_kind='daemon_restart' AND blocked=0;
UPDATE acp_turns SET recovery_mode='owner_unblock'
 WHERE recovery_mode IS NULL AND blocked=1 AND unblocked_at IS NOT NULL;
PRAGMA user_version=17;`); err != nil {
			return fmt.Errorf("upgrade ACP recovery schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,participant,setup_retry_count,setup_retry_after_ms FROM acp_assignments LIMIT 0",
		"SELECT claim_id,recovery_mode FROM acp_turns LIMIT 0",
	}, "invalid ACP recovery schema")
}

func upgradeACPTurnsRecoveryModeCheckTx(ctx context.Context, tx *sql.Tx) error {
	var tableSQL string
	err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='acp_turns'").Scan(&tableSQL)
	if err != nil {
		return fmt.Errorf("inspect acp_turns schema: %w", err)
	}
	if strings.Contains(tableSQL, ACPRecoveryModeSetupMissingModelRetry) {
		return nil
	}
	for _, stmt := range []string{
		"ALTER TABLE acp_turns ADD COLUMN recovery_mode_v22 TEXT CHECK(recovery_mode_v22 IS NULL OR recovery_mode_v22 IN ('automatic_setup_retry','automatic_setup_missing_model_retry','automatic_restart_requeue','owner_unblock'))",
		"UPDATE acp_turns SET recovery_mode_v22 = recovery_mode",
		"ALTER TABLE acp_turns DROP COLUMN recovery_mode",
		"ALTER TABLE acp_turns RENAME COLUMN recovery_mode_v22 TO recovery_mode",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("upgrade acp_turns recovery_mode constraint: %w", err)
		}
	}
	return nil
}

func upgradeACPTurnsAdapterCheckTx(ctx context.Context, tx *sql.Tx) error {
	var tableSQL string
	err := tx.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type='table' AND name='acp_turns'").Scan(&tableSQL)
	if err != nil {
		return fmt.Errorf("inspect acp_turns schema: %w", err)
	}
	if strings.Contains(tableSQL, "'claude'") {
		return nil
	}
	for _, stmt := range []string{
		"ALTER TABLE acp_turns ADD COLUMN adapter_v24 TEXT CHECK(adapter_v24 IS NULL OR adapter_v24 IN ('codex','agy','pi','claude'))",
		"UPDATE acp_turns SET adapter_v24 = adapter",
		"ALTER TABLE acp_turns DROP COLUMN adapter",
		"ALTER TABLE acp_turns RENAME COLUMN adapter_v24 TO adapter",
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("upgrade acp_turns adapter constraint: %w", err)
		}
	}
	return nil
}

func migrateACPClaudeAdapter(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 24 {
		if err := upgradeACPTurnsAdapterCheckTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=24;"); err != nil {
			return fmt.Errorf("upgrade ACP adapter schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT claim_id,adapter FROM acp_turns LIMIT 0",
	}, "invalid ACP adapter schema")
}

func migrateACPModelOptionRecovery(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 22 {
		ok, err := hasColumn(ctx, tx, "acp_assignments", "setup_missing_model_retries")
		if err != nil {
			return fmt.Errorf("check ACP model option recovery column: %w", err)
		}
		if !ok {
			if _, err := tx.ExecContext(ctx, "ALTER TABLE acp_assignments ADD COLUMN setup_missing_model_retries INTEGER NOT NULL DEFAULT 0 CHECK(setup_missing_model_retries >= 0)"); err != nil {
				return fmt.Errorf("add ACP model option recovery column: %w", err)
			}
		}
		if err := upgradeACPTurnsRecoveryModeCheckTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=22;"); err != nil {
			return fmt.Errorf("upgrade ACP model option recovery schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,participant,setup_missing_model_retries FROM acp_assignments LIMIT 0",
		"SELECT claim_id,recovery_mode FROM acp_turns LIMIT 0",
	}, "invalid ACP model option recovery schema")
}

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
PRAGMA user_version=9;`); err != nil {
			return err
		}
		if version == 8 {
			if err := reconcileV8Reviews(ctx, tx); err != nil {
				return err
			}
		}
	}
	if version < 10 {
		if _, err := tx.ExecContext(ctx, acpTurnsSchema); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,participant,wake,consumed,claim_wake,directed,phase,claim,handed_off,session,profile_key FROM acp_assignments LIMIT 0",
		"SELECT request_id,project_id,workspace,last_turn,served FROM acp_request_queue LIMIT 0",
		"SELECT claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,prompt_started_at,ended_at,reconciled_at,duration_ms,setup_ms,prompt_ms,outcome,failure_kind,stop_reason,handed_off,blocked,unblocked_at,session_reused,adapter,adapter_version,profile_key,configured_model,configured_level_id,configured_level_value,usage_model_calls,usage_input_tokens,usage_output_tokens,usage_cached_read_tokens,usage_cached_write_tokens,usage_thought_tokens,usage_total_tokens,usage_cost_amount,usage_cost_currency FROM acp_turns LIMIT 0",
		"SELECT request_id,participant,session_key,cumulative_cost_amount,cumulative_cost_currency,clean FROM acp_session_usage LIMIT 0",
	}, "invalid ACP assignment schema")
}

// schedule runs in the same transaction as the authenticated action and receipt.
// Duplicate deliveries therefore neither double-wake nor release another claim.
func (t *requestTx) enqueueCreatedRequestTx(v domain.Request) (string, error) {
	t.RequestID = v.ID
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_request_queue(request_id,project_id,workspace,last_turn)
 SELECT ?,p.id,p.root_path,max(
  coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=p.id),0),
  coalesce((SELECT max(queue_turn) FROM background_operations WHERE project_id=p.id),0)
 )
 FROM projects p WHERE p.id=?`, v.ID, v.ProjectID); err != nil {
		return "", err
	}
	switch {
	case v.IsDirectMode():
		return "", nil
	case v.PlanApproval != nil && v.PlanApproval.Required:
		_, err := t.tx.ExecContext(t.ctx,
			"INSERT OR IGNORE INTO acp_assignments(request_id,participant,wake,consumed) VALUES(?,?,0,0)",
			v.ID, domain.Coordinator,
		)
		return "", err
	default:
		return domain.Coordinator, nil
	}
}

func (t *requestTx) schedule(value any, in RequestInput) error {
	if message, ok := value.(domain.ChannelMessage); ok {
		return t.scheduleChannelMessageTx(message)
	}
	var recipient, messageID string
	var handoff bool
	var completed bool
	switch v := value.(type) {
	case domain.Request:
		if t.Action == "create" {
			var err error
			recipient, err = t.enqueueCreatedRequestTx(v)
			if err != nil {
				return err
			}
		}
		handoff = t.Action == "close"
		completed = handoff
	case domain.FollowUpCreateResult:
		t.RequestID = v.Request.ID
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_request_queue(request_id,project_id,workspace,last_turn)
 SELECT ?,p.id,p.root_path,max(
  coalesce((SELECT max(last_turn) FROM acp_request_queue WHERE project_id=p.id),0),
  coalesce((SELECT max(queue_turn) FROM background_operations WHERE project_id=p.id),0)
 )
 FROM projects p WHERE p.id=?`, v.Request.ID, v.Request.ProjectID); err != nil {
			return err
		}
		if !v.Request.IsDirectMode() {
			recipient = domain.Coordinator
		}
	case domain.RequestCard:
		var err error
		recipient, handoff, completed, err = t.cardSchedule(v, in)
		if err != nil {
			return err
		}
		if t.request.IsDirectMode() && recipient == domain.Coordinator {
			recipient = ""
		}
	case domain.RequestDecision:
		recipient, handoff, completed = t.decisionSchedule(v)
	case domain.RequestReview, domain.CardReview:
		handoff = true
		completed = true
	case []domain.AcceptanceCheckRun, []domain.CardAcceptanceRun:
		handoff = true
		completed = true
	}
	if recipient != "" && recipient != domain.RequestOwner {
		if err := t.wakeScheduledRecipient(recipient, messageID); err != nil {
			return err
		}
	}
	if handoff {
		_, err := t.tx.ExecContext(t.ctx, "UPDATE acp_assignments SET handed_off=max(handed_off,1+?) WHERE request_id=? AND participant=? AND phase='running'", completed, t.RequestID, t.Actor)
		return err
	}
	return nil
}

func (t *requestTx) decisionSchedule(v domain.RequestDecision) (recipient string, handoff, completed bool) {
	if t.Action == "answer" {
		recipient = v.Author
	}
	return recipient, true, t.Action == "ask" && t.request.IsDirectMode()
}

func (t *requestTx) wakeScheduledRecipient(recipient, messageID string) error {
	if t.Action == "answer" && t.request.IsDirectMode() {
		return t.wakeDirectDecisionRecipient(recipient)
	}
	return t.wakeRecipient(recipient, messageID)
}

func (t *requestTx) directCardInNonRunnableStage(cardID string) (bool, error) {
	if !observerUUID(cardID) {
		return false, nil
	}
	card, err := t.card(cardID)
	if err != nil {
		var dErr *domain.Error
		if errors.As(err, &dErr) && dErr.Code == "not_found" {
			return false, nil
		}
		return false, err
	}
	if card.State == "planned" || card.State == "development" {
		return false, nil
	}
	if card.ReviewStatus == domain.CardReviewStatusReworkRequested {
		return false, nil
	}
	return true, nil
}

func (t *requestTx) wakeDirectDecisionRecipient(recipient string) error {
	nonRunnable, err := t.directCardInNonRunnableStage(recipient)
	if err != nil {
		return err
	}
	if nonRunnable {
		// On a submitted/accepted card eligibleACP skips normal wakes, so mark
		// directed=1 so the developer receives the owner's answer and direct
		// orchestration stays paused until that turn completes.
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,directed,phase) VALUES(?,?,1,1,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+1, directed=1`, t.RequestID, recipient)
		return err
	}
	return t.wakeRecipient(recipient, "")
}

// scheduleChannelMessageTx applies the standard addressed-message scheduling in
// the caller's active transaction: only the recipient is woken (owner messages
// alone release a blocked assignment) and the author's running turn records a
// handoff.
func (t *requestTx) scheduleChannelMessageTx(message domain.ChannelMessage) error {
	if message.Recipient != "" && message.Recipient != domain.RequestOwner {
		if err := t.wakeRecipient(message.Recipient, message.ID); err != nil {
			return err
		}
	}
	if t.request.IsDirectMode() && message.Recipient == domain.RequestOwner {
		// On a submitted/accepted card the developer cannot submit/resubmit, so
		// an owner-directed reply completes the message-only turn cleanly.
		// During implementation/rework, informational owner messages never
		// satisfy handoff.
		nonRunnable, err := t.directCardInNonRunnableStage(t.Actor)
		if err != nil {
			return err
		}
		if !nonRunnable {
			return nil
		}
	}
	_, err := t.tx.ExecContext(t.ctx, "UPDATE acp_assignments SET handed_off=max(handed_off,1+?) WHERE request_id=? AND participant=? AND phase='running'", false, t.RequestID, t.Actor)
	return err
}

func (t *requestTx) upsertWakeAssignment(recipient string, isOwnerMsg bool) error {
	hasRetryCols, err := hasColumn(t.ctx, t.tx, "acp_assignments", "setup_retry_count")
	if err != nil {
		return err
	}
	hasMissingModelCol, err := hasColumn(t.ctx, t.tx, "acp_assignments", "setup_missing_model_retries")
	if err != nil {
		return err
	}
	switch {
	case hasRetryCols && hasMissingModelCol:
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,directed) VALUES(?,?,?,?)
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+excluded.wake,
   directed=max(directed,excluded.directed),
   phase=CASE WHEN phase='blocked' AND ? THEN 'idle' ELSE phase END,
   setup_retry_count=CASE WHEN phase='blocked' AND ? THEN 0 ELSE setup_retry_count END,
   setup_missing_model_retries=CASE WHEN phase='blocked' AND ? THEN 0 ELSE setup_missing_model_retries END,
   setup_retry_after_ms=CASE WHEN phase='blocked' AND ? THEN NULL ELSE setup_retry_after_ms END`, t.RequestID, recipient, t.Action != "message", t.Action == "message", isOwnerMsg, isOwnerMsg, isOwnerMsg, isOwnerMsg)
	case hasRetryCols:
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,directed) VALUES(?,?,?,?)
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+excluded.wake,
   directed=max(directed,excluded.directed),
   phase=CASE WHEN phase='blocked' AND ? THEN 'idle' ELSE phase END,
   setup_retry_count=CASE WHEN phase='blocked' AND ? THEN 0 ELSE setup_retry_count END,
   setup_retry_after_ms=CASE WHEN phase='blocked' AND ? THEN NULL ELSE setup_retry_after_ms END`, t.RequestID, recipient, t.Action != "message", t.Action == "message", isOwnerMsg, isOwnerMsg, isOwnerMsg)
	default:
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,directed) VALUES(?,?,?,?)
   ON CONFLICT(request_id,participant) DO UPDATE SET wake=wake+excluded.wake,
   directed=max(directed,excluded.directed),
   phase=CASE WHEN phase='blocked' AND ? THEN 'idle' ELSE phase END`, t.RequestID, recipient, t.Action != "message", t.Action == "message", isOwnerMsg)
	}
	return err
}

func (t *requestTx) canOwnerMessageReleaseBlockTx(recipient string) (bool, error) {
	if t.Actor != domain.RequestOwner || t.Action != "message" {
		return false, nil
	}
	if t.request.UsesTaskResult() && observerUUID(recipient) {
		if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, recipient); err != nil {
			return false, err
		} else if stop != nil {
			return false, nil
		}
	}
	return true, nil
}

func (t *requestTx) wakeRecipient(recipient, messageID string) error {
	var wasBlocked bool
	if t.Actor == domain.RequestOwner && t.Action == "message" {
		err := t.tx.QueryRowContext(t.ctx, "SELECT COALESCE((SELECT phase='blocked' FROM acp_assignments WHERE request_id=? AND participant=?),0)", t.RequestID, recipient).Scan(&wasBlocked)
		if err != nil {
			return err
		}
	}
	// Only an owner's addressed message releases a blocked assignment, and
	// NEVER releases an assignment held by an active per-card repeat-cause stop.
	isOwnerMsg, err := t.canOwnerMessageReleaseBlockTx(recipient)
	if err != nil {
		return err
	}
	if err := t.upsertWakeAssignment(recipient, isOwnerMsg); err != nil {
		return err
	}
	if !wasBlocked {
		return nil
	}
	if messageID != "" {
		hasReleasedCol, err := hasColumn(t.ctx, t.tx, "request_channel", "released_block")
		if err != nil {
			return err
		}
		if hasReleasedCol {
			if _, err := t.tx.ExecContext(t.ctx, "UPDATE request_channel SET released_block=1 WHERE id=?", messageID); err != nil {
				return err
			}
		}
	}
	if err := supersedeParticipantBlockNotificationsTx(t.ctx, t.tx, t.RequestID, recipient, t.now, domain.NotificationSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockReactionsTx(t.ctx, t.tx, t.RequestID, recipient, t.now, domain.BlockReactionSupersededBlockCleared); err != nil {
		return err
	}
	if err := supersedeParticipantBlockCallbacksTx(t.ctx, t.tx, t.RequestID, recipient, t.now, domain.CallbackSupersededBlockCleared); err != nil {
		return err
	}
	hasTurns, err := hasTable(t.ctx, t.tx, "acp_turns")
	if err != nil || !hasTurns {
		return err
	}
	hasRecoveryCol, err := hasColumn(t.ctx, t.tx, "acp_turns", "recovery_mode")
	if err != nil {
		return err
	}
	if hasRecoveryCol {
		_, err = t.tx.ExecContext(t.ctx, "UPDATE acp_turns SET unblocked_at=?, recovery_mode='owner_unblock' WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL", t.now, t.RequestID, recipient)
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, "UPDATE acp_turns SET unblocked_at=? WHERE request_id=? AND participant=? AND blocked=1 AND unblocked_at IS NULL", t.now, t.RequestID, recipient)
	return err
}

type handoffState struct {
	requestNotDone       bool
	requestInProgress    bool
	hasBlocked           bool
	hasActiveReview      bool
	hasReviewPause       bool
	hasOpenDecision      bool
	coordHasWake         bool
	hasCards             bool
	hasReviewStageCard   bool
	hasUnfinishedPending bool
	hasDeferredDependent bool
	reviewFlow           bool
	taskResult           bool
	allCardsDone         bool
	hasActiveCardWork    bool
	hasOwnerWaitingCard  bool
	hasDirectedDeveloper bool
	hasRunnableDeveloper bool
}

func (s handoffState) needsDoneWake() bool {
	if !s.requestInProgress || s.hasActiveReview || s.hasOpenDecision || s.coordHasWake {
		return false
	}
	if s.taskResult {
		if s.hasBlocked {
			return false
		}
		if s.hasReviewStageCard {
			return true
		}
		return s.hasCards && (s.allCardsDone || s.hasUnfinishedPending) && !s.hasActiveCardWork && !s.hasRunnableDeveloper
	}
	// Remember ready review work even behind an assignment block. Only
	// eligibleACP decides when the wake can run; a directed reply is not
	// a substitute for re-verification. Legacy review stages meant less.
	if s.reviewFlow && s.hasReviewStageCard {
		return true
	}
	if s.hasReviewPause {
		return false
	}
	if s.hasBlocked {
		return false
	}
	return (s.hasReviewStageCard && !s.hasDirectedDeveloper) || (s.hasCards && !s.hasRunnableDeveloper)
}

func (s handoffState) isStalledHandoff() bool {
	if !s.requestNotDone || s.hasBlocked || s.hasActiveReview || s.hasOpenDecision || s.coordHasWake {
		return false
	}
	if s.taskResult {
		if s.hasActiveCardWork {
			return false
		}
		if s.hasUnfinishedPending && !s.hasRunnableDeveloper {
			return true
		}
		if s.hasOwnerWaitingCard {
			return false
		}
		return s.hasDeferredDependent && !s.hasRunnableDeveloper
	}
	return (s.hasUnfinishedPending || s.hasDeferredDependent) && !s.hasRunnableDeveloper
}

func inspectHandoffStateTx(ctx context.Context, tx *sql.Tx, requestID string) (handoffState, error) {
	return inspectHandoffStateExcludingParticipantTx(ctx, tx, requestID, "")
}

func inspectHandoffStateExcludingParticipantTx(ctx context.Context, tx *sql.Tx, requestID, excludeParticipant string) (handoffState, error) {
	hasPauseTbl, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil {
		return handoffState{}, err
	}
	pauseExpr := "0"
	if hasPauseTbl {
		pauseExpr = `EXISTS(
  SELECT 1 FROM request_review_pauses rp
  WHERE rp.request_id=?1
   AND rp.review_id=(SELECT rv.id FROM request_reviews rv WHERE rv.request_id=?1 ORDER BY rv.round DESC LIMIT 1)
   AND coalesce((SELECT rv.state FROM request_reviews rv WHERE rv.request_id=?1 ORDER BY rv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')
 )`
	}
	hasCardRevTbl, err := hasTable(ctx, tx, "card_reviews")
	if err != nil {
		return handoffState{}, err
	}
	cardReviewStageFilter := "1=1"
	activeCardWorkExpr := "0"
	ownerWaitingCardExpr := "0"
	openDecisionExpr := `EXISTS(SELECT 1 FROM request_decisions d WHERE d.request_id=?1 AND json_extract(d.record,'$.choice')='')`
	if hasCardRevTbl {
		openDecisionExpr = `EXISTS(
  SELECT 1 FROM request_decisions d
  JOIN work_requests r ON r.id=d.request_id
  WHERE d.request_id=?1 AND json_extract(d.record,'$.choice')=''
   AND (
    NOT (` + requestUsesTaskResultSQL + `)
    OR NOT EXISTS (
     SELECT 1 FROM card_reviews crv
     WHERE crv.request_id=?1 AND crv.id=coalesce(json_extract(d.record,'$.review_id'),'')
    )
   )
 )`
		cardReviewStageFilter = `(
    NOT (` + requestUsesTaskResultSQL + `)
    OR (
     NOT EXISTS (SELECT 1 FROM acp_assignments cb WHERE cb.request_id=c.request_id AND cb.participant=c.id AND cb.phase='blocked')
     AND NOT EXISTS (SELECT 1 FROM acp_assignments crun WHERE crun.request_id=c.request_id AND crun.participant=c.id AND crun.participant!=?2 AND crun.phase IN ('setup','running'))
     AND NOT EXISTS (SELECT 1 FROM card_reviews crv WHERE crv.card_id=c.id AND crv.state IN ('pending','running'))
     AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac WHERE cac.card_id=c.id AND cac.state IN ('queued','running') AND cac.superseded_by='')
     AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto WHERE cto.request_id=c.request_id AND cto.card_id=c.id AND cto.status IN ('queued','running'))
     AND NOT EXISTS (
      SELECT 1 FROM card_review_pauses crp
      WHERE crp.card_id=c.id
       AND crp.review_id=(SELECT crv.id FROM card_reviews crv WHERE crv.card_id=c.id ORDER BY crv.round DESC LIMIT 1)
       AND coalesce((SELECT crv.state FROM card_reviews crv WHERE crv.card_id=c.id ORDER BY crv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')
     )
     AND NOT EXISTS (
      SELECT 1 FROM card_review_repeat_stops crr
      WHERE crr.card_id=c.id AND crr.state='active'
     )
     AND NOT EXISTS (
      SELECT 1 FROM request_decisions cd
      JOIN card_reviews crv ON crv.request_id=c.request_id AND crv.id=coalesce(json_extract(cd.record,'$.review_id'),'')
      WHERE cd.request_id=c.request_id AND crv.card_id=c.id AND json_extract(cd.record,'$.choice')=''
     )
    )
   )`
		activeCardWorkExpr = `(
   EXISTS(SELECT 1 FROM acp_assignments dev_act WHERE dev_act.request_id=?1 AND dev_act.participant!='coordinator' AND dev_act.participant!=?2 AND dev_act.phase IN ('setup','running'))
   OR EXISTS(SELECT 1 FROM card_reviews crv WHERE crv.request_id=?1 AND crv.state IN ('pending','running'))
   OR EXISTS(SELECT 1 FROM card_acceptance_runs cac WHERE cac.request_id=?1 AND cac.state IN ('queued','running') AND cac.superseded_by='')
   OR EXISTS(SELECT 1 FROM request_tech_ops cto WHERE cto.request_id=?1 AND cto.status IN ('queued','running'))
   OR EXISTS(SELECT 1 FROM candidate_commit_intents cci WHERE cci.request_id=?1 AND cci.status IN ('submitted','prepared'))
  )`
		ownerWaitingCardExpr = `(
   EXISTS(
    SELECT 1 FROM request_cards cw
    WHERE cw.request_id=?1 AND coalesce(json_extract(cw.record,'$.state'),'')!='done'
     AND (
      coalesce(json_extract(cw.record,'$.state'),'')='pull_request'
      OR EXISTS(SELECT 1 FROM acp_assignments cb WHERE cb.request_id=?1 AND cb.participant=cw.id AND cb.phase='blocked')
      OR EXISTS(
       SELECT 1 FROM card_review_pauses crp
       WHERE crp.card_id=cw.id
        AND crp.review_id=(SELECT crv.id FROM card_reviews crv WHERE crv.card_id=cw.id ORDER BY crv.round DESC LIMIT 1)
        AND coalesce((SELECT crv.state FROM card_reviews crv WHERE crv.card_id=cw.id ORDER BY crv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')
      )
      OR EXISTS(
       SELECT 1 FROM card_review_repeat_stops crr
       WHERE crr.card_id=cw.id AND crr.state='active'
      )
      OR EXISTS(
       SELECT 1 FROM request_decisions cd
       JOIN card_reviews crv ON crv.request_id=?1 AND crv.id=coalesce(json_extract(cd.record,'$.review_id'),'')
       WHERE cd.request_id=?1 AND crv.card_id=cw.id AND json_extract(cd.record,'$.choice')=''
      )
     )
   )
  )`
	}
	var fs handoffState
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND json_extract(r.record,'$.state') IN ('todo','in_progress')),
 EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND json_extract(r.record,'$.state')='in_progress'),
 EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND `+requestUsesReviewFlowSQL+`),
 EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND `+requestUsesTaskResultSQL+`),
 (EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND `+requestUsesTaskResultSQL+` AND EXISTS(SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=?1 AND blocked.participant='coordinator' AND blocked.phase='blocked'))
  OR EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND NOT (`+requestUsesTaskResultSQL+`) AND EXISTS(SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=?1 AND blocked.phase='blocked'))),
 (EXISTS(SELECT 1 FROM request_reviews rv WHERE rv.request_id=?1 AND rv.state IN ('pending','running'))
  OR EXISTS(SELECT 1 FROM request_acceptance_runs ac WHERE ac.request_id=?1 AND ac.state IN ('queued','running') AND ac.superseded_by='')
  OR (EXISTS(SELECT 1 FROM work_requests r WHERE r.id=?1 AND NOT (`+requestUsesTaskResultSQL+`))
      AND EXISTS(SELECT 1 FROM request_tech_ops to_act WHERE to_act.request_id=?1 AND to_act.status IN ('queued','running')))),
 `+pauseExpr+`,
 `+openDecisionExpr+`,
 EXISTS(SELECT 1 FROM acp_assignments coord WHERE coord.request_id=?1 AND coord.participant='coordinator' AND (coord.directed=1 OR coord.wake>coord.consumed)),
 EXISTS(SELECT 1 FROM request_cards c WHERE c.request_id=?1),
 NOT EXISTS(SELECT 1 FROM request_cards c WHERE c.request_id=?1 AND coalesce(json_extract(c.record,'$.state'),'')!='done'),
 `+activeCardWorkExpr+`,
 `+ownerWaitingCardExpr+`,
 EXISTS(
  SELECT 1 FROM request_cards c
  JOIN work_requests r ON r.id=c.request_id
  WHERE c.request_id=?1 AND `+cardReviewStageSQL+`
   AND (
    NOT (`+requestUsesReviewFlowSQL+`)
    OR (
     coalesce(json_extract(c.record,'$.review_status'),'') IN ('`+domain.CardReviewStatusPendingReview+`','`+domain.CardReviewStatusReverifyRequired+`')
     AND `+reviewFlowDependenciesReady+`
     AND `+cardReviewStageFilter+`
    )
   )
 ),
 EXISTS(
  SELECT 1 FROM request_cards c
  JOIN work_requests r ON r.id=c.request_id
  WHERE c.request_id=?1 AND json_extract(c.record,'$.state')!='done' AND `+cardConsultationPending+`
   AND (
    NOT (`+requestUsesTaskResultSQL+`)
    OR NOT EXISTS (
     SELECT 1 FROM acp_assignments crun
     WHERE crun.request_id=c.request_id AND crun.participant=c.id AND crun.participant!=?2 AND crun.phase IN ('setup','running')
    )
   )
 ),
 EXISTS(
  SELECT 1 FROM request_cards c
  JOIN work_requests r ON r.id=c.request_id
  JOIN acp_assignments a ON a.request_id=c.request_id AND a.participant=c.id
  WHERE c.request_id=?1 AND a.phase='idle' AND a.wake>a.consumed
   AND `+developerWorkStageSQL+`
   AND (json_extract(r.record,'$.state')!='in_progress' OR NOT `+dependenciesReady+`)
 ),
 EXISTS(
  SELECT 1 FROM request_cards c
  JOIN work_requests r ON r.id=c.request_id
  JOIN acp_assignments a ON a.request_id=c.request_id AND a.participant=c.id
  WHERE c.request_id=?1 AND json_extract(r.record,'$.state')='in_progress' AND a.phase='idle' AND a.directed=1
 ),
 EXISTS(
  SELECT 1 FROM request_cards c
  JOIN work_requests r ON r.id=c.request_id
  JOIN acp_assignments a ON a.request_id=c.request_id AND a.participant=c.id
  WHERE c.request_id=?1 AND json_extract(r.record,'$.state')='in_progress' AND a.phase IN ('idle','setup','running')
   AND (
    a.directed=1
    OR (
     a.wake>a.consumed
     AND `+developerWorkRunnable+`
    )
   )
 )`, requestID, excludeParticipant).Scan(
		&fs.requestNotDone,
		&fs.requestInProgress,
		&fs.reviewFlow,
		&fs.taskResult,
		&fs.hasBlocked,
		&fs.hasActiveReview,
		&fs.hasReviewPause,
		&fs.hasOpenDecision,
		&fs.coordHasWake,
		&fs.hasCards,
		&fs.allCardsDone,
		&fs.hasActiveCardWork,
		&fs.hasOwnerWaitingCard,
		&fs.hasReviewStageCard,
		&fs.hasUnfinishedPending,
		&fs.hasDeferredDependent,
		&fs.hasDirectedDeveloper,
		&fs.hasRunnableDeveloper,
	)
	return fs, err
}

func (t *requestTx) coordinatorDeferredDoneWake() (string, error) {
	// Inside an active coordinator turn, defer all-done, review-stage, and
	// consultation fallback wake evaluation to FinishACPWithObservation so
	// subsequent actions in the same turn (e.g. adding and addressing a
	// consultation card after accepting the last card) reflect final state.
	var coordRunning bool
	if err := t.tx.QueryRowContext(t.ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant='coordinator' AND phase='running')",
		t.RequestID).Scan(&coordRunning); err != nil {
		return "", err
	}
	if coordRunning {
		return "", nil
	}
	fs, err := inspectHandoffStateTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return "", err
	}
	if fs.needsDoneWake() {
		return domain.Coordinator, nil
	}
	return "", nil
}

func (t *requestTx) restoreDependentWakesTx(acceptedCardID string) error {
	cards, err := t.loadRequestCardsMap()
	if err != nil {
		return err
	}
	var dependentIDs []string
	for id, card := range cards {
		if id == acceptedCardID {
			continue
		}
		if slices.Contains(card.DependsOn, acceptedCardID) {
			dependentIDs = append(dependentIDs, id)
		}
	}
	if len(dependentIDs) == 0 {
		return nil
	}
	slices.Sort(dependentIDs)
	memo := make(map[string]bool, len(cards))
	visiting := make(map[string]bool, len(cards))
	for _, id := range dependentIDs {
		card := cards[id]
		startedOrRework := card.State == "development" ||
			(domain.CardReviewStage(card.State) && card.ReviewStatus == domain.CardReviewStatusReworkRequested)
		if !startedOrRework {
			continue
		}
		allDepsAccepted := true
		for _, depID := range card.DependsOn {
			if !cardAcceptanceValidForProtocol(t.request.ProtocolVersion, depID, cards, memo, visiting) {
				allDepsAccepted = false
				break
			}
		}
		if !allDepsAccepted {
			continue
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO acp_assignments(request_id,participant,wake,consumed,directed,phase)
 VALUES(?,?,1,0,0,'idle')
 ON CONFLICT(request_id,participant) DO UPDATE SET
  wake=CASE WHEN phase IN ('idle','setup','running') AND wake<=consumed THEN consumed+1 ELSE wake END`,
			t.RequestID, card.ID); err != nil {
			return err
		}
	}
	return nil
}

func (t *requestTx) cardSchedule(v domain.RequestCard, in RequestInput) (recipient string, handoff bool, completed bool, err error) {
	switch t.Action {
	case "add-card":
		if v.InConsultation() {
			return "", false, false, nil
		}
		return v.ID, true, false, nil
	case "approve-card":
		return v.ID, true, false, nil
	}
	if t.request.UsesReviewFlow() {
		return t.reviewFlowCardSchedule(v, in)
	}
	recipient, err = t.cardWake(v)
	if err != nil {
		return "", false, false, err
	}
	handoff = recipient != "" || v.State == "done"
	completed = v.State == "review" || v.State == "done"
	return recipient, handoff, completed, nil
}

func (t *requestTx) reviewFlowCardSchedule(v domain.RequestCard, in RequestInput) (recipient string, handoff bool, completed bool, err error) {
	switch in.ReviewAction {
	case domain.CardReviewActionAccept:
		if err := t.restoreDependentWakesTx(v.ID); err != nil {
			return "", false, false, err
		}
		recipient, err = t.coordinatorDeferredDoneWake()
		if err != nil {
			return "", false, false, err
		}
		return recipient, true, true, nil
	case domain.CardReviewActionRework:
		// Invalidation has already cleared the revoked acceptances (including
		// dependents). An older turn's acceptance cannot confirm this turn.
		_, err = t.tx.ExecContext(t.ctx, `UPDATE acp_assignments SET handed_off=1
 WHERE request_id=? AND participant='coordinator' AND phase='running' AND handed_off=2
 AND NOT EXISTS (
  SELECT 1 FROM request_cards c JOIN acp_request_queue q ON q.request_id=c.request_id
  WHERE c.request_id=? AND json_extract(c.record,'$.acceptance._turn')=q.last_turn
 )`, t.RequestID, t.RequestID)
		return v.ID, true, false, err
	case domain.CardReviewActionResubmit:
		if t.request.UsesTaskResult() {
			if pause, pErr := loadActiveCardReviewPauseTx(t.ctx, t.tx, v.ID); pErr != nil {
				return "", false, false, pErr
			} else if pause != nil && pause.Mode == domain.ReviewPauseModeLocalRework {
				return "", true, true, nil
			}
		}
		return domain.Coordinator, true, true, nil
	default:
		if v.State == "review" {
			return domain.Coordinator, true, true, nil
		}
		return "", false, false, nil
	}
}

func (t *requestTx) cardWake(v domain.RequestCard) (string, error) {
	switch {
	case t.Actor == domain.Coordinator && (v.State == "planned" || v.State == "development"):
		return v.ID, nil
	case v.State == "review", t.Actor != domain.Coordinator && v.State != "development":
		return domain.Coordinator, nil
	case t.Actor == domain.Coordinator && v.State == "done":
		return t.coordinatorDeferredDoneWake()
	}
	return "", nil
}

type ACPAssignment struct {
	ProjectID, RequestID, Participant, Workspace, Claim, Session, ProfileKey string
	ClaimedProfileName, ClaimedProfileVersion, ClaimedProfileKey             string
	ClaimedFromOverride                                                      bool
	AttemptNo                                                                int64
	ProtocolVersion                                                          string
	ExecutionMode                                                            string
	SetupMissingModelRetries                                                 int
	ClaimedAt, PromptStartedAt                                               time.Time
}

const requestSupportedProtocolSQL = `coalesce(json_extract(r.record,'$.protocol_version'),'') IN ('','` + domain.RequestProtocolReviewFlow + `','` + domain.RequestProtocolTaskResult + `')`

const requestUsesReviewFlowSQL = `coalesce(json_extract(r.record,'$.protocol_version'),'') IN ('` + domain.RequestProtocolReviewFlow + `','` + domain.RequestProtocolTaskResult + `')`

const requestUsesTaskResultSQL = `coalesce(json_extract(r.record,'$.protocol_version'),'')='` + domain.RequestProtocolTaskResult + `'`

const cardReviewStageSQL = `json_extract(c.record,'$.state') IN ('review','testing','pull_request','release')`

const legacyDependenciesReady = `NOT EXISTS (
 SELECT 1
 FROM json_each(CASE WHEN json_type(c.record,'$.depends_on')='array' THEN json_extract(c.record,'$.depends_on') ELSE '[]' END) dep
 LEFT JOIN request_cards dc ON dc.request_id=c.request_id AND dc.id=dep.value
 WHERE dc.id IS NULL OR coalesce(json_extract(dc.record,'$.state'),'')!='done'
)`

const reviewFlowDependenciesReady = `NOT EXISTS (
 WITH RECURSIVE dep_nodes(card_id) AS (
  SELECT dep.value
  FROM json_each(CASE WHEN json_type(c.record,'$.depends_on')='array' THEN json_extract(c.record,'$.depends_on') ELSE '[]' END) dep
  UNION
  SELECT next_dep.value
  FROM dep_nodes
  JOIN request_cards cur ON cur.request_id=c.request_id AND cur.id=dep_nodes.card_id
  JOIN json_each(CASE WHEN json_type(cur.record,'$.depends_on')='array' THEN json_extract(cur.record,'$.depends_on') ELSE '[]' END) next_dep
 ),
 dep_edges(src, dst) AS (
  SELECT dep_nodes.card_id, next_dep.value
  FROM dep_nodes
  JOIN request_cards cur ON cur.request_id=c.request_id AND cur.id=dep_nodes.card_id
  JOIN json_each(CASE WHEN json_type(cur.record,'$.depends_on')='array' THEN json_extract(cur.record,'$.depends_on') ELSE '[]' END) next_dep
 ),
 dep_reach(src, dst) AS (
  SELECT src, dst FROM dep_edges
  UNION
  SELECT dep_reach.src, dep_edges.dst
  FROM dep_reach
  JOIN dep_edges ON dep_edges.src=dep_reach.dst
 )
 SELECT 1
 FROM dep_nodes
 LEFT JOIN request_cards dc ON dc.request_id=c.request_id AND dc.id=dep_nodes.card_id
 WHERE dep_nodes.card_id=c.id
  OR dc.id IS NULL
  OR (
   NOT (` + requestUsesTaskResultSQL + ` AND coalesce(json_extract(dc.record,'$.state'),'')='done')
   AND coalesce(json_extract(dc.record,'$.state'),'') NOT IN ('review','testing','pull_request','release')
  )
  OR coalesce(json_extract(dc.record,'$.review_status'),'')!='` + domain.CardReviewStatusAccepted + `'
  OR json_type(dc.record,'$.acceptance')!='object'
  OR json_type(dc.record,'$.acceptance.version')!='integer'
  OR coalesce(json_extract(dc.record,'$.acceptance.version'),0)<=0
  OR (
   NOT (` + requestUsesTaskResultSQL + ` AND coalesce(json_extract(dc.record,'$.spec.deliverable_kind'),'')='artifact')
   AND (
    coalesce(json_extract(dc.record,'$.revision'),'')=''
    OR coalesce(json_extract(dc.record,'$.acceptance.revision'),'')!=coalesce(json_extract(dc.record,'$.revision'),'')
    OR length(coalesce(json_extract(dc.record,'$.revision'),'')) NOT IN (40,64)
    OR lower(coalesce(json_extract(dc.record,'$.revision'),''))!=coalesce(json_extract(dc.record,'$.revision'),'')
    OR trim(coalesce(json_extract(dc.record,'$.revision'),''),'0123456789abcdef')!=''
   )
  )
  OR (CASE WHEN json_type(dc.record,'$.acceptance.dependencies')='array' THEN json_array_length(dc.record,'$.acceptance.dependencies') ELSE 0 END)
     != (CASE WHEN json_type(dc.record,'$.depends_on')='array' THEN json_array_length(dc.record,'$.depends_on') ELSE 0 END)
  OR EXISTS (
   SELECT 1
   FROM json_each(CASE WHEN json_type(dc.record,'$.depends_on')='array' THEN json_extract(dc.record,'$.depends_on') ELSE '[]' END) sub_dep
   LEFT JOIN request_cards sub_dc ON sub_dc.request_id=c.request_id AND sub_dc.id=sub_dep.value
   WHERE sub_dc.id IS NULL
    OR NOT EXISTS (
     SELECT 1
     FROM json_each(CASE WHEN json_type(dc.record,'$.acceptance.dependencies')='array' THEN json_extract(dc.record,'$.acceptance.dependencies') ELSE '[]' END) pin
     WHERE json_extract(pin.value,'$.card_id')=sub_dep.value
      AND json_extract(pin.value,'$.version')=json_extract(sub_dc.record,'$.acceptance.version')
      AND coalesce(json_extract(pin.value,'$.revision'),'')=coalesce(json_extract(sub_dc.record,'$.acceptance.revision'),'')
    )
  )
 UNION ALL
 SELECT 1
 FROM dep_reach
 WHERE dep_reach.src=dep_reach.dst
)`

const dependenciesReady = `(CASE WHEN ` + requestUsesReviewFlowSQL + ` THEN ` + reviewFlowDependenciesReady + ` ELSE ` + legacyDependenciesReady + ` END)`

const cardConsultationPending = `coalesce(json_extract(c.record,'$.consultation'),'')='pending'`

const developerWorkStageSQL = `(CASE WHEN ` + requestUsesReviewFlowSQL + ` THEN (
 (json_extract(c.record,'$.state') IN ('planned','development') AND NOT (` + cardConsultationPending + `))
 OR (` + cardReviewStageSQL + ` AND coalesce(json_extract(c.record,'$.review_status'),'')='` + domain.CardReviewStatusReworkRequested + `')
) ELSE (
 json_extract(c.record,'$.state') IN ('planned','development') AND NOT (` + cardConsultationPending + `)
) END)`

const developerWorkRunnable = `(` + developerWorkStageSQL + ` AND ` + dependenciesReady + `)`

const eligibleACP = ` FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id
 JOIN projects p ON p.id=r.project_id JOIN acp_request_queue q ON q.request_id=r.id
 LEFT JOIN request_cards c ON c.request_id=r.id AND c.id=a.participant
 WHERE p.id=? AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')
 AND ` + requestSupportedProtocolSQL + `
 AND (coalesce(json_extract(r.record,'$.plan_approval.required'),0)=0 OR coalesce(json_extract(r.record,'$.plan_approval.status'),'')='approved')
 AND NOT ` + legacyFrozenMergeTrainTodoSQL + `
 AND (
  (NOT (` + requestUsesTaskResultSQL + `) AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.phase='blocked'))
  OR
  (` + requestUsesTaskResultSQL + ` AND NOT EXISTS (SELECT 1 FROM acp_assignments blocked WHERE blocked.request_id=r.id AND blocked.participant='coordinator' AND blocked.phase='blocked'))
 )
 AND NOT EXISTS (SELECT 1 FROM request_reviews rv WHERE rv.request_id=r.id AND rv.state IN ('pending','running'))
 AND (
  NOT (` + requestUsesTaskResultSQL + `) OR a.participant='coordinator'
  OR (
   NOT EXISTS (SELECT 1 FROM card_reviews crv WHERE crv.card_id=a.participant AND crv.state IN ('pending','running'))
   AND NOT EXISTS (
    SELECT 1 FROM card_review_pauses crp
    WHERE crp.card_id=a.participant AND crp.mode='paused'
     AND crp.review_id=(SELECT crv.id FROM card_reviews crv WHERE crv.card_id=a.participant ORDER BY crv.round DESC LIMIT 1)
     AND coalesce((SELECT crv.state FROM card_reviews crv WHERE crv.card_id=a.participant ORDER BY crv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')
   )
   AND NOT EXISTS (
    SELECT 1 FROM card_review_repeat_stops crr
    WHERE crr.card_id=a.participant AND crr.state='active'
   )
   AND NOT EXISTS (SELECT 1 FROM card_acceptance_runs cac WHERE cac.card_id=a.participant AND cac.state IN ('queued','running') AND cac.superseded_by='')
   AND NOT EXISTS (SELECT 1 FROM request_tech_ops cto WHERE cto.request_id=r.id AND cto.card_id=a.participant AND cto.status IN ('queued','running'))
   AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents cci WHERE cci.request_id=r.id AND cci.card_id=a.participant AND cci.status IN ('submitted','prepared'))
   AND NOT EXISTS (
    SELECT 1 FROM request_decisions cd
    JOIN card_reviews crv ON crv.request_id=r.id AND crv.id=coalesce(json_extract(cd.record,'$.review_id'),'')
    WHERE cd.request_id=r.id AND crv.card_id=a.participant AND json_extract(cd.record,'$.choice')=''
   )
  )
 )
 AND (
  ` + requestUsesTaskResultSQL + `
  OR (
   NOT EXISTS (
    SELECT 1 FROM request_review_pauses rp
    WHERE rp.request_id=r.id AND rp.mode='paused'
     AND rp.review_id=(SELECT rv.id FROM request_reviews rv WHERE rv.request_id=r.id ORDER BY rv.round DESC LIMIT 1)
     AND coalesce((SELECT rv.state FROM request_reviews rv WHERE rv.request_id=r.id ORDER BY rv.round DESC LIMIT 1),'') NOT IN ('passed','pending','running')
   )
   AND NOT EXISTS (SELECT 1 FROM request_acceptance_runs ac WHERE ac.request_id=r.id AND ac.state IN ('queued','running') AND ac.superseded_by='')
   AND NOT EXISTS (SELECT 1 FROM request_tech_ops to_act WHERE to_act.request_id=r.id AND to_act.status IN ('queued','running'))
  )
 )
 AND (a.participant!='coordinator' OR coalesce(json_extract(r.record,'$.execution_mode'),'coordinator')!='direct')
 AND (coalesce(json_extract(r.record,'$.execution_mode'),'coordinator')!='direct' OR NOT EXISTS (SELECT 1 FROM request_decisions d WHERE d.request_id=r.id AND json_extract(d.record,'$.choice')=''))
 AND (a.participant!='coordinator' OR NOT EXISTS (
  SELECT 1 FROM request_decisions d
  WHERE d.request_id=r.id AND json_extract(d.record,'$.choice')=''
   AND (
    NOT (` + requestUsesTaskResultSQL + `)
    OR NOT EXISTS (
     SELECT 1 FROM card_reviews crv
     WHERE crv.request_id=r.id AND crv.id=coalesce(json_extract(d.record,'$.review_id'),'')
    )
   )
 ))
 AND (a.participant='coordinator' OR json_extract(r.record,'$.state')='in_progress')
 AND (a.directed=1 OR (a.wake>a.consumed AND (a.participant='coordinator' OR ` + developerWorkRunnable + `)))`

// ClaimACP rotates requests by least recent turn. Within a request the
// coordinator goes first, then addressed developers, then ready cards in
// insertion order. A directed turn may answer while development is blocked.
func (s *Store) ClaimACP(ctx context.Context, project string) (*ACPAssignment, error) {
	return s.ClaimACPWithProfile(ctx, project, nil)
}

// ClaimACPWithProfile claims the next ready assignment and persists an open
// turn observation row with optional privacy-safe profile metadata.
// If profileFn is non-nil, it runs inside the claim write transaction while
// holding the store's sole SQLite connection; callers must resolve metadata
// without calling methods on the same Store.
func (s *Store) ClaimACPWithProfile(ctx context.Context, project string, profileFn func(participant, workspace string) ACPTurnProfile) (*ACPAssignment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if mismatch, err := bindingRootMismatchTx(ctx, tx, project); err != nil || mismatch {
		return nil, err
	}
	now := s.acpNow()
	a := ACPAssignment{ProjectID: project, Claim: uuid.NewV4().String(), ClaimedAt: now}
	err = tx.QueryRowContext(ctx, `SELECT r.id,a.participant,q.workspace,a.session,a.profile_key,coalesce(json_extract(r.record,'$.protocol_version'),''),a.setup_missing_model_retries
`+eligibleACP+`
 AND a.phase='idle'
 AND (a.setup_retry_after_ms IS NULL OR a.setup_retry_after_ms <= ?)
 AND `+acpAssignmentNoActiveExecutor+`
 AND `+projectActiveSlotsCount+` < 1
 ORDER BY q.last_turn,q.served,r.rowid,(a.participant='coordinator') DESC,a.directed DESC,a.rowid LIMIT 1`, project, now.UnixMilli()).
		Scan(&a.RequestID, &a.Participant, &a.Workspace, &a.Session, &a.ProfileKey, &a.ProtocolVersion, &a.SetupMissingModelRetries)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var wrappedProfile func(requestID, participant, workspace string, override *domain.RequestProfileOverride) ACPTurnProfile
	if profileFn != nil {
		wrappedProfile = func(_, participant, workspace string, _ *domain.RequestProfileOverride) ACPTurnProfile {
			return profileFn(participant, workspace)
		}
	}
	if err = claimSelectedACPTx(ctx, tx, project, &a, now, wrappedProfile); err != nil {
		return nil, err
	}
	return &a, tx.Commit()
}

var ErrACPNoLongerReady = errors.New("assignment is no longer ready")

func (s *Store) StartACPPrompt(ctx context.Context, a *ACPAssignment, session, profileKey string) error {
	return s.StartACPPromptWithMeta(ctx, a, session, profileKey, ACPTurnStart{})
}

// Setup failure, restart recovery and prompt start must agree on
// eligibility. Registration can change while checkout or negotiation
// is in flight. Unbound requests retain their pinned queue semantics.
const setupEligibility = "SELECT 1 " + eligibleACP + " AND r.id=? AND a.participant=? AND q.workspace=?"
const setupBindingGuard = ` AND NOT EXISTS(SELECT 1 FROM project_acp_bindings b WHERE b.project_id=p.id
 AND (b.canonical_root<>p.root_path OR b.canonical_root<>q.workspace))`

// StartACPPromptWithMeta transitions an assignment from setup to running and
// records prompt start timing and confirmed adapter metadata. If the
// assignment is no longer ready, StartACPPromptWithMeta returns
// ErrACPNoLongerReady while leaving the setup claim intact so the caller can
// confirm adapter and descendant cleanup before calling ReleaseACPSetup.
func (s *Store) StartACPPromptWithMeta(ctx context.Context, a *ACPAssignment, session, profileKey string, meta ACPTurnStart) error {
	if _, _, _, err := validVerifiedTurnStart(meta); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil {
		return err
	}
	const start = `UPDATE acp_assignments SET phase='running',session=?,profile_key=?,directed=0,
 setup_retry_count=0,setup_missing_model_retries=0,setup_retry_after_ms=NULL,
 consumed=CASE WHEN EXISTS(SELECT 1 FROM request_cards c
 JOIN work_requests r ON r.id=c.request_id
 WHERE c.request_id=acp_assignments.request_id
 AND c.id=acp_assignments.participant AND NOT (` + developerWorkRunnable + `)) THEN consumed ELSE wake END
 WHERE request_id=? AND participant=? AND claim=? AND phase='setup'
 AND EXISTS(` + setupEligibility
	query := start + ")"
	if hasBindings {
		query = start + setupBindingGuard + ")"
	}
	result, err := tx.ExecContext(ctx, query, session, profileKey, a.RequestID, a.Participant, a.Claim, a.ProjectID, a.RequestID, a.Participant, a.Workspace)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrACPNoLongerReady
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	if err = markACPTurnRunning(ctx, tx, a, profileKey, meta, now, nowStr); err != nil {
		return err
	}
	if err = insertACPTurnStartTx(ctx, tx, a, meta, nowStr); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	a.PromptStartedAt = now
	return nil
}

// ReleaseACPSetup releases a held setup claim back to idle and records the
// turn as released/no_longer_ready at most once, after the caller has
// confirmed that the adapter process and its descendants have exited.
func (s *Store) ReleaseACPSetup(ctx context.Context, a *ACPAssignment, profileKey string, meta ACPTurnStart) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return releaseACPSetup(ctx, tx, a, profileKey, meta, s.acpNow())
}

const unknownACP = "turn outcome unknown; inspect the workspace, card, channel and any external outcome before resuming"
const stalledACP = "turn ended without a recorded handoff; inspect the card and channel before resuming"

// stalledACPReason returns a privacy-safe diagnostic reason when an ACP turn
// finishes without a recorded handoff. It distinguishes permission requests
// during connect vs tool execution (including adapter permission wait timeouts
// without attributing them as human refusals), MCP non-connection, unavailable
// sandboxed CLI, tool/channel execution errors, unobserved API traffic,
// server-refused API calls, and ordinary stalls using only safe categories,
// stages, adapter version, and numeric counters.
func stalledACPReason(obs ACPTurnFinish) string {
	meta := formatSafeTurnDiagnosticMeta(obs)
	if obs.PermissionConnectDenials > 0 {
		return "turn ended without a recorded handoff (category=permission_denied_connect, stage=connect" + meta + "): Artel cancelled interactive permission request(s) during ACP session setup; inspect adapter sandbox/MCP permissions before resuming"
	}
	if obs.MCPAttached && obs.APICalls == 0 && obs.MCPStatusObserved && (!obs.MCPStarted || !obs.MCPInitialized) {
		return "turn ended without a recorded handoff (category=mcp_not_connected, stage=connect" + meta + "): sandboxed/MCP adapter did not start or initialize the Artel stdio MCP bridge; inspect adapter MCP support, binary path, and sandbox rules before resuming"
	}
	if obs.PermissionDenials > 0 {
		return stalledPermissionDenialReason(obs, meta)
	}
	if obs.AdapterPermissionDenials > 0 || obs.HandoffClearance == HandoffClearanceDenied {
		return stalledAdapterClearanceDeniedReason(obs, meta)
	}
	if obs.MCPAttached && obs.APICalls == 0 && !obs.MCPStatusObserved && obs.ChannelState == ACPChannelUnreachable {
		return "turn ended without a recorded handoff (category=mcp_not_connected, stage=connect" + meta + "): sandboxed/MCP adapter did not start or initialize the Artel stdio MCP bridge; inspect adapter MCP support, binary path, and sandbox rules before resuming"
	}
	if obs.ChannelState == ACPChannelUnreachable {
		return stalledUnreachableReason(obs, meta)
	}
	if obs.APICalls > 0 && obs.APIErrors > 0 {
		return "turn ended without a recorded handoff (category=api_error, stage=prompt" + meta + "): arteld refused one or more authenticated API calls during this turn; inspect the card, channel, and assignment permissions before resuming"
	}
	return stalledACP
}

func stalledPermissionDenialReason(obs ACPTurnFinish, meta string) string {
	scope := "unknown_or_non_artel_tool"
	switch {
	case obs.PermissionDeniedArtelMCP > 0 && obs.PermissionDeniedNonArtel == 0:
		scope = "artel_mcp_tool"
	case obs.PermissionDeniedArtelMCP > 0 && obs.PermissionDeniedNonArtel > 0:
		scope = "mixed_artel_and_non_artel"
	}
	if obs.ChannelState == ACPChannelUnreachable {
		return "turn ended without a recorded handoff (category=permission_denied_tool, stage=prompt, scope=" + scope + meta + ") after Artel cancelled interactive permission request(s) and no authenticated Artel API call was observed by arteld; inspect adapter sandbox/permission settings, the card and channel before resuming"
	}
	return "turn ended without a recorded handoff (category=permission_denied_tool, stage=prompt, scope=" + scope + meta + ") after Artel cancelled interactive permission request(s); inspect adapter sandbox/permission settings, the card and channel before resuming"
}

func stalledAdapterClearanceDeniedReason(obs ACPTurnFinish, meta string) string {
	reason := "adapter_permission_denied"
	detail := "an adapter permission or tool approval denial was observed (not a human refusal; exact rejected command/tool unconfirmed)"
	if obs.AdapterPermissionTimeouts > 0 {
		reason = "permission_wait_timeout"
		detail = "adapter permission wait timed out or was cancelled (not a human refusal; exact rejected command/tool unconfirmed)"
	}
	if obs.ChannelState == ACPChannelUnreachable {
		return "turn ended without a recorded handoff (category=permission_denied_tool, stage=prompt, reason=" + reason + meta + ") after " + detail + " and no authenticated Artel API call reached arteld; consider role-scoped artel_transport=mcp and inspect adapter sandbox/permission settings, the card and channel before resuming"
	}
	return "turn ended without a recorded handoff (category=permission_denied_tool, stage=prompt, reason=" + reason + meta + ") after " + detail + "; inspect adapter sandbox/permission settings, the card and channel before resuming"
}

func stalledUnreachableReason(obs ACPTurnFinish, meta string) string {
	switch {
	case obs.MCPAttached && obs.MCPToolCalls > 0:
		return "turn ended without a recorded handoff (category=channel_error, stage=prompt" + meta + "): Artel MCP tool call(s) ran inside the bridge but no authenticated Artel API call reached arteld; inspect loopback endpoint, daemon TLS/auth, the card and channel before resuming"
	case obs.FailedToolCalls > 0:
		return "turn ended without a recorded handoff (category=channel_error, stage=prompt" + meta + "): one or more tool calls failed during this turn and no authenticated Artel API call reached arteld (CLI, MCP, or loopback channel failure); inspect adapter transport/environment, the card and channel before resuming"
	case obs.MCPAttached:
		return "turn ended without a recorded handoff (category=no_api_call, stage=prompt" + meta + ") and no authenticated Artel API call was observed by arteld (adapter had the Artel stdio MCP bridge configured; inspect adapter MCP support, the card and channel before resuming)"
	case obs.ProfileSandboxed:
		return "turn ended without a recorded handoff (category=cli_unavailable, stage=prompt" + meta + ") and no authenticated Artel API call was observed by arteld (adapter ran with --sandbox without an Artel MCP bridge; in-sandbox CLI or loopback access may be blocked; configure artel_transport=mcp or an externally isolated environment before resuming)"
	default:
		return "turn ended without a recorded handoff (category=no_api_call, stage=prompt" + meta + ") and no authenticated Artel API call was observed by arteld (artelctl CLI or loopback channel may be unavailable to the adapter; inspect adapter environment, the card and channel before resuming)"
	}
}

func formatSafeTurnDiagnosticMeta(obs ACPTurnFinish) string {
	var parts []string
	if obs.ArtelTransport != "" {
		parts = append(parts, "transport="+obs.ArtelTransport)
	}
	if obs.Adapter != nil && *obs.Adapter != "" {
		adapter := *obs.Adapter
		if obs.AdapterVersion != nil && *obs.AdapterVersion != "" {
			adapter += "@" + *obs.AdapterVersion
		}
		parts = append(parts, "adapter="+adapter)
	}
	if obs.LoadFallback {
		parts = append(parts, "load_fallback=true")
	}
	if obs.PermissionApprovals > 0 || obs.PermissionDenials > 0 || obs.MCPToolCalls > 0 || obs.APICalls > 0 || obs.APIErrors > 0 {
		parts = append(parts, fmt.Sprintf("approvals=%d denials=%d mcp_calls=%d api_calls=%d api_errors=%d",
			obs.PermissionApprovals, obs.PermissionDenials, obs.MCPToolCalls, obs.APICalls, obs.APIErrors))
	}
	if obs.AdapterPermissionDenials > 0 || obs.AdapterPermissionTimeouts > 0 || obs.ToolCallsObserved > 0 || obs.FailedToolCalls > 0 {
		parts = append(parts, fmt.Sprintf("tool_calls=%d failed_tools=%d adapter_perm_denials=%d adapter_perm_timeouts=%d",
			obs.ToolCallsObserved, obs.FailedToolCalls, obs.AdapterPermissionDenials, obs.AdapterPermissionTimeouts))
	}
	if len(parts) == 0 {
		return ""
	}
	return ", " + strings.Join(parts, ", ")
}

func runningTimeoutACPReason(handedOff int, obs ACPTurnFinish) string {
	handoffStatus := "no handoff recorded"
	if handedOff == 1 {
		handoffStatus = "interim handoff recorded without confirmed completion"
	}
	base := fmt.Sprintf("ACP turn timed out in running phase (prompt delivery and execution unconfirmed); %s; turn outcome unknown; inspect the card, channel, workspace and any external actions before resuming", handoffStatus)
	if obs.RPCCode != nil || obs.RPCErrorCategory != "" {
		return base + " (" + formatSafeRPCFailureMeta(obs) + ")"
	}
	return base
}

func safeRPCFailureStage(stage string) string {
	switch stage {
	case "initialize", "session_new", "session_load", "session_config", "session_prompt":
		return stage
	default:
		return "unknown"
	}
}

func safeRPCFailureCategory(category string) string {
	switch category {
	case "unexpected_html_response":
		return category
	default:
		return "unknown"
	}
}

func formatSafeRPCFailureMeta(obs ACPTurnFinish) string {
	stage := safeRPCFailureStage(obs.FailureStage)
	adapter := "unknown"
	if obs.Adapter != nil && *obs.Adapter != "" {
		adapter = *obs.Adapter
		if obs.AdapterVersion != nil && *obs.AdapterVersion != "" {
			adapter += "@" + *obs.AdapterVersion
		}
	}
	parts := []string{"stage=" + stage, "adapter=" + adapter}
	if obs.RPCCode != nil {
		parts = append(parts, fmt.Sprintf("rpc_code=%d", *obs.RPCCode))
	} else {
		parts = append(parts, "rpc_code=unknown")
	}
	parts = append(parts, "category="+safeRPCFailureCategory(obs.RPCErrorCategory))
	return strings.Join(parts, ", ")
}

func runningRPCErrorACPReason(obs ACPTurnFinish) string {
	meta := formatSafeRPCFailureMeta(obs)
	if safeRPCFailureCategory(obs.RPCErrorCategory) == "unexpected_html_response" {
		return unknownACP + " (" + meta + "; adapter returned HTML instead of a model response; check proxy/network env such as NODE_USE_ENV_PROXY and HTTPS_PROXY/NO_PROXY, adapter SDK compatibility, and auth before resuming)"
	}
	return unknownACP + " (" + meta + ")"
}

// FinishACP uses the same durable evidence for a lost prompt response and for
// restart. A committed candidate/result resolves an interrupted turn. An
// interim message proves a handoff only when the adapter confirms end_turn.
func (s *Store) FinishACP(ctx context.Context, a *ACPAssignment, setupReason string) error {
	return s.FinishACPWithObservation(ctx, a, setupReason, ACPTurnFinish{})
}

func releaseACPSetup(ctx context.Context, tx *sql.Tx, a *ACPAssignment, profileKey string, meta ACPTurnStart, now time.Time) error {
	res, err := tx.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle',claim='',setup_retry_count=0,setup_missing_model_retries=0,setup_retry_after_ms=NULL WHERE request_id=? AND participant=? AND claim=? AND phase='setup'", a.RequestID, a.Participant, a.Claim)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return nil
	}
	if err := markACPTurnReleased(ctx, tx, a, profileKey, meta, now, now.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return tx.Commit()
}

func stillEligibleForSetup(ctx context.Context, tx *sql.Tx, a *ACPAssignment) (bool, error) {
	var eligible bool
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil {
		return false, err
	}
	query := "SELECT EXISTS(" + setupEligibility + ")"
	if hasBindings {
		query = "SELECT EXISTS(" + setupEligibility + setupBindingGuard + ")"
	}
	err = tx.QueryRowContext(ctx, query, a.ProjectID, a.RequestID, a.Participant, a.Workspace).Scan(&eligible)
	return eligible, err
}

func recordACPBlockTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, a *ACPAssignment, reason, nowStr string) error {
	note := domain.ChannelMessage{ID: uuid.NewV4().String(), RequestID: a.RequestID, Author: "arteld", Recipient: domain.RequestOwner, Text: fmt.Sprintf("ACP assignment %s blocked: %s. After checking, send this assignment an owner message with instructions to resume.", a.Participant, reason), CreatedAt: nowStr}
	t := requestTx{ctx: ctx, tx: tx}
	if err := t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", note, note.ID, a.RequestID); err != nil {
		return err
	}
	eventID := uuid.NewV4().String()
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID:     eventID,
		Kind:        domain.RequestEventWorkBlocked,
		RequestID:   a.RequestID,
		ProjectID:   a.ProjectID,
		OccurredAt:  nowStr,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: a.Participant,
	}); err != nil {
		return err
	}
	if err := materializeNotificationForActiveBindingTx(ctx, tx, a.RequestID, nowStr, notificationCandidate{
		Kind:        domain.NotificationKindWorkBlocked,
		SourceID:    "acp:" + eventID,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: a.Participant,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	if err := materializeCallbackForActiveBindingTx(ctx, tx, clients, a.RequestID, nowStr, callbackCandidate{
		Kind:        domain.CallbackKindWorkBlocked,
		SourceID:    "acp:" + eventID,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: a.Participant,
		EventID:     eventID,
	}); err != nil {
		return err
	}
	return materializeBlockReactionsForActiveBindingsTx(ctx, tx, a.RequestID, nowStr, blockReactionCandidate{
		SourceID:    "acp:" + eventID,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: a.Participant,
		EventID:     eventID,
		ACPClaimID:  a.Claim,
	})
}

type acpAssignmentFinishRow struct {
	phase                    string
	handedOff                int
	sessionID                string
	profileKey               string
	setupRetryCount          int
	setupMissingModelRetries int
	hasRetryCols             bool
	hasMissingModelCol       bool
}

func loadACPAssignmentForFinishTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment) (acpAssignmentFinishRow, error) {
	var row acpAssignmentFinishRow
	var err error
	row.hasRetryCols, err = hasColumn(ctx, tx, "acp_assignments", "setup_retry_count")
	if err != nil {
		return row, err
	}
	row.hasMissingModelCol, err = hasColumn(ctx, tx, "acp_assignments", "setup_missing_model_retries")
	if err != nil {
		return row, err
	}
	switch {
	case row.hasRetryCols && row.hasMissingModelCol:
		err = tx.QueryRowContext(ctx, `SELECT phase,handed_off,session,profile_key,setup_retry_count,setup_missing_model_retries FROM acp_assignments
 WHERE request_id=? AND participant=? AND claim=?`, a.RequestID, a.Participant, a.Claim).Scan(&row.phase, &row.handedOff, &row.sessionID, &row.profileKey, &row.setupRetryCount, &row.setupMissingModelRetries)
	case row.hasRetryCols:
		err = tx.QueryRowContext(ctx, `SELECT phase,handed_off,session,profile_key,setup_retry_count FROM acp_assignments
 WHERE request_id=? AND participant=? AND claim=?`, a.RequestID, a.Participant, a.Claim).Scan(&row.phase, &row.handedOff, &row.sessionID, &row.profileKey, &row.setupRetryCount)
	default:
		err = tx.QueryRowContext(ctx, `SELECT phase,handed_off,session,profile_key FROM acp_assignments
 WHERE request_id=? AND participant=? AND claim=?`, a.RequestID, a.Participant, a.Claim).Scan(&row.phase, &row.handedOff, &row.sessionID, &row.profileKey)
	}
	return row, err
}

func updateACPAssignmentAfterFinishTx(ctx context.Context, tx *sql.Tx, a *ACPAssignment, row acpAssignmentFinishRow, tr acpFinishTransition) error {
	nextSession := row.sessionID
	if tr.clearSession {
		nextSession = ""
	}
	switch {
	case row.hasRetryCols && row.hasMissingModelCol:
		_, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?,claim='',handed_off=0,session=?,setup_retry_count=?,setup_missing_model_retries=?,setup_retry_after_ms=? WHERE request_id=? AND participant=? AND claim=?`,
			tr.next, nextSession, tr.nextRetryCount, tr.nextMissingModelRetries, tr.nextRetryAfterMS, a.RequestID, a.Participant, a.Claim)
		return err
	case row.hasRetryCols:
		_, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?,claim='',handed_off=0,session=?,setup_retry_count=?,setup_retry_after_ms=? WHERE request_id=? AND participant=? AND claim=?`,
			tr.next, nextSession, tr.nextRetryCount, tr.nextRetryAfterMS, a.RequestID, a.Participant, a.Claim)
		return err
	default:
		_, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?,claim='',handed_off=0,session=? WHERE request_id=? AND participant=? AND claim=?`,
			tr.next, nextSession, a.RequestID, a.Participant, a.Claim)
		return err
	}
}

func handoffHasPendingCoordinatorOrDevWork(fs handoffState) bool {
	return fs.hasBlocked || fs.hasActiveReview || fs.hasOpenDecision ||
		fs.hasReviewStageCard || fs.hasUnfinishedPending || fs.hasRunnableDeveloper || fs.hasDirectedDeveloper
}

func canCompleteTaskResultCoordinatorTurnIdle(fs handoffState) bool {
	if fs.hasBlocked || fs.hasActiveReview || fs.hasOpenDecision {
		return false
	}
	if fs.coordHasWake {
		return true
	}
	if fs.hasReviewStageCard || fs.hasUnfinishedPending {
		return false
	}
	if fs.allCardsDone && !fs.hasActiveCardWork && !fs.hasRunnableDeveloper {
		return false
	}
	return fs.hasOwnerWaitingCard || fs.hasActiveCardWork || fs.hasRunnableDeveloper
}

func canCompleteCoordinatorTurnIdleUnderLocalReworkTx(ctx context.Context, tx *sql.Tx, requestID string) (bool, error) {
	fs, err := inspectHandoffStateTx(ctx, tx, requestID)
	if err != nil {
		return false, err
	}
	if !fs.requestInProgress || !fs.hasCards {
		return false, nil
	}
	if fs.taskResult {
		return canCompleteTaskResultCoordinatorTurnIdle(fs), nil
	}
	if handoffHasPendingCoordinatorOrDevWork(fs) {
		return false, nil
	}
	paused, mode, err := hasActiveReviewPauseTx(ctx, tx, requestID)
	if err != nil || !paused || mode != domain.ReviewPauseModeLocalRework || fs.hasDeferredDependent {
		return false, err
	}
	var proto string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", requestID).Scan(&proto); err != nil {
		return false, err
	}
	cards, _, allReady, err := loadReadyCandidateCardsTx(ctx, tx, requestID, proto)
	return err == nil && allReady && len(cards) > 0, err
}

func maybeCompleteCoordinatorLocalReworkIdleTx(
	ctx context.Context,
	tx *sql.Tx,
	a *ACPAssignment,
	row acpAssignmentFinishRow,
	setupReason string,
	obs ACPTurnFinish,
	tr *acpFinishTransition,
) (bool, error) {
	if row.phase != "running" || tr.next != "blocked" || row.handedOff != 0 ||
		setupReason != "" || obs.IsRecovery || a.Participant != domain.Coordinator {
		return false, nil
	}
	ok, err := canCompleteCoordinatorTurnIdleUnderLocalReworkTx(ctx, tx, a.RequestID)
	if err != nil || !ok {
		return false, err
	}
	tr.next = "idle"
	tr.reason = ""
	return true, nil
}

func reconcileACPFinishOutcomeTx(
	ctx context.Context,
	tx *sql.Tx,
	a *ACPAssignment,
	row acpAssignmentFinishRow,
	setupReason string,
	obs ACPTurnFinish,
	tr *acpFinishTransition,
) (wakeCoordinator bool, err error) {
	if completed, err := maybeCompleteCoordinatorLocalReworkIdleTx(ctx, tx, a, row, setupReason, obs, tr); err != nil || completed {
		return false, err
	}
	if row.phase != "running" || tr.next != "idle" {
		return false, nil
	}
	if a.Participant != domain.Coordinator {
		return reconcileDeveloperACPFinishTx(ctx, tx, a, row, setupReason, obs, tr)
	}
	fs, err := inspectHandoffStateExcludingParticipantTx(ctx, tx, a.RequestID, a.Participant)
	if err != nil {
		return false, err
	}
	if row.handedOff == 2 {
		return fs.needsDoneWake(), nil
	}
	if row.handedOff == 1 && setupReason == "" && fs.isStalledHandoff() {
		tr.next = "blocked"
		tr.reason = stalledACPReason(obs)
		return false, nil
	}
	return false, nil
}

func reconcileDeveloperMessageFinishTx(
	ctx context.Context,
	tx *sql.Tx,
	a *ACPAssignment,
	needsReply, accepted, awaitingReview bool,
	setupReason string,
	obs ACPTurnFinish,
	tr *acpFinishTransition,
) (bool, error) {
	fs, err := inspectHandoffStateExcludingParticipantTx(ctx, tx, a.RequestID, a.Participant)
	if err != nil {
		return false, err
	}
	// A directed question can defer the final coordinator wake even
	// after all cards are accepted. Recheck it after the developer replies.
	if accepted {
		return fs.needsDoneWake(), nil
	}
	// In task_result_v1, coordinator may have consumed a wake while this
	// developer was running and could not yet review/check or approve the card.
	if awaitingReview {
		return fs.taskResult && fs.needsDoneWake() && !fs.coordHasWake, nil
	}
	if needsReply && fs.taskResult {
		if exchanged, exErr := hasCompletedConsultationExchangeTx(ctx, tx, a.RequestID, a.Participant); exErr != nil {
			return false, exErr
		} else if exchanged {
			return !fs.coordHasWake, nil
		}
	}
	if setupReason == "" && fs.isStalledHandoff() {
		tr.next = "blocked"
		tr.reason = stalledACPReason(obs)
		return false, nil
	}
	return false, nil
}

func reconcileDeveloperACPFinishTx(
	ctx context.Context,
	tx *sql.Tx,
	a *ACPAssignment,
	row acpAssignmentFinishRow,
	setupReason string,
	obs ACPTurnFinish,
	tr *acpFinishTransition,
) (bool, error) {
	if row.handedOff == 2 {
		fs, err := inspectHandoffStateExcludingParticipantTx(ctx, tx, a.RequestID, a.Participant)
		if err != nil {
			return false, err
		}
		return fs.taskResult && fs.needsDoneWake() && !fs.coordHasWake, nil
	}
	if row.handedOff != 1 {
		return false, nil
	}
	// A pending consultation cannot start implementation. A message received
	// during this turn, however, makes this developer runnable once idle.
	var needsReply, accepted, awaitingReview bool
	err := tx.QueryRowContext(ctx, `SELECT `+cardConsultationPending+`,
 (`+requestUsesReviewFlowSQL+`) AND coalesce(json_extract(c.record,'$.review_status'),'')='accepted',
 (`+requestUsesTaskResultSQL+`) AND `+cardReviewStageSQL+` AND coalesce(json_extract(c.record,'$.review_status'),'') IN ('`+domain.CardReviewStatusPendingReview+`','`+domain.CardReviewStatusReverifyRequired+`')
 FROM request_cards c
 JOIN work_requests r ON r.id=c.request_id
 JOIN acp_assignments a ON a.request_id=c.request_id AND a.participant=c.id
 WHERE c.request_id=? AND c.id=? AND a.directed=0`,
		a.RequestID, a.Participant).Scan(&needsReply, &accepted, &awaitingReview)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || (!needsReply && !accepted && !awaitingReview) {
		return false, err
	}
	return reconcileDeveloperMessageFinishTx(ctx, tx, a, needsReply, accepted, awaitingReview, setupReason, obs, tr)
}

func applyACPFinishPostWakeTx(ctx context.Context, tx *sql.Tx, requestID string, wakeCoord bool) error {
	if wakeCoord {
		if direct, err := isDirectRequestTx(ctx, tx, requestID); err != nil {
			return err
		} else if direct {
			return nil
		}
		_, err := tx.ExecContext(ctx, "UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'", requestID)
		return err
	}
	return nil
}

// FinishACPWithObservation finishes or reconciles an ACP assignment and
// persists the turn outcome, timing, and reported usage.
func (s *Store) FinishACPWithObservation(ctx context.Context, a *ACPAssignment, setupReason string, obs ACPTurnFinish) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := loadACPAssignmentForFinishTx(ctx, tx, a)
	if err != nil {
		return err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	// A project can move or be archived during checkout.
	// Use the same eligibility rule as prompt start before posting a block.
	if row.phase == "setup" && setupReason != "" && !obs.IsRecovery {
		eligible, err := stillEligibleForSetup(ctx, tx, a)
		if err != nil {
			return err
		}
		if !eligible {
			return releaseACPSetup(ctx, tx, a, "", ACPTurnStart{}, now)
		}
	}
	var protocolVersion string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", a.RequestID).Scan(&protocolVersion); err != nil {
		return err
	}
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return domain.Conflict("unsupported request protocol version")
	}
	recovered, err := recordACPServerHandoffFactTx(ctx, tx, a, row, setupReason, obs, nowStr)
	if err != nil {
		return err
	}
	if recovered {
		row.handedOff = 1
	}
	tr := resolveACPFinishTransition(row, setupReason, obs, s.acpSetupRetryPolicy(), now)
	wakeCoord, err := reconcileACPFinishOutcomeTx(ctx, tx, a, row, setupReason, obs, &tr)
	if err != nil {
		return err
	}
	if tr.next == "blocked" {
		if err := recordACPBlockTx(ctx, tx, s.CallbackClients(), a, tr.reason, nowStr); err != nil {
			return err
		}
	}
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil {
		return err
	}
	if hasTurns {
		if err := finishACPTurn(ctx, tx, a, row.phase, row.handedOff, row.sessionID, setupReason, tr.next, tr.recoveryMode, obs, now, nowStr); err != nil {
			return err
		}
	}
	if err := updateACPAssignmentAfterFinishTx(ctx, tx, a, row, tr); err != nil {
		return err
	}
	if err := applyACPFinishPostWakeTx(ctx, tx, a.RequestID, wakeCoord); err != nil {
		return err
	}
	return tx.Commit()
}

type acpFinishTransition struct {
	reason                  string
	next                    string
	nextRetryCount          int
	nextMissingModelRetries int
	nextRetryAfterMS        any
	clearSession            bool
	recoveryMode            string
}

func formatRetryCount(n int) string {
	if n == 1 {
		return "1 retry"
	}
	return fmt.Sprintf("%d retries", n)
}

func resolveACPFinishTransition(
	row acpAssignmentFinishRow,
	setupReason string,
	obs ACPTurnFinish,
	policy ACPSetupRetryPolicy,
	now time.Time,
) acpFinishTransition {
	tr := acpFinishTransition{
		reason:                  setupReason,
		nextRetryCount:          row.setupRetryCount,
		nextMissingModelRetries: row.setupMissingModelRetries,
	}
	if row.phase == "setup" && setupReason != "" && !obs.IsRecovery {
		return resolveACPSetupFailureTransition(row, setupReason, obs, policy, now)
	}
	if row.phase == "running" {
		tr.nextRetryCount = 0
		tr.nextMissingModelRetries = 0
		switch {
		case row.handedOff == 2 || row.handedOff == 1 && setupReason == "":
			tr.reason = ""
			tr.next = "idle"
		case setupReason == "":
			tr.reason = stalledACPReason(obs)
			tr.next = "blocked"
		case !obs.IsRecovery && obs.FailureKind == "timeout":
			tr.reason = runningTimeoutACPReason(row.handedOff, obs)
			tr.next = "blocked"
		case !obs.IsRecovery && obs.FailureKind == "rpc_error":
			tr.reason = runningRPCErrorACPReason(obs)
			tr.next = "blocked"
		default:
			tr.reason = unknownACP
			tr.next = "blocked"
		}
		return tr
	}
	if setupReason != "" {
		tr.next = "blocked"
		return tr
	}
	tr.next = "idle"
	return tr
}

func resolveACPSetupFailureTransition(
	row acpAssignmentFinishRow,
	setupReason string,
	obs ACPTurnFinish,
	policy ACPSetupRetryPolicy,
	now time.Time,
) acpFinishTransition {
	tr := acpFinishTransition{
		reason:                  setupReason,
		next:                    "blocked",
		nextRetryCount:          row.setupRetryCount,
		nextMissingModelRetries: row.setupMissingModelRetries,
	}
	if obs.SetupRetryable {
		if row.setupRetryCount < policy.MaxRetries {
			tr.reason = ""
			tr.next = "idle"
			tr.nextRetryCount = row.setupRetryCount + 1
			tr.nextRetryAfterMS = now.Add(policy.delayForRetry(tr.nextRetryCount)).UnixMilli()
			tr.recoveryMode = ACPRecoveryModeSetupRetry
			return tr
		}
		tr.reason = fmt.Sprintf("ACP setup interrupted before prompt delivery; automatic retry budget exhausted (%d retries after %d attempts): %s", row.setupRetryCount, row.setupRetryCount+1, setupReason)
		return appendConnectDenialDiagnostic(tr, obs)
	}
	sameProfilePriorPrompt := row.profileKey != "" && obs.ProfileKey != "" && obs.ProfileKey == row.profileKey
	if obs.SetupMissingModelOption && sameProfilePriorPrompt {
		if row.setupMissingModelRetries < MaxACPMissingModelOptionRetries && row.setupRetryCount < policy.MaxRetries {
			tr.reason = ""
			tr.next = "idle"
			tr.nextRetryCount = row.setupRetryCount + 1
			tr.nextMissingModelRetries = row.setupMissingModelRetries + 1
			tr.nextRetryAfterMS = now.Add(policy.delayForRetry(tr.nextRetryCount)).UnixMilli()
			tr.clearSession = true
			tr.recoveryMode = ACPRecoveryModeSetupMissingModelRetry
			return tr
		}
		switch {
		case row.setupMissingModelRetries >= MaxACPMissingModelOptionRetries:
			tr.reason = fmt.Sprintf("ACP setup missing model config option persisted after fresh-session retry (%s after %d attempts): %s", formatRetryCount(row.setupRetryCount), row.setupRetryCount+1, setupReason)
		case row.setupRetryCount > 0:
			tr.reason = fmt.Sprintf("ACP setup interrupted before prompt delivery; automatic retry budget exhausted (%s after %d attempts): %s", formatRetryCount(row.setupRetryCount), row.setupRetryCount+1, setupReason)
		}
		return appendConnectDenialDiagnostic(tr, obs)
	}
	return appendConnectDenialDiagnostic(tr, obs)
}

func appendConnectDenialDiagnostic(tr acpFinishTransition, obs ACPTurnFinish) acpFinishTransition {
	if tr.next != "blocked" || tr.reason == "" {
		return tr
	}
	if obs.PermissionConnectDenials > 0 && !strings.Contains(tr.reason, "category=permission_denied_connect") {
		tr.reason += " (category=permission_denied_connect, stage=connect" + formatSafeTurnDiagnosticMeta(obs) + ")"
	}
	if !obs.IsRecovery && (obs.RPCCode != nil || obs.RPCErrorCategory != "") && !strings.Contains(tr.reason, "rpc_code=") {
		tr.reason += " (" + formatSafeRPCFailureMeta(obs) + ")"
	}
	return tr
}

// RecoverACP runs under the daemon's exclusive data lock before its workers.
// A setup claim could never have received a prompt; it is safe to requeue.
func (s *Store) RecoverACP(ctx context.Context) error {
	return s.RecoverACPWithReviewMaxRounds(ctx, nil)
}

func (s *Store) RecoverACPWithReviewMaxRounds(ctx context.Context, projectReviewMaxRounds map[string]int) error {
	if err := s.RecoverNotifications(ctx); err != nil {
		return err
	}
	if err := s.RecoverBlockReactions(ctx); err != nil {
		return err
	}
	if err := s.RecoverCallbacks(ctx); err != nil {
		return err
	}
	if err := s.RecoverRevisionDeliveries(ctx); err != nil {
		return err
	}
	if err := s.recoverSetupACP(ctx); err != nil {
		return err
	}
	if err := s.RecoverReviewsWithMaxRounds(ctx, projectReviewMaxRounds); err != nil {
		return err
	}
	if err := s.RecoverAcceptanceChecks(ctx); err != nil {
		return err
	}
	if err := s.RecoverBackgroundOperations(ctx); err != nil {
		return err
	}
	for {
		var a ACPAssignment
		err := s.db.QueryRowContext(ctx, `SELECT a.request_id, r.project_id, a.participant, a.claim
 FROM acp_assignments a
 JOIN work_requests r ON r.id=a.request_id
 WHERE a.phase='running'
   AND `+requestSupportedProtocolSQL+`
   AND NOT EXISTS (SELECT 1 FROM candidate_commit_intents ci WHERE ci.claim=a.claim AND ci.status IN ('submitted','prepared'))
 LIMIT 1`).Scan(&a.RequestID, &a.ProjectID, &a.Participant, &a.Claim)
		if errors.Is(err, sql.ErrNoRows) {
			return s.closeOrphanACPTurns(ctx)
		}
		if err != nil {
			return err
		}
		if err := s.FinishACPWithObservation(ctx, &a, unknownACP, ACPTurnFinish{IsRecovery: true}); err != nil {
			return err
		}
	}
}

func (s *Store) recoverSetupACP(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil {
		return err
	}
	type setupRow struct {
		assign          ACPAssignment
		setupRetryCount int
	}
	rows, err := tx.QueryContext(ctx, `SELECT a.request_id, r.project_id, a.participant, a.claim, coalesce(q.workspace, ''), a.setup_retry_count
 FROM acp_assignments a
 JOIN work_requests r ON r.id=a.request_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE a.phase='setup'
   AND `+requestSupportedProtocolSQL)
	if err != nil {
		return err
	}
	var pending []setupRow
	for rows.Next() {
		var r setupRow
		if err := rows.Scan(&r.assign.RequestID, &r.assign.ProjectID, &r.assign.Participant, &r.assign.Claim, &r.assign.Workspace, &r.setupRetryCount); err != nil {
			_ = rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	now := s.acpNow()
	nowStr := now.Format(time.RFC3339Nano)
	policy := s.acpSetupRetryPolicy()
	for _, r := range pending {
		if err := reconcileSetupRowTx(ctx, tx, s.CallbackClients(), r.assign, r.setupRetryCount, hasTurns, policy, now, nowStr); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func reconcileSetupRowTx(ctx context.Context, tx *sql.Tx, clients *domain.CallbackClientRegistry, a ACPAssignment, setupRetryCount int, hasTurns bool, policy ACPSetupRetryPolicy, now time.Time, nowStr string) error {
	nextPhase := "idle"
	nextRetry := setupRetryCount + 1
	var nextRetryAfterMS any = now.Add(policy.delayForRetry(nextRetry)).UnixMilli()
	blocked := 0
	var recoveryMode any = ACPRecoveryModeRestartRequeue
	resetMissingModel := false
	if setupRetryCount >= policy.MaxRetries {
		nextRetryAfterMS = nil
		eligible, err := stillEligibleForSetup(ctx, tx, &a)
		if err != nil {
			return err
		}
		if eligible {
			nextPhase = "blocked"
			nextRetry = setupRetryCount
			blocked = 1
			recoveryMode = nil
			reason := fmt.Sprintf("ACP setup interrupted by daemon restart; automatic retry budget exhausted (%d retries after %d attempts)", setupRetryCount, setupRetryCount+1)
			if err := recordACPBlockTx(ctx, tx, clients, &a, reason, nowStr); err != nil {
				return err
			}
		} else {
			nextRetry = 0
			resetMissingModel = true
			recoveryMode = nil
		}
	}
	if hasTurns && a.Claim != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE acp_turns SET
 status='closed', reconciled_at=?, ended_at=NULL, duration_ms=NULL, prompt_ms=NULL,
 outcome='interrupted', failure_kind='daemon_restart', blocked=?, recovery_mode=?
WHERE status='open' AND claim_id=?`, nowStr, blocked, recoveryMode, a.Claim); err != nil {
			return err
		}
	}
	if resetMissingModel {
		_, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?, claim='', handed_off=0, setup_retry_count=?, setup_missing_model_retries=0, setup_retry_after_ms=?
 WHERE request_id=? AND participant=? AND phase='setup'`, nextPhase, nextRetry, nextRetryAfterMS, a.RequestID, a.Participant)
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase=?, claim='', handed_off=0, setup_retry_count=?, setup_retry_after_ms=?
 WHERE request_id=? AND participant=? AND phase='setup'`, nextPhase, nextRetry, nextRetryAfterMS, a.RequestID, a.Participant)
	return err
}

func (s *Store) closeOrphanACPTurns(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil {
		return err
	}
	if hasTurns {
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx, `UPDATE acp_turns SET
 status='closed', reconciled_at=?, ended_at=NULL, duration_ms=NULL, prompt_ms=NULL,
 outcome='interrupted', failure_kind='daemon_restart', blocked=0
WHERE status='open'
  AND EXISTS (SELECT 1 FROM work_requests r WHERE r.id=acp_turns.request_id AND `+requestSupportedProtocolSQL+`)
  AND claim_id NOT IN (SELECT claim FROM acp_assignments WHERE phase IN ('setup','running') AND claim!='')`, nowStr); err != nil {
			return err
		}
	}
	return tx.Commit()
}
