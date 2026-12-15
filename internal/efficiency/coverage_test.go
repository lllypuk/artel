package efficiency_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func TestMixedCacheCoverageAndBlockedWithoutReview(t *testing.T) {
	p := filepath.Join(t.TempDir(), "one.psv")
	if err := os.WriteFile(p, []byte("ACP | блокировка | 0 | 0 | 2,1000000,900000 | 10,99000000,null\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rep := loadAndAnalyzePSV(t, p)
	for _, d := range []efficiency.DerivedTokens{rep.Totals.Derived, rep.Requests[0].Derived} {
		if d.CachedReadShareOfTotal != nil || d.NonCachedReadRemainder != nil {
			t.Errorf("known missing turns hidden: %+v", d)
		}
	}
	if !strings.Contains(rep.Completeness.CachedReadCoverage, "10") {
		t.Errorf("missing known gap: %s", rep.Completeness.CachedReadCoverage)
	}
	for _, rec := range rep.Recommendations {
		if strings.Contains(rec.Title, "revmux") {
			t.Errorf("review experiment without review evidence: %s", rec.Title)
		}
	}
}

func TestSummaryRequiresMeasuredCounts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bundle.json")
	for _, nested := range []bool{false, true} {
		for _, field := range []string{"", "revmux_rounds", "card_returns", "coordinator", "developer", "acp_turns"} {
			row := map[string]any{"label": "A", "outcome": "закрыт", "revmux_rounds": 0, "card_returns": 0, "coordinator": map[string]int{"acp_turns": 0}, "developer": map[string]int{"acp_turns": 0}}
			switch field {
			case "":
			case "acp_turns":
				row["developer"] = map[string]any{field: nil}
			case "card_returns", "coordinator":
				row[field] = nil
			default:
				delete(row, field)
			}
			bundle := map[string]any{"schema": efficiency.BundleSchemaVersion}
			if nested {
				bundle["requests"] = []any{map[string]any{"label": "A", "summary": row}}
			} else {
				bundle["summary_rows"] = []any{row}
			}
			writeJSONFile(t, p, bundle)
			_, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{p}})
			if (err == nil) != (field == "") {
				t.Errorf("nested=%t invalid=%q: %v", nested, field, err)
			}
		}
	}
}

func TestReopenedCompletionIsNotAdditive(t *testing.T) {
	dir := t.TempDir()
	reqID := "33333333-1111-4111-8111-111111111111"
	for i, bounds := range [][2]string{{"2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z"}, {"2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z"}} {
		r := makeMinimalRequestReport(reqID, bounds[0], bounds[1], bounds[1], 1, 100)
		r.Quality = store.QualityMetrics{ReviewSubmissions: 1, ReviewReturns: i, CompletedCards: 1, ReviewedCompletedCards: 1, FirstPassAcceptedCards: 1 - i, CompletedReviewIterations: i + 1}
		r.Cards = []store.RequestCardSummary{{CardID: "33333333-aaaa-4111-8111-111111111111", State: "done", Quality: store.CardQualityMetrics{ReviewSubmissions: 1, ReviewReturns: i, FirstPassAccepted: boolPtr(i == 0)}}}
		writeJSONFile(t, filepath.Join(dir, []string{"early.json", "late.json"}[i]), r)
	}
	q := loadAndAnalyzeDir(t, dir).Requests[0].Quality
	if q == nil || q.ReviewSubmissions != 2 || q.ReviewReturns != 1 || q.FirstPassAcceptanceRate != nil {
		t.Fatalf("combined cohort: %+v", q)
	}
	assertNullFields(t, q, "completed_cards", "reviewed_completed_cards", "completed_review_iterations", "first_pass_accepted_cards")
}

func assertNullFields(t *testing.T, v any, fields ...string) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]json.RawMessage
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	for _, k := range fields {
		if string(data[k]) != "null" {
			t.Errorf("%s=%s, want null", k, data[k])
		}
	}
}
