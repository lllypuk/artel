package acp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/lllypuk/artel/internal/domain"
)

// ProjectProfileRefs records optional trusted catalog references used to
// materialize one Project configuration.
type ProjectProfileRefs struct {
	Coordinator    *domain.ProfileRef
	Developer      *domain.ProfileRef
	Review         *domain.ProfileRef
	Research       *domain.ProfileRef
	DeliveryChecks *domain.ProfileRef
}

// Version returns the canonical SHA-256 content digest for p.
// Empty options (nil and []) normalize identically to nil; any change to
// command, home, model, level, non-empty options, or planning skill produces a
// distinct version digest.
func (p Profile) Version() string {
	normalized := cloneProfile(p)
	if len(normalized.Options) == 0 {
		normalized.Options = nil
	}
	data, _ := json.Marshal(normalized)
	return domainTaggedDigest("artel.acp.profile.v1\x00", data)
}

// Version returns the canonical SHA-256 content digest for r after applying
// default values for omitted fields.
func (r ReviewConfig) Version() string {
	normalized := cloneReviewConfig(&r)
	normalized.applyDefaults()
	if len(normalized.PathDirs) == 0 {
		normalized.PathDirs = nil
	}
	data, _ := json.Marshal(normalized)
	return domainTaggedDigest("artel.acp.review.v1\x00", data)
}

// Version returns the canonical SHA-256 content digest for r after normalizing
// the effective research mode and treating empty profile options (nil and [])
// identically.
func (r ResearchConfig) Version() string {
	normalized := cloneResearchConfig(&r)
	normalized.Mode = normalized.EffectiveMode()
	if normalized.Profile != nil && len(normalized.Profile.Options) == 0 {
		normalized.Profile.Options = nil
	}
	data, _ := json.Marshal(normalized)
	return domainTaggedDigest("artel.acp.research.v1\x00", data)
}

// Version returns the canonical SHA-256 content digest for d after applying the
// default timeout when unset.
func (d DeliveryChecksConfig) Version() string {
	normalized := cloneDeliveryChecksConfig(&d)
	if normalized.TimeoutSeconds == 0 {
		normalized.TimeoutSeconds = DefaultDeliveryCheckTimeoutSeconds
	}
	data, _ := json.Marshal(normalized)
	return domainTaggedDigest("artel.acp.delivery_checks.v1\x00", data)
}

func domainTaggedDigest(tag string, payload []byte) string {
	buf := make([]byte, 0, len(tag)+len(payload))
	buf = append(buf, tag...)
	buf = append(buf, payload...)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

func cloneProfileRef(ref *domain.ProfileRef) *domain.ProfileRef {
	if ref == nil {
		return nil
	}
	copied := *ref
	return &copied
}

func cloneProfile(p Profile) Profile {
	out := p
	out.Command = slices.Clone(p.Command)
	if p.Level != nil {
		l := *p.Level
		out.Level = &l
	}
	out.Options = slices.Clone(p.Options)
	if p.PlanningSkill != nil {
		ps := *p.PlanningSkill
		out.PlanningSkill = &ps
	}
	out.RequiredTools = slices.Clone(p.RequiredTools)
	return out
}

func cloneReviewConfig(r *ReviewConfig) *ReviewConfig {
	if r == nil {
		return nil
	}
	out := *r
	out.PathDirs = slices.Clone(r.PathDirs)
	return &out
}

func cloneResearchConfig(r *ResearchConfig) *ResearchConfig {
	if r == nil {
		return nil
	}
	out := *r
	if r.Profile != nil {
		p := cloneProfile(*r.Profile)
		out.Profile = &p
	}
	if r.SandboxOption != nil {
		opt := *r.SandboxOption
		out.SandboxOption = &opt
	}
	return &out
}

func cloneDeliveryChecksConfig(d *DeliveryChecksConfig) *DeliveryChecksConfig {
	if d == nil {
		return nil
	}
	out := &DeliveryChecksConfig{
		Default:        d.Default,
		TimeoutSeconds: d.TimeoutSeconds,
	}
	if len(d.Checks) > 0 {
		out.Checks = make(map[string]DeliveryCheck, len(d.Checks))
		for name, chk := range d.Checks {
			out.Checks[name] = DeliveryCheck{
				Command:       slices.Clone(chk.Command),
				Isolation:     chk.Isolation,
				RequiredTools: slices.Clone(chk.RequiredTools),
				RequiredPaths: slices.Clone(chk.RequiredPaths),
			}
		}
	}
	return out
}

func cloneProject(p Project) Project {
	return Project{
		Coordinator:           cloneProfile(p.Coordinator),
		Developer:             cloneProfile(p.Developer),
		Review:                cloneReviewConfig(p.Review),
		Research:              cloneResearchConfig(p.Research),
		DeliveryChecks:        cloneDeliveryChecksConfig(p.DeliveryChecks),
		MaxConcurrentRequests: p.MaxConcurrentRequests,
		ProfileRefs: ProjectProfileRefs{
			Coordinator:    cloneProfileRef(p.ProfileRefs.Coordinator),
			Developer:      cloneProfileRef(p.ProfileRefs.Developer),
			Review:         cloneProfileRef(p.ProfileRefs.Review),
			Research:       cloneProfileRef(p.ProfileRefs.Research),
			DeliveryChecks: cloneProfileRef(p.ProfileRefs.DeliveryChecks),
		},
	}
}

// CloneConfig returns a deep copy of cfg.
func CloneConfig(cfg Config) Config {
	out := Config{
		Artelctl:           cfg.Artelctl,
		TurnTimeoutSeconds: cfg.TurnTimeoutSeconds,
	}
	if len(cfg.Profiles) > 0 {
		out.Profiles = make(map[string]Profile, len(cfg.Profiles))
		for name, p := range cfg.Profiles {
			out.Profiles[name] = cloneProfile(p)
		}
	}
	if len(cfg.ReviewProfiles) > 0 {
		out.ReviewProfiles = make(map[string]ReviewConfig, len(cfg.ReviewProfiles))
		for name, r := range cfg.ReviewProfiles {
			out.ReviewProfiles[name] = *cloneReviewConfig(&r)
		}
	}
	if len(cfg.ResearchProfiles) > 0 {
		out.ResearchProfiles = make(map[string]ResearchConfig, len(cfg.ResearchProfiles))
		for name, r := range cfg.ResearchProfiles {
			out.ResearchProfiles[name] = *cloneResearchConfig(&r)
		}
	}
	if len(cfg.DeliveryCheckProfiles) > 0 {
		out.DeliveryCheckProfiles = make(map[string]DeliveryChecksConfig, len(cfg.DeliveryCheckProfiles))
		for name, d := range cfg.DeliveryCheckProfiles {
			out.DeliveryCheckProfiles[name] = *cloneDeliveryChecksConfig(&d)
		}
	}
	if cfg.Projects != nil {
		out.Projects = make(map[string]Project, len(cfg.Projects))
		for id, p := range cfg.Projects {
			out.Projects[id] = cloneProject(p)
		}
	}
	return out
}

// BindingIssueCode classifies why a durable project ACP binding could not be
// resolved against the currently loaded trusted catalog.
type BindingIssueCode string

const (
	BindingIssueInvalidRecord           BindingIssueCode = "acp_binding_invalid"
	BindingIssueProjectNotFound         BindingIssueCode = "acp_binding_project_not_found"
	BindingIssueRootMismatch            BindingIssueCode = "acp_binding_root_mismatch"
	BindingIssueStaticConflict          BindingIssueCode = "acp_binding_static_conflict"
	BindingIssueProfileMissing          BindingIssueCode = "acp_binding_profile_missing"
	BindingIssueProfileVersionMismatch  BindingIssueCode = "acp_binding_profile_version_mismatch"
	BindingIssueResearchHomeOverlap     BindingIssueCode = "acp_binding_research_home_overlap"
	BindingIssueRepoIdentityUnavailable BindingIssueCode = "acp_binding_repo_identity_unavailable"
	BindingIssueRepoCommonDirMismatch   BindingIssueCode = "acp_binding_repo_common_dir_mismatch"
	BindingIssueObjectFormatMismatch    BindingIssueCode = "acp_binding_object_format_mismatch"
)

// BindingIssue is a sanitized, path-free and profile-name-free diagnostic for
// one binding verification failure.
type BindingIssue struct {
	Code    BindingIssueCode
	Role    string
	Message string
}

// ResolvedConfig is the verified runtime configuration obtained by combining
// static --acp-config projects with durable SQLite bindings checked against
// the loaded trusted profile catalog.
type ResolvedConfig struct {
	// CatalogReviews preserves pending rounds only for startup reconciliation.
	// A matching reviewer alone never authorizes claims.
	CatalogReviews map[string]bool `json:"-"`
	// CatalogDeliveryChecks preserves queued acceptance checks only for
	// startup reconciliation (including archived/pending-identity projects).
	// A matching delivery-checks binding alone never authorizes claims.
	CatalogDeliveryChecks map[string]bool `json:"-"`
	// PendingIdentity holds catalog-verified bindings awaiting a live Git
	// check. They retain their queued work but cannot authorize execution.
	PendingIdentity map[string]domain.ProjectACPBinding `json:"-"`
	Config          Config
	BoundProjects   map[string]domain.ProjectACPBinding
	BindingIssues   map[string][]BindingIssue
}

// ResolveBindings verifies every durable binding against projects and base's
// trusted named profile catalog. Any binding whose referenced profile is
// missing or changed fails closed without silent substitution, while healthy
// projects continue resolving normally.
func ResolveBindings(base Config, projects map[string]domain.Project, bindings []domain.ProjectACPBinding) ResolvedConfig {
	resolved := ResolvedConfig{
		Config:        CloneConfig(base),
		BoundProjects: make(map[string]domain.ProjectACPBinding),
		BindingIssues: make(map[string][]BindingIssue),
	}
	if resolved.Config.Projects == nil {
		resolved.Config.Projects = make(map[string]Project)
	}
	for _, b := range bindings {
		if err := domain.ValidateProjectACPBinding(b); err != nil {
			resolved.BindingIssues[b.ProjectID] = []BindingIssue{{
				Code:    BindingIssueInvalidRecord,
				Message: "stored project ACP binding record is invalid",
			}}
			continue
		}
		proj, found := projects[b.ProjectID]
		if !found {
			resolved.BindingIssues[b.ProjectID] = []BindingIssue{{
				Code:    BindingIssueProjectNotFound,
				Message: "stored project ACP binding references an unknown project",
			}}
			continue
		}
		// A pending round must survive a paused registration. This marker
		// does not activate a worker or authorize a claim.
		if b.Review != nil {
			if reviewer, ok := base.ReviewProfiles[b.Review.Name]; ok && reviewer.Version() == b.Review.Version {
				if resolved.CatalogReviews == nil {
					resolved.CatalogReviews = make(map[string]bool)
				}
				resolved.CatalogReviews[b.ProjectID] = true
			}
		}
		if b.DeliveryChecks != nil {
			if dc, ok := base.DeliveryCheckProfiles[b.DeliveryChecks.Name]; ok && dc.Version() == b.DeliveryChecks.Version {
				if resolved.CatalogDeliveryChecks == nil {
					resolved.CatalogDeliveryChecks = make(map[string]bool)
				}
				resolved.CatalogDeliveryChecks[b.ProjectID] = true
			}
		}
		if proj.Archived {
			delete(resolved.Config.Projects, b.ProjectID)
			continue
		}
		if _, hasStatic := base.Projects[b.ProjectID]; hasStatic {
			delete(resolved.Config.Projects, b.ProjectID)
			resolved.BindingIssues[b.ProjectID] = []BindingIssue{{
				Code:    BindingIssueStaticConflict,
				Message: "project has both static ACP configuration and a durable profile binding; remove duplicate configuration",
			}}
			continue
		}
		if b.CanonicalRoot != proj.RootPath {
			resolved.BindingIssues[b.ProjectID] = []BindingIssue{{
				Code:    BindingIssueRootMismatch,
				Message: "stored project ACP binding root does not match registered project root",
			}}
			continue
		}
		mat, issues := materializeBinding(base, b)
		if len(issues) > 0 {
			resolved.BindingIssues[b.ProjectID] = issues
			continue
		}
		candidate := CloneConfig(resolved.Config)
		candidate.Projects[b.ProjectID] = mat
		if err := validateResearchHomes(candidate); err != nil {
			resolved.BindingIssues[b.ProjectID] = []BindingIssue{{
				Code:    BindingIssueResearchHomeOverlap,
				Role:    "research",
				Message: "bound research profile HOME overlaps another configured private path",
			}}
			continue
		}
		resolved.Config.Projects[b.ProjectID] = mat
		resolved.BoundProjects[b.ProjectID] = b
	}
	return resolved
}

// ValidateCandidateBinding verifies one candidate durable binding against base's
// trusted named profile catalog and existingProjects without mutating state.
// It rejects static project conflicts, missing/drifted profiles, and research
// HOME overlaps.
func ValidateCandidateBinding(base Config, existingProjects map[string]Project, b domain.ProjectACPBinding) (Project, []BindingIssue) {
	if b.ProjectID != "" {
		if _, hasStatic := base.Projects[b.ProjectID]; hasStatic {
			return Project{}, []BindingIssue{{
				Code:    BindingIssueStaticConflict,
				Message: "project is statically configured in --acp-config and cannot be rebound",
			}}
		}
	}
	mat, issues := materializeBinding(base, b)
	if len(issues) > 0 {
		return Project{}, issues
	}
	candidate := CloneConfig(base)
	if candidate.Projects == nil {
		candidate.Projects = make(map[string]Project, len(existingProjects)+1)
	}
	for id, proj := range existingProjects {
		candidate.Projects[id] = cloneProject(proj)
	}
	projKey := b.ProjectID
	if projKey == "" {
		projKey = "candidate"
	}
	candidate.Projects[projKey] = mat
	if err := validateResearchHomes(candidate); err != nil {
		return Project{}, []BindingIssue{{
			Code:    BindingIssueResearchHomeOverlap,
			Role:    "research",
			Message: "bound research profile HOME overlaps another configured private path",
		}}
	}
	return mat, nil
}

func materializeBinding(base Config, b domain.ProjectACPBinding) (Project, []BindingIssue) {
	var issues []BindingIssue
	var (
		coord    Profile
		coordRef *domain.ProfileRef
		ok       = true
	)
	if b.HasCoordinator() {
		coord, ok = resolveRoleBinding(base.Profiles, b.Coordinator, "coordinator", &issues)
		coordRef = cloneProfileRef(&b.Coordinator)
	}
	dev, devOK := resolveRoleBinding(base.Profiles, b.Developer, "developer", &issues)

	var reviewCfg *ReviewConfig
	if b.Review != nil {
		if r, exists := base.ReviewProfiles[b.Review.Name]; !exists {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileMissing,
				Role:    "review",
				Message: "bound review profile is missing from loaded ACP catalog",
			})
		} else if r.Version() != b.Review.Version {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileVersionMismatch,
				Role:    "review",
				Message: "bound review profile version does not match loaded ACP catalog; profile was not substituted",
			})
		} else {
			reviewCfg = cloneReviewConfig(&r)
		}
	}

	var researchCfg *ResearchConfig
	if b.Research != nil {
		if r, exists := base.ResearchProfiles[b.Research.Name]; !exists {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileMissing,
				Role:    "research",
				Message: "bound research profile is missing from loaded ACP catalog",
			})
		} else if r.Version() != b.Research.Version {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileVersionMismatch,
				Role:    "research",
				Message: "bound research profile version does not match loaded ACP catalog; profile was not substituted",
			})
		} else {
			researchCfg = cloneResearchConfig(&r)
		}
	}

	var checksCfg *DeliveryChecksConfig
	if b.DeliveryChecks != nil {
		if d, exists := base.DeliveryCheckProfiles[b.DeliveryChecks.Name]; !exists {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileMissing,
				Role:    "delivery_checks",
				Message: "bound delivery checks profile is missing from loaded ACP catalog",
			})
		} else if d.Version() != b.DeliveryChecks.Version {
			issues = append(issues, BindingIssue{
				Code:    BindingIssueProfileVersionMismatch,
				Role:    "delivery_checks",
				Message: "bound delivery checks profile version does not match loaded ACP catalog; profile was not substituted",
			})
		} else {
			checksCfg = cloneDeliveryChecksConfig(&d)
		}
	}

	if !ok || !devOK || len(issues) > 0 {
		return Project{}, issues
	}

	return Project{
		Coordinator:           coord,
		Developer:             dev,
		Review:                reviewCfg,
		Research:              researchCfg,
		DeliveryChecks:        checksCfg,
		MaxConcurrentRequests: b.MaxConcurrentRequests,
		ProfileRefs: ProjectProfileRefs{
			Coordinator:    coordRef,
			Developer:      cloneProfileRef(&b.Developer),
			Review:         cloneProfileRef(b.Review),
			Research:       cloneProfileRef(b.Research),
			DeliveryChecks: cloneProfileRef(b.DeliveryChecks),
		},
	}, nil
}

func resolveRoleBinding(profiles map[string]Profile, ref domain.ProfileRef, role string, issues *[]BindingIssue) (Profile, bool) {
	p, exists := profiles[ref.Name]
	if !exists {
		*issues = append(*issues, BindingIssue{
			Code:    BindingIssueProfileMissing,
			Role:    role,
			Message: "bound " + role + " profile is missing from loaded ACP catalog",
		})
		return Profile{}, false
	}
	if p.Version() != ref.Version {
		*issues = append(*issues, BindingIssue{
			Code:    BindingIssueProfileVersionMismatch,
			Role:    role,
			Message: "bound " + role + " profile version does not match loaded ACP catalog; profile was not substituted",
		})
		return Profile{}, false
	}
	return cloneProfile(p), true
}

// VerifyRoleProfileBinding checks at dispatch time that profile still matches
// the durable binding version pinned for role ("coordinator" or "developer").
func VerifyRoleProfileBinding(role string, profile Profile, binding domain.ProjectACPBinding) error {
	var want domain.ProfileRef
	switch role {
	case domain.Coordinator:
		if !binding.HasCoordinator() {
			return errors.New("project has no bound coordinator profile")
		}
		want = binding.Coordinator
	default:
		want = binding.Developer
	}
	if profile.Version() != want.Version {
		return errors.New("bound ACP profile version mismatch")
	}
	return nil
}

// VerifyReviewProfileBinding checks at dispatch time that cfg still matches
// the durable review profile version pinned in binding.
func VerifyReviewProfileBinding(cfg *ReviewConfig, binding domain.ProjectACPBinding) error {
	if binding.Review == nil {
		if cfg != nil {
			return errors.New("bound review profile mismatch")
		}
		return nil
	}
	if cfg == nil || cfg.Version() != binding.Review.Version {
		return errors.New("bound review profile version mismatch")
	}
	return nil
}

// VerifyResearchProfileBinding checks at dispatch time that project's research
// and optional coordinator profiles still match the durable binding versions.
func VerifyResearchProfileBinding(proj Project, binding domain.ProjectACPBinding) error {
	if binding.HasCoordinator() != proj.HasCoordinator() {
		return errors.New("bound coordinator profile presence mismatch")
	}
	if binding.HasCoordinator() && proj.Coordinator.Version() != binding.Coordinator.Version {
		return errors.New("bound coordinator profile version mismatch")
	}
	if binding.Research == nil {
		if proj.Research != nil {
			return errors.New("bound research profile mismatch")
		}
		return nil
	}
	if proj.Research == nil || proj.Research.Version() != binding.Research.Version {
		return errors.New("bound research profile version mismatch")
	}
	return nil
}

// VerifyDeliveryChecksProfileBinding checks at dispatch time that cfg still
// matches the durable delivery checks profile version pinned in binding.
func VerifyDeliveryChecksProfileBinding(cfg *DeliveryChecksConfig, binding domain.ProjectACPBinding) error {
	if binding.DeliveryChecks == nil {
		if cfg != nil {
			return errors.New("bound delivery checks profile mismatch")
		}
		return nil
	}
	if cfg == nil || cfg.Version() != binding.DeliveryChecks.Version {
		return errors.New("bound delivery checks profile version mismatch")
	}
	return nil
}

// CloneBindingIssues returns a defensive copy of issues keyed by project ID.
func CloneBindingIssues(issues map[string][]BindingIssue) map[string][]BindingIssue {
	if len(issues) == 0 {
		return nil
	}
	out := make(map[string][]BindingIssue, len(issues))
	for id, list := range issues {
		out[id] = slices.Clone(list)
	}
	return out
}

// SafeRoleProfileSummary exposes only privacy-safe metadata for a catalog role
// profile (never command paths, arguments, HOME directories, or skills).
type SafeRoleProfileSummary struct {
	Name       string  `json:"name"`
	Version    string  `json:"version"`
	Adapter    *string `json:"adapter,omitempty"`
	Model      *string `json:"model,omitempty"`
	LevelID    *string `json:"level_id,omitempty"`
	LevelValue *string `json:"level_value,omitempty"`
}

// SafeReviewProfileSummary exposes only privacy-safe defaults for a catalog
// review profile (never binary, config_dir, home, path_dirs, or agy_bin).
type SafeReviewProfileSummary struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	MaxRounds      int    `json:"max_rounds"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	CodexSandbox   string `json:"codex_sandbox"`
}

// SafeResearchProfileSummary exposes only the name, version, and isolation mode.
type SafeResearchProfileSummary struct {
	Name    string       `json:"name"`
	Version string       `json:"version"`
	Mode    ResearchMode `json:"mode"`
}

// SafeDeliveryCheckProfileSummary exposes only names and timeout without commands.
type SafeDeliveryCheckProfileSummary struct {
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	Default        string   `json:"default"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	CheckNames     []string `json:"check_names"`
}

// SafeCatalogSummary is a sanitized summary of the loaded named profile catalog.
type SafeCatalogSummary struct {
	Profiles              []SafeRoleProfileSummary          `json:"profiles"`
	ReviewProfiles        []SafeReviewProfileSummary        `json:"review_profiles"`
	ResearchProfiles      []SafeResearchProfileSummary      `json:"research_profiles"`
	DeliveryCheckProfiles []SafeDeliveryCheckProfileSummary `json:"delivery_check_profiles"`
}

// SummarizeCatalog returns a deterministically sorted, privacy-safe summary of
// all named profiles in cfg.
func SummarizeCatalog(cfg Config) SafeCatalogSummary {
	out := SafeCatalogSummary{
		Profiles:              make([]SafeRoleProfileSummary, 0, len(cfg.Profiles)),
		ReviewProfiles:        make([]SafeReviewProfileSummary, 0, len(cfg.ReviewProfiles)),
		ResearchProfiles:      make([]SafeResearchProfileSummary, 0, len(cfg.ResearchProfiles)),
		DeliveryCheckProfiles: make([]SafeDeliveryCheckProfileSummary, 0, len(cfg.DeliveryCheckProfiles)),
	}
	for _, name := range sortedMapKeys(cfg.Profiles) {
		p := cfg.Profiles[name]
		meta := p.SafeMeta("")
		out.Profiles = append(out.Profiles, SafeRoleProfileSummary{
			Name:       name,
			Version:    p.Version(),
			Adapter:    SafeCommandAdapter(p.Command),
			Model:      meta.Model,
			LevelID:    meta.LevelID,
			LevelValue: meta.LevelValue,
		})
	}
	for _, name := range sortedMapKeys(cfg.ReviewProfiles) {
		rawRev := cfg.ReviewProfiles[name]
		r := cloneReviewConfig(&rawRev)
		r.applyDefaults()
		out.ReviewProfiles = append(out.ReviewProfiles, SafeReviewProfileSummary{
			Name:           name,
			Version:        r.Version(),
			MaxRounds:      r.MaxRounds,
			TimeoutSeconds: r.TimeoutSeconds,
			CodexSandbox:   r.CodexSandbox,
		})
	}
	for _, name := range sortedMapKeys(cfg.ResearchProfiles) {
		r := cfg.ResearchProfiles[name]
		out.ResearchProfiles = append(out.ResearchProfiles, SafeResearchProfileSummary{
			Name:    name,
			Version: r.Version(),
			Mode:    r.EffectiveMode(),
		})
	}
	for _, name := range sortedMapKeys(cfg.DeliveryCheckProfiles) {
		d := cfg.DeliveryCheckProfiles[name]
		timeout := d.TimeoutSeconds
		if timeout == 0 {
			timeout = DefaultDeliveryCheckTimeoutSeconds
		}
		out.DeliveryCheckProfiles = append(out.DeliveryCheckProfiles, SafeDeliveryCheckProfileSummary{
			Name:           name,
			Version:        d.Version(),
			Default:        d.Default,
			TimeoutSeconds: timeout,
			CheckNames:     sortedMapKeys(d.Checks),
		})
	}
	return out
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}
