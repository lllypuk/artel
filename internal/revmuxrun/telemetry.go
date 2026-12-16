package revmuxrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// MaxManifestBytes bounds a revmux manifest.json artifact read from the
// isolated round directory.
const MaxManifestBytes = 4 * 1024 * 1024

type parsedTelemetry struct {
	durationMS  *int64
	tokens      *int64
	startedAt   *string
	finishedAt  *string
	startedTS   time.Time
	finishedTS  time.Time
	scopePath   string
	degraded    []string
	hasDegraded bool
}

func (p parsedTelemetry) hasMetrics() bool {
	return p.durationMS != nil || p.tokens != nil
}

func unavailableTelemetry() *domain.RequestReviewTelemetry {
	return &domain.RequestReviewTelemetry{
		Status: domain.RequestReviewTelemetryUnavailable,
		Source: domain.RequestReviewTelemetrySourceNone,
	}
}

func classifyTelemetryStatus(outcome RunOutcome, durationMS, tokens *int64) domain.RequestReviewTelemetryStatus {
	if durationMS == nil && tokens == nil {
		return domain.RequestReviewTelemetryUnavailable
	}
	if (outcome == OutcomePassed || outcome == OutcomeFailed) && durationMS != nil && tokens != nil {
		return domain.RequestReviewTelemetryComplete
	}
	return domain.RequestReviewTelemetryPartial
}

func hasCaseAliasKey(fields map[string]json.RawMessage, exact string) bool {
	for key := range fields {
		if key != exact && strings.EqualFold(key, exact) {
			return true
		}
	}
	return false
}

func decodeOptionalNonNegInt64(fields map[string]json.RawMessage, key string) (*int64, error) {
	if hasCaseAliasKey(fields, key) {
		return nil, fmt.Errorf("case-aliased field %s", key)
	}
	raw, ok := fields[key]
	if !ok {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var val int64
	if err := json.Unmarshal(trimmed, &val); err != nil || val < 0 {
		return nil, fmt.Errorf("invalid non-negative integer %s", key)
	}
	return &val, nil
}

func decodeOptionalRFC3339(fields map[string]json.RawMessage, key string, rejectBlank bool) (*string, time.Time, error) {
	if hasCaseAliasKey(fields, key) {
		return nil, time.Time{}, fmt.Errorf("case-aliased field %s", key)
	}
	raw, ok := fields[key]
	if !ok {
		return nil, time.Time{}, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, time.Time{}, nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return nil, time.Time{}, fmt.Errorf("field %s must be a string", key)
	}
	if strings.TrimSpace(text) == "" {
		if rejectBlank {
			return nil, time.Time{}, fmt.Errorf("field %s must not be blank", key)
		}
		return nil, time.Time{}, nil
	}
	ts, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("field %s must be RFC3339", key)
	}
	norm := ts.UTC().Format(time.RFC3339Nano)
	return &norm, ts.UTC(), nil
}

func decodeOptionalStringField(fields map[string]json.RawMessage, key string) (string, error) {
	if hasCaseAliasKey(fields, key) {
		return "", fmt.Errorf("case-aliased field %s", key)
	}
	raw, ok := fields[key]
	if !ok {
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var out string
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return "", fmt.Errorf("field %s must be a string", key)
	}
	return out, nil
}

func parseRunAggregateFields(fields map[string]json.RawMessage, rejectBlankFinished bool) (parsedTelemetry, error) {
	var out parsedTelemetry
	var err error
	if out.durationMS, err = decodeOptionalNonNegInt64(fields, "duration_ms"); err != nil {
		return parsedTelemetry{}, err
	}
	if out.tokens, err = decodeOptionalNonNegInt64(fields, "tokens"); err != nil {
		return parsedTelemetry{}, err
	}
	if out.startedAt, out.startedTS, err = decodeOptionalRFC3339(fields, "started_at", false); err != nil {
		return parsedTelemetry{}, err
	}
	if out.finishedAt, out.finishedTS, err = decodeOptionalRFC3339(fields, "finished_at", rejectBlankFinished); err != nil {
		return parsedTelemetry{}, err
	}
	if out.startedAt != nil && out.finishedAt != nil && out.finishedTS.Before(out.startedTS) {
		return parsedTelemetry{}, errors.New("finished_at precedes started_at")
	}
	return out, nil
}

// extractReportTelemetry extracts run-level stats from a validated revmux
// stdout report. Corrupt or missing stats never fail report parsing; they
// simply return valid=false. Stage and agent token arrays are never re-summed.
func extractReportTelemetry(root map[string]json.RawMessage) (parsedTelemetry, bool) {
	if hasCaseAliasKey(root, "stats") {
		return parsedTelemetry{}, false
	}
	raw, ok := root["stats"]
	if !ok {
		return parsedTelemetry{}, false
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return parsedTelemetry{}, false
	}
	statsMap, err := decodeObjectMap(trimmed)
	if err != nil {
		return parsedTelemetry{}, false
	}
	parsed, err := parseRunAggregateFields(statsMap, false)
	if err != nil {
		return parsedTelemetry{}, false
	}
	return parsed, true
}

func validateManifestTaskRun(fields map[string]json.RawMessage, expectedTask, expectedRun string) (string, error) {
	_, hasTask := fields["task"]
	_, hasRun := fields["run"]
	if hasTask != hasRun {
		return "", errors.New("incomplete top-level manifest task/run")
	}
	_, hasScope := fields["scope"]
	if !hasTask && !hasScope {
		return "", errors.New("missing manifest task/run scope")
	}
	if hasTask {
		task, err := decodeStrictString(fields, "task", true)
		if err != nil || task != expectedTask {
			return "", errors.New("manifest task mismatch")
		}
		run, err := decodeStrictString(fields, "run", true)
		if err != nil || run != expectedRun {
			return "", errors.New("manifest run mismatch")
		}
	}
	scopePath, err := decodeOptionalStringField(fields, "scope_path")
	if err != nil {
		return "", err
	}
	if !hasScope {
		return scopePath, nil
	}
	nestedPath, err := validateManifestScopeObject(fields["scope"], expectedTask, expectedRun)
	if err != nil {
		return "", err
	}
	if scopePath != "" && nestedPath != "" && scopePath != nestedPath {
		return "", errors.New("contradictory manifest scope_path")
	}
	if scopePath == "" {
		scopePath = nestedPath
	}
	return scopePath, nil
}

func validateManifestIdentity(fields map[string]json.RawMessage, expectedTask, expectedRun, expectedProfile string) (scopePath string, degraded []string, hasDegraded bool, err error) {
	for _, key := range []string{"task", "run", "scope", "profile", "scope_path", "degraded"} {
		if hasCaseAliasKey(fields, key) {
			return "", nil, false, fmt.Errorf("case-aliased manifest field %s", key)
		}
	}
	scopePath, err = validateManifestTaskRun(fields, expectedTask, expectedRun)
	if err != nil {
		return "", nil, false, err
	}
	profile, err := decodeOptionalStringField(fields, "profile")
	if err != nil {
		return "", nil, false, err
	}
	if profile != "" && expectedProfile != "" && profile != expectedProfile {
		return "", nil, false, errors.New("manifest profile mismatch")
	}
	degraded, hasDegraded, err = decodeManifestDegraded(fields)
	if err != nil {
		return "", nil, false, err
	}
	return scopePath, degraded, hasDegraded, nil
}

func validateManifestScopeObject(raw json.RawMessage, expectedTask, expectedRun string) (string, error) {
	scopeMap, err := decodeObjectMap(raw)
	if err != nil {
		return "", errors.New("invalid manifest scope")
	}
	for _, key := range []string{"task", "run", "scope_path"} {
		if hasCaseAliasKey(scopeMap, key) {
			return "", fmt.Errorf("case-aliased manifest scope field %s", key)
		}
	}
	task, err := decodeStrictString(scopeMap, "task", true)
	if err != nil || task != expectedTask {
		return "", errors.New("manifest scope task mismatch")
	}
	run, err := decodeStrictString(scopeMap, "run", true)
	if err != nil || run != expectedRun {
		return "", errors.New("manifest scope run mismatch")
	}
	return decodeOptionalStringField(scopeMap, "scope_path")
}

func decodeManifestDegraded(fields map[string]json.RawMessage) ([]string, bool, error) {
	raw, ok := fields["degraded"]
	if !ok {
		return nil, false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return []string{}, true, nil
	}
	items, err := decodeStringList(fields, "degraded", true, true)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if seen[item] {
			return nil, false, errors.New("duplicate manifest degraded entry")
		}
		seen[item] = true
	}
	return items, true, nil
}

func parseManifestTelemetry(data []byte, expectedTask, expectedRun, expectedProfile string) (parsedTelemetry, bool) {
	if len(data) == 0 || len(data) > MaxManifestBytes {
		return parsedTelemetry{}, false
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return parsedTelemetry{}, false
	}
	if err := rejectDuplicateAndDeepJSON(data); err != nil {
		return parsedTelemetry{}, false
	}
	fields, err := decodeObjectMap(data)
	if err != nil {
		return parsedTelemetry{}, false
	}
	scopePath, degraded, hasDegraded, err := validateManifestIdentity(fields, expectedTask, expectedRun, expectedProfile)
	if err != nil {
		return parsedTelemetry{}, false
	}
	parsed, err := parseRunAggregateFields(fields, true)
	if err != nil || !parsed.hasMetrics() {
		return parsedTelemetry{}, false
	}
	parsed.scopePath = scopePath
	parsed.degraded = degraded
	parsed.hasDegraded = hasDegraded
	return parsed, true
}

func readBoundManifest(tasksDir, roundDir, expectedTask, expectedRun, expectedProfile string) (parsedTelemetry, bool) {
	if !withinStrict(tasksDir, roundDir) {
		return parsedTelemetry{}, false
	}
	if err := local.CheckNoSymlinks(roundDir); err != nil {
		return parsedTelemetry{}, false
	}
	root, err := os.OpenRoot(roundDir)
	if err != nil {
		return parsedTelemetry{}, false
	}
	defer func() { _ = root.Close() }()
	linfo, err := root.Lstat("manifest.json")
	if err != nil || !linfo.Mode().IsRegular() {
		return parsedTelemetry{}, false
	}
	f, err := root.OpenFile("manifest.json", os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return parsedTelemetry{}, false
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() || finfo.Size() <= 0 || finfo.Size() > MaxManifestBytes {
		return parsedTelemetry{}, false
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxManifestBytes+1))
	if err != nil || len(data) == 0 || len(data) > MaxManifestBytes {
		return parsedTelemetry{}, false
	}
	return parseManifestTelemetry(data, expectedTask, expectedRun, expectedProfile)
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa := slices.Clone(a)
	sb := slices.Clone(b)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

func int64PtrConflict(a, b *int64) bool {
	return a != nil && b != nil && *a != *b
}

func strPtrConflict(a, b *string) bool {
	return a != nil && b != nil && *a != *b
}

func manifestConsistentWithReport(outcome RunOutcome, reportSources *domain.RequestReviewSources, reportScopePath string, reportTel parsedTelemetry, hasReportStats bool, manifestTel parsedTelemetry) bool {
	if outcome != OutcomeError {
		if reportScopePath != "" && manifestTel.scopePath != "" && reportScopePath != manifestTel.scopePath {
			return false
		}
		if manifestTel.hasDegraded && reportSources != nil && !sameStringSet(manifestTel.degraded, reportSources.Degraded) {
			return false
		}
	}
	if !hasReportStats {
		return true
	}
	if int64PtrConflict(reportTel.durationMS, manifestTel.durationMS) ||
		int64PtrConflict(reportTel.tokens, manifestTel.tokens) ||
		strPtrConflict(reportTel.startedAt, manifestTel.startedAt) ||
		strPtrConflict(reportTel.finishedAt, manifestTel.finishedAt) {
		return false
	}
	startTS, hasStart := reportTel.startedTS, reportTel.startedAt != nil
	if !hasStart && manifestTel.startedAt != nil {
		startTS, hasStart = manifestTel.startedTS, true
	}
	finTS, hasFin := reportTel.finishedTS, reportTel.finishedAt != nil
	if !hasFin && manifestTel.finishedAt != nil {
		finTS, hasFin = manifestTel.finishedTS, true
	}
	if hasStart && hasFin && finTS.Before(startTS) {
		return false
	}
	return true
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneStrPtr(v *string) *string {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func pickInt64Ptr(primary, fallback *int64) *int64 {
	if primary != nil {
		return cloneInt64Ptr(primary)
	}
	return cloneInt64Ptr(fallback)
}

func pickStrPtr(primary, fallback *string) *string {
	if primary != nil {
		return cloneStrPtr(primary)
	}
	return cloneStrPtr(fallback)
}

func buildRunTelemetry(outcome RunOutcome, reportSources *domain.RequestReviewSources, reportScopePath string, reportTel parsedTelemetry, hasReportStats bool, manifestTel parsedTelemetry, hasManifest bool) *domain.RequestReviewTelemetry {
	if hasManifest && !manifestConsistentWithReport(outcome, reportSources, reportScopePath, reportTel, hasReportStats, manifestTel) {
		hasManifest = false
	}
	reportHasMetrics := hasReportStats && reportTel.hasMetrics()
	var dur, tok *int64
	var start, fin *string
	var source domain.RequestReviewTelemetrySource
	switch {
	case reportHasMetrics && hasManifest:
		dur = pickInt64Ptr(reportTel.durationMS, manifestTel.durationMS)
		tok = pickInt64Ptr(reportTel.tokens, manifestTel.tokens)
		start = pickStrPtr(reportTel.startedAt, manifestTel.startedAt)
		fin = pickStrPtr(reportTel.finishedAt, manifestTel.finishedAt)
		source = domain.RequestReviewTelemetrySourceReportAndManifest
	case reportHasMetrics:
		dur = cloneInt64Ptr(reportTel.durationMS)
		tok = cloneInt64Ptr(reportTel.tokens)
		start = cloneStrPtr(reportTel.startedAt)
		fin = cloneStrPtr(reportTel.finishedAt)
		source = domain.RequestReviewTelemetrySourceReport
	case hasManifest:
		dur = cloneInt64Ptr(manifestTel.durationMS)
		tok = cloneInt64Ptr(manifestTel.tokens)
		start = cloneStrPtr(manifestTel.startedAt)
		fin = cloneStrPtr(manifestTel.finishedAt)
		source = domain.RequestReviewTelemetrySourceManifest
	default:
		return unavailableTelemetry()
	}
	status := classifyTelemetryStatus(outcome, dur, tok)
	if status == domain.RequestReviewTelemetryUnavailable {
		return unavailableTelemetry()
	}
	return &domain.RequestReviewTelemetry{
		Status:           status,
		Source:           source,
		DurationMS:       dur,
		Tokens:           tok,
		RevmuxStartedAt:  start,
		RevmuxFinishedAt: fin,
	}
}
