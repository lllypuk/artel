package revmuxrun

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func sampleValidJSON(task, run string, expected, reported int, degraded, findings string, gatePassed bool, gatingCount int) []byte {
	var missing []string
	if err := json.Unmarshal([]byte(degraded), &missing); err != nil {
		panic(err)
	}
	var agents []string
	for i := range reported {
		agents = append(agents, fmt.Sprintf(`{"name":"agent-%d","degraded":false}`, i))
	}
	for _, name := range missing {
		agents = append(agents, fmt.Sprintf(`{"name":%q,"degraded":true}`, name))
	}
	return []byte(fmt.Sprintf(`{
  "scope": {"task": %q, "run": %q, "scope_path": "/tmp/scope.md"},
  "sources": {"expected": %d, "reported": %d, "degraded": %s, "agents": [%s]},
  "findings": %s,
  "open_questions": [{"id": "q1", "question": "Check edge case?"}],
  "gate_passed": %t,
  "gating_count": %d
}`, task, run, expected, reported, degraded, strings.Join(agents, ","), findings, gatePassed, gatingCount))
}

func TestParseReportPassedAndMinorOnly(t *testing.T) {
	res := ParseReport(sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[]`, true, 0), 0, "t1", "01-initial")
	if res.Outcome != OutcomePassed || !res.GatePassed || res.GatingCount != 0 || len(res.Findings) != 0 || len(res.OpenQuestions) != 1 {
		t.Fatalf("unexpected passed result: %+v", res)
	}

	findings := `[{"id":"f1","file":"a.go","line":10,"end_line":12,"severity":"minor","confidence":80,"title":"Minor style","body":"details","fix":"fix","verdict":"confirmed","reason":"ok","sources":["bugs"],"lenses":["quality"]}]`
	res = ParseReport(sampleValidJSON("t1", "01-initial", 4, 4, `[]`, findings, true, 0), 1, "t1", "01-initial")
	if res.Outcome != OutcomePassed || res.ExitCode != 1 || !res.GatePassed || res.GatingCount != 0 || len(res.Findings) != 1 {
		t.Fatalf("unexpected minor-only result: %+v", res)
	}
}

func TestParseReportFailedDegradedAndTruncated(t *testing.T) {
	findings := `[{"id":"f1","file":"a.go","line":10,"severity":"major","confidence":90,"title":"Bug","body":"broken","fix":"fix","verdict":"confirmed","sources":["bugs"],"lenses":["bugs"]}]`
	res := ParseReport(sampleValidJSON("t1", "01-initial", 4, 4, `[]`, findings, false, 1), 1, "t1", "01-initial")
	if res.Outcome != OutcomeFailed || res.GatePassed || res.GatingCount != 1 || len(res.Findings) != 1 {
		t.Fatalf("unexpected failed result: %+v", res)
	}

	res = ParseReport(sampleValidJSON("t1", "01-initial", 4, 3, `["adversarial"]`, `[]`, false, 0), 0, "t1", "01-initial")
	if res.Outcome != OutcomeDegraded || res.GatePassed || !strings.Contains(res.Reason, "adversarial") {
		t.Fatalf("unexpected degraded result: %+v", res)
	}

	var items []string
	for i := range 205 {
		sev := "minor"
		switch i {
		case 204:
			sev = "critical"
		case 203:
			sev = "major"
		}
		items = append(items, fmt.Sprintf(`{"id":"f%d","severity":%q,"title":"item"}`, i, sev))
	}
	raw := sampleValidJSON("t1", "01-initial", 4, 4, `[]`, "["+strings.Join(items, ",")+"]", false, 2)
	res = ParseReport(raw, 1, "t1", "01-initial")
	if res.Outcome != OutcomeFailed || !res.FindingsTruncated || len(res.Findings) != maxStoredFindings || res.GatingCount != 2 {
		t.Fatalf("unexpected truncated result: outcome=%s truncated=%v len=%d gating=%d", res.Outcome, res.FindingsTruncated, len(res.Findings), res.GatingCount)
	}
	if res.Findings[0].Severity != "critical" || res.Findings[1].Severity != "major" {
		t.Fatalf("expected critical/major prioritized first, got %s %s", res.Findings[0].Severity, res.Findings[1].Severity)
	}
}

func TestParseReportRejectsInvalidPayloads(t *testing.T) {
	clean := string(sampleValidJSON("t1", "01-initial", 1, 1, `[]`, `[]`, true, 0))
	cases := []struct {
		name     string
		exitCode int
		data     []byte
	}{
		{"empty-exit-1", 1, []byte(clean)},
		{"minor-exit-0", 0, sampleValidJSON("t1", "01-initial", 1, 1, `[]`, `[{"severity":"minor","title":"x"}]`, true, 0)},
		{"hidden-degraded-agent", 0, []byte(strings.Replace(clean, `"degraded":false`, `"degraded":true`, 1))},
		{"bad-question-beyond-limit", 0, []byte(strings.Replace(clean, `{"id": "q1", "question": "Check edge case?"}`, strings.Repeat(`"q",`, maxStoredOpenQuestions)+"123", 1))},
		{"exit-2-with-clean-json", 2, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[]`, true, 0)},
		{"empty-output", 0, nil},
		{"trailing-json", 0, append(sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[]`, true, 0), []byte(`{"extra":1}`)...)},
		{"duplicate-key", 0, []byte(`{"scope":{"task":"t1","run":"01-initial"},"scope":{"task":"t1","run":"01-initial"},"sources":{"expected":1,"reported":1,"degraded":[],"agents":[{"name":"peer","degraded":false}]},"findings":[],"gate_passed":true,"gating_count":0}`)},
		{"case-aliased-key", 0, []byte(`{"Scope":{"task":"t1","run":"01-initial"},"sources":{"expected":1,"reported":1,"degraded":[],"agents":[{"name":"peer","degraded":false}]},"findings":[],"gate_passed":true,"gating_count":0}`)},
		{"wrong-task", 0, sampleValidJSON("other", "01-initial", 4, 4, `[]`, `[]`, true, 0)},
		{"wrong-run", 0, sampleValidJSON("t1", "02-after-fix", 4, 4, `[]`, `[]`, true, 0)},
		{"null-findings", 0, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `null`, true, 0)},
		{"null-degraded", 0, sampleValidJSON("t1", "01-initial", 4, 4, `null`, `[]`, true, 0)},
		{"reported-mismatch-without-degraded", 0, sampleValidJSON("t1", "01-initial", 4, 3, `[]`, `[]`, true, 0)},
		{"gate-passed-true-with-degraded", 0, sampleValidJSON("t1", "01-initial", 4, 3, `["adv"]`, `[]`, true, 0)},
		{"gate-passed-false-when-clean", 0, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[]`, false, 0)},
		{"gating-count-mismatch", 1, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[{"severity":"major","title":"x"}]`, false, 0)},
		{"gate-passed-true-with-major", 1, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[{"severity":"major","title":"x"}]`, true, 1)},
		{"nul-byte", 0, append(sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[]`, true, 0), 0)},
		{"bad-severity", 1, sampleValidJSON("t1", "01-initial", 4, 4, `[]`, `[{"severity":"info","title":"x"}]`, true, 0)},
		{"bad-open-question-type", 0, []byte(`{"scope":{"task":"t1","run":"01-initial"},"sources":{"expected":1,"reported":1,"degraded":[],"agents":[{"name":"peer","degraded":false}]},"findings":[],"open_questions":[123],"gate_passed":true,"gating_count":0}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := ParseReport(tc.data, tc.exitCode, "t1", "01-initial")
			if res.Outcome != OutcomeError {
				t.Fatalf("expected OutcomeError, got %+v", res)
			}
		})
	}
}
