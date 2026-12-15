package efficiency_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
	"golang.org/x/sys/unix"
)

const exportRequest = "30303030-1111-4111-8111-111111111111"

func TestEmptyBundleReviewPage(t *testing.T) {
	dir := t.TempDir()
	manifest, page := filepath.Join(dir, "bundle.json"), filepath.Join(dir, "empty.json")
	req := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T12:00:00Z", 0, 0)
	req.Window.From, req.Window.To = nil, nil
	writeJSONFile(t, filepath.Join(dir, "stats.json"), req)
	writeJSONFile(t, manifest, efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, Notes: []string{"offline sample"}, Requests: []efficiency.BundleRequestEntry{{Label: "zero", StatsRequest: "stats.json", Reviews: []string{"empty.json"}}}})
	writeJSONFile(t, page, store.RequestPage{Items: []json.RawMessage{}})
	for _, inputs := range [][]string{{manifest}, {page, manifest}} {
		rep := loadAndAnalyzeFiles(t, inputs...)
		rv := rep.ReviewSummary
		if !rv.DetailsComplete || rv.TotalRounds == nil || *rv.TotalRounds != 0 || rv.FailedRounds == nil || *rv.FailedRounds != 0 {
			t.Errorf("terminal empty review page: %+v", rv)
		}
		raw, err := efficiency.FormatJSON(rep)
		if err != nil {
			t.Fatal(err)
		}
		for _, out := range []string{string(raw), efficiency.FormatText(rep), efficiency.FormatMarkdown(rep)} {
			if !strings.Contains(out, "offline sample") {
				t.Error("manifest note lost")
			}
		}
	}
	writeJSONFile(t, page, store.RequestPage{Items: []json.RawMessage{}, NextAfter: 1})
	if v := loadAndAnalyzeFiles(t, manifest).Requests[0].Reviews; !v.PaginationIncomplete || v.RoundsComplete {
		t.Errorf("unclosed empty review page: %+v", v)
	}
	for _, invalid := range []string{`{"items":null,"next_after":0}`, `{"items":[]}`, `{"items":[],"next_after":null}`, `{"items":[],"next_after":-1}`} {
		writeJSONFile(t, page, json.RawMessage(invalid))
		if _, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{manifest}}); err == nil {
			t.Errorf("accepted malformed page %s", invalid)
		}
	}
}

func TestAdjacentExportFreshness(t *testing.T) {
	dir := t.TempDir()
	early := makeMinimalRequestReport(exportRequest, "", "2026-12-14T10:00:00Z", "2026-12-14T10:00:00Z", 1, 0)
	early.Window.From = nil
	early.Reliability.OpenTurns, early.Reliability.CompletedTurns = 1, 0
	late := makeMinimalRequestReport(exportRequest, "2026-12-14T10:00:00Z", "", "2026-12-14T11:00:00Z", 0, 0)
	late.Window.To = nil
	late.Flow.State = "done"
	writeJSONFile(t, filepath.Join(dir, "early.json"), early)
	writeJSONFile(t, filepath.Join(dir, "late.json"), late)
	rep := loadAndAnalyzeDir(t, dir)
	if rep.Totals.UsageComplete || rep.Requests[0].UsageComplete || !hasWarningCode(rep.Warnings, "stale_open_claims") {
		t.Error("open claims presented as final")
	}
	assertNullFields(t, rep.Totals.Reliability, "open_turns")
	early.Window.AsOf = "2026-12-14T14:00:00Z"
	early.Waits.UnknownBlockIntervals = 1
	early.Reliability.OpenTurns, early.Reliability.CompletedTurns = 0, 1
	writeJSONFile(t, filepath.Join(dir, "refresh.json"), early)
	rep = loadAndAnalyzeDir(t, dir)
	if rep.Totals.Waits.UnknownBlockIntervals != 1 || !rep.Totals.UsageComplete || rep.Requests[0].Window.AsOf != late.Window.AsOf || hasWarningCode(rep.Warnings, "stale_open_claims") {
		t.Fatalf("incorrect refreshed window: %+v", rep.Requests[0].Window)
	}
}

func TestDuplicateBoundedWindowAndMissingRoleGroups(t *testing.T) {
	dir := t.TempDir()
	r := makeMinimalRequestReport(exportRequest, "2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z", "2026-12-14T11:00:00Z", 3, 300)
	r.Effort.Coordinator.ClaimedTurns = 2
	r.Effort.Developer.ClaimedTurns = 1
	r.Quality = store.QualityMetrics{CompletedCards: 1, FirstPassAcceptedCards: 1, FirstPassAcceptanceRate: float64Ptr(1)}
	for _, name := range []string{"a.json", "b.json"} {
		writeJSONFile(t, filepath.Join(dir, name), r)
	}
	rep := loadAndAnalyzeDir(t, dir)
	req := rep.Requests[0]
	if len(req.PeriodSlices) != 1 || req.Quality.FirstPassAcceptanceRate == nil || *req.Quality.FirstPassAcceptanceRate != 1 {
		t.Errorf("duplicate erased quality: %+v", req.Quality)
	}
	for i, role := range rep.Roles {
		want := []int{2, 1}[i]
		if role.ACPTurns == nil || *role.ACPTurns != want || role.UsageKnown || role.UsageComplete || role.TurnShare != nil || role.TotalTokensShare != nil {
			t.Errorf("unmeasured role: %+v", role)
		}
	}
	if req.Coordinator.ACPTurns == nil || *req.Coordinator.ACPTurns != 2 || req.Developer.ACPTurns == nil || *req.Developer.ACPTurns != 1 || req.DevTokenShare != nil {
		t.Error("request lost measured claims")
	}
}

func TestInfrastructureRetryWithoutCodeRework(t *testing.T) {
	row := efficiency.SummaryRequestInput{Label: "small", Outcome: "закрыт", RevmuxRounds: 2, Developer: efficiency.SummaryRoleInput{ACPTurns: 1, TotalTokens: int64Ptr(100)}}
	ds := &efficiency.Dataset{Artifacts: []efficiency.LoadedArtifact{
		{Kind: "summary_row", Summary: &row, BundleEntryKey: "r"},
		{Kind: "request_reviews", BundleEntryKey: "r", Reviews: []efficiency.RequestReview{
			{ID: "1", RequestID: exportRequest, Round: 1, State: "degraded"},
			{ID: "2", RequestID: exportRequest, Round: 2, State: "passed", RetryOf: "1"},
		}},
	}}
	rep, err := efficiency.Analyze(ds)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.ReviewSummary.DetailsComplete {
		t.Fatal("missing details")
	}
	for _, rec := range rep.Recommendations {
		if strings.Contains(rec.Title, "revmux") {
			t.Error("retry interpreted as code rework")
		}
	}
	for _, h := range rep.Hypotheses {
		if strings.Contains(h, "миллион") || strings.Contains(h, "крупные одиночные") {
			t.Errorf("small turn called large: %s", h)
		}
	}
}

func TestBundleRejectsNamedPipeWithoutWriter(t *testing.T) {
	dir := t.TempDir()
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bundle.json")
	writeJSONFile(t, path, efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, StatsAgents: []string{"pipe"}})
	done := make(chan error, 1)
	go func() { _, err := efficiency.Load(efficiency.LoadOptions{Inputs: []string{path}}); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected regular file error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("loader blocked opening pipe")
	}
}

func TestRoleClaimsWithPartialUsage(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "docs/experiments/agent-efficiency/examples/full-telemetry")
	first := filepath.Join(dir, "stats-request-a.json")
	rep := loadAndAnalyzeFiles(t, first, filepath.Join(dir, "stats-request-b-rework.json"))
	for i, role := range rep.Roles {
		want := []int{5, 2}[i]
		if role.ACPTurns == nil || *role.ACPTurns != want || role.UsageComplete || role.UsageKnownRequests != 1 || role.Usage.ACPTurns != []int{3, 1}[i] || role.TotalTokensShare != nil {
			t.Errorf("claims or usage coverage: %+v", role)
		}
	}
	if !strings.Contains(efficiency.FormatMarkdown(rep), "7 (5 / 2)") || !strings.Contains(strings.Join(rep.Observations, " "), "1 из 2 запросов") {
		t.Error("role split or coverage missing")
	}
	missing := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T12:00:00Z", 3, 300)
	missing.Window.From, missing.Window.To = nil, nil
	file := filepath.Join(t.TempDir(), "missing.json")
	writeJSONFile(t, file, missing)
	rep = loadAndAnalyzeFiles(t, first, file)
	if strings.Contains(efficiency.FormatMarkdown(rep), "7 (3 / 1)") {
		t.Error("partial split paired with full count")
	}
	rework := filepath.Join(dir, "stats-request-b-rework.json")
	for _, files := range [][]string{{rework, file}, {first, rework, file}} {
		rep = loadAndAnalyzeFiles(t, files...)
		want := []string{"2 (по 1 из 2 запросов)", "1 (по 1 из 2 запросов)"}
		if len(files) == 3 {
			want = []string{"5 (по 2 из 3 запросов)", "2 (по 2 из 3 запросов)"}
		}
		raw, err := efficiency.FormatJSON(rep)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), `"claims_known_requests": `+strconv.Itoa(len(files)-1)) != 2 {
			t.Error("missing JSON role claim coverage")
		}
		for _, out := range []string{efficiency.FormatMarkdown(rep), efficiency.FormatText(rep), strings.Join(rep.Observations, " ")} {
			for _, part := range want {
				if !strings.Contains(out, part) {
					t.Errorf("partial count lacks coverage %q", part)
				}
			}
		}
	}
}

func TestConflictingBundleRequests(t *testing.T) {
	dir := t.TempDir()
	req := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T12:00:00Z", 1, 120)
	req.Window.From, req.Window.To = nil, nil
	other := "30303030-1111-4111-8111-111111111112"
	writeJSONFile(t, filepath.Join(dir, "stats.json"), req)
	page := filepath.Join(dir, "reviews.json")
	writeJSONFile(t, page, store.RequestPage{Items: []json.RawMessage{makeFailedRound1Raw(t, other, "2026-12-14T11:05:00Z")}})
	manifest := filepath.Join(dir, "bundle.json")
	writeJSONFile(t, manifest, efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, Requests: []efficiency.BundleRequestEntry{{Label: "A", StatsRequest: "stats.json", Reviews: []string{"reviews.json"}}}})
	for _, order := range [][]string{{manifest}, {page, manifest}} {
		ds, err := efficiency.Load(efficiency.LoadOptions{Inputs: order})
		if err == nil {
			_, err = efficiency.Analyze(ds)
		}
		for _, detail := range []string{"stats.json", "reviews.json", exportRequest, other} {
			if err == nil || !strings.Contains(err.Error(), detail) {
				t.Fatalf("expected conflicting request IDs and paths, got %v", err)
			}
		}
	}
}

func TestRefreshedFallbackIdentity(t *testing.T) {
	dir := t.TempDir()
	files := []string{}
	for i, k := range []string{"older", "newer"} {
		n := 4 + 2*i
		label := "same"
		r := makeMinimalRequestReport(exportRequest, "", "", []string{"2026-12-14T10:00:00Z", "2026-12-14T11:00:00Z"}[i], n, 100)
		r.Window.From, r.Window.To = nil, nil
		writeJSONFile(t, filepath.Join(dir, k+".json"), r)
		row := efficiency.SummaryRequestInput{Label: label, Outcome: "закрыт", Developer: efficiency.SummaryRoleInput{ACPTurns: n, TotalTokens: int64Ptr(100)}}
		path := filepath.Join(dir, k+"-bundle.json")
		writeJSONFile(t, path, efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, Requests: []efficiency.BundleRequestEntry{{Label: label, Outcome: []string{"blocked", "done"}[i], StatsRequest: k + ".json", SummaryFallback: &row}}})
		files = append(files, path)
		if i == 1 {
			writeJSONFile(t, filepath.Join(dir, "table.json"), efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, SummaryRows: []efficiency.SummaryRequestInput{row}})
		}
	}
	for _, order := range [][]string{{files[0], files[1]}, {files[1], files[0]}} {
		rep := loadAndAnalyzeFiles(t, append(order, filepath.Join(dir, "table.json"))...)
		if rep.Totals.ClosedRequests != 1 || len(rep.Requests) != 1 || *rep.Totals.ACPTurns != 6 || hasWarningCode(rep.Warnings, "ambiguous_summary_input") {
			t.Errorf("duplicate request with refreshed fallback: %+v", rep.Scope)
		}
	}
}

func TestConflictingOutcomeHints(t *testing.T) {
	dir := t.TempDir()
	req := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T10:00:00Z", 1, 100)
	req.Window.From, req.Window.To = nil, nil
	for _, file := range []string{"a.json", "b.json"} {
		writeJSONFile(t, filepath.Join(dir, file), req)
	}
	for _, file := range []string{"a.json", "b.json"} {
		paths := []string{}
		for i, hint := range []string{"blocked", "done"} {
			manifest := filepath.Join(dir, hint+".json")
			writeJSONFile(t, manifest, efficiency.Bundle{Schema: efficiency.BundleSchemaVersion, Requests: []efficiency.BundleRequestEntry{{Label: "A", StatsRequest: []string{"a.json", file}[i], Outcome: hint}}})
			paths = append(paths, manifest)
		}
		for _, order := range [][]string{paths, {paths[1], paths[0]}} {
			rep := loadAndAnalyzeFiles(t, order...)
			if rep.Requests[0].Outcome != "в работе" || !hasWarningCode(rep.Warnings, "conflicting_outcome_hints") {
				t.Errorf("conflicting hints overrode the report: %s", rep.Requests[0].Outcome)
			}
		}
	}
}

func TestRefreshFromSingleCoveringExport(t *testing.T) {
	dir := t.TempDir()
	early := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T10:00:00Z", 1, 0)
	early.Window.From, early.Window.To = nil, nil
	early.Reliability.OpenTurns, early.Reliability.CompletedTurns = 1, 0
	later := makeMinimalRequestReport(exportRequest, "", "2026-12-14T11:00:00Z", "2026-12-14T11:00:00Z", 1, 123)
	later.Window.From = nil
	writeJSONFile(t, filepath.Join(dir, "early.json"), early)
	writeJSONFile(t, filepath.Join(dir, "later.json"), later)
	r := loadAndAnalyzeDir(t, dir).Requests[0]
	if *r.Usage.TotalTokens.Total != 123 || len(r.PeriodSlices) != 1 || !r.UsageComplete {
		t.Errorf("ignored refreshed snapshot: %+v", r.Window)
	}
	later.Window.To = &early.Window.AsOf
	writeJSONFile(t, filepath.Join(dir, "later.json"), later)
	for _, extend := range []bool{false, true} {
		if extend {
			tail := makeMinimalRequestReport(exportRequest, early.Window.AsOf, "", later.Window.AsOf, 0, 0)
			tail.Window.To = nil
			writeJSONFile(t, filepath.Join(dir, "tail.json"), tail)
		}
		rep := loadAndAnalyzeDir(t, dir)
		if *rep.Totals.Usage.TotalTokens.Total != 123 || !rep.Totals.UsageComplete || hasWarningCode(rep.Warnings, "stale_open_claims") {
			t.Errorf("lost refresh ending at snapshot (with continuation %t)", extend)
		}
	}
}

func TestRefreshWithAttributionAndGaps(t *testing.T) {
	dir := t.TempDir()
	save := func(name string, r store.RequestMetricsReport) string {
		path := filepath.Join(dir, name+".json")
		writeJSONFile(t, path, r)
		return path
	}
	early := makeMinimalRequestReport(exportRequest, "", "", "2026-12-14T10:00:00Z", 1, 0)
	early.Window.From, early.Window.To = nil, nil
	early.Reliability.OpenTurns, early.Reliability.CompletedTurns = 1, 0
	start := save("early", early)
	nested := save("nested", makeMinimalRequestReport(exportRequest, "2026-12-14T09:30:00Z", early.Window.AsOf, "2026-12-14T11:00:00Z", 1, 123))
	tail := save("tail", makeMinimalRequestReport(exportRequest, "2026-12-14T11:00:00Z", "2026-12-14T12:00:00Z", "2026-12-14T12:00:00Z", 1, 50))
	for _, end := range []string{early.Window.AsOf, "2026-12-14T10:30:00Z"} {
		refresh := makeMinimalRequestReport(exportRequest, "", end, "2026-12-14T11:00:00Z", 1, 123)
		refresh.Window.From = nil
		updated := save("updated", refresh)
		for _, files := range [][]string{{start, updated, nested}, {start, tail, updated}, {nested, updated, tail, start}} {
			rep := loadAndAnalyzeFiles(t, files...)
			gap := slices.Contains(files, tail)
			want := int64(123)
			if gap {
				want += 50
			}
			if *rep.Totals.Usage.TotalTokens.Total != want || hasWarningCode(rep.Warnings, "window_gap") != gap || hasWarningCode(rep.Warnings, "stale_open_claims") || len(rep.Requests[0].PeriodSlices) != len(files)-1 {
				t.Errorf("wrong refresh through %s for %d files (gap %t), tokens=%d", end, len(files), gap, *rep.Totals.Usage.TotalTokens.Total)
			}
		}
	}
}

func TestCohortRoleAverageRequiresFullCoverage(t *testing.T) {
	dir := t.TempDir()
	for i, id := range []string{exportRequest, "30303030-1111-4111-8111-111111111112", "30303030-1111-4111-8111-111111111113"} {
		r := makeMinimalRequestReport(id, "", "", "2026-12-14T10:00:00Z", 1, 1000)
		r.Window.From, r.Window.To = nil, nil
		if i == 0 {
			r.Flow.State = "done"
			writeJSONFile(t, filepath.Join(dir, "reviews.json"), store.RequestPage{Items: []json.RawMessage{makePassedRound1Raw(t, id)}})
		} else {
			r.Live.Counts.BlockedRequests = 1
		}
		if i != 2 {
			r.Agents = []store.AgentGroupStats{{Key: store.AgentGroupKey{Role: "coordinator"}, Usage: r.Usage}}
		}
		writeJSONFile(t, filepath.Join(dir, id+".json"), r)
	}
	rep := loadAndAnalyzeDir(t, dir)
	c := rep.CohortCompare
	if c == nil || c.SingleRoundClosed.CoordAvgPerTurn == nil || c.MultiRoundBlocked.Requests != 2 || c.MultiRoundBlocked.CoordAvgPerTurn != nil || strings.Contains(strings.Join(rep.Observations, " "), "среднее total_tokens/ход координатора составило") {
		t.Error("a single measured role was compared as an entire cohort")
	}
}
