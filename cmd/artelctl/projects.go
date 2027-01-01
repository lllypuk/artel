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
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	projectDefaultClientTimeout   = 10 * time.Second
	projectReadinessClientTimeout = 25 * time.Second
	projectSmokeClientTimeout     = 70 * time.Second
	projectCleanupClientTimeout   = app.WorkspaceTimeout + 10*time.Second
	projectResponseLimit          = 4 * 1024 * 1024
	projectDescriptionMaxBytes    = 16 * 1024
	projectNotReadyExitCode       = 3
	maxRootSymlinkHops            = 40
	maxRootPathComponents         = 1024
)

const projectsUsage = `Usage: artelctl projects <register|attach|update-binding|profiles|list|readiness|preflight|smoke|worktrees|delivery-policy> [flags]

Commands:
  register                  Register a local project via POST /v1/projects (--name, --root, [--review-mode coordinator|revmux], [--description], [--request-id])
  attach                    Atomically register or bind a project to trusted ACP profiles live via POST /v1/projects/attach (--coordinator, --developer, [--project UUID | --name --root], [--review], [--expected-head], [--request-id])
  update-binding            Atomically update an existing durable project's ACP profiles and optional review_mode live via PATCH /v1/projects/{id}/binding (--project UUID, --expected-binding-version N, ...)
  profiles                  List privacy-safe trusted named ACP profiles loaded in arteld via GET /v1/acp/profiles
  list                      List registered projects via GET /v1/projects without /v1/snapshot ([--name], [--root], [--include-archived])
  readiness                 Inspect non-executing local readiness via GET /v1/projects/{id}/readiness (--project UUID)
  preflight                 Inspect non-executing executor and verifier dependency preflight via GET /v1/projects/{id}/preflight (--project UUID, [--check PROFILE]...)
  smoke                     Run an explicit opt-in live adapter smoke turn via POST /v1/projects/{id}/smoke (--project UUID, [--role developer|coordinator], [--request-id UUID])
  worktrees                 Preview or execute confirmed merged worktree cleanup (cleanup-preview|cleanup)
  delivery-policy           Inspect or update owner delivery boundary permissions via /v1/projects/{id}/delivery-policy (show|set)

Notes:
  - Owner-only: requires the private owner token (--token-file); agent grants are not accepted.
  - Output is machine-readable JSON on stdout (--json is accepted).
  - register creates the project record only; it does not prove Git, ACP, or revmux readiness.
  - attach verifies local Git identity, HEAD, protected paths, and non-executing readiness before committing and refreshing arteld without restart.
  - profiles returns only safe metadata (never commands, executable paths, private HOMEs, or secrets).
  - list --root resolves existing symlinks when present and still matches registered paths after a local directory disappears.
  - readiness performs read-only local checks without launching adapters, models, or revmux.
  - Exit codes:
      0  Success (for readiness, only when ready=true; full JSON on stdout)
      1  Local API, network, credential, authorization, or invalid response error
      2  Invalid CLI arguments or options
      3  readiness only: project exists and returned valid JSON with ready=false (full JSON on stdout)

Run "artelctl projects COMMAND --help" for command flags.`

type projectCLIOptions struct {
	endpoint                  string
	tokenPath                 string
	name                      string
	root                      string
	description               string
	hasDescription            bool
	reviewMode                string
	workspaceMode             string
	hasReviewMode             bool
	upgradeReviewMode         bool
	requestID                 string
	projectID                 string
	expectedProjectVersion    int64
	hasExpectedProjectVersion bool
	expectedBindingVersion    int64
	hasExpectedBindingVersion bool
	includeArchived           bool
	expectedHead              string
	expectedRepoCommonDir     string
	expectedObjectFormat      string
	coordinator               string
	coordinatorVersion        string
	clearCoordinator          bool
	developer                 string
	developerVersion          string
	review                    string
	reviewVersion             string
	clearReview               bool
	research                  string
	researchVersion           string
	clearResearch             bool
	deliveryChecks            string
	deliveryChecksVersion     string
	clearDeliveryChecks       bool
	maxConcurrent             int
	hasMaxConcurrent          bool
	replayOnly                bool
}

type createProjectRequest struct {
	Name          string            `json:"name"`
	RootPath      string            `json:"root_path"`
	Description   *string           `json:"description,omitempty"`
	ReviewMode    domain.ReviewMode `json:"review_mode"`
	WorkspaceMode string            `json:"workspace_mode,omitempty"`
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
	case "attach":
		return runProjectsAttach(args[1:], out, errOut)
	case "update-binding":
		return runProjectsUpdateBinding(args[1:], out, errOut)
	case "profiles":
		return runProjectsProfiles(args[1:], out, errOut)
	case "list":
		return runProjectsList(args[1:], out, errOut)
	case "readiness":
		return runProjectsReadiness(args[1:], out, errOut)
	case "preflight":
		return runProjectsPreflight(args[1:], out, errOut)
	case "smoke":
		return runProjectsSmoke(args[1:], out, errOut)
	case "worktrees":
		return runProjectsWorktrees(args[1:], out, errOut)
	case "delivery-policy":
		return runProjectsDeliveryPolicy(args[1:], out, errOut)
	default:
		return projectsFail(errOut, 2, projectsUsage)
	}
}

func newProjectsFlagSet(sub string, opts *projectCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl projects "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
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

func isBoolOrOptionalProjectFlag(name string) bool {
	switch name {
	case "json", "include-archived", "confirm", "check", "request", "upgrade-review-mode",
		"clear-coordinator", "clear-review", "clear-research", "clear-delivery-checks", "replay-only":
		return true
	default:
		return false
	}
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
		switch f.Name {
		case "description":
			opts.hasDescription = true
			return
		case "review-mode":
			opts.hasReviewMode = true
			return
		case "expected-project-version":
			opts.hasExpectedProjectVersion = true
		case "expected-binding-version":
			opts.hasExpectedBindingVersion = true
		case "max-concurrent":
			opts.hasMaxConcurrent = true
		}
		if isBoolOrOptionalProjectFlag(f.Name) {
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
	fs.StringVar(&opts.workspaceMode, "workspace-mode", domain.ProjectWorkspaceModeGit, "project workspace mode (git|none)")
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
		Name:          opts.name,
		RootPath:      opts.root,
		ReviewMode:    domain.ReviewMode(opts.reviewMode),
		WorkspaceMode: opts.workspaceMode,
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
	if !domain.ValidProjectWorkspaceMode(opts.workspaceMode) {
		return "", errors.New("invalid --workspace-mode (expected git or none)")
	}
	if domain.NormalizeProjectWorkspaceMode(opts.workspaceMode) == domain.ProjectWorkspaceModeNone && domain.ReviewMode(opts.reviewMode) == domain.ReviewModeRevmux {
		return "", errors.New("--review-mode=revmux is not supported with --workspace-mode=none")
	}
	return resultKey(opts.requestID)
}

func runProjectsProfiles(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	fs := newProjectsFlagSet(
		"profiles",
		&opts,
		"Owner-only: list privacy-safe metadata for trusted named ACP profiles loaded in arteld via GET /v1/acp/profiles.",
	)
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var catalog app.ACPProfileCatalogResponse
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/acp/profiles", "", projectDefaultClientTimeout, nil, &catalog)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", false))
	}
	if !validACPProfileCatalog(catalog) {
		return projectsFail(errOut, 1, "invalid API response")
	}
	return printOutput(out, strings.TrimSpace(string(raw)))
}

func runProjectsAttach(args []string, out, errOut io.Writer) int {
	opts := projectCLIOptions{maxConcurrent: 1}
	fs := newProjectsFlagSet(
		"attach",
		&opts,
		"Owner-only: validate local Git identity, HEAD, protected paths, and non-executing readiness, atomically register/bind the project to trusted named ACP profiles via POST /v1/projects/attach, and activate it live without restarting arteld.",
	)
	fs.StringVar(&opts.projectID, "project", "", "existing unbound project UUID (mutually exclusive with --name and --description)")
	fs.Int64Var(&opts.expectedProjectVersion, "expected-project-version", 0, "optional expected positive project version when attaching an existing --project")
	fs.StringVar(&opts.name, "name", "", "project name, 1..120 UTF-8 characters (required when --project is omitted)")
	fs.StringVar(&opts.root, "root", "", "canonical absolute local directory path (required when --project is omitted; verified when --project is set)")
	fs.StringVar(&opts.description, "description", "", "optional project description for new project (up to 16 KiB UTF-8)")
	fs.StringVar(&opts.reviewMode, "review-mode", "", "autonomous request review mode (coordinator|revmux)")
	fs.BoolVar(&opts.upgradeReviewMode, "upgrade-review-mode", false, "atomically upgrade an existing unbound coordinator project to review-mode revmux")
	fs.StringVar(&opts.expectedHead, "expected-head", "", "optional expected 40- or 64-hex Git HEAD revision")
	fs.StringVar(&opts.expectedRepoCommonDir, "expected-repo-common-dir", "", "optional expected canonical Git common directory")
	fs.StringVar(&opts.expectedObjectFormat, "expected-object-format", "", "optional expected Git object format (sha1|sha256)")
	fs.StringVar(&opts.coordinator, "coordinator", "", "optional trusted named coordinator profile (omit for direct-only projects)")
	fs.StringVar(&opts.coordinatorVersion, "coordinator-version", "", "optional expected 64-hex coordinator profile version")
	fs.StringVar(&opts.developer, "developer", "", "trusted named developer profile (required)")
	fs.StringVar(&opts.developerVersion, "developer-version", "", "optional expected 64-hex developer profile version")
	fs.StringVar(&opts.review, "review", "", "optional trusted named review profile (required when review-mode is revmux)")
	fs.StringVar(&opts.reviewVersion, "review-version", "", "optional expected 64-hex review profile version")
	fs.StringVar(&opts.research, "research", "", "optional trusted named research profile")
	fs.StringVar(&opts.researchVersion, "research-version", "", "optional expected 64-hex research profile version")
	fs.StringVar(&opts.deliveryChecks, "delivery-checks", "", "optional trusted named delivery checks profile")
	fs.StringVar(&opts.deliveryChecksVersion, "delivery-checks-version", "", "optional expected 64-hex delivery checks profile version")
	fs.IntVar(&opts.maxConcurrent, "max-concurrent", 1, "per-project ACP concurrency limit (1..8)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	payload, key, err := buildAttachProjectCLIRequest(opts)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	var receipt domain.ProjectAttachmentReceipt
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/projects/attach", key, projectReadinessClientTimeout, payload, &receipt)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validProjectAttachmentReceipt(receipt) {
		return projectsFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "projects", strings.TrimSpace(string(raw)), receipt.Project.ID, key)
}

func runProjectsUpdateBinding(args []string, out, errOut io.Writer) int {
	opts := projectCLIOptions{}
	fs := newProjectsFlagSet(
		"update-binding",
		&opts,
		"Owner-only: atomically update an existing durable project's ACP profiles and optional review_mode via PATCH /v1/projects/{id}/binding without restarting arteld.",
	)
	fs.StringVar(&opts.projectID, "project", "", "existing durable-bound project UUID (required)")
	fs.Int64Var(&opts.expectedBindingVersion, "expected-binding-version", 0, "expected current durable ACP binding version (required, >= 1)")
	fs.Int64Var(&opts.expectedProjectVersion, "expected-project-version", 0, "expected project version (required when setting --review-mode)")
	fs.StringVar(&opts.reviewMode, "review-mode", "", "updated project review mode (coordinator|revmux)")
	fs.StringVar(&opts.expectedHead, "expected-head", "", "optional expected 40- or 64-hex Git HEAD revision")
	fs.StringVar(&opts.expectedRepoCommonDir, "expected-repo-common-dir", "", "optional expected canonical Git common directory")
	fs.StringVar(&opts.expectedObjectFormat, "expected-object-format", "", "optional expected Git object format (sha1|sha256)")
	fs.StringVar(&opts.coordinator, "coordinator", "", "trusted named coordinator profile")
	fs.StringVar(&opts.coordinatorVersion, "coordinator-version", "", "optional expected 64-hex coordinator profile version")
	fs.BoolVar(&opts.clearCoordinator, "clear-coordinator", false, "remove coordinator profile (direct-only mode)")
	fs.StringVar(&opts.developer, "developer", "", "trusted named developer profile")
	fs.StringVar(&opts.developerVersion, "developer-version", "", "optional expected 64-hex developer profile version")
	fs.StringVar(&opts.review, "review", "", "trusted named review profile")
	fs.StringVar(&opts.reviewVersion, "review-version", "", "optional expected 64-hex review profile version")
	fs.BoolVar(&opts.clearReview, "clear-review", false, "remove review profile (requires review_mode=coordinator)")
	fs.StringVar(&opts.research, "research", "", "trusted named research profile")
	fs.StringVar(&opts.researchVersion, "research-version", "", "optional expected 64-hex research profile version")
	fs.BoolVar(&opts.clearResearch, "clear-research", false, "remove research profile")
	fs.StringVar(&opts.deliveryChecks, "delivery-checks", "", "trusted named delivery checks profile")
	fs.StringVar(&opts.deliveryChecksVersion, "delivery-checks-version", "", "optional expected 64-hex delivery checks profile version")
	fs.BoolVar(&opts.clearDeliveryChecks, "clear-delivery-checks", false, "remove delivery checks profile")
	fs.IntVar(&opts.maxConcurrent, "max-concurrent", 0, "per-project ACP concurrency limit (1..8)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe retry")
	fs.BoolVar(&opts.replayOnly, "replay-only", false, "verify an existing committed binding update without mutating state")
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	payload, key, err := buildUpdateBindingCLIRequest(opts)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	endpointPath := "/v1/projects/" + opts.projectID + "/binding"
	if opts.replayOnly {
		endpointPath += "?replay_only=true"
	}
	var receipt domain.ProjectBindingUpdateReceipt
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPatch, endpointPath, key, projectReadinessClientTimeout, payload, &receipt)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, false))
	}
	if !validProjectBindingUpdateReceipt(receipt) {
		return projectsFail(errOut, 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "projects", strings.TrimSpace(string(raw)), receipt.Project.ID, key)
}

func buildUpdateBindingCLIRequest(opts projectCLIOptions) (app.UpdateProjectBindingRequest, string, error) {
	if !validCanonicalID(opts.projectID) {
		return app.UpdateProjectBindingRequest{}, "", errors.New("valid --project UUID required")
	}
	if !opts.hasExpectedBindingVersion || opts.expectedBindingVersion < 1 {
		return app.UpdateProjectBindingRequest{}, "", errors.New("--expected-binding-version must be a positive integer")
	}
	if opts.hasExpectedProjectVersion && opts.expectedProjectVersion < 1 {
		return app.UpdateProjectBindingRequest{}, "", errors.New("--expected-project-version must be a positive integer")
	}
	if opts.hasReviewMode {
		if !domain.ValidReviewMode(domain.ReviewMode(opts.reviewMode)) {
			return app.UpdateProjectBindingRequest{}, "", errors.New("invalid --review-mode (expected coordinator or revmux)")
		}
		if !opts.hasExpectedProjectVersion || opts.expectedProjectVersion < 1 {
			return app.UpdateProjectBindingRequest{}, "", errors.New("--expected-project-version is required with --review-mode")
		}
	}
	if err := validateUpdateBindingCLIExpectations(opts); err != nil {
		return app.UpdateProjectBindingRequest{}, "", err
	}
	req := app.UpdateProjectBindingRequest{
		ExpectedBindingVersion: opts.expectedBindingVersion,
		ExpectedProjectVersion: opts.expectedProjectVersion,
		ExpectedHead:           opts.expectedHead,
		ExpectedRepoCommonDir:  opts.expectedRepoCommonDir,
		ExpectedObjectFormat:   opts.expectedObjectFormat,
		ClearCoordinator:       opts.clearCoordinator,
		ClearReview:            opts.clearReview,
		ClearResearch:          opts.clearResearch,
		ClearDeliveryChecks:    opts.clearDeliveryChecks,
	}
	if opts.hasReviewMode {
		mode := domain.ReviewMode(opts.reviewMode)
		req.ReviewMode = &mode
	}
	if opts.hasMaxConcurrent {
		v := opts.maxConcurrent
		req.MaxConcurrentRequests = &v
	}
	if err := populateUpdateBindingCLIProfiles(opts, &req); err != nil {
		return app.UpdateProjectBindingRequest{}, "", err
	}
	if !hasUpdateBindingCLIChange(req) {
		return app.UpdateProjectBindingRequest{}, "", errors.New("at least one profile, --review-mode, or --max-concurrent update is required")
	}
	if opts.replayOnly && opts.requestID == "" {
		return app.UpdateProjectBindingRequest{}, "", errors.New("--replay-only requires --request-id")
	}
	key, err := resultKey(opts.requestID)
	if err != nil {
		return app.UpdateProjectBindingRequest{}, "", err
	}
	return req, key, nil
}

func validateUpdateBindingCLIExpectations(opts projectCLIOptions) error {
	if opts.expectedHead != "" && !domain.ValidGitRevision(opts.expectedHead) {
		return errors.New("--expected-head must be a 40- or 64-character lowercase hex revision")
	}
	if opts.expectedRepoCommonDir != "" && (!validProjectPathArg(opts.expectedRepoCommonDir) || !filepath.IsAbs(opts.expectedRepoCommonDir) || filepath.Clean(opts.expectedRepoCommonDir) != opts.expectedRepoCommonDir) {
		return errors.New("--expected-repo-common-dir must be a clean absolute path")
	}
	if opts.expectedObjectFormat != "" && opts.expectedObjectFormat != "sha1" && opts.expectedObjectFormat != "sha256" {
		return errors.New("--expected-object-format must be sha1 or sha256")
	}
	if opts.hasMaxConcurrent && (opts.maxConcurrent < 1 || opts.maxConcurrent > domain.MaxProjectConcurrentRequests) {
		return errors.New("--max-concurrent must be between 1 and 8")
	}
	return nil
}

func populateUpdateBindingCLIProfiles(opts projectCLIOptions, req *app.UpdateProjectBindingRequest) error {
	coord, err := parseAttachProfileFlag(opts.coordinator, opts.coordinatorVersion, "coordinator", false)
	if err != nil {
		return err
	}
	dev, err := parseAttachProfileFlag(opts.developer, opts.developerVersion, "developer", false)
	if err != nil {
		return err
	}
	rev, err := parseAttachProfileFlag(opts.review, opts.reviewVersion, "review", false)
	if err != nil {
		return err
	}
	res, err := parseAttachProfileFlag(opts.research, opts.researchVersion, "research", false)
	if err != nil {
		return err
	}
	chk, err := parseAttachProfileFlag(opts.deliveryChecks, opts.deliveryChecksVersion, "delivery-checks", false)
	if err != nil {
		return err
	}
	if coord != nil && opts.clearCoordinator {
		return errors.New("--coordinator and --clear-coordinator are mutually exclusive")
	}
	if rev != nil && opts.clearReview {
		return errors.New("--review and --clear-review are mutually exclusive")
	}
	if res != nil && opts.clearResearch {
		return errors.New("--research and --clear-research are mutually exclusive")
	}
	if chk != nil && opts.clearDeliveryChecks {
		return errors.New("--delivery-checks and --clear-delivery-checks are mutually exclusive")
	}
	req.Coordinator = coord
	req.Developer = dev
	req.Review = rev
	req.Research = res
	req.DeliveryChecks = chk
	return nil
}

func hasUpdateBindingCLIChange(req app.UpdateProjectBindingRequest) bool {
	return req.ReviewMode != nil ||
		req.Coordinator != nil || req.ClearCoordinator ||
		req.Developer != nil ||
		req.Review != nil || req.ClearReview ||
		req.Research != nil || req.ClearResearch ||
		req.DeliveryChecks != nil || req.ClearDeliveryChecks ||
		req.MaxConcurrentRequests != nil
}

func buildAttachProjectCLIRequest(opts projectCLIOptions) (app.AttachProjectRequest, string, error) {
	if err := validateAttachTargetCLIOptions(opts); err != nil {
		return app.AttachProjectRequest{}, "", err
	}
	if err := validateAttachExpectationCLIOptions(opts); err != nil {
		return app.AttachProjectRequest{}, "", err
	}
	req := app.AttachProjectRequest{
		ProjectID:              opts.projectID,
		Name:                   opts.name,
		RootPath:               opts.root,
		ExpectedProjectVersion: opts.expectedProjectVersion,
		ExpectedHead:           opts.expectedHead,
		ExpectedRepoCommonDir:  opts.expectedRepoCommonDir,
		ExpectedObjectFormat:   opts.expectedObjectFormat,
		MaxConcurrentRequests:  opts.maxConcurrent,
	}
	if opts.hasDescription {
		desc := opts.description
		req.Description = &desc
	}
	if opts.hasReviewMode {
		mode := domain.ReviewMode(opts.reviewMode)
		req.ReviewMode = &mode
	}
	req.UpgradeReviewMode = opts.upgradeReviewMode
	if err := populateAttachProfileCLIOptions(opts, &req); err != nil {
		return app.AttachProjectRequest{}, "", err
	}
	key, err := resultKey(opts.requestID)
	if err != nil {
		return app.AttachProjectRequest{}, "", err
	}
	return req, key, nil
}

func validateAttachExistingProjectOptions(opts projectCLIOptions) error {
	if !validCanonicalID(opts.projectID) {
		return errors.New("valid --project UUID required")
	}
	if opts.name != "" || opts.hasDescription {
		return errors.New("--name and --description cannot be used with --project")
	}
	if opts.hasExpectedProjectVersion && opts.expectedProjectVersion < 1 {
		return errors.New("--expected-project-version must be a positive integer")
	}
	if opts.root != "" && (!validProjectPathArg(opts.root) || !filepath.IsAbs(opts.root) || filepath.Clean(opts.root) != opts.root) {
		return errors.New("--root must be a clean absolute path")
	}
	return nil
}

func validateAttachTargetCLIOptions(opts projectCLIOptions) error {
	if opts.projectID != "" {
		return validateAttachExistingProjectOptions(opts)
	}
	if opts.hasExpectedProjectVersion {
		return errors.New("--expected-project-version requires --project")
	}
	if opts.name == "" {
		return errors.New("--name is required when --project is omitted")
	}
	if strings.ContainsRune(opts.name, 0) || domain.ValidateText(opts.name, 1, 120) != nil {
		return errors.New("--name must be 1 to 120 valid UTF-8 characters")
	}
	if opts.root == "" || !validProjectPathArg(opts.root) || !filepath.IsAbs(opts.root) || filepath.Clean(opts.root) != opts.root {
		return errors.New("--root must be a clean absolute path")
	}
	if opts.hasDescription && (!utf8.ValidString(opts.description) || len(opts.description) > projectDescriptionMaxBytes || strings.ContainsRune(opts.description, 0)) {
		return errors.New("--description must be valid UTF-8 within 16 KiB")
	}
	return nil
}

func validateAttachUpgradeReviewModeOptions(opts projectCLIOptions) error {
	if !opts.upgradeReviewMode {
		return nil
	}
	if opts.projectID == "" {
		return errors.New("--upgrade-review-mode requires --project")
	}
	if !opts.hasExpectedProjectVersion || opts.expectedProjectVersion < 1 {
		return errors.New("--upgrade-review-mode requires a positive --expected-project-version")
	}
	if !opts.hasReviewMode || domain.ReviewMode(opts.reviewMode) != domain.ReviewModeRevmux {
		return errors.New("--upgrade-review-mode requires --review-mode revmux")
	}
	if opts.review == "" {
		return errors.New("--upgrade-review-mode requires --review")
	}
	return nil
}

func validateAttachExpectationCLIOptions(opts projectCLIOptions) error {
	if opts.hasReviewMode && !domain.ValidReviewMode(domain.ReviewMode(opts.reviewMode)) {
		return errors.New("invalid --review-mode (expected coordinator or revmux)")
	}
	if err := validateAttachUpgradeReviewModeOptions(opts); err != nil {
		return err
	}
	if opts.expectedHead != "" && !domain.ValidGitRevision(opts.expectedHead) {
		return errors.New("--expected-head must be a 40- or 64-character lowercase hex revision")
	}
	if opts.expectedRepoCommonDir != "" && (!validProjectPathArg(opts.expectedRepoCommonDir) || !filepath.IsAbs(opts.expectedRepoCommonDir) || filepath.Clean(opts.expectedRepoCommonDir) != opts.expectedRepoCommonDir) {
		return errors.New("--expected-repo-common-dir must be a clean absolute path")
	}
	if opts.expectedObjectFormat != "" && opts.expectedObjectFormat != "sha1" && opts.expectedObjectFormat != "sha256" {
		return errors.New("--expected-object-format must be sha1 or sha256")
	}
	if opts.maxConcurrent < 1 || opts.maxConcurrent > domain.MaxProjectConcurrentRequests {
		return errors.New("--max-concurrent must be between 1 and 8")
	}
	return nil
}

func parseAttachProfileFlag(name, version, flagName string, required bool) (*app.AttachProfileSelection, error) {
	if name == "" {
		if required {
			return nil, errors.New("--" + flagName + " is required")
		}
		if version != "" {
			return nil, errors.New("--" + flagName + "-version requires --" + flagName)
		}
		return nil, nil
	}
	if !domain.ValidProfileName(name) {
		return nil, errors.New("invalid --" + flagName + " profile name")
	}
	if version != "" && !domain.ValidProfileVersion(version) {
		return nil, errors.New("invalid --" + flagName + "-version digest")
	}
	return &app.AttachProfileSelection{Name: name, Version: version}, nil
}

func populateAttachProfileCLIOptions(opts projectCLIOptions, req *app.AttachProjectRequest) error {
	coord, err := parseAttachProfileFlag(opts.coordinator, opts.coordinatorVersion, "coordinator", false)
	if err != nil {
		return err
	}
	dev, err := parseAttachProfileFlag(opts.developer, opts.developerVersion, "developer", true)
	if err != nil {
		return err
	}
	rev, err := parseAttachProfileFlag(opts.review, opts.reviewVersion, "review", false)
	if err != nil {
		return err
	}
	res, err := parseAttachProfileFlag(opts.research, opts.researchVersion, "research", false)
	if err != nil {
		return err
	}
	chk, err := parseAttachProfileFlag(opts.deliveryChecks, opts.deliveryChecksVersion, "delivery-checks", false)
	if err != nil {
		return err
	}
	if coord != nil {
		req.Coordinator = *coord
	}
	req.Developer = *dev
	req.Review = rev
	req.Research = res
	req.DeliveryChecks = chk
	return nil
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
	connection, connectErr := discoverDaemon(endpoint)
	if connectErr != nil {
		return nil, connectErr
	}
	return doPinnedProjectRequest(connection, token, method, path, key, timeout, body, out)
}

// Keep all steps of a multi-request operation on one verified database.
// The transport can refresh a certificate, but rejects a different database.
func doPinnedProjectRequest(connection local.DaemonConnection, token, method, path, key string, timeout time.Duration, body, out any) ([]byte, error) {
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

	client := connection.HTTPClient(timeout)
	defer client.CloseIdleConnections()
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	req, err := http.NewRequestWithContext(ctx, method, connection.Endpoint()+path, reader)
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
	if method != http.MethodGet && method != http.MethodHead && key != "" && response.StatusCode >= 500 && response.StatusCode <= 599 {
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

func validACPProfileCatalog(c app.ACPProfileCatalogResponse) bool {
	if c.Profiles == nil || c.ReviewProfiles == nil || c.ResearchProfiles == nil || c.DeliveryCheckProfiles == nil {
		return false
	}
	for _, p := range c.Profiles {
		if !domain.ValidProfileName(p.Name) || !domain.ValidProfileVersion(p.Version) {
			return false
		}
		if p.Adapter != nil && !validSafeAdapterSlug(*p.Adapter) {
			return false
		}
	}
	for _, p := range c.ReviewProfiles {
		if !domain.ValidProfileName(p.Name) || !domain.ValidProfileVersion(p.Version) {
			return false
		}
	}
	for _, p := range c.ResearchProfiles {
		if !domain.ValidProfileName(p.Name) || !domain.ValidProfileVersion(p.Version) {
			return false
		}
	}
	for _, p := range c.DeliveryCheckProfiles {
		if !domain.ValidProfileName(p.Name) || !domain.ValidProfileVersion(p.Version) || p.CheckNames == nil {
			return false
		}
	}
	return true
}

func validSafeAdapterSlug(s string) bool {
	switch s {
	case acp.AdapterCodex, acp.AdapterAgy, acp.AdapterPi, acp.AdapterClaude:
		return true
	default:
		return false
	}
}

func validProjectAttachmentReceipt(r domain.ProjectAttachmentReceipt) bool {
	return validProjectReceipt(r.Project) &&
		r.Binding.ProjectID == r.Project.ID &&
		domain.ValidateProjectACPBinding(r.Binding) == nil &&
		domain.ValidGitRevision(r.HeadRevision)
}

func validProjectBindingUpdateReceipt(r domain.ProjectBindingUpdateReceipt) bool {
	return validProjectReceipt(r.Project) &&
		r.Binding.ProjectID == r.Project.ID &&
		domain.ValidateProjectACPBinding(r.Binding) == nil &&
		domain.ValidGitRevision(r.HeadRevision)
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

func validBindingSource(src app.BindingSource) bool {
	switch src {
	case "", app.BindingSourceNone, app.BindingSourceStatic, app.BindingSourceDurable, app.BindingSourceDurableInvalid:
		return true
	default:
		return false
	}
}

func validProjectReadinessReport(expectedID string, report app.ProjectReadinessReport) bool {
	if report.Project.ID != expectedID || !validProjectSummary(report.Project) {
		return false
	}
	if !domain.ValidReviewMode(report.Configured.ReviewMode) || !validBindingSource(report.Configured.BindingSource) {
		return false
	}
	if report.Configured.BindingVersion != nil && *report.Configured.BindingVersion < 1 {
		return false
	}
	if !domain.ValidOptionalProfileRef(report.Configured.CoordinatorProfile) ||
		!domain.ValidOptionalProfileRef(report.Configured.DeveloperProfile) ||
		!domain.ValidOptionalProfileRef(report.Configured.ReviewProfile) ||
		!domain.ValidOptionalProfileRef(report.Configured.ResearchProfile) ||
		!domain.ValidOptionalProfileRef(report.Configured.DeliveryChecksProfile) {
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
		domain.ValidReviewMode(checks.Review.Mode) &&
		validCheckStatus(checks.Verifier.Status) && checks.Verifier.Profiles != nil && checks.Verifier.Issues != nil
}

func runProjectsPreflight(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	var checks []string
	fs := newProjectsFlagSet("preflight", &opts, "Run non-executing dependency and tool preflight inside executor and verifier environments.")
	fs.StringVar(&opts.projectID, "project", "", "registered project UUID (required)")
	fs.Func("check", "optional named verifier profile to inspect (repeatable)", func(v string) error {
		if !acp.ValidDeliveryCheckName(v) {
			return errors.New("invalid check profile")
		}
		checks = append(checks, v)
		return nil
	})
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "canonical --project UUID required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	endpointPath := "/v1/projects/" + opts.projectID + "/preflight"
	if len(checks) > 0 {
		q := url.Values{}
		for _, c := range checks {
			q.Add("check", c)
		}
		endpointPath += "?" + q.Encode()
	}
	var report app.ProjectPreflightReport
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, endpointPath, "", projectReadinessClientTimeout, nil, &report)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", true))
	}
	if printOutput(out, strings.TrimSpace(string(raw))) != 0 {
		return projectsFail(errOut, 1, "could not write stdout")
	}
	if !report.Ready {
		return projectNotReadyExitCode
	}
	return 0
}

func runProjectsSmoke(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	var role string
	fs := newProjectsFlagSet("smoke", &opts, "Run an explicit opt-in live adapter smoke check in a disposable private directory (never modifies repo or creates requests).")
	fs.StringVar(&opts.projectID, "project", "", "project UUID")
	fs.StringVar(&role, "role", "developer", "ACP role to smoke test (developer|coordinator)")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for this smoke check")
	if help, errMsg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if errMsg != "" {
		return projectsFail(errOut, 2, errMsg)
	}
	if opts.projectID == "" || !validCanonicalID(opts.projectID) {
		return projectsFail(errOut, 2, "valid --project UUID required")
	}
	if role != "developer" && role != "coordinator" {
		return projectsFail(errOut, 2, "--role must be developer or coordinator")
	}
	key, err := resultKey(opts.requestID)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	reqBody := map[string]string{"role": role}
	var report domain.ProjectSmokeReport
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/projects/"+opts.projectID+"/smoke", key, projectSmokeClientTimeout, reqBody, &report)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, true))
	}
	if report.ProjectID != opts.projectID || report.Role != role || report.Diagnosis == "" {
		return projectsFail(errOut, 1, "invalid API response")
	}
	if printOutput(out, strings.TrimSpace(string(raw))) != 0 {
		return 1
	}
	if !report.OK {
		return projectNotReadyExitCode
	}
	return 0
}

const worktreesUsage = "Usage: artelctl projects worktrees <cleanup-preview|cleanup> [flags]"

func runProjectsWorktrees(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return projectsFail(errOut, 2, worktreesUsage)
	}
	if args[0] == "--help" || args[0] == "-h" {
		return printOutput(out, worktreesUsage)
	}
	switch args[0] {
	case "cleanup-preview":
		return runWorktreeCleanupPreview(args[1:], out, errOut)
	case "cleanup":
		return runWorktreeCleanupExecute(args[1:], out, errOut)
	default:
		return projectsFail(errOut, 2, worktreesUsage)
	}
}

func runWorktreeCleanupPreview(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	var targetBranch string
	var requestIDs []string
	fs := newProjectsFlagSet("worktrees cleanup-preview", &opts, "Preview clean unused worktrees proven merged into a local target branch.")
	fs.StringVar(&opts.projectID, "project", "", "registered project UUID (required)")
	fs.StringVar(&targetBranch, "target-branch", "", "local target branch name, e.g. main (required)")
	fs.Func("request", "optional request UUID filter (repeatable)", func(v string) error {
		if !validCanonicalID(v) {
			return errors.New("canonical request UUID required")
		}
		requestIDs = append(requestIDs, v)
		return nil
	})
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) || !domain.ValidDeliveryBranchName(targetBranch) {
		return projectsFail(errOut, 2, "canonical --project UUID and --target-branch required")
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	q := url.Values{}
	q.Set("target_branch", targetBranch)
	for _, id := range requestIDs {
		q.Add("request_id", id)
	}
	var preview domain.WorktreeCleanupPreview
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodGet, "/v1/projects/"+opts.projectID+"/worktrees/cleanup-preview?"+q.Encode(), "", projectCleanupClientTimeout, nil, &preview)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, "", true))
	}
	if printOutput(out, strings.TrimSpace(string(raw))) != 0 {
		return projectsFail(errOut, 1, "could not write stdout")
	}
	return 0
}

func runWorktreeCleanupExecute(args []string, out, errOut io.Writer) int {
	var opts projectCLIOptions
	var targetBranch, previewDigest string
	var confirm bool
	var requestIDs []string
	fs := newProjectsFlagSet("worktrees cleanup", &opts, "Remove confirmed clean merged worktree directories while preserving local branches.")
	fs.StringVar(&opts.projectID, "project", "", "registered project UUID (required)")
	fs.StringVar(&targetBranch, "target-branch", "", "local target branch name, e.g. main (required)")
	fs.StringVar(&previewDigest, "preview-digest", "", "preview_digest returned by cleanup-preview (required)")
	fs.BoolVar(&confirm, "confirm", false, "explicit owner confirmation required to delete eligible worktree directories")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for this cleanup operation")
	fs.Func("request", "optional request UUID filter matching preview (repeatable)", func(v string) error {
		if !validCanonicalID(v) {
			return errors.New("canonical request UUID required")
		}
		requestIDs = append(requestIDs, v)
		return nil
	})
	if help, msg := parseProjectsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return projectsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.projectID) || !domain.ValidDeliveryBranchName(targetBranch) || strings.TrimSpace(previewDigest) == "" || !confirm {
		return projectsFail(errOut, 2, "canonical --project, --target-branch, --preview-digest, and --confirm are required")
	}
	key, err := resultKey(opts.requestID)
	if err != nil {
		return projectsFail(errOut, 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return projectsFail(errOut, 1, err.Error())
	}
	body := domain.WorktreeCleanupExecuteInput{
		TargetBranch:  targetBranch,
		PreviewDigest: previewDigest,
		Confirm:       confirm,
		RequestIDs:    requestIDs,
	}
	var res domain.WorktreeCleanupResult
	raw, err := doProjectRequest(opts.endpoint, token, http.MethodPost, "/v1/projects/"+opts.projectID+"/worktrees/cleanup", key, projectCleanupClientTimeout, body, &res)
	if err != nil {
		return projectsFail(errOut, 1, formatProjectError(err, key, true))
	}
	if printOutput(out, strings.TrimSpace(string(raw))) != 0 {
		return projectsFail(errOut, 1, "could not write stdout; retry with --request-id "+key)
	}
	return 0
}
