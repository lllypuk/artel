package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/efficiency"
	"github.com/lllypuk/artel/internal/store"
)

func int64Ptr(v int64) *int64 { return &v }
func strPtr(v string) *string { return &v }
func boolPtr(v bool) *bool    { return &v }

// cliCounter builds a counter reported on every turn.
func cliCounter(total *int64, turns int) store.UsageCounter {
	return store.UsageCounter{Total: total, ReportedTurns: turns, TotalTurns: turns}
}

// cliModelGroup builds a group whose total is the sum of its reported counters
// and whose cost was never reported.
func cliModelGroup(key store.AgentGroupKey, turns int, total int64) store.AgentGroupStats {
	ms := int64(turns) * 60000
	return store.AgentGroupStats{
		Key:    key,
		Effort: store.EffortMetric{ClaimedTurns: turns, KnownDurationTurns: turns, TotalMS: int64Ptr(ms), WallClockActiveMS: int64Ptr(ms)},
		Reliability: store.ReliabilityMetrics{TotalTurns: turns, PromptedTurns: turns, CompletedTurns: turns,
			ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
		Usage: store.UsageMetrics{
			ACPTurns:         turns,
			InputTokens:      cliCounter(int64Ptr(total/10), turns),
			OutputTokens:     cliCounter(int64Ptr(total/20), turns),
			CachedReadTokens: cliCounter(int64Ptr(total-total/10-total/20), turns),
			TotalTokens:      cliCounter(int64Ptr(total), turns),
			Cost:             store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: turns, TotalTurns: turns},
		},
	}
}

// writeModelOutcomeRequest saves a closed request with two model groups and a
// passed first review round.
func writeModelOutcomeRequest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	reqID := "84848484-1111-4111-8111-111111111111"
	req := store.RequestMetricsReport{
		ProjectID: "84848484-aaaa-4aaa-8aaa-84848484aaaa",
		RequestID: reqID,
		Window:    store.MetricsWindow{AsOf: "2026-12-14T12:00:00Z"},
		Live:      store.LiveMetrics{Running: []store.LiveRunningItem{}, Queued: []store.LiveQueuedItem{}, WaitingForOwner: []store.LiveOwnerWaitItem{}, Blocked: []store.LiveBlockedItem{}, DependencyWaiting: []store.LiveDependencyWaitItem{}},
		Flow:      store.RequestFlow{State: "done", CreatedAt: "2026-12-14T10:00:00Z"},
		Autonomy:  store.RequestAutonomyMetrics{CompletedWithoutRecordedOwnerHelp: boolPtr(true)},
		Reliability: store.ReliabilityMetrics{TotalTurns: 5, PromptedTurns: 5, CompletedTurns: 5,
			ByFailureKind: map[string]int{}, ByRecoveryMode: map[string]int{}},
		Usage: store.UsageMetrics{ACPTurns: 5, TotalTokens: cliCounter(int64Ptr(1000000), 5),
			Cost: store.UsageCostSummary{ByCurrency: []store.CurrencyCost{}, MissingTurns: 5, TotalTurns: 5}},
		Agents: []store.AgentGroupStats{
			cliModelGroup(store.AgentGroupKey{Role: "developer", Adapter: strPtr("claude"), ProfileKey: strPtr("prof-dev"), ConfiguredModel: strPtr("glm-5.4")}, 3, 900000),
			cliModelGroup(store.AgentGroupKey{Role: "coordinator", Adapter: strPtr("codex"), ConfiguredModel: strPtr("gpt-x")}, 2, 100000),
		},
	}
	round := map[string]any{
		"id": "84848484-bbbb-4bbb-8bbb-84848484bbbb", "request_id": reqID, "round": 1, "cycle": 1,
		"revmux_task": "t", "revmux_run": "r", "profile": "hybrid", "state": "passed",
		"base_revision": "0001", "head_revision": "0002", "cards": []any{}, "verification": "v",
		"requested_by": "coordinator", "gate_passed": true, "gating_count": 0, "findings": []any{},
		"created_at": "2026-12-14T11:00:00Z", "started_at": "2026-12-14T11:00:05Z", "finished_at": "2026-12-14T11:05:00Z",
	}
	for name, doc := range map[string]any{"stats-request.json": req, "reviews.json": map[string]any{"items": []any{round}, "next_after": 0}} {
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func cliRun(t *testing.T, dir, format string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run([]string{"--input", dir, "--format", format}, &out, &errOut); code != 0 {
		t.Fatalf("%s failed: code=%d err=%s", format, code, errOut.String())
	}
	return out.String()
}

// cliOutputContains renders the saved reports in one format and checks the
// output for every expected fragment.
func cliOutputContains(t *testing.T, dir, format string, wants ...string) {
	t.Helper()
	out := cliRun(t, dir, format)
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("%s output lacks %q:\n%s", format, want, out)
		}
	}
}

// assertCLIReadableFormat checks that text or Markdown shows each model next
// to the requests it ran in and their results.
func assertCLIReadableFormat(t *testing.T, dir, format, heading string) {
	t.Helper()
	cliOutputContains(t, dir, format, heading, "glm-5.4 · claude · prof-dev · default", "запросов: 1")
	if format != "text" {
		return
	}
	cliOutputContains(t, dir, format, "ходов: 3", "input: 90 000", "output: 45 000", "чтение кеша: 765 000", "стоимость: нет данных (0/3)",
		"исходы тех же запросов (1): закрыт: 1, блокировка: 0, прочие: 0", "итоговое ревью с 1-го раунда: прошло: 1")
}

// assertCLIJSON checks that JSON carries the same link and results.
func assertCLIJSON(t *testing.T, dir string) {
	t.Helper()
	var rep efficiency.AnalysisReport
	if err := json.Unmarshal([]byte(cliRun(t, dir, "json")), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(rep.Requests) != 1 || rep.Requests[0].ModelAttribution != efficiency.ModelAttributionSingle || len(rep.Requests[0].Models) != 2 ||
		rep.Requests[0].Reviews.FirstRound != efficiency.FirstRoundPassed {
		t.Fatalf("request lost its models or first-round result: %+v", rep.Requests[0].Models)
	}
	if len(rep.Models) != 2 || rep.Models[1].ConfiguredModel != "glm-5.4" {
		t.Fatalf("models: %+v", rep.Models)
	}
	dev := rep.Models[1]
	if ro := dev.Requests; ro.Count != 1 || ro.ClosedRequests != 1 || ro.FirstRound.Passed != 1 || dev.TotalComposition != efficiency.TotalCompositionEqual ||
		*dev.Usage.InputTokens.Total != 90000 || *dev.Usage.OutputTokens.Total != 45000 || *dev.Usage.CachedReadTokens.Total != 765000 {
		t.Fatalf("model spend and outcomes in JSON: usage=%+v requests=%+v", dev.Usage, ro)
	}
}

// TestCLIModelSpendAndOutcomesInAllFormats covers Epic 12b at the CLI boundary:
// a saved request names its models, and each model is reported with the
// requests it ran in and their results in text, Markdown and JSON. The visible
// failure is a format that drops the link, so a reader of that format would
// take the spend of a model for the result of the request.
func TestCLIModelSpendAndOutcomesInAllFormats(t *testing.T) {
	dir := writeModelOutcomeRequest(t)
	assertCLIReadableFormat(t, dir, "text", "=== 5. Расход и результаты моделей по ролям ===")
	assertCLIReadableFormat(t, dir, "markdown", "## 5. Расход и результаты моделей по ролям")
	assertCLIJSON(t, dir)
}

// TestCLISparseExportKeepsUnknownResults covers a saved request that carries
// only the fields the loader requires. The visible failure is the CLI reading
// the left-out state, owner help and failures of that export as known zeros in
// any of the three formats.
func TestCLISparseExportKeepsUnknownResults(t *testing.T) {
	dir := t.TempDir()
	// Written as raw JSON on purpose: the wire types always write every field.
	const sparse = `{"project_id":"85858585-aaaa-4aaa-8aaa-85858585aaaa","request_id":"85858585-1111-4111-8111-111111111111",` +
		`"window":{"as_of":"2026-12-14T12:00:00Z","from":null,"to":null},"flow":{},"quality":{"rework_returns":0},"usage":{"acp_turns":1},` +
		`"agents":[{"key":{"role":"developer","adapter":"x","profile_key":"p","configured_model":"M"},"usage":{"acp_turns":1}}]}`
	if err := os.WriteFile(filepath.Join(dir, "sparse.json"), []byte(sparse), 0o600); err != nil {
		t.Fatal(err)
	}
	cliOutputContains(t, dir, "text",
		"=== 5. Расход и результаты моделей по ролям ===",
		"запросов: 1, ходов: 1",
		"input: нет данных (0/1)",
		"исходы тех же запросов (1): нет данных",
		"помощь владельца: нет данных",
		"блокировки и сбои: нет данных",
		"total и счётчики: не проверено",
		"не выгружено: состояние запроса (flow.state, для открытого запроса — live.counts.blocked_requests), помощь владельца, блокировки и сбои",
	)
	cliOutputContains(t, dir, "markdown",
		"## 5. Расход и результаты моделей по ролям",
		"| M · x · p · default | 1 | нет данных | нет данных | нет данных | 0 | нет данных | нет данных | по одной модели на роль в каждом запросе |",
	)
	var rep efficiency.AnalysisReport
	if err := json.Unmarshal([]byte(cliRun(t, dir, "json")), &rep); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if ro := rep.Models[0].Requests; ro.Count != 1 || ro.StateKnownRequests != 0 || ro.OwnerHelp.KnownRequests != 0 || ro.BlocksFailures.KnownRequests != 0 ||
		rep.Models[0].TotalComposition != efficiency.TotalCompositionUnknown {
		t.Fatalf("a sparse export must not report known results: %+v", ro)
	}
}

func TestCLIContractAndExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artel-efficiency") {
		t.Fatalf("--help failed: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"--version"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artel-efficiency") {
		t.Fatalf("--version failed: code=%d out=%q", code, out.String())
	}

	// Missing input -> exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{}, &out, &errOut); code != 2 || errOut.Len() == 0 {
		t.Fatalf("expected exit 2 with no args, got code=%d err=%q", code, errOut.String())
	}

	// Invalid format -> exit 2.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--format", "yaml", "--input", "x.json"}, &out, &errOut); code != 2 {
		t.Fatalf("expected exit 2 on invalid format, got %d", code)
	}

	// Missing file -> exit 1.
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--input", filepath.Join(t.TempDir(), "missing.json")}, &out, &errOut); code != 1 || errOut.Len() == 0 {
		t.Fatalf("expected exit 1 on missing file, got code=%d err=%q", code, errOut.String())
	}
}

func TestCLISummaryTableFormatsAndANSISanitization(t *testing.T) {
	dir := t.TempDir()
	// Include an ANSI escape sequence in label to prove text/markdown sanitization.
	psv := filepath.Join(dir, "sample.psv")
	content := "Тест \x1b[31mкрасный\x1b[0m | закрыт | 1 | 0 | 2,1000,800 | 1,4000,3500\n"
	if err := os.WriteFile(psv, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	// Text format strips ANSI escapes cleanly.
	var out, errOut bytes.Buffer
	if code := run([]string{"analyze", "--summary-table", psv, "--format", "text"}, &out, &errOut); code != 0 {
		t.Fatalf("analyze text failed: code=%d err=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), "\x1b[") {
		t.Fatalf("ANSI escape leaked into text output: %q", out.String())
	}
	if !strings.Contains(out.String(), "Тест красный") {
		t.Fatalf("expected sanitized label in output: %s", out.String())
	}

	// JSON format writes valid AnalysisReport to --output file.
	jsonOut := filepath.Join(dir, "report.json")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"--summary-table", psv, "--format", "json", "--output", jsonOut}, &out, &errOut); code != 0 {
		t.Fatalf("analyze json --output failed: code=%d err=%s", code, errOut.String())
	}
	if out.Len() != 0 {
		t.Fatalf("expected empty stdout when --output is used, got %q", out.String())
	}
	// #nosec G304 -- Test reads the temporary output file it just created inside t.TempDir().
	raw, err := os.ReadFile(jsonOut)
	if err != nil {
		t.Fatal(err)
	}
	var parsed efficiency.AnalysisReport
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid JSON written to --output: %v", err)
	}
	if parsed.Totals.Usage.ACPTurns != 3 || parsed.Totals.Usage.TotalTokens.Total == nil || *parsed.Totals.Usage.TotalTokens.Total != 5000 {
		t.Fatalf("unexpected parsed totals: %+v", parsed.Totals.Usage)
	}
}

func copyPilotExampleWithANSI(t *testing.T, examplePath string) (string, string, string) {
	t.Helper()
	tmp := t.TempDir()
	// #nosec G304 -- Test copies its own published fixture file into t.TempDir().
	rawExample, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	rawANSI := strings.Replace(string(rawExample), "Synthetic 3-pair example (fictional data)", `Synthetic \u001b[31mred\u001b[0m example`, 1)
	tmpManifest := filepath.Join(tmp, "pilot.json")
	// #nosec G703 -- Destination is directly under t.TempDir().
	if err := os.WriteFile(tmpManifest, []byte(rawANSI), 0o600); err != nil {
		t.Fatal(err)
	}
	artDir := filepath.Join(tmp, "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"p1b-stats-request.json", "p1b-rev-01.json", "p1s-rev-01.json", "p1s-flow-history.json"} {
		src := filepath.Join(filepath.Dir(examplePath), "artifacts", name)
		// #nosec G304 -- Test copies known fixture artifacts into t.TempDir().
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		// #nosec G703 -- Destination is a constant filename under t.TempDir()/artifacts.
		if err := os.WriteFile(filepath.Join(artDir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return tmp, tmpManifest, artDir
}

func TestCLIPilotSubcommandAndOutputOverwriteProtection(t *testing.T) {
	examplePath := filepath.Join("..", "..", "docs", "experiments", "agent-efficiency", "token-utility", "example-pilot.json")

	// Verify published synthetic 3-pair example works across json, markdown, and text.
	var out, errOut bytes.Buffer
	if code := run([]string{"pilot", "--manifest", examplePath, "--format", "json"}, &out, &errOut); code != 0 {
		t.Fatalf("pilot json failed: code=%d err=%s", code, errOut.String())
	}
	var rep efficiency.PilotReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("invalid pilot JSON: %v", err)
	}
	if rep.Decision != efficiency.PilotDecisionContinuePilot || !rep.EconomyClaimAllowed || rep.RuleChangeAuthorized {
		t.Fatalf("unexpected published example verdict: decision=%s economy=%t rule_change=%t gaps=%v",
			rep.Decision, rep.EconomyClaimAllowed, rep.RuleChangeAuthorized, rep.CompletenessGaps)
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"pilot", "--manifest", examplePath, "--format", "markdown"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "## Stage Token Split") {
		t.Fatalf("pilot markdown failed: code=%d err=%s", code, errOut.String())
	}

	// Invalid CLI flags return exit code 2.
	for _, badArgs := range [][]string{{"pilot"}, {"pilot", "--manifest", examplePath, "--format", "xml"}} {
		out.Reset()
		errOut.Reset()
		if code := run(badArgs, &out, &errOut); code != 2 {
			t.Fatalf("expected exit 2 for %v, got %d", badArgs, code)
		}
	}

	tmp, tmpManifest, artDir := copyPilotExampleWithANSI(t, examplePath)

	out.Reset()
	errOut.Reset()
	if code := run([]string{"pilot", "--manifest", tmpManifest, "--format", "text"}, &out, &errOut); code != 0 {
		t.Fatalf("pilot text failed: code=%d err=%s", code, errOut.String())
	}
	if strings.Contains(out.String(), "\x1b[") || !strings.Contains(out.String(), "Synthetic red example") {
		t.Fatalf("expected ANSI-sanitized pilot text, got %q", out.String())
	}

	aliasPath := filepath.Join(tmp, "manifest-alias.json")
	if err := os.Symlink(tmpManifest, aliasPath); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{tmpManifest, aliasPath, filepath.Join(artDir, "p1b-rev-01.json")} {
		out.Reset()
		errOut.Reset()
		if code := run([]string{"pilot", "--manifest", tmpManifest, "--output", forbidden}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "refusing to overwrite") {
			t.Fatalf("expected overwrite refusal for %s, got code=%d err=%q", forbidden, code, errOut.String())
		}
	}

	goodOut := filepath.Join(tmp, "pilot-report.json")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"pilot", "--manifest", tmpManifest, "--format", "json", "--output", goodOut}, &out, &errOut); code != 0 || out.Len() != 0 {
		t.Fatalf("pilot --output failed: code=%d err=%s stdout=%q", code, errOut.String(), out.String())
	}
	assertWrittenPilotReportJSON(t, goodOut, efficiency.PilotDecisionContinuePilot)
}

func assertWrittenPilotReportJSON(t *testing.T, path, wantDecision string) {
	t.Helper()
	rawOut, err := os.ReadFile(path) // #nosec G304 -- reading temporary test output file
	if err != nil {
		t.Fatalf("expected output report file: %v", err)
	}
	var decoded efficiency.PilotReport
	if err := json.Unmarshal(rawOut, &decoded); err != nil {
		t.Fatalf("decode pilot JSON report: %v (raw=%q)", err, string(rawOut))
	}
	if decoded.Decision != wantDecision || !decoded.EconomyClaimAllowed || decoded.RuleChangeAuthorized {
		t.Fatalf("unexpected decoded pilot report: decision=%s econ=%t rule=%t",
			decoded.Decision, decoded.EconomyClaimAllowed, decoded.RuleChangeAuthorized)
	}
}

func TestCLIPilotOutputOverwriteProtectionWithSymlinkedPWD(t *testing.T) {
	// Reproduces logical $PWD pointing through a symlink while --output ../pilot.json
	// resolves against the physical working directory to the manifest itself.
	examplePath := filepath.Join("..", "..", "docs", "experiments", "agent-efficiency", "token-utility", "example-pilot.json")
	pilotsDir, manifestPath, _ := copyPilotExampleWithANSI(t, examplePath)
	runDir := filepath.Join(pilotsDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkPWD := filepath.Join(t.TempDir(), "current")
	if err := os.Symlink(runDir, symlinkPWD); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(runDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	t.Setenv("PWD", symlinkPWD)

	var out, errOut bytes.Buffer
	code := run([]string{"pilot", "--manifest", manifestPath, "--output", "../pilot.json"}, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "refusing to overwrite") {
		t.Fatalf("expected overwrite refusal for ../pilot.json under symlinked PWD, got code=%d err=%q", code, errOut.String())
	}
}
