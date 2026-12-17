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

// UnmarshalJSON keeps strict decoding and gives every counter the turns of
// its usage as denominator. A counter the saved report leaves out is missing
// on every turn. Decoded as it is, it adds nothing to a merged coverage, and
// a group reported on some of its turns would look complete.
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
// as exported only when the report carries them.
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
		out.Effort = EffortMetric{UnknownDurationTurns: intPtr(out.Usage.ACPTurns)}
	}
	if reliability := jsonObject(fields, "reliability"); reliability != nil {
		out.ReliabilityExported = jsonIntsAllPresent(reliability, "blocked_turns", "failed_starts", "stalled_turns", "timeouts", "interruptions")
	}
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

// jsonIntPresent reports whether a field is a JSON integer. A missing or null
// field is not: its zero value is no measurement.
func jsonIntPresent(fields map[string]json.RawMessage, name string) bool {
	if !jsonFieldPresent(fields, name) {
		return false
	}
	var value int64
	return json.Unmarshal(fields[name], &value) == nil
}

// effortStatesDurations reports whether a saved effort says anything about
// the duration of the turns: a total, or how many durations are unknown.
func effortStatesDurations(effort map[string]json.RawMessage) bool {
	return jsonIntPresent(effort, "total_ms") || jsonIntPresent(effort, "unknown_duration_turns")
}

func jsonIntsAllPresent(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if !jsonIntPresent(fields, name) {
			return false
		}
	}
	return true
}

// requestPresence records the result fields of one request report that the
// model outcomes are read from.
func requestPresence(fields map[string]json.RawMessage) RequestPresence {
	var present RequestPresence
	if flow := jsonObject(fields, "flow"); flow != nil {
		var state string
		raw, ok := flow["state"]
		present.State = ok && json.Unmarshal(raw, &state) == nil && strings.TrimSpace(state) != ""
	}
	if counts := jsonObject(jsonObject(fields, "live"), "counts"); counts != nil {
		present.BlockedCount = jsonIntPresent(counts, "blocked_requests")
	}
	if autonomy := jsonObject(fields, "autonomy"); autonomy != nil {
		present.OwnerHelp = jsonIntsAllPresent(autonomy, "owner_decisions_answered", "owner_messages", "confirmed_operational_recoveries")
	}
	if reliability := jsonObject(fields, "reliability"); reliability != nil {
		present.Reliability = jsonIntsAllPresent(reliability, "blocked_turns", "failed_starts", "stalled_turns", "timeouts", "interruptions")
	}
	return present
}

// coverUnreportedCounters gives every counter the turns of the usage as its
// denominator, counting as missing each turn the report has no row of it for.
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
		c.counter.addTurnGap(u.ACPTurns)
	}
	if jsonObject(fields, "cost") == nil {
		u.Cost = UsageCostSummary{ByCurrency: []CurrencyCost{}, MissingTurns: u.ACPTurns, TotalTurns: u.ACPTurns}
		return
	}
	if gap := u.ACPTurns - u.Cost.TotalTurns; gap > 0 {
		u.Cost.MissingTurns += gap
		u.Cost.TotalTurns += gap
	}
}

// addTurnGap counts as missing the turns of the usage that the counter has
// no row of coverage for.
func (c *UsageCounter) addTurnGap(turns int) {
	if gap := turns - c.TotalTurns; gap > 0 {
		c.MissingTurns += gap
		c.TotalTurns += gap
	}
}
