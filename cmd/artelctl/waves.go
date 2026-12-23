package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	waveClientTimeout       = 35 * time.Second
	waveSpecMaxBytes        = 256 * 1024
	waveAdmissionNotStarted = "not_started"

	// waveResponseLimit is a dedicated, bounded CLI response cap strictly for
	// artelctl waves (leaving projectResponseLimit = 4 MiB unchanged for all
	// other commands). Conservative worst-case API-admissible wave enrichment
	// under Go json.Marshal 6x HTML escaping (&/</>) and 4096-byte PATH_MAX:
	// - 32 DB projects (16 KiB description + 2x 4096 B RootPath/RepoCommonDir +
	//   name/metadata) <= 4.60 MiB
	// - 64 items (256 KiB request body x 6 + 64x 4096 B repeated RepoCommonDir +
	//   metadata) <= 3.07 MiB; plus diff/admission <= 7.70 MiB per WaveVersion
	// - 1 approved WaveDecision (32 AuthorizedAttachments copying description +
	//   both 4096 B paths + 64 AuthorizedItems + 4 KiB x 6 comment) <= 4.63 MiB
	// - events floor reserve <= 64 KiB + envelope <= 4 KiB
	// Minimum-progress GET /v1/waves/{id} (current_version + 1 version +
	// 1 approved decision + <=64 KiB events) <= 20.11 MiB < 24 MiB.
	waveResponseLimit = 24 * 1024 * 1024
)

const wavesUsage = `Usage: artelctl waves <preview|create|revise|list|show|decide> [flags]

Commands:
  preview  Evaluate a read-only cross-project wave preview via POST /v1/waves/preview (--file SPEC.json, [--format json|text])
  create   Evaluate and persist a versioned wave (v1) via POST /v1/waves (--file SPEC.json, [--format json|text], [--request-id UUID])
  revise   Append a new immutable wave version via POST /v1/waves/{id}/versions (--wave UUID, --expected-version N, --file SPEC.json, [--format json|text], [--request-id UUID])
  list     List recorded waves via GET /v1/waves
  show     Inspect one wave's authoritative current version and bounded paginated history via GET /v1/waves/{id} (--wave UUID, [--format json|text], [--versions-after N], [--versions-limit 0..50], [--decisions-after N], [--decisions-limit 0..100], [--events-after N], [--events-limit 0..200])
  decide   Record one owner decision via POST /v1/waves/{id}/decisions (--wave UUID, --expected-version N, --expected-digest HEX, --decision approved|rejected|cancelled, [--comment TEXT], [--request-id UUID])

Notes:
  - Owner-only: requires the private owner token (--token-file); agent grants are not accepted.
  - Output is machine-readable JSON on stdout by default (--json is accepted; preview, create, revise, and show also support --format json|text).
  - preview is read-only (version 0, not persisted) without attaching projects, creating requests, or running agents.
  - show always returns the authoritative current_version independent of history size; pass --versions-limit 0 --decisions-limit 0 --events-limit 0 to read only current_version, or follow next_*_after while has_more_* is true.
  - Approving a wave version authorizes future admission and execution of the listed ready items and project attachments once the wave admission mechanism is enabled.
  - Wave admission has not started yet; preview, create, revise, and show report admission.status="not_started" (started=false), and decide records owner authorization only without enqueuing requests or starting agents.
  - decide requires both --expected-version and the exact 64-hex --expected-digest from a persisted wave version shown by create, revise, or show (never auto-fetched).
  - Reuse --request-id UUID with identical inputs after an ambiguous or lost response to replay safely.
  - Exit codes:
      0  Success (full JSON or text on stdout)
      1  Local API, network, credential, authorization, or invalid response error
      2  Invalid CLI arguments or options

Run "artelctl waves COMMAND --help" for command flags.`

type waveCLIOptions struct {
	endpoint          string
	tokenPath         string
	waveID            string
	file              string
	requestID         string
	decision          string
	expectedDigest    string
	comment           string
	format            string
	expectedVersion   int64
	versionsAfter     int64
	versionsLimit     int
	decisionsAfter    int64
	decisionsLimit    int
	eventsAfter       int64
	eventsLimit       int
	hasComment        bool
	hasVersion        bool
	hasVersionsLimit  bool
	hasDecisionsLimit bool
	hasEventsLimit    bool
	jsonFlag          bool
}

type waveAdmissionNotice struct {
	Status          string `json:"status"`
	Started         bool   `json:"started"`
	ApprovalWarning string `json:"approval_warning"`
	StatusNotice    string `json:"status_notice"`
}

type waveVersionResponse struct {
	domain.WaveVersion
	Admission waveAdmissionNotice `json:"admission"`
}

type waveCreateResponse struct {
	Wave    domain.Wave         `json:"wave"`
	Version waveVersionResponse `json:"version"`
}

type waveViewResponse struct {
	Wave               domain.Wave           `json:"wave"`
	CurrentVersion     waveVersionResponse   `json:"current_version"`
	Versions           []waveVersionResponse `json:"versions"`
	Decisions          []domain.WaveDecision `json:"decisions"`
	Events             []domain.WaveEvent    `json:"events"`
	NextVersionsAfter  int64                 `json:"next_versions_after"`
	HasMoreVersions    bool                  `json:"has_more_versions"`
	NextDecisionsAfter int64                 `json:"next_decisions_after"`
	HasMoreDecisions   bool                  `json:"has_more_decisions"`
	NextEventsAfter    int64                 `json:"next_events_after"`
	HasMoreEvents      bool                  `json:"has_more_events"`
	Admission          waveAdmissionNotice   `json:"admission"`
}

type waveListResponse struct {
	Items []domain.Wave `json:"items"`
}

func wavesFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "waves", code, message)
}

func wavesCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return wavesFail(errOut, 2, wavesUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, wavesUsage)
	}
	switch sub {
	case "preview":
		return runWavesPreview(args[1:], out, errOut)
	case "create":
		return runWavesCreate(args[1:], out, errOut)
	case "revise":
		return runWavesRevise(args[1:], out, errOut)
	case "list":
		return runWavesList(args[1:], out, errOut)
	case "show":
		return runWavesShow(args[1:], out, errOut)
	case "decide":
		return runWavesDecide(args[1:], out, errOut)
	default:
		return wavesFail(errOut, 2, wavesUsage)
	}
}

func newWavesFlagSet(sub string, opts *waveCLIOptions, usageDesc string, withFormat bool) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl waves "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	fs.BoolVar(&opts.jsonFlag, "json", false, "JSON output (default)")
	if withFormat {
		fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text)")
	}
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl waves %s [flags]\n", sub)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseWavesFlags(fs *flag.FlagSet, args []string, opts *waveCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "json":
			return
		case "comment":
			opts.hasComment = true
			return
		case "expected-version":
			opts.hasVersion = true
		case "versions-limit":
			opts.hasVersionsLimit = true
		case "decisions-limit":
			opts.hasDecisionsLimit = true
		case "events-limit":
			opts.hasEventsLimit = true
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	if local.Endpoint(opts.endpoint) != nil {
		return false, "invalid loopback endpoint"
	}
	if opts.format != "" {
		if !validOutputFormat(opts.format) {
			return false, "invalid --format (expected json or text)"
		}
		if opts.jsonFlag && opts.format == outputFormatText {
			return false, "cannot combine --json with --format text"
		}
	}
	return false, ""
}

func readWaveSpecFile(path string) (preencodedJSONPayload, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("--file is required")
	}
	// #nosec G304 -- Explicit local wave specification file chosen by the owner.
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open wave specification file")
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, waveSpecMaxBytes+1))
	if err != nil || len(data) > waveSpecMaxBytes || !utf8.Valid(data) {
		return nil, errors.New("invalid or oversized wave specification JSON")
	}
	// json.Compact validates syntax and strips insignificant whitespace without
	// HTML-escaping &, <, or > (so revise can prepend expected_version on
	// whitespace-heavy specs near 256 KiB without 6x request expansion).
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, data); err != nil {
		return nil, errors.New("invalid or oversized wave specification JSON")
	}
	return preencodedJSONPayload(compacted.Bytes()), nil
}

func resolveWaveRequestKey(explicit string) (string, error) {
	if explicit == "" {
		return uuid.NewV4().String(), nil
	}
	if !validCanonicalID(explicit) {
		return "", errors.New("--request-id must be a canonical UUID")
	}
	return explicit, nil
}

func runWavesPreview(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"preview",
		&opts,
		"Owner-only: evaluate a read-only cross-project wave preview without writing state, attaching projects, or launching agents.\nReports the pre-decision approval warning and admission status (not_started) in both JSON and text.",
		true,
	)
	fs.StringVar(&opts.file, "file", "", "wave specification JSON file (required)")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	rawSpec, err := readWaveSpecFile(opts.file)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var preview waveVersionResponse
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodPost, "/v1/waves/preview", "", waveClientTimeout, waveResponseLimit, rawSpec, &preview)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validWaveVersionReceipt(preview, false) {
		return wavesFail(errOut, 1, "invalid wave preview response")
	}
	if opts.format == outputFormatText {
		return printOutput(out, formatWaveVersionText(preview, false))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runWavesCreate(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"create",
		&opts,
		"Owner-only: evaluate and persist a new versioned wave (v1) via POST /v1/waves.\nDoes not start admission or launch agents; use the returned version and digest with 'artelctl waves decide'.",
		true,
	)
	fs.StringVar(&opts.file, "file", "", "wave specification JSON file (required)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	rawSpec, err := readWaveSpecFile(opts.file)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	key, err := resolveWaveRequestKey(opts.requestID)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var receipt waveCreateResponse
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodPost, "/v1/waves", key, waveClientTimeout, waveResponseLimit, rawSpec, &receipt)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validWaveSummary(receipt.Wave) ||
		!validWaveVersionReceipt(receipt.Version, true) ||
		receipt.Version.WaveID != receipt.Wave.ID ||
		receipt.Version.Version != 1 {
		return wavesFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	rendered := strings.TrimSpace(string(raw))
	if opts.format == outputFormatText {
		rendered = formatWaveVersionText(receipt.Version, true)
	}
	return printCommittedResult(out, errOut, "waves", rendered, receipt.Wave.ID, key)
}

func runWavesRevise(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"revise",
		&opts,
		"Owner-only: evaluate and append immutable version expected_version+1 via POST /v1/waves/{id}/versions.\nDoes not start admission or launch agents; use the returned version and digest with 'artelctl waves decide'.",
		true,
	)
	fs.StringVar(&opts.waveID, "wave", "", "wave UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "current wave version (required)")
	fs.StringVar(&opts.file, "file", "", "updated wave specification JSON file (required)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.waveID) {
		return wavesFail(errOut, 2, "--wave must be a canonical UUID")
	}
	if !opts.hasVersion || opts.expectedVersion < 1 {
		return wavesFail(errOut, 2, "positive --expected-version is required")
	}
	rawSpec, err := readWaveSpecFile(opts.file)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	payload, err := buildReviseWavePayload(rawSpec, opts.expectedVersion)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	key, err := resolveWaveRequestKey(opts.requestID)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var version waveVersionResponse
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodPost, "/v1/waves/"+opts.waveID+"/versions", key, waveClientTimeout, waveResponseLimit, payload, &version)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validWaveVersionReceipt(version, true) || version.WaveID != opts.waveID || version.Version != opts.expectedVersion+1 {
		return wavesFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	rendered := strings.TrimSpace(string(raw))
	if opts.format == outputFormatText {
		rendered = formatWaveVersionText(version, true)
	}
	return printCommittedResult(out, errOut, "waves", rendered, version.WaveID, key)
}

func buildReviseWavePayload(rawSpec preencodedJSONPayload, expectedVersion int64) (preencodedJSONPayload, error) {
	trimmed := bytes.TrimSpace(rawSpec)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return nil, errors.New("wave specification JSON must be an object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("wave specification JSON must be an object")
	}
	for dec.More() {
		tok, err = dec.Token()
		if err != nil {
			return nil, errors.New("invalid wave specification JSON")
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("invalid wave specification JSON")
		}
		if key == "expected_version" {
			return nil, errors.New("wave specification file must not contain expected_version; use --expected-version")
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, errors.New("invalid wave specification JSON")
		}
	}
	if tok, err = dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, errors.New("invalid wave specification JSON")
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("trailing data in wave specification JSON")
	}

	inner := bytes.TrimSpace(trimmed[1 : len(trimmed)-1])
	var buf bytes.Buffer
	_, _ = fmt.Fprintf(&buf, `{"expected_version":%d`, expectedVersion)
	if len(inner) > 0 {
		buf.WriteByte(',')
		buf.Write(inner)
	}
	buf.WriteByte('}')
	return preencodedJSONPayload(buf.Bytes()), nil
}

func runWavesList(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet("list", &opts, "Owner-only: list recorded cross-project waves via GET /v1/waves.", false)
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var list waveListResponse
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodGet, "/v1/waves", "", projectDefaultClientTimeout, waveResponseLimit, nil, &list)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, "", false))
	}
	if list.Items == nil {
		return wavesFail(errOut, 1, "invalid wave list response")
	}
	for _, item := range list.Items {
		if !validWaveSummary(item) {
			return wavesFail(errOut, 1, "invalid wave list response")
		}
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func validateWavesShowOptions(opts waveCLIOptions) error {
	if !validCanonicalID(opts.waveID) {
		return errors.New("--wave must be a canonical UUID")
	}
	if opts.versionsAfter < 0 {
		return errors.New("--versions-after must be non-negative")
	}
	if opts.decisionsAfter < 0 {
		return errors.New("--decisions-after must be non-negative")
	}
	if opts.eventsAfter < 0 {
		return errors.New("--events-after must be non-negative")
	}
	if opts.hasVersionsLimit && (opts.versionsLimit < 0 || opts.versionsLimit > store.MaxWaveVersionsLimit) {
		return errors.New("--versions-limit must be between 0 and 50")
	}
	if opts.hasDecisionsLimit && (opts.decisionsLimit < 0 || opts.decisionsLimit > store.MaxWaveDecisionsLimit) {
		return errors.New("--decisions-limit must be between 0 and 100")
	}
	if opts.hasEventsLimit && (opts.eventsLimit < 0 || opts.eventsLimit > store.MaxWaveEventsLimit) {
		return errors.New("--events-limit must be between 0 and 200")
	}
	return nil
}

func buildWavesShowPath(opts waveCLIOptions) string {
	path := "/v1/waves/" + opts.waveID
	q := url.Values{}
	if opts.versionsAfter > 0 {
		q.Set("versions_after", strconv.FormatInt(opts.versionsAfter, 10))
	}
	if opts.hasVersionsLimit {
		q.Set("versions_limit", strconv.Itoa(opts.versionsLimit))
	}
	if opts.decisionsAfter > 0 {
		q.Set("decisions_after", strconv.FormatInt(opts.decisionsAfter, 10))
	}
	if opts.hasDecisionsLimit {
		q.Set("decisions_limit", strconv.Itoa(opts.decisionsLimit))
	}
	if opts.eventsAfter > 0 {
		q.Set("events_after", strconv.FormatInt(opts.eventsAfter, 10))
	}
	if opts.hasEventsLimit {
		q.Set("events_limit", strconv.Itoa(opts.eventsLimit))
	}
	if encoded := q.Encode(); encoded != "" {
		return path + "?" + encoded
	}
	return path
}

func runWavesShow(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"show",
		&opts,
		"Owner-only: read one wave's authoritative current version and bounded paginated history of versions, decisions, and events via GET /v1/waves/{id}.\nPass --versions-limit 0 --decisions-limit 0 --events-limit 0 to inspect only current_version regardless of history size, or follow next_*_after while has_more_* is true.",
		true,
	)
	fs.StringVar(&opts.waveID, "wave", "", "wave UUID (required)")
	fs.Int64Var(&opts.versionsAfter, "versions-after", 0, "return versions strictly after this version number")
	fs.IntVar(&opts.versionsLimit, "versions-limit", store.DefaultWaveVersionsLimit, "max versions in this page (0..50; 0 omits versions)")
	fs.Int64Var(&opts.decisionsAfter, "decisions-after", 0, "return decisions strictly after this wave_version")
	fs.IntVar(&opts.decisionsLimit, "decisions-limit", store.DefaultWaveDecisionsLimit, "max decisions in this page (0..100; 0 omits decisions)")
	fs.Int64Var(&opts.eventsAfter, "events-after", 0, "return events strictly after this seq")
	fs.IntVar(&opts.eventsLimit, "events-limit", store.DefaultWaveEventsLimit, "max events in this page (0..200; 0 omits events)")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	if err := validateWavesShowOptions(opts); err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var view waveViewResponse
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodGet, buildWavesShowPath(opts), "", waveClientTimeout, waveResponseLimit, nil, &view)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validWaveViewReceipt(opts.waveID, opts, view) {
		return wavesFail(errOut, 1, "invalid wave view response")
	}
	if opts.format == outputFormatText {
		return printOutput(out, formatWaveViewText(view))
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func validateWavesDecideOptions(opts waveCLIOptions) (string, error) {
	if !validCanonicalID(opts.waveID) {
		return "", errors.New("--wave must be a canonical UUID")
	}
	if !opts.hasVersion || opts.expectedVersion < 1 {
		return "", errors.New("positive --expected-version is required")
	}
	if opts.expectedDigest == "" {
		return "", errors.New("--expected-digest is required")
	}
	if !domain.ValidWaveDigest(opts.expectedDigest) {
		return "", errors.New("--expected-digest must be a 64-character lowercase hex digest")
	}
	if !domain.ValidWaveDecision(domain.WaveDecisionKind(opts.decision)) {
		return "", errors.New("--decision must be approved, rejected, or cancelled")
	}
	if !utf8.ValidString(opts.comment) || len(opts.comment) > domain.WaveMaxCommentBytes || strings.ContainsRune(opts.comment, 0) {
		return "", errors.New("--comment must be valid UTF-8 within 4096 bytes")
	}
	return resolveWaveRequestKey(opts.requestID)
}

func runWavesDecide(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"decide",
		&opts,
		"Owner-only: atomically approve, reject, or cancel one persisted wave version via POST /v1/waves/{id}/decisions.\nRequires both --expected-version and the exact 64-hex --expected-digest from a persisted wave version shown by create, revise, or show (preview has version 0 and is not persisted).\nApproving authorizes future admission once enabled; admission has not started yet and no requests or agents are launched.",
		false,
	)
	fs.StringVar(&opts.waveID, "wave", "", "wave UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "exact persisted wave version being decided (required)")
	fs.StringVar(&opts.expectedDigest, "expected-digest", "", "exact 64-hex version digest from persisted create/revise/show (required)")
	fs.StringVar(&opts.decision, "decision", "", "owner decision: approved|rejected|cancelled (required)")
	fs.StringVar(&opts.comment, "comment", "", "optional decision comment")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	key, err := validateWavesDecideOptions(opts)
	if err != nil {
		return wavesFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	payload := map[string]any{
		"expected_version": opts.expectedVersion,
		"expected_digest":  opts.expectedDigest,
		"decision":         opts.decision,
	}
	if opts.hasComment {
		payload["comment"] = opts.comment
	}
	var dec domain.WaveDecision
	raw, err := doProjectRequestWithLimit(opts.endpoint, token, http.MethodPost, "/v1/waves/"+opts.waveID+"/decisions", key, waveClientTimeout, waveResponseLimit, payload, &dec)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validWaveDecisionReceipt(opts.waveID, opts.expectedVersion, opts.expectedDigest, domain.WaveDecisionKind(opts.decision), dec) {
		return wavesFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "waves", strings.TrimSpace(string(raw)), dec.ID, key)
}

func validWaveAdmissionNotice(notice waveAdmissionNotice) bool {
	return notice.Status == waveAdmissionNotStarted &&
		!notice.Started &&
		strings.TrimSpace(notice.ApprovalWarning) != "" &&
		strings.TrimSpace(notice.StatusNotice) != ""
}

func validWaveDecisionReceipt(
	waveID string,
	expectedVersion int64,
	expectedDigest string,
	expectedDecision domain.WaveDecisionKind,
	dec domain.WaveDecision,
) bool {
	return validCanonicalID(dec.ID) &&
		dec.WaveID == waveID &&
		dec.WaveVersion == expectedVersion &&
		dec.VersionDigest == expectedDigest &&
		dec.Decision == expectedDecision &&
		dec.Actor == domain.RequestOwner &&
		domain.ValidWaveDigest(dec.VersionDigest) &&
		dec.AuthorizedAttachments != nil &&
		dec.AuthorizedItems != nil
}

func validWaveSummary(w domain.Wave) bool {
	return validCanonicalID(w.ID) && w.Title != "" && w.CurrentVersion >= 1 && w.CreatedBy == domain.RequestOwner
}

func validWaveVersionReceipt(v waveVersionResponse, persisted bool) bool {
	if !validWaveAdmissionNotice(v.Admission) ||
		!domain.ValidWaveDigest(v.Digest) ||
		v.Title == "" ||
		v.Projects == nil ||
		v.Items == nil ||
		v.CreatedBy != domain.RequestOwner {
		return false
	}
	if persisted {
		return validCanonicalID(v.WaveID) && v.Version >= 1
	}
	return v.Version == 0
}

func validWavePageCursor(after int64, limit int, count int, lastKey, nextAfter int64, hasMore bool) bool {
	if nextAfter < 0 {
		return false
	}
	if !hasMore {
		return nextAfter == 0
	}
	if limit == 0 {
		return count == 0 && nextAfter == after
	}
	return count > 0 && nextAfter == lastKey && nextAfter > after
}

func validWaveViewVersions(waveID string, opts waveCLIOptions, view waveViewResponse) bool {
	effLimit := store.DefaultWaveVersionsLimit
	if opts.hasVersionsLimit {
		effLimit = opts.versionsLimit
	}
	if len(view.Versions) > effLimit {
		return false
	}
	prev := opts.versionsAfter
	for _, ver := range view.Versions {
		if !validWaveVersionReceipt(ver, true) || ver.WaveID != waveID || ver.Version <= prev {
			return false
		}
		prev = ver.Version
	}
	return validWavePageCursor(opts.versionsAfter, effLimit, len(view.Versions), prev, view.NextVersionsAfter, view.HasMoreVersions)
}

func validWaveViewDecisions(waveID string, opts waveCLIOptions, view waveViewResponse) bool {
	effLimit := store.DefaultWaveDecisionsLimit
	if opts.hasDecisionsLimit {
		effLimit = opts.decisionsLimit
	}
	if len(view.Decisions) > effLimit {
		return false
	}
	prev := opts.decisionsAfter
	for _, d := range view.Decisions {
		if !validCanonicalID(d.ID) || d.WaveID != waveID || d.WaveVersion <= prev ||
			!domain.ValidWaveDigest(d.VersionDigest) || !domain.ValidWaveDecision(d.Decision) || d.Actor != domain.RequestOwner {
			return false
		}
		prev = d.WaveVersion
	}
	return validWavePageCursor(opts.decisionsAfter, effLimit, len(view.Decisions), prev, view.NextDecisionsAfter, view.HasMoreDecisions)
}

func validWaveViewEvents(waveID string, opts waveCLIOptions, view waveViewResponse) bool {
	effLimit := store.DefaultWaveEventsLimit
	if opts.hasEventsLimit {
		effLimit = opts.eventsLimit
	}
	if len(view.Events) > effLimit {
		return false
	}
	prev := opts.eventsAfter
	for _, ev := range view.Events {
		if ev.WaveID != waveID || ev.Seq <= prev || ev.Action == "" || ev.Actor != domain.RequestOwner {
			return false
		}
		prev = ev.Seq
	}
	return validWavePageCursor(opts.eventsAfter, effLimit, len(view.Events), prev, view.NextEventsAfter, view.HasMoreEvents)
}

func validWaveViewReceipt(waveID string, opts waveCLIOptions, view waveViewResponse) bool {
	if !validWaveSummary(view.Wave) ||
		view.Wave.ID != waveID ||
		!validWaveAdmissionNotice(view.Admission) ||
		!validWaveVersionReceipt(view.CurrentVersion, true) ||
		view.CurrentVersion.WaveID != waveID ||
		view.CurrentVersion.Version != view.Wave.CurrentVersion ||
		view.Versions == nil ||
		view.Decisions == nil ||
		view.Events == nil {
		return false
	}
	return validWaveViewVersions(waveID, opts, view) &&
		validWaveViewDecisions(waveID, opts, view) &&
		validWaveViewEvents(waveID, opts, view)
}

// escapeWaveTextInline escapes all ASCII/Unicode control characters (C0, DEL,
// C1 including OSC/CSI/ST, and line/paragraph separators) so terminals cannot
// execute control sequences while preserving all visible content between them.
func escapeWaveTextInline(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			_, _ = fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsControl(r) || r == '\u2028' || r == '\u2029':
			_, _ = fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatWaveAdmissionLines(notice waveAdmissionNotice) []string {
	return []string{
		fmt.Sprintf("Admission: status=%s started=%t", escapeWaveTextInline(notice.Status), notice.Started),
		"Approval warning: " + escapeWaveTextInline(notice.ApprovalWarning),
		"Admission status: " + escapeWaveTextInline(notice.StatusNotice),
	}
}

func formatWaveProfileSet(p domain.WaveProfileSet) string {
	parts := make([]string, 0, 5)
	for _, entry := range []struct {
		role string
		ref  *domain.ProfileRef
	}{
		{"coordinator", p.Coordinator},
		{"developer", p.Developer},
		{"review", p.Review},
		{"research", p.Research},
		{"delivery_checks", p.DeliveryChecks},
	} {
		if entry.ref == nil {
			continue
		}
		val := escapeWaveTextInline(entry.ref.Name)
		if entry.ref.Version != "" {
			val += "@" + escapeWaveTextInline(entry.ref.Version)
		}
		parts = append(parts, entry.role+"="+val)
	}
	return strings.Join(parts, " ")
}

func formatWaveInlineRoleVersions(v *domain.WaveRoleVersions) string {
	if v == nil {
		return ""
	}
	parts := make([]string, 0, 5)
	for _, entry := range []struct {
		role   string
		digest string
	}{
		{"coordinator", v.Coordinator},
		{"developer", v.Developer},
		{"review", v.Review},
		{"research", v.Research},
		{"delivery_checks", v.DeliveryChecks},
	} {
		if entry.digest == "" {
			continue
		}
		parts = append(parts, entry.role+"="+escapeWaveTextInline(entry.digest))
	}
	return strings.Join(parts, " ")
}

func formatWaveProjectLines(p domain.WaveProjectSpec) []string {
	header := fmt.Sprintf("  - %s (name=%s, kind=%s, status=%s, review_mode=%s, review_required=%t, binding=%s",
		escapeWaveTextInline(p.Key),
		escapeWaveTextInline(p.Name),
		escapeWaveTextInline(string(p.Kind)),
		escapeWaveTextInline(string(p.Status)),
		escapeWaveTextInline(string(p.ReviewMode)),
		p.ReviewRequired,
		escapeWaveTextInline(p.BindingSource),
	)
	if p.ProjectID != "" {
		header += ", project_id=" + escapeWaveTextInline(p.ProjectID)
	}
	header += ")"
	lines := []string{header}
	repoLine := "    Root: " + escapeWaveTextInline(p.RootPath)
	if p.RepoCommonDir != "" {
		repoLine += " repo_common_dir=" + escapeWaveTextInline(p.RepoCommonDir)
	}
	if p.ObservedHead != "" {
		repoLine += " head=" + escapeWaveTextInline(p.ObservedHead)
	}
	if p.ObjectFormat != "" {
		repoLine += " format=" + escapeWaveTextInline(p.ObjectFormat)
	}
	if p.ConfigFingerprint != "" {
		repoLine += " config_fingerprint=" + escapeWaveTextInline(p.ConfigFingerprint)
	}
	lines = append(lines, repoLine)
	profiles := formatWaveProfileSet(p.Profiles)
	inlineRoles := formatWaveInlineRoleVersions(p.InlineRoleVersions)
	if profiles != "" {
		lines = append(lines, "    Profiles: "+profiles)
	}
	if inlineRoles != "" {
		lines = append(lines, "    Inline role versions: "+inlineRoles)
	}
	if profiles == "" && inlineRoles == "" {
		lines = append(lines, "    Profiles: none")
	}
	lines = append(lines,
		fmt.Sprintf("    Limits: project_max_concurrent=%d shared_repo_group_limit=%d", p.MaxConcurrentRequests, p.SharedRepoGroupLimit),
		fmt.Sprintf("    Delivery: scope=%s publish_branch=%t create_pull_request=%t merge_target_branch=%t release=%t",
			escapeWaveTextInline(p.DeliveryScope),
			p.DeliveryPermissions.PublishBranch,
			p.DeliveryPermissions.CreatePullRequest,
			p.DeliveryPermissions.MergeTargetBranch,
			p.DeliveryPermissions.Release,
		),
	)
	for _, b := range p.Blockers {
		lines = append(lines, fmt.Sprintf("    Blocker: %s: %s", escapeWaveTextInline(b.Code), escapeWaveTextInline(b.Message)))
	}
	return lines
}

func formatWaveItemLines(item domain.WaveWorkItem) []string {
	lines := []string{
		fmt.Sprintf("  - %s (project=%s, status=%s, reapproval=%s, review_required=%t)",
			escapeWaveTextInline(item.Key),
			escapeWaveTextInline(item.ProjectKey),
			escapeWaveTextInline(string(item.Status)),
			escapeWaveTextInline(string(item.ReapprovalState)),
			item.ReviewRequired,
		),
		"    Goal: " + escapeWaveTextInline(item.Goal),
	}
	if item.EpicKey != "" {
		lines = append(lines, "    Epic key: "+escapeWaveTextInline(item.EpicKey))
	}
	if item.ExpectedBaseRevision != "" {
		lines = append(lines, "    Expected base: "+escapeWaveTextInline(item.ExpectedBaseRevision))
	}
	if len(item.DependsOn) > 0 {
		lines = append(lines, "    Depends on: "+escapeWaveTextInline(strings.Join(item.DependsOn, ", ")))
	}
	for _, mc := range item.MergeConditions {
		revs := "none"
		if len(mc.RequiredRevisions) > 0 {
			revs = escapeWaveTextInline(strings.Join(mc.RequiredRevisions, ", "))
		}
		reqKeys := "none"
		if len(mc.RequiredItemKeys) > 0 {
			reqKeys = escapeWaveTextInline(strings.Join(mc.RequiredItemKeys, ", "))
		}
		lines = append(lines, fmt.Sprintf("    Merge condition: branch=%s required_revisions=%s required_item_keys=%s grants_merge_or_push=%t",
			escapeWaveTextInline(mc.TargetBranch),
			revs,
			reqKeys,
			mc.GrantsMergeOrPush,
		))
	}
	limitLine := fmt.Sprintf("    Limits: project_max_concurrent=%d shared_repo_max_concurrent=%d",
		item.Limits.ProjectMaxConcurrent,
		item.Limits.SharedRepoMaxConcurrent,
	)
	if item.Limits.RepoCommonDir != "" {
		limitLine += " repo_common_dir=" + escapeWaveTextInline(item.Limits.RepoCommonDir)
	}
	lines = append(lines,
		fmt.Sprintf("    Permissions: scope=%s attach=%t merge=%t push=%t",
			escapeWaveTextInline(item.Permissions.DeliveryScope),
			item.Permissions.AllowsProjectAttach,
			item.Permissions.AllowsMerge,
			item.Permissions.AllowsPush,
		),
		limitLine,
	)
	for _, b := range item.Blockers {
		lines = append(lines, fmt.Sprintf("    Blocker: %s: %s", escapeWaveTextInline(b.Code), escapeWaveTextInline(b.Message)))
	}
	return lines
}

func formatWaveDiffLine(diff *domain.WaveVersionDiff) string {
	return fmt.Sprintf("Diff from v%d: projects(+%d ~%d -%d) items(+%d ~%d =%d -%d blocked=%d)",
		diff.FromVersion,
		len(diff.AddedProjects),
		len(diff.ChangedProjects),
		len(diff.RemovedProjects),
		len(diff.AddedItems),
		len(diff.ChangedItems),
		len(diff.UnchangedItems),
		len(diff.RemovedItems),
		len(diff.BlockedItems),
	)
}

func appendWaveCompositionLines(lines []string, v waveVersionResponse) []string {
	lines = append(lines, fmt.Sprintf("Summary: projects ready=%d blocked=%d pending_attachments=%d | items ready=%d blocked=%d new=%d unchanged=%d changed=%d",
		v.ReadyProjects,
		v.BlockedProjects,
		v.PendingAttachments,
		v.ReadyItems,
		v.BlockedItems,
		v.NewItems,
		v.UnchangedItems,
		v.ChangedItems,
	))
	if v.Diff != nil {
		lines = append(lines, formatWaveDiffLine(v.Diff))
	}
	lines = append(lines, "Projects:")
	for _, p := range v.Projects {
		lines = append(lines, formatWaveProjectLines(p)...)
	}
	lines = append(lines, "Items:")
	for _, item := range v.Items {
		lines = append(lines, formatWaveItemLines(item)...)
	}
	return lines
}

func formatWaveDecideHint(waveID string, version int64, digest string) []string {
	return []string{
		"Allowed --decision values: approved, rejected, cancelled",
		fmt.Sprintf("Next (replace CHOOSE_DECISION with your explicit choice): artelctl waves decide --wave %s --expected-version %d --expected-digest %s --decision CHOOSE_DECISION",
			escapeWaveTextInline(waveID),
			version,
			escapeWaveTextInline(digest),
		),
	}
}

func formatWaveVersionText(v waveVersionResponse, persisted bool) string {
	var lines []string
	if persisted {
		lines = append(lines, fmt.Sprintf("Wave: %s (version=%d)", escapeWaveTextInline(v.WaveID), v.Version))
	} else {
		lines = append(lines, "Wave preview (read-only, not persisted)")
	}
	lines = append(lines, "Title: "+escapeWaveTextInline(v.Title))
	if v.EpicKey != "" {
		lines = append(lines, "Epic key: "+escapeWaveTextInline(v.EpicKey))
	}
	lines = append(lines, "Digest: "+escapeWaveTextInline(v.Digest))
	lines = append(lines, formatWaveAdmissionLines(v.Admission)...)
	lines = appendWaveCompositionLines(lines, v)
	if persisted {
		lines = append(lines, formatWaveDecideHint(v.WaveID, v.Version, v.Digest)...)
	}
	return strings.Join(lines, "\n")
}

func appendWaveHistoryPageLines(lines []string, view waveViewResponse) []string {
	lines = append(lines, fmt.Sprintf("History page: versions=%d (has_more=%t, next_after=%d) decisions=%d (has_more=%t, next_after=%d) events=%d (has_more=%t, next_after=%d)",
		len(view.Versions), view.HasMoreVersions, view.NextVersionsAfter,
		len(view.Decisions), view.HasMoreDecisions, view.NextDecisionsAfter,
		len(view.Events), view.HasMoreEvents, view.NextEventsAfter,
	))
	if len(view.Versions) > 0 {
		lines = append(lines, "Versions page:")
		for _, ver := range view.Versions {
			role := "historical"
			if ver.Version == view.Wave.CurrentVersion {
				role = "current"
			}
			lines = append(lines, fmt.Sprintf("  - v%d (%s) digest=%s ready_items=%d blocked_items=%d",
				ver.Version,
				role,
				escapeWaveTextInline(ver.Digest),
				ver.ReadyItems,
				ver.BlockedItems,
			))
		}
	}
	if len(view.Decisions) > 0 {
		lines = append(lines, "Decisions:")
		for _, d := range view.Decisions {
			entry := fmt.Sprintf("  - v%d %s digest=%s actor=%s",
				d.WaveVersion,
				escapeWaveTextInline(string(d.Decision)),
				escapeWaveTextInline(d.VersionDigest),
				escapeWaveTextInline(d.Actor),
			)
			if d.Comment != "" {
				entry += " comment=" + escapeWaveTextInline(d.Comment)
			}
			lines = append(lines, entry)
		}
	}
	return lines
}

func formatWaveViewText(view waveViewResponse) string {
	latestDecision := "none"
	if view.Wave.LatestDecisionID != "" {
		latestDecision = fmt.Sprintf("%s on v%d", escapeWaveTextInline(string(view.Wave.LatestDecisionKind)), view.Wave.LatestDecisionVersion)
	}
	lines := []string{
		fmt.Sprintf("Wave: %s (current_version=%d, latest_decision=%s)",
			escapeWaveTextInline(view.Wave.ID),
			view.Wave.CurrentVersion,
			latestDecision,
		),
		"Title: " + escapeWaveTextInline(view.Wave.Title),
	}
	if view.Wave.EpicKey != "" {
		lines = append(lines, "Epic key: "+escapeWaveTextInline(view.Wave.EpicKey))
	}
	lines = append(lines, formatWaveAdmissionLines(view.Admission)...)
	lines = append(lines, fmt.Sprintf("Current version v%d digest: %s", view.CurrentVersion.Version, escapeWaveTextInline(view.CurrentVersion.Digest)))
	lines = appendWaveCompositionLines(lines, view.CurrentVersion)
	lines = appendWaveHistoryPageLines(lines, view)
	if view.Wave.LatestDecisionVersion < view.CurrentVersion.Version {
		lines = append(lines, formatWaveDecideHint(view.Wave.ID, view.CurrentVersion.Version, view.CurrentVersion.Digest)...)
	}
	return strings.Join(lines, "\n")
}
