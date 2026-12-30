// Package revmuxrun invokes a trusted local revmux binary in an isolated
// directory and strictly validates its structured JSON output.
package revmuxrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	// MaxReportBytes bounds stdout captured from revmux.
	MaxReportBytes = 8 * 1024 * 1024

	maxJSONDepth           = 64
	maxStoredFindings      = 200
	maxStoredOpenQuestions = 50
)

// RunOutcome classifies a supervised revmux invocation.
type RunOutcome string

const (
	OutcomePassed         RunOutcome = "passed"
	OutcomeFailed         RunOutcome = "failed"
	OutcomeDegraded       RunOutcome = "degraded"
	OutcomeCleanupPending RunOutcome = "cleanup_pending"
	OutcomeError          RunOutcome = "error"
)

// RunResult holds the validated outcome, summary counters, and bounded items
// parsed from one revmux invocation.
type RunResult struct {
	Outcome           RunOutcome
	ExitCode          int
	GatePassed        bool
	GatingCount       int
	Sources           *domain.RequestReviewSources
	Findings          []domain.RequestReviewFinding
	OpenQuestions     []domain.RequestReviewOpenQuestion
	FindingsTruncated bool
	Diagnostic        *domain.RequestReviewDiagnostic
	Telemetry         *domain.RequestReviewTelemetry
	Reason            string
	PreSpawnFailed    bool
	Err               error
}

func errorResult(exitCode int, reason string) RunResult {
	return RunResult{
		Outcome:   OutcomeError,
		ExitCode:  exitCode,
		Findings:  []domain.RequestReviewFinding{},
		Telemetry: unavailableTelemetry(),
		Reason:    reason,
	}
}

func rejectDuplicateAndDeepJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var scan func(int) error
	scan = func(depth int) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		if delim != '{' && delim != '[' {
			return errors.New("unexpected JSON delimiter")
		}
		if depth >= maxJSONDepth {
			return errors.New("JSON nesting limit exceeded")
		}
		if delim == '{' {
			seen := make(map[string]bool)
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := kt.(string)
				if !ok || seen[key] {
					return errors.New("duplicate JSON object key")
				}
				seen[key] = true
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		} else {
			for dec.More() {
				if err := scan(depth + 1); err != nil {
					return err
				}
			}
		}
		_, err = dec.Token()
		return err
	}
	if err := scan(0); err != nil {
		return errors.New("invalid revmux JSON report")
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON output after revmux report")
	}
	return nil
}

func decodeObjectMap(raw []byte) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("expected JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return nil, errors.New("invalid JSON object")
	}
	return fields, nil
}

func decodeArrayItems(raw []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("expected JSON array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil || items == nil {
		return nil, errors.New("invalid JSON array")
	}
	return items, nil
}

func decodeStrictString(fields map[string]json.RawMessage, key string, required bool) (string, error) {
	raw, ok := fields[key]
	if !ok {
		if required {
			return "", fmt.Errorf("missing required field %s", key)
		}
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return "", fmt.Errorf("field %s must not be null", key)
	}
	var out string
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return "", fmt.Errorf("field %s must be a string", key)
	}
	return out, nil
}

func decodeStrictInt(fields map[string]json.RawMessage, key string, required bool) (int, error) {
	raw, ok := fields[key]
	if !ok {
		if required {
			return 0, fmt.Errorf("missing required field %s", key)
		}
		return 0, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("field %s must not be null", key)
	}
	var out int
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return 0, fmt.Errorf("field %s must be an integer", key)
	}
	return out, nil
}

func decodeStrictBool(fields map[string]json.RawMessage, key string) (bool, error) {
	raw, ok := fields[key]
	if !ok {
		return false, fmt.Errorf("missing required field %s", key)
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return false, fmt.Errorf("field %s must not be null", key)
	}
	var out bool
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return false, fmt.Errorf("field %s must be a boolean", key)
	}
	return out, nil
}

func decodeStringList(fields map[string]json.RawMessage, key string, required, nonEmptyItems bool) ([]string, error) {
	raw, ok := fields[key]
	if !ok {
		if required {
			return nil, fmt.Errorf("missing required field %s", key)
		}
		return []string{}, nil
	}
	items, err := decodeArrayItems(raw)
	if err != nil {
		return nil, fmt.Errorf("field %s: %w", key, err)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if bytes.Equal(bytes.TrimSpace(item), []byte("null")) || json.Unmarshal(item, &s) != nil {
			return nil, fmt.Errorf("field %s must contain strings", key)
		}
		if nonEmptyItems && strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("field %s contains blank entry", key)
		}
		out = append(out, boundText(s, 200))
	}
	return out, nil
}

func boundText(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// Trim back to a valid UTF-8 rune boundary.
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func parseReportScope(root map[string]json.RawMessage, expectedTask, expectedRun string) (string, error) {
	raw, ok := root["scope"]
	if !ok {
		return "", errors.New("missing revmux scope")
	}
	scopeMap, err := decodeObjectMap(raw)
	if err != nil {
		return "", errors.New("invalid revmux scope")
	}
	task, err := decodeStrictString(scopeMap, "task", true)
	if err != nil {
		return "", errors.New("invalid revmux scope task")
	}
	run, err := decodeStrictString(scopeMap, "run", true)
	if err != nil {
		return "", errors.New("invalid revmux scope run")
	}
	if task != expectedTask || run != expectedRun {
		return "", errors.New("revmux report scope mismatch")
	}
	scopePath, err := decodeOptionalStringField(scopeMap, "scope_path")
	if err != nil {
		scopePath = ""
	}
	return scopePath, nil
}

func validateRoster(raw json.RawMessage, expected, reported int, degraded []string) error {
	agents, err := decodeArrayItems(raw)
	if err != nil || len(agents) != expected || len(degraded) != expected-reported {
		return errors.New("inconsistent revmux source counts")
	}
	missing := make(map[string]bool, len(degraded))
	for _, name := range degraded {
		if missing[name] {
			return errors.New("duplicate degraded revmux source")
		}
		missing[name] = true
	}
	seen := make(map[string]bool, len(agents))
	for _, agent := range agents {
		fields, err := decodeObjectMap(agent)
		if err != nil {
			return errors.New("invalid revmux agent")
		}
		name, err := decodeStrictString(fields, "name", true)
		if err != nil || strings.TrimSpace(name) == "" || seen[name] {
			return errors.New("invalid or duplicate revmux agent name")
		}
		seen[name] = true
		flag, err := decodeStrictBool(fields, "degraded")
		if err != nil || flag != missing[name] {
			return errors.New("inconsistent revmux agent status")
		}
		delete(missing, name)
	}
	if len(missing) != 0 {
		return errors.New("unknown degraded revmux source")
	}
	return nil
}

func parseReportSources(root map[string]json.RawMessage) (*domain.RequestReviewSources, error) {
	raw, ok := root["sources"]
	if !ok {
		return nil, errors.New("missing revmux sources")
	}
	srcMap, err := decodeObjectMap(raw)
	if err != nil {
		return nil, errors.New("invalid revmux sources")
	}
	expected, err := decodeStrictInt(srcMap, "expected", true)
	if err != nil {
		return nil, errors.New("invalid revmux sources.expected")
	}
	reported, err := decodeStrictInt(srcMap, "reported", true)
	if err != nil {
		return nil, errors.New("invalid revmux sources.reported")
	}
	degraded, err := decodeStringList(srcMap, "degraded", true, true)
	if err != nil {
		return nil, errors.New("invalid revmux sources.degraded")
	}
	if expected < 1 || reported < 0 || reported > expected {
		return nil, errors.New("invalid revmux source counts")
	}
	if err := validateRoster(srcMap["agents"], expected, reported, degraded); err != nil {
		return nil, err
	}
	return &domain.RequestReviewSources{
		Expected: expected,
		Reported: reported,
		Degraded: degraded,
	}, nil
}

func parseFinding(raw json.RawMessage) (domain.RequestReviewFinding, error) {
	var f domain.RequestReviewFinding
	obj, err := decodeObjectMap(raw)
	if err != nil {
		return f, errors.New("invalid revmux finding")
	}
	severity, err := decodeStrictString(obj, "severity", true)
	if err != nil || (severity != "critical" && severity != "major" && severity != "minor") {
		return f, errors.New("invalid revmux finding severity")
	}
	confidence, err := decodeStrictInt(obj, "confidence", false)
	if err != nil || confidence < 0 || confidence > 100 {
		return f, errors.New("invalid revmux finding confidence")
	}
	line, err := decodeStrictInt(obj, "line", false)
	if err != nil || line < 0 {
		return f, errors.New("invalid revmux finding line")
	}
	endLine, err := decodeStrictInt(obj, "end_line", false)
	if err != nil || endLine < 0 {
		return f, errors.New("invalid revmux finding end_line")
	}
	sources, err := decodeStringList(obj, "sources", false, true)
	if err != nil {
		return f, errors.New("invalid revmux finding sources")
	}
	lenses, err := decodeStringList(obj, "lenses", false, true)
	if err != nil {
		return f, errors.New("invalid revmux finding lenses")
	}
	strFields := []struct {
		key string
		dst *string
		max int
	}{
		{"id", &f.ID, 200},
		{"file", &f.File, 512},
		{"title", &f.Title, 512},
		{"body", &f.Body, 4096},
		{"fix", &f.Fix, 4096},
		{"verdict", &f.Verdict, 64},
		{"reason", &f.Reason, 1024},
	}
	for _, sf := range strFields {
		v, err := decodeStrictString(obj, sf.key, false)
		if err != nil {
			return f, err
		}
		*sf.dst = boundText(v, sf.max)
	}
	f.Severity = severity
	f.Confidence = confidence
	f.Line = line
	f.EndLine = endLine
	f.Sources = sources
	f.Lenses = lenses
	return f, nil
}

func parseReportFindings(root map[string]json.RawMessage) ([]domain.RequestReviewFinding, int, bool, error) {
	raw, ok := root["findings"]
	if !ok {
		return nil, 0, false, errors.New("missing revmux findings")
	}
	items, err := decodeArrayItems(raw)
	if err != nil {
		return nil, 0, false, errors.New("invalid revmux findings")
	}
	all := make([]domain.RequestReviewFinding, 0, len(items))
	gating := 0
	for _, item := range items {
		f, err := parseFinding(item)
		if err != nil {
			return nil, 0, false, err
		}
		if f.Severity == "critical" || f.Severity == "major" {
			gating++
		}
		all = append(all, f)
	}
	if len(all) <= maxStoredFindings {
		return all, gating, false, nil
	}
	bounded := make([]domain.RequestReviewFinding, 0, maxStoredFindings)
	for _, sev := range []string{"critical", "major", "minor"} {
		for _, f := range all {
			if f.Severity == sev && len(bounded) < maxStoredFindings {
				bounded = append(bounded, f)
			}
		}
	}
	return bounded, gating, true, nil
}

func parseOpenQuestions(root map[string]json.RawMessage) ([]domain.RequestReviewOpenQuestion, error) {
	raw, ok := root["open_questions"]
	if !ok {
		return nil, nil
	}
	items, err := decodeArrayItems(raw)
	if err != nil {
		return nil, errors.New("invalid revmux open_questions")
	}
	out := make([]domain.RequestReviewOpenQuestion, 0, min(len(items), maxStoredOpenQuestions))
	for _, item := range items {
		q, err := parseSingleOpenQuestion(item)
		if err != nil {
			return nil, err
		}
		if len(out) < maxStoredOpenQuestions {
			out = append(out, q)
		}
	}
	return out, nil
}

func parseSingleOpenQuestion(raw json.RawMessage) (domain.RequestReviewOpenQuestion, error) {
	var q domain.RequestReviewOpenQuestion
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return q, errors.New("invalid revmux open question string")
		}
		q.Question = boundText(text, 1024)
		return q, nil
	}
	obj, err := decodeObjectMap(trimmed)
	if err != nil {
		return q, errors.New("invalid revmux open question item")
	}
	line, err := decodeStrictInt(obj, "line", false)
	if err != nil || line < 0 {
		return q, errors.New("invalid revmux open question line")
	}
	q.Line = line
	if q.Sources, err = decodeStringList(obj, "sources", false, true); err != nil {
		return q, errors.New("invalid revmux open question sources")
	}
	if q.Lenses, err = decodeStringList(obj, "lenses", false, true); err != nil {
		return q, errors.New("invalid revmux open question lenses")
	}
	for _, sf := range []struct {
		key string
		dst *string
		max int
	}{
		{"id", &q.ID, 200},
		{"file", &q.File, 512},
		{"question", &q.Question, 1024},
		{"title", &q.Title, 512},
		{"body", &q.Body, 2048},
	} {
		v, err := decodeStrictString(obj, sf.key, false)
		if err != nil {
			return q, err
		}
		*sf.dst = boundText(v, sf.max)
	}
	return q, nil
}

func validateRawReportJSON(data []byte, exitCode int) (map[string]json.RawMessage, error) {
	if exitCode != 0 && exitCode != 1 {
		return nil, fmt.Errorf("revmux exited with code %d", exitCode)
	}
	if len(data) == 0 {
		return nil, errors.New("revmux produced empty output")
	}
	if len(data) > MaxReportBytes {
		return nil, errors.New("revmux report exceeded size limit")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("revmux report is not valid UTF-8")
	}
	if err := rejectDuplicateAndDeepJSON(data); err != nil {
		return nil, err
	}
	root, err := decodeObjectMap(data)
	if err != nil {
		return nil, errors.New("revmux report must be a JSON object")
	}
	return root, nil
}

// ParseReport strictly parses and validates revmux stdout JSON alongside exitCode.
// Only exit codes 0 and 1 produce parsed findings; all invalid, mismatched, or
// contradictory reports return OutcomeError. Optional stats telemetry is
// extracted best-effort without altering the review verdict.
func ParseReport(data []byte, exitCode int, expectedTask, expectedRun string) RunResult {
	res, _, _, _ := parseReportWithTelemetry(data, exitCode, expectedTask, expectedRun)
	return res
}

func parseReportWithTelemetry(data []byte, exitCode int, expectedTask, expectedRun string) (RunResult, string, parsedTelemetry, bool) {
	root, err := validateRawReportJSON(data, exitCode)
	if err != nil {
		return errorResult(exitCode, err.Error()), "", parsedTelemetry{}, false
	}
	scopePath, err := parseReportScope(root, expectedTask, expectedRun)
	if err != nil {
		return errorResult(exitCode, err.Error()), "", parsedTelemetry{}, false
	}
	sources, err := parseReportSources(root)
	if err != nil {
		return errorResult(exitCode, err.Error()), "", parsedTelemetry{}, false
	}
	findings, actualGating, truncated, err := parseReportFindings(root)
	if err != nil {
		return errorResult(exitCode, err.Error()), "", parsedTelemetry{}, false
	}
	if (exitCode == 1) != (len(findings) > 0) {
		return errorResult(exitCode, "revmux exit code contradicts findings"), "", parsedTelemetry{}, false
	}
	openQuestions, err := parseOpenQuestions(root)
	if err != nil {
		return errorResult(exitCode, err.Error()), "", parsedTelemetry{}, false
	}
	gatePassed, err := decodeStrictBool(root, "gate_passed")
	if err != nil {
		return errorResult(exitCode, "invalid revmux gate_passed"), "", parsedTelemetry{}, false
	}
	gatingCount, err := decodeStrictInt(root, "gating_count", true)
	if err != nil || gatingCount < 0 || gatingCount != actualGating {
		return errorResult(exitCode, "inconsistent revmux gating_count"), "", parsedTelemetry{}, false
	}
	wantPassed := len(sources.Degraded) == 0 && gatingCount == 0
	if gatePassed != wantPassed {
		return errorResult(exitCode, "contradictory revmux gate_passed state"), "", parsedTelemetry{}, false
	}
	res := RunResult{
		ExitCode:          exitCode,
		GatePassed:        gatePassed,
		GatingCount:       gatingCount,
		Sources:           sources,
		Findings:          findings,
		OpenQuestions:     openQuestions,
		FindingsTruncated: truncated,
	}
	switch {
	case len(sources.Degraded) > 0:
		res.Outcome = OutcomeDegraded
		res.Reason = "revmux report incomplete (degraded sources: " + strings.Join(sources.Degraded, ", ") + ")"
	case gatePassed && gatingCount == 0:
		res.Outcome = OutcomePassed
	default:
		res.Outcome = OutcomeFailed
	}
	reportTel, hasReportStats := extractReportTelemetry(root)
	res.Telemetry = buildRunTelemetry(res.Outcome, res.Sources, scopePath, reportTel, hasReportStats, parsedTelemetry{}, false)
	return res, scopePath, reportTel, hasReportStats
}
