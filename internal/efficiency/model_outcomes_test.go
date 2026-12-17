package efficiency_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

// usageCounter builds a saved counter. A nil total means the adapter never
// reported the field on any turn.
func usageCounter(total *int64, reported, turns int) store.UsageCounter {
	return store.UsageCounter{Total: total, ReportedTurns: reported, MissingTurns: turns - reported, TotalTurns: turns}
}

// tokenFixture holds the token counters of one agent group. A nil counter was
// not reported by the adapter; a pointer to zero is a measured zero.
type tokenFixture struct {
	input, output, cachedRead, cachedWrite, thought, total *int64
	cost                                                   []store.CurrencyCost
}

func (f tokenFixture) usage(turns int) store.UsageMetrics {
	reported := func(v *int64) int {
		if v == nil {
			return 0
		}
		return turns
	}
	costReported := 0
	if len(f.cost) > 0 {
		costReported = f.cost[0].ReportedTurns
	}
	return store.UsageMetrics{
		ACPTurns:          turns,
		ModelCalls:        usageCounter(nil, 0, turns),
		InputTokens:       usageCounter(f.input, reported(f.input), turns),
		OutputTokens:      usageCounter(f.output, reported(f.output), turns),
		CachedReadTokens:  usageCounter(f.cachedRead, reported(f.cachedRead), turns),
		CachedWriteTokens: usageCounter(f.cachedWrite, reported(f.cachedWrite), turns),
		ThoughtTokens:     usageCounter(f.thought, reported(f.thought), turns),
		TotalTokens:       usageCounter(f.total, reported(f.total), turns),
		Cost:              store.UsageCostSummary{ByCurrency: f.cost, ReportedTurns: costReported, MissingTurns: turns - costReported, TotalTurns: turns},
	}
}

func modelGroup(key store.AgentGroupKey, turns int, f tokenFixture, rel store.ReliabilityMetrics, ms int64) store.AgentGroupStats {
	effort := store.EffortMetric{ClaimedTurns: turns, KnownDurationTurns: turns, TotalMS: int64Ptr(ms), WallClockActiveMS: int64Ptr(ms)}
	return store.AgentGroupStats{Key: key, Effort: effort, Reliability: rel, Usage: f.usage(turns)}
}

func cleanReliability(turns int) store.ReliabilityMetrics {
	return store.ReliabilityMetrics{TotalTurns: turns, PromptedTurns: turns, CompletedTurns: turns, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}}
}

func modelRequest(reqID, state, asOf string, agents []store.AgentGroupStats, autonomy store.RequestAutonomyMetrics, rel store.ReliabilityMetrics, reworkReturns int) store.RequestMetricsReport {
	turns, total := 0, int64(0)
	for _, a := range agents {
		turns += a.Usage.ACPTurns
		if a.Usage.TotalTokens.Total != nil {
			total += *a.Usage.TotalTokens.Total
		}
	}
	r := makeMinimalRequestReport(reqID, "", "", asOf, turns, total)
	r.Window.From, r.Window.To = nil, nil
	r.Flow.State = state
	r.Agents = agents
	r.Autonomy = autonomy
	r.Reliability = rel
	r.Quality.ReworkReturns = reworkReturns
	return r
}

func findModel(t *testing.T, rep *efficiency.AnalysisReport, role, model string) efficiency.ModelBreakdown {
	t.Helper()
	for _, m := range rep.Models {
		if m.Role == role && m.ConfiguredModel == model {
			return m
		}
	}
	t.Fatalf("model %s/%s not found in %+v", role, model, rep.Models)
	return efficiency.ModelBreakdown{}
}

func findRequest(t *testing.T, rep *efficiency.AnalysisReport, requestID string) *efficiency.RequestAnalysis {
	t.Helper()
	for i := range rep.Requests {
		if rep.Requests[i].RequestID == requestID {
			return &rep.Requests[i]
		}
	}
	t.Fatalf("request %s not found", requestID)
	return nil
}

// sectionText returns one numbered section of the text report.
func sectionText(text, heading string) string {
	start := strings.Index(text, "=== "+heading+" ===")
	if start < 0 {
		return ""
	}
	rest := text[start:]
	if end := strings.Index(rest, "\n=== "); end >= 0 {
		rest = rest[:end+1]
	}
	return rest
}

// modelTextBlock returns the lines of one model group inside a section.
func modelTextBlock(section, label string) string {
	start := strings.Index(section, "\n- "+label+"\n")
	if start < 0 {
		return ""
	}
	var out []string
	for i, line := range strings.Split(section[start+1:], "\n") {
		if i > 0 && (strings.HasPrefix(line, "- ") || !strings.HasPrefix(line, "    ")) {
			break
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func assertContainsAll(t *testing.T, what, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, out)
		}
	}
}

func assertLacksAll(t *testing.T, what, out string, forbiddens ...string) {
	t.Helper()
	for _, f := range forbiddens {
		if strings.Contains(out, f) {
			t.Errorf("%s must not contain %q:\n%s", what, f, out)
		}
	}
}

var (
	sampleClosed    = "81818181-1111-4111-8111-111111111111"
	sampleBlocked   = "81818181-2222-4222-8222-222222222222"
	sampleOpen      = "81818181-3333-4333-8333-333333333333"
	sampleCacheKey  = store.AgentGroupKey{Role: "developer", Adapter: strPtr("claude"), ProfileKey: strPtr("prof-dev-a"), ConfiguredModel: strPtr("glm-5.4"), ConfiguredLevelID: strPtr("reasoning_effort"), ConfiguredLevelValue: strPtr("high")}
	sampleOtherKey  = store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("prof-dev-b"), ConfiguredModel: strPtr("other-model")}
	sampleFirstKey  = store.AgentGroupKey{Role: "coordinator", Adapter: strPtr("codex"), ProfileKey: strPtr("prof-coord-a"), ConfiguredModel: strPtr("gpt-x")}
	sampleSecondKey = store.AgentGroupKey{Role: "coordinator", Adapter: strPtr("codex"), ProfileKey: strPtr("prof-coord-b"), ConfiguredModel: strPtr("gpt-next")}
)

// writeModelOutcomeSample saves three requests whose model groups overlap:
//
//   - closed, round 1 passed, no returns, help or failures; its export is saved
//     twice;
//   - blocked at the snapshot: round 1 failed, one answered owner decision, one
//     return, and the developer role changed models after a blocked failed start;
//   - still in progress without an exported review history.
func writeModelOutcomeSample(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	// Three developer turns of a cache-dominated adapter: the total is almost
	// entirely cache reads, and neither cache writes, thoughts nor cost were reported.
	cacheHeavy := tokenFixture{input: int64Ptr(723037), output: int64Ptr(410550), cachedRead: int64Ptr(104801984), total: int64Ptr(105935571)}
	oneTurn := tokenFixture{input: int64Ptr(1000), output: int64Ptr(1000), cachedRead: int64Ptr(10000), total: int64Ptr(12000)}
	twoTurns := tokenFixture{input: int64Ptr(5000), output: int64Ptr(2000), cachedRead: int64Ptr(50000), cachedWrite: int64Ptr(0), total: int64Ptr(57000),
		cost: []store.CurrencyCost{{Currency: "USD", Total: float64Ptr(0.5), ReportedTurns: 2}, {Currency: "EUR", Total: float64Ptr(0.25), ReportedTurns: 2}}}
	lastTurn := tokenFixture{input: int64Ptr(2000), output: int64Ptr(800), cachedRead: int64Ptr(20000), cachedWrite: int64Ptr(0), total: int64Ptr(22800)}
	// The coordinator's total exceeds the sum of its reported counters.
	coordFirst := tokenFixture{input: int64Ptr(100000), output: int64Ptr(20000), cachedRead: int64Ptr(380000), total: int64Ptr(600000),
		cost: []store.CurrencyCost{{Currency: "USD", Total: float64Ptr(0.2), ReportedTurns: 2}}}
	coordNext := tokenFixture{input: int64Ptr(150000), output: int64Ptr(30000), cachedRead: int64Ptr(570000), total: int64Ptr(900000)}
	coordOther := tokenFixture{input: int64Ptr(30000), output: int64Ptr(5000), cachedRead: int64Ptr(90000), total: int64Ptr(125000)}

	noHelp := store.RequestAutonomyMetrics{CompletedWithoutRecordedOwnerHelp: boolPtr(true)}
	helped := store.RequestAutonomyMetrics{OwnerDecisionsAsked: 1, OwnerDecisionsAnswered: 1, CompletedWithoutRecordedOwnerHelp: boolPtr(false)}
	failedStart := store.ReliabilityMetrics{TotalTurns: 1, SetupOnlyAttempts: 1, FailedStarts: 1, BlockedTurns: 1, ByFailureKind: map[string]int{"tempfail": 1}, ByRecoveryMode: map[string]int{}}

	closed := modelRequest(sampleClosed, "done", "2026-12-14T12:00:00Z", []store.AgentGroupStats{
		modelGroup(sampleFirstKey, 2, coordFirst, cleanReliability(2), 60000),
		modelGroup(sampleCacheKey, 3, cacheHeavy, cleanReliability(3), 600000),
	}, noHelp, cleanReliability(5), 0)
	blocked := modelRequest(sampleBlocked, "in_progress", "2026-12-14T12:00:00Z", []store.AgentGroupStats{
		modelGroup(sampleFirstKey, 3, coordNext, cleanReliability(3), 60000),
		modelGroup(sampleCacheKey, 1, oneTurn, failedStart, 30000),
		modelGroup(sampleOtherKey, 2, twoTurns, cleanReliability(2), 120000),
	}, helped, store.ReliabilityMetrics{TotalTurns: 6, PromptedTurns: 5, SetupOnlyAttempts: 1, CompletedTurns: 5, FailedStarts: 1, BlockedTurns: 1, ByFailureKind: map[string]int{"tempfail": 1}, ByRecoveryMode: map[string]int{}}, 1)
	blocked.Live.Counts.BlockedRequests = 1
	open := modelRequest(sampleOpen, "in_progress", "2026-12-14T12:00:00Z", []store.AgentGroupStats{
		modelGroup(sampleSecondKey, 1, coordOther, cleanReliability(1), 40000),
		modelGroup(sampleOtherKey, 1, lastTurn, cleanReliability(1), 90000),
	}, noHelp, cleanReliability(2), 0)

	writeJSONFile(t, filepath.Join(dir, "r1.json"), closed)
	// The same export saved twice must not count the request twice.
	writeJSONFile(t, filepath.Join(dir, "r1-copy.json"), closed)
	writeJSONFile(t, filepath.Join(dir, "r1-reviews.json"), store.RequestPage{Items: []json.RawMessage{makePassedRound1Raw(t, sampleClosed)}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(dir, "r2.json"), blocked)
	writeJSONFile(t, filepath.Join(dir, "r2-reviews.json"), store.RequestPage{Items: []json.RawMessage{makeFailedRound1Raw(t, sampleBlocked, "2026-12-14T11:05:00Z")}, NextAfter: 0})
	writeJSONFile(t, filepath.Join(dir, "r3.json"), open)
	return dir
}

// TestModelSpendLinksToOutcomesOfSameRequests covers Epic 12b: next to the
// spend of each model group the report shows the unique requests it ran in
// and their observed results. The visible failure is a reader who counts a
// repeated export twice, takes a cache-dominated total for new work, or
// credits the result of a request to each model that alternated in one role.
func TestModelSpendLinksToOutcomesOfSameRequests(t *testing.T) {
	rep := loadAndAnalyzeDir(t, writeModelOutcomeSample(t))
	if len(rep.Models) != 4 || rep.Totals.Requests != 3 {
		t.Fatalf("expected 3 requests and 4 model groups, got %d and %d", rep.Totals.Requests, len(rep.Models))
	}
	t.Run("request_level", func(t *testing.T) { assertRequestModelAttribution(t, rep) })
	t.Run("cache_dominated_group", func(t *testing.T) { assertCacheDominatedGroup(t, rep) })
	t.Run("second_developer_model", func(t *testing.T) { assertSecondDeveloperModel(t, rep) })
	t.Run("coordinator_models", func(t *testing.T) { assertCoordinatorModels(t, rep) })
	t.Run("rendered", func(t *testing.T) { assertModelSectionRendered(t, rep) })
}

// assertRequestModelAttribution checks that a role which ran two models is
// marked on the request and that the other roles are not.
func assertRequestModelAttribution(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	first := findRequest(t, rep, sampleClosed)
	if first.ModelAttribution != efficiency.ModelAttributionSingle || len(first.Models) != 2 || first.Models[0].SharedRole || first.Models[1].SharedRole {
		t.Fatalf("closed request with one model per role misattributed: %+v", first.Models)
	}
	second := findRequest(t, rep, sampleBlocked)
	if second.ModelAttribution != efficiency.ModelAttributionShared || len(second.Models) != 3 || !second.Models[1].SharedRole || !second.Models[2].SharedRole || second.Models[0].SharedRole {
		t.Fatalf("model change in the developer role not marked: %+v", second.Models)
	}
	if second.Models[1].ConfiguredModel != "glm-5.4" || second.Models[2].ConfiguredModel != "other-model" || second.Models[1].ACPTurns != 1 || second.Models[2].ACPTurns != 2 {
		t.Fatalf("per-request spend of the changed role lost: %+v", second.Models)
	}
	for _, tc := range []struct {
		id, want string
	}{{sampleClosed, efficiency.FirstRoundPassed}, {sampleBlocked, efficiency.FirstRoundNotPassed}, {sampleOpen, efficiency.FirstRoundUnknown}} {
		if got := findRequest(t, rep, tc.id).Reviews.FirstRound; got != tc.want {
			t.Errorf("first round of %s = %q, want %q", tc.id, got, tc.want)
		}
	}
}

// assertCacheDominatedGroup checks the group whose total is almost all cache
// reads: its request linkage, the results of those requests and its spend.
func assertCacheDominatedGroup(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	cache := findModel(t, rep, "developer", "glm-5.4")
	assertCacheGroupOutcomes(t, cache.Requests)
	assertCacheGroupSpend(t, cache)
}

func assertCacheGroupOutcomes(t *testing.T, ro efficiency.ModelRequestOutcomes) {
	t.Helper()
	if !ro.Known || ro.Linkage != efficiency.ModelLinkageRequest || ro.Count != 2 || ro.SharedRoleRequests != 1 || ro.ExclusiveRoleRequests != 1 || ro.Attribution != efficiency.ModelOutcomesMixed {
		t.Fatalf("request linkage of the cache-dominated group: %+v", ro)
	}
	if ro.StateKnownRequests != 2 || ro.ClosedRequests != 1 || ro.BlockedRequests != 1 || ro.OtherRequests != 0 {
		t.Errorf("states of the same requests: %+v", ro)
	}
	if want := (efficiency.FirstRoundCounts{Passed: 1, NotPassed: 1}); ro.FirstRound != want {
		t.Errorf("first-round results: %+v, want %+v", ro.FirstRound, want)
	}
	if want := (efficiency.OutcomeTotal{KnownRequests: 2, Total: intPtr(2), Complete: true}); !sameOutcomeTotal(ro.Rounds, want) {
		t.Errorf("rounds: %+v, want %+v", ro.Rounds, want)
	}
	if want := (efficiency.OutcomeTotal{KnownRequests: 2, Total: intPtr(1), Complete: true}); !sameOutcomeTotal(ro.Returns, want) {
		t.Errorf("returns: %+v, want %+v", ro.Returns, want)
	}
	if want := (efficiency.OwnerHelpOutcome{KnownRequests: 2, HelpedRequests: 1, DecisionsAnswered: 1}); ro.OwnerHelp != want {
		t.Errorf("owner help: %+v, want %+v", ro.OwnerHelp, want)
	}
	if want := (efficiency.BlocksFailuresOutcome{KnownRequests: 2, BlockedRequests: 1, FailedRequests: 1, BlockedTurns: 1, FailedTurns: 1}); ro.BlocksFailures != want {
		t.Errorf("blocks and failures: %+v, want %+v", ro.BlocksFailures, want)
	}
}

// assertCacheGroupSpend checks that reported counters stay separate, an
// unreported one stays unknown and the repeated export is not added.
func assertCacheGroupSpend(t *testing.T, cache efficiency.ModelBreakdown) {
	t.Helper()
	if u := cache.Usage; u.ACPTurns != 4 || *u.InputTokens.Total != 724037 || *u.OutputTokens.Total != 411550 || *u.CachedReadTokens.Total != 104811984 || *u.TotalTokens.Total != 105947571 {
		t.Errorf("merged spend of the cache-dominated group: %+v", u)
	}
	if c := cache.Usage.CachedWriteTokens; c.Total != nil || c.ReportedTurns != 0 || c.TotalTurns != 4 {
		t.Errorf("unreported cache writes presented as a value: %+v", c)
	}
	if len(cache.Usage.Cost.ByCurrency) != 0 || cache.Usage.Cost.ReportedTurns != 0 {
		t.Errorf("cost shown without data: %+v", cache.Usage.Cost)
	}
	if cache.TotalComposition != efficiency.TotalCompositionEqual {
		t.Errorf("total = input + output + cache reads must be reported as numerically equal to their sum, got %q", cache.TotalComposition)
	}
}

// assertSecondDeveloperModel checks a group that shared one request with
// another model of its role and measured a zero where the first group has none.
func assertSecondDeveloperModel(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	other := findModel(t, rep, "developer", "other-model")
	ro := other.Requests
	if ro.Count != 2 || ro.SharedRoleRequests != 1 || ro.Attribution != efficiency.ModelOutcomesMixed || ro.ClosedRequests != 0 || ro.BlockedRequests != 1 || ro.OtherRequests != 1 {
		t.Errorf("linkage of the second developer model: %+v", ro)
	}
	if want := (efficiency.FirstRoundCounts{NotPassed: 1, Unknown: 1}); ro.FirstRound != want {
		t.Errorf("first round without exported history must stay unknown: %+v, want %+v", ro.FirstRound, want)
	}
	if want := (efficiency.OutcomeTotal{KnownRequests: 1, Total: intPtr(1), Complete: false}); !sameOutcomeTotal(ro.Rounds, want) {
		t.Errorf("rounds known for one request only: %+v, want %+v", ro.Rounds, want)
	}
	if ro.OwnerHelp != (efficiency.OwnerHelpOutcome{KnownRequests: 2, HelpedRequests: 1, DecisionsAnswered: 1}) ||
		!sameOutcomeTotal(ro.Returns, efficiency.OutcomeTotal{KnownRequests: 2, Total: intPtr(1), Complete: true}) {
		t.Errorf("owner help and returns of the same requests: help=%+v returns=%+v", ro.OwnerHelp, ro.Returns)
	}
	if u := other.Usage; *u.CachedWriteTokens.Total != 0 || u.CachedWriteTokens.ReportedTurns != 3 || u.ThoughtTokens.Total != nil || u.ThoughtTokens.ReportedTurns != 0 {
		t.Errorf("measured zero and unreported thought confused: cached_write=%+v thought=%+v", u.CachedWriteTokens, u.ThoughtTokens)
	}
	cost := other.Usage.Cost
	if len(cost.ByCurrency) != 2 || cost.ByCurrency[0].Currency != "EUR" || cost.ByCurrency[1].Currency != "USD" || cost.ReportedTurns != 2 || cost.TotalTurns != 3 {
		t.Errorf("cost must stay per currency with its coverage: %+v", cost)
	}
}

// assertCoordinatorModels checks that a failure of a request is not moved onto
// a group whose own turns did not fail, and that results without data stay so.
func assertCoordinatorModels(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	coord := findModel(t, rep, "coordinator", "gpt-x")
	if ro := coord.Requests; ro.Attribution != efficiency.ModelOutcomesExclusive || ro.SharedRoleRequests != 0 || ro.ClosedRequests != 1 || ro.BlockedRequests != 1 ||
		ro.BlocksFailures.FailedRequests != 1 || ro.BlocksFailures.FailedTurns != 1 || ownFailures(coord.Reliability) != 0 {
		t.Errorf("request failures belong to the request, not to this group's turns: %+v own=%+v", ro, coord.Reliability)
	}
	if coord.TotalComposition != efficiency.TotalCompositionAbove {
		t.Errorf("total above the sum of reported counters = %q", coord.TotalComposition)
	}
	next := findModel(t, rep, "coordinator", "gpt-next")
	if ro := next.Requests; ro.Count != 1 || ro.Attribution != efficiency.ModelOutcomesExclusive || ro.StateKnownRequests != 1 || ro.OtherRequests != 1 ||
		ro.FirstRound != (efficiency.FirstRoundCounts{Unknown: 1}) || !sameOutcomeTotal(ro.Rounds, efficiency.OutcomeTotal{}) ||
		!sameOutcomeTotal(ro.Returns, efficiency.OutcomeTotal{KnownRequests: 1, Total: intPtr(0), Complete: true}) || ro.BlocksFailures.KnownRequests != 1 ||
		ro.OwnerHelp != (efficiency.OwnerHelpOutcome{KnownRequests: 1}) {
		t.Errorf("request without review history: %+v", ro)
	}
}

func ownFailures(rel efficiency.ReliabilityMetrics) int {
	return rel.StalledTurns + rel.FailedStarts + rel.Timeouts + rel.Interruptions
}

func sameOutcomeTotal(got, want efficiency.OutcomeTotal) bool {
	switch {
	case got.KnownRequests != want.KnownRequests || got.Complete != want.Complete:
		return false
	case got.Total == nil || want.Total == nil:
		return got.Total == nil && want.Total == nil
	default:
		return *got.Total == *want.Total
	}
}

const (
	cacheModelLabel     = "glm-5.4 · claude · prof-dev-a · reasoning_effort=high"
	otherModelLabel     = "other-model · agy · prof-dev-b · default"
	firstCoordLabel     = "gpt-x · codex · prof-coord-a · default"
	secondCoordLabel    = "gpt-next · codex · prof-coord-b · default"
	modelSectionHeading = "5. Расход и результаты моделей по ролям"
)

func assertModelSectionRendered(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	text := efficiency.FormatText(rep)
	assertModelSectionText(t, rep, text)
	assertModelSectionMarkdown(t, rep)
	assertModelSectionJSON(t, rep)
}

// assertModelSectionText reads the model comparison and the request blocks of
// the text report the way a reader meets them.
func assertModelSectionText(t *testing.T, rep *efficiency.AnalysisReport, text string) {
	t.Helper()
	section := sectionText(text, modelSectionHeading)
	cache := findModel(t, rep, "developer", "glm-5.4")
	share := fmt.Sprintf("(%.2f%% от total)", 100**cache.Derived.CachedReadShareOfTotal)
	cacheBlock := modelTextBlock(section, cacheModelLabel)
	assertContainsAll(t, "cache-dominated group", cacheBlock,
		"запросов: 2 (в 1 — с другой моделью роли), ходов: 4",
		"input: 724 037, output: 411 550, чтение кеша: 104 811 984 "+share+", запись кеша: нет данных (0/4), thought: нет данных (0/4), total: 105 947 571",
		"стоимость: нет данных (0/4)",
		"total численно равен сумме переданных счётчиков (input, output, чтение кеша)",
		"исходы тех же запросов (2): закрыт: 1, блокировка: 1, прочие: 0",
		"итоговое ревью с 1-го раунда: прошло: 1, не прошло: 1, нет данных: 0",
		"раунды revmux: 2, возвраты карточек: 1",
		"помощь владельца: в 1 из 2 запр. (решения владельца: 1, сообщения владельца: 0)",
		"запросов с блокировками: 1, со сбоями: 1; ходов всех ролей этих запросов: блокировки: 1, сбои: 1; собственных ходов группы: блокировки: 1, сбои: 1",
		"атрибуция итогов: в 1 из 2 запр. роль работала с несколькими моделями: итоги этих запросов не относятся к одной модели",
	)
	// The comparison derives no "fresh input" and prints no remainder per model.
	assertLacksAll(t, "model comparison", section, "разность=", "некешированный ввод: ")

	otherBlock := modelTextBlock(section, otherModelLabel)
	assertContainsAll(t, "second developer model", otherBlock,
		"запросов: 2 (в 1 — с другой моделью роли)",
		"запись кеша: 0, thought: нет данных (0/3), total: 79 800",
		"стоимость: EUR 0.2500 (2 ходов); USD 0.5000 (2 ходов) [покрытие 2/3]",
		"исходы тех же запросов (2): закрыт: 0, блокировка: 1, прочие: 1",
		"итоговое ревью с 1-го раунда: прошло: 0, не прошло: 1, нет данных: 1",
		"раунды revmux: 1 (по 1 из 2 запр.), возвраты карточек: 1",
		"помощь владельца: в 1 из 2 запр.",
		"собственных ходов группы: блокировки: 0, сбои: 0",
	)
	coordBlock := modelTextBlock(section, firstCoordLabel)
	assertContainsAll(t, "coordinator group", coordBlock,
		"запросов: 2, ходов: 5",
		"total численно больше суммы переданных счётчиков (input, output, чтение кеша)",
		"собственных ходов группы: блокировки: 0, сбои: 0",
		"атрибуция итогов: по одной модели на роль в каждом запросе",
	)
	assertRequestWithoutHistoryText(t, section)
	assertRequestModelLines(t, rep, text)
}

func assertRequestWithoutHistoryText(t *testing.T, section string) {
	t.Helper()
	nextBlock := modelTextBlock(section, secondCoordLabel)
	assertContainsAll(t, "request without history", nextBlock,
		"исходы тех же запросов (1): закрыт: 0, блокировка: 0, прочие: 1",
		"итоговое ревью с 1-го раунда: нет данных",
		"раунды revmux: нет данных, возвраты карточек: 0",
		// No recorded help in an exported request is a measured zero, not missing data.
		"помощь владельца: в 0 из 1 запр. (решения владельца: 0, сообщения владельца: 0)",
	)
	assertLacksAll(t, "request without history", nextBlock, "прошло: 0", "раунды revmux: 0")
}

// assertRequestModelLines checks that a request says which models ran in it
// and whether a role changed models.
func assertRequestModelLines(t *testing.T, rep *efficiency.AnalysisReport, text string) {
	t.Helper()
	requests := sectionText(text, "2. Сводка по запросам")
	assertContainsAll(t, "request blocks", requests,
		"координатор — gpt-x · codex · prof-coord-a · default (ходов: 2); разработчик — "+cacheModelLabel+" (ходов: 3). По одной модели на роль.",
		"разработчик — "+cacheModelLabel+" (ходов: 1); разработчик — "+otherModelLabel+" (ходов: 2). В роли работало несколько моделей: итоги запроса относятся ко всем им и не приписываются одной.",
	)
	assertContainsAll(t, "observations", strings.Join(rep.Observations, "\n"),
		"В 1 запрос(е/ах) одна роль работала с несколькими моделями: разработчик (1).",
	)
}

// assertModelSectionMarkdown checks that Markdown carries the same facts
// next to the spend.
func assertModelSectionMarkdown(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	md := efficiency.FormatMarkdown(rep)
	cache := findModel(t, rep, "developer", "glm-5.4")
	share := fmt.Sprintf("(%.2f%% от total)", 100**cache.Derived.CachedReadShareOfTotal)
	assertContainsAll(t, "markdown spend", md,
		"| Модель · адаптер · профиль · уровень | Запросов | Ходы | Активное время | input | output | Чтение кеша | Запись кеша | thought | total | Стоимость | Total и счётчики |",
		"| "+cacheModelLabel+" | 2 (в 1 — с другой моделью роли) | 4 | ",
		"| 724 037 | 411 550 | 104 811 984 "+share+" | нет данных (0/4) | нет данных (0/4) | 105 947 571 | нет данных (0/4) |",
	)
	assertContainsAll(t, "markdown results", md,
		"| Модель · адаптер · профиль · уровень | Запросов | Исход запроса | Итоговое ревью с 1-го раунда | Раунды revmux | Возвраты карточек | Помощь владельца | Блокировки и сбои | Атрибуция итогов |",
		"| "+cacheModelLabel+" | 2 (в 1 — с другой моделью роли) | закрыт: 1, блокировка: 1, прочие: 0 | прошло: 1, не прошло: 1, нет данных: 0 | 2 | 1 |",
		"| "+secondCoordLabel+" | 1 | закрыт: 0, блокировка: 0, прочие: 1 | нет данных | нет данных | 0 |",
		"| "+otherModelLabel+" | 2 (в 1 — с другой моделью роли) | закрыт: 0, блокировка: 1, прочие: 1 | прошло: 0, не прошло: 1, нет данных: 1 | 1 (по 1 из 2 запр.) |",
	)
	assertContainsAll(t, "markdown request models", md,
		"| несколько: итоги не относятся к одной модели |",
		cacheModelLabel+" (1); "+otherModelLabel+" (2)",
	)
}

// assertModelSectionJSON checks that JSON keeps the same facts machine-readable.
func assertModelSectionJSON(t *testing.T, rep *efficiency.AnalysisReport) {
	t.Helper()
	raw, err := efficiency.FormatJSON(rep)
	if err != nil {
		t.Fatal(err)
	}
	assertContainsAll(t, "json", string(raw),
		`"model_attribution": "shared_role"`,
		`"first_round": "passed"`,
		`"first_round": "not_passed"`,
		`"first_round": "unknown"`,
		`"shared_role_requests": 1`,
		`"attribution": "mixed"`,
		`"total_composition": "equal_to_reported_sum"`,
		`"total_composition": "above_reported_sum"`,
	)
	var parsed struct {
		Models []struct {
			Requests struct {
				FirstRound efficiency.FirstRoundCounts `json:"final_review_first_round"`
			} `json:"requests"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Models) != 4 || parsed.Models[2].Requests.FirstRound.Passed != 1 {
		t.Fatalf("JSON of model outcomes does not decode: %v %+v", err, parsed)
	}
}

func hasGapArea(rep *efficiency.AnalysisReport, area string) bool {
	for _, g := range rep.Completeness.Gaps {
		if g.Area == area {
			return true
		}
	}
	return false
}

// TestModelOutcomesStayUnknownWithoutRequestData covers inputs that carry
// model groups without request identity, and an input without model groups.
// The visible failure is a zero where the data is absent: a reader would see
// "0 requests" or "0 passed" for a project slice that never named a request.
func TestModelOutcomesStayUnknownWithoutRequestData(t *testing.T) {
	examples := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	for _, tc := range []struct{ name, file string }{
		{"project_slice", filepath.Join(examples, "stats-project.json")},
		{"agents_slice", filepath.Join(examples, "stats-agents.json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep := loadAndAnalyzeFiles(t, tc.file)
			if len(rep.Models) != 2 {
				t.Fatalf("expected the two model groups of the example, got %d", len(rep.Models))
			}
			section := sectionText(efficiency.FormatText(rep), modelSectionHeading)
			for _, m := range rep.Models {
				if ro := m.Requests; ro.Known || ro.Count != 0 || ro.Linkage != efficiency.ModelLinkageScope || ro.Attribution != efficiency.ModelOutcomesUnavailable ||
					ro.ClosedRequests != 0 || ro.FirstRound.Passed != 0 || ro.Rounds.Total != nil || ro.OwnerHelp.KnownRequests != 0 {
					t.Errorf("group without request identity must not report request results: %+v", ro)
				}
			}
			assertContainsAll(t, "scope-level models", section,
				"Роль: координатор — запросов: нет данных, групп: 1",
				"запросов: нет данных, ходов: 8",
				"исходы запросов: нет данных — группа взята из проектного среза или среза stats agents без привязки к запросам",
			)
			assertLacksAll(t, "scope-level models", section, "запросов: 0", "прошло: 0", "закрыт: 0", "в 0 из", "по одной модели на роль")
			assertContainsAll(t, "markdown", efficiency.FormatMarkdown(rep),
				"| нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных | нет данных: группа без привязки к запросам |",
			)
			if !hasGapArea(rep, "Исходы запросов для групп моделей") {
				t.Errorf("missing attribution gap for model groups without requests: %+v", rep.Completeness.Gaps)
			}
		})
	}

	// A summary table carries no agents section, so there is nothing to compare.
	p := filepath.Join(t.TempDir(), "rows.psv")
	if err := os.WriteFile(p, []byte("A | закрыт | 1 | 0 | 1,1000,900 | 2,2000,1800\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := loadAndAnalyzePSV(t, p)
	if len(rep.Models) != 0 || hasGapArea(rep, "Исходы запросов для групп моделей") {
		t.Fatalf("summary rows must not produce model groups: %+v", rep.Models)
	}
	assertContainsAll(t, "summary only", sectionText(efficiency.FormatText(rep), modelSectionHeading),
		"Нет данных о моделях: в переданных файлах отсутствует раздел agents.")
}

func roundReview(id string, n int, state domain.RequestReviewState, retryOf string) efficiency.RequestReview {
	return efficiency.RequestReview{
		ID: id, RequestID: exportRequest, Round: n, Cycle: n, RevmuxTask: "t", RevmuxRun: "r", Profile: "hybrid", State: string(state),
		BaseRevision: "0001", HeadRevision: "0002", Verification: "v", RequestedBy: "coordinator", RetryOf: retryOf,
		CreatedAt: "2026-12-14T11:00:00Z", StartedAt: "2026-12-14T11:00:10Z", FinishedAt: "2026-12-14T11:05:00Z",
	}
}

// savedRequest converts a wire report to the analyzed type without files.
func savedRequest(t *testing.T, r store.RequestMetricsReport) *efficiency.RequestMetricsReport {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var out efficiency.RequestMetricsReport
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// TestFirstRoundResultOfClassifiedHistories fixes what "the final review
// passed in the first round" means. The visible failure is a retry of a
// degraded or failed review run counted as rejected work, or a missing history
// counted as zero passes.
func TestFirstRoundResultOfClassifiedHistories(t *testing.T) {
	r1 := roundReview("82828282-1111-4111-8111-111111111111", 1, domain.RequestReviewPassed, "")
	r2 := roundReview("82828282-2222-4222-8222-222222222222", 2, domain.RequestReviewPassed, "")
	page := func(next int64, rounds ...efficiency.RequestReview) efficiency.LoadedArtifact {
		return efficiency.LoadedArtifact{Kind: "request_reviews", Source: "reviews.json", Reviews: rounds, NextAfter: next}
	}
	request := func() efficiency.LoadedArtifact {
		r := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T12:00:00Z", 1, 100)
		r.Window.From, r.Window.To = nil, nil
		return efficiency.LoadedArtifact{Kind: "stats_request", Source: "stats.json", Request: savedRequest(t, r), BundleEntryKey: "entry"}
	}
	summary := func(rounds int) efficiency.LoadedArtifact {
		row := efficiency.SummaryRequestInput{Label: "row", Outcome: "закрыт", RevmuxRounds: rounds,
			Coordinator: efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(100)},
			Developer:   efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(100)}}
		return efficiency.LoadedArtifact{Kind: "summary_row", Source: "bundle.json", Summary: &row, BundleEntryKey: "entry"}
	}
	for _, tc := range []struct {
		name string
		arts []efficiency.LoadedArtifact
		want string
	}{
		{"no_history", nil, efficiency.FirstRoundUnknown},
		// The loader emits an empty reviews list as an empty page bound to the request.
		{"complete_empty_history", []efficiency.LoadedArtifact{{Kind: "empty_page", Source: "reviews.json", EmptyReviewKeys: []string{"entry"}}}, efficiency.FirstRoundNone},
		{"first_round_passed", []efficiency.LoadedArtifact{page(0, r1)}, efficiency.FirstRoundPassed},
		{"first_round_failed", []efficiency.LoadedArtifact{page(0, roundReview("82828282-3333-4333-8333-333333333333", 1, domain.RequestReviewFailed, ""), r2)}, efficiency.FirstRoundNotPassed},
		{"degraded_run_retried", []efficiency.LoadedArtifact{page(0, roundReview("82828282-4444-4444-8444-444444444444", 1, domain.RequestReviewDegraded, ""), roundReview("82828282-5555-4555-8555-555555555555", 2, domain.RequestReviewPassed, "82828282-4444-4444-8444-444444444444"))}, efficiency.FirstRoundNoVerdict},
		{"failed_run", []efficiency.LoadedArtifact{page(0, roundReview("82828282-6666-4666-8666-666666666666", 1, domain.RequestReviewError, ""))}, efficiency.FirstRoundNoVerdict},
		{"still_running", []efficiency.LoadedArtifact{page(1, roundReview("82828282-7777-4777-8777-777777777777", 1, domain.RequestReviewRunning, ""))}, efficiency.FirstRoundRunning},
		{"single_passed_detail_without_list", []efficiency.LoadedArtifact{{Kind: "request_review", Source: "review.json", Reviews: []efficiency.RequestReview{r1}}}, efficiency.FirstRoundPassed},
		{"closed_list_without_round_one", []efficiency.LoadedArtifact{page(0, r2)}, efficiency.FirstRoundUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := efficiency.Analyze(&efficiency.Dataset{Artifacts: append([]efficiency.LoadedArtifact{request()}, tc.arts...)})
			if err != nil {
				t.Fatal(err)
			}
			if got := rep.Requests[0].Reviews.FirstRound; got != tc.want {
				t.Errorf("first round = %q, want %q (reviews %+v)", got, tc.want, rep.Requests[0].Reviews)
			}
		})
	}
	t.Run("summary_without_rounds", func(t *testing.T) {
		rep, err := efficiency.Analyze(&efficiency.Dataset{Artifacts: []efficiency.LoadedArtifact{summary(0)}})
		if err != nil {
			t.Fatal(err)
		}
		if got := rep.Requests[0].Reviews.FirstRound; got != efficiency.FirstRoundNone {
			t.Errorf("first round = %q, want %q", got, efficiency.FirstRoundNone)
		}
	})
	t.Run("summary_round_count_without_details", func(t *testing.T) {
		linked := page(1, r2)
		linked.BundleEntryKey = "entry"
		rep, err := efficiency.Analyze(&efficiency.Dataset{Artifacts: []efficiency.LoadedArtifact{summary(5), linked}})
		if err != nil {
			t.Fatal(err)
		}
		if got := rep.Requests[0].Reviews.FirstRound; got != efficiency.FirstRoundUnknown {
			t.Errorf("a round count without round one must stay unknown, got %q", got)
		}
	})
}

var (
	windowFirstKey  = store.AgentGroupKey{Role: "developer", Adapter: strPtr("claude"), ProfileKey: strPtr("prof-dev-a"), ConfiguredModel: strPtr("glm-5.4")}
	windowSecondKey = store.AgentGroupKey{Role: "developer", Adapter: strPtr("agy"), ProfileKey: strPtr("prof-dev-b"), ConfiguredModel: strPtr("other-model")}
	windowFirst     = tokenFixture{input: int64Ptr(1000), output: int64Ptr(1000), cachedRead: int64Ptr(10000), total: int64Ptr(12000)}
	windowSecond    = tokenFixture{input: int64Ptr(2000), output: int64Ptr(800), cachedRead: int64Ptr(20000), total: int64Ptr(22800)}
)

// TestModelChangeAcrossWindowsOfOneRequest covers a model change that is
// visible only across two saved windows of one request. The visible failure
// is two windows read as two requests, or the change left unmarked.
func TestModelChangeAcrossWindowsOfOneRequest(t *testing.T) {
	dir := t.TempDir()
	id := "83838383-1111-4111-8111-111111111111"
	early := modelRequest(id, "in_progress", "2026-12-14T11:00:00Z", []store.AgentGroupStats{modelGroup(windowFirstKey, 1, windowFirst, cleanReliability(1), 1000)}, store.RequestAutonomyMetrics{}, cleanReliability(1), 0)
	late := modelRequest(id, "done", "2026-12-14T12:00:00Z", []store.AgentGroupStats{modelGroup(windowSecondKey, 1, windowSecond, cleanReliability(1), 1000)}, store.RequestAutonomyMetrics{}, cleanReliability(1), 0)
	late.Window.From, late.Window.To = strPtr("2026-12-14T11:00:00Z"), strPtr("2026-12-14T12:00:00Z")
	writeJSONFile(t, filepath.Join(dir, "early.json"), early)
	writeJSONFile(t, filepath.Join(dir, "late.json"), late)

	rep := loadAndAnalyzeDir(t, dir)
	if rep.Totals.Requests != 1 || len(rep.Models) != 2 {
		t.Fatalf("two windows of one request: requests=%d models=%d", rep.Totals.Requests, len(rep.Models))
	}
	r := rep.Requests[0]
	if r.ModelAttribution != efficiency.ModelAttributionShared || len(r.Models) != 2 || !r.Models[0].SharedRole || !r.Models[1].SharedRole {
		t.Errorf("model change across windows not marked: %+v", r.Models)
	}
	for _, model := range rep.Models {
		if ro := model.Requests; ro.Count != 1 || ro.SharedRoleRequests != 1 || ro.Attribution != efficiency.ModelOutcomesSharedRole || ro.ClosedRequests != 1 {
			t.Errorf("%s: %+v", model.ConfiguredModel, ro)
		}
	}
	assertContainsAll(t, "shared role", sectionText(efficiency.FormatText(rep), modelSectionHeading),
		"Роль: разработчик — запросов: 1, из них с несколькими моделями в роли: 1, групп: 2",
		"запросов: 1 (в 1 — с другой моделью роли), ходов: 1",
		"атрибуция итогов: в каждом запросе роль работала с несколькими моделями: итоги не относятся к одной модели",
	)
}

// TestCardOnlyModelLinkage covers a request known from card reports alone.
// The visible failure is card returns presented as the result of the whole
// request, a state invented for a request whose report was not exported, or
// the cards read as every turn of the request, which would make their one
// model the only model of its role.
func TestCardOnlyModelLinkage(t *testing.T) {
	dir := t.TempDir()
	writeJSONFile(t, filepath.Join(dir, "card.json"), store.CardMetricsReport{
		ProjectID: "11111111-1111-4111-8111-111111111111",
		RequestID: "83838383-1111-4111-8111-111111111111",
		CardID:    "83838383-aaaa-4aaa-8aaa-83838383aaaa",
		Window:    store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Flow:      store.CardFlow{State: "done", DependsOn: []string{}},
		Quality:   store.CardQualityMetrics{ReworkReturns: 0},
		Usage:     windowSecond.usage(1),
		Agents:    []store.AgentGroupStats{modelGroup(windowSecondKey, 1, windowSecond, cleanReliability(1), 1000)},
	})
	rep := loadAndAnalyzeDir(t, dir)
	if len(rep.Models) != 1 {
		t.Fatalf("card report lost its model group: %+v", rep.Models)
	}
	if ro := rep.Models[0].Requests; !ro.Known || ro.Linkage != efficiency.ModelLinkageTask || ro.Count != 1 || ro.Attribution != efficiency.ModelOutcomesIncomplete ||
		ro.IncompleteCoverageRequests != 1 || ro.ExclusiveRoleRequests != 0 ||
		ro.StateKnownRequests != 0 || ro.FirstRound.Unknown != 1 || ro.OwnerHelp.KnownRequests != 0 || ro.BlocksFailures.KnownRequests != 0 ||
		!sameOutcomeTotal(ro.Returns, efficiency.OutcomeTotal{KnownRequests: 1, Total: intPtr(0), Complete: false}) {
		t.Errorf("card-only linkage: %+v", ro)
	}
	if r := rep.Requests[0]; r.ModelsCoverTurns || r.ModelAttribution != efficiency.ModelAttributionIncomplete {
		t.Errorf("cards cannot show every turn of the request: cover=%t attribution=%q", r.ModelsCoverTurns, r.ModelAttribution)
	}
	section := sectionText(efficiency.FormatText(rep), modelSectionHeading)
	assertContainsAll(t, "card-only linkage", section,
		"запросов: 1 (в 1 — группы не покрывают все ходы), ходов: 1",
		"исходы тех же запросов (1): нет данных",
		"итоговое ревью с 1-го раунда: нет данных",
		"раунды revmux: нет данных, возвраты карточек: 0 (неполн.)",
		"помощь владельца: нет данных",
		// The blocks of the whole request are unknown; the card does carry
		// the counters of the group's own turn.
		"блокировки и сбои: запросов с блокировками: нет данных; собственных ходов группы: блокировки: 0, сбои: 0",
		"атрибуция итогов: единственность модели не доказана: в 1 из 1 запр. группы агентов не покрывают все ходы",
	)
	text := efficiency.FormatText(rep)
	assertContainsAll(t, "card-only linkage", sectionText(text, "2. Сводка по запросам"),
		"Единственность модели не доказана: итоги запроса могут относиться и к модели, которой нет в выгрузке.",
		"Группы известны только по выгруженным карточкам: ходы остальной части запроса неизвестны.",
	)
	// The cards never had the fields of a request report, so nothing was
	// «left out» of an export that does not exist.
	assertLacksAll(t, "card-only linkage", text, "не выгружено")
	md := efficiency.FormatMarkdown(rep)
	assertContainsAll(t, "markdown", md, "| одна наблюдаемая; группы покрывают не все ходы запроса |")
	assertLacksAll(t, "markdown", md, "не выгружено", "| одна |", "По одной модели на роль")
}
