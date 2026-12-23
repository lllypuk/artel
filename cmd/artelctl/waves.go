package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	waveClientTimeout       = 35 * time.Second
	waveSpecMaxBytes        = 256 * 1024
	waveAdmissionNotStarted = "not_started"
)

const wavesUsage = `Usage: artelctl waves <preview|create|revise|list|show|decide> [flags]

Commands:
  preview  Evaluate a read-only cross-project wave preview via POST /v1/waves/preview (--file SPEC.json, [--format json|text])
  create   Evaluate and persist a versioned wave (v1) via POST /v1/waves (--file SPEC.json, [--format json|text], [--request-id UUID])
  revise   Append a new immutable wave version via POST /v1/waves/{id}/versions (--wave UUID, --expected-version N, --file SPEC.json, [--format json|text], [--request-id UUID])
  list     List recorded waves via GET /v1/waves
  show     Inspect one wave with version history, decisions, and events via GET /v1/waves/{id} (--wave UUID, [--format json|text])
  decide   Record one owner decision via POST /v1/waves/{id}/decisions (--wave UUID, --expected-version N, --expected-digest HEX, --decision approved|rejected|cancelled, [--comment TEXT], [--request-id UUID])

Notes:
  - Owner-only: requires the private owner token (--token-file); agent grants are not accepted.
  - Output is machine-readable JSON on stdout by default (--json is accepted; preview, create, revise, and show also support --format json|text).
  - preview is read-only (version 0, not persisted) without attaching projects, creating requests, or running agents.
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
	endpoint        string
	tokenPath       string
	waveID          string
	file            string
	requestID       string
	decision        string
	expectedDigest  string
	comment         string
	format          string
	expectedVersion int64
	hasComment      bool
	hasVersion      bool
	jsonFlag        bool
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
	Wave      domain.Wave           `json:"wave"`
	Versions  []waveVersionResponse `json:"versions"`
	Decisions []domain.WaveDecision `json:"decisions"`
	Events    []domain.WaveEvent    `json:"events"`
	Admission waveAdmissionNotice   `json:"admission"`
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

func readWaveSpecFile(path string) (json.RawMessage, error) {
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
	if err != nil || len(data) > waveSpecMaxBytes || !utf8.Valid(data) || !json.Valid(data) {
		return nil, errors.New("invalid or oversized wave specification JSON")
	}
	return json.RawMessage(data), nil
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
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/waves/preview", "", waveClientTimeout, rawSpec, &preview)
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
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/waves", key, waveClientTimeout, rawSpec, &receipt)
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
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/waves/"+opts.waveID+"/versions", key, waveClientTimeout, payload, &version)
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

func buildReviseWavePayload(rawSpec json.RawMessage, expectedVersion int64) (json.RawMessage, error) {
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
	return json.RawMessage(buf.Bytes()), nil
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
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/waves", "", projectDefaultClientTimeout, nil, &list)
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

func runWavesShow(args []string, out, errOut io.Writer) int {
	var opts waveCLIOptions
	fs := newWavesFlagSet(
		"show",
		&opts,
		"Owner-only: read one wave with immutable version history, decisions, events, and admission status via GET /v1/waves/{id}.",
		true,
	)
	fs.StringVar(&opts.waveID, "wave", "", "wave UUID (required)")
	if help, msg := parseWavesFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return wavesFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.waveID) {
		return wavesFail(errOut, 2, "--wave must be a canonical UUID")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return wavesFail(errOut, 1, err.Error())
	}
	var view waveViewResponse
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/waves/"+opts.waveID, "", projectDefaultClientTimeout, nil, &view)
	if err != nil {
		return wavesFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validWaveViewReceipt(opts.waveID, view) {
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
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/waves/"+opts.waveID+"/decisions", key, waveClientTimeout, payload, &dec)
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

func validWaveViewReceipt(waveID string, view waveViewResponse) bool {
	if !validWaveSummary(view.Wave) ||
		view.Wave.ID != waveID ||
		!validWaveAdmissionNotice(view.Admission) ||
		view.Versions == nil ||
		view.Decisions == nil ||
		view.Events == nil {
		return false
	}
	for _, ver := range view.Versions {
		if !validWaveVersionReceipt(ver, true) || ver.WaveID != waveID {
			return false
		}
	}
	return true
}

func formatWaveAdmissionLines(notice waveAdmissionNotice) []string {
	return []string{
		fmt.Sprintf("Admission: status=%s started=%t", sanitizeOutcomeInline(notice.Status), notice.Started),
		"Approval warning: " + sanitizeOutcomeInline(notice.ApprovalWarning),
		"Admission status: " + sanitizeOutcomeInline(notice.StatusNotice),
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
		val := sanitizeOutcomeInline(entry.ref.Name)
		if entry.ref.Version != "" {
			val += "@" + sanitizeOutcomeInline(entry.ref.Version)
		}
		parts = append(parts, entry.role+"="+val)
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

func formatWaveProjectLines(p domain.WaveProjectSpec) []string {
	header := fmt.Sprintf("  - %s (name=%s, kind=%s, status=%s, review_mode=%s, review_required=%t, binding=%s",
		sanitizeOutcomeInline(p.Key),
		sanitizeOutcomeInline(p.Name),
		sanitizeOutcomeInline(string(p.Kind)),
		sanitizeOutcomeInline(string(p.Status)),
		sanitizeOutcomeInline(string(p.ReviewMode)),
		p.ReviewRequired,
		sanitizeOutcomeInline(p.BindingSource),
	)
	if p.ProjectID != "" {
		header += ", project_id=" + sanitizeOutcomeInline(p.ProjectID)
	}
	header += ")"
	lines := []string{header}
	repoLine := "    Root: " + sanitizeOutcomeInline(p.RootPath)
	if p.RepoCommonDir != "" {
		repoLine += " repo_common_dir=" + sanitizeOutcomeInline(p.RepoCommonDir)
	}
	if p.ObservedHead != "" {
		repoLine += " head=" + sanitizeOutcomeInline(p.ObservedHead)
	}
	if p.ObjectFormat != "" {
		repoLine += " format=" + sanitizeOutcomeInline(p.ObjectFormat)
	}
	if p.ConfigFingerprint != "" {
		repoLine += " config_fingerprint=" + sanitizeOutcomeInline(p.ConfigFingerprint)
	}
	lines = append(lines, repoLine)
	lines = append(lines,
		fmt.Sprintf("    Profiles: %s", formatWaveProfileSet(p.Profiles)),
		fmt.Sprintf("    Limits: project_max_concurrent=%d shared_repo_group_limit=%d", p.MaxConcurrentRequests, p.SharedRepoGroupLimit),
		fmt.Sprintf("    Delivery: scope=%s publish_branch=%t create_pull_request=%t merge_target_branch=%t release=%t",
			sanitizeOutcomeInline(p.DeliveryScope),
			p.DeliveryPermissions.PublishBranch,
			p.DeliveryPermissions.CreatePullRequest,
			p.DeliveryPermissions.MergeTargetBranch,
			p.DeliveryPermissions.Release,
		),
	)
	for _, b := range p.Blockers {
		lines = append(lines, fmt.Sprintf("    Blocker: %s: %s", sanitizeOutcomeInline(b.Code), sanitizeOutcomeInline(b.Message)))
	}
	return lines
}

func formatWaveItemLines(item domain.WaveWorkItem) []string {
	lines := []string{
		fmt.Sprintf("  - %s (project=%s, status=%s, reapproval=%s, review_required=%t)",
			sanitizeOutcomeInline(item.Key),
			sanitizeOutcomeInline(item.ProjectKey),
			sanitizeOutcomeInline(string(item.Status)),
			sanitizeOutcomeInline(string(item.ReapprovalState)),
			item.ReviewRequired,
		),
		"    Goal: " + sanitizeOutcomeInline(item.Goal),
	}
	if item.EpicKey != "" {
		lines = append(lines, "    Epic key: "+sanitizeOutcomeInline(item.EpicKey))
	}
	if item.ExpectedBaseRevision != "" {
		lines = append(lines, "    Expected base: "+sanitizeOutcomeInline(item.ExpectedBaseRevision))
	}
	if len(item.DependsOn) > 0 {
		lines = append(lines, "    Depends on: "+sanitizeOutcomeInline(strings.Join(item.DependsOn, ", ")))
	}
	for _, mc := range item.MergeConditions {
		revs := "none"
		if len(mc.RequiredRevisions) > 0 {
			revs = sanitizeOutcomeInline(strings.Join(mc.RequiredRevisions, ", "))
		}
		reqKeys := "none"
		if len(mc.RequiredItemKeys) > 0 {
			reqKeys = sanitizeOutcomeInline(strings.Join(mc.RequiredItemKeys, ", "))
		}
		lines = append(lines, fmt.Sprintf("    Merge condition: branch=%s required_revisions=%s required_item_keys=%s grants_merge_or_push=%t",
			sanitizeOutcomeInline(mc.TargetBranch),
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
		limitLine += " repo_common_dir=" + sanitizeOutcomeInline(item.Limits.RepoCommonDir)
	}
	lines = append(lines,
		fmt.Sprintf("    Permissions: scope=%s attach=%t merge=%t push=%t",
			sanitizeOutcomeInline(item.Permissions.DeliveryScope),
			item.Permissions.AllowsProjectAttach,
			item.Permissions.AllowsMerge,
			item.Permissions.AllowsPush,
		),
		limitLine,
	)
	for _, b := range item.Blockers {
		lines = append(lines, fmt.Sprintf("    Blocker: %s: %s", sanitizeOutcomeInline(b.Code), sanitizeOutcomeInline(b.Message)))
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
			sanitizeOutcomeInline(waveID),
			version,
			sanitizeOutcomeInline(digest),
		),
	}
}

func formatWaveVersionText(v waveVersionResponse, persisted bool) string {
	var lines []string
	if persisted {
		lines = append(lines, fmt.Sprintf("Wave: %s (version=%d)", sanitizeOutcomeInline(v.WaveID), v.Version))
	} else {
		lines = append(lines, "Wave preview (read-only, not persisted)")
	}
	lines = append(lines, "Title: "+sanitizeOutcomeInline(v.Title))
	if v.EpicKey != "" {
		lines = append(lines, "Epic key: "+sanitizeOutcomeInline(v.EpicKey))
	}
	lines = append(lines, "Digest: "+sanitizeOutcomeInline(v.Digest))
	lines = append(lines, formatWaveAdmissionLines(v.Admission)...)
	lines = appendWaveCompositionLines(lines, v)
	if persisted {
		lines = append(lines, formatWaveDecideHint(v.WaveID, v.Version, v.Digest)...)
	}
	return strings.Join(lines, "\n")
}

func formatWaveViewText(view waveViewResponse) string {
	latestDecision := "none"
	if view.Wave.LatestDecisionID != "" {
		latestDecision = fmt.Sprintf("%s on v%d", sanitizeOutcomeInline(string(view.Wave.LatestDecisionKind)), view.Wave.LatestDecisionVersion)
	}
	lines := []string{
		fmt.Sprintf("Wave: %s (current_version=%d, latest_decision=%s)",
			sanitizeOutcomeInline(view.Wave.ID),
			view.Wave.CurrentVersion,
			latestDecision,
		),
		"Title: " + sanitizeOutcomeInline(view.Wave.Title),
	}
	if view.Wave.EpicKey != "" {
		lines = append(lines, "Epic key: "+sanitizeOutcomeInline(view.Wave.EpicKey))
	}
	lines = append(lines, formatWaveAdmissionLines(view.Admission)...)
	lines = append(lines, fmt.Sprintf("History: versions=%d decisions=%d events=%d",
		len(view.Versions),
		len(view.Decisions),
		len(view.Events),
	))

	var current *waveVersionResponse
	for i := range view.Versions {
		if view.Versions[i].Version == view.Wave.CurrentVersion {
			current = &view.Versions[i]
			break
		}
	}
	if current == nil && len(view.Versions) > 0 {
		current = &view.Versions[len(view.Versions)-1]
	}
	if current != nil {
		lines = append(lines, fmt.Sprintf("Current version v%d digest: %s", current.Version, sanitizeOutcomeInline(current.Digest)))
		lines = appendWaveCompositionLines(lines, *current)
	}
	if len(view.Decisions) > 0 {
		lines = append(lines, "Decisions:")
		for _, d := range view.Decisions {
			entry := fmt.Sprintf("  - v%d %s digest=%s actor=%s",
				d.WaveVersion,
				sanitizeOutcomeInline(string(d.Decision)),
				sanitizeOutcomeInline(d.VersionDigest),
				sanitizeOutcomeInline(d.Actor),
			)
			if d.Comment != "" {
				entry += " comment=" + sanitizeOutcomeInline(d.Comment)
			}
			lines = append(lines, entry)
		}
	}
	if current != nil && view.Wave.LatestDecisionVersion < current.Version {
		lines = append(lines, formatWaveDecideHint(view.Wave.ID, current.Version, current.Digest)...)
	}
	return strings.Join(lines, "\n")
}
