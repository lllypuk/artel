package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func strPtr(v string) *string { return &v }

func makeSampleAgentMetricsReport(asOf string, coordDur, devDur, coordTok, devTok int64, openTurns int) store.AgentMetricsReport {
	totDur := coordDur + devDur
	totTok := coordTok + devTok
	return store.AgentMetricsReport{
		Window: store.MetricsWindow{AsOf: asOf},
		Totals: store.AgentTotals{
			Effort: store.EffortMetric{
				ClaimedTurns:       2,
				OverlappingTurns:   2,
				OpenTurns:          openTurns,
				KnownDurationTurns: 2,
				TotalMS:            ptrInt64(totDur),
				SetupKnownTurns:    2,
				SetupMS:            ptrInt64(4000),
				PromptKnownTurns:   2,
				PromptMS:           ptrInt64(totDur - 4000),
				WallClockActiveMS:  ptrInt64(totDur),
			},
			Reliability: store.ReliabilityMetrics{
				TotalTurns:     2,
				PromptedTurns:  2,
				OpenTurns:      openTurns,
				CompletedTurns: 2 - openTurns,
				ByFailureKind:  map[string]int{},
				ByRecoveryMode: map[string]int{},
			},
			Usage: store.UsageMetrics{
				ACPTurns:          2,
				ModelCalls:        store.UsageCounter{Total: ptrInt64(5), ReportedTurns: 2, TotalTurns: 2},
				InputTokens:       store.UsageCounter{Total: ptrInt64(totTok * 6 / 10), ReportedTurns: 2, TotalTurns: 2},
				OutputTokens:      store.UsageCounter{Total: ptrInt64(totTok * 4 / 10), ReportedTurns: 2, TotalTurns: 2},
				CachedReadTokens:  store.UsageCounter{Total: ptrInt64(100), ReportedTurns: 2, TotalTurns: 2},
				CachedWriteTokens: store.UsageCounter{Total: ptrInt64(50), ReportedTurns: 2, TotalTurns: 2},
				ThoughtTokens:     store.UsageCounter{MissingTurns: 2, TotalTurns: 2},
				TotalTokens:       store.UsageCounter{Total: ptrInt64(totTok), ReportedTurns: 2, TotalTurns: 2},
				Cost:              store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 2, TotalTurns: 2},
			},
		},
		Groups: []store.AgentGroupStats{
			{
				Key: store.AgentGroupKey{
					Role:            domain.Coordinator,
					Adapter:         strPtr("codex"),
					ProfileKey:      strPtr("coord-codex"),
					ConfiguredModel: strPtr("gpt-5.4"),
				},
				Effort: store.EffortMetric{
					ClaimedTurns:       1,
					OverlappingTurns:   1,
					KnownDurationTurns: 1,
					TotalMS:            ptrInt64(coordDur),
					SetupKnownTurns:    1,
					SetupMS:            ptrInt64(1000),
					PromptKnownTurns:   1,
					PromptMS:           ptrInt64(coordDur - 1000),
					WallClockActiveMS:  ptrInt64(coordDur),
				},
				Reliability: store.ReliabilityMetrics{
					TotalTurns:     1,
					PromptedTurns:  1,
					CompletedTurns: 1,
					ByFailureKind:  map[string]int{},
					ByRecoveryMode: map[string]int{},
				},
				Usage: store.UsageMetrics{
					ACPTurns:          1,
					ModelCalls:        store.UsageCounter{Total: ptrInt64(2), ReportedTurns: 1, TotalTurns: 1},
					InputTokens:       store.UsageCounter{Total: ptrInt64(coordTok * 6 / 10), ReportedTurns: 1, TotalTurns: 1},
					OutputTokens:      store.UsageCounter{Total: ptrInt64(coordTok * 4 / 10), ReportedTurns: 1, TotalTurns: 1},
					CachedReadTokens:  store.UsageCounter{Total: ptrInt64(40), ReportedTurns: 1, TotalTurns: 1},
					CachedWriteTokens: store.UsageCounter{Total: ptrInt64(10), ReportedTurns: 1, TotalTurns: 1},
					ThoughtTokens:     store.UsageCounter{MissingTurns: 1, TotalTurns: 1},
					TotalTokens:       store.UsageCounter{Total: ptrInt64(coordTok), ReportedTurns: 1, TotalTurns: 1},
					Cost:              store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 1, TotalTurns: 1},
				},
			},
			{
				Key: store.AgentGroupKey{
					Role:            "developer",
					Adapter:         strPtr("agy"),
					ProfileKey:      strPtr("dev-agy"),
					ConfiguredModel: strPtr("gemini-pro"),
				},
				Effort: store.EffortMetric{
					ClaimedTurns:       1,
					OverlappingTurns:   1,
					OpenTurns:          openTurns,
					KnownDurationTurns: 1,
					TotalMS:            ptrInt64(devDur),
					SetupKnownTurns:    1,
					SetupMS:            ptrInt64(3000),
					PromptKnownTurns:   1,
					PromptMS:           ptrInt64(devDur - 3000),
					WallClockActiveMS:  ptrInt64(devDur),
				},
				Reliability: store.ReliabilityMetrics{
					TotalTurns:     1,
					PromptedTurns:  1,
					OpenTurns:      openTurns,
					CompletedTurns: 1 - openTurns,
					ByFailureKind:  map[string]int{},
					ByRecoveryMode: map[string]int{},
				},
				Usage: store.UsageMetrics{
					ACPTurns:          1,
					ModelCalls:        store.UsageCounter{Total: ptrInt64(3), ReportedTurns: 1, TotalTurns: 1},
					InputTokens:       store.UsageCounter{Total: ptrInt64(devTok * 6 / 10), ReportedTurns: 1, TotalTurns: 1},
					OutputTokens:      store.UsageCounter{Total: ptrInt64(devTok * 4 / 10), ReportedTurns: 1, TotalTurns: 1},
					CachedReadTokens:  store.UsageCounter{Total: ptrInt64(60), ReportedTurns: 1, TotalTurns: 1},
					CachedWriteTokens: store.UsageCounter{Total: ptrInt64(40), ReportedTurns: 1, TotalTurns: 1},
					ThoughtTokens:     store.UsageCounter{MissingTurns: 1, TotalTurns: 1},
					TotalTokens:       store.UsageCounter{Total: ptrInt64(devTok), ReportedTurns: 1, TotalTurns: 1},
					Cost:              store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 1, TotalTurns: 1},
				},
			},
		},
	}
}

// TestAgentCompareNavigationContextScrollAndSiblingViews protects against:
//   - pressing `a` (or Cyrillic `ф`) from "Время и ревью" failing to open
//     "Сравнение агентов" or failing to preserve scroll/context on Esc/Backspace;
//   - regressions to `c`/`Enter` card comparison or card history navigation;
//   - help overlay (`?`) failing to document `a` or losing underlying scroll.
//
// Coverage gap: existing navigation tests only exercise ViewRequestReport ->
// ViewCardCompare -> ViewCardHistory and do not cover ViewAgentCompare.
func TestAgentCompareNavigationContextScrollAndSiblingViews(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequestReport,
		Report: &RequestReportDetail{
			RequestID:   testDoneReqID,
			ProjectName: "Альфа",
			RequestGoal: "Отчёт по агентам",
			Loaded:      true,
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testDoneReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow:      store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(120_000)},
				Cards: []store.RequestCardSummary{
					{
						CardID:          testCardA,
						State:           "done",
						StageTime:       makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(5000), KnownCards: 1}, true),
						DeveloperEffort: store.EffortMetric{WallClockActiveMS: ptrInt64(10_000), KnownDurationTurns: 1},
					},
				},
			},
			Reviews: &store.RequestReviewsMetricsReport{
				ProjectID:    testProjID,
				RequestID:    testDoneReqID,
				RequestState: "done",
				Window:       store.MetricsWindow{AsOf: asOf},
				Rounds:       []store.RequestReviewRoundMetrics{},
				ACP:          store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
			},
		},
	})

	// Scroll down in "Время и ревью" before opening "Сравнение агентов" (height 10 ensures scrollable body).
	reportFooter := RenderPlainLines(s, 120, 10, now)[9]
	if !strings.Contains(reportFooter, "a агенты") || !strings.Contains(reportFooter, "c/Enter сравнение карточек") {
		t.Fatalf("report footer must expose both card compare and agent compare: %q", reportFooter)
	}
	s.CurrentView().Scroll = 4
	_ = RenderPlainLines(s, 120, 10, now)
	savedScroll := s.CurrentView().Scroll
	if savedScroll == 0 {
		t.Fatal("expected non-zero scroll in ViewRequestReport at height 10")
	}

	act := s.HandleKey(Key{Code: KeyRune, Rune: 'a'}, 20)
	if act.Kind != ActionFetchDetail || act.View != ViewAgentCompare || act.RequestID != testDoneReqID {
		t.Fatalf("expected ActionFetchDetail for ViewAgentCompare, got %+v", act)
	}
	if s.CurrentView().Kind != ViewAgentCompare {
		t.Fatalf("expected ViewAgentCompare on stack, got %s", s.CurrentView().Kind)
	}

	rep := makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0)
	s.ApplyAgentCompare(AgentCompareDetail{
		RequestID: testDoneReqID,
		Loaded:    true,
		Agents:    &rep,
		Metrics:   s.Views[len(s.Views)-2].Report.Metrics,
		Reviews:   s.Views[len(s.Views)-2].Report.Reviews,
	})

	verifyAgentCompareHelpAndBack(t, s, savedScroll, now)
	verifyAgentCompareSiblingViews(t, s, savedScroll)
}

func verifyAgentCompareHelpAndBack(t *testing.T, s *State, savedScroll int, now time.Time) {
	t.Helper()
	// Scroll inside ViewAgentCompare, open `?` help, verify `a` is documented, close help preserving scroll.
	s.HandleKey(Key{Code: KeyDown}, 12)
	s.HandleKey(Key{Code: KeyDown}, 12)
	if s.CurrentView().Scroll != 2 {
		t.Fatalf("expected ViewAgentCompare scroll=2, got %d", s.CurrentView().Scroll)
	}
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 12)
	if s.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp, got %s", s.CurrentView().Kind)
	}
	helpPlain := strings.Join(RenderPlainLines(s, 110, 40, now), "\n")
	if !strings.Contains(helpPlain, "сравнение агентов") || !strings.Contains(helpPlain, "сравнение карточек") {
		t.Fatalf("help must document both agent and card comparison:\n%s", helpPlain)
	}
	s.HandleKey(Key{Code: KeyEsc}, 12)
	if s.CurrentView().Kind != ViewAgentCompare || s.CurrentView().Scroll != 2 {
		t.Fatalf("closing help must restore ViewAgentCompare scroll=2, got view=%s scroll=%d", s.CurrentView().Kind, s.CurrentView().Scroll)
	}

	// Return to "Время и ревью" with Backspace and verify scroll offset & context preserved.
	backAct := s.HandleKey(Key{Code: KeyBackspace}, 10)
	if backAct.Kind != ActionFetchDetail || backAct.View != ViewRequestReport || backAct.RequestID != testDoneReqID {
		t.Fatalf("expected return refresh for ViewRequestReport, got %+v", backAct)
	}
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != savedScroll {
		t.Fatalf("expected ViewRequestReport scroll=%d preserved, got view=%s scroll=%d", savedScroll, s.CurrentView().Kind, s.CurrentView().Scroll)
	}
}

func verifyAgentCompareSiblingViews(t *testing.T, s *State, savedScroll int) {
	t.Helper()
	// Cyrillic `ф` also opens ViewAgentCompare, and Esc returns preserving scroll.
	cyrAct := s.HandleKey(Key{Code: KeyRune, Rune: 'ф'}, 10)
	if cyrAct.Kind != ActionFetchDetail || cyrAct.View != ViewAgentCompare {
		t.Fatalf("expected Cyrillic 'ф' to open ViewAgentCompare, got %+v", cyrAct)
	}
	s.HandleKey(Key{Code: KeyEsc}, 10)
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != savedScroll {
		t.Fatalf("expected Esc to restore ViewRequestReport scroll=%d, got view=%s scroll=%d", savedScroll, s.CurrentView().Kind, s.CurrentView().Scroll)
	}

	// Sibling views: `c` -> ViewCardCompare -> Enter -> ViewCardHistory still work unchanged.
	ccAct := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 20)
	if ccAct.Kind != ActionFetchDetail || ccAct.View != ViewCardCompare {
		t.Fatalf("expected 'c' to still open ViewCardCompare, got %+v", ccAct)
	}
	chAct := s.HandleKey(Key{Code: KeyEnter}, 20)
	if chAct.Kind != ActionFetchDetail || chAct.View != ViewCardHistory || chAct.CardID != testCardA {
		t.Fatalf("expected Enter in ViewCardCompare to still open ViewCardHistory, got %+v", chAct)
	}
}

// TestAgentCompareRejectsMalformedEmptyAndHandlesOverflow protects against:
//   - empty `{}` or null `groups`/`totals`/`usage` HTTP 200 responses from
//     /v1/stats/agents synthesizing false 0 turns or 0 tokens;
//   - selectively omitted/nulled numeric sums (e.g. groups[0].usage.total_tokens.total
//     with reported_turns=1, or total_ms/setup_ms/prompt_ms with known_turns=1),
//     omitted nullable keys required by CLI stats shape, or empty groups[] with
//     nonzero totals producing 0, 0.0%, or undercounted role shares instead of
//     rejecting the payload (retaining prior stale data) or showing н/д;
//   - int64 token overflow computing bogus percentages instead of "н/д (переполн.)".
//
// Coverage gap: existing client validation tests cover stats request, reviews,
// and task, not /v1/stats/agents or selectively dropped group totals.
func TestAgentCompareRejectsMalformedEmptyAndHandlesOverflow(t *testing.T) {
	asOf := "2026-12-16T12:00:00Z"
	mutateSampleJSON := func(t *testing.T, mutate func(m map[string]any)) string {
		t.Helper()
		raw, err := json.Marshal(makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		mutate(doc)
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	group0 := func(doc map[string]any) map[string]any {
		return doc["groups"].([]any)[0].(map[string]any)
	}

	badPayloads := []struct {
		name string
		body string
	}{
		{"empty_object", `{}`},
		{"null_groups", `{"window":{"as_of":"2026-12-16T12:00:00Z","from":null,"to":null},"totals":{},"groups":null}`},
		{"missing_usage_counters", mutateSampleJSON(t, func(doc map[string]any) {
			delete(doc["totals"].(map[string]any)["usage"].(map[string]any), "total_tokens")
		})},
		{"group_empty_role", mutateSampleJSON(t, func(doc map[string]any) {
			group0(doc)["key"].(map[string]any)["role"] = ""
		})},
		{"missing_group_total_tokens_key", mutateSampleJSON(t, func(doc map[string]any) {
			delete(group0(doc)["usage"].(map[string]any)["total_tokens"].(map[string]any), "total")
		})},
		{"null_group_total_tokens_with_reported_turns", mutateSampleJSON(t, func(doc map[string]any) {
			group0(doc)["usage"].(map[string]any)["total_tokens"].(map[string]any)["total"] = nil
		})},
		{"missing_group_total_ms_key", mutateSampleJSON(t, func(doc map[string]any) {
			delete(group0(doc)["effort"].(map[string]any), "total_ms")
		})},
		{"null_group_total_ms_with_known_turns", mutateSampleJSON(t, func(doc map[string]any) {
			group0(doc)["effort"].(map[string]any)["total_ms"] = nil
		})},
		{"null_group_setup_ms_with_known_turns", mutateSampleJSON(t, func(doc map[string]any) {
			group0(doc)["effort"].(map[string]any)["setup_ms"] = nil
		})},
		{"null_group_prompt_ms_with_known_turns", mutateSampleJSON(t, func(doc map[string]any) {
			group0(doc)["effort"].(map[string]any)["prompt_ms"] = nil
		})},
		{"empty_groups_with_nonzero_totals", mutateSampleJSON(t, func(doc map[string]any) {
			doc["groups"] = []any{}
		})},
		{"missing_nullable_window_from_key", mutateSampleJSON(t, func(doc map[string]any) {
			delete(doc["window"].(map[string]any), "from")
		})},
		{"missing_nullable_group_model_key", mutateSampleJSON(t, func(doc map[string]any) {
			delete(group0(doc)["key"].(map[string]any), "configured_model")
		})},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c, err := NewClient(srv.URL, testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.AgentMetricsForRequest(t.Context(), testDoneReqID); err == nil {
				t.Fatalf("expected error for malformed payload %s, got nil", tc.name)
			}
		})
	}

	t.Run("corrupted_refresh_retains_prior_snapshot_as_stale", func(t *testing.T) {
		verifyCorruptedAgentRefreshStale(t, asOf, mutateSampleJSON, group0)
	})
	t.Run("valid_unknown_overflow_true_zero_and_empty_still_accepted", func(t *testing.T) {
		verifyValidEdgeAgentPayloadsAccepted(t, asOf)
	})
	t.Run("in_memory_incomplete_group_or_empty_groups_never_fabricates_zero_or_lowered_share", func(t *testing.T) {
		verifyInMemoryIncompleteAgentRender(t, asOf)
	})
	t.Run("overflow_tokens_render_explicitly_without_bogus_share", func(t *testing.T) {
		verifyOverflowAgentTokensRender(t, asOf)
	})
}

func verifyCorruptedAgentRefreshStale(
	t *testing.T,
	asOf string,
	mutateSampleJSON func(*testing.T, func(map[string]any)) string,
	group0 func(map[string]any) map[string]any,
) {
	t.Helper()
	prevRep := makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0)
	corrupted := mutateSampleJSON(t, func(doc map[string]any) {
		group0(doc)["usage"].(map[string]any)["total_tokens"].(map[string]any)["total"] = nil
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(corrupted))
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fetched := c.FetchAgentCompareWithOptions(t.Context(), testDoneReqID, "Альфа", "Тест", FetchAgentCompareOptions{
		IncludeAgents: true,
	})
	if fetched.Agents != nil || fetched.AgentsError == "" {
		t.Fatalf("expected corrupted refresh to return AgentsError, got agents=%v err=%q", fetched.Agents, fetched.AgentsError)
	}
	merged := mergeAgentCompareFrame(&AgentCompareDetail{
		RequestID: testDoneReqID, Loaded: true, Agents: &prevRep,
	}, fetched)
	if merged.Agents == nil || !merged.AgentsStale || merged.Agents.Groups[0].Usage.TotalTokens.Total == nil ||
		*merged.Agents.Groups[0].Usage.TotalTokens.Total != 2000 {
		t.Fatalf("expected previous valid snapshot retained as stale, got %+v", merged)
	}
}

func makeLegitimateUnknownAndOverflowReport(asOf string) store.AgentMetricsReport {
	r := makeSampleAgentMetricsReport(asOf, 10_000, 0, 0, 0, 0)
	// Group 0: true zero tokens (reported=1, total=0), known duration 10s.
	r.Groups[0].Usage.TotalTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}
	r.Groups[0].Usage.InputTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}
	r.Groups[0].Usage.OutputTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}
	r.Groups[0].Usage.CachedReadTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}
	r.Groups[0].Usage.CachedWriteTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1}
	// Group 1: unknown duration (reconciled) and overflowed total_tokens, missing input/output.
	r.Groups[1].Effort = store.EffortMetric{
		ClaimedTurns: 1, OverlappingTurns: 1, UnknownDurationTurns: 1, SetupUnknownTurns: 1,
	}
	r.Groups[1].Usage.ModelCalls = store.UsageCounter{MissingTurns: 1, TotalTurns: 1}
	r.Groups[1].Usage.InputTokens = store.UsageCounter{MissingTurns: 1, TotalTurns: 1}
	r.Groups[1].Usage.OutputTokens = store.UsageCounter{MissingTurns: 1, TotalTurns: 1}
	r.Groups[1].Usage.CachedReadTokens = store.UsageCounter{MissingTurns: 1, TotalTurns: 1}
	r.Groups[1].Usage.CachedWriteTokens = store.UsageCounter{MissingTurns: 1, TotalTurns: 1}
	r.Groups[1].Usage.TotalTokens = store.UsageCounter{Overflow: true, ReportedTurns: 1, TotalTurns: 1}
	// Coherent totals.
	r.Totals.Effort = store.EffortMetric{
		ClaimedTurns: 2, OverlappingTurns: 2, KnownDurationTurns: 1, UnknownDurationTurns: 1,
		TotalMS: ptrInt64(10_000), WallClockActiveMS: ptrInt64(10_000),
		SetupKnownTurns: 1, SetupUnknownTurns: 1, SetupMS: ptrInt64(1000),
		PromptKnownTurns: 1, PromptMS: ptrInt64(9000),
	}
	r.Totals.Usage.ModelCalls = store.UsageCounter{Total: ptrInt64(2), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	r.Totals.Usage.InputTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	r.Totals.Usage.OutputTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	r.Totals.Usage.CachedReadTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	r.Totals.Usage.CachedWriteTokens = store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}
	r.Totals.Usage.TotalTokens = store.UsageCounter{Overflow: true, ReportedTurns: 2, TotalTurns: 2}
	return r
}

func verifyValidEdgeAgentPayloadsAccepted(t *testing.T, asOf string) {
	t.Helper()
	validCases := []struct {
		name string
		rep  store.AgentMetricsReport
	}{
		{"empty_request", store.AgentMetricsReport{
			Window: store.MetricsWindow{AsOf: asOf},
			Totals: store.AgentTotals{
				Effort: store.EffortMetric{
					TotalMS: ptrInt64(0), SetupMS: ptrInt64(0), PromptMS: ptrInt64(0), WallClockActiveMS: ptrInt64(0),
				},
				Reliability: store.ReliabilityMetrics{ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
				Usage:       store.UsageMetrics{Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}}},
			},
			Groups: []store.AgentGroupStats{},
		}},
		{"legitimate_unknown_and_overflow", makeLegitimateUnknownAndOverflowReport(asOf)},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.rep)
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
			}))
			defer srv.Close()
			c, err := NewClient(srv.URL, testSecretToken)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.AgentMetricsForRequest(t.Context(), testDoneReqID); err != nil {
				t.Fatalf("expected valid payload %s to succeed, got %v", tc.name, err)
			}
		})
	}
}

func verifyInMemoryIncompleteAgentRender(t *testing.T, asOf string) {
	t.Helper()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	rep := makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0)
	// Add a second developer group with missing total_tokens.total (reported=1) and missing total_ms (known=1).
	badDev := rep.Groups[1]
	badDev.Key.ConfiguredModel = strPtr("other-model")
	badDev.Effort.TotalMS = nil
	badDev.Effort.SetupMS = nil
	badDev.Effort.PromptMS = nil
	badDev.Usage.TotalTokens.Total = nil
	rep.Groups = append(rep.Groups, badDev)

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAgentCompare,
		AgentCompare: &AgentCompareDetail{
			RequestID: testDoneReqID, Loaded: true, Agents: &rep,
		},
	})
	flat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 80, now), "\n")), " ")
	if !strings.Contains(flat, "Разработчики — время: н/д (нет суммы длит.)") ||
		!strings.Contains(flat, "токены: н/д (нет суммы токенов)") {
		t.Fatalf("expected developer role with missing group sum to render н/д without lowered share:\n%s", flat)
	}
	if strings.Contains(flat, "Разработчики — время: 80.0%") || strings.Contains(flat, "Разработчики — время: 0.0%") {
		t.Fatalf("must not render lowered or zero share for developer role:\n%s", flat)
	}

	// Empty groups with nonzero totals must not render fictitious 0.0% roles.
	repEmpty := makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0)
	repEmpty.Groups = []store.AgentGroupStats{}
	s.CurrentView().AgentCompare.Agents = &repEmpty
	flatEmpty := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, now), "\n")), " ")
	if !strings.Contains(flatEmpty, "Разбивка по ролям недоступна") {
		t.Fatalf("expected warning for empty groups with nonzero totals:\n%s", flatEmpty)
	}
	if strings.Contains(flatEmpty, "Координатор — время: 0.0%") || strings.Contains(flatEmpty, "Разработчики — время: 0.0%") {
		t.Fatalf("must not render fictitious 0.0%% roles when groups=[] with nonzero totals:\n%s", flatEmpty)
	}
}

func verifyOverflowAgentTokensRender(t *testing.T, asOf string) {
	t.Helper()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	rep := makeSampleAgentMetricsReport(asOf, 10_000, 30_000, 1000, 2000, 0)
	rep.Totals.Usage.TotalTokens = store.UsageCounter{Overflow: true, ReportedTurns: 2, TotalTurns: 2}
	rep.Groups[1].Usage.TotalTokens = store.UsageCounter{Overflow: true, ReportedTurns: 1, TotalTurns: 1}

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAgentCompare,
		AgentCompare: &AgentCompareDetail{
			RequestID:   testDoneReqID,
			ProjectName: "Альфа",
			Loaded:      true,
			Agents:      &rep,
		},
	})
	flat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 60, now), "\n")), " ")
	for _, want := range []string{
		"переполн.",
		"токены: н/д (переполн.)",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("overflow view missing %q:\n%s", want, flat)
		}
	}
}

// TestAgentCompareNarrowScreenSanitizationAndRedaction protects against:
//   - lines exceeding narrow terminal width (40x18) or losing scroll reachability;
//   - untrusted ANSI/OSC escapes or owner bearer tokens in adapter/profile/model
//     or project/goal text leaking onto the terminal.
//
// Coverage gap: existing narrow/sanitization tests do not exercise
// renderAgentCompareBody or agent profile/model attribute formatting.
func TestAgentCompareNarrowScreenSanitizationAndRedaction(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	rep := makeSampleAgentMetricsReport(asOf, 25_000, 75_000, 2500, 7500, 0)
	rep.Groups[0].Key.ProfileKey = strPtr("prof-\x1b[31mred\x1b[0m-" + testSecretToken)
	rep.Groups[1].Key.ConfiguredModel = strPtr("model-\x1b]0;evil\x07-long-name-" + testSecretToken)

	s := NewState("http://127.0.0.1:7331")
	s.Secret = testSecretToken
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAgentCompare,
		AgentCompare: &AgentCompareDetail{
			RequestID:   testDoneReqID,
			ProjectName: "Проект " + testSecretToken,
			RequestGoal: "Длинная цель запроса с проверкой переносов на узком экране " + testSecretToken,
			Loaded:      true,
			Agents:      &rep,
		},
	})

	const narrowW, narrowH = 40, 18
	var seenAll strings.Builder
	for step := range 120 {
		lines := RenderPlainLines(s, narrowW, narrowH, now)
		for i, line := range lines {
			if w := DisplayWidth(line); w > narrowW {
				t.Fatalf("step %d line %d exceeds width %d (got %d): %q", step, i, narrowW, w, line)
			}
			if strings.Contains(line, testSecretToken) {
				t.Fatalf("step %d line %d leaked owner token: %q", step, i, line)
			}
			if strings.ContainsRune(line, '\x1b') || strings.ContainsRune(line, '\x07') {
				t.Fatalf("step %d line %d leaked raw escape/control char: %q", step, i, line)
			}
		}
		seenAll.WriteString(strings.Join(lines, "\n"))
		seenAll.WriteByte('\n')
		prevScroll := s.CurrentView().Scroll
		s.HandleKey(Key{Code: KeyDown}, narrowH)
		_ = RenderPlainLines(s, narrowW, narrowH, now)
		if s.CurrentView().Scroll == prevScroll && step > 0 {
			break
		}
	}
	collected := seenAll.String()
	for _, want := range []string{
		"СРАВНЕНИЕ АГЕНТОВ",
		"[СКРЫТО]",
		"Координатор",
		"Разработчики",
		"25.0%",
		"75.0%",
		"model-",
	} {
		if !strings.Contains(collected, want) {
			t.Fatalf("narrow 40x18 scroll sweep never reached %q", want)
		}
	}
}

type agentCompareRunnerFixture struct {
	failAgents  atomic.Bool
	failMetrics atomic.Bool
	failReviews atomic.Bool
	liveDone    atomic.Bool
	writeMethod atomic.Int32

	agentsHits  atomic.Int32
	metricsHits atomic.Int32
	reviewsHits atomic.Int32
	step        atomic.Int32
}

func (f *agentCompareRunnerFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		f.writeMethod.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	enc := json.NewEncoder(w)
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/v1/overview":
		f.writeOverview(enc, now)
	case "/acp/v1/events":
		_ = enc.Encode(map[string]any{"instance_id": "inst-agent-cmp", "items": []any{}, "next_after": 0})
	case "/acp/v1/stream":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(": keepalive\n\n"))
	case "/acp/v1/requests/" + testLiveReqID:
		state := "in_progress"
		if f.liveDone.Load() {
			state = "done"
		}
		_ = enc.Encode(domain.Request{
			ID: testLiveReqID, ProjectID: testProjID, Goal: "Проверка агентов",
			State: state, Coordinator: domain.Coordinator, CreatedAt: now,
		})
	case "/acp/v1/requests/" + testLiveReqID + "/cards",
		"/acp/v1/requests/" + testLiveReqID + "/decisions",
		"/acp/v1/requests/" + testLiveReqID + "/reviews",
		"/acp/v1/requests/" + testLiveReqID + "/channel":
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	case "/v1/stats/agents":
		f.agentsHits.Add(1)
		if r.URL.Query().Get("request_id") != testLiveReqID {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.failAgents.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		openTurns := 1
		if f.liveDone.Load() {
			openTurns = 0
		}
		extra := int64(f.step.Load()) * 1000
		_ = enc.Encode(makeSampleAgentMetricsReport(now, 20_000, 60_000+extra, 2000, 6000+extra, openTurns))
	case "/v1/stats/requests/" + testLiveReqID:
		f.metricsHits.Add(1)
		if f.failMetrics.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		state := "in_progress"
		openTurns := 1
		var leadMS, openMS *int64
		openMS = ptrInt64(90_000)
		if f.liveDone.Load() {
			state = "done"
			openTurns = 0
			leadMS = ptrInt64(120_000)
			openMS = nil
		}
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testLiveReqID,
			Window:    store.MetricsWindow{AsOf: now},
			Flow:      store.RequestFlow{State: state, LeadTimeMS: leadMS, OpenElapsedMS: openMS},
			Effort: store.RoleEffortSummary{
				Total:       store.EffortMetric{ClaimedTurns: 2, OverlappingTurns: 2, OpenTurns: openTurns, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(80_000), TotalMS: ptrInt64(80_000)},
				Coordinator: store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(20_000), TotalMS: ptrInt64(20_000)},
				Developer:   store.EffortMetric{ClaimedTurns: 1, OverlappingTurns: 1, OpenTurns: openTurns, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(60_000), TotalMS: ptrInt64(60_000)},
			},
			Reliability: store.ReliabilityMetrics{TotalTurns: 2, PromptedTurns: 2, OpenTurns: openTurns, ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
			Usage: store.UsageMetrics{
				ACPTurns:    2,
				TotalTokens: store.UsageCounter{Total: ptrInt64(8000), ReportedTurns: 2, TotalTurns: 2},
			},
			Cards: []store.RequestCardSummary{},
		})
	case "/v1/stats/requests/" + testLiveReqID + "/reviews":
		f.reviewsHits.Add(1)
		if f.failReviews.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		state := "in_progress"
		if f.liveDone.Load() {
			state = "done"
		}
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID:    testProjID,
			RequestID:    testLiveReqID,
			RequestState: state,
			Window:       store.MetricsWindow{AsOf: now},
			Revmux: store.RequestReviewRevmuxSummary{
				ByTelemetryStatus: map[string]int{},
			},
			Rounds: []store.RequestReviewRoundMetrics{},
			ACP:    store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *agentCompareRunnerFixture) writeOverview(enc *json.Encoder, now string) {
	el := int64(90_000)
	openReqs := []store.OverviewOpenRequest{{
		ID:        testLiveReqID,
		ProjectID: testProjID,
		Goal:      "Проверка агентов",
		State:     "in_progress",
		CreatedAt: now,
		ElapsedMS: &el,
		Usage: store.OverviewUsage{
			ACPTurns: 2,
			ActiveMS: &el,
		},
	}}
	doneReqs := []store.OverviewDoneRequest{}
	openCount := 1
	if f.liveDone.Load() {
		openReqs = []store.OverviewOpenRequest{}
		doneReqs = []store.OverviewDoneRequest{{
			ID:         testLiveReqID,
			ProjectID:  testProjID,
			Goal:       "Проверка агентов",
			State:      "done",
			HasSummary: true,
			CreatedAt:  now,
		}}
		openCount = 0
	}
	_ = enc.Encode(store.OverviewReport{
		AsOf: now,
		Projects: []store.OverviewProject{
			{ID: testProjID, Name: "Альфа", HasRequests: true, OpenCount: openCount},
		},
		OpenRequests:   openReqs,
		QueuedRequests: []store.OverviewOpenRequest{},
		DoneRequests:   doneReqs,
		OpenQuestions:  []store.OverviewQuestion{},
		Blockers:       []store.OverviewBlocker{},
	})
}

// TestRunnerAgentCompareOnDemandIsolationStaleRetryCapAndSettledCache protects
// against:
//   - overview or "Время и ревью" issuing /v1/stats/agents before the user opens
//     "Сравнение агентов";
//   - a refresh error wiping already-loaded agent shares instead of retaining
//     stale data with a warning, or a stats reviews error hiding ACP shares;
//   - failed /v1/stats/agents retrying unboundedly instead of capping at 3
//     attempts and resetting on manual `r`;
//   - settled completed requests re-fetching on reopen without `r`, or `r`
//     failing to invalidate the settled cache;
//   - any non-GET HTTP request being sent.
//
// Coverage gap: existing runner tests do not exercise ViewAgentCompare's fetch
// lifecycle, error isolation, stale retention, retry cap, or cache invalidation.
func TestRunnerAgentCompareOnDemandIsolationStaleRetryCapAndSettledCache(t *testing.T) {
	fx := &agentCompareRunnerFixture{}
	srv := httptest.NewServer(http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(srv.URL, testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 130, h: 36}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    25 * time.Millisecond,
			MetricsRetryDelay:  15 * time.Millisecond,
			ReportLiveInterval: 40 * time.Millisecond,
		})
	}()

	waitFrame := func(desc string, pred func(string) bool) string {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			frame := screen.LastFrame()
			if pred(frame) {
				return frame
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timeout waiting for %s; last frame:\n%s", desc, screen.LastFrame())
		return ""
	}

	// 1. Overview & ViewRequest & ViewRequestReport must NEVER hit /v1/stats/agents.
	waitFrame("overview loaded", func(f string) bool { return strings.Contains(f, "Проверка агентов") })
	keys <- Key{Code: KeyEnter}
	waitFrame("request detail", func(f string) bool { return strings.Contains(f, "ДЕТАЛИ ЗАПРОСА") })
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitFrame("request report loaded", func(f string) bool {
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") && strings.Contains(f, "Внешнее ревью:")
	})
	if got := fx.agentsHits.Load(); got != 0 {
		t.Fatalf("expected 0 /v1/stats/agents calls before opening agent compare, got %d", got)
	}

	// 2. Open ViewAgentCompare with `a`; reviews failing must retain seeded reviews with stale warning and NOT hide ACP shares.
	fx.failReviews.Store(true)
	keys <- Key{Code: KeyRune, Rune: 'a'}
	frame := waitFrame("agent compare loaded with isolated reviews stale warning", func(f string) bool {
		return strings.Contains(f, "СРАВНЕНИЕ АГЕНТОВ") &&
			strings.Contains(f, "Координатор — время: 25.0%") &&
			strings.Contains(f, "Не удалось обновить данные revmux")
	})
	if !strings.Contains(frame, "Разработчики — время: 75.0%") {
		t.Fatalf("expected developer share 75.0%% despite reviews error:\n%s", frame)
	}

	// 3. Stale retention & retry cap: make /v1/stats/agents fail on subsequent refreshes.
	fx.failReviews.Store(false)
	fx.failAgents.Store(true)
	hitsBefore := fx.agentsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitFrame("stale agent warning retaining prior shares", func(f string) bool {
		return strings.Contains(f, "показаны прежние данные") &&
			strings.Contains(f, "Координатор — время: 25.0%")
	})
	// Let automatic retries run through their cap (initial manual r + 2 auto retries = 3 total attempts).
	time.Sleep(250 * time.Millisecond)
	hitsAfterCap := fx.agentsHits.Load() - hitsBefore
	if hitsAfterCap > 3 {
		t.Fatalf("expected /v1/stats/agents retries capped at 3 attempts, got %d", hitsAfterCap)
	}
	time.Sleep(150 * time.Millisecond)
	if extra := fx.agentsHits.Load() - hitsBefore - hitsAfterCap; extra != 0 {
		t.Fatalf("expected 0 extra retries after cap exhausted, got %d", extra)
	}

	// 4. Recover and settle as done; manual `r` resets retry cap and loads settled state.
	verifySettledAgentCompareCache(t, fx, keys, waitFrame)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit on q")
	}
	if fx.writeMethod.Load() != 0 {
		t.Fatalf("TUI must remain strictly read-only; observed %d non-GET calls", fx.writeMethod.Load())
	}
}

func verifySettledAgentCompareCache(
	t *testing.T,
	fx *agentCompareRunnerFixture,
	keys chan<- Key,
	waitFrame func(string, func(string) bool) string,
) {
	t.Helper()
	fx.failAgents.Store(false)
	fx.liveDone.Store(true)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitFrame("settled done agent compare", func(f string) bool {
		return strings.Contains(f, "завершён") &&
			strings.Contains(f, "Координатор — время: 25.0%") &&
			!strings.Contains(f, "показаны прежние данные")
	})

	// Close and reopen from ViewRequestReport -> must use settled cache (0 new agent hits).
	keys <- Key{Code: KeyEsc}
	waitFrame("back to report", func(f string) bool { return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") })
	settledHits := fx.agentsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'a'}
	waitFrame("reopened from settled cache", func(f string) bool {
		return strings.Contains(f, "СРАВНЕНИЕ АГЕНТОВ") && strings.Contains(f, "Координатор — время: 25.0%")
	})
	time.Sleep(120 * time.Millisecond)
	if got := fx.agentsHits.Load(); got != settledHits {
		t.Fatalf("expected settled done reopen to use cache (0 new /v1/stats/agents hits), got %d", got-settledHits)
	}

	// Manual `r` invalidates settled cache and triggers a fresh read.
	fx.step.Store(1)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && fx.agentsHits.Load() <= settledHits {
		time.Sleep(10 * time.Millisecond)
	}
	if fx.agentsHits.Load() <= settledHits {
		t.Fatalf("expected manual r to invalidate settled cache and re-fetch /v1/stats/agents")
	}
}

// TestAgentCompareIgnoresWrongRequestResponse protects against stale async
// responses from another request overwriting the currently open agent compare
// view.
func TestAgentCompareIgnoresWrongRequestResponse(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	s := NewState("http://127.0.0.1:7331")
	good := makeSampleAgentMetricsReport(asOf, 20_000, 80_000, 2000, 8000, 0)
	other := makeSampleAgentMetricsReport(asOf, 90_000, 10_000, 9000, 1000, 0)

	s.Views = append(s.Views, ViewFrame{
		Kind: ViewAgentCompare,
		AgentCompare: &AgentCompareDetail{
			RequestID: testLiveReqID,
			Loaded:    true,
			Agents:    &good,
		},
	})
	s.ApplyAgentCompare(AgentCompareDetail{
		RequestID: testDoneReqID,
		Loaded:    true,
		Agents:    &other,
	})
	if s.CurrentView().AgentCompare.Agents.Groups[0].Effort.TotalMS == nil ||
		*s.CurrentView().AgentCompare.Agents.Groups[0].Effort.TotalMS != 20_000 {
		t.Fatalf("response for another request must be ignored")
	}
}
