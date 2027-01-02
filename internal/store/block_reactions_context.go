package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

func workBlockReactionSourceActiveTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (bool, error) {
	req, err := loadWorkRequestTx(ctx, tx, r.RequestID)
	if err != nil {
		return false, err
	}
	if domain.IsRequestClosed(req.State) {
		return false, nil
	}
	switch r.BlockSource {
	case domain.RequestBlockSourceACP:
		return acpBlockReactionSourceActiveTx(ctx, tx, r)
	case domain.RequestBlockSourceReview:
		return reviewBlockReactionSourceActiveTx(ctx, tx, r)
	case domain.RequestBlockSourceAcceptanceCheck:
		return acceptanceCheckBlockReactionSourceActiveTx(ctx, tx, r)
	default:
		return false, nil
	}
}

func acpBlockReactionSourceActiveTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (bool, error) {
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		r.RequestID, r.Participant).Scan(&blocked); err != nil || !blocked {
		return false, err
	}
	if r.EventID == "" {
		return true, nil
	}
	hasEv, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasEv {
		return true, err
	}
	var latestEventID, latestSource string
	err = tx.QueryRowContext(ctx,
		`SELECT event_id, coalesce(json_extract(record,'$.block_source'),'')
 FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=?
 ORDER BY seq DESC LIMIT 1`,
		r.RequestID, r.Participant).Scan(&latestEventID, &latestSource)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return latestSource == domain.RequestBlockSourceACP && latestEventID == r.EventID, nil
}

func reviewBlockReactionSourceActiveTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (bool, error) {
	if found, active, err := cardReviewBlockSourceActiveByReviewIDTx(ctx, tx, r.RequestID, r.Participant, r.ReviewID, r.EventID); err != nil {
		return false, err
	} else if found {
		return active, nil
	}
	hasReviews, err := hasTable(ctx, tx, "request_reviews")
	if err != nil || !hasReviews {
		return false, err
	}
	var latestID, latestState string
	err = tx.QueryRowContext(ctx, "SELECT id, state FROM request_reviews WHERE request_id=? ORDER BY round DESC LIMIT 1", r.RequestID).Scan(&latestID, &latestState)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if latestID != r.ReviewID || !domain.ValidRequestBlockReviewState(latestState) {
		return false, nil
	}
	if r.Participant == "" {
		return latestState == string(domain.RequestReviewDegraded), nil
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM acp_assignments WHERE request_id=? AND participant=? AND phase='blocked')",
		r.RequestID, r.Participant).Scan(&blocked); err != nil || !blocked {
		return false, err
	}
	origin, err := lookupLatestParticipantBlockOriginTx(ctx, tx, r.RequestID, r.Participant)
	if err != nil {
		return false, err
	}
	if origin.Known {
		return origin.BlockSource == domain.RequestBlockSourceReview && origin.ReviewID == r.ReviewID &&
			(r.EventID == "" || origin.EventID == r.EventID), nil
	}
	return true, nil
}

func isRepeatCauseStoppedReview(rv domain.RequestReview) bool {
	if rv.Diagnostic != nil {
		if rv.Diagnostic.ReasonCode == "repeat_cause_stopped" || rv.Diagnostic.NextStep == "owner_review_repeat_stop" {
			return true
		}
		if rv.Diagnostic.NextStep == "review_round_limit_reached" {
			return false
		}
	}
	if strings.Contains(rv.StopReason, "review round limit") || strings.Contains(rv.StopReason, "round limit") {
		return false
	}
	return strings.Contains(rv.StopReason, "repeat-stop") || strings.Contains(rv.StopReason, "repeated cause")
}

func reviewRoundLimitReached(rv domain.RequestReview, participant string) bool {
	if isRepeatCauseStoppedReview(rv) {
		return false
	}
	if rv.Diagnostic != nil && rv.Diagnostic.NextStep == "review_round_limit_reached" {
		return true
	}
	if strings.Contains(rv.StopReason, "review round limit") || strings.Contains(rv.StopReason, "round limit") {
		return true
	}
	if participant != "" && rv.State == domain.RequestReviewFailed {
		return true
	}
	return false
}

func classifyReviewBlockCause(rv domain.RequestReview, limitReached bool) string {
	switch rv.State {
	case domain.RequestReviewFailed:
		if isRepeatCauseStoppedReview(rv) {
			return domain.BlockCauseReviewRepeatStopped
		}
		if limitReached {
			return domain.BlockCauseReviewRoundLimitFailed
		}
		return domain.BlockCauseReviewError
	case domain.RequestReviewDegraded:
		if limitReached {
			return domain.BlockCauseReviewRoundLimitDegraded
		}
		return domain.BlockCauseReviewDegraded
	case domain.RequestReviewInterrupted:
		return domain.BlockCauseReviewInterrupted
	default:
		return domain.BlockCauseReviewError
	}
}

func sanitizeFindingSeverityCounts(findings []domain.RequestReviewFinding) map[string]int {
	counts := map[string]int{}
	for _, f := range findings {
		sev := strings.ToLower(strings.TrimSpace(f.Severity))
		switch sev {
		case "critical", "major", "minor", "nit", "info":
			counts[sev]++
		default:
			counts["other"]++
		}
	}
	return counts
}

func lookupReviewForBlockContextTx(ctx context.Context, tx *sql.Tx, requestID, reviewID string) (rv domain.RequestReview, cardID string, totalRounds int, found bool, err error) {
	var raw []byte
	err = tx.QueryRowContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? AND id=?", requestID, reviewID).Scan(&raw)
	if err == nil {
		if uErr := json.Unmarshal(raw, &rv); uErr != nil {
			return domain.RequestReview{}, "", 0, false, uErr
		}
		totalRounds, err = countUsedReviewRoundsTx(ctx, tx, requestID)
		return rv, "", totalRounds, true, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.RequestReview{}, "", 0, false, err
	}
	if hasCardRev, hErr := hasTable(ctx, tx, "card_reviews"); hErr == nil && hasCardRev {
		var cardRaw []byte
		if cErr := tx.QueryRowContext(ctx, "SELECT record FROM card_reviews WHERE request_id=? AND id=?", requestID, reviewID).Scan(&cardRaw); cErr == nil {
			var crv domain.CardReview
			if uErr := json.Unmarshal(cardRaw, &crv); uErr != nil {
				return domain.RequestReview{}, "", 0, false, uErr
			}
			totalRounds, cErr = countCardUsedReviewRoundsTx(ctx, tx, requestID, crv.CardID)
			return cardReviewToRequestReviewProjection(crv), crv.CardID, totalRounds, true, cErr
		}
	}
	if syn, ok, sErr := loadCandidateRepeatStopAsCardReviewTx(ctx, tx, requestID, "", reviewID); sErr != nil {
		return domain.RequestReview{}, "", 0, false, sErr
	} else if ok {
		totalRounds, cErr := countCardUsedReviewRoundsTx(ctx, tx, requestID, syn.CardID)
		return cardReviewToRequestReviewProjection(syn), syn.CardID, totalRounds, true, cErr
	}
	return domain.RequestReview{}, "", 0, false, nil
}

func buildReviewBlockContextTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (*domain.BlockReactionReviewContext, string, error) {
	rv, cardID, totalRounds, found, err := lookupReviewForBlockContextTx(ctx, tx, r.RequestID, r.ReviewID)
	if err != nil {
		return nil, "", err
	}
	if !found {
		return nil, domain.BlockCauseReviewError, nil
	}
	limitReached := reviewRoundLimitReached(rv, r.Participant)
	causeCode := classifyReviewBlockCause(rv, limitReached)
	ctxOut := &domain.BlockReactionReviewContext{
		ReviewID:              rv.ID,
		CardID:                cardID,
		Round:                 rv.Round,
		Cycle:                 rv.Cycle,
		TotalRounds:           totalRounds,
		State:                 string(rv.State),
		RoundLimitReached:     limitReached,
		BaseRevision:          rv.BaseRevision,
		HeadRevision:          rv.HeadRevision,
		GatePassed:            rv.GatePassed,
		GatingCount:           rv.GatingCount,
		FindingsCount:         len(rv.Findings),
		FindingsTruncated:     rv.FindingsTruncated,
		FindingSeverityCounts: sanitizeFindingSeverityCounts(rv.Findings),
		OpenQuestionsCount:    len(rv.OpenQuestions),
		RetryOf:               rv.RetryOf,
		CreatedAt:             rv.CreatedAt,
		StartedAt:             rv.StartedAt,
		FinishedAt:            rv.FinishedAt,
	}
	if rv.Sources != nil {
		ctxOut.SourcesExpected = rv.Sources.Expected
		ctxOut.SourcesReported = rv.Sources.Reported
		ctxOut.SourcesDegradedCount = len(rv.Sources.Degraded)
	}
	if len(rv.CauseGroups) > 0 {
		ctxOut.CauseGroupsCount = len(rv.CauseGroups)
	}
	if cardID != "" && isRepeatCauseStoppedReview(rv) {
		if stop, sErr := loadCardReviewRepeatStopByReviewIDTx(ctx, tx, r.RequestID, rv.ID); sErr != nil {
			return nil, "", sErr
		} else if stop != nil {
			// Strictly typed privacy-safe metadata ONLY: no file paths, titles, or finding prose.
			ctxOut.RepeatStopActive = stop.State == domain.CardReviewRepeatStopActive
			ctxOut.RepeatStopID = stop.StopID
			ctxOut.PriorReviewID = stop.PriorReviewID
			ctxOut.ResultVersion = stop.ResultVersion
			ctxOut.PriorResultVersion = stop.PriorResultVersion
			ctxOut.PriorHeadRevision = stop.PriorHeadRevision
			ctxOut.RepeatProofBasis = stop.ProofBasis
			ctxOut.RemainingRounds = stop.RemainingRoundsAtStop
			ctxOut.EffectiveMaxRounds = stop.EffectiveMaxRoundsAtStop
			ctxOut.BudgetRemaining = stop.BudgetRemainingAtStop
			if !stop.BudgetRemainingAtStop && stop.EffectiveMaxRoundsAtStop > 0 {
				ctxOut.RoundLimitReached = true
			}
			ctxOut.MatchedFindingsCount = len(stop.MatchedFindings)
			if len(stop.StrategyOptions) > 0 {
				opts := make([]string, 0, len(stop.StrategyOptions))
				for _, opt := range stop.StrategyOptions {
					if opt.Available {
						opts = append(opts, opt.Strategy)
					}
				}
				ctxOut.StrategyOptions = opts
			}
		}
	}
	return ctxOut, causeCode, nil
}

func classifyACPBlockCause(turnPhase, outcome, failureKind string) string {
	switch {
	case outcome == "timeout" || failureKind == "timeout":
		return domain.BlockCauseACPTurnTimeout
	case outcome == "stalled" || failureKind == "no_handoff":
		return domain.BlockCauseACPTurnStalled
	case outcome == "failed_start" || turnPhase == "setup" ||
		failureKind == "preflight" || failureKind == "spawn" || failureKind == "init" || failureKind == "session" || failureKind == "config":
		return domain.BlockCauseACPSetupFailed
	case outcome == "interrupted" || failureKind == "daemon_restart":
		return domain.BlockCauseACPTurnInterrupted
	default:
		return domain.BlockCauseACPBlockedUnknown
	}
}

func loadACPTurnContextTx(ctx context.Context, tx *sql.Tx, requestID, participant, acpClaimID string, out *domain.BlockReactionACPContext) error {
	if acpClaimID == "" {
		return nil
	}
	hasTurns, err := hasTable(ctx, tx, "acp_turns")
	if err != nil || !hasTurns {
		return err
	}
	var phase, outcome, failureKind, stopReason, claimedAt, promptStartedAt, endedAt, reconciledAt sql.NullString
	var handedOff int
	err = tx.QueryRowContext(ctx,
		`SELECT phase, outcome, failure_kind, stop_reason, handed_off, claimed_at, prompt_started_at, ended_at, reconciled_at
 FROM acp_turns
 WHERE claim_id=? AND request_id=? AND participant=?`,
		acpClaimID, requestID, participant).Scan(&phase, &outcome, &failureKind, &stopReason, &handedOff, &claimedAt, &promptStartedAt, &endedAt, &reconciledAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	out.TurnPhase = phase.String
	out.TurnOutcome = outcome.String
	out.FailureKind = failureKind.String
	out.StopReason = stopReason.String
	out.HandedOff = handedOff
	out.ClaimedAt = nullStringPtr(claimedAt)
	out.PromptStartedAt = nullStringPtr(promptStartedAt)
	out.EndedAt = nullStringPtr(endedAt)
	out.ReconciledAt = nullStringPtr(reconciledAt)
	return nil
}

func buildACPBlockContextTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction, acpClaimID string) (*domain.BlockReactionACPContext, string, error) {
	role := "developer"
	cardID := r.Participant
	if r.Participant == domain.Coordinator {
		role = domain.Coordinator
		cardID = ""
	}
	out := &domain.BlockReactionACPContext{
		Participant: r.Participant,
		Role:        role,
		CardID:      cardID,
	}
	var assignPhase string
	err := tx.QueryRowContext(ctx, "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", r.RequestID, r.Participant).Scan(&assignPhase)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", err
	}
	if assignPhase == "" {
		assignPhase = "idle"
	}
	out.AssignmentPhase = assignPhase
	if cardID != "" {
		var cardState string
		err = tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.state'),'') FROM request_cards WHERE request_id=? AND id=?", r.RequestID, cardID).Scan(&cardState)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
		out.CardState = cardState
	}
	if err := loadACPTurnContextTx(ctx, tx, r.RequestID, r.Participant, acpClaimID, out); err != nil {
		return nil, "", err
	}
	return out, classifyACPBlockCause(out.TurnPhase, out.TurnOutcome, out.FailureKind), nil
}

func lookupReactionOccurredAtTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (string, error) {
	if r.EventID != "" {
		hasEv, err := hasTable(ctx, tx, "request_events")
		if err != nil {
			return "", err
		}
		if hasEv {
			var occurredAt string
			err = tx.QueryRowContext(ctx, "SELECT occurred_at FROM request_events WHERE event_id=? AND request_id=?", r.EventID, r.RequestID).Scan(&occurredAt)
			if err == nil && occurredAt != "" {
				return occurredAt, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
		}
	}
	return r.CreatedAt, nil
}

// GetScopedBlockReactionContext returns strictly sanitized, minimal typed cause
// metadata for one block reaction, authenticated to the active binding.
func (s *Store) GetScopedBlockReactionContext(ctx context.Context, bindingID, verifier, reactionID string) (domain.BlockReactionContext, error) {
	if !observerUUID(bindingID) || !observerUUID(reactionID) {
		return domain.BlockReactionContext{}, domain.Invalid("canonical binding and reaction UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	rec, err := loadBlockReactionRecordByIDTx(ctx, tx, reactionID)
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	r := rec.reaction
	if r.BindingID != b.ID || r.RequestID != b.RequestID {
		return domain.BlockReactionContext{}, &domain.Error{Code: "not_found", Message: "block reaction not found"}
	}
	req, err := loadWorkRequestTx(ctx, tx, r.RequestID)
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	t := requestTx{ctx: ctx, tx: tx, RequestID: req.ID, request: req}
	reviewRequired, err := t.effectiveReviewRequired()
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	active, err := workBlockReactionSourceActiveTx(ctx, tx, r)
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	occurredAt, err := lookupReactionOccurredAtTx(ctx, tx, r)
	if err != nil {
		return domain.BlockReactionContext{}, err
	}
	out := domain.BlockReactionContext{
		ReactionID:     r.ID,
		BindingID:      b.ID,
		RequestID:      r.RequestID,
		ProjectID:      r.ProjectID,
		RecipientID:    b.RecipientID,
		RequestState:   req.State,
		ReviewRequired: reviewRequired,
		BlockActive:    active,
		BlockSource:    r.BlockSource,
		Participant:    r.Participant,
		EventID:        r.EventID,
		OccurredAt:     occurredAt,
	}
	switch r.BlockSource {
	case domain.RequestBlockSourceReview:
		rvCtx, cause, err := buildReviewBlockContextTx(ctx, tx, r)
		if err != nil {
			return domain.BlockReactionContext{}, err
		}
		out.Review = rvCtx
		out.CauseCode = cause
	case domain.RequestBlockSourceACP:
		acpCtx, cause, err := buildACPBlockContextTx(ctx, tx, r, rec.acpClaimID)
		if err != nil {
			return domain.BlockReactionContext{}, err
		}
		out.ACP = acpCtx
		out.CauseCode = cause
	case domain.RequestBlockSourceAcceptanceCheck:
		acCtx, cause, err := buildAcceptanceCheckBlockContextTx(ctx, tx, r)
		if err != nil {
			return domain.BlockReactionContext{}, err
		}
		out.AcceptanceCheck = acCtx
		out.CauseCode = cause
	default:
		out.CauseCode = domain.BlockCauseACPBlockedUnknown
	}
	return out, nil
}

func classifyAcceptanceCheckBlockCause(state domain.AcceptanceCheckRunState) string {
	switch state {
	case domain.AcceptanceCheckFailed:
		return domain.BlockCauseAcceptanceCheckFailed
	case domain.AcceptanceCheckUnavailable:
		return domain.BlockCauseAcceptanceCheckUnavailable
	case domain.AcceptanceCheckTimedOut:
		return domain.BlockCauseAcceptanceCheckTimedOut
	case domain.AcceptanceCheckInterrupted:
		return domain.BlockCauseAcceptanceCheckInterrupted
	default:
		return domain.BlockCauseAcceptanceCheckError
	}
}

func buildAcceptanceCheckBlockContextTx(ctx context.Context, tx *sql.Tx, r domain.BlockReaction) (*domain.BlockReactionAcceptanceCheckContext, string, error) {
	var checkRunID, checkState string
	if r.EventID != "" {
		hasEv, err := hasTable(ctx, tx, "request_events")
		if err != nil {
			return nil, "", err
		}
		if hasEv {
			err = tx.QueryRowContext(ctx, `SELECT coalesce(json_extract(record,'$.check_run_id'),''), coalesce(json_extract(record,'$.check_state'),'')
 FROM request_events WHERE event_id=? AND request_id=?`, r.EventID, r.RequestID).Scan(&checkRunID, &checkState)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, "", err
			}
		}
	}
	hasRuns, err := hasTable(ctx, tx, "request_acceptance_runs")
	if err != nil {
		return nil, "", err
	}
	if hasRuns && checkRunID != "" {
		var raw []byte
		err = tx.QueryRowContext(ctx, `SELECT record FROM request_acceptance_runs WHERE request_id=? AND id=?`, r.RequestID, checkRunID).Scan(&raw)
		if err == nil {
			var run domain.AcceptanceCheckRun
			if uErr := json.Unmarshal(raw, &run); uErr != nil {
				return nil, "", uErr
			}
			return &domain.BlockReactionAcceptanceCheckContext{
				CheckRunID: run.ID,
				CheckID:    run.CheckID,
				CheckKind:  string(run.Kind),
				CheckState: string(run.State),
				Profile:    run.Profile,
				Revision:   run.Revision,
				Summary:    run.Summary,
			}, classifyAcceptanceCheckBlockCause(run.State), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
	}
	if cardCtx, cardCause, found, cErr := buildCardAcceptanceCheckBlockContextTx(ctx, tx, r, checkRunID); cErr != nil {
		return nil, "", cErr
	} else if found {
		return cardCtx, cardCause, nil
	}
	return nil, classifyAcceptanceCheckBlockCause(domain.AcceptanceCheckRunState(checkState)), nil
}

func buildCardAcceptanceCheckBlockContextTx(
	ctx context.Context,
	tx *sql.Tx,
	r domain.BlockReaction,
	checkRunID string,
) (*domain.BlockReactionAcceptanceCheckContext, string, bool, error) {
	hasCardRuns, err := hasTable(ctx, tx, "card_acceptance_runs")
	if err != nil || !hasCardRuns {
		return nil, "", false, err
	}
	runID := checkRunID
	if runID == "" {
		if _, parsedRunID, _, ok := parseCardAcceptanceSourceID(r.SourceID); ok {
			runID = parsedRunID
		}
	}
	if runID == "" {
		return nil, "", false, nil
	}
	row := tx.QueryRowContext(ctx, `SELECT `+cardAcceptanceRunCols+` FROM card_acceptance_runs WHERE request_id=? AND id=?`, r.RequestID, runID)
	run, err := scanCardAcceptanceRunRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	checkKind := string(domain.AcceptanceCheckKindIntegration)
	if run.ArtifactDigest != "" {
		checkKind = string(domain.AcceptanceCheckKindArtifact)
	}
	if criteria, cErr := loadRequestAcceptanceCriteriaTx(ctx, tx, run.RequestID, run.ProjectID); cErr != nil {
		return nil, "", false, cErr
	} else if criteria != nil {
		for _, chk := range criteria.Checks {
			if chk.ID == run.CheckID {
				checkKind = string(chk.Kind)
				break
			}
		}
	}
	return &domain.BlockReactionAcceptanceCheckContext{
		CheckRunID: run.ID,
		CheckID:    run.CheckID,
		CheckKind:  checkKind,
		CheckState: string(run.State),
		Profile:    run.VerifierProfile,
		Revision:   run.Revision,
		Summary:    run.Summary,
	}, classifyAcceptanceCheckBlockCause(run.State), true, nil
}

// ScopedBlockReactionEventQuery filters work_blocked events for one active binding.
type ScopedBlockReactionEventQuery struct {
	InstanceID string
	After      int64
	Limit      int
}

func validateScopedBlockEventQuery(q *ScopedBlockReactionEventQuery) error {
	if q.Limit == 0 {
		q.Limit = 100
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 500 {
		return domain.Invalid("invalid event cursor or limit")
	}
	if q.InstanceID != "" && !observerUUID(q.InstanceID) {
		return domain.Invalid("canonical instance UUID required")
	}
	return nil
}

// ScopedBlockReactionEvents returns a bounded chronological page of work_blocked
// events strictly scoped to the authenticated active binding's request.
func (s *Store) ScopedBlockReactionEvents(ctx context.Context, bindingID, verifier string, q ScopedBlockReactionEventQuery) (RequestEventPage, error) {
	page := RequestEventPage{Events: []domain.RequestEvent{}, NextAfter: q.After}
	if !observerUUID(bindingID) {
		return page, domain.Invalid("canonical binding UUID required")
	}
	if err := validateScopedBlockEventQuery(&q); err != nil {
		return page, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return page, err
	}
	defer func() { _ = tx.Rollback() }()
	b, err := authBlockReactionBindingTx(ctx, tx, bindingID, verifier)
	if err != nil {
		return page, err
	}
	var high int64
	if err = tx.QueryRowContext(ctx,
		"SELECT instance_id,(SELECT coalesce(max(seq),0) FROM request_events WHERE request_id=? AND kind='work_blocked') FROM metadata WHERE id=1",
		b.RequestID).Scan(&page.InstanceID, &high); err != nil {
		return page, err
	}
	if (q.InstanceID != "" && q.InstanceID != page.InstanceID) || q.After > high {
		return page, &domain.Error{Code: "reset_required", Message: "event stream reset required"}
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT seq,event_id,request_id,project_id,kind,occurred_at,record
 FROM request_events WHERE request_id=? AND kind='work_blocked' AND seq>? ORDER BY seq LIMIT ?`,
		b.RequestID, q.After, q.Limit+1)
	if err != nil {
		return page, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(page.Events) == q.Limit {
			page.HasMore = true
			break
		}
		var ev domain.RequestEvent
		var raw string
		if err = rows.Scan(&ev.Seq, &ev.EventID, &ev.RequestID, &ev.ProjectID, &ev.Kind, &ev.OccurredAt, &raw); err != nil {
			return page, err
		}
		var payload requestEventPayload
		if err = json.Unmarshal([]byte(raw), &payload); err != nil {
			return page, err
		}
		ev.InstanceID = page.InstanceID
		ev.BlockSource = payload.BlockSource
		ev.Participant = payload.Participant
		ev.ReviewID = payload.ReviewID
		ev.ReviewState = payload.ReviewState
		ev.CheckRunID = payload.CheckRunID
		ev.CheckState = payload.CheckState
		page.Events = append(page.Events, ev)
	}
	if err = rows.Err(); err != nil {
		return page, err
	}
	if err = rows.Close(); err != nil {
		return page, err
	}
	if page.HasMore {
		page.NextAfter = page.Events[len(page.Events)-1].Seq
	} else {
		page.NextAfter = max(q.After, high)
	}
	return page, nil
}
