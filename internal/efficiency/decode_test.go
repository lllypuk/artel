package efficiency_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
)

// The tests of this file write raw JSON. The Go wire types cannot express a
// section that a saved report left out, because marshalling writes every
// field, so whether a section was exported can only be learned where the
// saved bytes are loaded.

const (
	rawProject = "11111111-1111-4111-8111-111111111111"
	rawFirst   = "92929292-1111-4111-8111-111111111111"
	rawSecond  = "92929292-2222-4222-8222-222222222222"
	rawLabel   = "M · x · p · default"
)

const (
	unknownText    = "нет данных"
	knownOwnerHelp = "в 0 из 1 запр. (решения владельца: 0, сообщения владельца: 0)"
	knownBlocks    = "запросов с блокировками: 0, со сбоями: 0; ходов всех ролей этих запросов: блокировки: 0, сбои: 0"
)

func rawZeroAutonomy() map[string]any {
	return map[string]any{"owner_decisions_asked": 0, "owner_decisions_answered": 0, "owner_messages": 0, "confirmed_operational_recoveries": 0}
}

func rawZeroReliability() map[string]any {
	return map[string]any{"total_turns": 1, "blocked_turns": 0, "failed_starts": 0, "stalled_turns": 0, "timeouts": 0, "interruptions": 0}
}

func rawLive(blocked int) map[string]any {
	return map[string]any{"counts": map[string]any{"blocked_requests": blocked}}
}

// rawCounter is the row of one turn. A nil total was not reported on it.
func rawCounter(total *int64) map[string]any {
	reported, missing := 0, 1
	if total != nil {
		reported, missing = 1, 0
	}
	return map[string]any{"total": total, "reported_turns": reported, "missing_turns": missing, "total_turns": 1}
}

// rawUsage is the usage of one turn that reported input and total of ten tokens.
func rawUsage() map[string]any {
	return map[string]any{"acp_turns": 1, "input_tokens": rawCounter(int64Ptr(10)), "total_tokens": rawCounter(int64Ptr(10))}
}

func rawAgents(usage map[string]any, group map[string]any) []any {
	saved := map[string]any{"key": map[string]any{"role": "developer", "adapter": "x", "profile_key": "p", "configured_model": "M"}, "usage": usage}
	for name, value := range group {
		saved[name] = value
	}
	return []any{saved}
}

// rawZeroGroup is the saved group of one completed turn with a known duration
// and exported block and failure counters.
func rawZeroGroup() map[string]any {
	return map[string]any{
		"reliability": rawZeroReliability(),
		"effort":      map[string]any{"claimed_turns": 1, "known_duration_turns": 1, "total_ms": 60000, "wall_clock_active_ms": 60000},
	}
}

// rawRequest is a saved request with only the fields the loader requires plus
// the given ones: a window, a flow object, rework_returns, one ACP turn and
// one developer group M with one turn that reported no token counter.
func rawRequest(requestID string, fields map[string]any) map[string]any {
	doc := map[string]any{
		"project_id": rawProject,
		"request_id": requestID,
		"window":     map[string]any{"as_of": "2026-12-14T12:00:00Z", "from": nil, "to": nil},
		"flow":       map[string]any{},
		"quality":    map[string]any{"rework_returns": 0},
		"usage":      map[string]any{"acp_turns": 1},
		"agents":     rawAgents(map[string]any{"acp_turns": 1}, nil),
	}
	for name, value := range fields {
		doc[name] = value
	}
	return doc
}

// rawReportedFields exports the state, explicit zero help and failures, and
// ten tokens on the single turn of the request and of its group. A nil live
// count is not exported.
func rawReportedFields(state string, live map[string]any, cost map[string]any) map[string]any {
	usage := rawUsage()
	if cost != nil {
		usage["cost"] = cost
	}
	return map[string]any{
		"live":        live,
		"flow":        map[string]any{"state": state},
		"autonomy":    rawZeroAutonomy(),
		"reliability": rawZeroReliability(),
		"usage":       usage,
		"agents":      rawAgents(usage, rawZeroGroup()),
	}
}

func writeRaw(t *testing.T, dir, name string, doc map[string]any) {
	t.Helper()
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// requestTextBlock returns the lines of one request of the text report.
func requestTextBlock(requests, label string) string {
	start := strings.Index(requests, "- "+label+" [")
	if start < 0 {
		return ""
	}
	var out []string
	for i, line := range strings.Split(requests[start:], "\n") {
		if i > 0 && !strings.HasPrefix(line, "  ") {
			break
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// TestUnexportedResultsStayUnknownNextToReportedOnes loads two saved requests
// of one model group through the raw JSON boundary. The first carries only what
// the loader requires, the second explicit zeros and ten tokens. The visible
// failure is the missing fields of the first request read as known zeros and
// its turn left out of the counter coverage: a group of two turns that shows
// every result known twice and its tokens reported on 1/1.
func TestUnexportedResultsStayUnknownNextToReportedOnes(t *testing.T) {
	oneTurnCost := map[string]any{
		"by_currency":    []any{map[string]any{"currency": "USD", "total": 0.1, "reported_turns": 1}},
		"reported_turns": 1, "missing_turns": 0, "total_turns": 1,
	}
	for _, tc := range []struct {
		name                      string
		cost                      map[string]any
		costReported, costMissing int
		costCell                  string
	}{
		{"cost_nowhere", nil, 0, 2, "нет данных (0/2)"},
		{"cost_on_one_turn", oneTurnCost, 1, 1, "USD 0.1000 (1 ходов) [покрытие 1/2]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "sparse.json", rawRequest(rawFirst, nil))
			writeRaw(t, dir, "reported.json", rawRequest(rawSecond, rawReportedFields("done", rawLive(0), tc.cost)))
			rep := loadAndAnalyzeDir(t, dir)
			if len(rep.Models) != 1 || len(rep.Requests) != 2 {
				t.Fatalf("expected one model group over two requests: %+v", rep.Requests)
			}
			assertSplitPresenceJSON(t, rep, tc.costReported, tc.costMissing)
			assertSplitPresenceText(t, rep, tc.costCell)
		})
	}
}

func assertSplitPresenceJSON(t *testing.T, rep *efficiency.AnalysisReport, costReported, costMissing int) {
	t.Helper()
	m := rep.Models[0]
	ro := m.Requests
	if ro.Count != 2 || ro.StateKnownRequests != 1 || ro.ClosedRequests != 1 || ro.BlockedRequests != 0 || ro.OtherRequests != 0 ||
		ro.OwnerHelp != (efficiency.OwnerHelpOutcome{KnownRequests: 1}) || ro.BlocksFailures != (efficiency.BlocksFailuresOutcome{KnownRequests: 1}) {
		t.Errorf("results of the request that left its fields out must not count as known zeros: %+v", ro)
	}
	assertSplitCoverageJSON(t, m, costReported, costMissing)
	assertRequestFlags(t, findRequest(t, rep, rawFirst), false)
	assertRequestFlags(t, findRequest(t, rep, rawSecond), true)
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "json", string(raw),
		`"state_known": false`,
		`"owner_help_known": false`,
		`"blocks_failures_known": false`,
		`"total_composition": "unknown"`,
		`"reliability_exported": false`,
	)
}

// assertSplitCoverageJSON checks that the turn of the report without counters
// counts as missing in every coverage of the group.
func assertSplitCoverageJSON(t *testing.T, m efficiency.ModelBreakdown, costReported, costMissing int) {
	t.Helper()
	if c := m.Usage.InputTokens; *c.Total != 10 || c.ReportedTurns != 1 || c.MissingTurns != 1 || c.TotalTurns != 2 {
		t.Errorf("the turn without the counter must count in the coverage: %+v", c)
	}
	if c := m.Usage.OutputTokens; c.Total != nil || c.TotalTurns != 2 || c.MissingTurns != 2 {
		t.Errorf("a counter reported on no turn covers both turns as missing: %+v", c)
	}
	if c := m.Usage.Cost; c.TotalTurns != 2 || c.ReportedTurns != costReported || c.MissingTurns != costMissing {
		t.Errorf("cost coverage must count the turn without cost: %+v", c)
	}
	if m.TotalComposition != efficiency.TotalCompositionUnknown || m.ReliabilityExported {
		t.Errorf("one reported turn proves no comparison and no own failures: composition=%q reliability_exported=%t", m.TotalComposition, m.ReliabilityExported)
	}
	e := m.Effort
	if e.TotalMS == nil || *e.TotalMS != 60000 || e.KnownDurationTurns == nil || *e.KnownDurationTurns != 1 || e.UnknownDurationTurns == nil || *e.UnknownDurationTurns != 1 || e.WallClockActiveMS != nil {
		t.Errorf("the duration of the turn without effort is unknown: %+v", e)
	}
}

// assertRequestFlags checks that a request reports its results as known only
// where their fields were exported, its own token coverage included.
func assertRequestFlags(t *testing.T, r *efficiency.RequestAnalysis, known bool) {
	t.Helper()
	if r.StateKnown != known || r.OwnerHelpKnown != known || r.BlocksFailuresKnown != known {
		t.Errorf("request %s: known flags must all be %t: state=%t owner_help=%t blocks=%t",
			r.RequestID, known, r.StateKnown, r.OwnerHelpKnown, r.BlocksFailuresKnown)
	}
	if c := r.Usage.InputTokens; (c.Total != nil) != known || c.ReportedTurns != boolInt(known) || c.TotalTurns != 1 || c.MissingTurns != 1-boolInt(known) {
		t.Errorf("request %s must count its turn as reported only where the counter was: %+v", r.RequestID, c)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func assertSplitPresenceText(t *testing.T, rep *efficiency.AnalysisReport, costCell string) {
	t.Helper()
	text := efficiency.FormatText(rep)
	block := modelTextBlock(sectionText(text, modelSectionHeading), rawLabel)
	assertContainsAll(t, "sparse next to reported", block,
		"запросов: 2, ходов: 2, активное время: 1 мин 0 с (известно для 1 из 2 ходов)",
		"input: 10 (неполн. 1/2), output: нет данных (0/2)",
		"стоимость: "+costCell,
		"total и счётчики: не проверено: total или отдельные счётчики известны не по всем ходам либо переполнены",
		"исходы тех же запросов (2): закрыт: 1, блокировка: 0, прочие: 0 (известно по 1 из 2 запр.)",
		"помощь владельца: в 0 из 1 запр. (решения владельца: 0, сообщения владельца: 0) (известно по 1 из 2 запр.)",
		"блокировки и сбои: запросов с блокировками: 0, со сбоями: 0 (известно по 1 из 2 запр.); ходов всех ролей этих запросов: блокировки: 0, сбои: 0; собственных ходов группы: нет данных",
	)
	assertLacksAll(t, "sparse next to reported", block, "прочие: 1", "в 0 из 2 запр.", "собственных ходов группы: блокировки: 0")

	requests := sectionText(text, "2. Сводка по запросам")
	assertContainsAll(t, "sparse request", requestTextBlock(requests, rawFirst),
		"не выгружено: состояние запроса (flow.state, для открытого запроса — live.counts.blocked_requests), помощь владельца, блокировки и сбои",
		"input=нет данных (0/1)",
	)
	assertLacksAll(t, "reported request", requestTextBlock(requests, rawSecond), "не выгружено")

	md := efficiency.FormatMarkdown(rep)
	assertContainsAll(t, "markdown", md,
		"| "+rawLabel+" | 2 | 2 | 1 мин 0 с (известно для 1 из 2 ходов) | 10 (неполн. 1/2) | нет данных (0/2) |",
		"| 10 (неполн. 1/2) | "+costCell+" |",
		"| "+rawLabel+" | 2 | закрыт: 1, блокировка: 0, прочие: 0 (известно по 1 из 2 запр.) | нет данных | нет данных | 0 |",
		"| в 0 из 1 запр. (решения владельца: 0, сообщения владельца: 0) (известно по 1 из 2 запр.) |",
		"| запросов с блокировками: 0, со сбоями: 0 (известно по 1 из 2 запр.); ходов всех ролей этих запросов: блокировки: 0, сбои: 0; собственных ходов группы: нет данных |",
	)
	assertLacksAll(t, "markdown", md, "| закрыт: 1, блокировка: 0, прочие: 1 |", "| в 0 из 2 запр.")
}

// presenceCase is one saved request and the results it must produce. A field
// of 1 is known for the request, of 0 unknown.
type presenceCase struct {
	name      string
	fields    map[string]any
	state     int
	closed    int
	ownerHelp int
	blocks    int
	ownBlocks int
}

func (c presenceCase) stateCell() string {
	if c.state == 0 {
		return unknownText
	}
	return fmt.Sprintf("закрыт: %d, блокировка: 0, прочие: %d", c.closed, 1-c.closed)
}

func (c presenceCase) ownerHelpCell() string {
	if c.ownerHelp == 0 {
		return unknownText
	}
	return knownOwnerHelp
}

// blocksCell is the same line the text and Markdown print for the blocks and
// failures of the request and of the group's own turns.
// blocksCell is the same line the text and Markdown print for the blocks and
// failures. The request and the turns of the group are each shown on their
// own evidence.
func (c presenceCase) blocksCell() string {
	own := "собственных ходов группы: " + unknownText
	if c.ownBlocks == 1 {
		own = "собственных ходов группы: блокировки: 0, сбои: 0"
	}
	switch {
	case c.blocks == 0 && c.ownBlocks == 0:
		return unknownText
	case c.blocks == 0:
		return "запросов с блокировками: " + unknownText + "; " + own
	default:
		return knownBlocks + "; " + own
	}
}

func (c presenceCase) assertJSON(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	ro := rep.Models[0].Requests
	if ro.Count != 1 || ro.StateKnownRequests != c.state || ro.ClosedRequests != c.closed || ro.BlockedRequests != 0 || ro.OtherRequests != c.state-c.closed ||
		ro.OwnerHelp.KnownRequests != c.ownerHelp || ro.BlocksFailures.KnownRequests != c.blocks ||
		ro.OwnerHelp.HelpedRequests != 0 || ro.BlocksFailures.BlockedRequests != 0 || ro.BlocksFailures.FailedRequests != 0 {
		t.Errorf("state %d, owner help %d and blocks %d must be known only where exported, with measured zeros: %+v", c.state, c.ownerHelp, c.blocks, ro)
	}
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "json", string(raw),
		fmt.Sprintf(`"state_known": %t`, c.state == 1),
		fmt.Sprintf(`"owner_help_known": %t`, c.ownerHelp == 1),
		fmt.Sprintf(`"blocks_failures_known": %t`, c.blocks == 1),
		fmt.Sprintf(`"reliability_exported": %t`, c.ownBlocks == 1),
	)
}

func (c presenceCase) assertRendered(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	block := modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel)
	assertContainsAll(t, "text", block,
		"исходы тех же запросов (1): "+c.stateCell(),
		"помощь владельца: "+c.ownerHelpCell(),
		"блокировки и сбои: "+c.blocksCell(),
	)
	assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep),
		fmt.Sprintf("| %s | 1 | %s | нет данных | нет данных | 0 | %s | %s | по одной модели на роль в каждом запросе |",
			rawLabel, c.stateCell(), c.ownerHelpCell(), c.blocksCell()),
	)
}

// TestExplicitZeroAndMissingLeafAreToldApart loads one saved request at a
// time through the raw JSON boundary. The visible failure is a null counter or
// an empty section taken for a measured zero, or an old export without a
// section rejected instead of being read as unknown.
func TestExplicitZeroAndMissingLeafAreToldApart(t *testing.T) {
	nullAutonomy := rawReportedFields("done", rawLive(0), nil)
	nullAutonomy["autonomy"] = map[string]any{"owner_decisions_asked": 0, "owner_decisions_answered": nil, "owner_messages": 0, "confirmed_operational_recoveries": 0}
	noCounters := rawReportedFields("done", rawLive(0), nil)
	noCounters["reliability"] = map[string]any{"total_turns": 1}
	// Reliability counters without the turn count they cover.
	noTurnCount := rawReportedFields("done", rawLive(0), nil)
	noTurnCount["reliability"] = map[string]any{"blocked_turns": 0, "failed_starts": 0, "stalled_turns": 0, "timeouts": 0, "interruptions": 0}
	// Two turns of the request, with reliability for one of them. The group
	// itself carries its counters for both of its turns.
	fewerTurns := rawReportedFields("done", rawLive(0), nil)
	twoTurns := map[string]any{
		"acp_turns":    2,
		"input_tokens": map[string]any{"total": 20, "reported_turns": 2, "missing_turns": 0, "total_turns": 2},
		"total_tokens": map[string]any{"total": 20, "reported_turns": 2, "missing_turns": 0, "total_turns": 2},
	}
	twoTurnReliability := map[string]any{"total_turns": 2, "blocked_turns": 0, "failed_starts": 0, "stalled_turns": 0, "timeouts": 0, "interruptions": 0}
	fewerTurns["usage"] = twoTurns
	fewerTurns["agents"] = rawAgents(twoTurns, map[string]any{
		"reliability": twoTurnReliability,
		"effort":      map[string]any{"claimed_turns": 2, "known_duration_turns": 2, "total_ms": 120000},
	})
	// A window that ended in the past: the state of its last day is read
	// from flow.state alone.
	historical := map[string]any{"as_of": "2026-12-14T12:00:00Z", "from": nil, "to": "2026-12-14T11:00:00Z"}
	historicalUnknown := rawReportedFields("unknown_state", nil, nil)
	historicalUnknown["window"] = historical
	historicalOpen := rawReportedFields("in_progress", nil, nil)
	historicalOpen["window"] = historical
	exported := []presenceCase{
		{"explicit_zeros", rawReportedFields("done", rawLive(0), nil), 1, 1, 1, 1, 1},
		{"open_with_live_count", rawReportedFields("in_progress", rawLive(0), nil), 1, 0, 1, 1, 1},
		{"open_without_live_count", rawReportedFields("in_progress", nil, nil), 0, 0, 1, 1, 1},
		{"closed_without_live_count", rawReportedFields("done", nil, nil), 1, 1, 1, 1, 1},
		{"empty_state", rawReportedFields("", rawLive(0), nil), 0, 0, 1, 1, 1},
		{"unknown_state", rawReportedFields("unknown_state", rawLive(0), nil), 0, 0, 1, 1, 1},
		{"historical_unknown_state", historicalUnknown, 0, 0, 1, 1, 1},
		{"historical_known_state", historicalOpen, 1, 0, 1, 1, 1},
		{"null_owner_counter", nullAutonomy, 1, 1, 0, 1, 1},
		{"reliability_without_counters", noCounters, 1, 1, 1, 0, 1},
		{"reliability_without_total_turns", noTurnCount, 1, 1, 1, 0, 1},
		{"reliability_for_fewer_turns", fewerTurns, 1, 1, 1, 0, 1},
		{"nothing_exported", nil, 0, 0, 0, 0, 0},
	}
	for _, tc := range exported {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "request.json", rawRequest(rawFirst, tc.fields))
			rep := loadAndAnalyzeDir(t, dir)
			if len(rep.Models) != 1 || len(rep.Requests) != 1 {
				t.Fatalf("an export with left-out fields must still load: %+v", rep.Requests)
			}
			tc.assertJSON(t, rep)
			tc.assertRendered(t, rep)
		})
	}
}

// TestWireDecodingStaysStrict keeps the rejection of unknown fields now that
// a request, a group and a usage decode through their own methods.
func TestWireDecodingStaysStrict(t *testing.T) {
	top := rawRequest(rawFirst, nil)
	top["unexpected"] = 1
	usage := rawRequest(rawFirst, map[string]any{"usage": map[string]any{"acp_turns": 1, "unexpected": 1}})
	group := rawRequest(rawFirst, map[string]any{"agents": rawAgents(map[string]any{"acp_turns": 1}, map[string]any{"unexpected": 1})})
	for _, tc := range []struct {
		name string
		doc  map[string]any
	}{{"report", top}, {"usage", usage}, {"group", group}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeRaw(t, dir, "request.json", tc.doc)
			if _, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{dir}}); err == nil {
				t.Errorf("unknown field in %s accepted", tc.name)
			}
		})
	}
}

// TestResultPresenceAcrossWindowsOfOneRequest covers a request saved as two
// windows of which one leaves its result fields out. The visible failure is a
// zero summed over both windows read as a result of the whole request.
func TestResultPresenceAcrossWindowsOfOneRequest(t *testing.T) {
	for _, sparse := range []string{"early", "late"} {
		t.Run("without_result_fields_in_"+sparse, func(t *testing.T) {
			dir := t.TempDir()
			early := rawRequest(rawFirst, map[string]any{"window": map[string]any{"as_of": "2026-12-14T11:00:00Z", "from": nil, "to": nil}})
			early["flow"] = map[string]any{"state": "in_progress"}
			late := rawRequest(rawFirst, map[string]any{"window": map[string]any{"as_of": "2026-12-14T12:00:00Z", "from": "2026-12-14T11:00:00Z", "to": "2026-12-14T12:00:00Z"}})
			late["flow"] = map[string]any{"state": "done"}
			// Only the later window reports tokens; only the other one exports
			// owner help and reliability.
			late["usage"], late["agents"] = rawUsage(), rawAgents(rawUsage(), nil)
			exported := early
			if sparse == "early" {
				exported = late
			}
			exported["autonomy"], exported["reliability"] = rawZeroAutonomy(), rawZeroReliability()
			writeRaw(t, dir, "early.json", early)
			writeRaw(t, dir, "late.json", late)

			rep := loadAndAnalyzeDir(t, dir)
			if len(rep.Requests) != 1 || len(rep.Models) != 1 {
				t.Fatalf("two windows must stay one request: %+v", rep.Requests)
			}
			r := rep.Requests[0]
			if !r.StateKnown || r.OwnerHelpKnown || r.BlocksFailuresKnown {
				t.Errorf("a window without the fields must keep its result unknown: state=%t owner_help=%t blocks=%t", r.StateKnown, r.OwnerHelpKnown, r.BlocksFailuresKnown)
			}
			ro := rep.Models[0].Requests
			if ro.Count != 1 || ro.StateKnownRequests != 1 || ro.ClosedRequests != 1 || ro.OwnerHelp.KnownRequests != 0 || ro.BlocksFailures.KnownRequests != 0 {
				t.Errorf("results summed over both windows: %+v", ro)
			}
			if c := rep.Models[0].Usage.InputTokens; *c.Total != 10 || c.TotalTurns != 2 || c.MissingTurns != 1 || rep.Models[0].TotalComposition != efficiency.TotalCompositionUnknown {
				t.Errorf("the turn of the window without counters must stay missing: %+v", c)
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
				"input: 10 (неполн. 1/2)",
				"исходы тех же запросов (1): закрыт: 1, блокировка: 0, прочие: 0",
				"помощь владельца: нет данных",
				"блокировки и сбои: нет данных",
			)
			assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep),
				"| "+rawLabel+" | 1 | закрыт: 1, блокировка: 0, прочие: 0 | нет данных | нет данных | 0 | нет данных | нет данных | по одной модели на роль в каждом запросе |",
			)
		})
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// TestGroupEffortWithoutDurationsLeavesTurnsUnknown covers the effort section
// of a saved group. The visible failure is an effort that states no duration
// read as turns without length, which makes the active time of a model known
// for some of its turns look complete, or its claimed turns and setup time
// dropped when the count of unknown durations is filled in.
func TestGroupEffortWithoutDurationsLeavesTurnsUnknown(t *testing.T) {
	// An effort that states no setup time states none after a merge either.
	// The earlier expectation here was a zero that the merge made up; no
	// report stated it, and a reader would take it for a measurement.
	noSetup := (*int64)(nil)
	for _, tc := range []struct {
		name           string
		effort         map[string]any
		known, unknown int
		claimed        int
		setupMS        *int64
	}{
		{"no_section", nil, 0, 1, 0, noSetup},
		{"empty_object", map[string]any{}, 0, 1, 0, noSetup},
		{"null_total_without_counts", map[string]any{"total_ms": nil}, 0, 1, 0, noSetup},
		{"stated_unknown", map[string]any{"total_ms": nil, "known_duration_turns": 0, "unknown_duration_turns": 1}, 0, 1, 0, noSetup},
		{"stated_total", map[string]any{"total_ms": 60000, "known_duration_turns": 1, "unknown_duration_turns": 0}, 1, 0, 0, noSetup},
		{"counts_without_duration", map[string]any{"claimed_turns": 1, "overlapping_turns": 1, "setup_ms": 2000, "setup_known_turns": 1}, 0, 1, 1, int64Ptr(2000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			group := map[string]any{}
			if tc.effort != nil {
				group["effort"] = tc.effort
			}
			writeRaw(t, dir, "request.json", rawRequest(rawFirst, map[string]any{"agents": rawAgents(map[string]any{"acp_turns": 1}, group)}))
			rep := loadAndAnalyzeDir(t, dir)
			e := rep.Models[0].Effort
			if derefInt(e.KnownDurationTurns) != tc.known || derefInt(e.UnknownDurationTurns) != tc.unknown || e.ClaimedTurns != tc.claimed || !sameInt64Ptr(e.SetupMS, tc.setupMS) {
				t.Errorf("effort must state %d known and %d unknown durations, %d claimed turns and setup %v ms: %+v", tc.known, tc.unknown, tc.claimed, tc.setupMS, e)
			}
			want := "активное время: нет данных"
			if tc.known == 1 {
				want = "активное время: 1 мин 0 с"
			}
			assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
				"запросов: 1, ходов: 1, "+want)
		})
	}

	t.Run("stated_fields_survive_a_merge", func(t *testing.T) {
		dir := t.TempDir()
		// One turn states its claimed turn and setup time but no duration.
		writeRaw(t, dir, "a-counts.json", rawRequest(rawFirst, map[string]any{"agents": []any{rawGroup("M", map[string]any{
			"effort": map[string]any{"claimed_turns": 1, "overlapping_turns": 1, "setup_ms": 2000, "setup_known_turns": 1},
		})}}))
		// The turn of another request of the same model states everything.
		writeRaw(t, dir, "b-full.json", rawRequest(rawSecond, map[string]any{
			"agents": []any{rawGroup("M", map[string]any{"effort": map[string]any{
				"claimed_turns": 1, "overlapping_turns": 1, "known_duration_turns": 1, "setup_known_turns": 1,
				"total_ms": 30000, "setup_ms": 2000,
			}})},
		}))
		rep := loadAndAnalyzeDir(t, dir)
		if e := rep.Models[0].Effort; e.ClaimedTurns != 2 || e.SetupMS == nil || *e.SetupMS != 4000 || e.TotalMS == nil || *e.TotalMS != 30000 ||
			derefInt(e.KnownDurationTurns) != 1 || derefInt(e.UnknownDurationTurns) != 1 {
			t.Fatalf("claimed turns and setup time of the turn without a duration are kept in the merge: %+v", e)
		}
		assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel),
			"активное время: 30.0 с (известно для 1 из 2 ходов)")
	})
}

// A stale known count with no milliseconds previously counted the same turn
// twice or hid it from coverage. Earlier fixtures with missing total_ms did
// not also have a positive known count.
func TestGroupEffortCountWithoutMillisecondsStaysUnknown(t *testing.T) {
	for _, gap := range []struct {
		name   string
		effort map[string]any
	}{
		{"unknown_count_omitted", map[string]any{"known_duration_turns": 1}},
		{"unknown_count_zero", map[string]any{"known_duration_turns": 1, "unknown_duration_turns": 0}},
	} {
		for _, gapFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/gap_first=%t", gap.name, gapFirst), func(t *testing.T) {
				groups := []groupTurns{{gap.effort, 1}, {rawEffort(60000), 1}}
				if !gapFirst {
					groups[0], groups[1] = groups[1], groups[0]
				}
				rep := loadAndAnalyzeDir(t, writeGroupTurns(t, groups))
				e := modelEffortAsExported(t, rep)
				if !sameInt64Ptr(e.TotalMS, int64Ptr(60000)) || derefInt(e.KnownDurationTurns) != 1 || derefInt(e.UnknownDurationTurns) != 1 || !e.DurationIncomplete {
					t.Fatalf("effort: got %d measured and %d unknown turns, duration %v, incomplete=%t; want 1 measured and 1 unknown, 60000 ms",
						derefInt(e.KnownDurationTurns), derefInt(e.UnknownDurationTurns), e.TotalMS, e.DurationIncomplete)
				}
				want := "1 мин 0 с (известно для 1 из 2 ходов)"
				assertContainsAll(t, "text", modelTextBlock(sectionText(efficiency.FormatText(rep), modelSectionHeading), rawLabel), "активное время: "+want+"\n")
				assertContainsAll(t, "markdown", markdownSection(efficiency.FormatMarkdown(rep), "5"), "| "+want+" |")
			})
		}
	}
}
