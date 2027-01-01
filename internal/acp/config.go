// Package acp runs explicitly configured, trusted local ACP adapters.
package acp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	MaxCatalogProfiles           = 64
	MaxConfiguredProjects        = 64
	DefaultMaxConcurrentRequests = 1
	MaxConcurrentRequestsLimit   = 8
	MaxProfileOptions            = 16
	DefaultReviewTimeoutSeconds  = 900
	MaxReviewTimeoutSeconds      = 3600
	DefaultReviewMaxRounds       = 3
	MaxReviewMaxRounds           = 5
	DefaultReviewInitialProfile  = "hybrid"
	DefaultReviewConfirmProfile  = "hybrid-final"
	DefaultReviewCodexSandbox    = "read-only"

	DefaultDeliveryCheckTimeoutSeconds = 30
	MaxDeliveryCheckTimeoutSeconds     = 600
	MaxDeliveryCheckNameBytes          = 64
	MaxDeliveryChecksPerProject        = 32
	MaxDeliveryCheckArgs               = 64
	MaxDeliveryCheckArgBytes           = 4096

	PlanningSkillMissingBlock    = "block"
	PlanningSkillMissingFallback = "fallback"
	MaxPlanningSkillNameBytes    = 64
	MaxPlanningSkillFileBytes    = 32 << 10
)

type Level struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type Option struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type ResearchMode string

const (
	ResearchNative ResearchMode = "native"
)

const (
	removedInlineResearchLandlockMsg = "ACP research mode landlock was removed; configure a trusted native research profile (trusted_adapter, dedicated profile, sandbox_option, and policy_file) or omit research to continue ordinary work"
	removedNamedResearchLandlockMsg  = "ACP named research profile mode landlock was removed; remove it from research_profiles, update or remove static research_profile references to use a trusted native profile, and note that existing durable bindings referencing a removed profile cannot be silently rebound in place"
)

// ResearchConfig is private owner configuration, independent of task inputs.
// Native delegates enforcement to the expressly trusted adapter.
type ResearchConfig struct {
	Mode           ResearchMode `json:"mode,omitempty"`
	TrustedAdapter bool         `json:"trusted_adapter,omitempty"`
	Profile        *Profile     `json:"profile,omitempty"`
	SandboxOption  *Option      `json:"sandbox_option,omitempty"`
	PolicyFile     string       `json:"policy_file,omitempty"`
}

func (r *ResearchConfig) EffectiveMode() ResearchMode {
	if r == nil || r.Mode == "" {
		return ResearchNative
	}
	return r.Mode
}

func (r *ResearchConfig) valid() bool {
	if r == nil {
		return true
	}
	return r.EffectiveMode() == ResearchNative && r.ValidNative()
}

func validateResearchConfig(r *ResearchConfig, landlockMsg, invalidMsg string) error {
	if r == nil {
		return errors.New(invalidMsg)
	}
	if strings.EqualFold(strings.TrimSpace(string(r.Mode)), "landlock") {
		return errors.New(landlockMsg)
	}
	if !r.valid() {
		return errors.New(invalidMsg)
	}
	return nil
}

func (r *ResearchConfig) ValidNative() bool {
	if r == nil || r.EffectiveMode() != ResearchNative || !r.TrustedAdapter || r.Profile == nil ||
		!r.Profile.valid() || r.Profile.PlanningSkill != nil || r.Profile.Home == "/" ||
		!validSandboxOption(*r.Profile, r.SandboxOption) || !absolute(r.PolicyFile) || r.PolicyFile == r.Profile.Home ||
		!acpWithin(r.Profile.Home, r.PolicyFile) || strings.EqualFold(filepath.Base(r.PolicyFile), "auth.json") {
		return false
	}
	return true
}

func validSandboxOption(p Profile, opt *Option) bool {
	return opt != nil && opt.ID != "" && opt.ID != "model" && opt.Value != "" && !profileOptionConflict(p, opt.ID)
}

func profileOptionConflict(p Profile, id string) bool {
	if p.Level != nil && p.Level.ID == id {
		return true
	}
	for _, opt := range p.Options {
		if opt.ID == id {
			return true
		}
	}
	return false
}

// PlanningSkill configures an optional role-scoped planning skill used only
// during pre-implementation consultation turns.
type PlanningSkill struct {
	Name      string `json:"name"`
	File      string `json:"file,omitempty"`
	OnMissing string `json:"on_missing"`
}

// SandboxedAgyCommand is the direct invocation created by artelctl init.
func SandboxedAgyCommand(binary string) []string {
	return []string{binary, "acp", "--sandbox", "--disable-telemetry", "--include-default-customizations=false"}
}

func unwrapLaunchCommand(command []string) []string {
	if spec, err := parseLaunch(command); err == nil && len(spec.targetCommand) > 0 {
		return spec.targetCommand
	}
	return command
}

// ProfileUsesSandbox reports whether a configured adapter command explicitly
// enables a terminal sandbox (--sandbox) where host CLI binaries or loopback
// TCP may be unreachable from inside shell tools.
func ProfileUsesSandbox(command []string) bool {
	target := unwrapLaunchCommand(command)
	for _, arg := range target {
		if arg == "--sandbox" {
			return true
		}
	}
	return false
}

// SupportsArtelStdioMCP reports whether a profile's command shape matches a
// sandboxed Agy invocation eligible for the missing-identity MCP fallback
// (including /usr/bin/env wrappers and versioned/resolved binary names using
// the flags produced by SandboxedAgyCommand). The ACP client makes the final
// attachment decision after initialize: recognized non-Agy adapters always
// veto MCP attachment regardless of command shape, while unrecognized commands
// attach only if initialize negotiates canonical adapter identity "agy".
func SupportsArtelStdioMCP(command []string) bool {
	target := unwrapLaunchCommand(command)
	if len(target) < 3 {
		return false
	}
	hasACP := false
	hasSandbox := false
	for _, arg := range target[1:] {
		switch arg {
		case "acp":
			hasACP = true
		case "--sandbox":
			hasSandbox = true
		}
	}
	if !hasACP || !hasSandbox {
		return false
	}
	if filepath.Base(target[0]) == "agy" {
		return true
	}
	gen := SandboxedAgyCommand(target[0])
	return len(target) == len(gen) && equalStrings(target[1:], gen[1:])
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func AgyAutoOptions() []Option {
	return []Option{{ID: "mode", Value: "auto"}}
}

const (
	ArtelTransportAuto = "auto"
	ArtelTransportCLI  = "cli"
	ArtelTransportMCP  = "mcp"
)

// ValidArtelTransport reports whether transport is empty (defaults to auto) or
// an explicit owner-configured Artel access channel ("auto", "cli", or "mcp").
func ValidArtelTransport(transport string) bool {
	return transport == "" || transport == ArtelTransportAuto ||
		transport == ArtelTransportCLI || transport == ArtelTransportMCP
}

// ArtelMCPToolsForParticipant returns the exact per-role allowlist of scoped
// artel_* MCP tools exposed by `artelctl mcp` for participant.
func ArtelMCPToolsForParticipant(participant string) []string {
	return ArtelMCPToolsForParticipantWithMode(participant, domain.ExecutionModeCoordinator)
}

// ArtelMCPToolsForParticipantWithMode returns the exact per-role and
// per-execution-mode allowlist of scoped artel_* MCP tools. In direct mode the
// developer receives artel_ask_owner (scoped strictly to asking the owner a
// real decision), never coordinator close/accept/start/add-card privileges.
func ArtelMCPToolsForParticipantWithMode(participant, executionMode string) []string {
	dev := []string{
		"artel_show",
		"artel_cards",
		"artel_card",
		"artel_card_results",
		"artel_transitions",
		"artel_move",
		"artel_submit_candidate",
		"artel_channel",
		"artel_message",
		"artel_decisions",
		"artel_plan",
		"artel_checks",
	}
	if participant != domain.Coordinator {
		if executionMode == domain.ExecutionModeDirect {
			return append(dev, "artel_ask_owner")
		}
		return dev
	}
	return append(dev,
		"artel_start",
		"artel_add_card",
		"artel_approve_card",
		"artel_save_plan",
		"artel_ask",
		"artel_reviews",
		"artel_review",
		"artel_request_review",
		"artel_run_checks",
		"artel_tech_ops",
		"artel_run_tech_op",
		"artel_retry_tech_op",
		"artel_close",
	)
}

type Profile struct {
	Command        []string       `json:"command"`
	Home           string         `json:"home"`
	Model          string         `json:"model"`
	Level          *Level         `json:"level,omitempty"`
	Options        []Option       `json:"options,omitempty"`
	PlanningSkill  *PlanningSkill `json:"planning_skill,omitempty"`
	RequiredTools  []string       `json:"required_tools,omitempty"`
	ArtelTransport string         `json:"artel_transport,omitempty"`
}

// EffectiveArtelTransport resolves the owner-selected Artel access channel
// independently of terminal isolation (--sandbox):
//   - explicit "mcp" or "cli" always wins (never silently downgraded);
//   - empty or "auto" selects "mcp" for --sandbox profiles (preserving dynamic
//     adapter identification in initialize for versioned/wrapped Agy launchers
//     such as /opt/agy-1.6.4 acp --sandbox) and "cli" otherwise.
func (p Profile) EffectiveArtelTransport() (transport, source string) {
	switch p.ArtelTransport {
	case ArtelTransportMCP:
		return ArtelTransportMCP, "explicit"
	case ArtelTransportCLI:
		return ArtelTransportCLI, "explicit"
	default:
		if ProfileUsesSandbox(p.Command) {
			return ArtelTransportMCP, "default"
		}
		return ArtelTransportCLI, "default"
	}
}

// ReviewConfig configures the trusted local revmux execution environment for a
// project whose autonomous requests require external review.
type ReviewConfig struct {
	Binary             string   `json:"binary"`
	ConfigDir          string   `json:"config_dir"`
	Home               string   `json:"home"`
	PathDirs           []string `json:"path_dirs,omitempty"`
	TimeoutSeconds     int      `json:"timeout_seconds,omitempty"`
	IdleTimeoutSeconds int      `json:"idle_timeout_seconds,omitempty"`
	HardTimeoutSeconds int      `json:"hard_timeout_seconds,omitempty"`
	InitialProfile     string   `json:"initial_profile,omitempty"`
	ConfirmProfile     string   `json:"confirm_profile,omitempty"`
	MaxRounds          int      `json:"max_rounds,omitempty"`
	AgyBin             string   `json:"agy_bin,omitempty"`
	CodexSandbox       string   `json:"codex_sandbox,omitempty"`
}

const (
	DeliveryCheckIsolationExternal = "external"
	DeliveryCheckIsolationBwrap    = "bwrap"
)

// ValidDeliveryCheckIsolation reports whether mode is empty (defaults to
// external trusted verifier) or an explicit supported isolation mode.
func ValidDeliveryCheckIsolation(mode string) bool {
	return mode == "" || mode == DeliveryCheckIsolationExternal || mode == DeliveryCheckIsolationBwrap
}

// DeliveryCheck configures one named trusted local check command with a fixed
// argument vector (no shell, no caller-supplied parameters). Optional
// RequiredTools and RequiredPaths allow non-executing preflight verification
// of verifier dependencies inside the verifier's own runtime environment.
type DeliveryCheck struct {
	Command       []string `json:"command"`
	Isolation     string   `json:"isolation,omitempty"`
	RequiredTools []string `json:"required_tools,omitempty"`
	RequiredPaths []string `json:"required_paths,omitempty"`
}

// DeliveryChecksConfig configures named trusted local verifier profiles for
// one project, shared by both assembled delivery-unit verification
// (`delivery-groups verify`, external mode only) and per-request pre-close
// acceptance checks (`requests run-checks`, supporting both external and
// opt-in `bwrap` isolation).
type DeliveryChecksConfig struct {
	Default        string                   `json:"default"`
	TimeoutSeconds int                      `json:"timeout_seconds,omitempty"`
	Checks         map[string]DeliveryCheck `json:"checks"`
}

type rawDeliveryCheck struct {
	Command       []json.RawMessage `json:"command"`
	Isolation     string            `json:"isolation,omitempty"`
	RequiredTools []string          `json:"required_tools,omitempty"`
	RequiredPaths []string          `json:"required_paths,omitempty"`
}

type rawDeliveryChecksConfig struct {
	Default        string                      `json:"default"`
	TimeoutSeconds json.RawMessage             `json:"timeout_seconds,omitempty"`
	Checks         map[string]rawDeliveryCheck `json:"checks"`
}

type Project struct {
	Coordinator           Profile               `json:"coordinator"`
	Developer             Profile               `json:"developer"`
	Review                *ReviewConfig         `json:"review,omitempty"`
	Research              *ResearchConfig       `json:"research,omitempty"`
	DeliveryChecks        *DeliveryChecksConfig `json:"delivery_checks,omitempty"`
	MaxConcurrentRequests int                   `json:"max_concurrent_requests,omitempty"`
	ProfileRefs           ProjectProfileRefs    `json:"-"`
}

// HasCoordinator reports whether this project has a configured coordinator
// role profile (false for direct-only projects that run without an LLM
// coordinator).
func (p Project) HasCoordinator() bool {
	return len(p.Coordinator.Command) > 0 && p.Coordinator.Home != "" && p.Coordinator.Model != ""
}

// EffectiveMaxConcurrentRequests returns the validated per-project concurrency
// limit, defaulting to 1 (sequential) when unset.
func (p Project) EffectiveMaxConcurrentRequests() int {
	if p.MaxConcurrentRequests <= 0 {
		return DefaultMaxConcurrentRequests
	}
	if p.MaxConcurrentRequests > MaxConcurrentRequestsLimit {
		return MaxConcurrentRequestsLimit
	}
	return p.MaxConcurrentRequests
}

type rawProject struct {
	Coordinator           *Profile                 `json:"coordinator,omitempty"`
	CoordinatorProfile    string                   `json:"coordinator_profile,omitempty"`
	Developer             *Profile                 `json:"developer,omitempty"`
	DeveloperProfile      string                   `json:"developer_profile,omitempty"`
	Review                *ReviewConfig            `json:"review,omitempty"`
	ReviewProfile         string                   `json:"review_profile,omitempty"`
	Research              *ResearchConfig          `json:"research,omitempty"`
	ResearchProfile       string                   `json:"research_profile,omitempty"`
	DeliveryChecks        *rawDeliveryChecksConfig `json:"delivery_checks,omitempty"`
	DeliveryCheckProfile  string                   `json:"delivery_check_profile,omitempty"`
	MaxConcurrentRequests json.RawMessage          `json:"max_concurrent_requests,omitempty"`
}

type rawConfig struct {
	Artelctl              string                              `json:"artelctl"`
	TurnTimeoutSeconds    int                                 `json:"turn_timeout_seconds"`
	Profiles              map[string]*Profile                 `json:"profiles,omitempty"`
	ReviewProfiles        map[string]*ReviewConfig            `json:"review_profiles,omitempty"`
	ResearchProfiles      map[string]*ResearchConfig          `json:"research_profiles,omitempty"`
	DeliveryCheckProfiles map[string]*rawDeliveryChecksConfig `json:"delivery_check_profiles,omitempty"`
	Projects              map[string]*rawProject              `json:"projects,omitempty"`
}

type Config struct {
	Artelctl              string                          `json:"artelctl"`
	TurnTimeoutSeconds    int                             `json:"turn_timeout_seconds"`
	Profiles              map[string]Profile              `json:"profiles,omitempty"`
	ReviewProfiles        map[string]ReviewConfig         `json:"review_profiles,omitempty"`
	ResearchProfiles      map[string]ResearchConfig       `json:"research_profiles,omitempty"`
	DeliveryCheckProfiles map[string]DeliveryChecksConfig `json:"delivery_check_profiles,omitempty"`
	Projects              map[string]Project              `json:"projects,omitempty"`
}

func absolute(path string) bool { return filepath.IsAbs(path) && filepath.Clean(path) == path }

func validPlanningSkillName(name string) bool {
	if len(name) == 0 || len(name) > MaxPlanningSkillNameBytes || strings.Contains(name, "..") {
		return false
	}
	return safeIdentifierSegment(name)
}

// ValidDeliveryCheckName reports whether name is a safe identifier for a
// project-scoped named delivery check.
func ValidDeliveryCheckName(name string) bool {
	return domain.ValidDeliveryCheckName(name)
}

// ValidDeliveryCheckCommand reports whether command is a non-empty fixed
// argument vector whose executable is a clean absolute non-magic-link path.
func ValidDeliveryCheckCommand(command []string) bool {
	if len(command) == 0 || len(command) > MaxDeliveryCheckArgs {
		return false
	}
	if !absolute(command[0]) || command[0] == "/" || isProcessMagicLinkPath(command[0]) {
		return false
	}
	for _, arg := range command {
		if !utf8.ValidString(arg) || len(arg) > MaxDeliveryCheckArgBytes || strings.ContainsRune(arg, 0) {
			return false
		}
	}
	return true
}

func isProcessMagicLinkPath(path string) bool {
	clean := filepath.Clean(path)
	return clean == "/proc" || strings.HasPrefix(clean, "/proc/") ||
		clean == "/dev/fd" || strings.HasPrefix(clean, "/dev/fd/")
}

func decodeDeliveryCheckCommand(rawArgs []json.RawMessage) ([]string, error) {
	if len(rawArgs) == 0 || len(rawArgs) > MaxDeliveryCheckArgs {
		return nil, errors.New("invalid ACP project delivery checks config")
	}
	cmd := make([]string, len(rawArgs))
	for i, rawArg := range rawArgs {
		trimmed := bytes.TrimSpace(rawArg)
		if len(trimmed) == 0 || trimmed[0] != '"' {
			return nil, errors.New("invalid ACP project delivery checks config")
		}
		var arg string
		if err := json.Unmarshal(trimmed, &arg); err != nil {
			return nil, errors.New("invalid ACP project delivery checks config")
		}
		cmd[i] = arg
	}
	if !ValidDeliveryCheckCommand(cmd) {
		return nil, errors.New("invalid ACP project delivery checks config")
	}
	return cmd, nil
}

func parseDeliveryCheckTimeoutSeconds(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return DefaultDeliveryCheckTimeoutSeconds, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("invalid ACP project delivery checks config")
	}
	var seconds int
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&seconds); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		return 0, errors.New("invalid ACP project delivery checks config")
	}
	if seconds < 1 || seconds > MaxDeliveryCheckTimeoutSeconds {
		return 0, errors.New("invalid ACP project delivery checks config")
	}
	return seconds, nil
}

func parseDeliveryChecksConfig(raw *rawDeliveryChecksConfig) (*DeliveryChecksConfig, error) {
	if raw == nil {
		return nil, nil
	}
	if !ValidDeliveryCheckName(raw.Default) || len(raw.Checks) == 0 || len(raw.Checks) > MaxDeliveryChecksPerProject {
		return nil, errors.New("invalid ACP project delivery checks config")
	}
	timeout, err := parseDeliveryCheckTimeoutSeconds(raw.TimeoutSeconds)
	if err != nil {
		return nil, err
	}
	checks := make(map[string]DeliveryCheck, len(raw.Checks))
	for name, chk := range raw.Checks {
		if !ValidDeliveryCheckName(name) {
			return nil, errors.New("invalid ACP project delivery checks config")
		}
		cmd, err := decodeDeliveryCheckCommand(chk.Command)
		if err != nil {
			return nil, err
		}
		if !ValidDeliveryCheckIsolation(chk.Isolation) {
			return nil, errors.New("invalid ACP project delivery checks config")
		}
		if !validRequiredTools(chk.RequiredTools) || !validRequiredRepoPaths(chk.RequiredPaths) {
			return nil, errors.New("invalid ACP project delivery checks config")
		}
		checks[name] = DeliveryCheck{
			Command:       cmd,
			Isolation:     chk.Isolation,
			RequiredTools: append([]string(nil), chk.RequiredTools...),
			RequiredPaths: append([]string(nil), chk.RequiredPaths...),
		}
	}
	if _, ok := checks[raw.Default]; !ok {
		return nil, errors.New("invalid ACP project delivery checks config")
	}
	return &DeliveryChecksConfig{
		Default:        raw.Default,
		TimeoutSeconds: timeout,
		Checks:         checks,
	}, nil
}

func validRequiredTools(tools []string) bool {
	if len(tools) > 32 {
		return false
	}
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		if len(tool) == 0 || len(tool) > 64 || !utf8.ValidString(tool) {
			return false
		}
		if strings.ContainsAny(tool, "/\\\x00") || tool == "." || tool == ".." {
			return false
		}
		for i := range len(tool) {
			if tool[i] <= 0x20 || tool[i] >= 0x7f {
				return false
			}
		}
		if _, dup := seen[tool]; dup {
			return false
		}
		seen[tool] = struct{}{}
	}
	return true
}

func validRequiredRepoPaths(paths []string) bool {
	if len(paths) > 32 {
		return false
	}
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if len(p) == 0 || len(p) > 256 || !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
			return false
		}
		if filepath.IsAbs(p) || strings.ContainsRune(p, '\\') {
			return false
		}
		clean := filepath.Clean(p)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean == ".git" || strings.HasPrefix(clean, ".git/") {
			return false
		}
		for i := range len(p) {
			if p[i] < 0x20 || p[i] == 0x7f {
				return false
			}
		}
		if _, dup := seen[clean]; dup {
			return false
		}
		seen[clean] = struct{}{}
	}
	return true
}

func (s *PlanningSkill) valid() bool {
	if s == nil {
		return true
	}
	if !validPlanningSkillName(s.Name) {
		return false
	}
	switch s.OnMissing {
	case PlanningSkillMissingBlock, PlanningSkillMissingFallback:
	default:
		return false
	}
	if s.File != "" && (!absolute(s.File) || s.File == "/") {
		return false
	}
	return true
}

func (p Profile) valid() bool {
	if len(p.Command) == 0 || !absolute(p.Command[0]) || !absolute(p.Home) || p.Model == "" {
		return false
	}
	if p.Level != nil && (p.Level.ID == "" || p.Level.ID == "model" || p.Level.Value == "") {
		return false
	}
	if !p.PlanningSkill.valid() {
		return false
	}
	if !validRequiredTools(p.RequiredTools) {
		return false
	}
	if !ValidArtelTransport(p.ArtelTransport) {
		return false
	}
	if len(p.Options) > MaxProfileOptions {
		return false
	}
	seen := make(map[string]struct{}, len(p.Options))
	for _, opt := range p.Options {
		if opt.ID == "" || opt.ID == "model" || opt.Value == "" {
			return false
		}
		if p.Level != nil && opt.ID == p.Level.ID {
			return false
		}
		if _, dup := seen[opt.ID]; dup {
			return false
		}
		seen[opt.ID] = struct{}{}
	}
	return true
}

func validReviewProfileName(name string) bool {
	if len(name) == 0 || len(name) > 64 || name[0] == '-' || name[0] == '.' {
		return false
	}
	for i := range len(name) {
		ch := name[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		if !isAlphaNum && ch != '.' && ch != '_' && ch != '-' {
			return false
		}
	}
	return true
}

func validCodexSandbox(mode string) bool {
	switch mode {
	case "read-only", "workspace-write", "danger-full-access":
		return true
	}
	return false
}

func (r *ReviewConfig) applyDefaults() {
	if r.TimeoutSeconds == 0 {
		r.TimeoutSeconds = DefaultReviewTimeoutSeconds
	}
	if r.MaxRounds == 0 {
		r.MaxRounds = DefaultReviewMaxRounds
	}
	if r.InitialProfile == "" {
		r.InitialProfile = DefaultReviewInitialProfile
	}
	if r.ConfirmProfile == "" {
		r.ConfirmProfile = DefaultReviewConfirmProfile
	}
	if r.CodexSandbox == "" {
		r.CodexSandbox = DefaultReviewCodexSandbox
	}
}

func (r *ReviewConfig) validTimeouts() bool {
	if r.TimeoutSeconds < 1 || r.TimeoutSeconds > MaxReviewTimeoutSeconds {
		return false
	}
	if r.IdleTimeoutSeconds < 0 || r.IdleTimeoutSeconds > r.TimeoutSeconds {
		return false
	}
	if r.HardTimeoutSeconds < 0 || r.HardTimeoutSeconds > r.TimeoutSeconds {
		return false
	}
	return r.IdleTimeoutSeconds == 0 || r.HardTimeoutSeconds == 0 || r.IdleTimeoutSeconds <= r.HardTimeoutSeconds
}

func (r *ReviewConfig) normalizeAndValidate() bool {
	if r == nil {
		return true
	}
	r.applyDefaults()
	if !absolute(r.Binary) || !absolute(r.ConfigDir) || !absolute(r.Home) || len(r.PathDirs) > 16 {
		return false
	}
	for _, dir := range r.PathDirs {
		if !absolute(dir) {
			return false
		}
	}
	if !r.validTimeouts() || r.MaxRounds < 1 || r.MaxRounds > MaxReviewMaxRounds || (r.AgyBin != "" && !absolute(r.AgyBin)) {
		return false
	}
	return validCodexSandbox(r.CodexSandbox) && validReviewProfileName(r.InitialProfile) && validReviewProfileName(r.ConfirmProfile)
}

func (p Profile) Key(cwd string) string {
	data, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(append(append(data, 0), cwd...)))
}

func parseMaxConcurrentRequests(raw json.RawMessage) (int, error) {
	if len(raw) == 0 {
		return DefaultMaxConcurrentRequests, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, errors.New("invalid ACP project concurrency limit")
	}
	var limit int
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&limit); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		return 0, errors.New("invalid ACP project concurrency limit")
	}
	if limit < 1 || limit > MaxConcurrentRequestsLimit {
		return 0, errors.New("invalid ACP project concurrency limit")
	}
	return limit, nil
}

func ReadConfig(path string) (Config, error) {
	var c Config
	data, err := local.ReadPrivateFile(path)
	if err != nil {
		return c, errors.New("ACP config must be a private absolute file")
	}
	var raw rawConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&raw); err != nil || d.Decode(&struct{}{}) != io.EOF {
		return c, errors.New("invalid ACP config JSON")
	}
	c.Artelctl = raw.Artelctl
	c.TurnTimeoutSeconds = raw.TurnTimeoutSeconds
	if c.TurnTimeoutSeconds == 0 {
		c.TurnTimeoutSeconds = 900
	}
	if err := validateConfigBounds(c, raw); err != nil {
		return Config{}, err
	}
	if err := parseConfigCatalog(&c, raw); err != nil {
		return Config{}, err
	}
	c.Projects = make(map[string]Project, len(raw.Projects))
	for id, rp := range raw.Projects {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || rp == nil {
			return Config{}, errors.New("invalid ACP project ID or role profile")
		}
		proj, err := resolveRawProject(rp, c)
		if err != nil {
			return Config{}, err
		}
		c.Projects[id] = proj
	}
	if err := validateResearchHomes(c); err != nil {
		return Config{}, err
	}
	return c, nil
}

func validateConfigBounds(c Config, raw rawConfig) error {
	if !absolute(c.Artelctl) || c.TurnTimeoutSeconds < 1 || c.TurnTimeoutSeconds > 3600 {
		return errors.New("invalid ACP executable, project count or timeout")
	}
	if len(raw.Projects) > MaxConfiguredProjects ||
		len(raw.Profiles) > MaxCatalogProfiles ||
		len(raw.ReviewProfiles) > MaxCatalogProfiles ||
		len(raw.ResearchProfiles) > MaxCatalogProfiles ||
		len(raw.DeliveryCheckProfiles) > MaxCatalogProfiles ||
		(len(raw.Projects) == 0 && len(raw.Profiles) == 0) {
		return errors.New("invalid ACP executable, project count or timeout")
	}
	return nil
}

func parseConfigCatalog(c *Config, raw rawConfig) error {
	if err := parseNamedRoleProfiles(c, raw.Profiles); err != nil {
		return err
	}
	if err := parseNamedReviewProfiles(c, raw.ReviewProfiles); err != nil {
		return err
	}
	if err := parseNamedResearchProfiles(c, raw.ResearchProfiles); err != nil {
		return err
	}
	return parseNamedDeliveryCheckProfiles(c, raw.DeliveryCheckProfiles)
}

func parseNamedRoleProfiles(c *Config, raw map[string]*Profile) error {
	if len(raw) == 0 {
		return nil
	}
	c.Profiles = make(map[string]Profile, len(raw))
	for name, p := range raw {
		if !domain.ValidProfileName(name) || p == nil || !p.valid() {
			return errors.New("invalid ACP named role profile")
		}
		c.Profiles[name] = cloneProfile(*p)
	}
	return nil
}

func parseNamedReviewProfiles(c *Config, raw map[string]*ReviewConfig) error {
	if len(raw) == 0 {
		return nil
	}
	c.ReviewProfiles = make(map[string]ReviewConfig, len(raw))
	for name, r := range raw {
		if !domain.ValidProfileName(name) || r == nil {
			return errors.New("invalid ACP named review profile")
		}
		copied := cloneReviewConfig(r)
		if !copied.normalizeAndValidate() {
			return errors.New("invalid ACP named review profile")
		}
		c.ReviewProfiles[name] = *copied
	}
	return nil
}

func parseNamedResearchProfiles(c *Config, raw map[string]*ResearchConfig) error {
	if len(raw) == 0 {
		return nil
	}
	c.ResearchProfiles = make(map[string]ResearchConfig, len(raw))
	for name, r := range raw {
		if !domain.ValidProfileName(name) {
			return errors.New("invalid ACP named research profile")
		}
		if err := validateResearchConfig(r, removedNamedResearchLandlockMsg, "invalid ACP named research profile"); err != nil {
			return err
		}
		c.ResearchProfiles[name] = *cloneResearchConfig(r)
	}
	return nil
}

func parseNamedDeliveryCheckProfiles(c *Config, raw map[string]*rawDeliveryChecksConfig) error {
	if len(raw) == 0 {
		return nil
	}
	c.DeliveryCheckProfiles = make(map[string]DeliveryChecksConfig, len(raw))
	for name, rawChecks := range raw {
		if !domain.ValidProfileName(name) || rawChecks == nil {
			return errors.New("invalid ACP named delivery checks profile")
		}
		parsed, err := parseDeliveryChecksConfig(rawChecks)
		if err != nil {
			return err
		}
		c.DeliveryCheckProfiles[name] = *parsed
	}
	return nil
}

func resolveRawRoleProfile(inline *Profile, refName string, catalog map[string]Profile) (Profile, *domain.ProfileRef, error) {
	if (inline != nil) == (refName != "") {
		return Profile{}, nil, errors.New("invalid ACP project ID or role profile")
	}
	if inline != nil {
		if !inline.valid() {
			return Profile{}, nil, errors.New("invalid ACP project ID or role profile")
		}
		return cloneProfile(*inline), nil, nil
	}
	if !domain.ValidProfileName(refName) {
		return Profile{}, nil, errors.New("invalid ACP project ID or role profile")
	}
	p, ok := catalog[refName]
	if !ok {
		return Profile{}, nil, errors.New("unknown ACP named role profile")
	}
	copied := cloneProfile(p)
	ref := &domain.ProfileRef{Name: refName, Version: copied.Version()}
	return copied, ref, nil
}

func resolveRawReview(inline *ReviewConfig, refName string, catalog map[string]ReviewConfig) (*ReviewConfig, *domain.ProfileRef, error) {
	if inline != nil && refName != "" {
		return nil, nil, errors.New("invalid ACP project ID or role profile")
	}
	if inline != nil {
		reviewCfg := cloneReviewConfig(inline)
		if !reviewCfg.normalizeAndValidate() {
			return nil, nil, errors.New("invalid ACP project ID or role profile")
		}
		return reviewCfg, nil, nil
	}
	if refName == "" {
		return nil, nil, nil
	}
	r, ok := catalog[refName]
	if !ok {
		return nil, nil, errors.New("unknown ACP named review profile")
	}
	reviewCfg := cloneReviewConfig(&r)
	return reviewCfg, &domain.ProfileRef{Name: refName, Version: reviewCfg.Version()}, nil
}

func resolveRawResearch(inline *ResearchConfig, refName string, catalog map[string]ResearchConfig) (*ResearchConfig, *domain.ProfileRef, error) {
	if inline != nil && refName != "" {
		return nil, nil, errors.New("invalid ACP research configuration")
	}
	if inline != nil {
		researchCfg := cloneResearchConfig(inline)
		if err := validateResearchConfig(researchCfg, removedInlineResearchLandlockMsg, "invalid ACP research configuration"); err != nil {
			return nil, nil, err
		}
		return researchCfg, nil, nil
	}
	if refName == "" {
		return nil, nil, nil
	}
	r, ok := catalog[refName]
	if !ok {
		return nil, nil, errors.New("unknown ACP named research profile")
	}
	researchCfg := cloneResearchConfig(&r)
	return researchCfg, &domain.ProfileRef{Name: refName, Version: researchCfg.Version()}, nil
}

func resolveRawDeliveryChecks(inline *rawDeliveryChecksConfig, refName string, catalog map[string]DeliveryChecksConfig) (*DeliveryChecksConfig, *domain.ProfileRef, error) {
	if inline != nil && refName != "" {
		return nil, nil, errors.New("invalid ACP project delivery checks config")
	}
	if inline != nil {
		deliveryChecks, err := parseDeliveryChecksConfig(inline)
		return deliveryChecks, nil, err
	}
	if refName == "" {
		return nil, nil, nil
	}
	d, ok := catalog[refName]
	if !ok {
		return nil, nil, errors.New("unknown ACP named delivery checks profile")
	}
	deliveryChecks := cloneDeliveryChecksConfig(&d)
	return deliveryChecks, &domain.ProfileRef{Name: refName, Version: deliveryChecks.Version()}, nil
}

func resolveRawProject(rp *rawProject, c Config) (Project, error) {
	var (
		coord    Profile
		coordRef *domain.ProfileRef
		err      error
	)
	if rp.Coordinator != nil || rp.CoordinatorProfile != "" {
		coord, coordRef, err = resolveRawRoleProfile(rp.Coordinator, rp.CoordinatorProfile, c.Profiles)
		if err != nil {
			return Project{}, err
		}
	}
	dev, devRef, err := resolveRawRoleProfile(rp.Developer, rp.DeveloperProfile, c.Profiles)
	if err != nil {
		return Project{}, err
	}
	reviewCfg, reviewRef, err := resolveRawReview(rp.Review, rp.ReviewProfile, c.ReviewProfiles)
	if err != nil {
		return Project{}, err
	}
	researchCfg, researchRef, err := resolveRawResearch(rp.Research, rp.ResearchProfile, c.ResearchProfiles)
	if err != nil {
		return Project{}, err
	}
	deliveryChecks, checksRef, err := resolveRawDeliveryChecks(rp.DeliveryChecks, rp.DeliveryCheckProfile, c.DeliveryCheckProfiles)
	if err != nil {
		return Project{}, err
	}
	limit, err := parseMaxConcurrentRequests(rp.MaxConcurrentRequests)
	if err != nil {
		return Project{}, err
	}
	return Project{
		Coordinator:           coord,
		Developer:             dev,
		Review:                reviewCfg,
		Research:              researchCfg,
		DeliveryChecks:        deliveryChecks,
		MaxConcurrentRequests: limit,
		ProfileRefs: ProjectProfileRefs{
			Coordinator:    coordRef,
			Developer:      devRef,
			Review:         reviewRef,
			Research:       researchRef,
			DeliveryChecks: checksRef,
		},
	}, nil
}

type researchHomeEntry struct {
	key  string
	home string
}

func collectNonResearchHomes(c Config) []string {
	nonResearchRoots := make([]string, 0, len(c.Profiles)+2*len(c.ReviewProfiles)+4*len(c.Projects))
	for _, p := range c.Profiles {
		if p.Home != "" {
			nonResearchRoots = append(nonResearchRoots, p.Home)
		}
	}
	for _, r := range c.ReviewProfiles {
		nonResearchRoots = append(nonResearchRoots, r.Home, r.ConfigDir)
	}
	for _, proj := range c.Projects {
		if proj.Coordinator.Home != "" {
			nonResearchRoots = append(nonResearchRoots, proj.Coordinator.Home)
		}
		if proj.Developer.Home != "" {
			nonResearchRoots = append(nonResearchRoots, proj.Developer.Home)
		}
		if proj.Review != nil {
			nonResearchRoots = append(nonResearchRoots, proj.Review.Home, proj.Review.ConfigDir)
		}
	}
	return nonResearchRoots
}

func validateResearchHomes(c Config) error {
	nonResearchRoots := collectNonResearchHomes(c)

	researchEntries := make([]researchHomeEntry, 0, len(c.ResearchProfiles)+len(c.Projects))
	seenNamed := make(map[string]struct{}, len(c.ResearchProfiles))
	for name, r := range c.ResearchProfiles {
		if r.Profile != nil {
			key := "named:" + name
			seenNamed[key] = struct{}{}
			researchEntries = append(researchEntries, researchHomeEntry{key: key, home: r.Profile.Home})
		}
	}
	for id, proj := range c.Projects {
		if proj.Research == nil || proj.Research.Profile == nil {
			continue
		}
		if proj.ProfileRefs.Research != nil {
			key := "named:" + proj.ProfileRefs.Research.Name
			if _, ok := seenNamed[key]; ok {
				continue
			}
			seenNamed[key] = struct{}{}
			researchEntries = append(researchEntries, researchHomeEntry{key: key, home: proj.Research.Profile.Home})
			continue
		}
		researchEntries = append(researchEntries, researchHomeEntry{key: "inline:" + id, home: proj.Research.Profile.Home})
	}

	for i, a := range researchEntries {
		if overlapsAnyPath(a.home, nonResearchRoots) {
			return errors.New("ACP research HOME overlaps another configured private path")
		}
		for j, b := range researchEntries {
			if i == j || a.key == b.key {
				continue
			}
			if overlapsAnyPath(a.home, []string{b.home}) {
				return errors.New("ACP research HOME overlaps another configured private path")
			}
		}
	}
	return nil
}
