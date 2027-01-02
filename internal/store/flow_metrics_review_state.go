package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

type loadedFlowReviewPause struct {
	RequestID string
	CardID    string
	PauseID   string
	ReviewID  string
	Mode      string
	PausedAt  time.Time
	UpdatedAt time.Time
}

type loadedFlowRepeatStop struct {
	StopID        string
	RequestID     string
	CardID        string
	ReviewID      string
	ResultVersion int64
	HeadRevision  string
	State         string
	CreatedAt     time.Time
	ClearedAt     *time.Time
}

type loadedFlowCandidateReadyEvent struct {
	Seq           int64
	EventID       string
	RequestID     string
	CardID        string
	ResultVersion int64
	ReviewID      string
	Revision      string
	CardVersions  []string
	OccurredAt    time.Time
}

func loadFlowReviewPausesTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedFlowReviewPause, error) {
	out := make(map[string][]loadedFlowReviewPause)
	if err := appendRequestReviewPausesForProjectTx(ctx, tx, projectID, out); err != nil {
		return nil, err
	}
	if err := appendCardReviewPausesForProjectTx(ctx, tx, projectID, out); err != nil {
		return nil, err
	}
	for reqID := range out {
		slices.SortStableFunc(out[reqID], func(a, b loadedFlowReviewPause) int {
			if c := strings.Compare(a.CardID, b.CardID); c != 0 {
				return c
			}
			return strings.Compare(a.PauseID, b.PauseID)
		})
	}
	return out, nil
}

func appendRequestReviewPausesForProjectTx(ctx context.Context, tx *sql.Tx, projectID string, out map[string][]loadedFlowReviewPause) error {
	hasTbl, err := hasTable(ctx, tx, "request_review_pauses")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.request_id, p.pause_id, p.review_id, p.mode, p.paused_at, p.updated_at
		FROM request_review_pauses p
		JOIN work_requests r ON r.id = p.request_id
		WHERE r.project_id=?
		ORDER BY p.request_id ASC, p.pause_id ASC`, projectID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p loadedFlowReviewPause
		var pausedRaw, updatedRaw string
		if err := rows.Scan(&p.RequestID, &p.PauseID, &p.ReviewID, &p.Mode, &pausedRaw, &updatedRaw); err != nil {
			return err
		}
		if p.PausedAt, err = parseRequiredRFC3339(pausedRaw); err != nil {
			return err
		}
		if p.UpdatedAt, err = parseRequiredRFC3339(updatedRaw); err != nil {
			return err
		}
		out[p.RequestID] = append(out[p.RequestID], p)
	}
	return rows.Err()
}

func appendCardReviewPausesForProjectTx(ctx context.Context, tx *sql.Tx, projectID string, out map[string][]loadedFlowReviewPause) error {
	hasTbl, err := hasTable(ctx, tx, "card_review_pauses")
	if err != nil || !hasTbl {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.request_id, p.card_id, p.pause_id, p.review_id, p.mode, p.paused_at, p.updated_at
		FROM card_review_pauses p
		JOIN work_requests r ON r.id = p.request_id
		WHERE r.project_id=?
		ORDER BY p.request_id ASC, p.card_id ASC, p.pause_id ASC`, projectID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p loadedFlowReviewPause
		var pausedRaw, updatedRaw string
		if err := rows.Scan(&p.RequestID, &p.CardID, &p.PauseID, &p.ReviewID, &p.Mode, &pausedRaw, &updatedRaw); err != nil {
			return err
		}
		if p.PausedAt, err = parseRequiredRFC3339(pausedRaw); err != nil {
			return err
		}
		if p.UpdatedAt, err = parseRequiredRFC3339(updatedRaw); err != nil {
			return err
		}
		out[p.RequestID] = append(out[p.RequestID], p)
	}
	return rows.Err()
}

func loadFlowRepeatStopsTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedFlowRepeatStop, error) {
	out := make(map[string][]loadedFlowRepeatStop)
	hasTbl, err := hasTable(ctx, tx, "card_review_repeat_stops")
	if err != nil || !hasTbl {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT s.stop_id, s.request_id, s.card_id, s.review_id, s.result_version, s.head_revision, s.state, s.created_at, s.cleared_at
		FROM card_review_repeat_stops s
		JOIN work_requests r ON r.id = s.request_id
		WHERE r.project_id=?
		ORDER BY s.request_id ASC, s.created_at ASC, s.stop_id ASC`, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var st loadedFlowRepeatStop
		var createdRaw, clearedRaw string
		if err := rows.Scan(&st.StopID, &st.RequestID, &st.CardID, &st.ReviewID, &st.ResultVersion, &st.HeadRevision, &st.State, &createdRaw, &clearedRaw); err != nil {
			return nil, err
		}
		if st.CreatedAt, err = parseRequiredRFC3339(createdRaw); err != nil {
			return nil, err
		}
		if clearedRaw != "" {
			t, err := parseRequiredRFC3339(clearedRaw)
			if err != nil {
				return nil, err
			}
			st.ClearedAt = &t
		}
		out[st.RequestID] = append(out[st.RequestID], st)
	}
	return out, rows.Err()
}

func loadFlowCandidateReadyEventsTx(ctx context.Context, tx *sql.Tx, projectID string) (map[string][]loadedFlowCandidateReadyEvent, error) {
	out := make(map[string][]loadedFlowCandidateReadyEvent)
	hasTbl, err := hasTable(ctx, tx, "request_events")
	if err != nil || !hasTbl {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, event_id, request_id, occurred_at, record
		FROM request_events
		WHERE project_id=? AND kind=?
		ORDER BY seq ASC`, projectID, domain.RequestEventReviewCandidateReady)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ev loadedFlowCandidateReadyEvent
		var occurredRaw, rawRec string
		if err := rows.Scan(&ev.Seq, &ev.EventID, &ev.RequestID, &occurredRaw, &rawRec); err != nil {
			return nil, err
		}
		if ev.OccurredAt, err = parseRequiredRFC3339(occurredRaw); err != nil {
			return nil, err
		}
		var payload requestEventPayload
		if err := json.Unmarshal([]byte(rawRec), &payload); err != nil {
			return nil, err
		}
		ev.CardID = payload.CardID
		ev.ResultVersion = payload.ResultVersion
		ev.ReviewID = payload.ReviewID
		ev.Revision = payload.Revision
		ev.CardVersions = payload.CardVersions
		out[ev.RequestID] = append(out[ev.RequestID], ev)
	}
	return out, rows.Err()
}

func isAcceptanceRunSupersededInWindow(run loadedAcceptanceRun, idx acceptanceRunIndex, w resolvedWindow) bool {
	if run.SupersededBy == "" {
		return false
	}
	if supAt, ok := acceptanceRunSupersededAt(run, idx); ok {
		return w.beforeEnd(supAt)
	}
	return true
}

func collectAttemptAcceptanceRunWaits(runs []loadedAcceptanceRun, obsStart, obsEnd time.Time, w resolvedWindow, b *waitIntervalBundle, mark func(time.Time)) {
	if len(runs) == 0 {
		return
	}
	idx := indexAcceptanceRuns(runs)
	for _, ar := range runs {
		if !w.beforeEnd(ar.CreatedAt) || !ar.CreatedAt.Before(obsEnd) {
			continue
		}
		mark(ar.CreatedAt)
		if ar.StartedAt != nil && w.beforeEnd(*ar.StartedAt) {
			mark(*ar.StartedAt)
		}
		arEnd := obsEnd
		if ar.FinishedAt != nil && w.beforeEnd(*ar.FinishedAt) {
			mark(*ar.FinishedAt)
			if ar.FinishedAt.Before(arEnd) {
				arEnd = *ar.FinishedAt
			}
		} else if ar.SupersededBy != "" {
			supAt, ok := acceptanceRunSupersededAt(ar, idx)
			if !ok {
				continue
			}
			if w.beforeEnd(supAt) && supAt.Before(arEnd) {
				arEnd = supAt
			}
		}
		if iv, ok := clipToObsAndWindow(ar.CreatedAt, arEnd, obsStart, obsEnd, w); ok {
			b.internalChecks = append(b.internalChecks, iv)
		}
	}
}

type liveReviewWaitState struct {
	hasRepeatStop     bool
	hasPaused         bool
	hasLocalRework    bool
	hasCandidateReady bool
	candidates        []FlowReviewCandidate
}

func latestVisibleReviewInScope(revs []loadedReview, cardID string, w resolvedWindow) *loadedReview {
	var best *loadedReview
	for i := range revs {
		rv := &revs[i]
		if rv.CardID != cardID || !w.beforeEnd(rv.CreatedAt) {
			continue
		}
		if best == nil || rv.Round > best.Round || (rv.Round == best.Round && rv.CreatedAt.After(best.CreatedAt)) {
			best = rv
		}
	}
	return best
}

func latestVisibleCardTransition(trs []loadedTransition, w resolvedWindow) *loadedTransition {
	var last *loadedTransition
	for i := range trs {
		tr := &trs[i]
		if !w.beforeEnd(tr.CreatedAt) {
			continue
		}
		last = tr
	}
	return last
}

func parseCardVersionRef(ref string) (cardID string, ver int64, ok bool) {
	id, verRaw, found := strings.Cut(ref, "@")
	if !found || id == "" {
		return "", 0, false
	}
	v, err := strconv.ParseInt(verRaw, 10, 64)
	if err != nil || v < 1 {
		return "", 0, false
	}
	return id, v, true
}

func isSubmittedCandidateStage(stage string) bool {
	switch stage {
	case "review", "testing", "pull_request", "release":
		return true
	default:
		return false
	}
}

func cardTransitionsInvalidateCandidate(trs []loadedTransition, evVer int64, cardScoped bool, w resolvedWindow) bool {
	var lastTr *loadedTransition
	for i := range trs {
		tr := &trs[i]
		if !w.beforeEnd(tr.CreatedAt) {
			continue
		}
		lastTr = tr
		if tr.Version > evVer {
			if tr.Action == domain.CardTransitionActionStageAdvance && isSubmittedCandidateStage(tr.To) {
				continue
			}
			return true
		}
	}
	if lastTr == nil {
		return false
	}
	if lastTr.Action == domain.CardReviewActionRework {
		return true
	}
	return cardScoped && !isSubmittedCandidateStage(lastTr.To)
}

func candidateReferencedCardsMatchAt(ds flowProjectDataset, ev loadedFlowCandidateReadyEvent, w resolvedWindow) (map[string]int64, bool) {
	referenced := make(map[string]int64, len(ev.CardVersions))
	for _, ref := range ev.CardVersions {
		cid, evVer, ok := parseCardVersionRef(ref)
		if !ok {
			continue
		}
		referenced[cid] = evVer
		if cardTransitionsInvalidateCandidate(ds.metrics.transitions[cid], evVer, ev.CardID != "", w) {
			return nil, false
		}
	}
	return referenced, true
}

func candidateOtherRequestCardsUnchanged(ds flowProjectDataset, reqID string, ev loadedFlowCandidateReadyEvent, referenced map[string]int64, w resolvedWindow) bool {
	for _, c := range ds.metrics.cardsByReq[reqID] {
		if _, ok := referenced[c.ID]; ok {
			continue
		}
		if c.CreatedAt != nil && w.beforeEnd(*c.CreatedAt) && c.CreatedAt.After(ev.OccurredAt) {
			return false
		}
		lastTr := latestVisibleCardTransition(ds.metrics.transitions[c.ID], w)
		if lastTr != nil && lastTr.CreatedAt.After(ev.OccurredAt) {
			return false
		}
	}
	return true
}

func isCandidateReadyEventActiveAt(ds flowProjectDataset, reqID string, ev loadedFlowCandidateReadyEvent, latestByScope map[string]*loadedReview, activePauseMode map[string]string, w resolvedWindow) bool {
	if activePauseMode[ev.CardID] == domain.ReviewPauseModePaused {
		return false
	}
	latestRv := latestByScope[ev.CardID]
	if latestRv == nil || latestRv.ID != ev.ReviewID || latestRv.State == domain.RequestReviewPassed {
		return false
	}
	if latestRv.FinishedAt == nil || !w.beforeEnd(*latestRv.FinishedAt) {
		return false
	}
	referenced, ok := candidateReferencedCardsMatchAt(ds, ev, w)
	if !ok {
		return false
	}
	if ev.CardID != "" {
		if _, exists := referenced[ev.CardID]; !exists {
			lastTr := latestVisibleCardTransition(ds.metrics.transitions[ev.CardID], w)
			if lastTr != nil && (lastTr.CreatedAt.After(ev.OccurredAt) || lastTr.Action == domain.CardReviewActionRework || !isSubmittedCandidateStage(lastTr.To)) {
				return false
			}
		}
		return true
	}
	return candidateOtherRequestCardsUnchanged(ds, reqID, ev, referenced, w)
}

func evaluateLiveReviewWaitsForUnit(ds flowProjectDataset, reqID string, w resolvedWindow) liveReviewWaitState {
	var out liveReviewWaitState
	req, ok := ds.metrics.requestByID[reqID]
	if !ok || attemptClosedAt(req, w) != nil {
		return out
	}

	revs := ds.metrics.reviews[reqID]
	latestByScope := make(map[string]*loadedReview)
	scopes := make(map[string]struct{})
	for _, rv := range revs {
		scopes[rv.CardID] = struct{}{}
	}
	for scope := range scopes {
		if best := latestVisibleReviewInScope(revs, scope, w); best != nil {
			latestByScope[scope] = best
		}
	}

	candsByScope := make(map[string]*FlowReviewCandidate)
	ensureCand := func(cardID string) *FlowReviewCandidate {
		c, exists := candsByScope[cardID]
		if !exists {
			c = &FlowReviewCandidate{CardID: cardID}
			candsByScope[cardID] = c
		}
		return c
	}

	applyActiveRepeatStops(ds.repeatStops[reqID], w, &out, ensureCand)
	activePauseMode := applyActiveReviewPauses(ds.reviewPauses[reqID], latestByScope, w, &out, ensureCand)
	applyActiveCandidateReadyEvents(ds, reqID, latestByScope, activePauseMode, w, &out, ensureCand)

	if len(candsByScope) > 0 {
		out.candidates = make([]FlowReviewCandidate, 0, len(candsByScope))
		for _, c := range candsByScope {
			out.candidates = append(out.candidates, *c)
		}
		slices.SortStableFunc(out.candidates, func(a, b FlowReviewCandidate) int {
			if cmp := strings.Compare(a.CardID, b.CardID); cmp != 0 {
				return cmp
			}
			if cmp := strings.Compare(a.ReviewID, b.ReviewID); cmp != 0 {
				return cmp
			}
			return strings.Compare(a.RepeatStopID, b.RepeatStopID)
		})
	}
	return out
}

func applyActiveRepeatStops(stops []loadedFlowRepeatStop, w resolvedWindow, out *liveReviewWaitState, ensureCand func(string) *FlowReviewCandidate) {
	for _, st := range stops {
		if !w.beforeEnd(st.CreatedAt) {
			continue
		}
		if st.ClearedAt != nil && w.beforeEnd(*st.ClearedAt) {
			continue
		}
		if st.State == "cleared" && st.ClearedAt == nil {
			continue
		}
		out.hasRepeatStop = true
		c := ensureCand(st.CardID)
		c.ReviewID = st.ReviewID
		c.ResultVersion = st.ResultVersion
		c.Revision = st.HeadRevision
		c.RepeatStopID = st.StopID
	}
}

func applyActiveReviewPauses(pauses []loadedFlowReviewPause, latestByScope map[string]*loadedReview, w resolvedWindow, out *liveReviewWaitState, ensureCand func(string) *FlowReviewCandidate) map[string]string {
	activeModes := make(map[string]string, len(pauses))
	for _, p := range pauses {
		// Pause rows are mutated in place (UPSERT/DELETE); never project the
		// current pause mode backward before UpdatedAt.
		if !w.beforeEnd(p.UpdatedAt) {
			continue
		}
		latestRv := latestByScope[p.CardID]
		if latestRv == nil || latestRv.ID != p.ReviewID || latestRv.State == domain.RequestReviewPassed {
			continue
		}
		if latestRv.FinishedAt == nil || !w.beforeEnd(*latestRv.FinishedAt) {
			continue
		}
		switch p.Mode {
		case domain.ReviewPauseModePaused:
			out.hasPaused = true
		case domain.ReviewPauseModeLocalRework:
			out.hasLocalRework = true
		default:
			continue
		}
		activeModes[p.CardID] = p.Mode
		c := ensureCand(p.CardID)
		c.PauseMode = p.Mode
		if c.ReviewID == "" {
			c.ReviewID = p.ReviewID
		}
		if c.ResultVersion == 0 {
			c.ResultVersion = latestRv.ResultVersion
		}
		if c.Revision == "" {
			c.Revision = latestRv.HeadRevision
		}
	}
	return activeModes
}

func applyActiveCandidateReadyEvents(ds flowProjectDataset, reqID string, latestByScope map[string]*loadedReview, activePauseMode map[string]string, w resolvedWindow, out *liveReviewWaitState, ensureCand func(string) *FlowReviewCandidate) {
	latestEvByScope := make(map[string]loadedFlowCandidateReadyEvent)
	for _, ev := range ds.candidateReadyEvents[reqID] {
		if !w.beforeEnd(ev.OccurredAt) {
			continue
		}
		latestEvByScope[ev.CardID] = ev
	}
	for _, ev := range latestEvByScope {
		if !isCandidateReadyEventActiveAt(ds, reqID, ev, latestByScope, activePauseMode, w) {
			continue
		}
		out.hasCandidateReady = true
		c := ensureCand(ev.CardID)
		c.ReviewID = ev.ReviewID
		c.ResultVersion = ev.ResultVersion
		c.Revision = ev.Revision
		c.ReadyAt = ev.OccurredAt.UTC().Format(time.RFC3339Nano)
	}
}
