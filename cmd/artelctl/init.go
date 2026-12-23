package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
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
	artelctlVersion      = "0.1.0-dev"
	initDefaultListen    = "127.0.0.1:7331"
	initProbeTimeout     = 10 * time.Second
	initHealthzTimeout   = 2 * time.Second
	initIsolationNative  = "native"
	initIsolationLandloc = "landlock"
)

const initUsage = `Usage: artelctl init [flags]

Inspect installed Artel binaries, local Git root and HEAD, available agent
programs/adapters (Codex, Claude Code, agy, Pi), missing dependencies,
isolation options, and any running arteld instance.

By default, init is strictly read-only (preview mode): it writes no files,
starts no daemon, creates no projects/requests/worktrees, and executes zero
agent adapters, models, research, or revmux commands.

When --apply is given:
  - Without a running arteld: prepares and validates private ACP config and
    isolated private role HOME directories (preserving existing config/policies)
    and prints status "prepared" plus the exact manual arteld start command when
    a verified external arteld binary is available (or explains why it was
    omitted). It never starts arteld or guesses models/logins.
  - With a running verified arteld: reuses the running daemon (never restarts
    it). Requires explicit --approve-attach to attach an unbound repository via
    POST /v1/projects/attach with verified Git identity/HEAD and pinned profile
    versions, then confirms readiness via GET /v1/projects/{id}/readiness.
    After a lost response add --replay-only with the original --request-id and
    the same attachment arguments. No receipt means no new write.
    On repeat for an already-configured project, shows actual configuration and
    readiness without replacing bindings or creating duplicates.

Exit codes:
  Preview (default, without --apply):
    0  Preview report rendered (inspect blockers and missing_inputs before apply)
    1  Local probe or output rendering error
    2  Invalid CLI arguments or options
  Apply (--apply):
    0  Offline config prepared, or live project attached/configured with ready=true
    1  Blocker, policy conflict, auth/discovery/API/write error, or failed apply
    2  Invalid CLI arguments, missing required input, or missing --approve-attach
    3  Live project attached/configured with projects readiness ready=false
       (full report written to stdout; stderr empty)`

type initCLIOptions struct {
	asJSON                bool
	apply                 bool
	approveAttach         bool
	replayOnly            bool
	root                  string
	hasRoot               bool
	name                  string
	projectID             string
	description           string
	hasDescription        bool
	endpoint              string
	tokenPath             string
	dataDir               string
	listen                string
	hasListen             bool
	acpConfigPath         string
	profilesDir           string
	requestID             string
	expectedHead          string
	expectedRepoCommonDir string
	expectedObjectFormat  string
	coordinator           string
	coordinatorModel      string
	coordinatorLevel      string
	coordinatorVersion    string
	developer             string
	developerModel        string
	developerLevel        string
	developerVersion      string
	reviewMode            string
	hasReviewMode         bool
	review                string
	reviewVersion         string
	research              string
	researchVersion       string
	deliveryChecks        string
	deliveryChecksVersion string
	maxConcurrent         int
	hasMaxConcurrent      bool
	isolation             string
	hasIsolation          bool
	withResearch          bool
	researchModel         string
	artelctlBin           string
	arteldBin             string
	codexBin              string
	codexACPBin           string
	claudeBin             string
	claudeACPBin          string
	agyBin                string
	piBin                 string
	piACPBin              string
	piPackageDir          string
	revmuxBin             string
}

type initIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type initMissingInput struct {
	Flag        string `json:"flag"`
	Description string `json:"description"`
}

type initInstallationInfo struct {
	ArtelctlVersion  string `json:"artelctl_version"`
	ArtelctlPath     string `json:"artelctl_path,omitempty"`
	ArtelctlOK       bool   `json:"artelctl_ok"`
	ArteldPath       string `json:"arteld_path,omitempty"`
	ArteldOK         bool   `json:"arteld_ok"`
	ArteltuiPath     string `json:"arteltui_path,omitempty"`
	ArteltuiOK       bool   `json:"arteltui_ok"`
	DataDir          string `json:"data_dir"`
	TokenFile        string `json:"token_file"`
	TokenFilePresent bool   `json:"token_file_present"`
	ACPConfigPath    string `json:"acp_config_path"`
	ProfilesDir      string `json:"profiles_dir"`
}

type initWorkspaceInfo struct {
	InputPath             string      `json:"input_path"`
	GitRoot               string      `json:"git_root,omitempty"`
	GitRepository         bool        `json:"git_repository"`
	HeadPresent           bool        `json:"head_present"`
	HeadRevision          string      `json:"head_revision,omitempty"`
	ObjectFormat          string      `json:"object_format,omitempty"`
	RepoCommonDir         string      `json:"repo_common_dir,omitempty"`
	WorktreeConstraintsOK bool        `json:"worktree_constraints_ok"`
	Issues                []initIssue `json:"issues"`
}

type initDaemonInfo struct {
	State           string                         `json:"state"`
	Endpoint        string                         `json:"endpoint,omitempty"`
	StaleDiscovery  bool                           `json:"stale_discovery"`
	OwnerAuthOK     bool                           `json:"owner_auth_ok"`
	ACPConfigLoaded bool                           `json:"acp_config_loaded"`
	Catalog         *app.ACPProfileCatalogResponse `json:"catalog,omitempty"`
	Issue           *initIssue                     `json:"issue,omitempty"`
}

type initExistingConfigInfo struct {
	Path               string                  `json:"path"`
	Exists             bool                    `json:"exists"`
	Valid              bool                    `json:"valid"`
	StaticProjectCount int                     `json:"static_project_count"`
	Catalog            *acp.SafeCatalogSummary `json:"catalog,omitempty"`
	Issue              *initIssue              `json:"issue,omitempty"`
}

type initAgentInfo struct {
	ID                     string   `json:"id"`
	DisplayName            string   `json:"display_name"`
	CLIBinary              string   `json:"cli_binary"`
	CLIInstalled           bool     `json:"cli_installed"`
	CLIPath                string   `json:"cli_path,omitempty"`
	AdapterBinary          string   `json:"adapter_binary"`
	AdapterInstalled       bool     `json:"adapter_installed"`
	AdapterPath            string   `json:"adapter_path,omitempty"`
	ACPReady               bool     `json:"acp_ready"`
	NativeSandboxSupported bool     `json:"native_sandbox_supported"`
	NativeSandboxNote      string   `json:"native_sandbox_note"`
	MissingDependencies    []string `json:"missing_dependencies"`
	Notes                  []string `json:"notes"`
}

type initDependenciesInfo struct {
	GitInstalled                 bool     `json:"git_installed"`
	GitPath                      string   `json:"git_path,omitempty"`
	NodeInstalled                bool     `json:"node_installed"`
	NodePath                     string   `json:"node_path,omitempty"`
	RevmuxInstalled              bool     `json:"revmux_installed"`
	RevmuxPath                   string   `json:"revmux_path,omitempty"`
	EnvBinaryOK                  bool     `json:"env_binary_ok"`
	LandlockSupported            bool     `json:"landlock_supported"`
	LandlockDetail               string   `json:"landlock_detail"`
	ResearchSupervisionSupported bool     `json:"research_supervision_supported"`
	Missing                      []string `json:"missing"`
}

type initIsolationInfo struct {
	RequestedMode           string   `json:"requested_mode"`
	EffectiveMode           string   `json:"effective_mode"`
	NativeSandboxDefault    bool     `json:"native_sandbox_default"`
	LandlockOptIn           bool     `json:"landlock_opt_in"`
	LandlockSupported       bool     `json:"landlock_supported"`
	PreservesExistingPolicy bool     `json:"preserves_existing_policy"`
	Notes                   []string `json:"notes"`
}

type initRoleCapabilities struct {
	AvailableRoles      []string `json:"available_roles"`
	AvailableProfiles   []string `json:"available_profiles"`
	AvailableAgents     []string `json:"available_agents"`
	ManualModeAvailable bool     `json:"manual_mode_available"`
}

type initRolePlan struct {
	Selection       string `json:"selection,omitempty"`
	ProfileName     string `json:"profile_name,omitempty"`
	ProfileVersion  string `json:"profile_version,omitempty"`
	Agent           string `json:"agent,omitempty"`
	ReusesExisting  bool   `json:"reuses_existing"`
	IsolatedSession bool   `json:"isolated_session"`
	ModelRequired   bool   `json:"model_required"`
	ModelProvided   bool   `json:"model_provided"`
}

type initTeamRecommendation struct {
	Mode                     string       `json:"mode"`
	Source                   string       `json:"source"`
	Coordinator              initRolePlan `json:"coordinator"`
	Developer                initRolePlan `json:"developer"`
	ReviewMode               string       `json:"review_mode"`
	ReviewProfile            string       `json:"review_profile,omitempty"`
	ReviewProfileVersion     string       `json:"review_profile_version,omitempty"`
	ResearchProfile          string       `json:"research_profile,omitempty"`
	ResearchProfileVersion   string       `json:"research_profile_version,omitempty"`
	DeliveryChecksProfile    string       `json:"delivery_checks_profile,omitempty"`
	DeliveryChecksVersion    string       `json:"delivery_checks_version,omitempty"`
	MaxConcurrentRequests    int          `json:"max_concurrent_requests"`
	CanCustomizeRoles        bool         `json:"can_customize_roles"`
	SeparateSessionsEnforced bool         `json:"separate_sessions_enforced"`
}

type initCurrentProjectInfo struct {
	Project       app.ProjectSummary            `json:"project"`
	Attached      bool                          `json:"attached"`
	BindingSource app.BindingSource             `json:"binding_source"`
	Configured    *app.ProjectConfiguredSummary `json:"configured,omitempty"`
}

type initPreparedResult struct {
	ACPConfigPath      string   `json:"acp_config_path"`
	ConfigValid        bool     `json:"config_valid"`
	Changed            bool     `json:"changed"`
	CreatedProfiles    []string `json:"created_profiles"`
	PreservedProfiles  []string `json:"preserved_profiles"`
	CreatedHomeDirs    []string `json:"created_home_dirs"`
	ManualStartCommand []string `json:"manual_start_command"`
	ManualStartShell   string   `json:"manual_start_shell"`
	LoginSteps         []string `json:"login_steps"`
}

type initReport struct {
	Mode           string                           `json:"mode"`
	Status         string                           `json:"status"`
	Applied        bool                             `json:"applied"`
	Installation   initInstallationInfo             `json:"installation"`
	Workspace      initWorkspaceInfo                `json:"workspace"`
	Daemon         initDaemonInfo                   `json:"daemon"`
	ExistingConfig initExistingConfigInfo           `json:"existing_config"`
	Agents         []initAgentInfo                  `json:"agents"`
	Dependencies   initDependenciesInfo             `json:"dependencies"`
	Isolation      initIsolationInfo                `json:"isolation"`
	Roles          initRoleCapabilities             `json:"roles"`
	Team           initTeamRecommendation           `json:"team"`
	CurrentProject *initCurrentProjectInfo          `json:"current_project,omitempty"`
	Prepared       *initPreparedResult              `json:"prepared,omitempty"`
	Attachment     *domain.ProjectAttachmentReceipt `json:"attachment,omitempty"`
	Readiness      *app.ProjectReadinessReport      `json:"readiness,omitempty"`
	Blockers       []initIssue                      `json:"blockers"`
	MissingInputs  []initMissingInput               `json:"missing_inputs"`
	Limitations    []string                         `json:"limitations"`
	Unverified     []app.UnverifiedItem             `json:"unverified"`
	NextSteps      []string                         `json:"next_steps"`
}

func initFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "init", code, message)
}

func initCmd(args []string, out, errOut io.Writer) int {
	opts, help, errMsg := parseInitFlags(args, out)
	if help {
		return 0
	}
	if errMsg != "" {
		return initFail(errOut, 2, errMsg)
	}
	if err := validateInitOptions(opts); err != nil {
		return initFail(errOut, 2, err.Error())
	}

	ctx, cancel := context.WithTimeout(context.Background(), initProbeTimeout)
	defer cancel()

	env, err := inspectInitEnvironment(ctx, opts)
	if err != nil {
		return initFail(errOut, 1, err.Error())
	}
	report := buildInitReport(opts, env)
	if !opts.apply {
		return renderInitReport(out, errOut, opts.asJSON, report)
	}

	if report.Daemon.State == "discovery_error" {
		msg := "verified daemon discovery failed"
		if report.Daemon.Issue != nil && report.Daemon.Issue.Message != "" {
			msg = report.Daemon.Issue.Message
		}
		return initFail(errOut, 1, msg)
	}
	if report.Daemon.State == "running" {
		return applyInitLiveDaemon(opts, env, report, out, errOut)
	}
	return applyInitOfflinePrepare(opts, env, report, out, errOut)
}

func newInitFlagSet(opts *initCLIOptions) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.asJSON, "json", false, "emit machine-readable JSON without interactive prompts")
	fs.BoolVar(&opts.apply, "apply", false, "apply validated offline config preparation or live project attachment")
	fs.BoolVar(&opts.approveAttach, "approve-attach", false, "explicit owner authorization required with --apply to attach to a running arteld")
	fs.StringVar(&opts.root, "root", "", "project directory or Git subdirectory (default: current directory)")
	fs.StringVar(&opts.name, "name", "", "project name when attaching a new project (default: Git root basename)")
	fs.StringVar(&opts.projectID, "project", "", "existing unbound project UUID in a running daemon")
	fs.StringVar(&opts.description, "description", "", "optional project description when attaching a new project")
	fs.StringVar(&opts.endpoint, "endpoint", "", "local arteld loopback URL (verified against owner discovery)")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential file")
	fs.StringVar(&opts.dataDir, "data-dir", "", "private daemon data directory")
	fs.StringVar(&opts.listen, "listen", initDefaultListen, "loopback listen address for manual arteld start command")
	fs.StringVar(&opts.acpConfigPath, "acp-config", "", "private ACP config file path for offline preparation")
	fs.StringVar(&opts.profilesDir, "profiles-dir", "", "private parent directory for prepared isolated role HOMEs")
	fs.BoolVar(&opts.replayOnly, "replay-only", false, "recover a committed attachment using --apply --approve-attach --request-id without creating one")
	fs.StringVar(&opts.requestID, "request-id", "", "idempotency UUID for safe live attach retry")
	fs.StringVar(&opts.expectedHead, "expected-head", "", "optional expected 40- or 64-hex Git HEAD commit SHA to pin during live attach")
	fs.StringVar(&opts.expectedRepoCommonDir, "expected-repo-common-dir", "", "optional expected canonical Git common directory to pin during live attach")
	fs.StringVar(&opts.expectedObjectFormat, "expected-object-format", "", "optional expected Git object format (sha1|sha256) to pin during live attach")
	fs.StringVar(&opts.coordinator, "coordinator", "", "coordinator agent (codex|claude|agy|pi) or existing named profile")
	fs.StringVar(&opts.coordinatorModel, "coordinator-model", "", "explicit model ID for a new offline coordinator profile (never guessed)")
	fs.StringVar(&opts.coordinatorLevel, "coordinator-level", "", "optional reasoning level id=value for a new offline coordinator profile")
	fs.StringVar(&opts.coordinatorVersion, "coordinator-version", "", "optional expected 64-hex coordinator profile version")
	fs.StringVar(&opts.developer, "developer", "", "developer agent (codex|claude|agy|pi) or existing named profile")
	fs.StringVar(&opts.developerModel, "developer-model", "", "explicit model ID for a new offline developer profile (never guessed)")
	fs.StringVar(&opts.developerLevel, "developer-level", "", "optional reasoning level id=value for a new offline developer profile")
	fs.StringVar(&opts.developerVersion, "developer-version", "", "optional expected 64-hex developer profile version")
	fs.StringVar(&opts.reviewMode, "review-mode", string(domain.ReviewModeCoordinator), "autonomous request review mode (coordinator|revmux)")
	fs.StringVar(&opts.review, "review", "", "trusted review profile name")
	fs.StringVar(&opts.reviewVersion, "review-version", "", "optional expected 64-hex review profile version")
	fs.StringVar(&opts.research, "research", "", "trusted research profile name")
	fs.StringVar(&opts.researchVersion, "research-version", "", "optional expected 64-hex research profile version")
	fs.StringVar(&opts.deliveryChecks, "delivery-checks", "", "trusted delivery checks profile name")
	fs.StringVar(&opts.deliveryChecksVersion, "delivery-checks-version", "", "optional expected 64-hex delivery checks profile version")
	fs.IntVar(&opts.maxConcurrent, "max-concurrent", 1, "per-project ACP concurrency limit (1..8)")
	fs.StringVar(&opts.isolation, "isolation", initIsolationNative, "isolation policy (native|landlock; landlock is opt-in only)")
	fs.BoolVar(&opts.withResearch, "with-research", false, "also prepare an offline read-only research profile matching --isolation")
	fs.StringVar(&opts.researchModel, "research-model", "", "explicit model ID for a new offline native research profile")
	fs.StringVar(&opts.artelctlBin, "artelctl", "", "override artelctl binary path")
	fs.StringVar(&opts.arteldBin, "arteld", "", "override arteld binary path")
	fs.StringVar(&opts.codexBin, "codex-bin", "", "override codex binary path")
	fs.StringVar(&opts.codexACPBin, "codex-acp-bin", "", "override codex-acp adapter binary path")
	fs.StringVar(&opts.claudeBin, "claude-bin", "", "override claude binary path")
	fs.StringVar(&opts.claudeACPBin, "claude-acp-bin", "", "override claude-agent-acp adapter binary path")
	fs.StringVar(&opts.agyBin, "agy-bin", "", "override agy binary path")
	fs.StringVar(&opts.piBin, "pi-bin", "", "override pi binary path")
	fs.StringVar(&opts.piACPBin, "pi-acp-bin", "", "override openma-pi-acp adapter binary path")
	fs.StringVar(&opts.piPackageDir, "pi-package-dir", "", "optional @earendil-works/pi-coding-agent package directory for Pi ACP")
	fs.StringVar(&opts.revmuxBin, "revmux-bin", "", "override revmux binary path")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, initUsage)
		_, _ = fmt.Fprintln(w, "\nFlags:")
		fs.PrintDefaults()
	}
	return fs
}

func parseInitFlags(args []string, out io.Writer) (initCLIOptions, bool, string) {
	opts := initCLIOptions{
		listen:        initDefaultListen,
		reviewMode:    string(domain.ReviewModeCoordinator),
		maxConcurrent: 1,
		isolation:     initIsolationNative,
	}
	fs := newInitFlagSet(&opts)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return opts, true, ""
	} else if err != nil || fs.NArg() != 0 {
		return opts, false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "root":
			opts.hasRoot = true
		case "description":
			opts.hasDescription = true
			return
		case "listen":
			opts.hasListen = true
		case "review-mode":
			opts.hasReviewMode = true
		case "max-concurrent":
			opts.hasMaxConcurrent = true
		case "isolation":
			opts.hasIsolation = true
		case "json", "apply", "approve-attach", "replay-only", "with-research":
			return
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return opts, false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	return opts, false, ""
}

func validateInitOptions(opts initCLIOptions) error {
	if err := validateInitEndpointAndPaths(opts); err != nil {
		return err
	}
	if err := validateInitIdentityOptions(opts); err != nil {
		return err
	}
	if err := validateInitProfileOptions(opts); err != nil {
		return err
	}
	return nil
}

func validateInitEndpointAndPaths(opts initCLIOptions) error {
	if local.Endpoint(opts.endpoint) != nil {
		return errors.New("invalid loopback --endpoint")
	}
	if local.ListenAddress(opts.listen) != nil {
		return errors.New("invalid loopback --listen address")
	}
	if opts.hasRoot && !validProjectPathArg(opts.root) {
		return errors.New("--root must be a valid UTF-8 path")
	}
	for _, p := range []struct{ flag, val string }{
		{"data-dir", opts.dataDir},
		{"token-file", opts.tokenPath},
		{"acp-config", opts.acpConfigPath},
		{"profiles-dir", opts.profilesDir},
		{"expected-repo-common-dir", opts.expectedRepoCommonDir},
		{"artelctl", opts.artelctlBin},
		{"arteld", opts.arteldBin},
		{"codex-bin", opts.codexBin},
		{"codex-acp-bin", opts.codexACPBin},
		{"claude-bin", opts.claudeBin},
		{"claude-acp-bin", opts.claudeACPBin},
		{"agy-bin", opts.agyBin},
		{"pi-bin", opts.piBin},
		{"pi-acp-bin", opts.piACPBin},
		{"pi-package-dir", opts.piPackageDir},
		{"revmux-bin", opts.revmuxBin},
	} {
		if p.val == "" {
			continue
		}
		if !validProjectPathArg(p.val) || !filepath.IsAbs(p.val) || filepath.Clean(p.val) != p.val {
			return errors.New("--" + p.flag + " must be a clean absolute path")
		}
	}
	return nil
}

func validateInitIdentityOptions(opts initCLIOptions) error {
	if opts.projectID != "" {
		if !validCanonicalID(opts.projectID) {
			return errors.New("valid --project UUID required")
		}
		if opts.name != "" || opts.hasDescription {
			return errors.New("--name and --description cannot be used with --project")
		}
	}
	if opts.name != "" && (strings.ContainsRune(opts.name, 0) || domain.ValidateText(opts.name, 1, 120) != nil) {
		return errors.New("--name must be 1 to 120 valid UTF-8 characters")
	}
	if opts.hasDescription && (!utf8.ValidString(opts.description) || len(opts.description) > projectDescriptionMaxBytes || strings.ContainsRune(opts.description, 0)) {
		return errors.New("--description must be valid UTF-8 within 16 KiB")
	}
	return validateInitPolicyOptions(opts)
}

func validateInitPolicyOptions(opts initCLIOptions) error {
	if opts.replayOnly && !hasLiveAttachKey(opts) {
		return errors.New("--replay-only requires --apply --approve-attach and the original --request-id")
	}
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("--request-id must be a canonical UUID")
	}
	if opts.expectedHead != "" && !domain.ValidGitRevision(opts.expectedHead) {
		return errors.New("--expected-head must be a 40- or 64-character lowercase hex revision")
	}
	if opts.expectedObjectFormat != "" && opts.expectedObjectFormat != "sha1" && opts.expectedObjectFormat != "sha256" {
		return errors.New("--expected-object-format must be sha1 or sha256")
	}
	if !domain.ValidReviewMode(domain.ReviewMode(opts.reviewMode)) {
		return errors.New("invalid --review-mode (expected coordinator or revmux)")
	}
	if opts.maxConcurrent < 1 || opts.maxConcurrent > domain.MaxProjectConcurrentRequests {
		return errors.New("--max-concurrent must be between 1 and 8")
	}
	if opts.isolation != initIsolationNative && opts.isolation != initIsolationLandloc {
		return errors.New("invalid --isolation (expected native or landlock)")
	}
	return nil
}

func validateInitProfileOptions(opts initCLIOptions) error {
	for _, item := range []struct {
		name, version, flag string
	}{
		{opts.coordinator, opts.coordinatorVersion, "coordinator"},
		{opts.developer, opts.developerVersion, "developer"},
		{opts.review, opts.reviewVersion, "review"},
		{opts.research, opts.researchVersion, "research"},
		{opts.deliveryChecks, opts.deliveryChecksVersion, "delivery-checks"},
	} {
		if item.name == "" && item.version != "" {
			return errors.New("--" + item.flag + "-version requires --" + item.flag)
		}
		if item.name != "" && !domain.ValidProfileName(item.name) {
			return errors.New("invalid --" + item.flag + " name")
		}
		if item.version != "" && !domain.ValidProfileVersion(item.version) {
			return errors.New("invalid --" + item.flag + "-version digest")
		}
	}
	for _, item := range []struct{ flag, val string }{
		{"coordinator-model", opts.coordinatorModel},
		{"developer-model", opts.developerModel},
		{"research-model", opts.researchModel},
	} {
		if item.val != "" && (!utf8.ValidString(item.val) || strings.ContainsRune(item.val, 0) || strings.TrimSpace(item.val) == "") {
			return errors.New("invalid --" + item.flag)
		}
	}
	for _, item := range []struct{ flag, val string }{
		{"coordinator-level", opts.coordinatorLevel},
		{"developer-level", opts.developerLevel},
	} {
		if item.val != "" {
			if _, err := parseInitLevel(item.val); err != nil {
				return errors.New("--" + item.flag + ": " + err.Error())
			}
		}
	}
	return nil
}

func parseInitLevel(raw string) (*acp.Level, error) {
	id, val, ok := strings.Cut(raw, "=")
	if !ok || id == "" || id == "model" || val == "" || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, errors.New("expected id=value with non-empty id (not model) and value")
	}
	return &acp.Level{ID: id, Value: val}, nil
}
