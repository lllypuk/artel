package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type repeatStopContextPayload struct {
	ProofBasis               string                                  `json:"proof_basis,omitempty"`
	Criterion                string                                  `json:"criterion,omitempty"`
	Mechanism                string                                  `json:"mechanism,omitempty"`
	Effect                   string                                  `json:"effect,omitempty"`
	ControlCase              string                                  `json:"control_case,omitempty"`
	Counterexample           string                                  `json:"counterexample,omitempty"`
	WhatChanged              []domain.CardReviewVersionChange        `json:"what_changed,omitempty"`
	RemainingRoundsAtStop    int                                     `json:"remaining_rounds_at_stop,omitempty"`
	EffectiveMaxRoundsAtStop int                                     `json:"effective_max_rounds_at_stop,omitempty"`
	BudgetRemainingAtStop    bool                                    `json:"budget_remaining_at_stop,omitempty"`
	StrategyOptions          []domain.CardReviewRepeatStrategyOption `json:"strategy_options,omitempty"`
}

func scanCardReviewRepeatStopFullRow(scan func(...any) error) (domain.CardReviewRepeatStop, int, bool, error) {
	var (
		s                    domain.CardReviewRepeatStop
		causeKeysJSON        string
		matchedFindingsJSON  string
		verifiedControlsJSON string
		contextJSON          string
		gatingCount          int
		findingsTruncInt     int
	)
	err := scan(
		&s.StopID, &s.RequestID, &s.CardID, &s.ReviewID, &s.PriorReviewID,
		&s.ResultVersion, &s.PriorResultVersion, &s.HeadRevision, &s.PriorHeadRevision,
		&s.State, &s.FingerprintVersion, &causeKeysJSON, &s.CauseSummary,
		&matchedFindingsJSON, &verifiedControlsJSON, &contextJSON, &gatingCount, &findingsTruncInt, &s.NextStep,
		&s.BlockEventID, &s.CreatedAt, &s.ClearedAt, &s.ClearedBy, &s.ClearStrategy, &s.ClearReason,
	)
	if err != nil {
		return domain.CardReviewRepeatStop{}, 0, false, err
	}
	if err := json.Unmarshal([]byte(causeKeysJSON), &s.CauseKeys); err != nil {
		return domain.CardReviewRepeatStop{}, 0, false, err
	}
	if s.CauseKeys == nil {
		s.CauseKeys = []string{}
	}
	if err := json.Unmarshal([]byte(matchedFindingsJSON), &s.MatchedFindings); err != nil {
		return domain.CardReviewRepeatStop{}, 0, false, err
	}
	if s.MatchedFindings == nil {
		s.MatchedFindings = []domain.CardReviewRepeatFindingMatch{}
	}
	if err := json.Unmarshal([]byte(verifiedControlsJSON), &s.VerifiedControls); err != nil {
		return domain.CardReviewRepeatStop{}, 0, false, err
	}
	if s.VerifiedControls == nil {
		s.VerifiedControls = []domain.ReviewContractCheckFact{}
	}
	if strings.TrimSpace(contextJSON) != "" && strings.TrimSpace(contextJSON) != "{}" {
		var payload repeatStopContextPayload
		if err := json.Unmarshal([]byte(contextJSON), &payload); err != nil {
			return domain.CardReviewRepeatStop{}, 0, false, err
		}
		s.ProofBasis = payload.ProofBasis
		s.Criterion = payload.Criterion
		s.Mechanism = payload.Mechanism
		s.Effect = payload.Effect
		s.ControlCase = payload.ControlCase
		s.Counterexample = payload.Counterexample
		s.WhatChanged = payload.WhatChanged
		s.RemainingRoundsAtStop = payload.RemainingRoundsAtStop
		s.EffectiveMaxRoundsAtStop = payload.EffectiveMaxRoundsAtStop
		s.BudgetRemainingAtStop = payload.BudgetRemainingAtStop
		s.StrategyOptions = payload.StrategyOptions
	}
	return s, gatingCount, findingsTruncInt != 0, nil
}

func scanCardReviewRepeatStopRow(scan func(...any) error) (domain.CardReviewRepeatStop, error) {
	s, _, _, err := scanCardReviewRepeatStopFullRow(scan)
	return s, err
}

const selectCardReviewRepeatStopCols = `SELECT stop_id,request_id,card_id,review_id,prior_review_id,
 result_version,prior_result_version,head_revision,prior_head_revision,
 state,fingerprint_version,cause_keys_json,cause_summary,matched_findings_json,
 verified_controls_json,context_json,gating_count,findings_truncated,
 next_step,block_event_id,created_at,cleared_at,cleared_by,clear_strategy,clear_reason
 FROM card_review_repeat_stops`

type activeRepeatStopReviewRef struct {
	cardID   string
	reviewID string
}

func loadActiveRepeatStopReviewRefsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]activeRepeatStopReviewRef, error) {
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasStops {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT card_id, review_id FROM card_review_repeat_stops WHERE request_id=? AND state='active' ORDER BY card_id ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []activeRepeatStopReviewRef
	for rows.Next() {
		var ref activeRepeatStopReviewRef
		if err := rows.Scan(&ref.cardID, &ref.reviewID); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func loadActiveCardReviewRepeatStopTx(ctx context.Context, tx *sql.Tx, cardID string) (*domain.CardReviewRepeatStop, error) {
	if cardID == "" {
		return nil, nil
	}
	hasTbl, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasTbl {
		return nil, err
	}
	row := tx.QueryRowContext(ctx, selectCardReviewRepeatStopCols+` WHERE card_id=? AND state='active' LIMIT 1`, cardID)
	stop, err := scanCardReviewRepeatStopRow(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &stop, nil
}

func loadCardReviewRepeatStopByReviewIDTx(ctx context.Context, tx *sql.Tx, requestID, reviewID string) (*domain.CardReviewRepeatStop, error) {
	if reviewID == "" {
		return nil, nil
	}
	hasTbl, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasTbl {
		return nil, err
	}
	row := tx.QueryRowContext(ctx, selectCardReviewRepeatStopCols+` WHERE request_id=? AND review_id=? LIMIT 1`, requestID, reviewID)
	stop, err := scanCardReviewRepeatStopRow(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &stop, nil
}

func insertCardReviewRepeatStopTx(ctx context.Context, tx *sql.Tx, stop domain.CardReviewRepeatStop, gatingCount int, findingsTruncated bool) error {
	causeKeysJSON, err := json.Marshal(stop.CauseKeys)
	if err != nil {
		return err
	}
	matchedJSON, err := json.Marshal(stop.MatchedFindings)
	if err != nil {
		return err
	}
	controls := stop.VerifiedControls
	if controls == nil {
		controls = []domain.ReviewContractCheckFact{}
	}
	controlsJSON, err := json.Marshal(controls)
	if err != nil {
		return err
	}
	ctxPayload := repeatStopContextPayload{
		ProofBasis:               stop.ProofBasis,
		Criterion:                stop.Criterion,
		Mechanism:                stop.Mechanism,
		Effect:                   stop.Effect,
		ControlCase:              stop.ControlCase,
		Counterexample:           stop.Counterexample,
		WhatChanged:              stop.WhatChanged,
		RemainingRoundsAtStop:    stop.RemainingRoundsAtStop,
		EffectiveMaxRoundsAtStop: stop.EffectiveMaxRoundsAtStop,
		BudgetRemainingAtStop:    stop.BudgetRemainingAtStop,
		StrategyOptions:          stop.StrategyOptions,
	}
	contextJSON, err := json.Marshal(ctxPayload)
	if err != nil {
		return err
	}
	truncInt := 0
	if findingsTruncated {
		truncInt = 1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO card_review_repeat_stops(
 stop_id,request_id,card_id,review_id,prior_review_id,
 result_version,prior_result_version,head_revision,prior_head_revision,
 state,fingerprint_version,cause_keys_json,cause_summary,matched_findings_json,
 verified_controls_json,context_json,gating_count,findings_truncated,
 next_step,block_event_id,created_at,cleared_at,cleared_by,clear_strategy,clear_reason
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'','','','')`,
		stop.StopID, stop.RequestID, stop.CardID, stop.ReviewID, stop.PriorReviewID,
		stop.ResultVersion, stop.PriorResultVersion, stop.HeadRevision, stop.PriorHeadRevision,
		domain.CardReviewRepeatStopActive, stop.FingerprintVersion, string(causeKeysJSON), stop.CauseSummary,
		string(matchedJSON), string(controlsJSON), string(contextJSON), max(gatingCount, 0), truncInt,
		stop.NextStep, stop.BlockEventID, stop.CreatedAt,
	)
	return err
}

func clearCardReviewRepeatStopsForRequestTx(ctx context.Context, tx *sql.Tx, requestID, clearedBy, reason string) error {
	hasTbl, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasTbl {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `UPDATE card_review_repeat_stops
 SET state='cleared', cleared_at=?, cleared_by=?, clear_reason=?
 WHERE request_id=? AND state='active'`, now, clearedBy, reason, requestID)
	return err
}

func hasRepeatStopForCardHeadTx(ctx context.Context, tx *sql.Tx, cardID, headRevision string) (bool, error) {
	if cardID == "" || headRevision == "" {
		return false, nil
	}
	hasTbl, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasTbl {
		return false, err
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_review_repeat_stops WHERE card_id=? AND head_revision=?
)`, cardID, headRevision).Scan(&exists)
	return exists, err
}

func techOpFindingsToReviewFindings(opID string, in []domain.TechOpFinding) []domain.RequestReviewFinding {
	if len(in) == 0 {
		return []domain.RequestReviewFinding{}
	}
	out := make([]domain.RequestReviewFinding, 0, len(in))
	for i, f := range in {
		id := strings.TrimSpace(f.FindingID)
		if id == "" {
			id = fmt.Sprintf("%s:f%d", opID, i+1)
		}
		body := f.Body
		if body == "" {
			body = f.Message
		}
		sources := slices.Clone(f.Sources)
		if sources == nil {
			sources = []string{}
		}
		lenses := slices.Clone(f.Lenses)
		if lenses == nil {
			lenses = []string{}
		}
		out = append(out, domain.RequestReviewFinding{
			ID:       id,
			File:     f.File,
			Line:     f.Line,
			Severity: f.Severity,
			Title:    strings.TrimSpace(f.Title),
			Body:     body,
			Reason:   f.Reason,
			Sources:  sources,
			Lenses:   lenses,
		})
	}
	return out
}

func isVerifiedFailedCandidateReviewOp(op domain.RequestTechOp) bool {
	if op.Kind != domain.TechOpKindCandidateReview || op.Status != domain.TechOpStatusFailed {
		return false
	}
	switch op.ErrorCode {
	case "review_degraded", "review_error", "review_synthesis_failed":
		return false
	default:
		return len(op.Findings) > 0
	}
}

func resolveCardResultVersionForTechOpTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, cardVersion int64, revision string) (int64, error) {
	hasTbl, err := hasTable(ctx, tx, "card_results")
	if err != nil || !hasTbl {
		return max(cardVersion, int64(1)), err
	}
	var rv int64
	err = tx.QueryRowContext(ctx, `SELECT result_version FROM card_results
 WHERE request_id=? AND card_id=? AND card_version=? AND head_revision=?
 ORDER BY result_version DESC LIMIT 1`, requestID, cardID, cardVersion, revision).Scan(&rv)
	if err == nil && rv > 0 {
		return rv, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	err = tx.QueryRowContext(ctx, `SELECT result_version FROM card_results
 WHERE request_id=? AND card_id=? AND head_revision=? AND card_version<=?
 ORDER BY card_version DESC, result_version DESC LIMIT 1`, requestID, cardID, revision, cardVersion).Scan(&rv)
	if err == nil && rv > 0 {
		return rv, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	return max(cardVersion, int64(1)), nil
}

func reviewTimelineTimestamp(rv domain.CardReview) string {
	if rv.FinishedAt != "" {
		return rv.FinishedAt
	}
	return rv.CreatedAt
}

// loadCardVerifiedReviewTimelineTx builds the chronologically ordered sequence
// of prior card_reviews and verified candidate_review tech-ops for one card so
// repeat-cause detection and lineage work uniformly across both revmux paths.
func loadCardVerifiedReviewTimelineTx(ctx context.Context, tx *sql.Tx, requestID, cardID, excludeID string) ([]domain.CardReview, error) {
	reviews, err := loadCardReviewsTx(ctx, tx, requestID, cardID)
	if err != nil {
		return nil, err
	}
	timeline := make([]domain.CardReview, 0, len(reviews))
	for _, rv := range reviews {
		if rv.ID != excludeID {
			timeline = append(timeline, rv)
		}
	}
	ops, err := loadFinishedCandidateReviewOpsTx(ctx, tx, requestID, cardID, excludeID)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		syn, ok, err := candidateReviewOpToCardReviewTx(ctx, tx, op)
		if err != nil {
			return nil, err
		}
		if ok {
			timeline = append(timeline, syn)
		}
	}
	slices.SortFunc(timeline, func(a, b domain.CardReview) int {
		if c := cmp.Compare(a.ResultVersion, b.ResultVersion); c != 0 {
			return c
		}
		if c := cmp.Compare(reviewTimelineTimestamp(a), reviewTimelineTimestamp(b)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Round, b.Round); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return timeline, nil
}

func loadFinishedCandidateReviewOpsTx(ctx context.Context, tx *sql.Tx, requestID, cardID, excludeID string) ([]domain.RequestTechOp, error) {
	hasTbl, err := hasTable(ctx, tx, "request_tech_ops")
	if err != nil || !hasTbl {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, selectTechOpColumns+` WHERE request_id=? AND card_id=? AND kind='candidate_review' AND status IN ('passed','failed') ORDER BY rowid ASC`, requestID, cardID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []domain.RequestTechOp
	for rows.Next() {
		op, err := scanRequestTechOp(rows.Scan)
		if err != nil {
			return nil, err
		}
		if op.ID != excludeID {
			out = append(out, op)
		}
	}
	return out, rows.Err()
}

func candidateReviewOpToCardReviewTx(ctx context.Context, tx *sql.Tx, op domain.RequestTechOp) (domain.CardReview, bool, error) {
	var state domain.RequestReviewState
	switch {
	case op.Status == domain.TechOpStatusPassed:
		state = domain.RequestReviewPassed
	case isVerifiedFailedCandidateReviewOp(op):
		state = domain.RequestReviewFailed
	default:
		return domain.CardReview{}, false, nil
	}
	resVer, err := resolveCardResultVersionForTechOpTx(ctx, tx, op.RequestID, op.CardID, op.CardVersion, op.Revision)
	if err != nil {
		return domain.CardReview{}, false, err
	}
	findings := techOpFindingsToReviewFindings(op.ID, op.Findings)
	gating := 0
	for i := range findings {
		if findings[i].Severity == "critical" || findings[i].Severity == "major" {
			gating++
		}
		ev := domain.ExtractFindingCauseEvidence(findings[i])
		if v2Key, v2Ver := domain.ComputeFindingCauseKeyV2(ev.Criterion, ev.Mechanism, ev.Effect); v2Key != "" {
			findings[i].CauseKey = v2Key
			findings[i].FingerprintVersion = v2Ver
			findings[i].Criterion = ev.Criterion
			findings[i].Mechanism = ev.Mechanism
			findings[i].Effect = ev.Effect
		} else if ev.Criterion == "" && ev.Mechanism == "" && ev.Effect == "" {
			findings[i].CauseKey, findings[i].FingerprintVersion = domain.ComputeFindingCauseKeyV1(findings[i].File, findings[i].Title)
		}
	}
	round := max(op.AttemptNo, 1)
	return domain.CardReview{
		ID:            op.ID,
		RequestID:     op.RequestID,
		CardID:        op.CardID,
		ResultVersion: resVer,
		CardVersion:   op.CardVersion,
		Round:         round,
		Cycle:         round,
		State:         state,
		HeadRevision:  op.Revision,
		GatePassed:    state == domain.RequestReviewPassed,
		GatingCount:   gating,
		Findings:      findings,
		CreatedAt:     op.CreatedAt,
		StartedAt:     op.StartedAt,
		FinishedAt:    op.FinishedAt,
	}, true, nil
}

// loadCandidateRepeatStopAsCardReviewTx projects a candidate_review tech-op
// that triggered a card_review_repeat_stops record into an OpenAPI-valid
// CardReview so single-review reads, notification details, and block reaction
// context work uniformly across card_reviews and candidate_review stops.
func loadCandidateRepeatStopAsCardReviewTx(ctx context.Context, tx *sql.Tx, requestID, cardID, reviewID string) (domain.CardReview, bool, error) {
	hasStops, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasStops {
		return domain.CardReview{}, false, err
	}
	var row *sql.Row
	if cardID != "" {
		row = tx.QueryRowContext(ctx, selectCardReviewRepeatStopCols+` WHERE request_id=? AND card_id=? AND review_id=? LIMIT 1`, requestID, cardID, reviewID)
	} else {
		row = tx.QueryRowContext(ctx, selectCardReviewRepeatStopCols+` WHERE request_id=? AND review_id=? LIMIT 1`, requestID, reviewID)
	}
	stop, gatingCount, findingsTruncated, err := scanCardReviewRepeatStopFullRow(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardReview{}, false, nil
	}
	if err != nil {
		return domain.CardReview{}, false, err
	}
	opRow := tx.QueryRowContext(ctx, selectTechOpColumns+` WHERE id=? AND request_id=? AND card_id=? AND kind='candidate_review' LIMIT 1`, reviewID, requestID, stop.CardID)
	op, err := scanRequestTechOp(opRow.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardReview{}, false, nil
	}
	if err != nil {
		return domain.CardReview{}, false, err
	}
	rv, ok, err := candidateReviewOpToCardReviewTx(ctx, tx, op)
	if err != nil || !ok {
		return domain.CardReview{}, false, err
	}
	baseRev, err := loadCardResultBaseRevisionForRepeatStopTx(ctx, tx, requestID, stop.CardID, stop.ResultVersion)
	if err != nil {
		return domain.CardReview{}, false, err
	}
	allTimeline, err := loadCardVerifiedReviewTimelineTx(ctx, tx, requestID, stop.CardID, op.ID)
	if err != nil {
		return domain.CardReview{}, false, err
	}
	// Restrict prior timeline strictly to rounds before this historical stop so
	// subsequent passes/reworks (e.g. v3 PASS) never rewrite v2 FAIL lineage.
	priorTimeline := make([]domain.CardReview, 0, len(allTimeline))
	for _, prev := range allTimeline {
		if prev.ResultVersion < stop.ResultVersion ||
			(prev.ResultVersion == stop.ResultVersion && reviewTimelineTimestamp(prev) <= reviewTimelineTimestamp(rv)) {
			priorTimeline = append(priorTimeline, prev)
		}
	}
	coordLinks, err := loadCardReworkCauseLinksTx(ctx, tx, requestID, stop.CardID, op.CardVersion)
	if err != nil {
		return domain.CardReview{}, false, err
	}
	rv.ResultVersion = stop.ResultVersion
	rv.Scope = domain.CardReviewScopeTask
	rv.Profile = op.ProfileName
	rv.Verification = "candidate_review tech op"
	rv.RequestedBy = domain.Coordinator
	rv.RevmuxTask = "artel-techop-" + op.ID
	if len(op.ID) >= 8 {
		rv.RevmuxTask = "artel-techop-" + op.ID[:8]
	}
	rv.RevmuxRun = fmt.Sprintf("a%02d", max(op.AttemptNo, 1))
	rv.BaseRevision = baseRev
	rv.Findings = normalizeReviewFindings(rv.Findings)
	if gatingCount > rv.GatingCount {
		rv.GatingCount = gatingCount
	}
	rv.FindingsTruncated = findingsTruncated
	domain.AnnotateCardReviewWithLinks(&rv, priorTimeline, coordLinks)
	restoreLegacyV51CandidateStopLineage(&rv, stop)
	rv.StopReason = fmt.Sprintf("stopped after 2 consecutive failed reviews for repeated cause (%s); explicit owner repeat-stop clear required", stop.CauseSummary)
	rv.Diagnostic = &domain.RequestReviewDiagnostic{
		Category:   domain.RequestReviewDiagnosticCodeFindings,
		Stage:      "gate",
		ReasonCode: "repeat_cause_stopped",
		NextStep:   stop.NextStep,
	}
	return rv, true, nil
}

func syncLegacyV51CauseGroups(rv *domain.CardReview, stop domain.CardReviewRepeatStop, restoredPriorByID map[string]string, causeKeySet map[string]bool) {
	for i := range rv.CauseGroups {
		g := &rv.CauseGroups[i]
		matched := g.CauseKey != "" && causeKeySet[g.CauseKey]
		for _, fid := range g.FindingIDs {
			if priorID, ok := restoredPriorByID[fid]; ok {
				matched = true
				if priorID != "" && !slices.Contains(g.PriorFindingIDs, priorID) {
					g.PriorFindingIDs = append(g.PriorFindingIDs, priorID)
				}
			}
		}
		if matched {
			g.Lineage = domain.FindingLineageRepeated
			if g.FingerprintVersion == "" {
				g.FingerprintVersion = stop.FingerprintVersion
			}
		}
	}
}

func restoreLegacyV51CandidateStopLineage(rv *domain.CardReview, stop domain.CardReviewRepeatStop) {
	if rv == nil || stop.FingerprintVersion != domain.FindingFingerprintVersionV1 {
		return
	}
	matchByFindingID := make(map[string]domain.CardReviewRepeatFindingMatch, len(stop.MatchedFindings))
	matchByCauseKey := make(map[string]domain.CardReviewRepeatFindingMatch, len(stop.MatchedFindings))
	for _, m := range stop.MatchedFindings {
		if m.FindingID != "" {
			matchByFindingID[m.FindingID] = m
		}
		if m.CauseKey != "" {
			matchByCauseKey[m.CauseKey] = m
		}
	}
	causeKeySet := make(map[string]bool, len(stop.CauseKeys))
	for _, k := range stop.CauseKeys {
		causeKeySet[k] = true
	}
	restoredPriorByID := make(map[string]string, len(rv.Findings))
	for i := range rv.Findings {
		f := &rv.Findings[i]
		if f.Lineage == domain.FindingLineageRepeated {
			restoredPriorByID[f.ID] = f.PriorFindingID
			continue
		}
		if m, ok := matchByFindingID[f.ID]; ok {
			f.Lineage = domain.FindingLineageRepeated
			f.PriorReviewID = stop.PriorReviewID
			f.PriorFindingID = m.PriorFindingID
			restoredPriorByID[f.ID] = m.PriorFindingID
			continue
		}
		if m, ok := matchByCauseKey[f.CauseKey]; ok {
			f.Lineage = domain.FindingLineageRepeated
			f.PriorReviewID = stop.PriorReviewID
			f.PriorFindingID = m.PriorFindingID
			restoredPriorByID[f.ID] = m.PriorFindingID
			continue
		}
		if f.CauseKey != "" && causeKeySet[f.CauseKey] {
			f.Lineage = domain.FindingLineageRepeated
			f.PriorReviewID = stop.PriorReviewID
			restoredPriorByID[f.ID] = ""
		}
	}
	syncLegacyV51CauseGroups(rv, stop, restoredPriorByID, causeKeySet)
}

func loadCardResultBaseRevisionForRepeatStopTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, resultVersion int64) (string, error) {
	var baseRev string
	err := tx.QueryRowContext(ctx, `SELECT base_revision FROM card_results WHERE request_id=? AND card_id=? AND result_version=? LIMIT 1`, requestID, cardID, resultVersion).Scan(&baseRev)
	if err == nil && baseRev != "" {
		return baseRev, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	ws, ok, wsErr := loadCardWorkspace(ctx, tx, cardID)
	if wsErr != nil {
		return "", wsErr
	}
	if ok {
		return ws.BaseRevision, nil
	}
	return "", nil
}

func buildRepeatStopWhatChangedTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID string,
	priorResultVer, curResultVer int64,
) ([]domain.CardReviewVersionChange, error) {
	var changes []domain.CardReviewVersionChange
	if priorRes, ok, err := loadCardResultByVersionTx(ctx, tx, requestID, cardID, priorResultVer); err != nil {
		return nil, err
	} else if ok {
		changes = append(changes, domain.CardReviewVersionChange{
			Source:   "card_result_prior",
			Version:  priorRes.ResultVersion,
			Revision: priorRes.HeadRevision,
			Summary:  priorRes.Summary,
			Evidence: priorRes.Evidence,
		})
	}
	// Load the latest rework transition reason between versions from request_transitions.
	var reworkRaw []byte
	err := tx.QueryRowContext(ctx, `SELECT record FROM request_transitions
 WHERE request_id=? AND card_id=? AND json_extract(record,'$.action')='rework'
 ORDER BY rowid DESC LIMIT 1`, requestID, cardID).Scan(&reworkRaw)
	if err == nil {
		var tr domain.CardTransition
		if uErr := json.Unmarshal(reworkRaw, &tr); uErr == nil && strings.TrimSpace(tr.Reason) != "" {
			changes = append(changes, domain.CardReviewVersionChange{
				Source:  "rework_transition",
				Version: tr.Version,
				Summary: strings.TrimSpace(tr.Reason),
			})
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if curRes, ok, err := loadCardResultByVersionTx(ctx, tx, requestID, cardID, curResultVer); err != nil {
		return nil, err
	} else if ok {
		changes = append(changes, domain.CardReviewVersionChange{
			Source:   "card_result_current",
			Version:  curRes.ResultVersion,
			Revision: curRes.HeadRevision,
			Summary:  curRes.Summary,
			Evidence: curRes.Evidence,
		})
	}
	return changes, nil
}

func buildRepeatStopStrategyOptions(card domain.RequestCard) []domain.CardReviewRepeatStrategyOption {
	hasManualFallback := card.Spec != nil && strings.TrimSpace(card.Spec.ManualFallback) != ""
	narrowOpt := domain.CardReviewRepeatStrategyOption{
		Strategy:  domain.RepeatClearStrategyNarrowToManualFallback,
		Available: hasManualFallback,
		Summary:   "Narrow automation strictly to the already-declared TaskSpec.manual_fallback scenario (preserves checks, manual-path usability requirements, and revmux gate).",
	}
	if !hasManualFallback {
		narrowOpt.UnavailableReason = "TaskSpec.manual_fallback is not declared on this card; cannot narrow without an agreed manual fallback contract"
	}
	return []domain.CardReviewRepeatStrategyOption{
		{
			Strategy:  domain.RepeatClearStrategyReworkNewApproach,
			Available: true,
			Summary:   "Continue with a different technical approach fixing the violated invariant within the existing TaskSpec (no scope or budget change).",
		},
		narrowOpt,
	}
}

func buildCardReviewRepeatStopRecordTx(
	ctx context.Context,
	tx *sql.Tx,
	requestID, cardID, reviewID string,
	resultVersion int64,
	headRevision string,
	match *domain.CardReviewRepeatMatch,
	controls []domain.ReviewContractCheckFact,
	consumedRounds, effectiveMax int,
	blockEventID, now string,
) (domain.CardReviewRepeatStop, error) {
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx,
		`SELECT record FROM request_cards WHERE request_id=? AND id=?`, requestID, cardID))
	if err != nil {
		return domain.CardReviewRepeatStop{}, err
	}
	whatChanged, err := buildRepeatStopWhatChangedTx(ctx, tx, requestID, cardID, match.PriorResultVersion, resultVersion)
	if err != nil {
		return domain.CardReviewRepeatStop{}, err
	}
	remaining := max(0, effectiveMax-consumedRounds)
	return domain.CardReviewRepeatStop{
		StopID:                   uuid.NewV4().String(),
		RequestID:                requestID,
		CardID:                   cardID,
		ReviewID:                 reviewID,
		PriorReviewID:            match.PriorReviewID,
		ResultVersion:            resultVersion,
		PriorResultVersion:       match.PriorResultVersion,
		HeadRevision:             headRevision,
		PriorHeadRevision:        match.PriorHeadRevision,
		State:                    domain.CardReviewRepeatStopActive,
		FingerprintVersion:       match.FingerprintVersion,
		ProofBasis:               match.ProofBasis,
		CauseKeys:                match.CauseKeys,
		CauseSummary:             match.CauseSummary,
		Criterion:                match.Criterion,
		Mechanism:                match.Mechanism,
		Effect:                   match.Effect,
		ControlCase:              match.ControlCase,
		Counterexample:           match.Counterexample,
		WhatChanged:              whatChanged,
		RemainingRoundsAtStop:    remaining,
		EffectiveMaxRoundsAtStop: effectiveMax,
		BudgetRemainingAtStop:    remaining > 0,
		StrategyOptions:          buildRepeatStopStrategyOptions(card),
		MatchedFindings:          match.MatchedFindings,
		VerifiedControls:         controls,
		NextStep:                 "owner_review_repeat_stop",
		BlockEventID:             blockEventID,
		CreatedAt:                now,
	}, nil
}

func canTriggerCandidateRepeatStopTx(ctx context.Context, tx *sql.Tx, req domain.Request, cardID string, op domain.RequestTechOp) (bool, error) {
	if !req.UsesTaskResult() || !req.UsesMVPReviewPolicy() || !isVerifiedFailedCandidateReviewOp(op) {
		return false, nil
	}
	if pause, err := loadActiveCardReviewPauseTx(ctx, tx, cardID); err != nil {
		return false, err
	} else if pause != nil && pause.Mode == domain.ReviewPauseModePaused {
		return false, nil
	}
	if activeStop, err := loadActiveCardReviewRepeatStopTx(ctx, tx, cardID); err != nil {
		return false, err
	} else if activeStop != nil {
		return false, nil
	}
	return true, nil
}

func maybeStopCandidateReviewForRepeatCauseTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	req domain.Request,
	card domain.RequestCard,
	op domain.RequestTechOp,
	nativeGatingCount int,
	findingsTruncated bool,
	baseMaxRounds int,
	now string,
) (bool, error) {
	eligible, err := canTriggerCandidateRepeatStopTx(ctx, tx, req, card.ID, op)
	if err != nil || !eligible {
		return false, err
	}
	cur, ok, err := candidateReviewOpToCardReviewTx(ctx, tx, op)
	if err != nil || !ok {
		return false, err
	}
	priorTimeline, err := loadCardVerifiedReviewTimelineTx(ctx, tx, req.ID, card.ID, op.ID)
	if err != nil {
		return false, err
	}
	coordLinks, err := loadCardReworkCauseLinksTx(ctx, tx, req.ID, card.ID, op.CardVersion)
	if err != nil {
		return false, err
	}
	match := domain.AnnotateCardReviewWithLinks(&cur, priorTimeline, coordLinks)
	if match == nil {
		return false, nil
	}
	controls, err := loadReviewContractChecksTx(ctx, tx, req.ID, card.ID, cur.ResultVersion, op.Revision)
	if err != nil {
		return false, err
	}
	if controls == nil {
		controls = []domain.ReviewContractCheckFact{}
	}
	consumed, err := countCardUsedReviewRoundsTx(ctx, tx, req.ID, card.ID)
	if err != nil {
		return false, err
	}
	effectiveMax, err := effectiveCardReviewMaxRoundsTx(ctx, tx, card.ID, normalizeReviewMaxRounds(baseMaxRounds))
	if err != nil {
		return false, err
	}
	if err := blockCardReviewAssignmentTx(ctx, tx, req.ID, card.ID); err != nil {
		return false, err
	}
	eventID, err := insertCardReviewBlockedEventTx(ctx, tx, clients, req.ID, req.ProjectID, card.ID, cur.ResultVersion, now, op.ID, domain.RequestReviewFailed, card.ID)
	if err != nil {
		return false, err
	}
	stopRec, err := buildCardReviewRepeatStopRecordTx(ctx, tx, req.ID, card.ID, op.ID, cur.ResultVersion, op.Revision, match, controls, consumed, effectiveMax, eventID, now)
	if err != nil {
		return false, err
	}
	notice := fmt.Sprintf("Card %s candidate_review (%s, result v%d, rev %s) stopped after 2 consecutive failed returns for repeated cause: %s (stop_id=%s, rounds=%d/%d, remaining=%d). Verified controls: %d. Next step: owner inspect review-budget --card %s and run review-repeat-clear --strategy <rework_new_approach|narrow_to_manual_fallback> after deciding direction.",
		card.ID, op.ID, cur.ResultVersion, shortRev(op.Revision), match.CauseSummary, stopRec.StopID, consumed, effectiveMax, stopRec.RemainingRoundsAtStop, len(controls), card.ID)
	if err := postReviewOwnerNotice(ctx, tx, req.ID, now, notice); err != nil {
		return false, err
	}
	gatingCount := max(nativeGatingCount, cur.GatingCount)
	if err := insertCardReviewRepeatStopTx(ctx, tx, stopRec, gatingCount, findingsTruncated); err != nil {
		return false, err
	}
	return true, nil
}

func stopCardReviewForRepeatCauseTx(
	ctx context.Context,
	tx *sql.Tx,
	clients *domain.CallbackClientRegistry,
	rv *domain.CardReview,
	match *domain.CardReviewRepeatMatch,
	consumedRounds, effectiveMax int,
	now string,
) error {
	controls, err := loadReviewContractChecksTx(ctx, tx, rv.RequestID, rv.CardID, rv.ResultVersion, rv.HeadRevision)
	if err != nil {
		return err
	}
	if controls == nil {
		controls = []domain.ReviewContractCheckFact{}
	}
	const nextStep = "owner_review_repeat_stop"
	if consumedRounds >= effectiveMax {
		rv.StopReason = fmt.Sprintf("review round limit (%d) reached and stopped after 2 consecutive failed reviews for repeated cause (%s); explicit owner repeat-stop clear required", effectiveMax, match.CauseSummary)
	} else {
		rv.StopReason = fmt.Sprintf("stopped after 2 consecutive failed reviews for repeated cause (%s); explicit owner repeat-stop clear required", match.CauseSummary)
	}
	if rv.Diagnostic != nil {
		rv.Diagnostic.ReasonCode = "repeat_cause_stopped"
		rv.Diagnostic.NextStep = nextStep
	}
	remaining := max(0, effectiveMax-consumedRounds)
	stopRec, err := buildCardReviewRepeatStopRecordTx(ctx, tx, rv.RequestID, rv.CardID, rv.ID, rv.ResultVersion, rv.HeadRevision, match, controls, consumedRounds, effectiveMax, "", now)
	if err != nil {
		return err
	}
	notice := fmt.Sprintf("Card %s review round %d (%s, result v%d, rev %s) stopped after 2 consecutive failed returns for repeated cause: %s (stop_id=%s, rounds=%d/%d, remaining=%d). Verified controls: %d. Next step: owner inspect review-budget --card %s and run review-repeat-clear --strategy <rework_new_approach|narrow_to_manual_fallback> after deciding direction.",
		rv.CardID, rv.Round, rv.ID, rv.ResultVersion, shortRev(rv.HeadRevision), match.CauseSummary, stopRec.StopID, consumedRounds, effectiveMax, remaining, len(controls), rv.CardID)
	eventID, err := stopCardReviewRoundTx(ctx, tx, clients, rv, now, notice, domain.RequestReviewFailed)
	if err != nil {
		return err
	}
	stopRec.BlockEventID = eventID
	return insertCardReviewRepeatStopTx(ctx, tx, stopRec, rv.GatingCount, rv.FindingsTruncated)
}

func (t *requestTx) validateCardReviewRepeatClearBasicArgs(in RequestInput) error {
	if t.Actor != domain.RequestOwner {
		return requestDenied()
	}
	if !t.request.UsesTaskResult() {
		return domain.Conflict("per-card review repeat-stop clear requires task_result_v1 protocol")
	}
	if t.request.State != "in_progress" {
		return domain.Conflict("request must be in progress")
	}
	if !observerUUID(in.ExpectedStopID) || !observerUUID(in.ExpectedReviewID) || !observerUUID(in.ExpectedBlockEventID) || in.ExpectedResultVersion < 1 || !validResultText(in.Reason, 4096, true) {
		return domain.Invalid("canonical expected_stop_id, expected_review_id, expected_block_event_id, positive expected_result_version, and reason required")
	}
	if !domain.ValidRepeatClearStrategy(in.Strategy) {
		return domain.Invalid("explicit strategy required (rework_new_approach or narrow_to_manual_fallback)")
	}
	return t.checkCardActiveWorkflowFencesTx(t.CardID)
}

func (t *requestTx) validateCardReviewRepeatClearBlockCAS(stop *domain.CardReviewRepeatStop, expectedBlockEventID string) (string, error) {
	activeBlockID, _, hasNonReviewBlock, err := lookupActiveCardReviewBlockTx(t.ctx, t.tx, t.RequestID, t.CardID)
	if err != nil {
		return "", err
	}
	if hasNonReviewBlock {
		return "", domain.Conflict("card is blocked for a non-review reason")
	}
	expectedBlock := activeBlockID
	if expectedBlock == "" {
		expectedBlock = stop.BlockEventID
	}
	if expectedBlock != "" {
		if expectedBlockEventID == "" {
			return "", domain.Conflict("expected_block_event_id is required while card review block is active")
		}
		if expectedBlockEventID != expectedBlock {
			return "", domain.Conflict("expected_block_event_id does not match current card review block")
		}
	} else if expectedBlockEventID != "" {
		return "", domain.Conflict("no active card review block exists for expected_block_event_id")
	}
	return activeBlockID, nil
}

func (t *requestTx) validateCardReviewRepeatClearInputs(in RequestInput) (*domain.CardReviewRepeatStop, string, error) {
	if err := t.validateCardReviewRepeatClearBasicArgs(in); err != nil {
		return nil, "", err
	}
	if in.Strategy == domain.RepeatClearStrategyNarrowToManualFallback {
		card, err := t.card(t.CardID)
		if err != nil {
			return nil, "", err
		}
		if card.Spec == nil || strings.TrimSpace(card.Spec.ManualFallback) == "" {
			return nil, "", domain.Conflict("narrow_to_manual_fallback requires an explicitly declared TaskSpec.manual_fallback on this card")
		}
	}
	stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, t.CardID)
	if err != nil {
		return nil, "", err
	}
	if stop == nil {
		return nil, "", domain.Conflict("no active card review repeat stop exists")
	}
	if stop.StopID != in.ExpectedStopID {
		return nil, "", domain.Conflict("expected_stop_id does not match current card review repeat stop")
	}
	if stop.ReviewID != in.ExpectedReviewID {
		return nil, "", domain.Conflict("expected_review_id does not match current card review repeat stop")
	}
	if stop.ResultVersion != in.ExpectedResultVersion {
		return nil, "", domain.Conflict("expected_result_version does not match current card review repeat stop")
	}
	activeBlockID, err := t.validateCardReviewRepeatClearBlockCAS(stop, in.ExpectedBlockEventID)
	if err != nil {
		return nil, "", err
	}
	return stop, activeBlockID, nil
}

// clearCardReviewRepeatStop explicitly clears an active repeat-cause stop on a
// task_result_v1 card (CAS on stop_id, review_id, result_version, block_event_id,
// explicit strategy, and reason) without spending a +1 review grant, without
// launching a review, and without accepting the card.
func (t *requestTx) clearCardReviewRepeatStop(in RequestInput, guard *RequestCommitGuard) (domain.CardReviewRepeatClearResult, error) {
	stop, activeBlockID, err := t.validateCardReviewRepeatClearInputs(in)
	if err != nil {
		return domain.CardReviewRepeatClearResult{}, err
	}
	reason := strings.TrimSpace(in.Reason)
	strategy := in.Strategy
	res, err := t.tx.ExecContext(t.ctx, `UPDATE card_review_repeat_stops
 SET state='cleared', cleared_at=?, cleared_by='owner', clear_strategy=?, clear_reason=?
 WHERE stop_id=? AND card_id=? AND state='active'`, t.now, strategy, reason, stop.StopID, t.CardID)
	if err != nil {
		return domain.CardReviewRepeatClearResult{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return domain.CardReviewRepeatClearResult{}, domain.Conflict("card review repeat stop state changed concurrently")
	}
	if activeBlockID != "" {
		if err := t.releaseReviewBlockForContinueTx(t.CardID, activeBlockID); err != nil {
			return domain.CardReviewRepeatClearResult{}, err
		}
		if err := t.supersedeClearedCardReviewSignalsTx(t.CardID); err != nil {
			return domain.CardReviewRepeatClearResult{}, err
		}
	}
	strategyNote := "Proceed with rework using a new technical approach and submit a new revision (no extra grant spent, result not accepted)."
	if strategy == domain.RepeatClearStrategyNarrowToManualFallback {
		strategyNote = "Narrow automation strictly to the agreed TaskSpec.manual_fallback scenario and submit a new verified revision (manual path must remain usable and revmux/acceptance checks still apply; no extra grant spent, result not accepted)."
	}
	notice := fmt.Sprintf("Owner cleared card %s repeat-cause review stop (stop_id=%s, review=%s, result v%d, strategy=%s): %s. %s",
		t.CardID, stop.StopID, stop.ReviewID, stop.ResultVersion, strategy, reason, strategyNote)
	if err := postReviewContinueNotice(t.ctx, t.tx, t.RequestID, t.now, notice, activeBlockID != ""); err != nil {
		return domain.CardReviewRepeatClearResult{}, err
	}
	if err := wakeCoordinatorForCardReviewTx(t.ctx, t.tx, t.RequestID); err != nil {
		return domain.CardReviewRepeatClearResult{}, err
	}
	stop.State = domain.CardReviewRepeatStopCleared
	stop.ClearedAt = t.now
	stop.ClearedBy = domain.RequestOwner
	stop.ClearStrategy = strategy
	stop.ClearReason = reason

	var policy *ReviewPolicy
	if guard != nil {
		policy = guard.ReviewPolicy
	}
	budget, err := t.buildCardReviewBudget(t.CardID, policy)
	if err != nil {
		return domain.CardReviewRepeatClearResult{}, err
	}
	return domain.CardReviewRepeatClearResult{
		Cleared: true,
		Stop:    *stop,
		Budget:  budget,
	}, nil
}
