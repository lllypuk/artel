package efficiency_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
)

// markdownSection returns one numbered section of the Markdown report.
func markdownSection(md, number string) string {
	start := strings.Index(md, "\n## "+number+". ")
	if start < 0 {
		return ""
	}
	rest := md[start+1:]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		rest = rest[:end+1]
	}
	return rest
}

func sameInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// The tests of this file answer the first revmux round on the model outcomes
// of Epic 12b. They load raw JSON, as decode_test.go does.

// rawEffort is the effort of one turn of ms milliseconds with a known duration.
func rawEffort(ms int) map[string]any {
	return map[string]any{"claimed_turns": 1, "overlapping_turns": 1, "known_duration_turns": 1, "total_ms": ms, "wall_clock_active_ms": ms}
}

// rawKey is the key of a saved developer group that runs the given model.
func rawKey(model string) map[string]any {
	return map[string]any{"role": "developer", "adapter": "x", "profile_key": "p", "configured_model": model}
}

// rawGroup is a saved developer group of one turn that reported ten tokens.
func rawGroup(model string, extra map[string]any) map[string]any {
	group := map[string]any{"key": rawKey(model), "usage": rawUsage()}
	for name, value := range extra {
		group[name] = value
	}
	return group
}

// rawWindow is a window that ends at to, or at as_of when to is nil.
func rawWindow(asOf string, from, to any) map[string]any {
	return map[string]any{"as_of": asOf, "from": from, "to": to}
}

// rawUsageWithCost is the usage of one turn with ten tokens and a cost.
func rawUsageWithCost() map[string]any {
	usage := rawUsage()
	usage["cost"] = map[string]any{
		"by_currency":    []any{map[string]any{"currency": "USD", "total": 0.1, "reported_turns": 1}},
		"reported_turns": 1, "missing_turns": 0, "total_turns": 1,
	}
	return usage
}

func rawJSONContains(t *testing.T, rep *efficiency.AnalysisReport, wants ...string) {
	t.Helper()
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "json", string(raw), wants...)
}

// loadedUsage loads one saved request that carries the given usage and
// returns the usage as the loader decoded it.
func loadedUsage(t *testing.T, usage map[string]any) efficiency.UsageMetrics {
	t.Helper()
	dir := t.TempDir()
	writeRaw(t, dir, "request.json", rawRequest(rawFirst, map[string]any{"usage": usage}))
	ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}})
	if err != nil {
		t.Fatalf("the export must load: %v", err)
	}
	return ds.Artifacts[0].Request.Usage
}

// rawGroupWithEffort is rawGroup with the given effort section, or without
// any when effort is nil.
func rawGroupWithEffort(model string, effort map[string]any) map[string]any {
	if effort == nil {
		return rawGroup(model, nil)
	}
	return rawGroup(model, map[string]any{"effort": effort})
}

// TestRound5UnknownDurationSurvivesMerges covers bugs+impl-2: a group with
// turns of unknown duration, saved as two windows of one request and then
// merged with another request. The visible failure is «1 мин 0 с» shown as
// the active time of the group with no mark, and «без пересечений» for turns
// of two different requests: merging the windows clears the turn counts that
// carried the unknown duration, and the cleared effort then passes for
// one without activity.
func TestRound5UnknownDurationSurvivesMerges(t *testing.T) {
	const (
		splitRequest = "94949494-1111-4111-8111-111111111111"
		otherRequest = "94949494-2222-4222-8222-222222222222"
		mark         = " (известно не для всех ходов)"
	)
	// The second request, where there is one, adds a measured turn of a minute.
	oneMinute, twoMinutes := int64Ptr(60000), int64Ptr(120000)
	for _, tc := range []struct {
		name         string
		early, late  map[string]any // effort of the group in the two windows of the request; nil leaves the section out
		otherRequest bool           // a second request of the same model with one measured turn
		wantMS       *int64         // nil: no duration of the group is known at all
		wantText     string
	}{
		{"measured_then_unknown_window", rawEffort(60000), nil, false, oneMinute, "1 мин 0 с"},
		{"unknown_in_both_windows", nil, nil, false, nil, ""},
		{"unknown_in_both_windows_then_measured_request", nil, nil, true, oneMinute, "1 мин 0 с"},
		{"measured_window_then_another_request", rawEffort(60000), nil, true, twoMinutes, "2 мин 0 с"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "early.json", rawRequest(splitRequest, map[string]any{
				"window": rawWindow("2026-12-14T11:00:00Z", nil, nil),
				"flow":   map[string]any{"state": "in_progress"},
				"usage":  rawUsage(),
				"agents": []any{rawGroupWithEffort("M", tc.early)},
			}))
			writeRaw(t, dir, "late.json", rawRequest(splitRequest, map[string]any{
				"window": rawWindow("2026-12-14T12:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z"),
				"flow":   map[string]any{"state": "done"},
				"usage":  rawUsage(),
				"agents": []any{rawGroupWithEffort("M", tc.late)},
			}))
			if tc.otherRequest {
				writeRaw(t, dir, "other.json", rawRequest(otherRequest, map[string]any{
					"flow":   map[string]any{"state": "done"},
					"usage":  rawUsage(),
					"agents": []any{rawGroup("M", map[string]any{"effort": rawEffort(60000)})},
				}))
			}
			rep := loadAndAnalyzeDir(t, dir)
			if len(rep.Models) != 1 {
				t.Fatalf("expected one model group: %+v", rep.Models)
			}
			m := rep.Models[0]
			e := m.Effort
			wantTurns, wantRequests := 2, 1
			if tc.otherRequest {
				wantTurns, wantRequests = 3, 2
			}
			if m.Usage.ACPTurns != wantTurns || m.Requests.Count != wantRequests {
				t.Fatalf("the group must keep every observed turn: turns=%d requests=%d", m.Usage.ACPTurns, m.Requests.Count)
			}
			// The fact of the unknown duration outlives the cleared counts,
			// also while no duration is known at all. The turns belong to
			// different requests, so their overlap-free time is unknown. No
			// window states a setup or prompt time, so none is made up.
			if !e.DurationIncomplete || e.WallClockActiveMS != nil || e.KnownDurationTurns != nil || e.UnknownDurationTurns != nil || e.SetupMS != nil || e.PromptMS != nil {
				t.Fatalf("the unknown duration must stay marked, no overlap-free time derived and no setup or prompt time made up: %+v", e)
			}
			if !sameInt64Ptr(e.TotalMS, tc.wantMS) {
				t.Fatalf("total_ms=%v, want %v", e.TotalMS, tc.wantMS)
			}
			rawJSONContains(t, rep, `"duration_incomplete": true`)

			text, md := efficiency.FormatText(rep), efficiency.FormatMarkdown(rep)
			block := modelTextBlock(sectionText(text, modelSectionHeading), rawLabel)
			if tc.wantMS == nil {
				assertContainsAll(t, "text", block, "активное время: нет данных\n")
				assertContainsAll(t, "markdown", markdownSection(md, "5"), "| нет данных |")
				return
			}
			// Sections 4 and 5 print the same duration of the group; both
			// mark it, and neither shows an overlap-free time.
			assertContainsAll(t, "text", block, "активное время: "+tc.wantText+mark+"\n")
			assertContainsAll(t, "text", sectionText(text, "4. Вклад моделей, адаптеров и профилей"),
				"effort="+tc.wantText+mark+", стоимость=")
			assertContainsAll(t, "markdown", markdownSection(md, "4"), "| "+tc.wantText+mark+" |")
			assertContainsAll(t, "markdown", markdownSection(md, "5"), "| "+tc.wantText+mark+" |")
			assertLacksAll(t, "text", block, "без пересечений")
		})
	}
}

// TestRound5GroupMillisecondsWithoutTurnCountsAreKept covers the second case
// of the coordinator's check on a8c91a82: a saved group whose effort states
// milliseconds and no count of turns with a known duration. The visible
// failure is «активное время: 0 мс» for a turn that the report says took a
// minute. The milliseconds are kept, and no coverage of turns is derived
// from them.
func TestRound5GroupMillisecondsWithoutTurnCountsAreKept(t *testing.T) {
	t.Run("single_request", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			effort map[string]any
			want   string
		}{
			{"milliseconds_only", map[string]any{"claimed_turns": 1, "total_ms": 60000}, "1 мин 0 с"},
			{"explicit_zero_milliseconds", map[string]any{"claimed_turns": 1, "total_ms": 0}, "0 мс"},
			{"count_of_unknown_turns_only", map[string]any{"claimed_turns": 1, "total_ms": 60000, "unknown_duration_turns": 0}, "1 мин 0 с"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeRaw(t, dir, "request.json", rawRequest(rawFirst, map[string]any{"agents": []any{rawGroup("M", map[string]any{"effort": tc.effort})}}))
				rep := loadAndAnalyzeDir(t, dir)
				// No count of known durations, and no incompleteness, is
				// derived from the milliseconds.
				if e := rep.Models[0].Effort; e.TotalMS == nil || e.KnownDurationTurns != nil || e.DurationIncomplete {
					t.Fatalf("the stated milliseconds are kept without a derived coverage: %+v", e)
				}
				assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
					"запросов: 1, ходов: 1, активное время: "+tc.want+"\n")
				assertContainsAll(t, "markdown", markdownSection(efficiency.FormatMarkdown(rep), "5"), "| "+rawLabel+" | 1 | 1 | "+tc.want+" |")
			})
		}
	})

	for _, tc := range []struct {
		name     string
		other    map[string]any // effort of the turn of a second request of the model; nil leaves the section out
		wantMS   int64
		wantText string
	}{
		{"then_a_measured_turn", map[string]any{"claimed_turns": 1, "overlapping_turns": 1, "known_duration_turns": 1, "total_ms": 30000}, 90000, "1 мин 30 с\n"},
		{"then_a_turn_without_effort", nil, 60000, "1 мин 0 с (известно не для всех ходов)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "a-milliseconds.json", rawRequest(rawFirst, map[string]any{
				"agents": []any{rawGroup("M", map[string]any{"effort": map[string]any{"claimed_turns": 1, "total_ms": 60000}})},
			}))
			writeRaw(t, dir, "b-other.json", rawRequest(rawSecond, map[string]any{"agents": []any{rawGroupWithEffort("M", tc.other)}}))
			rep := loadAndAnalyzeDir(t, dir)
			if e := rep.Models[0].Effort; e.TotalMS == nil || *e.TotalMS != tc.wantMS {
				t.Fatalf("total_ms=%v, want %d: %+v", e.TotalMS, tc.wantMS, e)
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
				"активное время: "+tc.wantText)
		})
	}

	// Every merge of saved groups keeps such milliseconds: across the windows
	// of one request and across the cards of a request.
	halfMinute := map[string]any{"claimed_turns": 1, "total_ms": 30000}
	t.Run("in_two_windows_of_one_request", func(t *testing.T) {
		dir := t.TempDir()
		for name, window := range map[string]map[string]any{
			"early.json": rawWindow("2026-12-14T11:00:00Z", nil, nil),
			"late.json":  rawWindow("2026-12-14T12:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z"),
		} {
			writeRaw(t, dir, name, rawRequest(rawFirst, map[string]any{"window": window, "usage": rawUsage(), "agents": []any{rawGroup("M", map[string]any{"effort": halfMinute})}}))
		}
		rep := loadAndAnalyzeDir(t, dir)
		if e := rep.Models[0].Effort; e.TotalMS == nil || *e.TotalMS != 60000 || e.KnownDurationTurns != nil {
			t.Fatalf("the milliseconds of both windows are kept without a derived count: %+v", e)
		}
		assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), "активное время: 1 мин 0 с\n")
	})

	t.Run("across_two_cards", func(t *testing.T) {
		dir := t.TempDir()
		// Written as raw JSON: the Go wire type states every turn count, so
		// a typed fixture cannot leave the counts out.
		card := func(cardID string) map[string]any {
			return map[string]any{
				"project_id": rawProject, "request_id": rawFirst, "card_id": cardID,
				"window":  map[string]any{"as_of": "2026-12-14T12:00:00Z", "from": nil, "to": nil},
				"flow":    map[string]any{"state": "done", "depends_on": []any{}},
				"quality": map[string]any{"rework_returns": 0},
				"usage":   rawUsage(),
				"agents":  []any{rawGroup("M", map[string]any{"effort": halfMinute})},
			}
		}
		writeRaw(t, dir, "card-0.json", card("95959595-aaaa-4aaa-8aaa-95959595aaaa"))
		writeRaw(t, dir, "card-1.json", card("95959595-bbbb-4bbb-8bbb-95959595bbbb"))
		rep := loadAndAnalyzeDir(t, dir)
		if e := rep.Models[0].Effort; e.TotalMS == nil || *e.TotalMS != 60000 || e.KnownDurationTurns != nil {
			t.Fatalf("the milliseconds of both cards are kept without a derived count: %+v", e)
		}
		assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), "активное время: 1 мин 0 с\n")
	})
}

// rawUsageOfTurns is the usage of n turns that reported ten tokens each.
func rawUsageOfTurns(n int) map[string]any {
	ten := map[string]any{"total": int64(10 * n), "reported_turns": n, "missing_turns": 0, "total_turns": n}
	return map[string]any{"acp_turns": n, "input_tokens": ten, "total_tokens": ten}
}

// writeGroupRequests saves one request per effort, named so that the analysis
// meets them in the given order.
func writeGroupRequests(t *testing.T, efforts []map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	for i, effort := range efforts {
		writeRaw(t, dir, fmt.Sprintf("%02d.json", i), rawRequest(fmt.Sprintf("96969696-9696-4969-8969-%012d", i+1), map[string]any{
			"usage":  rawUsageOfTurns(effort["claimed_turns"].(int)),
			"agents": []any{rawGroup("M", map[string]any{"effort": effort})},
		}))
	}
	return dir
}

// modelEffortAsExported reads the effort of the first model group back out of
// the JSON report, the way a caller of the CLI does.
func modelEffortAsExported(t *testing.T, rep *efficiency.AnalysisReport) efficiency.EffortMetric {
	t.Helper()
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back efficiency.AnalysisReport
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	return back.Models[0].Effort
}

// TestRound5KnownCountStaysAbsentThroughMerges covers the single major of
// the second review round: the effort of a group states milliseconds without
// the count of turns that have them, and the group also has turns of other
// requests. The visible failure is a coverage the export never stated or a
// lost duration, both depending on the order of the merges: a minute
// captioned «известно для 0 из 1 ходов» next to an interrupted turn, the same
// minute gone once a second interrupted turn is added, and «известно для 1 из
// 2 ходов» next to 30000 ms of one known and one unknown turn.
func TestRound5KnownCountStaysAbsentThroughMerges(t *testing.T) {
	const mark = " (известно не для всех ходов)"
	msOnly := map[string]any{"claimed_turns": 1, "total_ms": 60000}
	msZero := map[string]any{"claimed_turns": 1, "total_ms": 0}
	// The interrupted turn states its count of known durations as an explicit zero.
	interrupted := map[string]any{"claimed_turns": 1, "known_duration_turns": 0, "unknown_duration_turns": 1, "total_ms": nil}
	measured := map[string]any{"claimed_turns": 1, "known_duration_turns": 1, "unknown_duration_turns": 0, "total_ms": 30000}
	partlyKnown := map[string]any{"claimed_turns": 2, "known_duration_turns": 1, "unknown_duration_turns": 1, "total_ms": 30000}
	for _, tc := range []struct {
		name     string
		efforts  []map[string]any // one group per request, in the order the analysis merges them
		wantMS   int64
		wantUnk  int // turns of unknown duration
		wantText string
	}{
		{"milliseconds_then_interrupted", []map[string]any{msOnly, interrupted}, 60000, 1, "1 мин 0 с" + mark},
		{"interrupted_then_milliseconds", []map[string]any{interrupted, msOnly}, 60000, 1, "1 мин 0 с" + mark},
		{"milliseconds_then_two_interrupted", []map[string]any{msOnly, interrupted, interrupted}, 60000, 2, "1 мин 0 с" + mark},
		{"two_interrupted_then_milliseconds", []map[string]any{interrupted, interrupted, msOnly}, 60000, 2, "1 мин 0 с" + mark},
		{"interrupted_milliseconds_interrupted", []map[string]any{interrupted, msOnly, interrupted}, 60000, 2, "1 мин 0 с" + mark},
		{"milliseconds_then_partly_known", []map[string]any{msOnly, partlyKnown}, 90000, 1, "1 мин 30 с" + mark},
		{"partly_known_then_milliseconds", []map[string]any{partlyKnown, msOnly}, 90000, 1, "1 мин 30 с" + mark},
		{"milliseconds_then_measured", []map[string]any{msOnly, measured}, 90000, 0, "1 мин 30 с\n"},
		{"measured_then_milliseconds", []map[string]any{measured, msOnly}, 90000, 0, "1 мин 30 с\n"},
		// An explicit zero of milliseconds is a stated duration too.
		{"zero_then_interrupted", []map[string]any{msZero, interrupted}, 0, 1, "0 мс" + mark},
		{"interrupted_then_zero", []map[string]any{interrupted, msZero}, 0, 1, "0 мс" + mark},
		{"zero_then_milliseconds", []map[string]any{msZero, msOnly}, 60000, 0, "1 мин 0 с\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := loadAndAnalyzeDir(t, writeGroupRequests(t, tc.efforts))
			// The milliseconds are summed, the count of known durations stays
			// absent and the count of unknown ones is added.
			for _, e := range []efficiency.EffortMetric{rep.Models[0].Effort, modelEffortAsExported(t, rep)} {
				if e.TotalMS == nil || *e.TotalMS != tc.wantMS || e.KnownDurationTurns != nil || derefInt(e.UnknownDurationTurns) != tc.wantUnk ||
					e.DurationIncomplete != (tc.wantUnk > 0) || e.WallClockActiveMS != nil {
					t.Fatalf("effort of the group: %+v", e)
				}
			}
			text, md := efficiency.FormatText(rep), efficiency.FormatMarkdown(rep)
			assertContainsAll(t, "text", modelTextBlock(sectionText(text, modelSectionHeading), rawLabel), "активное время: "+tc.wantText)
			assertContainsAll(t, "markdown", markdownSection(md, "5"), "| "+strings.TrimSuffix(tc.wantText, "\n")+" |")
			assertLacksAll(t, "text", modelTextBlock(sectionText(text, modelSectionHeading), rawLabel), "известно для ")
		})
	}

	// Setup and prompt time follow the same rule, each on its own.
	withoutCounts := map[string]any{"claimed_turns": 1, "total_ms": 60000, "setup_ms": 2000, "prompt_ms": 30000}
	withCounts := map[string]any{
		"claimed_turns": 1, "known_duration_turns": 1, "unknown_duration_turns": 0, "total_ms": 30000,
		"setup_ms": 3000, "setup_known_turns": 1, "setup_unknown_turns": 0,
		"prompt_ms": 20000, "prompt_known_turns": 1, "prompt_unknown_turns": 0,
	}
	for _, tc := range []struct {
		name    string
		efforts []map[string]any
	}{
		{"without_counts_first", []map[string]any{withoutCounts, withCounts}},
		{"with_counts_first", []map[string]any{withCounts, withoutCounts}},
	} {
		t.Run("setup_and_prompt_"+tc.name, func(t *testing.T) {
			e := modelEffortAsExported(t, loadAndAnalyzeDir(t, writeGroupRequests(t, tc.efforts)))
			if e.SetupMS == nil || *e.SetupMS != 5000 || e.SetupKnownTurns != nil || e.PromptMS == nil || *e.PromptMS != 50000 || e.PromptKnownTurns != nil {
				t.Fatalf("setup and prompt time are summed and their known counts stay absent: %+v", e)
			}
		})
	}
}

// groupTurns is a saved group M with the given effort, or without an effort
// section when effort is nil, and a usage of n turns.
type groupTurns struct {
	effort map[string]any
	turns  int
}

// writeGroupTurns saves one request per group in the given order. The file
// names make the analysis meet the requests in that order.
func writeGroupTurns(t *testing.T, groups []groupTurns) string {
	t.Helper()
	dir := t.TempDir()
	for i, g := range groups {
		writeRaw(t, dir, fmt.Sprintf("%02d.json", i), rawRequestOfGroup(fmt.Sprintf("97979797-9797-4979-8979-%012d", i+1), g))
	}
	return dir
}

func rawRequestOfGroup(requestID string, g groupTurns) map[string]any {
	group := rawGroupWithEffort("M", g.effort)
	group["usage"] = rawUsageOfTurns(g.turns)
	return rawRequest(requestID, map[string]any{"usage": rawUsageOfTurns(g.turns), "agents": []any{group}})
}

// TestRound5UnstatedDurationIsNotAZero covers bugs+impl-1 of the third review
// round: a group that states neither a duration nor any count of turns for
// it. The visible failure is a measured zero that no report stated: merging
// two such groups made 0, the next merge read that 0 as a stated duration
// without a count, and it then erased the known count of a measured turn or
// turned an unknown duration into 0 next to an interrupted turn. The earlier
// checks missed it because they looked at the summed duration only, and one
// expectation pinned the artificial zero itself.
func TestRound5UnstatedDurationIsNotAZero(t *testing.T) {
	// States the total duration only; setup and prompt are left out.
	totalOnly := map[string]any{"claimed_turns": 1, "known_duration_turns": 1, "total_ms": 60000}
	partial := map[string]any{"overlapping_turns": 2, "known_duration_turns": 1, "total_ms": 60000}
	measured := map[string]any{
		"claimed_turns": 1, "known_duration_turns": 1, "total_ms": 30000,
		"setup_ms": 3000, "setup_known_turns": 1, "setup_unknown_turns": 0,
		"prompt_ms": 27000, "prompt_known_turns": 1, "prompt_unknown_turns": 0,
	}
	interrupted := map[string]any{"claimed_turns": 1, "known_duration_turns": 0, "unknown_duration_turns": 1, "total_ms": nil}
	zeroTurns := groupTurns{}
	zeroSetup := map[string]any{
		"claimed_turns": 1, "known_duration_turns": 1, "total_ms": 60000,
		"setup_ms": 0, "setup_known_turns": 0, "setup_unknown_turns": 0,
	}
	for _, tc := range []struct {
		name     string
		groups   []groupTurns
		wantMS   *int64 // total duration; nil: none is known
		wantText string
		check    func(e efficiency.EffortMetric) bool
	}{
		{"total_only_then_measured", []groupTurns{{totalOnly, 1}, {measured, 1}}, int64Ptr(90000), "1 мин 30 с\n", setupAndPromptKept},
		{"omitted_unknown_count", []groupTurns{{partial, 1}}, int64Ptr(60000), "1 мин 0 с (известно для 1 из 2 ходов)\n", nothingStatedForSetupAndPrompt},
		{"omitted_unknown_count_then_measured", []groupTurns{{partial, 1}, {measured, 1}}, int64Ptr(90000), "1 мин 30 с (известно для 2 из 3 ходов)\n", setupAndPromptKept},
		{"measured_then_total_only", []groupTurns{{measured, 1}, {totalOnly, 1}}, int64Ptr(90000), "1 мин 30 с\n", setupAndPromptKept},
		// Next to an interrupted turn the counts of both turns are known, so
		// the share is exact.
		{"total_only_then_interrupted", []groupTurns{{totalOnly, 1}, {interrupted, 1}}, int64Ptr(60000), "1 мин 0 с (известно для 1 из 2 ходов)\n", nothingStatedForSetupAndPrompt},
		{"interrupted_then_total_only", []groupTurns{{interrupted, 1}, {totalOnly, 1}}, int64Ptr(60000), "1 мин 0 с (известно для 1 из 2 ходов)\n", nothingStatedForSetupAndPrompt},
		{"zero_turn_group_then_interrupted", []groupTurns{zeroTurns, {interrupted, 1}}, nil, "нет данных\n", nothingStatedForSetupAndPrompt},
		{"interrupted_then_zero_turn_group", []groupTurns{{interrupted, 1}, zeroTurns}, nil, "нет данных\n", nothingStatedForSetupAndPrompt},
		{"zero_turn_group_measured_interrupted", []groupTurns{zeroTurns, {measured, 1}, {interrupted, 1}}, int64Ptr(30000), "30.0 с (известно для 1 из 2 ходов)\n", setupAndPromptKept},
		// A zero that a report states is a measurement and survives a merge
		// with a group that states nothing for setup.
		{"stated_zero_setup_then_group_without_setup", []groupTurns{{zeroSetup, 1}, {totalOnly, 1}}, int64Ptr(120000), "2 мин 0 с\n", statedZeroSetupKept},
		{"group_without_setup_then_stated_zero_setup", []groupTurns{{totalOnly, 1}, {zeroSetup, 1}}, int64Ptr(120000), "2 мин 0 с\n", statedZeroSetupKept},
		// The counts of all three turns are known, so the share is exact.
		{"two_groups_without_effort_then_measured", []groupTurns{{nil, 1}, {nil, 1}, {measured, 1}}, int64Ptr(30000), "30.0 с (известно для 1 из 3 ходов)\n", setupAndPromptKept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := loadAndAnalyzeDir(t, writeGroupTurns(t, tc.groups))
			for _, e := range []efficiency.EffortMetric{rep.Models[0].Effort, modelEffortAsExported(t, rep)} {
				if !sameInt64Ptr(e.TotalMS, tc.wantMS) || e.WallClockActiveMS != nil || !tc.check(e) {
					t.Fatalf("effort of the group: %+v", e)
				}
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), "активное время: "+tc.wantText)
			assertContainsAll(t, "markdown", markdownSection(efficiency.FormatMarkdown(rep), "5"), "| "+strings.TrimSuffix(tc.wantText, "\n")+" |")
		})
	}

	t.Run("two_incomplete_windows_then_measured", func(t *testing.T) {
		dir := t.TempDir()
		for i, w := range []struct {
			window map[string]any
			effort map[string]any
		}{
			{rawWindow("2026-12-14T11:00:00Z", nil, nil), nil},
			{rawWindow("2026-12-14T12:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z"), nil},
			{rawWindow("2026-12-14T13:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T13:00:00Z"), measured},
		} {
			request := rawRequestOfGroup(rawFirst, groupTurns{w.effort, 1})
			request["window"] = w.window
			writeRaw(t, dir, fmt.Sprintf("%d.json", i), request)
		}
		rep := loadAndAnalyzeDir(t, dir)
		e := modelEffortAsExported(t, rep)
		if !sameInt64Ptr(e.TotalMS, int64Ptr(30000)) || !sameInt64Ptr(e.SetupMS, int64Ptr(3000)) || !sameInt64Ptr(e.PromptMS, int64Ptr(27000)) ||
			!e.DurationIncomplete || e.KnownDurationTurns != nil || e.SetupKnownTurns != nil || e.PromptKnownTurns != nil {
			t.Fatalf("window merge must keep measured milliseconds but cannot derive counts: %+v", e)
		}
	})
}

// setupAndPromptKept holds the setup and prompt time of the measured turn.
func setupAndPromptKept(e efficiency.EffortMetric) bool {
	return e.SetupMS != nil && *e.SetupMS == 3000 && e.SetupKnownTurns != nil && *e.SetupKnownTurns == 1 &&
		e.PromptMS != nil && *e.PromptMS == 27000 && e.PromptKnownTurns != nil && *e.PromptKnownTurns == 1
}

// statedZeroSetupKept holds the zero of setup time that a report stated
// together with its count; no report stated a prompt time.
func statedZeroSetupKept(e efficiency.EffortMetric) bool {
	return e.SetupMS != nil && *e.SetupMS == 0 && e.SetupKnownTurns != nil && *e.SetupKnownTurns == 0 && e.PromptMS == nil && e.PromptKnownTurns == nil
}

// nothingStatedForSetupAndPrompt holds that no report stated either.
func nothingStatedForSetupAndPrompt(e efficiency.EffortMetric) bool {
	return e.SetupMS == nil && e.SetupKnownTurns == nil && e.PromptMS == nil && e.PromptKnownTurns == nil
}

// TestRound5ReportedTurnsRestoredOrUnknown covers adversarial-2 of the third
// review round: a counter that states tokens and leaves out reported_turns.
// The visible failure is 100 tokens declared reported on 0 turns with 1 turn
// missing, and an average of 200 tokens per turn once a full turn of 100 is
// added. The earlier checks restored the denominator, the missing turns, but
// never read the average, and every fixture that stated tokens also stated
// reported_turns.
func TestRound5ReportedTurnsRestoredOrUnknown(t *testing.T) {
	loaded := func(turns int, row map[string]any) efficiency.UsageCounter {
		dir := t.TempDir()
		writeRaw(t, dir, "request.json", rawRequest(rawFirst, map[string]any{"usage": map[string]any{"acp_turns": turns, "total_tokens": row}}))
		ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}})
		if err != nil {
			t.Fatalf("the export must load: %v", err)
		}
		return ds.Artifacts[0].Request.Usage.TotalTokens
	}
	// A counter as the loader must leave it: tokens, reported and missing
	// turns, the denominator, and whether the coverage is unknown.
	type counter struct {
		tokens            *int64
		reported, missing int
		turns             int
		unknown           bool
	}
	t.Run("rows", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			turns int
			row   map[string]any
			want  counter
		}{
			{"count_left_out_and_restored", 1, map[string]any{"total": 100, "total_turns": 1, "missing_turns": 0}, counter{int64Ptr(100), 1, 0, 1, false}},
			{"restored_for_two_turns", 2, map[string]any{"total": 100, "total_turns": 2, "missing_turns": 0}, counter{int64Ptr(100), 2, 0, 2, false}},
			{"restored_with_a_stated_gap", 3, map[string]any{"total": 100, "total_turns": 3, "missing_turns": 1}, counter{int64Ptr(100), 2, 1, 3, false}},
			{"explicit_zero_of_tokens_restored", 1, map[string]any{"total": 0, "total_turns": 1, "missing_turns": 0}, counter{int64Ptr(0), 1, 0, 1, false}},
			{"no_counts_at_all", 1, map[string]any{"total": 100}, counter{int64Ptr(100), 0, 0, 1, true}},
			{"total_turns_without_missing", 1, map[string]any{"total": 100, "total_turns": 1}, counter{int64Ptr(100), 0, 0, 1, true}},
			{"null_reported_turns_is_omitted", 1, map[string]any{"total": 100, "total_turns": 1, "missing_turns": 0, "reported_turns": nil}, counter{int64Ptr(100), 1, 0, 1, false}},
			{"value_with_every_turn_missing", 1, map[string]any{"total": 100, "total_turns": 1, "missing_turns": 1}, counter{int64Ptr(100), 0, 0, 1, true}},
			{"explicit_zero_reported_is_not_inferred", 1, map[string]any{"total": 100, "total_turns": 1, "missing_turns": 0, "reported_turns": 0}, counter{int64Ptr(100), 0, 0, 1, true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := loaded(tc.turns, tc.row)
				if !sameInt64Ptr(c.Total, tc.want.tokens) || c.ReportedTurns != tc.want.reported || c.MissingTurns != tc.want.missing || c.TotalTurns != tc.want.turns || c.CoverageUnknown != tc.want.unknown {
					t.Fatalf("counter reconciled to tokens=%v reported=%d missing=%d total_turns=%d unknown=%t, want tokens=%v reported=%d missing=%d total_turns=%d unknown=%t",
						c.Total, c.ReportedTurns, c.MissingTurns, c.TotalTurns, c.CoverageUnknown, tc.want.tokens, tc.want.reported, tc.want.missing, tc.want.turns, tc.want.unknown)
				}
			})
		}
	})

	leftOut := map[string]any{"total": 100, "total_turns": 1, "missing_turns": 0}
	full := map[string]any{"total": 100, "reported_turns": 1, "missing_turns": 0, "total_turns": 1}
	for _, tc := range []struct {
		name     string
		rows     []map[string]any // total_tokens of one turn per request, in the order the analysis merges them
		wantAvg  *float64
		wantCell string // the total_tokens cell of the model
	}{
		{"left_out_then_full", []map[string]any{leftOut, full}, float64Ptr(100), "200"},
		{"full_then_left_out", []map[string]any{full, leftOut}, float64Ptr(100), "200"},
		{"unknown_then_full", []map[string]any{{"total": 100}, full}, nil, "200 (покр. неизв.)"},
		{"full_then_unknown", []map[string]any{full, {"total": 100}}, nil, "200 (покр. неизв.)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, row := range tc.rows {
				group := rawGroup("M", nil)
				group["usage"] = map[string]any{"acp_turns": 1, "total_tokens": row}
				writeRaw(t, dir, fmt.Sprintf("%02d.json", i), rawRequest(fmt.Sprintf("98989898-9898-4989-8989-%012d", i+1), map[string]any{
					"usage":  map[string]any{"acp_turns": 1, "total_tokens": row},
					"agents": []any{group},
				}))
			}
			rep := loadAndAnalyzeDir(t, dir)
			total := rep.Models[0].Usage.TotalTokens
			if total.Total == nil || *total.Total != 200 || total.TotalTurns != 2 {
				t.Fatalf("tokens are summed over both turns: %+v", total)
			}
			// The average follows the coverage: exact where it is known for
			// every merged turn, absent where it is not.
			for _, d := range []efficiency.DerivedTokens{rep.Totals.Derived, rep.Models[0].Derived} {
				if !sameFloat(d.AvgTotalTokensPerTurn, tc.wantAvg) {
					t.Errorf("average tokens per turn = %v, want %v (counter %+v)", d.AvgTotalTokensPerTurn, tc.wantAvg, total)
				}
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), "total: "+tc.wantCell+", model_calls:")
			assertContainsAll(t, "markdown", markdownSection(efficiency.FormatMarkdown(rep), "5"), "| "+tc.wantCell+" | ")
			if tc.wantAvg == nil {
				// The observation of the totals says the same; it does not
				// print the count of one side as the coverage of both.
				assertContainsAll(t, "text", efficiency.FormatText(rep), "total_tokens = 200 (покрытие ходов неизвестно")
			}
			data, err := efficiency.FormatJSON(rep)
			if err != nil {
				t.Fatal(err)
			}
			var exported struct {
				Models []struct {
					Usage struct {
						TotalTokens efficiency.UsageCounter `json:"total_tokens"`
					} `json:"usage"`
					Derived efficiency.DerivedTokens `json:"derived"`
				} `json:"models"`
			}
			if err := json.Unmarshal(data, &exported); err != nil {
				t.Fatal(err)
			}
			m := exported.Models[0]
			if m.Usage.TotalTokens.CoverageUnknown != (tc.wantAvg == nil) || !sameFloat(m.Derived.AvgTotalTokensPerTurn, tc.wantAvg) {
				t.Errorf("unexpected exported coverage or average: %+v", m)
			}
		})
	}
}

func sameFloat(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// TestRound5SnapshotOutcomeIgnoresBundleAnnotation covers docs+tests-1: one
// bundle entry annotated outcome=blocked over a request that was exported as
// done with no blocked turn. The visible failure is the request counted as
// blocked in section 5 twice, by its state and by its blocks, on the word of
// the annotation alone.
func TestRound5SnapshotOutcomeIgnoresBundleAnnotation(t *testing.T) {
	dir := t.TempDir()
	writeRaw(t, dir, "done.json", rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil)))
	writeRaw(t, dir, "bundle.json", map[string]any{
		"schema": efficiency.BundleSchemaVersion,
		"requests": []any{map[string]any{
			"label": "Аннотированный запрос", "outcome": "blocked", "stats_request": "done.json",
		}},
	})
	rep := loadAndAnalyzeFiles(t, filepath.Join(dir, "bundle.json"))

	// The summary keeps the annotation, as it did before this change.
	if r := rep.Requests[0]; r.Outcome != "блокировка" || r.SnapshotOutcome != "закрыт" || !r.StateKnown {
		t.Fatalf("outcome=%q snapshot_outcome=%q state_known=%t", r.Outcome, r.SnapshotOutcome, r.StateKnown)
	}
	if rep.Totals.BlockedRequests != 1 || rep.Totals.ClosedRequests != 0 {
		t.Errorf("the summary must keep the annotated state: %+v", rep.Totals)
	}
	// Section 5 reads the exported snapshot.
	ro := rep.Models[0].Requests
	if ro.StateKnownRequests != 1 || ro.ClosedRequests != 1 || ro.BlockedRequests != 0 || ro.OtherRequests != 0 ||
		ro.BlocksFailures.BlockedRequests != 0 || ro.BlocksFailures.BlockedTurns != 0 {
		t.Errorf("an annotation must not block a request in section 5: %+v", ro)
	}
	section := modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel)
	assertContainsAll(t, "text", section,
		"исходы тех же запросов (1): закрыт: 1, блокировка: 0, прочие: 0",
		"запросов с блокировками: 0, со сбоями: 0",
	)
	assertLacksAll(t, "text", section, "закрыт: 0, блокировка: 1")
	assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep),
		"| "+rawLabel+" | 1 | закрыт: 1, блокировка: 0, прочие: 0 |",
		"| запросов с блокировками: 0, со сбоями: 0;",
	)
	rawJSONContains(t, rep, `"outcome": "блокировка"`, `"snapshot_outcome": "закрыт"`)
}

// TestRound5RequestModelLabelIsSanitized covers arch+quality-1: every
// component of a saved model label (adapter, profile, model, level) with an
// escape sequence, a direction override or a line break. The visible failure
// is that text reaching the report untouched in the model line of a request.
func TestRound5RequestModelLabelIsSanitized(t *testing.T) {
	// The control characters are built from their code points: the source
	// of the test holds none of them.
	var (
		esc      = string(rune(0x1b))
		embed    = string(rune(0x202a))
		override = string(rune(0x202e))
	)
	colored, redirected := esc+"[31mred"+esc+"[0m", "a"+override+"b"
	for _, tc := range []struct {
		name, component, saved, clean string
	}{
		{"adapter_escape", "adapter", colored, "red"},
		{"adapter_direction", "adapter", redirected, "ab"},
		{"adapter_line_break", "adapter", "a\nb", "a b"},
		{"profile_escape", "profile_key", colored, "red"},
		{"profile_direction", "profile_key", "a" + embed + "b", "ab"},
		{"profile_line_break", "profile_key", "a\rb", "a b"},
		{"model_escape", "configured_model", "M" + esc + "[0mINJECTED", "MINJECTED"},
		{"model_direction", "configured_model", "M" + override + "INJECTED", "MINJECTED"},
		{"model_line_break", "configured_model", "M\nINJECTED", "M INJECTED"},
		{"level_id_escape", "configured_level_id", "lvl" + esc + "[2J", "lvl"},
		{"level_id_direction", "configured_level_id", "lvl" + embed, "lvl"},
		{"level_value_tab", "configured_level_value", "x\tINJECTED", "x INJECTED"},
		{"level_value_direction", "configured_level_value", "x" + override + "INJECTED", "xINJECTED"},
		{"level_value_line_break", "configured_level_value", "x\nINJECTED", "x INJECTED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// The label is model · adapter · profile · level, where the level
			// is id=value, as the daemon writes it.
			label := map[string]string{"configured_model": "M", "adapter": "x", "profile_key": "p", "level": "default"}
			key := rawKey("M")
			switch tc.component {
			case "configured_level_id":
				key["configured_level_id"], key["configured_level_value"] = tc.saved, "x"
				label["level"] = tc.clean + "=x"
			case "configured_level_value":
				key["configured_level_id"], key["configured_level_value"] = "lvl", tc.saved
				label["level"] = "lvl=" + tc.clean
			default:
				key[tc.component] = tc.saved
				label[tc.component] = tc.clean
			}
			doc := rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil))
			doc["agents"] = []any{map[string]any{"key": key, "usage": rawUsage(), "effort": rawEffort(1000), "reliability": rawZeroReliability()}}
			writeRaw(t, dir, "request.json", doc)
			rep := loadAndAnalyzeDir(t, dir)

			want := strings.Join([]string{label["configured_model"], label["adapter"], label["profile_key"], label["level"]}, " · ")
			text, md := efficiency.FormatText(rep), efficiency.FormatMarkdown(rep)
			// The model line of the request is one line that holds the
			// cleaned label and nothing of the saved one.
			var modelsLine string
			for _, line := range strings.Split(text, "\n") {
				if strings.HasPrefix(line, "  модели: ") {
					modelsLine = line
				}
			}
			if wantLine := "  модели: разработчик — " + want + " (ходов: 1). По одной модели на роль."; modelsLine != wantLine {
				t.Errorf("model line of the request:\n got %q\nwant %q", modelsLine, wantLine)
			}
			assertContainsAll(t, "markdown", md, "| "+want+" (1) | одна |")
			for _, out := range []string{text, md} {
				assertLacksAll(t, "report", out, esc, embed, override, "\nINJECTED")
			}
		})
	}
}

// assertIncompleteCoverage reads one request whose saved groups do not
// account for every turn, in every format.
func assertIncompleteCoverage(t *testing.T, rep *efficiency.AnalysisReport, coveredTurns string) {
	t.Helper()
	r := rep.Requests[0]
	if r.ModelsCoverTurns || r.ModelAttribution != efficiency.ModelAttributionIncomplete {
		t.Errorf("groups that do not account for every turn prove no single model: cover=%t attribution=%q", r.ModelsCoverTurns, r.ModelAttribution)
	}
	ro := rep.Models[0].Requests
	if ro.Count != 1 || ro.IncompleteCoverageRequests != 1 || ro.ExclusiveRoleRequests != 0 || ro.SharedRoleRequests != 0 || ro.Attribution != efficiency.ModelOutcomesIncomplete {
		t.Errorf("attribution of the model: %+v", ro)
	}
	text := efficiency.FormatText(rep)
	assertContainsAll(t, "request block", requestTextBlock(sectionText(text, "2. Сводка по запросам"), r.RequestID),
		"Группы агентов покрывают "+coveredTurns+" ходов запроса.",
		"Единственность модели не доказана: итоги запроса могут относиться и к модели, которой нет в выгрузке.",
	)
	section := sectionText(text, modelSectionHeading)
	assertContainsAll(t, "model comparison", modelTextBlock(section, rawLabel),
		"запросов: 1 (в 1 — группы не покрывают все ходы), ходов: 1",
		"атрибуция итогов: единственность модели не доказана: в 1 из 1 запр. группы агентов не покрывают все ходы; итоги не относятся к одной модели",
	)
	assertContainsAll(t, "role header", section, "Роль: разработчик — запросов: 1, с неполным покрытием ходов группами: 1, групп: 1")
	assertLacksAll(t, "text", text, "По одной модели на роль.", "по одной модели на роль в каждом запросе")
	assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep), "| одна наблюдаемая; группы покрывают не все ходы запроса |")
	rawJSONContains(t, rep, `"models_cover_turns": false`, `"model_attribution": "incomplete_coverage"`,
		`"incomplete_coverage_requests": 1`, `"attribution": "incomplete"`)
}

// TestRound5GroupCoverageKeepsAttributionHonest covers adversarial-2: the
// saved groups of a request account for one of its two turns, or one of its
// windows has no agents. The visible failure is the request reported as
// «по одной модели на роль» and the model as the only one of its role, while
// a model the export does not show may have run the other turn.
func TestRound5GroupCoverageKeepsAttributionHonest(t *testing.T) {
	t.Run("one_of_two_turns_shown", func(t *testing.T) {
		dir := t.TempDir()
		doc := rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil))
		usage := rawUsage()
		usage["acp_turns"] = 2
		doc["usage"] = usage
		writeRaw(t, dir, "request.json", doc)
		assertIncompleteCoverage(t, loadAndAnalyzeDir(t, dir), "1 из 2")
	})

	t.Run("window_without_agents", func(t *testing.T) {
		dir := t.TempDir()
		writeRaw(t, dir, "early.json", rawRequest(rawFirst, map[string]any{
			"window": rawWindow("2026-12-14T11:00:00Z", nil, nil),
			"flow":   map[string]any{"state": "in_progress"},
			"usage":  rawUsage(),
			"agents": []any{rawGroup("M", map[string]any{"effort": rawEffort(1000), "reliability": rawZeroReliability()})},
		}))
		late := rawRequest(rawFirst, map[string]any{
			"window": rawWindow("2026-12-14T12:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z"),
			"flow":   map[string]any{"state": "done"},
			"usage":  rawUsage(),
		})
		late["agents"] = []any{}
		writeRaw(t, dir, "late.json", late)
		rep := loadAndAnalyzeDir(t, dir)
		assertIncompleteCoverage(t, rep, "1 из 2")

		// The participation that the export does show is kept as it was.
		if r := rep.Requests[0]; len(r.Models) != 1 || r.Models[0].ACPTurns != 1 {
			t.Errorf("the observed turn of the model is kept: %+v", r.Models)
		}
		if u := rep.Models[0].Usage; u.ACPTurns != 1 || *u.TotalTokens.Total != 10 {
			t.Errorf("the observed spend of the model is kept: %+v", u)
		}
	})

	t.Run("joint_participation_is_kept", func(t *testing.T) {
		dir := t.TempDir()
		doc := rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil))
		usage := rawUsage()
		usage["acp_turns"] = 3
		doc["usage"] = usage
		doc["agents"] = []any{
			rawGroup("A", map[string]any{"reliability": rawZeroReliability()}),
			rawGroup("B", map[string]any{"reliability": rawZeroReliability()}),
		}
		writeRaw(t, dir, "request.json", doc)
		rep := loadAndAnalyzeDir(t, dir)

		if r := rep.Requests[0]; r.ModelsCoverTurns || r.ModelAttribution != efficiency.ModelAttributionShared || !r.Models[0].SharedRole || !r.Models[1].SharedRole {
			t.Errorf("two observed groups are a known joint participation even over three turns: cover=%t attribution=%q", r.ModelsCoverTurns, r.ModelAttribution)
		}
		for _, m := range rep.Models {
			if ro := m.Requests; ro.SharedRoleRequests != 1 || ro.IncompleteCoverageRequests != 0 || ro.ExclusiveRoleRequests != 0 || ro.Attribution != efficiency.ModelOutcomesSharedRole {
				t.Errorf("%s: %+v", m.ConfiguredModel, m.Requests)
			}
		}
		text := efficiency.FormatText(rep)
		assertContainsAll(t, "role header", sectionText(text, modelSectionHeading),
			"Роль: разработчик — запросов: 1, из них с несколькими моделями в роли: 1, с неполным покрытием ходов группами: 1, групп: 2",
		)
		assertContainsAll(t, "request block", requestTextBlock(sectionText(text, "2. Сводка по запросам"), rawFirst),
			"В роли работало несколько моделей: итоги запроса относятся ко всем им и не приписываются одной. Группы агентов покрывают 2 из 3 ходов запроса.",
		)
	})

	t.Run("complete_coverage_control", func(t *testing.T) {
		dir := t.TempDir()
		doc := rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil))
		usage := rawUsage()
		usage["acp_turns"] = 2
		doc["usage"] = usage
		doc["agents"] = []any{
			rawGroup("A", map[string]any{"reliability": rawZeroReliability()}),
			rawGroup("B", map[string]any{"reliability": rawZeroReliability()}),
		}
		writeRaw(t, dir, "request.json", doc)
		rep := loadAndAnalyzeDir(t, dir)

		if r := rep.Requests[0]; !r.ModelsCoverTurns || r.ModelAttribution != efficiency.ModelAttributionShared {
			t.Errorf("groups that add up to the turns cover the request: cover=%t attribution=%q", r.ModelsCoverTurns, r.ModelAttribution)
		}
		assertLacksAll(t, "role header", sectionText(efficiency.FormatText(rep), modelSectionHeading), "с неполным покрытием ходов группами")
	})
}

type modelUsageExport struct {
	Usage struct {
		CachedReadTokens efficiency.UsageCounter     `json:"cached_read_tokens"`
		Cost             efficiency.UsageCostSummary `json:"cost"`
	} `json:"usage"`
	Derived efficiency.DerivedTokens `json:"derived"`
}

func modelUsageAsExported(t *testing.T, rep *efficiency.AnalysisReport) modelUsageExport {
	t.Helper()
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	var output struct {
		Models []modelUsageExport `json:"models"`
	}
	if err := json.Unmarshal(raw, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Models) != 1 {
		t.Fatalf("expected one exported model, got %d", len(output.Models))
	}
	return output.Models[0]
}

// A known missing cache reading must suppress the ratio and remainder even
// without exact coverage. Otherwise 80 cache reads out of 200 total appears
// as 40% and a remainder of 120. Previous tests covered either known coverage
// or an uncounted aggregate without any evidence of missing turns.
func TestCacheReadUnknownCoveragePreservesKnownGap(t *testing.T) {
	makeRequest := func(id string, turns, total int, cached map[string]any) map[string]any {
		usage := map[string]any{
			"acp_turns": turns, "total_tokens": map[string]any{"total": total, "reported_turns": turns}, "cached_read_tokens": cached,
		}
		return rawRequest(id, map[string]any{"usage": usage, "agents": []any{rawGroup("M", map[string]any{"usage": usage})}})
	}
	for _, tc := range []struct {
		name         string
		knownGap     bool
		completeFile string
	}{
		{name: "aggregate_without_known_gap"},
		{name: "known_gap", knownGap: true},
		{name: "gap_before_complete", knownGap: true, completeFile: "c-complete.json"},
		{name: "gap_after_complete", knownGap: true, completeFile: "a-complete.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cached := map[string]any{"total": 80}
			if tc.knownGap {
				cached["missing_turns"] = 1
			}
			writeRaw(t, dir, "b-aggregate.json", makeRequest(rawFirst, 2, 200, cached))
			wantTurns, wantRead := 2, int64(80)
			if tc.completeFile != "" {
				writeRaw(t, dir, tc.completeFile, makeRequest(rawSecond, 1, 100, map[string]any{"total": 40, "reported_turns": 1}))
				wantTurns, wantRead = 3, 120
			}
			rep := loadAndAnalyzeDir(t, dir)
			m := modelUsageAsExported(t, rep)
			c := m.Usage.CachedReadTokens
			if !c.CoverageUnknown || c.TotalTurns != wantTurns || !sameInt64Ptr(c.Total, &wantRead) {
				t.Fatalf("expected aggregate with unknown coverage and %d turns: %+v", wantTurns, c)
			}
			text := modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel)
			md := markdownSection(efficiency.FormatMarkdown(rep), "5")
			if tc.knownGap {
				if c.MissingTurns != 1 || m.Derived.CachedReadShareOfTotal != nil || m.Derived.NonCachedReadRemainder != nil ||
					rep.Totals.Derived.CachedReadShareOfTotal != nil || rep.Totals.Derived.NonCachedReadRemainder != nil {
					t.Fatalf("known cache gap must suppress comparisons: counter=%+v derived=%+v", c, m.Derived)
				}
				gap := fmt.Sprintf("нет данных как минимум за 1 из %d ходов, точное покрытие неизвестно", wantTurns)
				assertContainsAll(t, "text", text, gap)
				assertContainsAll(t, "markdown", md, gap)
				assertLacksAll(t, "text", text, "40.00% от total")
				assertLacksAll(t, "markdown", md, "40.00% от total")
			} else {
				if c.MissingTurns != 0 || !sameFloat(m.Derived.CachedReadShareOfTotal, float64Ptr(0.4)) ||
					!sameInt64Ptr(m.Derived.NonCachedReadRemainder, int64Ptr(120)) || m.Derived.CachedReadCoverageKnown {
					t.Fatalf("comparison without a known gap must remain explicitly uncertain: counter=%+v derived=%+v", c, m.Derived)
				}
				assertContainsAll(t, "text", text, "40.00% от total")
				assertContainsAll(t, "markdown", md, "40.00% от total")
			}
		})
	}
}

// TestRound5CounterRowsReconcileWithTurns covers adversarial-4 and
// bugs+impl-4: a saved counter row or cost that does not agree with the turns
// of its usage. The visible failure is a turn that is neither reported nor
// missing, which hides the gap once the report is merged with a complete one,
// or two missing turns added to a counter that was reported on every turn.
func TestRound5CounterRowsReconcileWithTurns(t *testing.T) {
	type row struct{ reported, missing, total int }
	t.Run("token_rows", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			turns int
			row   map[string]any
			total *int64
			want  row
		}{
			{"null_total_with_total_turns", 1, map[string]any{"total": nil, "total_turns": 1}, nil, row{0, 1, 1}},
			{"reported_turn_without_value", 1, map[string]any{"total": nil, "reported_turns": 1, "total_turns": 1}, nil, row{0, 1, 1}},
			{"reported_without_total_turns", 2, map[string]any{"total": 100, "reported_turns": 2}, int64Ptr(100), row{2, 0, 2}},
			{"reported_on_one_of_two", 2, map[string]any{"total": 100, "reported_turns": 1, "total_turns": 1}, int64Ptr(100), row{1, 1, 2}},
			{"own_denominator_is_kept", 2, map[string]any{"total": 100, "reported_turns": 2, "missing_turns": 1}, int64Ptr(100), row{2, 1, 3}},
			{"explicit_zero_stays", 1, map[string]any{"total": 0, "reported_turns": 1, "total_turns": 1}, int64Ptr(0), row{1, 0, 1}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := loadedUsage(t, map[string]any{"acp_turns": tc.turns, "input_tokens": tc.row}).InputTokens
				if !sameInt64Ptr(c.Total, tc.total) || c.ReportedTurns != tc.want.reported || c.MissingTurns != tc.want.missing || c.TotalTurns != tc.want.total {
					t.Fatalf("row reconciled to total=%v reported=%d missing=%d total_turns=%d, want total=%v reported=%d missing=%d total_turns=%d",
						c.Total, c.ReportedTurns, c.MissingTurns, c.TotalTurns, tc.total, tc.want.reported, tc.want.missing, tc.want.total)
				}
				if c.MissingTurns+c.ReportedTurns != c.TotalTurns || c.TotalTurns < tc.turns {
					t.Errorf("every turn must be reported or missing and none lost: %+v", c)
				}
			})
		}
	})

	t.Run("cost_rows", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			turns int
			cost  map[string]any
			want  row
		}{
			{"total_turns_only", 1, map[string]any{"total_turns": 1}, row{0, 1, 1}},
			// A sparse summary's counts alone must not show full money coverage:
			// previous checks covered only a summary without missing_turns.
			{"counts_without_currency_amount", 1, map[string]any{"total_turns": 1, "missing_turns": 0, "by_currency": []any{map[string]any{"currency": "USD", "total": nil}}}, row{0, 1, 1}},
			{"count_left_out_and_restored", 1, map[string]any{"total_turns": 1, "missing_turns": 0, "by_currency": []any{map[string]any{"currency": "USD", "total": 0.1}}}, row{1, 0, 1}},
			{"restored_for_two_turns", 2, map[string]any{"total_turns": 2, "missing_turns": 0, "by_currency": []any{map[string]any{"currency": "USD", "total": 0.1}}}, row{2, 0, 2}},
			{"reported_without_total_turns", 2, map[string]any{"reported_turns": 1, "missing_turns": 0}, row{1, 1, 2}},
			{"amount_proves_a_reported_turn", 2, map[string]any{"by_currency": []any{map[string]any{"currency": "USD", "total": 0.1, "reported_turns": 1}}}, row{1, 1, 2}},
			{"amount_without_value_proves_nothing", 1, map[string]any{"by_currency": []any{map[string]any{"currency": "USD", "total": nil, "reported_turns": 1}}}, row{0, 1, 1}},
			{"reported_on_every_turn", 2, map[string]any{"reported_turns": 2, "missing_turns": 0}, row{2, 0, 2}},
			{"only_currency_rows_with_evidence_count", 3, map[string]any{"by_currency": []any{
				map[string]any{"currency": "EUR", "total": 0, "reported_turns": 1},
				map[string]any{"currency": "USD", "overflow": true, "reported_turns": 1},
				map[string]any{"currency": "GBP", "total": nil, "reported_turns": 1},
			}}, row{2, 1, 3}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := loadedUsage(t, map[string]any{"acp_turns": tc.turns, "cost": tc.cost}).Cost
				if c.ReportedTurns != tc.want.reported || c.MissingTurns != tc.want.missing || c.TotalTurns != tc.want.total {
					t.Fatalf("cost reconciled to reported=%d missing=%d total_turns=%d, want reported=%d missing=%d total_turns=%d",
						c.ReportedTurns, c.MissingTurns, c.TotalTurns, tc.want.reported, tc.want.missing, tc.want.total)
				}
			})
		}
	})

	// A sparse cost summary used to show 1/2 coverage even though one turn
	// reported USD and another reported EUR. Prior sparse rows had at most
	// one currency with a known count, so max and sum gave the same result.
	t.Run("sparse_summary_two_currencies", func(t *testing.T) {
		usage := rawUsageOfTurns(2)
		usage["cost"] = map[string]any{
			"missing_turns": 0,
			"by_currency": []any{
				map[string]any{"currency": "EUR", "total": 0.2, "reported_turns": 1},
				map[string]any{"currency": "USD", "total": 0.1, "reported_turns": 1},
			},
		}
		dir := t.TempDir()
		writeRaw(t, dir, "request.json", rawRequest(rawFirst, map[string]any{"usage": usage, "agents": []any{rawGroup("M", map[string]any{"usage": usage})}}))
		rep := loadAndAnalyzeDir(t, dir)
		cost := modelUsageAsExported(t, rep).Usage.Cost
		if cost.ReportedTurns != 2 || cost.MissingTurns != 0 || cost.TotalTurns != 2 || len(cost.ByCurrency) != 2 {
			t.Fatalf("one turn per currency must cover both turns: %+v", cost)
		}
		for _, output := range []string{modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
			markdownSection(efficiency.FormatMarkdown(rep), "5")} {
			assertContainsAll(t, "report", output, "EUR 0.2000 (1 ходов)", "USD 0.1000 (1 ходов)")
			assertLacksAll(t, "report", output, "покрытие 1/2")
		}
	})

	// The gap must stay visible after a merge with a complete turn, whichever
	// report the analysis merges first.
	for _, sparseFirst := range []bool{true, false} {
		name := map[bool]string{true: "gap_merged_before_full_turn", false: "gap_merged_after_full_turn"}[sparseFirst]
		t.Run(name, func(t *testing.T) { assertGapStaysVisibleWhenMerged(t, sparseFirst) })
	}
}

// assertGapStaysVisibleWhenMerged merges one report whose counter row and
// cost state a turn without a value with one complete turn. File names
// decide which report the analysis meets first.
func assertGapStaysVisibleWhenMerged(t *testing.T, sparseFirst bool) {
	t.Helper()
	dir := t.TempDir()
	sparseUsage := map[string]any{
		"acp_turns":    1,
		"input_tokens": map[string]any{"total": nil, "total_turns": 1},
		"cost":         map[string]any{"total_turns": 1},
	}
	sparse := rawRequest(rawFirst, map[string]any{
		"flow": map[string]any{"state": "done"}, "usage": sparseUsage, "agents": []any{rawGroup("M", map[string]any{"usage": sparseUsage})},
	})
	full := rawRequest(rawSecond, map[string]any{
		"flow": map[string]any{"state": "done"}, "usage": rawUsageWithCost(), "agents": []any{rawGroup("M", map[string]any{"usage": rawUsageWithCost()})},
	})
	if sparseFirst {
		writeRaw(t, dir, "a-sparse.json", sparse)
		writeRaw(t, dir, "b-full.json", full)
	} else {
		writeRaw(t, dir, "a-full.json", full)
		writeRaw(t, dir, "b-sparse.json", sparse)
	}
	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Models) != 1 {
		t.Fatalf("expected one model group: %+v", rep.Models)
	}
	u := rep.Models[0].Usage
	if c := u.InputTokens; c.Total == nil || *c.Total != 10 || c.ReportedTurns != 1 || c.MissingTurns != 1 || c.TotalTurns != 2 {
		t.Errorf("the turn without a value must stay missing in the merged coverage: %+v", c)
	}
	if c := u.Cost; c.ReportedTurns != 1 || c.MissingTurns != 1 || c.TotalTurns != 2 {
		t.Errorf("the turn without cost must stay missing in the merged coverage: %+v", c)
	}
	assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
		"input: 10 (неполн. 1/2)",
		"стоимость: USD 0.1000 (1 ходов) [покрытие 1/2]",
		"total и счётчики: не проверено",
	)
}

// TestRound5GroupReliabilityNeedsEveryTurn covers bugs+impl-3: a saved group
// whose reliability carries the counters but no total_turns, a zero one, or
// one below the turns of the group. The visible failure is
// reliability_exported true next to «собственных ходов группы: нет данных»,
// or zeros of the group's own turns shown for turns they do not cover.
func TestRound5GroupReliabilityNeedsEveryTurn(t *testing.T) {
	// rawZeroReliability carries every counter for one turn, the one turn of
	// the group. Each case below removes or changes one thing in it.
	withoutCounters := rawZeroReliability()
	for _, name := range []string{"failed_starts", "stalled_turns", "timeouts", "interruptions"} {
		delete(withoutCounters, name)
	}
	zeroTurns, noTurns := rawZeroReliability(), rawZeroReliability()
	zeroTurns["total_turns"], noTurns["total_turns"] = 0, nil
	for _, tc := range []struct {
		name        string
		reliability map[string]any
		exported    bool
	}{
		{"every_turn", rawZeroReliability(), true},
		{"zero_total_turns", zeroTurns, false},
		{"without_total_turns", noTurns, false},
		{"without_failure_counters", withoutCounters, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			doc := rawRequest(rawFirst, rawReportedFields("done", rawLive(0), nil))
			doc["agents"] = []any{rawGroup("M", map[string]any{"reliability": tc.reliability})}
			writeRaw(t, dir, "request.json", doc)
			rep := loadAndAnalyzeDir(t, dir)
			if len(rep.Models) != 1 {
				t.Fatalf("expected one model group: %+v", rep.Models)
			}
			if rep.Models[0].ReliabilityExported != tc.exported {
				t.Errorf("reliability_exported=%t, want %t", rep.Models[0].ReliabilityExported, tc.exported)
			}
			own := "; собственных ходов группы: нет данных"
			if tc.exported {
				own = "; собственных ходов группы: блокировки: 0, сбои: 0"
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), own)
			rawJSONContains(t, rep, fmt.Sprintf(`"reliability_exported": %t`, tc.exported))
		})
	}
}

func TestRestoredCurrencyCountSurvivesMerge(t *testing.T) {
	usage := rawUsageOfTurns(2)
	usage["cost"] = map[string]any{
		"total_turns": 2, "missing_turns": 0,
		"by_currency": []any{map[string]any{"currency": "USD", "total": 0.1}},
	}
	dir := t.TempDir()
	writeRaw(t, dir, "a.json", rawRequest(rawFirst, map[string]any{"usage": usage, "agents": []any{rawGroup("M", map[string]any{"usage": usage})}}))
	for i, label := range []string{"USD 0.1000 (2 ходов)", "USD 0.2000 (3 ходов)"} {
		turns := i + 2
		if turns == 3 {
			full := rawUsageWithCost()
			writeRaw(t, dir, "b.json", rawRequest(rawSecond, map[string]any{"usage": full, "agents": []any{rawGroup("M", map[string]any{"usage": full})}}))
		}
		rep := loadAndAnalyzeDir(t, dir)
		cost := modelUsageAsExported(t, rep).Usage.Cost
		if cost.ReportedTurns != turns || len(cost.ByCurrency) != 1 || cost.ByCurrency[0].ReportedTurns != turns {
			t.Fatalf("want %d USD turns, got %+v", turns, cost)
		}
		assertContainsAll(t, "text", efficiency.FormatText(rep), label)
		assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep), label)
	}
}
