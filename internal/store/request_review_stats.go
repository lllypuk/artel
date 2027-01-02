package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// RequestReviewsMetricsQuery selects one work request for review-round and
// ACP-interval attribution. AsOf is optional and defaults to time.Now().UTC()
// captured inside the ReadOnly SQLite transaction after pinning its snapshot.
type RequestReviewsMetricsQuery struct {
	RequestID string
	AsOf      time.Time
}

// RevmuxCounter aggregates a nullable non-negative integer review metric across
// rounds while preserving explicit reporting coverage and int64 overflow state,
// matching UsageCounter semantics.
type RevmuxCounter struct {
	Total          *int64 `json:"total"`
	Overflow       bool   `json:"overflow"`
	ReportedRounds int    `json:"reported_rounds"`
	MissingRounds  int    `json:"missing_rounds"`
	TotalRounds    int    `json:"total_rounds"`
}

// RequestReviewSourcesSummary reports aggregated source completeness counts for
// one review round without exposing arbitrary source strings or private paths.
type RequestReviewSourcesSummary struct {
	Expected      int `json:"expected"`
	Reported      int `json:"reported"`
	DegradedCount int `json:"degraded_count"`
}

// RequestReviewRoundMetrics reports canonical Artel round identity, outcome,
// gate, blocking count, degradation, daemon timing, and bound whole-run revmux
// telemetry for a single review round.
type RequestReviewRoundMetrics struct {
	ReviewID         string                        `json:"review_id"`
	CardID           string                        `json:"card_id,omitempty"`
	ResultVersion    int64                         `json:"result_version,omitempty"`
	Round            int                           `json:"round"`
	Cycle            int                           `json:"cycle"`
	RevmuxTask       string                        `json:"revmux_task"`
	RevmuxRun        string                        `json:"revmux_run"`
	BaseRevision     string                        `json:"base_revision"`
	HeadRevision     string                        `json:"head_revision"`
	RetryOf          *string                       `json:"retry_of"`
	Profile          string                        `json:"profile"`
	State            domain.RequestReviewState     `json:"state"`
	ExitCode         *int                          `json:"exit_code"`
	GatePassed       *bool                         `json:"gate_passed"`
	GatingCount      *int                          `json:"gating_count"`
	Degraded         *bool                         `json:"degraded"`
	Sources          *RequestReviewSourcesSummary  `json:"sources"`
	CreatedAt        string                        `json:"created_at"`
	StartedAt        *string                       `json:"started_at"`
	FinishedAt       *string                       `json:"finished_at"`
	QueueWaitMS      int64                         `json:"queue_wait_ms"`
	DaemonDurationMS *int64                        `json:"daemon_duration_ms"`
	Revmux           domain.RequestReviewTelemetry `json:"revmux"`
}

// RequestReviewRevmuxSummary aggregates revmux review round counts, telemetry
// coverage, durations, and tokens strictly separately from ACP metrics.
type RequestReviewRevmuxSummary struct {
	TotalRounds       int            `json:"total_rounds"`
	ActiveRounds      int            `json:"active_rounds"`
	ByState           map[string]int `json:"by_state"`
	ByTelemetryStatus map[string]int `json:"by_telemetry_status"`
	DurationMS        RevmuxCounter  `json:"duration_ms"`
	Tokens            RevmuxCounter  `json:"tokens"`
	DaemonDurationMS  RevmuxCounter  `json:"daemon_duration_ms"`
}

// RequestReviewACPIntervalKind classifies an ACP interval's factual position
// relative to review rounds without assuming all post-review spend is rework.
type RequestReviewACPIntervalKind string

const (
	ReviewIntervalBeforeFirstReview RequestReviewACPIntervalKind = "before_first_review"
	ReviewIntervalDuringReview      RequestReviewACPIntervalKind = "during_review"
	ReviewIntervalBetweenReviews    RequestReviewACPIntervalKind = "between_reviews"
	ReviewIntervalAfterLastReview   RequestReviewACPIntervalKind = "after_last_review"
)

// ValidRequestReviewACPIntervalKind reports whether k is a supported interval kind.
func ValidRequestReviewACPIntervalKind(k RequestReviewACPIntervalKind) bool {
	switch k {
	case ReviewIntervalBeforeFirstReview,
		ReviewIntervalDuringReview,
		ReviewIntervalBetweenReviews,
		ReviewIntervalAfterLastReview:
		return true
	}
	return false
}

// RequestReviewACPInterval reports ACP effort, reliability, and reported usage
// for one contiguous half-open [from, to) slice of the request timeline.
type RequestReviewACPInterval struct {
	Kind           RequestReviewACPIntervalKind `json:"kind"`
	Window         MetricsWindow                `json:"window"`
	Round          *int                         `json:"round"`
	ReviewID       *string                      `json:"review_id"`
	ReviewIDs      []string                     `json:"review_ids,omitempty"`
	AfterRound     *int                         `json:"after_round"`
	AfterReviewID  *string                      `json:"after_review_id"`
	BeforeRound    *int                         `json:"before_round"`
	BeforeReviewID *string                      `json:"before_review_id"`
	Effort         RoleEffortSummary            `json:"effort"`
	Reliability    ReliabilityMetrics           `json:"reliability"`
	Usage          UsageMetrics                 `json:"usage"`
}

// RequestReviewACPTotals reports request-wide ACP effort, reliability, and
// usage evaluated against the same snapshot as intervals.
type RequestReviewACPTotals struct {
	Effort      RoleEffortSummary  `json:"effort"`
	Reliability ReliabilityMetrics `json:"reliability"`
	Usage       UsageMetrics       `json:"usage"`
}

// RequestReviewACPSummary combines request-wide ACP totals and ordered
// non-overlapping ACP intervals relative to review rounds.
type RequestReviewACPSummary struct {
	Totals    RequestReviewACPTotals     `json:"totals"`
	Intervals []RequestReviewACPInterval `json:"intervals"`
}

// RequestReviewsMetricsReport is the single-snapshot owner projection combining
// per-round revmux telemetry with non-overlapping ACP intervals for a request.
type RequestReviewsMetricsReport struct {
	ProjectID      string                      `json:"project_id"`
	RequestID      string                      `json:"request_id"`
	RequestState   string                      `json:"request_state"`
	ReviewRequired bool                        `json:"review_required"`
	Window         MetricsWindow               `json:"window"`
	Revmux         RequestReviewRevmuxSummary  `json:"revmux"`
	Rounds         []RequestReviewRoundMetrics `json:"rounds"`
	ACP            RequestReviewACPSummary     `json:"acp"`
}

type revmuxCounterAcc struct {
	sum      int64
	reported int
	missing  int
	overflow bool
}

func (c *revmuxCounterAcc) add(v *int64) {
	if v == nil || *v < 0 {
		c.missing++
		return
	}
	c.reported++
	if !c.overflow {
		if *v > math.MaxInt64-c.sum {
			c.overflow = true
		} else {
			c.sum += *v
		}
	}
}

func (c revmuxCounterAcc) result(totalRounds int) RevmuxCounter {
	out := RevmuxCounter{
		Overflow:       c.overflow,
		ReportedRounds: c.reported,
		MissingRounds:  c.missing,
		TotalRounds:    totalRounds,
	}
	if c.reported > 0 && !c.overflow {
		s := c.sum
		out.Total = &s
	}
	return out
}

type parsedReviewRound struct {
	rv            domain.RequestReview
	cardID        string
	resultVersion int64
	tel           domain.RequestReviewTelemetry
	createdAt     time.Time
	startedAt     *time.Time
	finishedAt    *time.Time
}

func loadRequestForReviewMetricsTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.Request, bool, error) {
	var raw []byte
	var reqRequired bool
	var projMode string
	err := tx.QueryRowContext(ctx, `SELECT r.record, r.review_required, p.review_mode
 FROM work_requests r JOIN projects p ON p.id=r.project_id WHERE r.id=?`, requestID).Scan(&raw, &reqRequired, &projMode)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Request{}, false, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	if err != nil {
		return domain.Request{}, false, err
	}
	var req domain.Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return domain.Request{}, false, err
	}
	reviewRequired := reqRequired
	if !domain.IsRequestClosed(req.State) && projMode == string(domain.ReviewModeRevmux) {
		reviewRequired = true
	}
	return req, reviewRequired, nil
}

func loadRequestReviewsForMetricsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestReview, error) {
	rows, err := tx.QueryContext(ctx, "SELECT record FROM request_reviews WHERE request_id=? ORDER BY round ASC", requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.RequestReview{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var rv domain.RequestReview
		if err := json.Unmarshal(raw, &rv); err != nil {
			return nil, err
		}
		out = append(out, rv)
	}
	return out, rows.Err()
}

func loadCardReviewsForMetricsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]parsedReviewRound, error) {
	exists, err := hasTable(ctx, tx, "card_reviews")
	if err != nil || !exists {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT record FROM card_reviews WHERE request_id=? ORDER BY rowid ASC", requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []parsedReviewRound
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var cr domain.CardReview
		if err := json.Unmarshal(raw, &cr); err != nil {
			return nil, err
		}
		pr, err := parseCardReviewForStats(cr)
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, rows.Err()
}

func parseCardReviewForStats(cr domain.CardReview) (parsedReviewRound, error) {
	createdAt, err := parseRequiredRFC3339(cr.CreatedAt)
	if err != nil {
		return parsedReviewRound{}, err
	}
	var startedAt, finishedAt *time.Time
	if cr.StartedAt != "" {
		ts, err := parseRequiredRFC3339(cr.StartedAt)
		if err != nil {
			return parsedReviewRound{}, err
		}
		startedAt = &ts
	}
	if cr.FinishedAt != "" {
		ts, err := parseRequiredRFC3339(cr.FinishedAt)
		if err != nil {
			return parsedReviewRound{}, err
		}
		finishedAt = &ts
	}
	tel := domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryUnknown,
		Source: domain.RequestReviewTelemetrySourceNone,
	}
	if cr.Telemetry != nil && cr.State != domain.RequestReviewPending && cr.State != domain.RequestReviewRunning && cr.State != domain.RequestReviewInterrupted {
		tel = *cr.Telemetry
		if !domain.ValidRequestReviewTelemetryStatus(tel.Status) {
			tel.Status = domain.RequestReviewTelemetryUnknown
		}
		if !domain.ValidRequestReviewTelemetrySource(tel.Source) {
			tel.Source = domain.RequestReviewTelemetrySourceNone
		}
	}
	return parsedReviewRound{
		rv:            cr.ToRequestReview(),
		cardID:        cr.CardID,
		resultVersion: cr.ResultVersion,
		tel:           tel,
		createdAt:     createdAt,
		startedAt:     startedAt,
		finishedAt:    finishedAt,
	}, nil
}

func compareParsedReviewRounds(a, b parsedReviewRound) int {
	if a.createdAt.Before(b.createdAt) {
		return -1
	}
	if a.createdAt.After(b.createdAt) {
		return 1
	}
	if c := strings.Compare(a.cardID, b.cardID); c != 0 {
		return c
	}
	if a.rv.Round != b.rv.Round {
		if a.rv.Round < b.rv.Round {
			return -1
		}
		return 1
	}
	return strings.Compare(a.rv.ID, b.rv.ID)
}

func pairReviewsWithMetrics(reviews []domain.RequestReview, records []domain.RequestReviewMetricsRecord) ([]parsedReviewRound, error) {
	if len(reviews) != len(records) {
		return nil, errors.New("review metrics count mismatch")
	}
	byID := make(map[string]domain.RequestReviewMetricsRecord, len(records))
	for _, rec := range records {
		byID[rec.ReviewID] = rec
	}
	out := make([]parsedReviewRound, 0, len(reviews))
	for _, rv := range reviews {
		rec, ok := byID[rv.ID]
		if !ok || rec.RequestID != rv.RequestID || rec.Round != rv.Round || rec.Cycle != rv.Cycle ||
			rec.RevmuxTask != rv.RevmuxTask || rec.RevmuxRun != rv.RevmuxRun ||
			rec.BaseRevision != rv.BaseRevision || rec.HeadRevision != rv.HeadRevision {
			return nil, errors.New("review metrics identity mismatch")
		}
		createdAt, err := parseRequiredRFC3339(rv.CreatedAt)
		if err != nil {
			return nil, err
		}
		var startedAt, finishedAt *time.Time
		if rv.StartedAt != "" {
			ts, err := parseRequiredRFC3339(rv.StartedAt)
			if err != nil {
				return nil, err
			}
			startedAt = &ts
		}
		if rv.FinishedAt != "" {
			ts, err := parseRequiredRFC3339(rv.FinishedAt)
			if err != nil {
				return nil, err
			}
			finishedAt = &ts
		}
		out = append(out, parsedReviewRound{
			rv:         rv,
			tel:        rec.Telemetry,
			createdAt:  createdAt,
			startedAt:  startedAt,
			finishedAt: finishedAt,
		})
	}
	return out, nil
}

func newReviewStateCounts() map[string]int {
	return map[string]int{
		string(domain.RequestReviewPending):     0,
		string(domain.RequestReviewRunning):     0,
		string(domain.RequestReviewPassed):      0,
		string(domain.RequestReviewFailed):      0,
		string(domain.RequestReviewDegraded):    0,
		string(domain.RequestReviewError):       0,
		string(domain.RequestReviewInterrupted): 0,
	}
}

func newReviewTelemetryStatusCounts() map[string]int {
	return map[string]int{
		string(domain.RequestReviewTelemetryComplete):    0,
		string(domain.RequestReviewTelemetryPartial):     0,
		string(domain.RequestReviewTelemetryUnavailable): 0,
		string(domain.RequestReviewTelemetryUnknown):     0,
	}
}

func reviewRoundOutcomeFields(rv domain.RequestReview) (gatePassed *bool, gatingCount *int, degraded *bool, sources *RequestReviewSourcesSummary) {
	if rv.State == domain.RequestReviewPassed || rv.State == domain.RequestReviewFailed || rv.State == domain.RequestReviewDegraded {
		gp := rv.GatePassed
		gc := rv.GatingCount
		gatePassed = &gp
		gatingCount = &gc
	}
	if rv.Sources != nil {
		degradedCount := len(rv.Sources.Degraded)
		sources = &RequestReviewSourcesSummary{
			Expected:      rv.Sources.Expected,
			Reported:      rv.Sources.Reported,
			DegradedCount: degradedCount,
		}
		d := rv.State == domain.RequestReviewDegraded || degradedCount > 0 || rv.Sources.Reported < rv.Sources.Expected
		degraded = &d
		return gatePassed, gatingCount, degraded, sources
	}
	if rv.State == domain.RequestReviewDegraded {
		d := true
		degraded = &d
	}
	return gatePassed, gatingCount, degraded, nil
}

func reviewRoundDurations(pr parsedReviewRound, asOf time.Time) (queueWaitMS int64, daemonDurationMS *int64) {
	switch {
	case pr.startedAt != nil:
		queueWaitMS = max(int64(0), pr.startedAt.Sub(pr.createdAt).Milliseconds())
	case pr.finishedAt != nil:
		queueWaitMS = max(int64(0), pr.finishedAt.Sub(pr.createdAt).Milliseconds())
	default:
		queueWaitMS = max(int64(0), asOf.Sub(pr.createdAt).Milliseconds())
	}
	// Interrupted rounds store reconciliation time in finished_at, never actual run end.
	if pr.rv.State == domain.RequestReviewInterrupted || pr.startedAt == nil {
		return queueWaitMS, nil
	}
	if pr.finishedAt != nil {
		ms := max(int64(0), pr.finishedAt.Sub(*pr.startedAt).Milliseconds())
		return queueWaitMS, &ms
	}
	if pr.rv.State == domain.RequestReviewRunning {
		ms := max(int64(0), asOf.Sub(*pr.startedAt).Milliseconds())
		return queueWaitMS, &ms
	}
	return queueWaitMS, nil
}

func formatOptTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

func buildReviewRoundsAndSummary(parsed []parsedReviewRound, asOf time.Time) ([]RequestReviewRoundMetrics, RequestReviewRevmuxSummary) {
	rounds := make([]RequestReviewRoundMetrics, 0, len(parsed))
	byState := newReviewStateCounts()
	byStatus := newReviewTelemetryStatusCounts()
	var activeRounds int
	var durAcc, tokAcc, daemonDurAcc revmuxCounterAcc

	for _, pr := range parsed {
		rv := pr.rv
		gatePassed, gatingCount, degraded, sources := reviewRoundOutcomeFields(rv)
		queueWaitMS, daemonDurMS := reviewRoundDurations(pr, asOf)
		var retryOf *string
		if rv.RetryOf != "" {
			r := rv.RetryOf
			retryOf = &r
		}
		var exitCode *int
		if rv.ExitCode != nil {
			ec := *rv.ExitCode
			exitCode = &ec
		}
		rounds = append(rounds, RequestReviewRoundMetrics{
			ReviewID:         rv.ID,
			CardID:           pr.cardID,
			ResultVersion:    pr.resultVersion,
			Round:            rv.Round,
			Cycle:            rv.Cycle,
			RevmuxTask:       rv.RevmuxTask,
			RevmuxRun:        rv.RevmuxRun,
			BaseRevision:     rv.BaseRevision,
			HeadRevision:     rv.HeadRevision,
			RetryOf:          retryOf,
			Profile:          rv.Profile,
			State:            rv.State,
			ExitCode:         exitCode,
			GatePassed:       gatePassed,
			GatingCount:      gatingCount,
			Degraded:         degraded,
			Sources:          sources,
			CreatedAt:        pr.createdAt.Format(time.RFC3339Nano),
			StartedAt:        formatOptTime(pr.startedAt),
			FinishedAt:       formatOptTime(pr.finishedAt),
			QueueWaitMS:      queueWaitMS,
			DaemonDurationMS: daemonDurMS,
			Revmux:           pr.tel,
		})
		byState[string(rv.State)]++
		byStatus[string(pr.tel.Status)]++
		if rv.State == domain.RequestReviewPending || rv.State == domain.RequestReviewRunning {
			activeRounds++
		}
		durAcc.add(pr.tel.DurationMS)
		tokAcc.add(pr.tel.Tokens)
		daemonDurAcc.add(daemonDurMS)
	}

	totalRounds := len(rounds)
	return rounds, RequestReviewRevmuxSummary{
		TotalRounds:       totalRounds,
		ActiveRounds:      activeRounds,
		ByState:           byState,
		ByTelemetryStatus: byStatus,
		DurationMS:        durAcc.result(totalRounds),
		Tokens:            tokAcc.result(totalRounds),
		DaemonDurationMS:  daemonDurAcc.result(totalRounds),
	}
}

type reviewIntervalRefs struct {
	round          *int
	reviewID       *string
	reviewIDs      []string
	afterRound     *int
	afterReviewID  *string
	beforeRound    *int
	beforeReviewID *string
}

func buildOneACPInterval(kind RequestReviewACPIntervalKind, from, to *time.Time, refs reviewIntervalRefs, turns []loadedTurn, asOf time.Time) RequestReviewACPInterval {
	iw := resolveWindow(MetricsPeriod{AsOf: asOf, From: from, To: to})
	return RequestReviewACPInterval{
		Kind:           kind,
		Window:         iw.wire(),
		Round:          refs.round,
		ReviewID:       refs.reviewID,
		ReviewIDs:      refs.reviewIDs,
		AfterRound:     refs.afterRound,
		AfterReviewID:  refs.afterReviewID,
		BeforeRound:    refs.beforeRound,
		BeforeReviewID: refs.beforeReviewID,
		Effort:         buildRoleEffort(turns, iw),
		Reliability:    buildReliability(turns, iw),
		Usage:          buildUsage(turns, iw),
	}
}

func reviewIntPtr(v int) *int {
	return &v
}

func reviewStrPtr(v string) *string {
	return &v
}

type mergedReviewSpan struct {
	hasExecution bool
	start        time.Time
	end          *time.Time // nil means open running interval through asOf
	reviewIDs    []string
	singleRound  *int
	singleID     *string
}

type rawReviewSpan struct {
	start time.Time
	end   *time.Time
	round int
	id    string
}

func mergeExecutionReviewSpans(rawExec []rawReviewSpan) []mergedReviewSpan {
	slices.SortStableFunc(rawExec, func(a, b rawReviewSpan) int {
		if c := a.start.Compare(b.start); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	merged := make([]mergedReviewSpan, 0, len(rawExec))
	for _, rs := range rawExec {
		if len(merged) > 0 {
			last := &merged[len(merged)-1]
			if last.end == nil || !rs.start.After(*last.end) {
				last.reviewIDs = append(last.reviewIDs, rs.id)
				last.singleRound = nil
				last.singleID = nil
				if rs.end == nil {
					last.end = nil
				} else if last.end != nil && rs.end.After(*last.end) {
					e := *rs.end
					last.end = &e
				}
				continue
			}
		}
		rCopy, idCopy := rs.round, rs.id
		merged = append(merged, mergedReviewSpan{
			hasExecution: true,
			start:        rs.start,
			end:          rs.end,
			reviewIDs:    []string{rs.id},
			singleRound:  &rCopy,
			singleID:     &idCopy,
		})
	}
	return merged
}

func timeInsideAnyExecutionSpan(t time.Time, execSpans []mergedReviewSpan) bool {
	for _, es := range execSpans {
		if !t.Before(es.start) && (es.end == nil || !t.After(*es.end)) {
			return true
		}
	}
	return false
}

func collectReviewExecutionSpans(parsed []parsedReviewRound) (spans []mergedReviewSpan, pending []parsedReviewRound) {
	var rawExec, rawPreflight []rawReviewSpan
	for _, pr := range parsed {
		switch {
		case pr.startedAt != nil:
			var endPtr *time.Time
			if pr.finishedAt != nil {
				e := *pr.finishedAt
				if e.Before(*pr.startedAt) {
					e = *pr.startedAt
				}
				endPtr = &e
			}
			rawExec = append(rawExec, rawReviewSpan{start: *pr.startedAt, end: endPtr, round: pr.rv.Round, id: pr.rv.ID})
		case pr.finishedAt != nil:
			e := *pr.finishedAt
			rawPreflight = append(rawPreflight, rawReviewSpan{start: e, end: &e, round: pr.rv.Round, id: pr.rv.ID})
		default:
			pending = append(pending, pr)
		}
	}
	execSpans := mergeExecutionReviewSpans(rawExec)
	spans = append(spans, execSpans...)
	slices.SortStableFunc(rawPreflight, func(a, b rawReviewSpan) int {
		if c := a.start.Compare(b.start); c != 0 {
			return c
		}
		return strings.Compare(a.id, b.id)
	})
	for _, pf := range rawPreflight {
		if timeInsideAnyExecutionSpan(pf.start, execSpans) {
			continue
		}
		if len(spans) > 0 && !spans[len(spans)-1].hasExecution && spans[len(spans)-1].start.Equal(pf.start) {
			last := &spans[len(spans)-1]
			last.reviewIDs = append(last.reviewIDs, pf.id)
			last.singleRound = nil
			last.singleID = nil
			continue
		}
		rCopy, idCopy := pf.round, pf.id
		spans = append(spans, mergedReviewSpan{
			hasExecution: false,
			start:        pf.start,
			end:          pf.end,
			reviewIDs:    []string{pf.id},
			singleRound:  &rCopy,
			singleID:     &idCopy,
		})
	}
	slices.SortStableFunc(spans, func(a, b mergedReviewSpan) int {
		return a.start.Compare(b.start)
	})
	return spans, pending
}

func leadingIntervalRefs(prev *mergedReviewSpan, next *mergedReviewSpan) reviewIntervalRefs {
	var refs reviewIntervalRefs
	if prev != nil && prev.singleRound != nil && prev.singleID != nil {
		refs.afterRound = reviewIntPtr(*prev.singleRound)
		refs.afterReviewID = reviewStrPtr(*prev.singleID)
	}
	if next != nil && next.singleRound != nil && next.singleID != nil {
		refs.beforeRound = reviewIntPtr(*next.singleRound)
		refs.beforeReviewID = reviewStrPtr(*next.singleID)
	}
	return refs
}

func buildReviewACPIntervals(parsed []parsedReviewRound, turns []loadedTurn, asOf time.Time) []RequestReviewACPInterval {
	if len(parsed) == 0 {
		return []RequestReviewACPInterval{
			buildOneACPInterval(ReviewIntervalBeforeFirstReview, nil, nil, reviewIntervalRefs{}, turns, asOf),
		}
	}
	spans, pending := collectReviewExecutionSpans(parsed)
	if len(spans) == 0 {
		var refs reviewIntervalRefs
		if len(pending) == 1 {
			refs.beforeRound = reviewIntPtr(pending[0].rv.Round)
			refs.beforeReviewID = reviewStrPtr(pending[0].rv.ID)
		}
		return []RequestReviewACPInterval{
			buildOneACPInterval(ReviewIntervalBeforeFirstReview, nil, nil, refs, turns, asOf),
		}
	}

	intervals := make([]RequestReviewACPInterval, 0, len(spans)*2+1)
	var cursor *time.Time
	var prevSpan *mergedReviewSpan
	emittedOpen := false

	for i := range spans {
		sp := spans[i]
		segStart := sp.start
		if cursor != nil && segStart.Before(*cursor) {
			segStart = *cursor
		}
		kind := ReviewIntervalBetweenReviews
		if prevSpan == nil {
			kind = ReviewIntervalBeforeFirstReview
		}
		intervals = append(intervals, buildOneACPInterval(
			kind, cursor, &segStart, leadingIntervalRefs(prevSpan, &sp), turns, asOf,
		))
		if !sp.hasExecution {
			endCopy := segStart
			cursor = &endCopy
			prevCopy := sp
			prevSpan = &prevCopy
			continue
		}
		duringRefs := reviewIntervalRefs{reviewIDs: slices.Clone(sp.reviewIDs)}
		if len(sp.reviewIDs) == 1 && sp.singleRound != nil && sp.singleID != nil {
			duringRefs.round = reviewIntPtr(*sp.singleRound)
			duringRefs.reviewID = reviewStrPtr(*sp.singleID)
		}
		if sp.end == nil {
			intervals = append(intervals, buildOneACPInterval(
				ReviewIntervalDuringReview, &segStart, nil, duringRefs, turns, asOf,
			))
			emittedOpen = true
			break
		}
		segEnd := *sp.end
		if segEnd.Before(segStart) {
			segEnd = segStart
		}
		intervals = append(intervals, buildOneACPInterval(
			ReviewIntervalDuringReview, &segStart, &segEnd, duringRefs, turns, asOf,
		))
		endCopy := segEnd
		cursor = &endCopy
		prevCopy := sp
		prevSpan = &prevCopy
	}

	if !emittedOpen && prevSpan != nil {
		var trailingRefs reviewIntervalRefs
		if prevSpan.singleRound != nil && prevSpan.singleID != nil {
			trailingRefs.afterRound = reviewIntPtr(*prevSpan.singleRound)
			trailingRefs.afterReviewID = reviewStrPtr(*prevSpan.singleID)
		}
		kind := ReviewIntervalAfterLastReview
		if len(pending) > 0 {
			kind = ReviewIntervalBetweenReviews
			if len(pending) == 1 {
				trailingRefs.beforeRound = reviewIntPtr(pending[0].rv.Round)
				trailingRefs.beforeReviewID = reviewStrPtr(pending[0].rv.ID)
			}
		}
		intervals = append(intervals, buildOneACPInterval(kind, cursor, nil, trailingRefs, turns, asOf))
	}
	return intervals
}

// RequestReviewsMetrics computes a single-snapshot report combining per-round
// revmux review telemetry with non-overlapping [from, to) ACP effort,
// reliability, and reported usage intervals for one work request.
func (s *Store) RequestReviewsMetrics(ctx context.Context, q RequestReviewsMetricsQuery) (RequestReviewsMetricsReport, error) {
	if !observerUUID(q.RequestID) {
		return RequestReviewsMetricsReport{}, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	req, reviewRequired, err := loadRequestForReviewMetricsTx(ctx, tx, q.RequestID)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	reviews, err := loadRequestReviewsForMetricsTx(ctx, tx, q.RequestID)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	records, err := loadRequestReviewMetricsTx(ctx, tx, q.RequestID)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	cardParsed, err := loadCardReviewsForMetricsTx(ctx, tx, q.RequestID)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	turns, err := loadTurnsForScope(ctx, tx, "", q.RequestID)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	parsed, err := pairReviewsWithMetrics(reviews, records)
	if err != nil {
		return RequestReviewsMetricsReport{}, err
	}
	parsed = append(parsed, cardParsed...)
	slices.SortStableFunc(parsed, compareParsedReviewRounds)

	// Resolve default as_of after tx acquires SQLite and pins its read snapshot.
	w := resolveWindow(MetricsPeriod{AsOf: q.AsOf})
	rounds, revmuxSummary := buildReviewRoundsAndSummary(parsed, w.asOf)
	acpTotals := RequestReviewACPTotals{
		Effort:      buildRoleEffort(turns, w),
		Reliability: buildReliability(turns, w),
		Usage:       buildUsage(turns, w),
	}
	acpIntervals := buildReviewACPIntervals(parsed, turns, w.asOf)

	return RequestReviewsMetricsReport{
		ProjectID:      req.ProjectID,
		RequestID:      req.ID,
		RequestState:   req.State,
		ReviewRequired: reviewRequired,
		Window:         w.wire(),
		Revmux:         revmuxSummary,
		Rounds:         rounds,
		ACP: RequestReviewACPSummary{
			Totals:    acpTotals,
			Intervals: acpIntervals,
		},
	}, nil
}
