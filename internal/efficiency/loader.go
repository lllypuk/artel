package efficiency

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const maxInputBytes = 32 * 1024 * 1024

// LoadOptions configures offline loading of saved reports and summary tables.
type LoadOptions struct {
	Inputs        []string
	SummaryTables []string
	Title         string
}

type loaderState struct {
	ds        *Dataset
	seenFiles []os.FileInfo
}

func (l *loaderState) markFileSeen(info os.FileInfo, path string) bool {
	for _, prev := range l.seenFiles {
		if os.SameFile(prev, info) {
			l.ds.DedupNotes = append(l.ds.DedupNotes, fmt.Sprintf("Повторно переданный файл %s пропущен без двойного учёта.", path))
			return true
		}
	}
	l.seenFiles = append(l.seenFiles, info)
	return false
}

// Load reads all configured offline inputs (files, directories, bundles, and
// pipe-delimited summary tables) into a single Dataset without network or
// daemon access.
func Load(opts LoadOptions) (*Dataset, error) {
	if len(opts.Inputs) == 0 && len(opts.SummaryTables) == 0 {
		return nil, errors.New("at least one --input or --summary-table is required")
	}
	l := &loaderState{
		ds: &Dataset{Title: strings.TrimSpace(opts.Title)},
	}
	for _, path := range opts.Inputs {
		if err := l.loadInputPath(path); err != nil {
			return nil, err
		}
	}
	for _, path := range opts.SummaryTables {
		if err := l.loadSummaryTableFile(path); err != nil {
			return nil, err
		}
	}
	if len(l.ds.Artifacts) == 0 {
		return nil, errors.New("no analyzable reports or summary rows found in inputs")
	}
	return l.ds, nil
}

func (l *loaderState) readBoundedRegularFile(path string) ([]byte, os.FileInfo, bool, error) {
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err != nil {
		return nil, nil, false, fmt.Errorf("stat %s: %w", clean, err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, false, fmt.Errorf("%s: expected regular file", clean)
	}
	if info.Size() > maxInputBytes {
		return nil, nil, false, fmt.Errorf("%s: file exceeds %d byte limit", clean, maxInputBytes)
	}
	if l.markFileSeen(info, clean) {
		return nil, info, true, nil
	}
	// #nosec G304 -- Offline CLI intentionally reads user-supplied local report files.
	f, err := os.Open(clean)
	if err != nil {
		return nil, nil, false, fmt.Errorf("open %s: %w", clean, err)
	}
	defer func() { _ = f.Close() }()
	data, err := readBoundedReader(f, clean)
	return data, info, false, err
}

func readBoundedReader(r io.Reader, name string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxInputBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	if len(data) > maxInputBytes {
		return nil, fmt.Errorf("%s: file exceeds %d byte limit", name, maxInputBytes)
	}
	return data, nil
}

func (l *loaderState) loadInputPath(path string) error {
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	if err != nil {
		return fmt.Errorf("stat %s: %w", clean, err)
	}
	if info.IsDir() {
		return l.loadDirectory(clean)
	}
	ext := strings.ToLower(filepath.Ext(clean))
	if ext == ".psv" || ext == ".txt" {
		return l.loadSummaryTableFile(clean)
	}
	return l.loadTopLevelJSONFile(clean)
}

func (l *loaderState) loadDirectory(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read dir %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if ext == ".json" || ext == ".psv" {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	// If the directory contains a bundle manifest (bundle.json), load it directly
	// to avoid double-loading files referenced by the manifest.
	for _, name := range names {
		if name == "bundle.json" {
			return l.loadTopLevelJSONFile(filepath.Join(dir, name))
		}
	}
	for _, name := range names {
		if err := l.loadInputPath(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func decodeStrictJSON[T any](data []byte) (T, error) {
	var target T
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&target); err != nil {
		return target, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return target, errors.New("unexpected trailing JSON data")
	}
	return target, nil
}

func parseJSONObjectKeys(path string, data []byte) ([]byte, map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil, fmt.Errorf("%s: expected JSON object", path)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &keys); err != nil {
		return nil, nil, fmt.Errorf("%s: invalid JSON: %w", path, err)
	}
	return trimmed, keys, nil
}

func (l *loaderState) loadTopLevelJSONFile(path string) error {
	data, info, skipped, err := l.readBoundedRegularFile(path)
	if err != nil || skipped {
		return err
	}
	trimmed, keys, err := parseJSONObjectKeys(path, data)
	if err != nil {
		return err
	}
	if _, hasSchema := keys["schema"]; hasSchema {
		return l.loadBundleJSON(path, info, trimmed)
	}
	return l.classifyAndAppendDataJSON(path, trimmed, keys, "", "", "")
}

func (l *loaderState) classifyAndAppendDataJSON(path string, raw []byte, keys map[string]json.RawMessage, label, outcomeHint, expectedKind string) error {
	if _, hasSchema := keys["schema"]; hasSchema {
		return fmt.Errorf("%s: nested bundle manifests are not allowed inside bundle data references", path)
	}
	detected := detectDataJSONKind(keys)
	if detected == "" {
		return fmt.Errorf("%s: unrecognized Artel JSON report shape", path)
	}
	if expectedKind != "" && !matchesExpectedKind(expectedKind, detected) {
		return fmt.Errorf("%s: expected %s data file, got %s", path, expectedKind, detected)
	}
	switch detected {
	case "stats_task":
		return loadCardReport(l.ds, path, raw, label)
	case "request_review":
		return loadSingleReview(l.ds, path, raw, label)
	case "stats_request":
		return loadRequestReport(l.ds, path, raw, label, outcomeHint)
	case "stats_project":
		return loadProjectReport(l.ds, path, raw)
	case "stats_agents":
		return loadAgentReport(l.ds, path, raw, label)
	case "page":
		return loadPageJSON(l.ds, path, raw, label, expectedKind)
	default:
		return fmt.Errorf("%s: unsupported Artel JSON report shape", path)
	}
}

func detectDataJSONKind(keys map[string]json.RawMessage) string {
	if _, hasCardID := keys["card_id"]; hasCardID {
		return "stats_task"
	}
	if _, hasRequestID := keys["request_id"]; hasRequestID {
		if _, hasRound := keys["round"]; hasRound {
			return "request_review"
		}
		return "stats_request"
	}
	if _, hasProjectID := keys["project_id"]; hasProjectID {
		return "stats_project"
	}
	if _, hasGroups := keys["groups"]; hasGroups {
		return "stats_agents"
	}
	if _, hasItems := keys["items"]; hasItems {
		return "page"
	}
	return ""
}

func matchesExpectedKind(expected, detected string) bool {
	switch expected {
	case "reviews":
		return detected == "request_review" || detected == "page"
	case "transitions":
		return detected == "page"
	default:
		return detected == expected
	}
}

func loadProjectReport(ds *Dataset, path string, raw []byte) error {
	rep, err := decodeStrictJSON[ProjectMetricsReport](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid stats project report: %w", path, err)
	}
	if rep.ProjectID == "" || rep.Window.AsOf == "" {
		return fmt.Errorf("%s: stats project report missing project_id or window.as_of", path)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source:  path,
		Kind:    "stats_project",
		Project: &rep,
	})
	return nil
}

func loadRequestReport(ds *Dataset, path string, raw []byte, label, outcomeHint string) error {
	rep, err := decodeStrictJSON[RequestMetricsReport](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid stats request report: %w", path, err)
	}
	if rep.RequestID == "" || rep.Window.AsOf == "" {
		return fmt.Errorf("%s: stats request report missing request_id or window.as_of", path)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source:      path,
		Kind:        "stats_request",
		Label:       label,
		OutcomeHint: outcomeHint,
		Request:     &rep,
	})
	return nil
}

func loadCardReport(ds *Dataset, path string, raw []byte, label string) error {
	rep, err := decodeStrictJSON[CardMetricsReport](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid stats task report: %w", path, err)
	}
	if rep.CardID == "" || rep.RequestID == "" || rep.Window.AsOf == "" {
		return fmt.Errorf("%s: stats task report missing card_id, request_id, or window.as_of", path)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source: path,
		Kind:   "stats_task",
		Label:  label,
		Card:   &rep,
	})
	return nil
}

func loadAgentReport(ds *Dataset, path string, raw []byte, label string) error {
	rep, err := decodeStrictJSON[AgentMetricsReport](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid stats agents report: %w", path, err)
	}
	if rep.Window.AsOf == "" || rep.Groups == nil {
		return fmt.Errorf("%s: stats agents report missing window.as_of or groups", path)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source: path,
		Kind:   "stats_agents",
		Label:  label,
		Agents: &rep,
	})
	return nil
}

func loadSingleReview(ds *Dataset, path string, raw []byte, label string) error {
	rev, err := decodeStrictJSON[RequestReview](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid request review JSON: %w", path, err)
	}
	if rev.ID == "" || rev.RequestID == "" || rev.Round <= 0 {
		return fmt.Errorf("%s: request review missing id, request_id, or positive round", path)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source:  path,
		Kind:    "request_review",
		Label:   label,
		Reviews: []RequestReview{rev},
	})
	return nil
}

func loadPageJSON(ds *Dataset, path string, raw []byte, label, expectedKind string) error {
	page, err := decodeStrictJSON[RequestPage](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid paginated list JSON: %w", path, err)
	}
	if len(page.Items) == 0 {
		ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
			Source:    path,
			Kind:      "empty_page",
			Label:     label,
			NextAfter: page.NextAfter,
		})
		return nil
	}
	var firstKeys map[string]json.RawMessage
	if err := json.Unmarshal(page.Items[0], &firstKeys); err != nil {
		return fmt.Errorf("%s: invalid page item JSON: %w", path, err)
	}
	if _, hasRound := firstKeys["round"]; hasRound {
		if expectedKind == "transitions" {
			return fmt.Errorf("%s: expected transitions page, got reviews page", path)
		}
		return decodeReviewPage(ds, path, page, label)
	}
	if _, hasFrom := firstKeys["from"]; hasFrom {
		if _, hasTo := firstKeys["to"]; hasTo {
			if expectedKind == "reviews" {
				return fmt.Errorf("%s: expected reviews page, got transitions page", path)
			}
			return decodeTransitionPage(ds, path, page, label)
		}
	}
	return fmt.Errorf("%s: unsupported paginated item type (expected reviews or transitions)", path)
}

func decodeReviewPage(ds *Dataset, path string, page RequestPage, label string) error {
	reviews := make([]RequestReview, 0, len(page.Items))
	for i, item := range page.Items {
		rev, err := decodeStrictJSON[RequestReview](item)
		if err != nil {
			return fmt.Errorf("%s: review item %d: %w", path, i, err)
		}
		if rev.ID == "" || rev.RequestID == "" || rev.Round <= 0 {
			return fmt.Errorf("%s: review item %d missing id, request_id, or positive round", path, i)
		}
		reviews = append(reviews, rev)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source:    path,
		Kind:      "request_reviews",
		Label:     label,
		Reviews:   reviews,
		NextAfter: page.NextAfter,
	})
	return nil
}

func decodeTransitionPage(ds *Dataset, path string, page RequestPage, label string) error {
	transitions := make([]CardTransition, 0, len(page.Items))
	for i, item := range page.Items {
		tr, err := decodeStrictJSON[CardTransition](item)
		if err != nil {
			return fmt.Errorf("%s: transition item %d: %w", path, i, err)
		}
		if tr.RequestID == "" || tr.CardID == "" || tr.To == "" {
			return fmt.Errorf("%s: transition item %d missing request_id, card_id, or to", path, i)
		}
		transitions = append(transitions, tr)
	}
	ds.Artifacts = append(ds.Artifacts, LoadedArtifact{
		Source:      path,
		Kind:        "card_transitions",
		Label:       label,
		Transitions: transitions,
		NextAfter:   page.NextAfter,
	})
	return nil
}

func (l *loaderState) readBundleDataFile(root *os.Root, bundleDir string, bundleInfo os.FileInfo, rel string) ([]byte, string, bool, error) {
	if strings.TrimSpace(rel) == "" {
		return nil, "", false, errors.New("empty path in bundle")
	}
	if filepath.IsAbs(rel) {
		return nil, "", false, fmt.Errorf("bundle path %q must be relative to bundle directory", rel)
	}
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." {
		return nil, "", false, fmt.Errorf("bundle path %q escapes bundle directory", rel)
	}
	if err := rejectSymlinkComponents(root, clean); err != nil {
		return nil, "", false, fmt.Errorf("bundle path %q: %w", rel, err)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, "", false, fmt.Errorf("bundle path %q: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, "", false, fmt.Errorf("bundle path %q: %w", rel, err)
	}
	if bundleInfo != nil && os.SameFile(bundleInfo, info) {
		return nil, "", false, fmt.Errorf("bundle path %q cannot reference the bundle manifest itself", rel)
	}
	if !info.Mode().IsRegular() {
		return nil, "", false, fmt.Errorf("bundle path %q must be a regular file", rel)
	}
	if info.Size() > maxInputBytes {
		return nil, "", false, fmt.Errorf("bundle path %q exceeds %d byte limit", rel, maxInputBytes)
	}
	display := filepath.Join(bundleDir, clean)
	if l.markFileSeen(info, display) {
		return nil, display, true, nil
	}
	data, err := readBoundedReader(f, display)
	return data, display, false, err
}

func rejectSymlinkComponents(root *os.Root, cleanRel string) error {
	parts := strings.Split(cleanRel, string(filepath.Separator))
	prefix := ""
	for i, part := range parts {
		if i == 0 {
			prefix = part
		} else {
			prefix = filepath.Join(prefix, part)
		}
		linfo, err := root.Lstat(prefix)
		if err != nil {
			return err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink component %q is not allowed inside bundle", prefix)
		}
	}
	return nil
}

func (l *loaderState) loadBundleDataRef(root *os.Root, bundleDir string, bundleInfo os.FileInfo, rel, label, outcomeHint, expectedKind, entryKey string) error {
	data, display, skipped, err := l.readBundleDataFile(root, bundleDir, bundleInfo, rel)
	if err != nil || skipped {
		return err
	}
	trimmed, keys, err := parseJSONObjectKeys(display, data)
	if err != nil {
		return err
	}
	before := len(l.ds.Artifacts)
	if err := l.classifyAndAppendDataJSON(display, trimmed, keys, label, outcomeHint, expectedKind); err != nil {
		return err
	}
	for i := before; i < len(l.ds.Artifacts); i++ {
		l.ds.Artifacts[i].BundleEntryKey = entryKey
	}
	return nil
}

func (l *loaderState) loadBundleJSON(path string, bundleInfo os.FileInfo, raw []byte) error {
	bundle, err := decodeStrictJSON[Bundle](raw)
	if err != nil {
		return fmt.Errorf("%s: invalid efficiency bundle: %w", path, err)
	}
	if bundle.Schema != BundleSchemaVersion {
		return fmt.Errorf("%s: unsupported bundle schema %q (expected %q)", path, bundle.Schema, BundleSchemaVersion)
	}
	if l.ds.Title == "" && bundle.Title != "" {
		l.ds.Title = bundle.Title
	}
	l.ds.Notes = append(l.ds.Notes, bundle.Notes...)

	bundleDir := filepath.Dir(path)
	root, err := os.OpenRoot(bundleDir)
	if err != nil {
		return fmt.Errorf("%s: open bundle directory: %w", path, err)
	}
	defer func() { _ = root.Close() }()

	if err := l.loadBundleGlobals(root, bundleDir, bundleInfo, bundle); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := l.loadBundleRequests(root, path, bundleDir, bundleInfo, bundle.Requests); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for i := range bundle.SummaryRows {
		row := bundle.SummaryRows[i]
		if err := validateSummaryRow(&row); err != nil {
			return fmt.Errorf("%s: summary_rows[%d]: %w", path, i, err)
		}
		l.ds.Artifacts = append(l.ds.Artifacts, LoadedArtifact{
			Source:  path,
			Kind:    "summary_row",
			Label:   row.Label,
			Summary: &row,
		})
	}
	return nil
}

func (l *loaderState) loadBundleGlobals(root *os.Root, bundleDir string, bundleInfo os.FileInfo, bundle Bundle) error {
	for _, rel := range bundle.StatsProjects {
		if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, "", "", "stats_project", ""); err != nil {
			return err
		}
	}
	for _, rel := range bundle.StatsAgents {
		if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, "", "", "stats_agents", ""); err != nil {
			return err
		}
	}
	return nil
}

func (l *loaderState) loadBundleRequests(root *os.Root, bundlePath, bundleDir string, bundleInfo os.FileInfo, entries []BundleRequestEntry) error {
	for idx, entry := range entries {
		entryKey := fmt.Sprintf("%s#%d", bundlePath, idx)
		hasDetailed := entry.StatsRequest != "" || len(entry.StatsWindows) > 0 || len(entry.StatsTasks) > 0
		if entry.StatsRequest != "" {
			if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, entry.StatsRequest, entry.Label, entry.Outcome, "stats_request", entryKey); err != nil {
				return err
			}
		}
		for _, rel := range entry.StatsWindows {
			if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, entry.Label, entry.Outcome, "stats_request", entryKey); err != nil {
				return err
			}
		}
		for _, rel := range entry.StatsTasks {
			if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, entry.Label, "", "stats_task", entryKey); err != nil {
				return err
			}
		}
		if entry.StatsAgents != "" {
			if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, entry.StatsAgents, entry.Label, "", "stats_agents", entryKey); err != nil {
				return err
			}
		}
		if err := l.loadBundleRequestHistory(root, bundleDir, bundleInfo, entry, entryKey); err != nil {
			return err
		}
		if err := l.handleBundleSummaryFallback(bundlePath, entry, entryKey, hasDetailed); err != nil {
			return err
		}
	}
	return nil
}

func (l *loaderState) loadBundleRequestHistory(root *os.Root, bundleDir string, bundleInfo os.FileInfo, entry BundleRequestEntry, entryKey string) error {
	for _, rel := range entry.Reviews {
		if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, entry.Label, "", "reviews", entryKey); err != nil {
			return err
		}
	}
	for _, rel := range entry.Transitions {
		if err := l.loadBundleDataRef(root, bundleDir, bundleInfo, rel, entry.Label, "", "transitions", entryKey); err != nil {
			return err
		}
	}
	return nil
}

func (l *loaderState) handleBundleSummaryFallback(bundlePath string, entry BundleRequestEntry, entryKey string, hasDetailed bool) error {
	if entry.SummaryFallback == nil {
		return nil
	}
	label := entry.SummaryFallback.Label
	if label == "" {
		label = entry.Label
	}
	if hasDetailed {
		l.ds.DedupNotes = append(l.ds.DedupNotes, fmt.Sprintf("Резервная сводка summary для записи bundle «%s» пропущена: используются подробные отчёты stats.", label))
		return nil
	}
	row := *entry.SummaryFallback
	if row.Label == "" {
		row.Label = entry.Label
	}
	if row.Outcome == "" {
		row.Outcome = entry.Outcome
	}
	if err := validateSummaryRow(&row); err != nil {
		return err
	}
	l.ds.Artifacts = append(l.ds.Artifacts, LoadedArtifact{
		Source:         bundlePath,
		Kind:           "summary_row",
		Label:          row.Label,
		BundleEntryKey: entryKey,
		Summary:        &row,
	})
	return nil
}

func (l *loaderState) loadSummaryTableFile(path string) error {
	data, _, skipped, err := l.readBoundedRegularFile(path)
	if err != nil || skipped {
		return err
	}
	rows, err := ParseSummaryTable(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for i := range rows {
		row := rows[i]
		l.ds.Artifacts = append(l.ds.Artifacts, LoadedArtifact{
			Source:  path,
			Kind:    "summary_row",
			Label:   row.Label,
			Summary: &row,
		})
	}
	return nil
}

// ParseSummaryTable parses pipe-delimited compact request aggregate rows:
// название | исход Artel | раундов revmux | возвратов карточек |
// координатор (ходов, total_tokens, cached_read_tokens) | разработчик (то же)
func ParseSummaryTable(r io.Reader) ([]SummaryRequestInput, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var rows []SummaryRequestInput
	lineNo := 0
	nonCommentLine := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		nonCommentLine++
		parts := strings.Split(line, "|")
		if len(parts) != 6 {
			return nil, fmt.Errorf("line %d: expected 6 pipe-separated columns, got %d", lineNo, len(parts))
		}
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		if nonCommentLine == 1 && isSummaryHeader(parts) {
			continue
		}
		row, err := parseSummaryRowParts(parts, lineNo)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("summary table contains no data rows")
	}
	return rows, nil
}

func isSummaryHeader(parts []string) bool {
	first := strings.ToLower(parts[0])
	return first == "название" || first == "name" || first == "request"
}

func parseSummaryRowParts(parts []string, lineNo int) (SummaryRequestInput, error) {
	revmuxRounds, err := parseNonNegInt(parts[2])
	if err != nil {
		return SummaryRequestInput{}, fmt.Errorf("line %d: invalid revmux_rounds %q: %w", lineNo, parts[2], err)
	}
	cardReturns, err := parseNonNegInt(parts[3])
	if err != nil {
		return SummaryRequestInput{}, fmt.Errorf("line %d: invalid card_returns %q: %w", lineNo, parts[3], err)
	}
	coord, err := parseSummaryRoleTriple(parts[4])
	if err != nil {
		return SummaryRequestInput{}, fmt.Errorf("line %d: invalid coordinator triple %q: %w", lineNo, parts[4], err)
	}
	dev, err := parseSummaryRoleTriple(parts[5])
	if err != nil {
		return SummaryRequestInput{}, fmt.Errorf("line %d: invalid developer triple %q: %w", lineNo, parts[5], err)
	}
	row := SummaryRequestInput{
		Label:        parts[0],
		Outcome:      parts[1],
		RevmuxRounds: revmuxRounds,
		CardReturns:  cardReturns,
		Coordinator:  coord,
		Developer:    dev,
	}
	if err := validateSummaryRow(&row); err != nil {
		return SummaryRequestInput{}, fmt.Errorf("line %d: %w", lineNo, err)
	}
	return row, nil
}

func parseSummaryRoleTriple(raw string) (SummaryRoleInput, error) {
	fields := strings.Split(raw, ",")
	if len(fields) != 3 {
		return SummaryRoleInput{}, fmt.Errorf("expected 3 comma-separated values, got %d", len(fields))
	}
	turns, err := parseNonNegInt(strings.TrimSpace(fields[0]))
	if err != nil {
		return SummaryRoleInput{}, fmt.Errorf("turns: %w", err)
	}
	total, err := parseNullableNonNegInt64(strings.TrimSpace(fields[1]))
	if err != nil {
		return SummaryRoleInput{}, fmt.Errorf("total_tokens: %w", err)
	}
	cached, err := parseNullableNonNegInt64(strings.TrimSpace(fields[2]))
	if err != nil {
		return SummaryRoleInput{}, fmt.Errorf("cached_read_tokens: %w", err)
	}
	return SummaryRoleInput{
		ACPTurns:         turns,
		TotalTokens:      total,
		CachedReadTokens: cached,
	}, nil
}

func parseNonNegInt(s string) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, errors.New("must be a non-negative integer")
	}
	return v, nil
}

func parseNullableNonNegInt64(s string) (*int64, error) {
	lower := strings.ToLower(s)
	if lower == "" || lower == "null" || lower == "none" || lower == "-" || lower == "n/a" {
		return nil, nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return nil, errors.New("must be a non-negative integer or null")
	}
	return &v, nil
}

func validateSummaryRow(row *SummaryRequestInput) error {
	row.Label = strings.TrimSpace(row.Label)
	row.Outcome = strings.TrimSpace(row.Outcome)
	if row.Label == "" {
		return errors.New("request label must be non-empty")
	}
	if row.Outcome == "" {
		return errors.New("request outcome must be non-empty")
	}
	if row.RevmuxRounds < 0 || row.CardReturns < 0 {
		return errors.New("revmux_rounds and card_returns must be non-negative")
	}
	for _, pair := range []struct {
		name string
		role SummaryRoleInput
	}{
		{"coordinator", row.Coordinator},
		{"developer", row.Developer},
	} {
		if pair.role.ACPTurns < 0 {
			return fmt.Errorf("%s acp_turns must be non-negative", pair.name)
		}
		if pair.role.TotalTokens != nil && *pair.role.TotalTokens < 0 {
			return fmt.Errorf("%s total_tokens must be non-negative", pair.name)
		}
		if pair.role.CachedReadTokens != nil && *pair.role.CachedReadTokens < 0 {
			return fmt.Errorf("%s cached_read_tokens must be non-negative", pair.name)
		}
		if pair.role.TotalTokens != nil && pair.role.CachedReadTokens != nil && *pair.role.CachedReadTokens > *pair.role.TotalTokens {
			return fmt.Errorf("%s cached_read_tokens exceeds total_tokens", pair.name)
		}
	}
	return nil
}
