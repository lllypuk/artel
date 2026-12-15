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
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	projectDefaultClientTimeout   = 10 * time.Second
	projectReadinessClientTimeout = 25 * time.Second
	projectResponseLimit          = 4 * 1024 * 1024
	projectDescriptionMaxBytes    = 16 * 1024
	projectNotReadyExitCode       = 3
	maxRootSymlinkHops            = 40
	maxRootPathComponents         = 1024
)

const projectsUsage = `Usage: artelctl projects <register|list|readiness|delivery-policy|delivery-grouping-policy> [flags]

Commands:
  register                  Register a local project via POST /v1/projects (--name, --root, [--review-mode coordinator|revmux], [--description], [--request-id])
  list                      List registered projects via GET /v1/projects without /v1/snapshot ([--name], [--root], [--include-archived])
  readiness                 Inspect non-executing local readiness via GET /v1/projects/{id}/readiness (--project UUID)
  delivery-policy           Inspect or update owner delivery boundary permissions via /v1/projects/{id}/delivery-policy (show|set)
  delivery-grouping-policy  Inspect or update owner PR grouping mode bounds via /v1/projects/{id}/delivery-grouping-policy (show|set)

Notes:
  - Owner-only: requires the private owner token (--token-file); agent grants are not accepted.
  - Output is machine-readable JSON on stdout (--json is accepted).
  - register creates the project record only; it does not prove Git, ACP, or revmux readiness.
  - list --root resolves existing symlinks when present and still matches registered paths after a local directory disappears.
  - readiness performs read-only local checks without launching adapters, models, or revmux.
  - Exit codes:
      0  Success (for readiness, only when ready=true; full JSON on stdout)
      1  Local API, network, credential, authorization, or invalid response error
      2  Invalid CLI arguments or options
      3  readiness only: project exists and returned valid JSON with ready=false (full JSON on stdout)

Run "artelctl projects COMMAND --help" for command flags.`

type projectCLIOptions struct {
	endpoint        string
	tokenPath       string
	name            string
	root            string
	description     string
	hasDescription  bool
	reviewMode      string
	requestID       string
	projectID       string
	includeArchived bool
}

type createProjectRequest struct {
	Name        string            `json:"name"`
	RootPath    string            `json:"root_path"`
	Description *string           `json:"description,omitempty"`
	ReviewMode  domain.ReviewMode `json:"review_mode"`
}

type projectListResponse struct {
	Items []app.ProjectSummary `json:"items"`
}

type projectAPIError struct {
	Status  int
	Code    string
	Message string
}

func (e *projectAPIError) Error() string {
	return fmt.Sprintf("API rejected operation (HTTP %d)", e.Status)
}

func projectsFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "projects", code, message)
}

func projectsCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return projectsFail(errOut, 2, projectsUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, projectsUsage)
	}
	switch sub {
	case "register":
		return runProjectsRegister(args[1:], out, errOut)
	case "list":
		return runProjectsList(args[1:], out, errOut)
	case "readiness":
		return runProjectsReadiness(args[1:], out, errOut)
	case "delivery-policy":
		return runProjectsDeliveryPolicy(args[1:], out, errOut)
	case "delivery-grouping-policy":
		return runProjectsDeliveryGroupingPolicy(args[1:], out, errOut)
	default:
		return projectsFail(errOut, 2, projectsUsage)
	}
}

func newProjectsFlagSet(sub string, opts *projectCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl projects "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "http://127.0.0.1:7331", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	_ = fs.Bool("json", false, "JSON output (always enabled)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl projects %s [flags]\n", sub)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseProjectsFlags(fs *flag.FlagSet, args []string, opts *projectCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "description" {
			opts.hasDescription = true
			return
		}
		if f.Name == "json" || f.Name == "include-archived" {
			return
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
	return false, ""
}

func loadOwnerProjectToken(tokenPath string) (string, error) {
	paths, err := local.Resolve("", tokenPath)
	if err != nil {
		return "", errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return "", errors.New("owner credential unavailable or unsafe")
	}
	return token, nil
}

func runProjectsRegister(args []string, out, errOut io.Writer) int {
	opts := projectCLIOptions{reviewMode: string(domain.ReviewModeCoordinator)}
	fs := newProjectsFlagSet(
		"register",
		&opts,
		"Owner-only: register a local project via POST /v1/projects and print its JSON receipt.\nRegistration does not verify Git, ACP profiles, or revmux readiness; run 'artelctl projects readiness --project <UUID>' afterwards.",
	)
	fs.StringVar(&opts.name, "name", "", "project name, 1..120 UTF-8 characters (required)")
	fs.StringVar(&opts.root, "root", "", "existing absolute local directory path (required)")
	fs.StringVar(&opts.description, "description", "", "optional project description (up to 16 KiB UTF-8)")
	fs.StringVar(&opts.reviewMode, "review-mode", string(domain.ReviewModeCoordinator), "autonomous request review mode (coordinator|revmux)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	key, err := validateProjectRegisterOptions(opts)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	payload := createProjectRequest{
		Name:       opts.name,
		RootPath:   opts.root,
		ReviewMode: domain.ReviewMode(opts.reviewMode),
	}
	if opts.hasDescription {
		desc := opts.description
		payload.Description = &desc
	}
	var receipt domain.Project
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/projects", key, projectDefaultClientTimeout, payload, &receipt)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validProjectReceipt(receipt) {
		return projectsFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "projects", strings.TrimSpace(string(raw)), receipt.ID, key)
}

func validateProjectRegisterOptions(opts projectCLIOptions) (string, error) {
	if opts.name == "" {
		return "", errors.New("--name is required")
	}
	if strings.ContainsRune(opts.name, 0) || domain.ValidateText(opts.name, 1, 120) != nil {
		return "", errors.New("--name must be 1 to 120 valid UTF-8 characters")
	}
	if opts.root == "" {
		return "", errors.New("--root is required")
	}
	if !validProjectPathArg(opts.root) {
		return "", errors.New("--root must be a valid UTF-8 path")
	}
	if !filepath.IsAbs(opts.root) {
		return "", errors.New("--root must be an absolute path")
	}
	if opts.hasDescription && (!utf8.ValidString(opts.description) || len(opts.description) > projectDescriptionMaxBytes || strings.ContainsRune(opts.description, 0)) {
		return "", errors.New("--description must be valid UTF-8 within 16 KiB")
	}
	if !domain.ValidReviewMode(domain.ReviewMode(opts.reviewMode)) {
		return "", errors.New("invalid --review-mode (expected coordinator or revmux)")
	}
	return resultKey(opts.requestID)
}

func runProjectsList(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	fs := newProjectsFlagSet(
		"list",
		&opts,
		"Owner-only: list registered projects via GET /v1/projects (without loading /v1/snapshot) to find a project ID.\nBy default excludes archived projects unless --include-archived is set; --root matches even after a local directory disappears.",
	)
	fs.StringVar(&opts.name, "name", "", "exact project name filter")
	fs.StringVar(&opts.root, "root", "", "local project root path filter")
	fs.BoolVar(&opts.includeArchived, "include-archived", false, "include archived projects")
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if opts.name != "" && (!utf8.ValidString(opts.name) || strings.ContainsRune(opts.name, 0)) {
		return projectsFail(errOut, 2, "invalid --name filter")
	}
	if opts.root != "" && !validProjectPathArg(opts.root) {
		return projectsFail(errOut, 2, "invalid --root filter")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var list projectListResponse
	if _, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects", "", projectDefaultClientTimeout, nil, &list); err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validProjectList(list) {
		return projectsFail(errOut, 1, "invalid API response")
	}
	filtered := filterProjectSummaries(list.Items, opts)
	encoded, err := json.Marshal(projectListResponse{Items: filtered})
	if err != nil {
		return projectsFail(errOut, 1, "unable to encode response")
	}
	return printOutput(out, string(encoded))
}

func runProjectsReadiness(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	fs := newProjectsFlagSet(
		"readiness",
		&opts,
		"Owner-only: inspect read-only local readiness via GET /v1/projects/{id}/readiness without launching adapters, models, or revmux.\nExit codes: 0 when ready=true, 3 when ready=false (both write full JSON to stdout), 1 on API/auth/transport error, 2 on invalid arguments.",
	)
	fs.StringVar(&opts.projectID, "project", "", "project UUID (required)")
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if opts.projectID == "" {
		return projectsFail(errOut, 2, "--project is required")
	}
	if !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "valid --project UUID required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var report app.ProjectReadinessReport
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+opts.projectID+"/readiness", "", projectReadinessClientTimeout, nil, &report)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", true))
	}
	if !validProjectReadinessReport(opts.projectID, report) {
		return projectsFail(errOut, 1, "invalid API response")
	}
	if printOutput(out, strings.TrimSpace(string(raw))) != 0 {
		return 1
	}
	if !report.Ready {
		return projectNotReadyExitCode
	}
	return 0
}

func doProjectRequest(endpoint, token, method, path, key string, timeout time.Duration, body, out any) ([]byte, error) {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, errors.New("unable to encode request")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	req, err := http.NewRequestWithContext(ctx, method, endpoint+path, reader)
	if err != nil {
		return nil, errors.New("local API unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	response, err := client.Do(req)
	if err != nil {
		if key != "" {
			return nil, fmt.Errorf("local API unavailable; outcome unknown; retry with --request-id %s", key)
		}
		return nil, errors.New("local API unavailable")
	}
	defer func() { _ = response.Body.Close() }()
	return decodeProjectResponse(response, method, key, out)
}

func decodeProjectResponse(response *http.Response, method, key string, out any) ([]byte, error) {
	if method == http.MethodPost && key != "" && response.StatusCode >= 500 && response.StatusCode <= 599 {
		return nil, fmt.Errorf("API server error; outcome unknown; retry with --request-id %s", key)
	}
	validStatus := response.StatusCode == http.StatusOK || (method == http.MethodPost && response.StatusCode == http.StatusCreated)
	invalidResponse := func() error {
		if key != "" && validStatus {
			return fmt.Errorf("invalid API response; outcome unknown; retry with --request-id %s", key)
		}
		return errors.New("invalid API response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, projectResponseLimit+1))
	if err != nil || len(data) > projectResponseLimit {
		return nil, invalidResponse()
	}
	if !validStatus {
		return nil, decodeProjectAPIError(response.StatusCode, data)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, invalidResponse()
	}
	return data, nil
}

func decodeProjectAPIError(status int, data []byte) error {
	var parsed domain.Error
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(new(any)) != io.EOF {
		return &projectAPIError{Status: status}
	}
	return &projectAPIError{
		Status:  status,
		Code:    parsed.Code,
		Message: parsed.Message,
	}
}

func formatProjectError(err error, retryKey string, isReadiness bool) string {
	var apiErr *projectAPIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		return "owner credential rejected (HTTP 401)"
	case http.StatusNotFound:
		if isReadiness {
			return "project not found (HTTP 404)"
		}
	case http.StatusGatewayTimeout:
		if isReadiness {
			return "readiness check timed out (HTTP 504)"
		}
	}
	if retryKey != "" && apiErr.Status >= 500 && apiErr.Status <= 599 {
		return "API server error; outcome unknown; retry with --request-id " + retryKey
	}
	if isSafeProjectErrorCode(apiErr.Code) && isSafeProjectErrorMessage(apiErr.Message) {
		return fmt.Sprintf("API rejected operation (%s: %s; HTTP %d)", apiErr.Code, apiErr.Message, apiErr.Status)
	}
	return fmt.Sprintf("API rejected operation (HTTP %d)", apiErr.Status)
}

func isSafeProjectErrorCode(code string) bool {
	if len(code) == 0 || len(code) > 64 {
		return false
	}
	for i := range len(code) {
		c := code[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func isSafeProjectErrorMessage(msg string) bool {
	if len(msg) == 0 || len(msg) > 200 || !utf8.ValidString(msg) {
		return false
	}
	for i := range len(msg) {
		c := msg[i]
		if c < 0x20 || c == 0x7f || c == '/' || c == '\\' {
			return false
		}
	}
	return true
}

func validProjectPathArg(s string) bool {
	if s == "" || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return false
	}
	return strings.TrimSpace(s) != ""
}

func filterProjectSummaries(items []app.ProjectSummary, opts projectCLIOptions) []app.ProjectSummary {
	var root string
	if opts.root != "" {
		var ok bool
		root, ok = resolveProjectRoot(opts.root)
		if !ok {
			return []app.ProjectSummary{}
		}
	}
	filtered := make([]app.ProjectSummary, 0, len(items))
	for _, item := range items {
		if !opts.includeArchived && item.Archived {
			continue
		}
		if opts.name != "" && item.Name != opts.name {
			continue
		}
		if root != "" && root != item.RootPath {
			continue
		}
		filtered = append(filtered, item)
	}
	return filtered
}

func resolveProjectRoot(p string) (string, bool) {
	if !filepath.IsAbs(p) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		// Abs and Join would collapse ".." before resolving preceding symlinks.
		p = cwd + string(filepath.Separator) + p
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err == nil {
		return resolved, true
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false
	}
	return resolveDanglingSymlinks(p)
}

func resolveDanglingSymlinks(absPath string) (string, bool) {
	cur := filepath.VolumeName(absPath) + string(filepath.Separator)
	remaining := splitPathComponents(strings.TrimPrefix(absPath, cur))
	seen := make(map[string]struct{})
	hops := 0

	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		stateKey := next + "\x00" + strings.Join(remaining, string(filepath.Separator))
		if _, dup := seen[stateKey]; dup || hops >= maxRootSymlinkHops {
			return "", false
		}
		seen[stateKey] = struct{}{}
		hops++
		target, err := os.Readlink(next)
		if err != nil || target == "" {
			return "", false
		}
		var targetParts []string
		if filepath.IsAbs(target) {
			cur = filepath.VolumeName(target) + string(filepath.Separator)
			targetParts = splitPathComponents(strings.TrimPrefix(target, cur))
		} else {
			targetParts = splitPathComponents(target)
		}
		if len(targetParts)+len(remaining) > maxRootPathComponents {
			return "", false
		}
		remaining = append(targetParts, remaining...)
	}
	return filepath.Clean(cur), true
}

func splitPathComponents(rel string) []string {
	if rel == "" {
		return nil
	}
	return strings.Split(rel, string(filepath.Separator))
}

func validProjectReceipt(p domain.Project) bool {
	return validCanonicalID(p.ID) &&
		p.Name != "" &&
		p.RootPath != "" &&
		p.Version >= 1 &&
		(p.ReviewMode == "" || domain.ValidReviewMode(p.ReviewMode))
}

func validProjectSummary(p app.ProjectSummary) bool {
	return validCanonicalID(p.ID) &&
		p.Name != "" &&
		p.RootPath != "" &&
		domain.ValidReviewMode(p.ReviewMode) &&
		p.Version >= 1
}

func validProjectList(list projectListResponse) bool {
	if list.Items == nil {
		return false
	}
	for _, item := range list.Items {
		if !validProjectSummary(item) {
			return false
		}
	}
	return true
}

func validCheckStatus(s app.CheckStatus) bool {
	switch s {
	case app.CheckPass, app.CheckFail, app.CheckNotChecked, app.CheckNotRequired:
		return true
	default:
		return false
	}
}

func validProjectReadinessReport(expectedID string, report app.ProjectReadinessReport) bool {
	if report.Project.ID != expectedID || !validProjectSummary(report.Project) {
		return false
	}
	if !domain.ValidReviewMode(report.Configured.ReviewMode) {
		return false
	}
	if !validProjectReadinessChecks(report.Checks) {
		return false
	}
	if report.Unverified == nil {
		return false
	}
	return report.DeliveryBoundary.Scope == "local_verified_git_revision" &&
		report.DeliveryBoundary.WorktreeBranchPrefix == "artel/request/" &&
		report.DeliveryBoundary.Allowed != nil &&
		report.DeliveryBoundary.Disallowed != nil
}

func validProjectReadinessChecks(checks app.ProjectReadinessChecks) bool {
	return validCheckStatus(checks.Project.Status) && checks.Project.Issues != nil &&
		validCheckStatus(checks.Workspace.Status) && checks.Workspace.Issues != nil &&
		validCheckStatus(checks.ACP.Status) && checks.ACP.Issues != nil &&
		validCheckStatus(checks.ACP.Artelctl.Status) && checks.ACP.Artelctl.Issues != nil &&
		validCheckStatus(checks.ACP.Coordinator.Status) && checks.ACP.Coordinator.Issues != nil &&
		validCheckStatus(checks.ACP.Developer.Status) && checks.ACP.Developer.Issues != nil &&
		validCheckStatus(checks.Review.Status) && checks.Review.Issues != nil &&
		domain.ValidReviewMode(checks.Review.Mode)
}
