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
		c, err := t.card(t.CardID)
		if err != nil {
			return nil, err
		}
		if err := t.populateSingleCardDependencyReadiness(&c); err != nil {
			return nil, err
		}
		return c, nil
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
	if t.Actor == domain.RequestOwner {
		overrides, err := loadRequestProfileOverridesTx(t.ctx, t.tx, t.RequestID)
		if err != nil {
			return domain.Request{}, err
		}
		t.request.ProfileOverrides = overrides
		ccSummary, err := loadOwnerCandidateCommitSummaryTx(t.ctx, t.tx, t.RequestID, domain.IsRequestClosed(t.request.State))
		if err != nil {
			return domain.Request{}, err
		}
		t.request.ActiveCandidateCommit = ccSummary
		t.request.DeliveryStage = ""
		if t.request.State == "done" && t.request.Result != nil && t.request.Result.Revision != "" {
			delivMap, err := loadKanbanDeliveredRequestMapTx(t.ctx, t.tx, []string{t.RequestID})
			if err != nil {
				return domain.Request{}, err
			}
			_, latestRevMap, err := loadOverviewReviews(t.ctx, t.tx, []string{t.RequestID})
			if err != nil {
				return domain.Request{}, err
			}
			t.request.DeliveryStage = resolveKanbanDoneDeliveryStage(t.request, latestRevMap[t.RequestID], delivMap[t.RequestID])
		}
	} else {
		t.request.ProfileOverrides = nil
		t.request.ActiveCandidateCommit = nil
		t.request.DeliveryStage = ""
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
	default:
		return "", nil, domain.Invalid("unknown request query")
	}
}

func (t *requestTx) enrichCardsPage(items []json.RawMessage) error {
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
	memo := make(map[string]bool, len(cardsByID))
	visiting := make(map[string]bool, len(cardsByID))
	for i := range decoded {
		c := &decoded[i]
		c.ShortID = shortIDs[c.ID]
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
		if err := t.enrichCardsPage(out.Items); err != nil {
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
			satisfied = cardAcceptanceValid(depID, cardsByID, memo, visiting)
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
