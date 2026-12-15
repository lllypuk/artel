package revmuxrun

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func i64(v int64) *int64 { return &v }

func assertInt64Ptr(t *testing.T, label string, got, want *int64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s = %d, want nil", label, *got)
		}
		return
	}
	if got == nil || *got != *want {
		t.Fatalf("%s = %v, want %d", label, got, *want)
	}
}

func assertTelemetryState(t *testing.T, tel *domain.RequestReviewTelemetry, wantStatus domain.RequestReviewTelemetryStatus, wantSource domain.RequestReviewTelemetrySource, wantDur, wantTok *int64) {
	t.Helper()
	if tel == nil {
		t.Fatal("telemetry is nil")
	}
	if tel.Status != wantStatus || tel.Source != wantSource {
		t.Fatalf("telemetry status/source = %s/%s, want %s/%s (%+v)", tel.Status, tel.Source, wantStatus, wantSource, tel)
	}
	assertInt64Ptr(t, "duration_ms", tel.DurationMS, wantDur)
	assertInt64Ptr(t, "tokens", tel.Tokens, wantTok)
}

func reportWithExtra(task, run string, expected, reported int, degraded, findings string, gatePassed bool, gatingCount int, extra string) []byte {
	base := string(sampleValidJSON(task, run, expected, reported, degraded, findings, gatePassed, gatingCount))
	if extra == "" {
		return []byte(base)
	}
	idx := strings.LastIndex(base, "}")
	return []byte(base[:idx] + ",\n" + extra + "\n}")
}

func TestParseReportTelemetryNoStageResumAndZeroVsNull(t *testing.T) {
	t.Run("run-totals-not-resummed-with-stages", func(t *testing.T) {
		raw := reportWithExtra("t1", "01-initial", 2, 2, `[]`, `[]`, true, 0, `"stats": {
			"started_at": "2026-12-15T10:00:00Z",
			"finished_at": "2026-12-15T10:05:33Z",
			"duration_ms": 333000,
			"tokens": 184920,
			"stages": [
				{"name": "find", "duration_ms": 201000, "tokens": 141200},
				{"name": "synthesis", "duration_ms": 62000, "tokens": 25270},
				{"name": "verify", "duration_ms": 68000, "tokens": 18450}
			]
		}`)
		res := ParseReport(raw, 0, "t1", "01-initial")
		if res.Outcome != OutcomePassed || !res.GatePassed {
			t.Fatalf("unexpected result: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReport, i64(333000), i64(184920))
		if res.Telemetry.RevmuxStartedAt == nil || *res.Telemetry.RevmuxStartedAt != "2026-12-15T10:00:00Z" ||
			res.Telemetry.RevmuxFinishedAt == nil || *res.Telemetry.RevmuxFinishedAt != "2026-12-15T10:05:33Z" {
			t.Fatalf("unexpected telemetry timestamps: %+v", res.Telemetry)
		}
	})

	t.Run("explicit-zero-is-complete-not-null", func(t *testing.T) {
		raw := reportWithExtra("t1", "01-initial", 1, 1, `[]`, `[]`, true, 0, `"stats": {"duration_ms": 0, "tokens": 0}`)
		res := ParseReport(raw, 0, "t1", "01-initial")
		if res.Outcome != OutcomePassed {
			t.Fatalf("unexpected zero telemetry result: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReport, i64(0), i64(0))
	})

	t.Run("partial-never-falls-back-to-summing-stages", func(t *testing.T) {
		raw := reportWithExtra("t1", "01-initial", 1, 1, `[]`, `[]`, true, 0, `"stats": {
			"duration_ms": 4200,
			"tokens": null,
			"stages": [{"name": "find", "duration_ms": 4200, "tokens": 99999}]
		}`)
		res := ParseReport(raw, 0, "t1", "01-initial")
		if res.Outcome != OutcomePassed {
			t.Fatalf("unexpected partial result: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceReport, i64(4200), nil)
	})

	t.Run("degraded-report-marks-telemetry-partial", func(t *testing.T) {
		raw := reportWithExtra("t1", "01-initial", 2, 1, `["adversarial"]`, `[]`, false, 0, `"stats": {"duration_ms": 15000, "tokens": 42000}`)
		res := ParseReport(raw, 0, "t1", "01-initial")
		if res.Outcome != OutcomeDegraded {
			t.Fatalf("expected degraded outcome, got %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceReport, i64(15000), i64(42000))
	})
}

func TestParseReportCorruptStatsNeverChangesVerdict(t *testing.T) {
	corruptCases := []struct {
		name  string
		extra string
	}{
		{"non-object", `"stats": "corrupt"`},
		{"negative-tokens", `"stats": {"duration_ms": 1000, "tokens": -1}`},
		{"negative-duration", `"stats": {"duration_ms": -10, "tokens": 100}`},
		{"float-tokens", `"stats": {"duration_ms": 1000, "tokens": 12.5}`},
		{"string-tokens", `"stats": {"duration_ms": 1000, "tokens": "100"}`},
		{"overflow-tokens", `"stats": {"duration_ms": 1000, "tokens": 99999999999999999999999}`},
		{"case-alias", `"stats": {"duration_ms": 1000, "Tokens": 100}`},
		{"reversed-timestamps", `"stats": {"duration_ms": 1000, "tokens": 100, "started_at": "2026-12-15T10:05:00Z", "finished_at": "2026-12-15T10:00:00Z"}`},
		{"bad-timestamp", `"stats": {"duration_ms": 1000, "tokens": 100, "finished_at": "not-a-time"}`},
	}
	for _, tc := range corruptCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := reportWithExtra("t1", "01-initial", 1, 1, `[]`, `[]`, true, 0, tc.extra)
			res := ParseReport(raw, 0, "t1", "01-initial")
			if res.Outcome != OutcomePassed || !res.GatePassed || res.GatingCount != 0 {
				t.Fatalf("corrupt stats altered verdict: %+v", res)
			}
			assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)
		})
	}
}

func writeTestManifest(t *testing.T, reviewsRoot, reqID, task, runName, body string) string {
	t.Helper()
	dir := filepath.Join(reviewsRoot, reqID, "tasks", task, runName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunnerManifestTelemetryBindingAndFallback(t *testing.T) {
	modeFile, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("bound-top-level-manifest-no-resum-no-leak", func(t *testing.T) {
		in.RevmuxRun = "01-manifest-top"
		writeTestManifest(t, reviewsRoot, reqID, in.RevmuxTask, in.RevmuxRun, `{
			"task": "`+in.RevmuxTask+`",
			"run": "`+in.RevmuxRun+`",
			"profile": "`+in.Profile+`",
			"scope_path": "/private/secret/scope.md",
			"started_at": "2026-12-15T11:00:00Z",
			"finished_at": "2026-12-15T11:02:00Z",
			"duration_ms": 120000,
			"tokens": 64000,
			"degraded": [],
			"prompts": [{"text": "SECRET_PROMPT_TEXT"}],
			"agents": [{"name": "reviewer", "tokens": 40000, "degraded": false}, {"name": "adversarial", "tokens": 10000, "degraded": false}],
			"stages": [{"name": "find", "duration_ms": 90000, "tokens": 50000}, {"name": "verify", "duration_ms": 30000, "tokens": 14000}]
		}`)
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomePassed || !res.GatePassed {
			t.Fatalf("unexpected result: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceManifest, i64(120000), i64(64000))
		encoded, err := json.Marshal(res.Telemetry)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "SECRET_PROMPT_TEXT") || strings.Contains(string(encoded), "/private/secret/scope.md") {
			t.Fatalf("private manifest content leaked into telemetry: %s", encoded)
		}
	})

	t.Run("bound-nested-scope-manifest-explicit-zero", func(t *testing.T) {
		in.RevmuxRun = "02-manifest-scope"
		writeTestManifest(t, reviewsRoot, reqID, in.RevmuxTask, in.RevmuxRun, `{
			"scope": {"task": "`+in.RevmuxTask+`", "run": "`+in.RevmuxRun+`"},
			"duration_ms": 0,
			"tokens": 0
		}`)
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomePassed {
			t.Fatalf("unexpected nested-scope result: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceManifest, i64(0), i64(0))
	})

	t.Run("exit2-with-bound-manifest-records-partial-error-telemetry", func(t *testing.T) {
		if err := os.WriteFile(modeFile, []byte("exit2"), 0o600); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.WriteFile(modeFile, []byte("ok"), 0o600) }()
		in.RevmuxRun = "03-exit2-manifest"
		writeTestManifest(t, reviewsRoot, reqID, in.RevmuxTask, in.RevmuxRun, `{
			"task": "`+in.RevmuxTask+`",
			"run": "`+in.RevmuxRun+`",
			"profile": "`+in.Profile+`",
			"finished_at": "2026-12-15T11:10:00Z",
			"duration_ms": 8800,
			"tokens": 12345
		}`)
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomeError || res.ExitCode != 2 {
			t.Fatalf("expected OutcomeError exit 2, got %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceManifest, i64(8800), i64(12345))
	})
}

func TestRunnerManifestRejectsHostileAndSpecialFilesWithoutChangingVerdict(t *testing.T) {
	modeFile, cfg, in, reviewsRoot, reqID := setupRunnerTestFixture(t)
	if err := os.WriteFile(modeFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	badCases := []struct {
		name string
		body string
	}{
		{"wrong-task", `{"task":"foreign-task","run":"RUN","duration_ms":100,"tokens":200}`},
		{"wrong-run", `{"task":"TASK","run":"99-other","duration_ms":100,"tokens":200}`},
		{"wrong-profile", `{"task":"TASK","run":"RUN","profile":"other-profile","duration_ms":100,"tokens":200}`},
		{"mismatched-degraded", `{"task":"TASK","run":"RUN","degraded":["adversarial"],"duration_ms":100,"tokens":200}`},
		{"blank-finished-at", `{"task":"TASK","run":"RUN","finished_at":"","duration_ms":100,"tokens":200}`},
		{"empty-claimed-marker", ``},
		{"corrupt-json", `{"task":"TASK",`},
		{"duplicate-key", `{"task":"TASK","run":"RUN","tokens":100,"tokens":200}`},
		{"case-alias-task", `{"Task":"TASK","task":"TASK","run":"RUN","duration_ms":100,"tokens":200}`},
		{"negative-tokens", `{"task":"TASK","run":"RUN","duration_ms":100,"tokens":-5}`},
		{"stages-only-no-totals", `{"task":"TASK","run":"RUN","stages":[{"name":"find","duration_ms":100,"tokens":500}]}`},
		{"conflicting-nested-scope", `{"task":"TASK","run":"RUN","scope":{"task":"TASK","run":"wrong"},"duration_ms":100,"tokens":200}`},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			in.RevmuxRun = "10-bad-" + tc.name
			body := strings.ReplaceAll(strings.ReplaceAll(tc.body, "TASK", in.RevmuxTask), "RUN", in.RevmuxRun)
			writeTestManifest(t, reviewsRoot, reqID, in.RevmuxTask, in.RevmuxRun, body)
			res := Run(t.Context(), cfg, in)
			if res.Outcome != OutcomePassed || !res.GatePassed {
				t.Fatalf("case %s altered verdict: %+v", tc.name, res)
			}
			assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)
		})
	}

	t.Run("symlink-manifest", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "outside-manifest.json")
		in.RevmuxRun = "20-symlink"
		if err := os.WriteFile(outside, []byte(`{"task":"`+in.RevmuxTask+`","run":"`+in.RevmuxRun+`","duration_ms":500,"tokens":600}`), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, in.RevmuxRun)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "manifest.json")); err != nil {
			t.Fatal(err)
		}
		res := Run(t.Context(), cfg, in)
		if res.Outcome != OutcomePassed {
			t.Fatalf("symlink manifest altered verdict: %+v", res)
		}
		assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)
	})

	t.Run("fifo-manifest-nonblocking", func(t *testing.T) {
		in.RevmuxRun = "21-fifo"
		fifoDir := filepath.Join(reviewsRoot, reqID, "tasks", in.RevmuxTask, in.RevmuxRun)
		if err := os.MkdirAll(fifoDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(filepath.Join(fifoDir, "manifest.json"), 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan RunResult, 1)
		go func() { done <- Run(t.Context(), cfg, in) }()
		select {
		case res := <-done:
			if res.Outcome != OutcomePassed {
				t.Fatalf("fifo manifest altered verdict: %+v", res)
			}
			assertTelemetryState(t, res.Telemetry, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)
		case <-time.After(4 * time.Second):
			t.Fatal("fifo manifest blocked Run")
		}
	})
}

func TestBuildRunTelemetryCrossChecksReportAndManifest(t *testing.T) {
	sources := &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}

	t.Run("matching-report-and-manifest-merge-missing-field", func(t *testing.T) {
		rep := parsedTelemetry{durationMS: i64(5000)}
		man := parsedTelemetry{durationMS: i64(5000), tokens: i64(12000), scopePath: "/a/scope.md"}
		tel := buildRunTelemetry(OutcomePassed, sources, "/a/scope.md", rep, true, man, true)
		assertTelemetryState(t, tel, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReportAndManifest, i64(5000), i64(12000))
	})

	t.Run("contradicting-manifest-discarded-in-favor-of-verified-report", func(t *testing.T) {
		rep := parsedTelemetry{durationMS: i64(5000)}
		man := parsedTelemetry{durationMS: i64(9999), tokens: i64(12000)}
		tel := buildRunTelemetry(OutcomePassed, sources, "", rep, true, man, true)
		assertTelemetryState(t, tel, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceReport, i64(5000), nil)
	})

	t.Run("scope-path-mismatch-discards-manifest-even-when-report-has-no-stats", func(t *testing.T) {
		man := parsedTelemetry{durationMS: i64(5000), tokens: i64(12000), scopePath: "/other/scope.md"}
		tel := buildRunTelemetry(OutcomePassed, sources, "/expected/scope.md", parsedTelemetry{}, false, man, true)
		assertTelemetryState(t, tel, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)
	})
}
