package efficiency

import (
	"bytes"
	"encoding/json"
	"strings"
)

// UnmarshalJSON keeps strict decoding and records which result fields the
// saved report carries. A field the report leaves out decodes to a zero value;
// without the record that zero would pass for a measurement.
func (r *RequestMetricsReport) UnmarshalJSON(data []byte) error {
	type plain RequestMetricsReport
	decoded, err := decodeStrictJSON[plain](data)
	if err != nil {
		return err
	}
	fields, err := jsonObjectFields(data)
	if err != nil {
		return err
	}
	*r = RequestMetricsReport(decoded)
	r.Present = requestPresence(fields)
	return nil
}

// UnmarshalJSON keeps strict decoding and reconciles every counter and the
// cost with the turns of the usage. A counter the saved report leaves out is
// missing on every turn. Decoded as it is, it adds nothing to a merged
// coverage, and a group reported on some of its turns would look complete.
func (u *UsageMetrics) UnmarshalJSON(data []byte) error {
	type plain UsageMetrics
	decoded, err := decodeStrictJSON[plain](data)
	if err != nil {
		return err
	}
	fields, err := jsonObjectFields(data)
	if err != nil {
		return err
	}
	out := UsageMetrics(decoded)
	out.coverUnreportedCounters(fields)
	*u = out
	return nil
}

// UnmarshalJSON keeps strict decoding and marks what a saved group leaves
// out. An effort section that states no duration leaves the duration of each
// of its turns unknown. The block and failure counters of its own turns count
// as exported only when the report carries them for every turn of the group.
func (g *AgentGroupStats) UnmarshalJSON(data []byte) error {
	type plain AgentGroupStats
	decoded, err := decodeStrictJSON[plain](data)
	if err != nil {
		return err
	}
	fields, err := jsonObjectFields(data)
	if err != nil {
		return err
	}
	out := AgentGroupStats(decoded)
	out.Effort.reconcileGroupDurations(out.Usage.ACPTurns)
	out.ReliabilityExported = reliabilityExported(jsonObject(fields, "reliability"), int64(out.Usage.ACPTurns))
	*g = out
	return nil
}

func jsonObjectFields(data []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

// jsonObject returns the fields of an optional nested object, or nil when the
// object is absent, null or not an object.
func jsonObject(fields map[string]json.RawMessage, name string) map[string]json.RawMessage {
	raw, ok := fields[name]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(trimmed, &object) != nil {
		return nil
	}
	return object
}

// jsonFieldPresent reports whether an object carries a field that is not
// null. A missing object carries nothing.
func jsonFieldPresent(fields map[string]json.RawMessage, name string) bool {
	raw, ok := fields[name]
	return ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// jsonInt returns a field that is a JSON integer. A missing or null field is
// not one: its zero value is no measurement.
func jsonInt(fields map[string]json.RawMessage, name string) (int64, bool) {
	if !jsonFieldPresent(fields, name) {
		return 0, false
	}
	var value int64
	if json.Unmarshal(fields[name], &value) != nil {
		return 0, false
	}
	return value, true
}

func jsonIntPresent(fields map[string]json.RawMessage, name string) bool {
	_, ok := jsonInt(fields, name)
	return ok
}

func jsonIntsAllPresent(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if !jsonIntPresent(fields, name) {
			return false
		}
	}
	return true
}

// reconcileGroupDurations counts turns without total_ms as unmeasured, even
// if the export included counts. Usage and effort can describe the same
// turns; take the largest count, not their sum. Overlapping turns may include
// turns claimed outside the window. Keep setup and prompt data independent.
func (e *EffortMetric) reconcileGroupDurations(turns int) {
	turns = max(turns, e.ClaimedTurns, intPtrVal(e.OverlappingTurns))
	known, unknown := intPtrVal(e.KnownDurationTurns), intPtrVal(e.UnknownDurationTurns)
	if e.TotalMS != nil {
		// Milliseconds alone do not tell us how many turns were measured.
		if e.KnownDurationTurns != nil && known >= 0 && turns-known > unknown {
			e.UnknownDurationTurns = intPtr(turns - known)
			e.DurationIncomplete = true
		}
		return
	}
	if turns = max(turns, known+unknown); turns > 0 {
		if e.KnownDurationTurns != nil {
			e.KnownDurationTurns = intPtr(0)
		}
		e.UnknownDurationTurns = intPtr(turns)
	}
}

// requestPresence records the result fields of one request report that the
// model outcomes are read from.
func requestPresence(fields map[string]json.RawMessage) RequestPresence {
	var present RequestPresence
	if flow := jsonObject(fields, "flow"); flow != nil {
		var state string
		raw, ok := flow["state"]
		present.State = ok && json.Unmarshal(raw, &state) == nil && !isUnknownState(state)
	}
	if counts := jsonObject(jsonObject(fields, "live"), "counts"); counts != nil {
		present.BlockedCount = jsonIntPresent(counts, "blocked_requests")
	}
	if autonomy := jsonObject(fields, "autonomy"); autonomy != nil {
		present.OwnerHelp = jsonIntsAllPresent(autonomy, "owner_decisions_answered", "owner_messages", "confirmed_operational_recoveries")
	}
	turns, _ := jsonInt(jsonObject(fields, "usage"), "acp_turns")
	present.Reliability = reliabilityExported(jsonObject(fields, "reliability"), turns)
	return present
}

// isUnknownState reports a saved state that says nothing, such as the
// unknown_state of a legacy row. It is exported and still no measurement.
func isUnknownState(state string) bool {
	trimmed := strings.TrimSpace(state)
	return trimmed == "" || strings.EqualFold(trimmed, "unknown") || strings.EqualFold(trimmed, "unknown_state")
}

// reliabilityExported reports whether a saved reliability carries the block
// and failure counters and accounts for every turn of its usage. The daemon
// feeds reliability and usage from the same turns, so a total_turns that is
// missing or smaller leaves the other turns without a measurement.
func reliabilityExported(reliability map[string]json.RawMessage, turns int64) bool {
	if reliability == nil || !jsonIntsAllPresent(reliability, "blocked_turns", "failed_starts", "stalled_turns", "timeouts", "interruptions") {
		return false
	}
	total, ok := jsonInt(reliability, "total_turns")
	return ok && total == turns
}

// coverUnreportedCounters gives every counter and the cost the turns of the
// usage as denominator. A counter the report leaves out is missing on each
// of those turns; one it carries is made to agree with itself.
func (u *UsageMetrics) coverUnreportedCounters(fields map[string]json.RawMessage) {
	counters := []struct {
		name    string
		counter *UsageCounter
	}{
		{"model_calls", &u.ModelCalls},
		{"input_tokens", &u.InputTokens},
		{"output_tokens", &u.OutputTokens},
		{"cached_read_tokens", &u.CachedReadTokens},
		{"cached_write_tokens", &u.CachedWriteTokens},
		{"thought_tokens", &u.ThoughtTokens},
		{"total_tokens", &u.TotalTokens},
	}
	for _, c := range counters {
		object := jsonObject(fields, c.name)
		if object == nil {
			*c.counter = UsageCounter{MissingTurns: u.ACPTurns, TotalTurns: u.ACPTurns}
			continue
		}
		c.counter.reconcileTurns(u.ACPTurns, statedCounts(object))
	}
	u.reconcileCost(jsonObject(fields, "cost"))
}

// counterStated says which count fields a saved row states. A field the
// report left out is not a zero.
type counterStated struct {
	reported, missing, total bool
}

func statedCounts(object map[string]json.RawMessage) counterStated {
	return counterStated{
		reported: jsonFieldPresent(object, "reported_turns"),
		missing:  jsonFieldPresent(object, "missing_turns"),
		total:    jsonFieldPresent(object, "total_turns"),
	}
}

// restoreReported derives the count of turns that reported a value from the
// counts the report states explicitly: total_turns minus missing_turns. It
// reports false when those two do not agree or leave no turn for the value,
// so a stated zero of missing turns stays at zero. It is called only where a
// value is stated.
func restoreReported(totalTurns, missingTurns int) (int, bool) {
	if missingTurns < 0 || missingTurns >= totalTurns {
		return 0, false
	}
	return totalTurns - missingTurns, true
}

// reconcileTurns makes a saved counter agree with itself and with the turns
// of its usage: every turn is either reported or missing, and the denominator
// is the largest number of turns any field claims. A turn that produced no
// value is not a reported turn. A counter that was reported on every turn
// gains no missing turns when only its total_turns was left out. Where a
// value is stated but the count of turns that reported it is not, the count
// is taken from total_turns and missing_turns when the report states both;
// otherwise the coverage is unknown. A stated value with a reported count
// of zero is inconsistent, not evidence that some other turn reported it.
func (c *UsageCounter) reconcileTurns(turns int, stated counterStated) {
	if c.CoverageUnknown {
		return
	}
	reported, missing := c.ReportedTurns, c.MissingTurns
	switch {
	case c.Total == nil && !c.Overflow:
		reported = 0
	case !stated.reported:
		if !stated.total || !stated.missing {
			c.markCoverageUnknown(turns)
			return
		}
		var ok bool
		if reported, ok = restoreReported(c.TotalTurns, c.MissingTurns); !ok {
			c.markCoverageUnknown(turns)
			return
		}
	case reported <= 0:
		c.markCoverageUnknown(turns)
		return
	}
	denominator := max(turns, c.TotalTurns, reported+missing)
	c.ReportedTurns = reported
	c.MissingTurns = denominator - reported
	c.TotalTurns = denominator
}

// markCoverageUnknown preserves an explicit missing count as a lower bound
// if at least one turn could still have supplied the stated value.
func (c *UsageCounter) markCoverageUnknown(turns int) {
	c.CoverageUnknown = true
	c.TotalTurns = max(turns, c.TotalTurns)
	c.ReportedTurns = 0
	if c.MissingTurns < 0 || c.MissingTurns >= c.TotalTurns {
		c.MissingTurns = 0
	}
}

// reconcileCost aligns the cost summary with the usage. A turn in a saved
// report contributes to at most one currency, so the sum of countable rows
// is a lower bound on coverage even if the cost summary omits its count.
func (u *UsageMetrics) reconcileCost(object map[string]json.RawMessage) {
	if object == nil {
		u.Cost = UsageCostSummary{ByCurrency: []CurrencyCost{}, MissingTurns: u.ACPTurns, TotalTurns: u.ACPTurns}
		return
	}
	currencyTurns := 0
	hasCurrencyValue := false
	for _, entry := range u.Cost.ByCurrency {
		if entry.Total != nil || entry.Overflow {
			hasCurrencyValue = true
			currencyTurns += max(0, entry.ReportedTurns)
		}
	}
	reported := max(u.Cost.ReportedTurns, currencyTurns)
	if stated := statedCounts(object); hasCurrencyValue && !stated.reported && stated.total && stated.missing {
		if restored, ok := restoreReported(u.Cost.TotalTurns, u.Cost.MissingTurns); ok {
			reported = max(reported, restored)
		}
	}
	if hasCurrencyValue && reported > currencyTurns {
		u.Cost.restoreCurrencyTurns(object["by_currency"], reported-currencyTurns)
	}
	denominator := max(u.ACPTurns, u.Cost.TotalTurns, u.Cost.ReportedTurns+u.Cost.MissingTurns, reported)
	u.Cost.ReportedTurns = reported
	u.Cost.MissingTurns = denominator - reported
	u.Cost.TotalTurns = denominator
}

// Only one missing row count can be inferred from the summary. Never split
// a remainder across currencies or overwrite an explicitly reported zero.
func (c *UsageCostSummary) restoreCurrencyTurns(raw json.RawMessage, remaining int) {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || len(rows) != len(c.ByCurrency) {
		return
	}
	missing := -1
	for i, entry := range c.ByCurrency {
		if (entry.Total == nil && !entry.Overflow) || jsonIntPresent(rows[i], "reported_turns") {
			continue
		}
		if missing >= 0 {
			return
		}
		missing = i
	}
	if missing >= 0 {
		c.ByCurrency[missing].ReportedTurns = remaining
	}
}
