package store

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/lllypuk/artel/internal/domain"
)

type RequestQuery struct {
	ProjectID, Participant, Revision string
	After                            int64
	Limit                            int
	Version                          int64
	WaiversAfter                     int64
	WaiversLimit                     int
	// Internal Git-verified candidate tip hints and verifier availability policy
	// populated only by app.RequestWorkspaces so close/check readiness matches
	// live Git and run-checks admission.
	ResolvedCandidate  CandidateRevisionHint            `json:"-"`
	ResolvedCandidates map[string]CandidateRevisionHint `json:"-"`
	AcceptancePolicy   *AcceptanceCheckPolicy           `json:"-"`
	ReviewPolicy       *ReviewPolicy                    `json:"-"`
}

// The CLI reads at most 4 MiB per response. Count encoded bytes, including
// JSON escaping, and reserve room for the page envelope and cursor.
const requestResponseBytes = 4 << 20

type RequestPage struct {
	Items     []json.RawMessage `json:"items"`
	NextAfter int64             `json:"next_after"`
}

func (s *Store) ReadRequest(ctx context.Context, target RequestTarget, q RequestQuery) (any, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target}
	if err = t.authorize(); err != nil {
		return nil, err
	}
	switch t.Action {
	case "show":
		return t.readShowRequest(q.ResolvedCandidate, q.AcceptancePolicy, q.ReviewPolicy)
	case "review-budget":
		return t.readRequestReviewBudget(q.ResolvedCandidate, q.ReviewPolicy)
	case "checks":
		return t.loadAcceptanceSnapshot(q)
	case "card":
		return t.readSingleCard(q.ReviewPolicy)
	case "card-results", "card-review-budget", "card-review", "card-checks":
		return t.readTaskResultCardEndpoint(q)
	case "review":
		return t.review(t.ReviewID)
	case "result":
		return t.readRequestResult(q.ResolvedCandidate, q.AcceptancePolicy)
	case "credential":
		if t.request.IsDirectMode() && q.Participant == domain.Coordinator {
			return nil, domain.Conflict("direct-mode requests do not use coordinator credentials")
		}
		return nil, t.participant(q.Participant)
	case "transitions":
		if _, err := t.card(t.CardID); err != nil {
			return nil, err
		}
	}
	return t.page(q)
}

func (t *requestTx) readTaskResultCardEndpoint(q RequestQuery) (any, error) {
	if !t.request.UsesTaskResult() {
		return nil, domain.Conflict("per-card task_result endpoint requires task_result_v1 protocol")
	}
	switch t.Action {
	case "card-results":
		return t.readCardResults(q)
	case "card-review-budget":
		return t.buildCardReviewBudget(t.CardID, q.ReviewPolicy)
	case "card-review":
		return loadCardReviewByIDTx(t.ctx, t.tx, t.RequestID, t.CardID, t.ReviewID)
	case "card-checks":
		return t.readCardAcceptanceSnapshot(q)
	default:
		return nil, domain.Invalid("unknown card read action")
	}
}

func (t *requestTx) readSingleCard(reviewPolicy *ReviewPolicy) (domain.RequestCard, error) {
	c, err := t.card(t.CardID)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.populateSingleCardDependencyReadiness(&c); err != nil {
		return domain.RequestCard{}, err
	}
	if t.request.UsesTaskResult() {
		if cardWS, hasWS, wsErr := loadCardWorkspace(t.ctx, t.tx, c.ID); wsErr != nil {
			return domain.RequestCard{}, wsErr
		} else if hasWS {
			c.Workspace = domainRequestWorkspace(cardWS, true)
		}
		if st, hasSt, stErr := loadCardResultStateTx(t.ctx, t.tx, c.ID); stErr != nil {
			return domain.RequestCard{}, stErr
		} else if hasSt {
			cp := st
			c.ResultState = &cp
		}
		b, bErr := t.buildCardReviewBudget(c.ID, reviewPolicy)
		if bErr != nil {
			return domain.RequestCard{}, bErr
		}
		if b.ReviewRequired || b.ConsumedRounds > 0 || len(b.Grants) > 0 || b.RepeatStop != nil {
			c.ReviewBudget = &b
		}
	}
	return c, nil
}

func (t *requestTx) actorCardDependsOn(targetCardID string) (bool, error) {
	if !observerUUID(t.Actor) || !observerUUID(targetCardID) || !t.request.UsesTaskResult() {
		return false, nil
	}
	actorCard, err := t.card(t.Actor)
	if err != nil {
		if isExpectedStaleConflict(err) {
			return false, nil
		}
		return false, err
	}
	for _, depID := range actorCard.DependsOn {
		if depID == targetCardID {
			return true, nil
		}
	}
	return false, nil
}

func (t *requestTx) readCardResults(q RequestQuery) (any, error) {
	if q.After < 0 || q.Version < 0 {
		return nil, domain.Invalid("invalid request page")
	}
	if _, err := t.card(t.CardID); err != nil {
		return nil, err
	}
	if q.Version > 0 {
		res, found, err := loadCardResultByVersionTx(t.ctx, t.tx, t.RequestID, t.CardID, q.Version)
		if err != nil {
			return nil, err
		}
		items := []domain.CardResult{}
		if found {
			items = append(items, res)
		}
		return struct {
			Items     []domain.CardResult `json:"items"`
			NextAfter int64               `json:"next_after,omitempty"`
		}{Items: items}, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	all, err := loadCardResultsAfterVersionTx(t.ctx, t.tx, t.RequestID, t.CardID, q.After, limit+1)
	if err != nil {
		return nil, err
	}
	const envelopeReserve = 256
	usedBytes := envelopeReserve
	items := []domain.CardResult{}
	var nextAfter int64
	for i, res := range all {
		raw, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		itemBytes := len(raw) + 1
		if len(items) == limit || (len(items) > 0 && usedBytes+itemBytes > requestResponseBytes) {
			nextAfter = items[len(items)-1].ResultVersion
			break
		}
		items = append(items, res)
		usedBytes += itemBytes
		if len(items) == limit && i+1 < len(all) {
			nextAfter = res.ResultVersion
			break
		}
	}
	return struct {
		Items     []domain.CardResult `json:"items"`
		NextAfter int64               `json:"next_after,omitempty"`
	}{Items: items, NextAfter: nextAfter}, nil
}

func (t *requestTx) attachShowOwnerFields() error {
	if t.Actor != domain.RequestOwner {
		t.request.ProfileOverrides = nil
		t.request.ActiveCandidateCommit = nil
		t.request.DeliveryStage = ""
		return nil
	}
	overrides, err := loadRequestProfileOverridesTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	t.request.ProfileOverrides = overrides
	ccSummary, err := loadOwnerCandidateCommitSummaryTx(t.ctx, t.tx, t.RequestID, domain.IsRequestClosed(t.request.State))
	if err != nil {
		return err
	}
	t.request.ActiveCandidateCommit = ccSummary
	t.request.DeliveryStage = ""
	if t.request.State == "done" && t.request.Result != nil && (t.request.Result.Revision != "" || t.request.UsesTaskResult()) {
		delivMap, err := loadKanbanDeliveredRequestMapTx(t.ctx, t.tx, []string{t.RequestID})
		if err != nil {
			return err
		}
		latestRev, err := t.loadDoneDeliveryStageReview()
		if err != nil {
			return err
		}
		t.request.DeliveryStage = resolveKanbanDoneDeliveryStage(t.request, latestRev, delivMap[t.RequestID])
	}
	return nil
}

func (t *requestTx) loadDoneDeliveryStageReview() (*OverviewReview, error) {
	if t.request.UsesTaskResult() && t.request.Result != nil && len(t.request.Result.Cards) == 1 && t.request.Result.Revision != "" {
		byCard, ok, err := loadKanbanCardReviewsMapTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return nil, err
		}
		if ok {
			history := byCard[t.request.Result.Cards[0].CardID]
			if len(history) > 0 {
				ov := cardReviewToOverview(history[len(history)-1])
				return &ov, nil
			}
		}
		return nil, nil
	}
	_, latestRevMap, err := loadOverviewReviews(t.ctx, t.tx, []string{t.RequestID})
	if err != nil {
		return nil, err
	}
	return latestRevMap[t.RequestID], nil
}

func (t *requestTx) attachShowReviewBudget(hint CandidateRevisionHint, reviewPolicy *ReviewPolicy) error {
	t.request.ReviewBudget = nil
	if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator {
		return nil
	}
	budget, err := t.buildRequestReviewBudget(hint, reviewPolicy)
	if err != nil {
		return err
	}
	if budget.ReviewRequired || budget.ConsumedRounds > 0 || len(budget.Grants) > 0 {
		t.request.ReviewBudget = &budget
	}
	return nil
}

func (t *requestTx) readShowRequest(hint CandidateRevisionHint, policy *AcceptanceCheckPolicy, reviewPolicy *ReviewPolicy) (domain.Request, error) {
	ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.Request{}, err
	}
	reviewRequired, err := t.resolvedReviewRequired()
	if err != nil {
		return domain.Request{}, err
	}
	t.request.Workspace = domainRequestWorkspace(ws, found)
	t.request.ReviewRequired = reviewRequired
	if err := t.attachShowReviewBudget(hint, reviewPolicy); err != nil {
		return domain.Request{}, err
	}
	shortID, err := lookupRequestNumberTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.Request{}, err
	}
	t.request.ShortID = shortID
	if t.request.PinnedBaseRevision == "" {
		if pinnedRev, _, pinnedFound, err := loadRequestPinnedBaseTx(t.ctx, t.tx, t.RequestID); err != nil {
			return domain.Request{}, err
		} else if pinnedFound {
			t.request.PinnedBaseRevision = pinnedRev
		}
	}
	if err := t.attachShowOwnerFields(); err != nil {
		return domain.Request{}, err
	}
	if err := t.enrichRequestAcceptanceWithHint(&t.request, hint); err != nil {
		return domain.Request{}, err
	}
	cont, _, err := loadRequestContinuationTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.Request{}, err
	}
	t.request.Continuation = cont
	candidateRev, err := t.effectiveInspectionRevisionWithHint("", hint)
	if err != nil {
		return domain.Request{}, err
	}
	prog, err := buildRequestProgressTxWithOpts(t.ctx, t.tx, t.request, t.request.AcceptanceCriteria, t.request.AcceptanceChecks, candidateRev, progressReadOpts{
		CandidateInvalid: hint.Invalid,
		AcceptancePolicy: policy,
		CallerClaim:      t.Claim,
	})
	if err != nil {
		return domain.Request{}, err
	}
	t.request.Progress = &prog
	if t.request.UsesTaskResult() {
		tp, err := computeRequestTaskProgressTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return domain.Request{}, err
		}
		t.request.TaskProgress = tp
	}
	return t.request, nil
}

func (t *requestTx) readRequestResult(hint CandidateRevisionHint, policy *AcceptanceCheckPolicy) (domain.RequestOutcome, error) {
	ws, found, err := loadRequestWorkspace(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestOutcome{}, err
	}
	reviewRequired, err := t.resolvedReviewRequired()
	if err != nil {
		return domain.RequestOutcome{}, err
	}
	t.request.ReviewRequired = reviewRequired
	if err := t.enrichRequestAcceptanceWithHint(&t.request, hint); err != nil {
		return domain.RequestOutcome{}, err
	}
	cont, _, err := loadRequestContinuationTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return domain.RequestOutcome{}, err
	}
	candidateRev, err := t.effectiveInspectionRevisionWithHint("", hint)
	if err != nil {
		return domain.RequestOutcome{}, err
	}
	prog, err := buildRequestProgressTxWithOpts(t.ctx, t.tx, t.request, t.request.AcceptanceCriteria, t.request.AcceptanceChecks, candidateRev, progressReadOpts{
		CandidateInvalid: hint.Invalid,
		AcceptancePolicy: policy,
		CallerClaim:      t.Claim,
	})
	if err != nil {
		return domain.RequestOutcome{}, err
	}
	return domain.RequestOutcome{
		Workspace:    domainRequestWorkspace(ws, found),
		Result:       t.request.Result,
		Progress:     &prog,
		Continuation: cont,
	}, nil
}

func (t *requestTx) pageQuery() (string, []any, error) {
	args := []any{t.RequestID}
	switch t.Action {
	case "cards":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator {
			return "SELECT rowid,record FROM request_cards WHERE request_id=? AND id=? AND rowid>? ORDER BY rowid LIMIT ?",
				append(args, t.Actor), nil
		}
		return "SELECT rowid,record FROM request_cards WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?", args, nil
	case "channel":
		return "SELECT rowid,record FROM request_channel WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?", args, nil
	case "decisions":
		return "SELECT rowid,record FROM request_decisions WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?", args, nil
	case "transitions":
		return "SELECT rowid,record FROM request_transitions WHERE request_id=? AND card_id=? AND rowid>? ORDER BY rowid LIMIT ?",
			append(args, t.CardID), nil
	case "reviews":
		return "SELECT rowid,record FROM request_reviews WHERE request_id=? AND rowid>? ORDER BY rowid LIMIT ?", args, nil
	case "card-reviews":
		if !t.request.UsesTaskResult() {
			return "", nil, domain.Conflict("per-card reviews require task_result_v1 protocol")
		}
		return "SELECT rowid,record FROM card_reviews WHERE request_id=? AND card_id=? AND rowid>? ORDER BY rowid LIMIT ?",
			append(args, t.CardID), nil
	default:
		return "", nil, domain.Invalid("unknown request query")
	}
}

func (t *requestTx) enrichCardsPage(items []json.RawMessage, reviewPolicy *ReviewPolicy) error {
	if len(items) == 0 {
		return nil
	}
	cardsByID, err := t.loadRequestCardsMap()
	if err != nil {
		return err
	}
	decoded := make([]domain.RequestCard, len(items))
	cardIDs := make([]string, 0, len(items))
	for i, data := range items {
		if err := json.Unmarshal(data, &decoded[i]); err != nil {
			return err
		}
		if decoded[i].ID != "" {
			cardIDs = append(cardIDs, decoded[i].ID)
		}
	}
	shortIDs, err := loadCardNumbersMapTx(t.ctx, t.tx, cardIDs)
	if err != nil {
		return err
	}
	var cardWSMap map[string]RequestWorkspace
	var cardStateMap map[string]domain.CardResultState
	if t.request.UsesTaskResult() {
		cardWSMap, err = loadCardWorkspacesByRequestTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return err
		}
		cardStateMap, err = loadCardResultStatesByRequestTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return err
		}
	}
	memo := make(map[string]bool, len(cardsByID))
	visiting := make(map[string]bool, len(cardsByID))
	for i := range decoded {
		c := &decoded[i]
		c.ShortID = shortIDs[c.ID]
		if t.request.UsesTaskResult() {
			if ws, ok := cardWSMap[c.ID]; ok {
				c.Workspace = domainRequestWorkspace(ws, true)
			}
			if st, ok := cardStateMap[c.ID]; ok {
				cp := st
				c.ResultState = &cp
			}
			if b, bErr := t.buildCardReviewBudget(c.ID, reviewPolicy); bErr == nil && (b.ReviewRequired || b.ConsumedRounds > 0 || len(b.Grants) > 0) {
				c.ReviewBudget = &b
			}
		}
		t.populateCardDependencyReadiness(c, cardsByID, memo, visiting)
		encoded, err := json.Marshal(c)
		if err != nil {
			return err
		}
		items[i] = encoded
	}
	return nil
}

func (t *requestTx) page(q RequestQuery) (RequestPage, error) {
	out := RequestPage{Items: []json.RawMessage{}}
	if q.Limit == 0 {
		q.Limit = 20
	}
	if q.After < 0 || q.Limit < 1 || q.Limit > 50 {
		return out, domain.Invalid("invalid request page")
	}
	if t.Action == "list" {
		return t.listRequestsPage(q)
	}
	query, args, err := t.pageQuery()
	if err != nil {
		return out, err
	}
	rows, err := t.tx.QueryContext(t.ctx, query, append(args, q.After, q.Limit+1)...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	for rows.Next() {
		if len(out.Items) == q.Limit {
			out.NextAfter = cursor
			break
		}
		var data []byte
		if err := rows.Scan(&cursor, &data); err != nil {
			return out, err
		}
		out.Items = append(out.Items, data)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if t.Action == "cards" {
		if err := t.enrichCardsPage(out.Items, q.ReviewPolicy); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (t *requestTx) populateSingleCardDependencyReadiness(c *domain.RequestCard) error {
	if len(c.DependsOn) == 0 {
		ready := true
		c.DependenciesReady = &ready
		c.UnsatisfiedDependencies = nil
		return nil
	}
	cardsByID, err := t.loadRequestCardsMap()
	if err != nil {
		return err
	}
	memo := make(map[string]bool, len(cardsByID))
	visiting := make(map[string]bool, len(cardsByID))
	t.populateCardDependencyReadiness(c, cardsByID, memo, visiting)
	return nil
}

func (t *requestTx) populateCardDependencyReadiness(c *domain.RequestCard, cardsByID map[string]domain.RequestCard, memo, visiting map[string]bool) {
	if len(c.DependsOn) == 0 {
		ready := true
		c.DependenciesReady = &ready
		c.UnsatisfiedDependencies = nil
		return
	}
	var unsatisfied []string
	for _, depID := range c.DependsOn {
		dep, ok := cardsByID[depID]
		var satisfied bool
		switch {
		case !t.request.HasSupportedProtocol():
			satisfied = false
		case t.request.UsesReviewFlow() && t.request.State == "done":
			satisfied = ok && dep.State == "done"
		case t.request.UsesReviewFlow():
			satisfied = cardAcceptanceValidForProtocol(t.request.ProtocolVersion, depID, cardsByID, memo, visiting)
		default:
			satisfied = ok && dep.State == "done"
		}
		if !satisfied {
			unsatisfied = append(unsatisfied, depID)
		}
	}
	ready := len(unsatisfied) == 0
	c.DependenciesReady = &ready
	if !ready {
		c.UnsatisfiedDependencies = unsatisfied
	} else {
		c.UnsatisfiedDependencies = nil
	}
}

func (t *requestTx) listRequestsPage(q RequestQuery) (RequestPage, error) {
	out := RequestPage{Items: []json.RawMessage{}}
	if !observerUUID(q.ProjectID) {
		return out, domain.Invalid("project UUID required")
	}
	hasReviewReq, err := hasColumn(t.ctx, t.tx, "work_requests", "review_required")
	if err != nil {
		return out, err
	}
	hasProjMode, err := hasColumn(t.ctx, t.tx, "projects", "review_mode")
	if err != nil {
		return out, err
	}
	hasReviewCols := hasReviewReq && hasProjMode
	hasNumbers, err := hasTable(t.ctx, t.tx, "request_numbers")
	if err != nil {
		return out, err
	}
	numExpr, numJoin := "0", ""
	if hasNumbers {
		numExpr = "coalesce(rn.short_id, 0)"
		numJoin = " LEFT JOIN request_numbers rn ON rn.request_id=r.id"
	}
	query := `SELECT r.rowid, r.record, w.base_revision, w.branch, w.worktree_path, w.state, 0, 'coordinator', ` + numExpr + `
 FROM work_requests r
 LEFT JOIN request_workspaces w ON w.request_id=r.id` + numJoin + `
 WHERE r.project_id=? AND r.rowid>? ORDER BY r.rowid LIMIT ?`
	if hasReviewCols {
		query = `SELECT r.rowid, r.record, w.base_revision, w.branch, w.worktree_path, w.state, r.review_required, p.review_mode, ` + numExpr + `
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN request_workspaces w ON w.request_id=r.id` + numJoin + `
 WHERE r.project_id=? AND r.rowid>? ORDER BY r.rowid LIMIT ?`
	}
	rows, err := t.tx.QueryContext(t.ctx, query, q.ProjectID, q.After, q.Limit+1)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	var cursor int64
	remaining := requestResponseBytes - 64
	for rows.Next() {
		if len(out.Items) == q.Limit {
			out.NextAfter = cursor
			break
		}
		var rowID, shortID int64
		var data []byte
		var baseRev, branch, wtPath, wsState sql.NullString
		var reqRequired bool
		var projMode string
		if err := rows.Scan(&rowID, &data, &baseRev, &branch, &wtPath, &wsState, &reqRequired, &projMode, &shortID); err != nil {
			return out, err
		}
		encoded, err := t.hydrateListedRequest(data, shortID, baseRev, branch, wtPath, wsState, hasReviewCols, reqRequired, projMode, q.ResolvedCandidates, q.AcceptancePolicy)
		if err != nil {
			return out, err
		}
		if len(encoded)+1 > remaining {
			if len(out.Items) == 0 {
				return out, domain.Invalid("request exceeds page size")
			}
			out.NextAfter = cursor
			break
		}
		remaining -= len(encoded) + 1
		cursor = rowID
		out.Items = append(out.Items, encoded)
	}
	return out, rows.Err()
}

func (t *requestTx) hydrateListedRequest(
	data []byte,
	shortID int64,
	baseRev, branch, wtPath, wsState sql.NullString,
	hasReviewCols, reqRequired bool,
	projMode string,
	hints map[string]CandidateRevisionHint,
	policy *AcceptanceCheckPolicy,
) ([]byte, error) {
	var req domain.Request
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, err
	}
	req.ShortID = shortID
	if hasReviewCols {
		if domain.IsRequestClosed(req.State) {
			req.ReviewRequired = reqRequired
		} else {
			req.ReviewRequired = reqRequired || projMode == string(domain.ReviewModeRevmux)
		}
	}
	if baseRev.Valid {
		req.Workspace = &domain.RequestWorkspace{
			BaseRevision: baseRev.String,
			Branch:       branch.String,
			Path:         wtPath.String,
			State:        wsState.String,
		}
		if wsFull, hasFull, wsErr := loadRequestWorkspace(t.ctx, t.tx, req.ID); wsErr == nil && hasFull {
			req.Workspace = domainRequestWorkspace(wsFull, true)
		}
	}
	if cont, _, cErr := loadRequestContinuationTx(t.ctx, t.tx, req.ID); cErr != nil {
		return nil, cErr
	} else if cont != nil {
		req.Continuation = cont
	}
	hint := hints[req.ID]
	itemTx := requestTx{ctx: t.ctx, tx: t.tx, RequestTarget: RequestTarget{RequestID: req.ID}, request: req}
	if err := itemTx.enrichRequestAcceptanceWithHint(&req, hint); err != nil {
		return nil, err
	}
	candidateRev, err := itemTx.effectiveInspectionRevisionWithHint("", hint)
	if err != nil {
		return nil, err
	}
	prog, err := buildRequestProgressTxWithOpts(t.ctx, t.tx, req, req.AcceptanceCriteria, req.AcceptanceChecks, candidateRev, progressReadOpts{
		CandidateInvalid: hint.Invalid,
		AcceptancePolicy: policy,
		CallerClaim:      t.Claim,
	})
	if err != nil {
		return nil, err
	}
	req.Progress = &prog
	return json.Marshal(req)
}
