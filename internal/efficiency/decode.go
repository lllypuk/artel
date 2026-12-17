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
	if effort := jsonObject(fields, "effort"); !effortStatesDurations(effort) && out.Usage.ACPTurns > 0 {
		// Only the count of unknown durations is added. What the section
		// does state, claimed turns or setup time, is kept.
		out.Effort.UnknownDurationTurns = intPtr(out.Usage.ACPTurns)
	}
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

// effortStatesDurations reports whether a saved effort says anything about
// the duration of the turns: a total, or how many durations are unknown.
func effortStatesDurations(effort map[string]json.RawMessage) bool {
	return jsonIntPresent(effort, "total_ms") || jsonIntPresent(effort, "unknown_duration_turns")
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
		if jsonObject(fields, c.name) == nil {
			*c.counter = UsageCounter{MissingTurns: u.ACPTurns, TotalTurns: u.ACPTurns}
			continue
		}
		c.counter.reconcileTurns(u.ACPTurns)
	}
	u.reconcileCost(fields)
}

// reconcileTurns makes a saved counter agree with itself and with the turns
// of its usage: every turn is either reported or missing, and the denominator
// is the largest number of turns any field claims. A turn that produced no
// value is not a reported turn. A counter that was reported on every turn
// gains no missing turns when only its total_turns was left out.
func (c *UsageCounter) reconcileTurns(turns int) {
	if c.CoverageUnknown {
		return
	}
	reported := c.ReportedTurns
	if c.Total == nil && !c.Overflow {
		reported = 0
	}
	denominator := max(turns, c.TotalTurns, c.ReportedTurns+c.MissingTurns)
	c.ReportedTurns = reported
	c.MissingTurns = denominator - reported
	c.TotalTurns = denominator
}

// reconcileCost applies the rule of reconcileTurns to the cost of a usage. A
// currency amount proves a reported turn even when the summary row of the
// cost does not count it.
func (u *UsageMetrics) reconcileCost(fields map[string]json.RawMessage) {
	if jsonObject(fields, "cost") == nil {
		u.Cost = UsageCostSummary{ByCurrency: []CurrencyCost{}, MissingTurns: u.ACPTurns, TotalTurns: u.ACPTurns}
		return
	}
	reported := u.Cost.ReportedTurns
	for _, entry := range u.Cost.ByCurrency {
		if (entry.Total != nil || entry.Overflow) && entry.ReportedTurns > reported {
			reported = entry.ReportedTurns
		}
	}
	denominator := max(u.ACPTurns, u.Cost.TotalTurns, u.Cost.ReportedTurns+u.Cost.MissingTurns, reported)
	u.Cost.ReportedTurns = reported
	u.Cost.MissingTurns = denominator - reported
	u.Cost.TotalTurns = denominator
}
