package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const statsUsage = `Usage: artelctl stats <project|flow|request|reviews|task|agents> [flags]

Views:
  project  Live monitoring and historical metrics for one project (--project UUID)
  flow     Single-snapshot flow throughput, lead times, WIP, waits, lists, and unit history (--project UUID)
  request  Live monitoring and historical metrics for one request (--request UUID)
  reviews  Per-round revmux telemetry and ACP intervals for one request (--request UUID)
  task     Live monitoring and historical metrics for one autonomous work request card (--card UUID)
  agents   Grouped effort, reliability, and reported usage across agent slices

Notes:
  - stats flow supports --bucket day|week, --list, --unit, --snapshot, --after, --limit (max 100).
  - stats request supports --format json|text (JSON by default) and displays any recorded external completion separately.
  - stats reviews returns a single-snapshot breakdown of revmux rounds and non-overlapping [from, to) ACP intervals.
  - stats task targets an autonomous work request card via --card (not a manual queue task).
  - stats agents supports --card and --profile (exact opaque profile_key or "unknown").
  - --from and --to accept RFC3339 timestamps (optional fractional seconds) for historical periods;
    live views always evaluate at server-observed as_of.
  - Output is JSON by default (--json is accepted). Requires the private owner token (--token-file).

Run "artelctl stats COMMAND --help" for command flags.`

type statsOptions struct {
	command    string
	endpoint   string
	tokenPath  string
	projectID  string
	requestID  string
	cardID     string
	role       string
	adapter    string
	profile    string
	model      string
	from       string
	to         string
	bucket     string
	list       string
	unitID     string
	snapshotID string
	after      string
	limit      int
	format     string
	jsonFlag   bool
}

func statsFail(errOut io.Writer, code int, message string) int {
	// #nosec G705 -- Plain terminal diagnostic; messages are fixed local errors, never API input.
	_, _ = fmt.Fprintln(errOut, "artelctl stats:", message)
	return code
}

func stats(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return statsFail(errOut, 2, "expected project, flow, request, reviews, task or agents")
	}
	command := args[0]
	if command == "--help" || command == "-h" {
		return printOutput(out, statsUsage)
	}
	switch command {
	case "project", "flow", "request", "reviews", "task", "agents":
	default:
		return statsFail(errOut, 2, "expected project, flow, request, reviews, task or agents")
	}

	opts, helpShown, errMsg := parseStatsFlags(command, args[1:], out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return statsFail(errOut, 2, errMsg)
	}
	if err := validateStatsOptions(opts); err != nil {
		return statsFail(errOut, 2, err.Error())
	}

	paths, err := local.Resolve("", opts.tokenPath)
	if err != nil {
		return statsFail(errOut, 1, "local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return statsFail(errOut, 1, "credential unavailable or unsafe")
	}

	raw, code, msg := fetchStats(opts, token)
	if msg != "" {
		return statsFail(errOut, code, msg)
	}
	if opts.command == "request" && opts.format == outputFormatText {
		rep, ok := decodeStrictStats[store.RequestMetricsReport](raw)
		if !ok {
			return statsFail(errOut, 1, "invalid API response")
		}
		return printOutput(out, formatRequestStatsText(rep))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func configureStatsFlagSet(command string, opts *statsOptions) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl stats "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	fs.BoolVar(&opts.jsonFlag, "json", false, "JSON output (default)")
	if command != "reviews" {
		fs.StringVar(&opts.from, "from", "", "inclusive RFC3339 period start")
		fs.StringVar(&opts.to, "to", "", "exclusive RFC3339 period end")
	}
	switch command {
	case "project":
		fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	case "flow":
		fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
		fs.StringVar(&opts.bucket, "bucket", "", "calendar bucket size (day|week)")
		fs.StringVar(&opts.list, "list", "", "optional unit list filter (delivered|wip|incoming|awaiting_delivery|cancelled|unlinked|all)")
		fs.StringVar(&opts.unitID, "unit", "", "optional flow unit UUID for history drill-down")
		fs.StringVar(&opts.snapshotID, "snapshot", "", "opaque server snapshot_id for consistent pagination/drill-down")
		fs.StringVar(&opts.after, "after", "", "opaque pagination cursor returned in list.next_cursor")
		fs.IntVar(&opts.limit, "limit", 0, "maximum rows per list page (1..100)")
	case "request":
		fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
		fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text)")
	case "reviews":
		fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	case "task":
		fs.StringVar(&opts.cardID, "card", "", "autonomous work request card UUID (required)")
		fs.StringVar(&opts.requestID, "request", "", "optional owning request UUID cross-check")
	case "agents":
		fs.StringVar(&opts.projectID, "project", "", "project UUID filter")
		fs.StringVar(&opts.requestID, "request", "", "request UUID filter")
		fs.StringVar(&opts.cardID, "card", "", "autonomous work request card UUID filter")
		fs.StringVar(&opts.role, "role", "", "role filter (coordinator|developer)")
		fs.StringVar(&opts.adapter, "adapter", "", "adapter filter (codex|agy|pi|claude|unknown)")
		fs.StringVar(&opts.profile, "profile", "", "profile_key filter (exact opaque profile_key or unknown)")
		fs.StringVar(&opts.model, "model", "", "configured model filter (exact model or unknown)")
	}
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl stats %s [flags]\n", command)
		switch command {
		case "flow":
			_, _ = fmt.Fprintln(w, "Reads single-snapshot flow metrics, calendar series, optional list pages, and single-unit history for one project selected by --project UUID.")
		case "request":
			_, _ = fmt.Fprintln(w, "Reads live monitoring, historical metrics, and any recorded external completion for one request selected by --request UUID (--format json|text).")
		case "reviews":
			_, _ = fmt.Fprintln(w, "Reads per-round revmux telemetry and non-overlapping ACP intervals for one request selected by --request UUID.")
		case "task":
			_, _ = fmt.Fprintln(w, "Reads metrics for an autonomous work request card selected by --card UUID.")
		case "agents":
			_, _ = fmt.Fprintln(w, "Groups agent metrics by role, adapter, profile_key, and model (--card selects a card; --profile filters by exact profile_key or unknown).")
		}
		fs.PrintDefaults()
	}
	return fs
}

func parseStatsFlags(command string, flagArgs []string, out io.Writer) (statsOptions, bool, string) {
	opts := statsOptions{command: command}
	fs := configureStatsFlagSet(command, &opts)
	if err := fs.Parse(flagArgs); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return opts, true, ""
	} else if err != nil || fs.NArg() != 0 {
		return opts, false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		if emptyFlag != "" || f.Name == "json" {
			return
		}
		if f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return opts, false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	return opts, false, ""
}

func validStatsCLIValue(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func validateStatsOptions(opts statsOptions) error {
	if local.Endpoint(opts.endpoint) != nil {
		return errors.New("invalid loopback endpoint")
	}
	if opts.command == "request" {
		if !validOutputFormat(opts.format) {
			return errors.New("invalid --format (expected json or text)")
		}
		if opts.jsonFlag && opts.format == outputFormatText {
			return errors.New("cannot combine --json with --format text")
		}
	}
	if err := validateStatsScopeOptions(opts); err != nil {
		return err
	}
	if err := validateStatsAgentFilters(opts); err != nil {
		return err
	}
	return validateStatsPeriodOptions(opts.from, opts.to)
}

func validateStatsScopeOptions(opts statsOptions) error {
	switch opts.command {
	case "project":
		if !validCanonicalID(opts.projectID) {
			return errors.New("valid --project UUID required")
		}
	case "flow":
		return validateFlowStatsOptions(opts)
	case "request", "reviews":
		if !validCanonicalID(opts.requestID) {
			return errors.New("valid --request UUID required")
		}
	case "task":
		if !validCanonicalID(opts.cardID) {
			return errors.New("valid --card UUID required")
		}
		if opts.requestID != "" && !validCanonicalID(opts.requestID) {
			return errors.New("valid --request UUID required")
		}
	case "agents":
		for _, pair := range []struct{ id, flagName string }{
			{opts.projectID, "--project"},
			{opts.requestID, "--request"},
			{opts.cardID, "--card"},
		} {
			if pair.id != "" && !validCanonicalID(pair.id) {
				return errors.New("valid " + pair.flagName + " UUID required")
			}
		}
	}
	return nil
}

func validateStatsAgentFilters(opts statsOptions) error {
	if opts.command != "agents" {
		return nil
	}
	switch opts.role {
	case "", domain.Coordinator, "developer":
	default:
		return errors.New("invalid --role (expected coordinator or developer)")
	}
	switch opts.adapter {
	case "", "codex", "agy", "pi", "claude", "unknown":
	default:
		return errors.New("invalid --adapter (expected codex, agy, pi, claude or unknown)")
	}
	if !validStatsCLIValue(opts.profile) {
		return errors.New("invalid --profile filter")
	}
	if !validStatsCLIValue(opts.model) {
		return errors.New("invalid --model filter")
	}
	return nil
}

func validateStatsPeriodOptions(fromRaw, toRaw string) error {
	var hasFrom, hasTo bool
	var fromTS, toTS time.Time
	if fromRaw != "" {
		t, err := time.Parse(time.RFC3339Nano, fromRaw)
		if err != nil {
			return errors.New("invalid --from RFC3339 timestamp")
		}
		fromTS = t.UTC()
		hasFrom = true
	}
	if toRaw != "" {
		t, err := time.Parse(time.RFC3339Nano, toRaw)
		if err != nil {
			return errors.New("invalid --to RFC3339 timestamp")
		}
		toTS = t.UTC()
		hasTo = true
	}
	if hasFrom && hasTo && !toTS.After(fromTS) {
		return errors.New("--to must be strictly after --from")
	}
	return nil
}

func buildStatsPath(opts statsOptions) string {
	q := url.Values{}
	if opts.from != "" {
		q.Set("from", opts.from)
	}
	if opts.to != "" {
		q.Set("to", opts.to)
	}
	var path string
	switch opts.command {
	case "project":
		path = "/v1/stats/projects/" + opts.projectID
	case "flow":
		path = "/v1/stats/projects/" + opts.projectID + "/flow"
		for key, val := range map[string]string{
			"bucket":   opts.bucket,
			"list":     opts.list,
			"unit":     opts.unitID,
			"snapshot": opts.snapshotID,
			"after":    opts.after,
		} {
			if val != "" {
				q.Set(key, val)
			}
		}
		if opts.limit > 0 {
			q.Set("limit", fmt.Sprintf("%d", opts.limit))
		}
	case "request":
		path = "/v1/stats/requests/" + opts.requestID
	case "reviews":
		path = "/v1/stats/requests/" + opts.requestID + "/reviews"
	case "task":
		path = "/v1/stats/tasks/" + opts.cardID
		if opts.requestID != "" {
			q.Set("request_id", opts.requestID)
		}
	case "agents":
		path = "/v1/stats/agents"
		for key, val := range map[string]string{
			"project_id":  opts.projectID,
			"request_id":  opts.requestID,
			"card_id":     opts.cardID,
			"role":        opts.role,
			"adapter":     opts.adapter,
			"profile_key": opts.profile,
			"model":       opts.model,
		} {
			if val != "" {
				q.Set(key, val)
			}
		}
	}
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path
}

func fetchStats(opts statsOptions, token string) ([]byte, int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	connection, connectErr := discoverDaemon(opts.endpoint)
	if connectErr != nil {
		return nil, 1, connectErr.Error()
	}
	client := connection.HTTPClient(10 * time.Second)
	defer client.CloseIdleConnections()
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; path and query parameters are strictly validated.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, connection.Endpoint()+buildStatsPath(opts), nil)
	if err != nil {
		return nil, 1, "local API unavailable"
	}
	req.Header.Set("Authorization", "Bearer "+token)

	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	response, err := client.Do(req)
	if err != nil {
		return nil, 1, "local API unavailable"
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusConflict {
			errBody, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
			var apiErr struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(errBody, &apiErr) == nil && apiErr.Code == "stale_snapshot" {
				return nil, 1, "API conflict (HTTP 409 stale_snapshot): reload summary"
			}
		}
		return nil, 1, fmt.Sprintf("API rejected operation (HTTP %d)", response.StatusCode)
	}
	limit := int64(32 * 1024 * 1024)
	if opts.command == "flow" {
		limit = 4 * 1024 * 1024
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(body)) > limit || !validStatsReport(opts.command, body) {
		return nil, 1, "invalid API response"
	}
	return body, 0, ""
}

const maxStatsShapeDepth = 16

var requiredCardStageKeys = []string{
	"planned",
	"development",
	"review",
	"testing",
	"pull_request",
	"release",
}

var requiredReviewStateKeys = []string{
	"pending",
	"running",
	"passed",
	"failed",
	"degraded",
	"error",
	"interrupted",
}

var requiredReviewTelemetryStatusKeys = []string{
	"complete",
	"partial",
	"unavailable",
	"unknown",
}

func requiredStatsMapKeys(fieldName string) []string {
	switch fieldName {
	case "by_stage", "card_stage_time", "stage_time":
		return requiredCardStageKeys
	case "by_state":
		return requiredReviewStateKeys
	case "by_telemetry_status":
		return requiredReviewTelemetryStatusKeys
	default:
		return nil
	}
}

func jsonFieldName(f reflect.StructField) (string, bool, bool) {
	if !f.IsExported() {
		return "", false, false
	}
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", false, false
	}
	name, opts, _ := strings.Cut(tag, ",")
	optional := strings.Contains(opts, "omitempty")
	if name != "" {
		return name, optional, true
	}
	return f.Name, optional, true
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func hasRequiredStatsShape(raw json.RawMessage, typ reflect.Type, fieldName string, depth int) bool {
	if depth > maxStatsShapeDepth || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	switch typ.Kind() {
	case reflect.Pointer:
		if isJSONNull(raw) {
			return true
		}
		return hasRequiredStatsShape(raw, typ.Elem(), fieldName, depth+1)
	case reflect.Struct:
		return hasRequiredStructShape(raw, typ, depth)
	case reflect.Slice:
		return hasRequiredSliceShape(raw, typ.Elem(), depth)
	case reflect.Map:
		return hasRequiredMapShape(raw, typ.Elem(), requiredStatsMapKeys(fieldName), depth)
	default:
		return !isJSONNull(raw)
	}
}

func hasRequiredStructShape(raw json.RawMessage, typ reflect.Type, depth int) bool {
	if isJSONNull(raw) {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return false
	}
	expected := 0
	for i := range typ.NumField() {
		f := typ.Field(i)
		name, optional, ok := jsonFieldName(f)
		if !ok {
			continue
		}
		val, exists := fields[name]
		if !exists {
			if optional {
				continue
			}
			return false
		}
		expected++
		if !hasRequiredStatsShape(val, f.Type, name, depth+1) {
			return false
		}
	}
	return len(fields) == expected
}

func hasRequiredSliceShape(raw json.RawMessage, elemType reflect.Type, depth int) bool {
	if isJSONNull(raw) {
		return false
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil || elems == nil {
		return false
	}
	for _, elem := range elems {
		if !hasRequiredStatsShape(elem, elemType, "", depth+1) {
			return false
		}
	}
	return true
}

func hasRequiredMapShape(raw json.RawMessage, elemType reflect.Type, requiredKeys []string, depth int) bool {
	if isJSONNull(raw) {
		return false
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return false
	}
	if len(requiredKeys) > 0 {
		if len(entries) != len(requiredKeys) {
			return false
		}
		for _, key := range requiredKeys {
			val, exists := entries[key]
			if !exists || !hasRequiredStatsShape(val, elemType, "", depth+1) {
				return false
			}
		}
		return true
	}
	for _, val := range entries {
		if !hasRequiredStatsShape(val, elemType, "", depth+1) {
			return false
		}
	}
	return true
}

func validStatsTimestamp(raw string) bool {
	if raw == "" {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, raw)
	return err == nil
}

func validStatsWindow(w store.MetricsWindow) bool {
	if !validStatsTimestamp(w.AsOf) {
		return false
	}
	if w.From != nil && !validStatsTimestamp(*w.From) {
		return false
	}
	if w.To != nil && !validStatsTimestamp(*w.To) {
		return false
	}
	return true
}

func decodeStrictStats[T any](body []byte) (T, bool) {
	var target T
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&target); err != nil || dec.Decode(new(any)) != io.EOF {
		return target, false
	}
	if !hasRequiredStatsShape(json.RawMessage(body), reflect.TypeFor[T](), "", 0) {
		return target, false
	}
	return target, true
}

func validOptStatsTimestamp(raw *string) bool {
	return raw == nil || validStatsTimestamp(*raw)
}

func validOptStatsUUID(raw *string) bool {
	return raw == nil || validCanonicalID(*raw)
}

func validReviewStatsRound(rd store.RequestReviewRoundMetrics) bool {
	if rd.CardID != "" && !validCanonicalID(rd.CardID) {
		return false
	}
	if rd.ResultVersion < 0 {
		return false
	}
	return validCanonicalID(rd.ReviewID) &&
		validOptStatsUUID(rd.RetryOf) &&
		domain.ValidRequestReviewState(rd.State) &&
		domain.ValidRequestReviewTelemetryStatus(rd.Revmux.Status) &&
		domain.ValidRequestReviewTelemetrySource(rd.Revmux.Source) &&
		validStatsTimestamp(rd.CreatedAt) &&
		validOptStatsTimestamp(rd.StartedAt) &&
		validOptStatsTimestamp(rd.FinishedAt) &&
		validOptStatsTimestamp(rd.Revmux.RevmuxStartedAt) &&
		validOptStatsTimestamp(rd.Revmux.RevmuxFinishedAt) &&
		validOptStatsTimestamp(rd.Revmux.RecordedAt)
}

func validReviewStatsInterval(iv store.RequestReviewACPInterval) bool {
	for _, id := range iv.ReviewIDs {
		if !validCanonicalID(id) {
			return false
		}
	}
	return store.ValidRequestReviewACPIntervalKind(iv.Kind) &&
		validStatsWindow(iv.Window) &&
		validOptStatsUUID(iv.ReviewID) &&
		validOptStatsUUID(iv.AfterReviewID) &&
		validOptStatsUUID(iv.BeforeReviewID)
}

func validReviewsReport(r store.RequestReviewsMetricsReport) bool {
	if !validCanonicalID(r.ProjectID) || !validCanonicalID(r.RequestID) || !validStatsWindow(r.Window) {
		return false
	}
	switch r.RequestState {
	case "todo", "in_progress", "done", domain.RequestClosedExternal, domain.RequestPlanRejected:
	default:
		return false
	}
	if r.Rounds == nil || r.ACP.Intervals == nil {
		return false
	}
	for _, rd := range r.Rounds {
		if !validReviewStatsRound(rd) {
			return false
		}
	}
	for _, iv := range r.ACP.Intervals {
		if !validReviewStatsInterval(iv) {
			return false
		}
	}
	return true
}

func validOptExternalCompletion(requestID string, ec *domain.ExternalCompletion) bool {
	if ec == nil {
		return true
	}
	return validExternalCompletionRecord(requestID, *ec)
}

func formatOptBool(v *bool) string {
	if v == nil {
		return "n/a"
	}
	return fmt.Sprintf("%t", *v)
}

func formatRequestStatsText(rep store.RequestMetricsReport) string {
	lines := []string{
		fmt.Sprintf("Request: %s (project=%s, state=%s)", sanitizeOutcomeInline(rep.RequestID), sanitizeOutcomeInline(rep.ProjectID), sanitizeOutcomeInline(rep.Flow.State)),
	}
	windowLine := "Window: as_of=" + sanitizeOutcomeInline(rep.Window.AsOf)
	if rep.Window.From != nil {
		windowLine += " from=" + sanitizeOutcomeInline(*rep.Window.From)
	}
	if rep.Window.To != nil {
		windowLine += " to=" + sanitizeOutcomeInline(*rep.Window.To)
	}
	lines = append(lines, windowLine)
	lines = append(lines, fmt.Sprintf("Live: running=%d queued=%d waiting_for_owner=%d blocked=%d dependency_waiting=%d",
		rep.Live.Counts.RunningAssignments,
		rep.Live.Counts.QueuedAssignments,
		rep.Live.Counts.WaitingForOwnerDecisions,
		rep.Live.Counts.BlockedAssignments,
		rep.Live.Counts.DependencyWaitingCards,
	))
	if len(rep.Live.Blocked) > 0 {
		lines = append(lines, "Blocked assignments:")
		for _, item := range rep.Live.Blocked {
			since := "unknown"
			if item.BlockedSince != nil {
				since = sanitizeOutcomeInline(*item.BlockedSince)
			}
			entry := fmt.Sprintf("  - %s (%s, since=%s, kind=%s",
				sanitizeOutcomeInline(item.Participant),
				sanitizeOutcomeInline(item.Role),
				since,
				sanitizeOutcomeInline(item.Blocker.Kind),
			)
			if item.Blocker.Outcome != nil {
				entry += ", outcome=" + sanitizeOutcomeInline(*item.Blocker.Outcome)
			}
			if item.Blocker.FailureKind != nil {
				entry += ", failure_kind=" + sanitizeOutcomeInline(*item.Blocker.FailureKind)
			}
			entry += ")"
			lines = append(lines, entry)
		}
	}
	flowLine := fmt.Sprintf("Flow: cards_completed=%d open_cards=%d created_at=%s",
		rep.Flow.CardsCompleted,
		rep.Flow.CardsBacklog.Total,
		sanitizeOutcomeInline(rep.Flow.CreatedAt),
	)
	if rep.Flow.StartedAt != nil {
		flowLine += " started_at=" + sanitizeOutcomeInline(*rep.Flow.StartedAt)
	}
	if rep.Flow.CompletedAt != nil {
		flowLine += " completed_at=" + sanitizeOutcomeInline(*rep.Flow.CompletedAt)
	}
	if rep.Flow.ExternalClosedAt != nil {
		flowLine += " external_closed_at=" + sanitizeOutcomeInline(*rep.Flow.ExternalClosedAt)
	}
	if rep.Flow.RejectedAt != nil {
		flowLine += " rejected_at=" + sanitizeOutcomeInline(*rep.Flow.RejectedAt)
	}
	lines = append(lines, flowLine)
	lines = append(lines, fmt.Sprintf("Waits: owner_decision_ms=%d acp_blocked_ms=%d event_blocked_ms=%d total_blocked_ms=%d combined_human_wait_ms=%d",
		rep.Waits.OwnerDecisionWaitMS,
		rep.Waits.BlockedMS,
		rep.Waits.EventBlockedMS,
		rep.Waits.TotalBlockedMS,
		rep.Waits.CombinedHumanWaitMS,
	))
	lines = append(lines, fmt.Sprintf("Autonomy: owner_decisions_asked=%d answered=%d open=%d | owner_messages=%d recoveries=%d other=%d | completed_without_recorded_owner_help=%s",
		rep.Autonomy.OwnerDecisionsAsked,
		rep.Autonomy.OwnerDecisionsAnswered,
		rep.Autonomy.OwnerDecisionsOpenAtEnd,
		rep.Autonomy.OwnerMessages,
		rep.Autonomy.ConfirmedOperationalRecoveries,
		rep.Autonomy.OtherOwnerContactMessages,
		formatOptBool(rep.Autonomy.CompletedWithoutRecordedOwnerHelp),
	))
	lines = append(lines, fmt.Sprintf("Reliability: total_turns=%d setup_only=%d prompted=%d completed=%d blocked=%d",
		rep.Reliability.TotalTurns,
		rep.Reliability.SetupOnlyAttempts,
		rep.Reliability.PromptedTurns,
		rep.Reliability.CompletedTurns,
		rep.Reliability.BlockedTurns,
	))

	extLines := []string{
		"External completion (outside Artel; separate from request state, blocks, and autonomy metrics):",
	}
	if rep.ExternalCompletion == nil {
		extLines = append(extLines, "  Recorded: none")
	} else {
		ec := rep.ExternalCompletion
		extLines = append(extLines,
			fmt.Sprintf("  Claimed revision: %s (unverified against Git or publication)", sanitizeOutcomeInline(ec.Claimed.Revision)),
			fmt.Sprintf("  Claimed assistance source: %s", sanitizeOutcomeInline(string(ec.Claimed.AssistanceSource))),
			fmt.Sprintf("  Observed recorded_at: %s", sanitizeOutcomeInline(ec.Observed.RecordedAt)),
			fmt.Sprintf("  Observed credential: %s (does not prove human participation)", sanitizeOutcomeInline(ec.Observed.RecordedByCredential)),
		)
	}
	return strings.Join(lines, "\n") + "\n\n" + strings.Join(extLines, "\n")
}

func validateFlowStatsOptions(opts statsOptions) error {
	if !validCanonicalID(opts.projectID) {
		return errors.New("valid --project UUID required")
	}
	if opts.bucket != "" && opts.bucket != store.FlowBucketDay && opts.bucket != store.FlowBucketWeek {
		return errors.New("invalid --bucket (expected day or week)")
	}
	if opts.list != "" && opts.unitID != "" {
		return errors.New("cannot combine --list and --unit")
	}
	if opts.unitID != "" && !validCanonicalID(opts.unitID) {
		return errors.New("valid --unit UUID required")
	}
	if opts.after != "" && opts.list == "" {
		return errors.New("--after requires --list")
	}
	if opts.limit < 0 || opts.limit > store.MaxFlowPageLimit {
		return errors.New("--limit must be between 1 and 100")
	}
	return nil
}

func validFlowReviewCandidate(c store.FlowReviewCandidate) bool {
	if c.CardID != "" && !validCanonicalID(c.CardID) {
		return false
	}
	if c.ReviewID != "" && !validCanonicalID(c.ReviewID) {
		return false
	}
	if c.RepeatStopID != "" && !validCanonicalID(c.RepeatStopID) {
		return false
	}
	if c.ResultVersion < 0 {
		return false
	}
	if c.PauseMode != "" && c.PauseMode != domain.ReviewPauseModeLocalRework && c.PauseMode != domain.ReviewPauseModePaused {
		return false
	}
	if c.ReadyAt != "" && !validStatsTimestamp(c.ReadyAt) {
		return false
	}
	return true
}

func validFlowStatsReport(body []byte) bool {
	var r store.ProjectFlowMetricsReport
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil || dec.Decode(new(any)) != io.EOF {
		return false
	}
	if !validCanonicalID(r.ProjectID) ||
		r.SnapshotID == "" ||
		!validStatsTimestamp(r.Window.AsOf) ||
		!validStatsTimestamp(r.Window.From) ||
		!validStatsTimestamp(r.Window.To) ||
		!domain.ValidFlowTimezone(r.Window.Timezone) ||
		r.Series == nil {
		return false
	}
	if r.Unit != nil {
		for _, c := range r.Unit.Item.ReviewCandidates {
			if !validFlowReviewCandidate(c) {
				return false
			}
		}
	}
	if r.List != nil {
		for _, it := range r.List.Items {
			for _, c := range it.ReviewCandidates {
				if !validFlowReviewCandidate(c) {
					return false
				}
			}
		}
	}
	return true
}

func validProjectStatsReport(body []byte) bool {
	r, ok := decodeStrictStats[store.ProjectMetricsReport](body)
	return ok && validCanonicalID(r.ProjectID) && validStatsWindow(r.Window)
}

func validRequestStatsReport(body []byte) bool {
	r, ok := decodeStrictStats[store.RequestMetricsReport](body)
	return ok && validCanonicalID(r.ProjectID) && validCanonicalID(r.RequestID) && validStatsWindow(r.Window) && validOptExternalCompletion(r.RequestID, r.ExternalCompletion)
}

func validTaskStatsReport(body []byte) bool {
	r, ok := decodeStrictStats[store.CardMetricsReport](body)
	return ok && validCanonicalID(r.ProjectID) && validCanonicalID(r.RequestID) && validCanonicalID(r.CardID) && validStatsWindow(r.Window)
}

func validStatsReport(command string, body []byte) bool {
	switch command {
	case "project":
		return validProjectStatsReport(body)
	case "flow":
		return validFlowStatsReport(body)
	case "request":
		return validRequestStatsReport(body)
	case "reviews":
		r, ok := decodeStrictStats[store.RequestReviewsMetricsReport](body)
		return ok && validReviewsReport(r)
	case "task":
		return validTaskStatsReport(body)
	case "agents":
		r, ok := decodeStrictStats[store.AgentMetricsReport](body)
		return ok && validStatsWindow(r.Window) && r.Groups != nil
	default:
		return false
	}
}
