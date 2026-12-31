package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// ACPTurnProfile carries privacy-safe profile metadata captured when an ACP turn starts.
type ACPTurnProfile struct {
	Key        string
	Name       string
	Version    string
	AttemptNo  int64
	Model      *string
	LevelID    *string
	LevelValue *string
}

func migrateACPActivity(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 32 {
		var columns int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('acp_turns')
 WHERE name IN ('activity_kind','activity_status','activity_observed_at')`).Scan(&columns); err != nil {
			return err
		}
		switch columns {
		case 0:
			if _, err := tx.ExecContext(ctx, `
ALTER TABLE acp_turns ADD COLUMN activity_kind TEXT;
ALTER TABLE acp_turns ADD COLUMN activity_status TEXT;
ALTER TABLE acp_turns ADD COLUMN activity_observed_at TEXT;
`); err != nil {
				return fmt.Errorf("upgrade ACP activity schema: %w", err)
			}
		case 3:
		default:
			return errors.New("incomplete ACP activity columns")
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=32"); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT activity_kind, activity_status, activity_observed_at FROM acp_turns LIMIT 0",
	}, "invalid ACP activity schema")
}

// RecordACPActivity updates a single open attempt. SQLite checks the current
// assignment in the same write transaction as the update.
func (s *Store) RecordACPActivity(ctx context.Context, a *ACPAssignment, activity domain.ACPActivity, observedAt time.Time) (bool, error) {
	if !activity.Valid() || observedAt.IsZero() {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE acp_turns
 SET activity_kind=?, activity_status=?, activity_observed_at=?
 WHERE claim_id=? AND request_id=? AND participant=? AND status='open' AND phase='running'
 AND EXISTS (SELECT 1 FROM acp_assignments a
             WHERE a.request_id=acp_turns.request_id AND a.participant=acp_turns.participant
               AND a.claim=acp_turns.claim_id AND a.phase='running')`,
		activity.Kind, activity.Status, observedAt.UTC().Format(time.RFC3339Nano), a.Claim, a.RequestID, a.Participant)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ACPTurnStart carries adapter and session attributes confirmed before prompting.
// VerifiedBranch and VerifiedHead carry the caller-verified workspace branch and
// HEAD; both are optional together and omitted by older callers, which leaves
// the start snapshot unwritten and the handoff recovery positive path unavailable.
type ACPTurnStart struct {
	Adapter        *string
	AdapterVersion *string
	SessionReused  *bool
	VerifiedBranch *string
	VerifiedHead   *string
	TurnStartHead  *string
}

// ACPTurnCost represents a monetary cost reported with an explicit currency code.
type ACPTurnCost struct {
	Amount   float64
	Currency string
}

// ACPTurnUsage holds optional per-turn usage counters reported by an adapter.
type ACPTurnUsage struct {
	ModelCalls        *int64
	InputTokens       *int64
	OutputTokens      *int64
	CachedReadTokens  *int64
	CachedWriteTokens *int64
	ThoughtTokens     *int64
	TotalTokens       *int64
	Cost              *ACPTurnCost
}

// Handoff clearance values carried in memory by ACPTurnFinish. They are
// distinct from the durable recovery bookkeeping introduced in schema v38
// (acp_claim_receipts, acp_turn_starts, acp_handoff_fact_messages). Unknown
// neither proves clearance nor by itself vetoes recovery; denied and veto
// block the positive path.
const (
	HandoffClearanceUnknown = "unknown"
	HandoffClearanceDenied  = "denied"
	HandoffClearanceClear   = "clear"
	HandoffClearanceVeto    = "veto"
)

// ACP channel reachability observed in memory for one turn claim.
// Empty string means unobserved (for example in standalone store tests).
const (
	ACPChannelUnknown     = ""
	ACPChannelReached     = "reached"
	ACPChannelUnreachable = "unreachable"
)

// ACPTurnFinish captures the observed terminal outcome and usage of a turn.
type ACPTurnFinish struct {
	Adapter                   *string
	AdapterVersion            *string
	ProfileKey                string
	FailureKind               string
	FailureStage              string
	RPCCode                   *int
	RPCErrorCategory          string
	SetupRetryable            bool
	SetupMissingModelOption   bool
	StopReason                *string
	SessionReused             bool
	PromptFinished            bool
	IsRecovery                bool
	Usage                     ACPTurnUsage
	PrePromptSessionCost      *ACPTurnCost
	SessionCost               *ACPTurnCost
	ExplicitTurnCost          bool
	HandoffClearance          string
	ArtelTransport            string
	LoadFallback              bool
	PermissionApprovals       int
	PermissionDenials         int
	PermissionConnectDenials  int
	PermissionPromptDenials   int
	PermissionDeniedArtelMCP  int
	PermissionDeniedNonArtel  int
	AdapterPermissionDenials  int
	AdapterPermissionTimeouts int
	ToolCallsObserved         int
	FailedToolCalls           int
	MCPAttached               bool
	MCPStatusObserved         bool
	MCPStarted                bool
	MCPInitialized            bool
	MCPToolsListed            bool
	MCPToolCalls              int
	ProfileSandboxed          bool
	ChannelState              string
	APICalls                  int
	APIErrors                 int
	// HandoffEvidence carries caller-verified finish workspace facts from a
	// tip-lock protected read. Nil leaves server-side handoff recovery off;
	// older callers do not set it.
	HandoffEvidence *ACPHandoffFinishEvidence
}

// ACPTurn represents one durable ACP turn observation row.
type ACPTurn struct {
	ClaimID              string
	ProjectID            string
	RequestID            string
	Participant          string
	Role                 string
	CardID               *string
	Status               string
	Phase                string
	ClaimedAt            string
	PromptStartedAt      *string
	EndedAt              *string
	ReconciledAt         *string
	DurationMS           *int64
	SetupMS              *int64
	PromptMS             *int64
	Outcome              *string
	FailureKind          *string
	StopReason           *string
	HandedOff            int
	Blocked              bool
	UnblockedAt          *string
	RecoveryMode         *string
	SessionReused        *bool
	Adapter              *string
	AdapterVersion       *string
	ProfileKey           *string
	ConfiguredModel      *string
	ConfiguredLevelID    *string
	ConfiguredLevelValue *string
	Usage                ACPTurnUsage
}

// ACPTurnFilter restricts ListACPTurns queries.
type ACPTurnFilter struct {
	ProjectID string
	RequestID string
	CardID    string
	Status    string
}

func hasTable(ctx context.Context, tx *sql.Tx, name string) (bool, error) {
	var count int
	err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&count)
	return count > 0, err
}

func nullableStrPtr(p *string) any {
	if p == nil || *p == "" {
		return nil
	}
	return *p
}

func nullableInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableBoolPtr(p *bool) any {
	if p == nil {
		return nil
	}
	if *p {
		return 1
	}
	return 0
}

func nullableCost(c *ACPTurnCost) (amount, currency any) {
	if c == nil || c.Currency == "" || math.IsNaN(c.Amount) || math.IsInf(c.Amount, 0) || c.Amount < 0 {
		return nil, nil
	}
	return c.Amount, c.Currency
}

func sessionDigest(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:])
}

func validFailureKind(kind string) string {
	switch kind {
	case "preflight", "spawn", "init", "session", "config", "timeout",
		"non_end_turn", "rpc_error", "wire_error", "no_handoff", "no_longer_ready", "daemon_restart":
		return kind
	default:
		return ""
	}
}

func elapsedMS(inMem time.Time, stored string, now time.Time) *int64 {
	var d time.Duration
	switch {
	case !inMem.IsZero():
		d = now.Sub(inMem)
	case stored != "":
		parsed, err := time.Parse(time.RFC3339Nano, stored)
		if err != nil {
			return nil
		}
		d = now.Sub(parsed)
	default:
		return nil
	}
	ms := max(int64(0), d.Milliseconds())
	return &ms
}

func insertOpenACPTurn(ctx context.Context, tx *sql.Tx, a ACPAssignment, profile ACPTurnProfile, claimedAt string) error {
	role := "developer"
	var cardID any = a.Participant
	if a.Participant == domain.Coordinator {
		role = domain.Coordinator
		cardID = nil
	}
	attemptNo := profile.AttemptNo
	if attemptNo < 1 {
		attemptNo = 1
	}
	hasV43Cols, err := hasColumn(ctx, tx, "acp_turns", "attempt_no")
	if err != nil {
		return err
	}
	if hasV43Cols {
		_, err = tx.ExecContext(ctx, `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,
 profile_key,profile_name,profile_version,attempt_no,configured_model,configured_level_id,configured_level_value
) VALUES(?,?,?,?,?,?,'open','setup',?,?,?,?,?,?,?,?)`,
			a.Claim, a.ProjectID, a.RequestID, a.Participant, role, cardID, claimedAt,
			nullable(profile.Key), nullable(profile.Name), nullable(profile.Version), attemptNo,
			nullableStrPtr(profile.Model), nullableStrPtr(profile.LevelID), nullableStrPtr(profile.LevelValue))
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,
 profile_key,configured_model,configured_level_id,configured_level_value
) VALUES(?,?,?,?,?,?,'open','setup',?,?,?,?,?)`,
		a.Claim, a.ProjectID, a.RequestID, a.Participant, role, cardID, claimedAt,
		nullable(profile.Key), nullableStrPtr(profile.Model), nullableStrPtr(profile.LevelID), nullableStrPtr(profile.LevelValue))
	return err
}

func markACPTurnRunning(ctx context.Context, tx *sql.Tx, a *ACPAssignment, profileKey string, meta ACPTurnStart, now time.Time, nowStr string) error {
	var claimedAt string
	err := tx.QueryRowContext(ctx, "SELECT claimed_at FROM acp_turns WHERE claim_id=? AND status='open'", a.Claim).Scan(&claimedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	setupMS := elapsedMS(a.ClaimedAt, claimedAt, now)
	var startHead *string
	if meta.VerifiedHead != nil && validRevision(*meta.VerifiedHead) {
		startHead = meta.VerifiedHead
	} else if meta.TurnStartHead != nil && validRevision(*meta.TurnStartHead) {
		startHead = meta.TurnStartHead
	}
	hasStartHead, err := hasColumn(ctx, tx, "acp_turns", "start_head")
	if err != nil {
		return err
	}
	if hasStartHead {
		_, err = tx.ExecContext(ctx, `UPDATE acp_turns SET
 phase='running', prompt_started_at=?, setup_ms=?,
 adapter=coalesce(?, adapter),
 adapter_version=coalesce(?, adapter_version),
 session_reused=coalesce(?, session_reused),
 profile_key=coalesce(profile_key, ?),
 start_head=coalesce(?, start_head)
WHERE claim_id=? AND status='open'`,
			nowStr, nullableInt64Ptr(setupMS),
			nullableStrPtr(meta.Adapter), nullableStrPtr(meta.AdapterVersion), nullableBoolPtr(meta.SessionReused),
			nullable(profileKey), nullableStrPtr(startHead), a.Claim)
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE acp_turns SET
 phase='running', prompt_started_at=?, setup_ms=?,
 adapter=coalesce(?, adapter),
 adapter_version=coalesce(?, adapter_version),
 session_reused=coalesce(?, session_reused),
 profile_key=coalesce(profile_key, ?)
WHERE claim_id=? AND status='open'`,
		nowStr, nullableInt64Ptr(setupMS),
		nullableStrPtr(meta.Adapter), nullableStrPtr(meta.AdapterVersion), nullableBoolPtr(meta.SessionReused),
		nullable(profileKey), a.Claim)
	return err
}

func markACPTurnReleased(ctx context.Context, tx *sql.Tx, a *ACPAssignment, profileKey string, meta ACPTurnStart, now time.Time, nowStr string) error {
	var claimedAt string
	err := tx.QueryRowContext(ctx, "SELECT claimed_at FROM acp_turns WHERE claim_id=? AND status='open'", a.Claim).Scan(&claimedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dur := elapsedMS(a.ClaimedAt, claimedAt, now)
	_, err = tx.ExecContext(ctx, `UPDATE acp_turns SET
 status='closed', ended_at=?, reconciled_at=NULL, duration_ms=?, setup_ms=?, prompt_ms=NULL,
 outcome='released', failure_kind='no_longer_ready', blocked=0,
 adapter=coalesce(?, adapter),
 adapter_version=coalesce(?, adapter_version),
 session_reused=coalesce(?, session_reused),
 profile_key=coalesce(profile_key, ?)
WHERE claim_id=? AND status='open'`,
		nowStr, nullableInt64Ptr(dur), nullableInt64Ptr(dur),
		nullableStrPtr(meta.Adapter), nullableStrPtr(meta.AdapterVersion), nullableBoolPtr(meta.SessionReused),
		nullable(profileKey), a.Claim)
	return err
}

func classifyACPTurnOutcome(phase string, handedOff int, setupReason, next string, obs ACPTurnFinish) (outcome, failureKind string) {
	if obs.IsRecovery {
		return "interrupted", "daemon_restart"
	}
	if phase == "setup" {
		if obs.FailureKind == "timeout" {
			return "timeout", "timeout"
		}
		return "failed_start", validFailureKind(obs.FailureKind)
	}
	if setupReason == "" {
		if next == "blocked" {
			return "stalled", "no_handoff"
		}
		if handedOff >= 1 || next == "idle" {
			return "completed", ""
		}
		return "stalled", "no_handoff"
	}
	if obs.FailureKind == "timeout" {
		return "timeout", "timeout"
	}
	return "interrupted", validFailureKind(obs.FailureKind)
}

func upsertSessionUsage(ctx context.Context, tx *sql.Tx, requestID, participant, sessionID string, cost *ACPTurnCost, clean bool) error {
	cleanInt := 0
	if clean {
		cleanInt = 1
	}
	amt, curr := nullableCost(cost)
	if !clean {
		amt, curr = nil, nil
	}
	key := sessionDigest(sessionID)
	_, err := tx.ExecContext(ctx, `INSERT INTO acp_session_usage(
 request_id,participant,session_key,cumulative_cost_amount,cumulative_cost_currency,clean
) VALUES(?,?,?,?,?,?)
ON CONFLICT(request_id,participant) DO UPDATE SET
 session_key=excluded.session_key,
 cumulative_cost_amount=excluded.cumulative_cost_amount,
 cumulative_cost_currency=excluded.cumulative_cost_currency,
 clean=excluded.clean`, requestID, participant, key, amt, curr, cleanInt)
	return err
}

func loadSessionUsageBaseline(ctx context.Context, tx *sql.Tx, requestID, participant, sessionID string) (*ACPTurnCost, error) {
	wantKey := sessionDigest(sessionID)
	if wantKey == "" {
		return nil, nil
	}
	var prevKey string
	var amt sql.NullFloat64
	var curr sql.NullString
	var clean int
	err := tx.QueryRowContext(ctx, `SELECT session_key,cumulative_cost_amount,cumulative_cost_currency,clean
 FROM acp_session_usage WHERE request_id=? AND participant=?`, requestID, participant).Scan(&prevKey, &amt, &curr, &clean)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if clean != 1 || prevKey == "" || prevKey != wantKey || !amt.Valid || !curr.Valid {
		return nil, nil
	}
	return &ACPTurnCost{Amount: amt.Float64, Currency: curr.String}, nil
}

func costDelta(baseline, current *ACPTurnCost) *ACPTurnCost {
	if baseline == nil || current == nil || baseline.Currency != current.Currency || current.Amount < baseline.Amount {
		return nil
	}
	delta := current.Amount - baseline.Amount
	if math.IsNaN(delta) || math.IsInf(delta, 0) || delta < 0 {
		return nil
	}
	return &ACPTurnCost{Amount: delta, Currency: current.Currency}
}

func resolveACPTurnCost(ctx context.Context, tx *sql.Tx, a *ACPAssignment, sessionID string, storedReused sql.NullInt64, obs ACPTurnFinish) (*ACPTurnCost, error) {
	if obs.ExplicitTurnCost && obs.Usage.Cost != nil {
		if obs.SessionCost != nil {
			if err := upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, obs.SessionCost, true); err != nil {
				return nil, err
			}
		} else {
			if err := upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, nil, false); err != nil {
				return nil, err
			}
		}
		return obs.Usage.Cost, nil
	}
	if obs.SessionCost == nil {
		if err := upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, nil, false); err != nil {
			return nil, err
		}
		return nil, nil
	}
	reused := obs.SessionReused || (storedReused.Valid && storedReused.Int64 != 0)
	var baseline *ACPTurnCost
	switch {
	case !reused:
		baseline = &ACPTurnCost{Amount: 0, Currency: obs.SessionCost.Currency}
	case obs.PrePromptSessionCost != nil:
		baseline = obs.PrePromptSessionCost
	default:
		var err error
		baseline, err = loadSessionUsageBaseline(ctx, tx, a.RequestID, a.Participant, sessionID)
		if err != nil {
			return nil, err
		}
	}
	turnCost := costDelta(baseline, obs.SessionCost)
	if err := upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, obs.SessionCost, true); err != nil {
		return nil, err
	}
	return turnCost, nil
}

func resolveACPTurnUsage(ctx context.Context, tx *sql.Tx, a *ACPAssignment, phase, sessionID string, storedReused sql.NullInt64, obs ACPTurnFinish) (ACPTurnUsage, error) {
	if phase != "running" || obs.IsRecovery || !obs.PromptFinished {
		if phase == "running" {
			if err := upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, nil, false); err != nil {
				return ACPTurnUsage{}, err
			}
		}
		return ACPTurnUsage{}, nil
	}
	usage := obs.Usage
	cost, err := resolveACPTurnCost(ctx, tx, a, sessionID, storedReused, obs)
	if err != nil {
		return ACPTurnUsage{}, err
	}
	usage.Cost = cost
	return usage, nil
}

func finishACPTurnTiming(a *ACPAssignment, phase string, obs ACPTurnFinish, now time.Time, nowStr string, claimedAt string, promptStarted sql.NullString, setupMS sql.NullInt64) (endedAt, reconciledAt any, durOut, setupOut, promptOut *int64) {
	if setupMS.Valid {
		v := setupMS.Int64
		setupOut = &v
	}
	if obs.IsRecovery {
		return nil, nowStr, nil, setupOut, nil
	}
	durOut = elapsedMS(a.ClaimedAt, claimedAt, now)
	if phase == "setup" {
		setupOut = durOut
		return nowStr, nil, durOut, setupOut, nil
	}
	promptOut = elapsedMS(a.PromptStartedAt, promptStarted.String, now)
	if setupOut == nil && promptStarted.Valid {
		if ps, err := time.Parse(time.RFC3339Nano, promptStarted.String); err == nil {
			setupOut = elapsedMS(a.ClaimedAt, claimedAt, ps)
		}
	}
	return nowStr, nil, durOut, setupOut, promptOut
}

func finishACPTurn(ctx context.Context, tx *sql.Tx, a *ACPAssignment, phase string, handedOff int, sessionID, setupReason, next, recoveryMode string, obs ACPTurnFinish, now time.Time, nowStr string) error {
	var claimedAt string
	var promptStarted sql.NullString
	var setupMS, storedReused sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT claimed_at,prompt_started_at,setup_ms,session_reused
 FROM acp_turns WHERE claim_id=?`, a.Claim).Scan(&claimedAt, &promptStarted, &setupMS, &storedReused)
	if errors.Is(err, sql.ErrNoRows) {
		if phase == "running" {
			return upsertSessionUsage(ctx, tx, a.RequestID, a.Participant, sessionID, nil, false)
		}
		return nil
	}
	if err != nil {
		return err
	}
	outcome, failureKind := classifyACPTurnOutcome(phase, handedOff, setupReason, next, obs)
	usage, err := resolveACPTurnUsage(ctx, tx, a, phase, sessionID, storedReused, obs)
	if err != nil {
		return err
	}
	endedAt, reconciledAt, durOut, setupOut, promptOut := finishACPTurnTiming(a, phase, obs, now, nowStr, claimedAt, promptStarted, setupMS)
	blocked := 0
	if next == "blocked" {
		blocked = 1
	}
	costAmt, costCurr := nullableCost(usage.Cost)
	_, err = tx.ExecContext(ctx, `UPDATE acp_turns SET
 status='closed', ended_at=?, reconciled_at=?,
 duration_ms=?, setup_ms=?, prompt_ms=?,
 outcome=?, failure_kind=?, stop_reason=?,
 handed_off=?, blocked=?, recovery_mode=?,
 adapter=coalesce(adapter, ?), adapter_version=coalesce(adapter_version, ?),
 usage_model_calls=?, usage_input_tokens=?, usage_output_tokens=?,
 usage_cached_read_tokens=?, usage_cached_write_tokens=?, usage_thought_tokens=?, usage_total_tokens=?,
 usage_cost_amount=?, usage_cost_currency=?
WHERE claim_id=?`,
		endedAt, reconciledAt,
		nullableInt64Ptr(durOut), nullableInt64Ptr(setupOut), nullableInt64Ptr(promptOut),
		outcome, nullable(failureKind), nullableStrPtr(obs.StopReason),
		handedOff, blocked, nullable(recoveryMode),
		nullableStrPtr(obs.Adapter), nullableStrPtr(obs.AdapterVersion),
		nullableInt64Ptr(usage.ModelCalls), nullableInt64Ptr(usage.InputTokens), nullableInt64Ptr(usage.OutputTokens),
		nullableInt64Ptr(usage.CachedReadTokens), nullableInt64Ptr(usage.CachedWriteTokens), nullableInt64Ptr(usage.ThoughtTokens), nullableInt64Ptr(usage.TotalTokens),
		costAmt, costCurr, a.Claim)
	return err
}

const acpTurnCoreColumns = `claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,reconciled_at,
 outcome,failure_kind,stop_reason,handed_off,blocked,unblocked_at,recovery_mode,
 adapter,adapter_version,profile_key,configured_model,configured_level_id,configured_level_value,
 usage_model_calls,usage_input_tokens,usage_output_tokens,usage_cached_read_tokens,
 usage_cached_write_tokens,usage_thought_tokens,usage_total_tokens,usage_cost_amount,usage_cost_currency`

const acpTurnColumns = acpTurnCoreColumns + `,duration_ms,setup_ms,prompt_ms,session_reused`

func nullStrToPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func nullIntToPtr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullBoolToPtr(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	b := v.Int64 != 0
	return &b
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanACPTurnCore(row rowScanner, prefix, suffix []any) (ACPTurn, error) {
	var t ACPTurn
	var cardID, promptStarted, endedAt, reconciledAt sql.NullString
	var outcome, failureKind, stopReason, unblockedAt, recoveryMode sql.NullString
	var blocked int
	var adapter, adapterVersion, profileKey, cfgModel, cfgLevelID, cfgLevelVal sql.NullString
	var calls, inTok, outTok, readTok, writeTok, thoughtTok, totalTok sql.NullInt64
	var costAmt sql.NullFloat64
	var costCurr sql.NullString

	core := []any{
		&t.ClaimID, &t.ProjectID, &t.RequestID, &t.Participant, &t.Role, &cardID, &t.Status, &t.Phase,
		&t.ClaimedAt, &promptStarted, &endedAt, &reconciledAt,
		&outcome, &failureKind, &stopReason, &t.HandedOff, &blocked, &unblockedAt, &recoveryMode,
		&adapter, &adapterVersion, &profileKey, &cfgModel, &cfgLevelID, &cfgLevelVal,
		&calls, &inTok, &outTok, &readTok, &writeTok, &thoughtTok, &totalTok, &costAmt, &costCurr,
	}
	dest := make([]any, 0, len(prefix)+len(core)+len(suffix))
	dest = append(dest, prefix...)
	dest = append(dest, core...)
	dest = append(dest, suffix...)
	if err := row.Scan(dest...); err != nil {
		return ACPTurn{}, err
	}
	t.CardID = nullStrToPtr(cardID)
	t.PromptStartedAt = nullStrToPtr(promptStarted)
	t.EndedAt = nullStrToPtr(endedAt)
	t.ReconciledAt = nullStrToPtr(reconciledAt)
	t.Outcome = nullStrToPtr(outcome)
	t.FailureKind = nullStrToPtr(failureKind)
	t.StopReason = nullStrToPtr(stopReason)
	t.Blocked = blocked != 0
	t.UnblockedAt = nullStrToPtr(unblockedAt)
	t.RecoveryMode = nullStrToPtr(recoveryMode)
	t.Adapter = nullStrToPtr(adapter)
	t.AdapterVersion = nullStrToPtr(adapterVersion)
	t.ProfileKey = nullStrToPtr(profileKey)
	t.ConfiguredModel = nullStrToPtr(cfgModel)
	t.ConfiguredLevelID = nullStrToPtr(cfgLevelID)
	t.ConfiguredLevelValue = nullStrToPtr(cfgLevelVal)
	t.Usage = ACPTurnUsage{
		ModelCalls:        nullIntToPtr(calls),
		InputTokens:       nullIntToPtr(inTok),
		OutputTokens:      nullIntToPtr(outTok),
		CachedReadTokens:  nullIntToPtr(readTok),
		CachedWriteTokens: nullIntToPtr(writeTok),
		ThoughtTokens:     nullIntToPtr(thoughtTok),
		TotalTokens:       nullIntToPtr(totalTok),
	}
	if costAmt.Valid && costCurr.Valid {
		t.Usage.Cost = &ACPTurnCost{Amount: costAmt.Float64, Currency: costCurr.String}
	}
	return t, nil
}

func scanACPTurn(row rowScanner) (ACPTurn, error) {
	var durMS, setupMS, promptMS, sessionReused sql.NullInt64
	t, err := scanACPTurnCore(row, nil, []any{&durMS, &setupMS, &promptMS, &sessionReused})
	if err != nil {
		return ACPTurn{}, err
	}
	t.DurationMS = nullIntToPtr(durMS)
	t.SetupMS = nullIntToPtr(setupMS)
	t.PromptMS = nullIntToPtr(promptMS)
	t.SessionReused = nullBoolToPtr(sessionReused)
	return t, nil
}

// ACPTurn returns one persisted turn observation by claim ID.
func (s *Store) ACPTurn(ctx context.Context, claimID string) (ACPTurn, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+acpTurnColumns+" FROM acp_turns WHERE claim_id=?", claimID)
	t, err := scanACPTurn(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ACPTurn{}, &domain.Error{Code: "not_found", Message: "ACP turn not found"}
	}
	return t, err
}

// ListACPTurns returns durable ACP turn observations ordered chronologically.
func (s *Store) ListACPTurns(ctx context.Context, filter ACPTurnFilter) ([]ACPTurn, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+acpTurnColumns+` FROM acp_turns
 WHERE (?='' OR project_id=?) AND (?='' OR request_id=?) AND (?='' OR card_id=?) AND (?='' OR status=?)
 ORDER BY claimed_at, rowid`,
		filter.ProjectID, filter.ProjectID,
		filter.RequestID, filter.RequestID,
		filter.CardID, filter.CardID,
		filter.Status, filter.Status)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var turns []ACPTurn
	for rows.Next() {
		t, err := scanACPTurn(rows)
		if err != nil {
			return nil, err
		}
		turns = append(turns, t)
	}
	return turns, rows.Err()
}
