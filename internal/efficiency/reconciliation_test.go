package efficiency_test

import (
	"encoding/json"
	"path/filepath"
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
