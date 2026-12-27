package store

import (
	"slices"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

var activeCardStages = []string{
	"planned",
	"development",
	"review",
	"testing",
	"pull_request",
	"release",
}

type timeInterval struct {
	start time.Time
	end   time.Time
}

type resolvedWindow struct {
	asOf      time.Time
	from      *time.Time
	to        *time.Time
	endAt     time.Time
	strictEnd bool
}

func validatePeriodBounds(p MetricsPeriod) error {
	if p.From != nil && p.To != nil && !p.To.After(*p.From) {
		return domain.Invalid("period end must be after start")
	}
	return nil
}

func resolveWindow(p MetricsPeriod) resolvedWindow {
	asOf := p.AsOf
	if asOf.IsZero() {
		asOf = time.Now().UTC()
	} else {
		asOf = asOf.UTC()
	}
	var from, to *time.Time
	if p.From != nil {
		t := p.From.UTC()
		from = &t
	}
	if p.To != nil {
		t := p.To.UTC()
		to = &t
	}
	w := resolvedWindow{asOf: asOf, from: from, to: to, endAt: asOf}
	if to != nil && !to.After(asOf) {
		w.endAt = *to
		w.strictEnd = true
	}
	return w
}

func (w resolvedWindow) wire() MetricsWindow {
	out := MetricsWindow{AsOf: w.asOf.Format(time.RFC3339Nano)}
	if w.from != nil {
		s := w.from.Format(time.RFC3339Nano)
		out.From = &s
	}
	if w.to != nil {
		s := w.to.Format(time.RFC3339Nano)
		out.To = &s
	}
	return out
}

func (w resolvedWindow) containsTime(ts time.Time) bool {
	if w.from != nil && ts.Before(*w.from) {
		return false
	}
	if w.strictEnd {
		return ts.Before(w.endAt)
	}
	return !ts.After(w.endAt)
}

func (w resolvedWindow) beforeEnd(ts time.Time) bool {
	if w.strictEnd {
		return ts.Before(w.endAt)
	}
	return !ts.After(w.endAt)
}

func (w resolvedWindow) startsAtOrAfter(ts *time.Time) bool {
	return ts != nil && w.from != nil && !w.from.Before(*ts)
}

func (w resolvedWindow) requestInBacklog(createdAt time.Time, completedAt *time.Time) bool {
	if w.strictEnd {
		if !createdAt.Before(w.endAt) {
			return false
		}
		return completedAt == nil || !completedAt.Before(w.endAt)
	}
	if createdAt.After(w.endAt) {
		return false
	}
	return completedAt == nil || completedAt.After(w.endAt)
}

func clipInterval(iv timeInterval, w resolvedWindow) (timeInterval, bool) {
	start, end := iv.start, iv.end
	if end.After(w.endAt) {
		end = w.endAt
	}
	if w.from != nil && start.Before(*w.from) {
		start = *w.from
	}
	if !end.After(start) {
		return timeInterval{}, false
	}
	return timeInterval{start: start, end: end}, true
}

func clipIntervals(in []timeInterval, w resolvedWindow) []timeInterval {
	var out []timeInterval
	for _, iv := range in {
		if clipped, ok := clipInterval(iv, w); ok {
			out = append(out, clipped)
		}
	}
	return out
}

func intervalOverlapsWindow(iv timeInterval, w resolvedWindow) bool {
	if _, ok := clipInterval(iv, w); ok {
		return true
	}
	if iv.start.Equal(iv.end) {
		return w.containsTime(iv.start)
	}
	return false
}

func mergeIntervals(in []timeInterval) []timeInterval {
	var valid []timeInterval
	for _, iv := range in {
		if iv.end.After(iv.start) {
			valid = append(valid, iv)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	slices.SortFunc(valid, func(a, b timeInterval) int {
		if a.start.Before(b.start) {
			return -1
		}
		if a.start.After(b.start) {
			return 1
		}
		if a.end.Before(b.end) {
			return -1
		}
		if a.end.After(b.end) {
			return 1
		}
		return 0
	})
	merged := []timeInterval{valid[0]}
	for _, cur := range valid[1:] {
		last := &merged[len(merged)-1]
		if !cur.start.After(last.end) {
			if cur.end.After(last.end) {
				last.end = cur.end
			}
			continue
		}
		merged = append(merged, cur)
	}
	return merged
}

func unionDurationMS(in []timeInterval) int64 {
	var total time.Duration
	for _, iv := range mergeIntervals(in) {
		total += iv.end.Sub(iv.start)
	}
	return max(int64(0), total.Milliseconds())
}

func sumIntervalsMS(in []timeInterval) int64 {
	var total time.Duration
	for _, iv := range in {
		if iv.end.After(iv.start) {
			total += iv.end.Sub(iv.start)
		}
	}
	return max(int64(0), total.Milliseconds())
}

func subtractIntervals(a, b []timeInterval) []timeInterval {
	ma := mergeIntervals(a)
	mb := mergeIntervals(b)
	if len(ma) == 0 || len(mb) == 0 {
		return ma
	}
	var out []timeInterval
	for _, cur := range ma {
		pos := cur.start
		for _, cut := range mb {
			if !cut.end.After(pos) {
				continue
			}
			if !cut.start.Before(cur.end) {
				break
			}
			if cut.start.After(pos) {
				out = append(out, timeInterval{start: pos, end: cut.start})
			}
			if cut.end.After(pos) {
				pos = cut.end
			}
			if !pos.Before(cur.end) {
				break
			}
		}
		if pos.Before(cur.end) {
			out = append(out, timeInterval{start: pos, end: cur.end})
		}
	}
	return out
}

type durationAccumulator struct {
	totalCount   int
	knownCount   int
	unknownCount int
	sumMS        int64
	minMS        int64
	maxMS        int64
}

func (d *durationAccumulator) addKnown(ms int64) {
	ms = max(int64(0), ms)
	d.totalCount++
	if d.knownCount == 0 {
		d.minMS = ms
		d.maxMS = ms
	} else {
		d.minMS = min(d.minMS, ms)
		d.maxMS = max(d.maxMS, ms)
	}
	d.knownCount++
	d.sumMS += ms
}

func (d *durationAccumulator) addUnknown() {
	d.totalCount++
	d.unknownCount++
}

func (d durationAccumulator) summary() DurationSummary {
	out := DurationSummary{
		TotalCount:   d.totalCount,
		KnownCount:   d.knownCount,
		UnknownCount: d.unknownCount,
	}
	if d.knownCount > 0 {
		sum := d.sumMS
		avg := float64(d.sumMS) / float64(d.knownCount)
		minVal := d.minMS
		maxVal := d.maxMS
		out.TotalMS = &sum
		out.AvgMS = &avg
		out.MinMS = &minVal
		out.MaxMS = &maxVal
	}
	return out
}

type cardTimeline struct {
	card                 loadedCard
	protocolVersion      string
	transitions          []loadedTransition
	stages               map[string][]timeInterval
	unknownStartStage    string
	unknownStartEnd      time.Time // zero if no upper bound (0 transitions, open until asOf)
	unknownStartBounded  bool
	doneIntervals        []timeInterval
	depReadyIntervals    []timeInterval
	depReadyUnknownTime  bool
	completedAt          *time.Time
	completedUnknownTime bool
	externalClosedAt     *time.Time
}

func appendContiguousInterval(dst []timeInterval, iv timeInterval) []timeInterval {
	if len(dst) > 0 && dst[len(dst)-1].end.Equal(iv.start) {
		if iv.end.After(dst[len(dst)-1].end) {
			dst[len(dst)-1].end = iv.end
		}
		return dst
	}
	return append(dst, iv)
}

func reviewFlowTransitionAccepted(prevAccepted bool, tr loadedTransition) bool {
	switch tr.Action {
	case domain.CardTransitionActionAccept:
		return true
	case domain.CardTransitionActionRework,
		domain.CardTransitionActionDependencyInvalidated,
		domain.CardTransitionActionSubmit,
		domain.CardTransitionActionResubmit,
		domain.CardTransitionActionStart,
		domain.CardTransitionActionApproveConsultation:
		return false
	case domain.CardTransitionActionStageAdvance:
		return prevAccepted
	case domain.CardTransitionActionCloseDone:
		return true
	default:
		return tr.To == "done"
	}
}

func (tl cardTimeline) dependencyAvailableIntervals() ([]timeInterval, bool) {
	if tl.protocolVersion == domain.RequestProtocolReviewFlow {
		return tl.depReadyIntervals, tl.depReadyUnknownTime
	}
	return tl.doneIntervals, tl.completedUnknownTime
}

func (tl cardTimeline) currentDepAvailableSince() *time.Time {
	if tl.protocolVersion == domain.RequestProtocolReviewFlow {
		if tl.depReadyUnknownTime || len(tl.depReadyIntervals) == 0 {
			return nil
		}
		t := tl.depReadyIntervals[len(tl.depReadyIntervals)-1].start
		return &t
	}
	return tl.completedAt
}

func buildCardTimeline(card loadedCard, protocolVersion string, transitions []loadedTransition, asOf time.Time) cardTimeline {
	tl := cardTimeline{
		card:            card,
		protocolVersion: protocolVersion,
		transitions:     transitions,
		stages:          make(map[string][]timeInterval),
	}
	if len(transitions) == 0 {
		if card.State == "done" {
			tl.completedUnknownTime = true
			tl.depReadyUnknownTime = true
			return tl
		}
		if protocolVersion == domain.RequestProtocolReviewFlow && card.toDomainCard().HasValidAcceptance() {
			tl.depReadyUnknownTime = true
		}
		if card.CreatedAt != nil {
			if !asOf.Before(*card.CreatedAt) {
				tl.stages[card.State] = append(tl.stages[card.State], timeInterval{start: *card.CreatedAt, end: asOf})
			}
		} else {
			tl.unknownStartStage = card.State
		}
		return tl
	}
	addInitialStage(&tl, card, transitions[0])
	addTransitionSegments(&tl, card, protocolVersion, transitions, asOf)
	return tl
}

func addInitialStage(tl *cardTimeline, card loadedCard, first loadedTransition) {
	if card.CreatedAt == nil {
		tl.unknownStartStage = first.From
		tl.unknownStartEnd = first.CreatedAt
		tl.unknownStartBounded = true
		return
	}
	end := first.CreatedAt
	if end.Before(*card.CreatedAt) {
		end = *card.CreatedAt
	}
	if first.From == "done" {
		tl.doneIntervals = appendContiguousInterval(tl.doneIntervals, timeInterval{start: *card.CreatedAt, end: end})
		return
	}
	tl.stages[first.From] = appendContiguousInterval(tl.stages[first.From], timeInterval{start: *card.CreatedAt, end: end})
}

func addTransitionSegments(tl *cardTimeline, card loadedCard, protocolVersion string, transitions []loadedTransition, asOf time.Time) {
	accepted := false
	for i, tr := range transitions {
		segStart := tr.CreatedAt
		segEnd := asOf
		if i+1 < len(transitions) {
			segEnd = transitions[i+1].CreatedAt
		}
		if segEnd.Before(segStart) {
			segEnd = segStart
		}
		if protocolVersion == domain.RequestProtocolReviewFlow {
			accepted = reviewFlowTransitionAccepted(accepted, tr)
			if accepted {
				tl.depReadyIntervals = appendContiguousInterval(tl.depReadyIntervals, timeInterval{start: segStart, end: segEnd})
			}
		}
		if tr.To == "done" {
			tl.doneIntervals = appendContiguousInterval(tl.doneIntervals, timeInterval{start: segStart, end: segEnd})
			if i == len(transitions)-1 && card.State == "done" {
				t := segStart
				tl.completedAt = &t
			}
			continue
		}
		tl.stages[tr.To] = appendContiguousInterval(tl.stages[tr.To], timeInterval{start: segStart, end: segEnd})
	}
	if card.State == "done" && tl.completedAt == nil {
		tl.completedUnknownTime = true
	}
	if protocolVersion == domain.RequestProtocolReviewFlow && (card.State == "done" || card.toDomainCard().HasValidAcceptance()) && !accepted {
		tl.depReadyUnknownTime = true
	}
}

func (tl cardTimeline) hasUnknownStageInWindow(stage string, w resolvedWindow) bool {
	if tl.unknownStartStage == "" || tl.unknownStartStage != stage || w.startsAtOrAfter(tl.externalClosedAt) {
		return false
	}
	if w.from != nil && (w.from.After(w.endAt) || (w.strictEnd && !w.from.Before(w.endAt))) {
		return false
	}
	if !tl.unknownStartBounded {
		return w.from == nil || !w.endAt.Before(*w.from)
	}
	return w.from == nil || tl.unknownStartEnd.After(*w.from)
}

func (tl cardTimeline) stateAtEnd(w resolvedWindow) (stage string, exists, known bool, completedAt *time.Time) {
	if tl.card.CreatedAt != nil {
		if !w.beforeEnd(*tl.card.CreatedAt) {
			return "", false, true, nil
		}
		cur := tl.card.State
		if len(tl.transitions) > 0 {
			cur = tl.transitions[0].From
		}
		var doneStart *time.Time
		for _, tr := range tl.transitions {
			if !w.beforeEnd(tr.CreatedAt) {
				break
			}
			doneStart = updateDoneStart(cur, doneStart, tr)
			cur = tr.To
		}
		return cur, true, true, doneStart
	}
	var seenBefore bool
	var cur string
	var doneStart *time.Time
	for _, tr := range tl.transitions {
		if !w.beforeEnd(tr.CreatedAt) {
			if seenBefore {
				return cur, true, true, doneStart
			}
			return "", false, false, nil
		}
		if !seenBefore {
			cur = tr.From
		}
		doneStart = updateDoneStart(cur, doneStart, tr)
		seenBefore = true
		cur = tr.To
	}
	if seenBefore {
		return cur, true, true, doneStart
	}
	if !w.strictEnd {
		return tl.card.State, true, true, nil
	}
	return "", false, false, nil
}

func updateDoneStart(prevStage string, doneStart *time.Time, tr loadedTransition) *time.Time {
	if tr.To != "done" {
		return nil
	}
	if prevStage == "done" {
		return doneStart
	}
	t := tr.CreatedAt
	return &t
}

func (tl cardTimeline) stageAtBacklog(w resolvedWindow) (stage string, exists, known bool) {
	if tl.externalClosedAt != nil && w.beforeEnd(*tl.externalClosedAt) {
		return "", false, true
	}
	stage, exists, known, _ = tl.stateAtEnd(w)
	return stage, exists, known
}
