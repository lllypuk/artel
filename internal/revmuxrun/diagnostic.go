package revmuxrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	maxDiagnosticFileBytes = 2 * 1024 * 1024
	maxEventLinesScanned   = 4000
)

type roundEventSummary struct {
	lastStage         string
	stageStartedAt    map[string]time.Time
	stageRetriedAt    map[string]time.Time
	agentFault        map[string]string
	rateLimitedAgents map[string]bool
	degradedAgents    []string
}

func newRoundEventSummary() roundEventSummary {
	return roundEventSummary{
		stageStartedAt:    make(map[string]time.Time),
		stageRetriedAt:    make(map[string]time.Time),
		agentFault:        make(map[string]string),
		rateLimitedAgents: make(map[string]bool),
	}
}

func sanitizeKnobSource(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "default", "config", "flag":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func baseAppliedLimits(cfg Config, timeout time.Duration, maxRounds int) *domain.RequestReviewAppliedLimits {
	limits := &domain.RequestReviewAppliedLimits{
		TimeoutSeconds: int(timeout / time.Second),
		MaxRounds:      maxRounds,
	}
	if cfg.IdleTimeout > 0 {
		limits.IdleTimeoutSeconds = int(cfg.IdleTimeout / time.Second)
		limits.IdleTimeoutSource = "flag"
	}
	if cfg.HardTimeout > 0 {
		limits.HardTimeoutSeconds = int(cfg.HardTimeout / time.Second)
		limits.HardTimeoutSource = "flag"
	}
	return limits
}

func parseConfigAppliedLimits(catalogJSON []byte, cfg Config, timeout time.Duration, maxRounds int) *domain.RequestReviewAppliedLimits {
	limits := baseAppliedLimits(cfg, timeout, maxRounds)
	var catalog struct {
		Knobs []struct {
			Name   string `json:"name"`
			Value  any    `json:"value"`
			Source string `json:"source"`
		} `json:"knobs"`
	}
	if json.Unmarshal(catalogJSON, &catalog) != nil {
		return limits
	}
	for _, k := range catalog.Knobs {
		strVal, ok := k.Value.(string)
		if !ok || strings.TrimSpace(strVal) == "" {
			continue
		}
		dur, err := time.ParseDuration(strings.TrimSpace(strVal))
		if err != nil || dur <= 0 {
			continue
		}
		secs := int(dur / time.Second)
		if secs <= 0 {
			continue
		}
		src := sanitizeKnobSource(k.Source)
		switch k.Name {
		case "idle-timeout":
			limits.IdleTimeoutSeconds = secs
			if src != "" {
				limits.IdleTimeoutSource = src
			}
		case "hard-timeout":
			limits.HardTimeoutSeconds = secs
			if src != "" {
				limits.HardTimeoutSource = src
			}
		}
	}
	return limits
}

func readSafeRoundFile(tasksDir, roundDir, relPath string) ([]byte, bool) {
	if tasksDir == "" || roundDir == "" || !withinStrict(tasksDir, roundDir) {
		return nil, false
	}
	if err := local.CheckNoSymlinks(roundDir); err != nil {
		return nil, false
	}
	target := filepath.Join(roundDir, relPath)
	if !withinStrict(roundDir, target) {
		return nil, false
	}
	if err := local.CheckNoSymlinks(target); err != nil {
		return nil, false
	}
	root, err := os.OpenRoot(roundDir)
	if err != nil {
		return nil, false
	}
	defer func() { _ = root.Close() }()
	linfo, err := root.Lstat(relPath)
	if err != nil || !linfo.Mode().IsRegular() {
		return nil, false
	}
	f, err := root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || finfo.Size() <= 0 || finfo.Size() > maxDiagnosticFileBytes {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxDiagnosticFileBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxDiagnosticFileBytes {
		return nil, false
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, false
	}
	return data, true
}

func readFoundStageSources(tasksDir, roundDir string) *domain.RequestReviewSources {
	data, ok := readSafeRoundFile(tasksDir, roundDir, filepath.Join("stages", "1-found.json"))
	if !ok {
		return nil
	}
	if err := rejectDuplicateAndDeepJSON(data); err != nil {
		return nil
	}
	root, err := decodeObjectMap(data)
	if err != nil {
		return nil
	}
	sources, err := parseReportSources(root)
	if err != nil {
		return nil
	}
	return sources
}

func validRevmuxStage(stage string) string {
	switch stage {
	case "find", "synthesis", "verify":
		return stage
	default:
		return ""
	}
}

func isASCIIWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func containsWholeWord(text, word string) bool {
	if word == "" || len(word) > len(text) {
		return false
	}
	for start := 0; start <= len(text)-len(word); {
		idx := strings.Index(text[start:], word)
		if idx < 0 {
			return false
		}
		pos := start + idx
		leftOK := pos == 0 || !isASCIIWordChar(text[pos-1])
		rightPos := pos + len(word)
		rightOK := rightPos == len(text) || !isASCIIWordChar(text[rightPos])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func classifyTextFault(text string) string {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return ""
	}
	switch {
	case strings.Contains(lower, "all sources degraded"):
		return "all_sources_degraded"
	case strings.Contains(lower, "hard timeout") || strings.Contains(lower, "context deadline exceeded"):
		return "hard_timeout"
	case strings.Contains(lower, "idle timeout") || containsWholeWord(lower, "stalled"):
		return "idle_timeout"
	case strings.Contains(lower, "rate limit") || strings.Contains(lower, "429") || strings.Contains(lower, "529") || strings.Contains(lower, "throttl"):
		return "rate_limit"
	case strings.Contains(lower, "no structured output") || strings.Contains(lower, "invalid json") || strings.Contains(lower, "schema"):
		return "no_structured_output"
	case strings.Contains(lower, "exited -1"):
		return "watchdog_exit"
	default:
		return ""
	}
}

func mergeFaultPriority(existing, next string) string {
	if next == "" {
		return existing
	}
	rank := func(code string) int {
		switch code {
		case "all_sources_degraded":
			return 6
		case "hard_timeout":
			return 5
		case "idle_timeout":
			return 4
		case "rate_limit":
			return 3
		case "no_structured_output":
			return 2
		case "watchdog_exit":
			return 1
		default:
			return 0
		}
	}
	if rank(next) > rank(existing) {
		return next
	}
	return existing
}

func inspectRoundEvents(tasksDir, roundDir string) roundEventSummary {
	summary := newRoundEventSummary()
	data, ok := readSafeRoundFile(tasksDir, roundDir, "events.jsonl")
	if !ok {
		return summary
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 256*1024)
	lines := 0
	for scanner.Scan() && lines < maxEventLinesScanned {
		lines++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var ev struct {
			Kind  string `json:"kind"`
			Agent string `json:"agent"`
			Stage string `json:"stage"`
			Text  string `json:"text"`
			At    string `json:"at"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			continue
		}
		var evTime time.Time
		if ev.At != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, ev.At); err == nil {
				evTime = parsed.UTC()
			}
		}
		switch ev.Kind {
		case "stage":
			if st := validRevmuxStage(ev.Stage); st != "" {
				summary.lastStage = st
				if !evTime.IsZero() {
					summary.stageStartedAt[st] = evTime
				}
			}
		case "rate_limit":
			if ev.Agent != "" {
				summary.rateLimitedAgents[ev.Agent] = true
				summary.agentFault[ev.Agent] = mergeFaultPriority(summary.agentFault[ev.Agent], "rate_limit")
			}
		case "agent_retried":
			if ev.Agent != "" {
				if !evTime.IsZero() {
					summary.stageRetriedAt[ev.Agent] = evTime
				}
				if f := classifyTextFault(ev.Text); f != "" {
					summary.agentFault[ev.Agent] = mergeFaultPriority(summary.agentFault[ev.Agent], f)
				}
			}
		case "agent_degraded":
			if ev.Agent != "" {
				summary.degradedAgents = append(summary.degradedAgents, ev.Agent)
				if f := classifyTextFault(ev.Text); f != "" {
					summary.agentFault[ev.Agent] = mergeFaultPriority(summary.agentFault[ev.Agent], f)
				}
			}
		}
	}
	return summary
}

func resolveWatchdogReason(agent string, evSummary roundEventSummary, limits *domain.RequestReviewAppliedLimits) string {
	started, hasStart := evSummary.stageStartedAt[agent]
	retried, hasRetry := evSummary.stageRetriedAt[agent]
	if hasStart && hasRetry && !retried.Before(started) {
		elapsed := retried.Sub(started)
		if limits != nil && limits.HardTimeoutSeconds > 0 {
			hardThresh := time.Duration(limits.HardTimeoutSeconds) * time.Second * 4 / 5
			if elapsed >= hardThresh {
				return "hard_timeout"
			}
		}
		if limits != nil && limits.IdleTimeoutSeconds > 0 {
			idleThresh := time.Duration(limits.IdleTimeoutSeconds) * time.Second * 4 / 5
			if elapsed >= idleThresh {
				return "idle_timeout"
			}
		}
		return "process_error"
	}
	if limits != nil && limits.IdleTimeoutSeconds > 0 {
		return "idle_timeout"
	}
	return "process_error"
}

func formatLimitsBrief(limits *domain.RequestReviewAppliedLimits) string {
	if limits == nil {
		return ""
	}
	parts := make([]string, 0, 4)
	if limits.IdleTimeoutSeconds > 0 {
		if limits.IdleTimeoutSource != "" {
			parts = append(parts, fmt.Sprintf("idle=%ds[%s]", limits.IdleTimeoutSeconds, limits.IdleTimeoutSource))
		} else {
			parts = append(parts, fmt.Sprintf("idle=%ds", limits.IdleTimeoutSeconds))
		}
	}
	if limits.HardTimeoutSeconds > 0 {
		if limits.HardTimeoutSource != "" {
			parts = append(parts, fmt.Sprintf("hard=%ds[%s]", limits.HardTimeoutSeconds, limits.HardTimeoutSource))
		} else {
			parts = append(parts, fmt.Sprintf("hard=%ds", limits.HardTimeoutSeconds))
		}
	}
	if limits.TimeoutSeconds > 0 {
		parts = append(parts, fmt.Sprintf("timeout=%ds", limits.TimeoutSeconds))
	}
	if limits.MaxRounds > 0 {
		parts = append(parts, fmt.Sprintf("max_rounds=%d", limits.MaxRounds))
	}
	if len(parts) == 0 {
		return ""
	}
	return "limits: " + strings.Join(parts, ", ")
}

func nextStepForReviewReason(reasonCode string) string {
	switch reasonCode {
	case "gating_findings":
		return "rework_and_new_revision"
	case "idle_timeout", "hard_timeout", "review_timeout":
		return "adjust_limits_and_retry"
	case "preflight_error":
		return "fix_config_and_retry"
	default:
		return "retry_review"
	}
}

func preflightErrorResult(exitCode int, reason string, limits *domain.RequestReviewAppliedLimits) RunResult {
	res := errorResult(exitCode, reason)
	res.Diagnostic = &domain.RequestReviewDiagnostic{
		Category:      domain.RequestReviewDiagnosticPreflightFailed,
		Stage:         "preflight",
		ReasonCode:    "preflight_error",
		AppliedLimits: limits,
		NextStep:      "fix_config_and_retry",
	}
	return res
}

func classifyDegradedReason(sources *domain.RequestReviewSources, evSummary roundEventSummary, limits *domain.RequestReviewAppliedLimits) string {
	best := ""
	if sources != nil {
		for _, agent := range sources.Degraded {
			if f := evSummary.agentFault[agent]; f != "" {
				best = mergeFaultPriority(best, f)
			} else if evSummary.rateLimitedAgents[agent] {
				best = mergeFaultPriority(best, "rate_limit")
			}
		}
	}
	if best == "watchdog_exit" {
		if limits != nil && limits.IdleTimeoutSeconds > 0 {
			return "idle_timeout"
		}
		return "degraded_sources"
	}
	if best == "" {
		return "degraded_sources"
	}
	return best
}

func inferFailureStage(evSummary roundEventSummary, stderrText string, exitCode int, cmdErr error, signaled bool) string {
	// Normal exit codes (0 or 1) that still reached OutcomeError represent stdout
	// report truncation or validation failures after the pipeline completed. Give
	// stage="report" precedence so an earlier synthesis/verify event cannot mask
	// or overwrite the actual report error.
	if cmdErr == nil && !signaled && (exitCode == 0 || exitCode == 1) {
		return "report"
	}
	if evSummary.lastStage != "" {
		return evSummary.lastStage
	}
	lower := strings.ToLower(stderrText)
	switch {
	case strings.Contains(lower, "synthesis stage") || strings.Contains(lower, "synthesis exited") || strings.Contains(lower, "synthesis returned"):
		return "synthesis"
	case strings.Contains(lower, "verify stage"):
		return "verify"
	case strings.Contains(lower, "all sources degraded"):
		return "find"
	default:
		return "runtime"
	}
}

func categoryForFailureStage(stage string) domain.RequestReviewDiagnosticCategory {
	switch stage {
	case "synthesis":
		return domain.RequestReviewDiagnosticSynthesisFailed
	case "find":
		return domain.RequestReviewDiagnosticFindFailed
	case "verify":
		return domain.RequestReviewDiagnosticVerifyFailed
	default:
		return domain.RequestReviewDiagnosticExecutionError
	}
}

func resolveErrorReasonCode(stage string, evSummary roundEventSummary, stderrText string, limits *domain.RequestReviewAppliedLimits, exitCode int, cmdErr error, signaled bool) string {
	switch {
	case errors.Is(cmdErr, context.DeadlineExceeded):
		return "review_timeout"
	case signaled:
		return "signaled"
	case stage == "report":
		return "invalid_report"
	}
	fault := classifyTextFault(stderrText)
	if stageFault := evSummary.agentFault[stage]; stageFault != "" {
		fault = mergeFaultPriority(fault, stageFault)
	}
	if stage == "find" {
		for _, agent := range evSummary.degradedAgents {
			if f := evSummary.agentFault[agent]; f != "" {
				fault = mergeFaultPriority(fault, f)
			}
		}
	}
	if fault == "watchdog_exit" {
		return resolveWatchdogReason(stage, evSummary, limits)
	}
	if fault != "" {
		return fault
	}
	if exitCode == 0 || exitCode == 1 {
		return "invalid_report"
	}
	return "process_error"
}

func attachRunDiagnostics(out *RunResult, limits *domain.RequestReviewAppliedLimits, tasksDir, roundDir string, stderr []byte, cmdErr error, signaled bool) {
	if out == nil || out.Outcome == OutcomePassed || out.Outcome == OutcomeCleanupPending {
		return
	}
	evSummary := inspectRoundEvents(tasksDir, roundDir)
	switch out.Outcome {
	case OutcomeFailed:
		out.Diagnostic = &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticCodeFindings,
			Stage:         "gate",
			ReasonCode:    "gating_findings",
			AppliedLimits: limits,
			NextStep:      "rework_and_new_revision",
		}
	case OutcomeDegraded:
		reasonCode := classifyDegradedReason(out.Sources, evSummary, limits)
		nextStep := nextStepForReviewReason(reasonCode)
		out.Diagnostic = &domain.RequestReviewDiagnostic{
			Category:      domain.RequestReviewDiagnosticIncompleteRoster,
			Stage:         "find",
			ReasonCode:    reasonCode,
			AppliedLimits: limits,
			NextStep:      nextStep,
		}
		out.Reason = formatDegradedReason(out.Sources, reasonCode, limits, nextStep)
	case OutcomeError:
		if out.Sources == nil {
			out.Sources = readFoundStageSources(tasksDir, roundDir)
		}
		stderrText := string(stderr)
		stage := inferFailureStage(evSummary, stderrText, out.ExitCode, cmdErr, signaled)
		reasonCode := resolveErrorReasonCode(stage, evSummary, stderrText, limits, out.ExitCode, cmdErr, signaled)
		category := categoryForFailureStage(stage)
		nextStep := nextStepForReviewReason(reasonCode)
		out.Diagnostic = &domain.RequestReviewDiagnostic{
			Category:      category,
			Stage:         stage,
			ReasonCode:    reasonCode,
			AppliedLimits: limits,
			NextStep:      nextStep,
		}
		if stage == "synthesis" || stage == "find" || stage == "verify" || reasonCode == "review_timeout" {
			out.Reason = formatStageErrorReason(stage, reasonCode, out.Sources, limits, nextStep)
		}
	}
}

func formatDegradedReason(sources *domain.RequestReviewSources, reasonCode string, limits *domain.RequestReviewAppliedLimits, nextStep string) string {
	parts := []string{reasonCode}
	if sources != nil {
		parts = append(parts, fmt.Sprintf("sources %d/%d", sources.Reported, sources.Expected))
		if len(sources.Degraded) > 0 {
			parts = append(parts, "degraded: "+strings.Join(sources.Degraded, ", "))
		}
	}
	if lim := formatLimitsBrief(limits); lim != "" {
		parts = append(parts, lim)
	}
	parts = append(parts, "next: "+nextStep)
	return "revmux incomplete roster in find (" + strings.Join(parts, "; ") + ")"
}

func formatStageErrorReason(stage, reasonCode string, sources *domain.RequestReviewSources, limits *domain.RequestReviewAppliedLimits, nextStep string) string {
	label := "revmux " + stage + " failed"
	if reasonCode == "review_timeout" {
		label = "revmux timed out in " + stage
	}
	parts := []string{reasonCode}
	if sources != nil {
		parts = append(parts, fmt.Sprintf("find sources %d/%d", sources.Reported, sources.Expected))
	}
	if lim := formatLimitsBrief(limits); lim != "" {
		parts = append(parts, lim)
	}
	parts = append(parts, "next: "+nextStep)
	return label + " (" + strings.Join(parts, "; ") + ")"
}
