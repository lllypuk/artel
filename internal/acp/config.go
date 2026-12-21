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

	"github.com/lllypuk/artel/internal/local"
)

const (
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
	MaxDeliveryCheckTimeoutSeconds     = 60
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
	ResearchNative   ResearchMode = "native"
	ResearchLandlock ResearchMode = "landlock"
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
	switch r.EffectiveMode() {
	case ResearchLandlock:
		return !r.TrustedAdapter && r.Profile == nil && r.SandboxOption == nil && r.PolicyFile == ""
	case ResearchNative:
		return r.ValidNative()
	default:
		return false
	}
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

type Profile struct {
	Command       []string       `json:"command"`
	Home          string         `json:"home"`
	Model         string         `json:"model"`
	Level         *Level         `json:"level,omitempty"`
	Options       []Option       `json:"options,omitempty"`
	PlanningSkill *PlanningSkill `json:"planning_skill,omitempty"`
}

// ReviewConfig configures the trusted local revmux execution environment for a
// project whose autonomous requests require external review.
type ReviewConfig struct {
	Binary         string   `json:"binary"`
	ConfigDir      string   `json:"config_dir"`
	Home           string   `json:"home"`
	PathDirs       []string `json:"path_dirs,omitempty"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
	InitialProfile string   `json:"initial_profile,omitempty"`
	ConfirmProfile string   `json:"confirm_profile,omitempty"`
	MaxRounds      int      `json:"max_rounds,omitempty"`
	AgyBin         string   `json:"agy_bin,omitempty"`
	CodexSandbox   string   `json:"codex_sandbox,omitempty"`
}

// DeliveryCheck configures one named trusted local check command with a fixed
// argument vector (no shell, no caller-supplied parameters).
type DeliveryCheck struct {
	Command []string `json:"command"`
}

// DeliveryChecksConfig configures named trusted local checks for assembled
// delivery units of one project.
type DeliveryChecksConfig struct {
	Default        string                   `json:"default"`
	TimeoutSeconds int                      `json:"timeout_seconds,omitempty"`
	Checks         map[string]DeliveryCheck `json:"checks"`
}

type rawDeliveryCheck struct {
	Command []json.RawMessage `json:"command"`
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
	Coordinator           Profile                  `json:"coordinator"`
	Developer             Profile                  `json:"developer"`
	Review                *ReviewConfig            `json:"review,omitempty"`
	Research              *ResearchConfig          `json:"research,omitempty"`
	DeliveryChecks        *rawDeliveryChecksConfig `json:"delivery_checks,omitempty"`
	MaxConcurrentRequests json.RawMessage          `json:"max_concurrent_requests,omitempty"`
}

type rawConfig struct {
	Artelctl           string                `json:"artelctl"`
	TurnTimeoutSeconds int                   `json:"turn_timeout_seconds"`
	Projects           map[string]rawProject `json:"projects"`
}

type Config struct {
	Artelctl           string             `json:"artelctl"`
	TurnTimeoutSeconds int                `json:"turn_timeout_seconds"`
	Projects           map[string]Project `json:"projects"`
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
	if len(name) == 0 || len(name) > MaxDeliveryCheckNameBytes || strings.Contains(name, "..") {
		return false
	}
	return safeIdentifierSegment(name)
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
		checks[name] = DeliveryCheck{Command: cmd}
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
	if r.TimeoutSeconds < 1 || r.TimeoutSeconds > MaxReviewTimeoutSeconds ||
		r.MaxRounds < 1 || r.MaxRounds > MaxReviewMaxRounds ||
		(r.AgyBin != "" && !absolute(r.AgyBin)) {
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
	if !absolute(c.Artelctl) || c.TurnTimeoutSeconds < 1 || c.TurnTimeoutSeconds > 3600 || len(raw.Projects) == 0 || len(raw.Projects) > 64 {
		return c, errors.New("invalid ACP executable, project count or timeout")
	}
	c.Projects = make(map[string]Project, len(raw.Projects))
	for id, rp := range raw.Projects {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || !rp.Coordinator.valid() || !rp.Developer.valid() || !rp.Review.normalizeAndValidate() {
			return c, errors.New("invalid ACP project ID or role profile")
		}
		if !rp.Research.valid() {
			return c, errors.New("invalid ACP research configuration")
		}
		limit, err := parseMaxConcurrentRequests(rp.MaxConcurrentRequests)
		if err != nil {
			return c, err
		}
		deliveryChecks, err := parseDeliveryChecksConfig(rp.DeliveryChecks)
		if err != nil {
			return c, err
		}
		c.Projects[id] = Project{
			Coordinator:           rp.Coordinator,
			Developer:             rp.Developer,
			Review:                rp.Review,
			Research:              rp.Research,
			DeliveryChecks:        deliveryChecks,
			MaxConcurrentRequests: limit,
		}
	}
	return c, validateResearchHomes(c.Projects)
}

func validateResearchHomes(projects map[string]Project) error {
	for id, p := range projects {
		if p.Research == nil || p.Research.Profile == nil {
			continue
		}
		home := p.Research.Profile.Home
		for otherID, other := range projects {
			if overlapsAnyPath(home, otherResearchPrivateRoots(id != otherID, other)) {
				return errors.New("ACP research HOME overlaps another configured private path")
			}
		}
	}
	return nil
}

func otherResearchPrivateRoots(includeResearch bool, p Project) []string {
	roots := []string{p.Coordinator.Home, p.Developer.Home}
	if p.Review != nil {
		roots = append(roots, p.Review.Home, p.Review.ConfigDir)
	}
	if includeResearch && p.Research != nil && p.Research.Profile != nil {
		roots = append(roots, p.Research.Profile.Home)
	}
	return roots
}
