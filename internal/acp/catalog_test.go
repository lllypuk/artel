package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

func writePrivateConfig(t *testing.T, raw string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "acp.json")
	if err := local.WritePrivateFile(path, []byte(raw), false); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadConfigNamedProfileCatalogAndZeroProjects(t *testing.T) {
	catalogOnly := `{
		"artelctl": "/test/artelctl",
		"profiles": {
			"codex-coord": {"command": ["/test/codex-acp"], "home": "/test/coord-home", "model": "gpt-5.4"},
			"agy-dev": {"command": ["/test/agy-acp"], "home": "/test/dev-home", "model": "gemini-neon"}
		},
		"review_profiles": {
			"revmux-std": {"binary": "/test/revmux", "config_dir": "/test/rev-cfg", "home": "/test/rev-home"}
		},
		"research_profiles": {
			"research-native": {
				"mode": "native",
				"trusted_adapter": true,
				"profile": {"command": ["/test/codex-acp"], "home": "/test/res-home", "model": "gpt-5.4"},
				"sandbox_option": {"id": "mode", "value": "read-only"},
				"policy_file": "/test/res-home/policy.toml"
			}
		},
		"delivery_check_profiles": {
			"go-std": {"default": "test", "checks": {"test": {"command": ["/usr/bin/go", "test", "./..."]}}}
		}
	}`
	cfg, err := ReadConfig(writePrivateConfig(t, catalogOnly))
	if err != nil {
		t.Fatalf("catalog-only config rejected: %v", err)
	}
	if len(cfg.Projects) != 0 || len(cfg.Profiles) != 2 || len(cfg.ReviewProfiles) != 1 || len(cfg.ResearchProfiles) != 1 || len(cfg.DeliveryCheckProfiles) != 1 {
		t.Fatalf("unexpected catalog counts: %+v", cfg)
	}
	if cfg.ReviewProfiles["revmux-std"].MaxRounds != DefaultReviewMaxRounds {
		t.Fatalf("expected review defaults applied, got %+v", cfg.ReviewProfiles["revmux-std"])
	}

	pubPath := writePrivateConfig(t, catalogOnly)
	// #nosec G302 -- Deliberate weak permissions to verify private-file enforcement.
	if err := os.Chmod(pubPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(pubPath); err == nil {
		t.Fatal("accepted non-private catalog config")
	}
}

func TestReadConfigHybridNamedAndLegacyProjects(t *testing.T) {
	projA := uuid.NewV4().String()
	projB := uuid.NewV4().String()
	hybrid := `{
		"artelctl": "/test/artelctl",
		"profiles": {
			"coord": {"command": ["/test/codex"], "home": "/test/coord", "model": "m1"},
			"dev": {"command": ["/test/agy"], "home": "/test/dev", "model": "m2"}
		},
		"review_profiles": {
			"rev": {"binary": "/test/revmux", "config_dir": "/test/rcfg", "home": "/test/rhome"}
		},
		"research_profiles": {
			"res": {
				"mode": "native",
				"trusted_adapter": true,
				"profile": {"command": ["/test/codex"], "home": "/test/research", "model": "m1"},
				"sandbox_option": {"id": "mode", "value": "read-only"},
				"policy_file": "/test/research/policy.toml"
			}
		},
		"delivery_check_profiles": {
			"chk": {"default": "unit", "checks": {"unit": {"command": ["/usr/bin/true"]}}}
		},
		"projects": {
			"` + projA + `": {
				"coordinator_profile": "coord",
				"developer_profile": "dev",
				"review_profile": "rev",
				"research_profile": "res",
				"delivery_check_profile": "chk",
				"max_concurrent_requests": 2
			},
			"` + projB + `": {
				"coordinator": {"command": ["/test/legacy-coord"], "home": "/test/lcoord", "model": "m3"},
				"developer_profile": "dev",
				"research_profile": "res"
			}
		}
	}`
	hcfg, err := ReadConfig(writePrivateConfig(t, hybrid))
	if err != nil {
		t.Fatalf("hybrid config rejected: %v", err)
	}
	if hcfg.Projects[projA].Coordinator.Model != "m1" || hcfg.Projects[projA].ProfileRefs.Coordinator == nil ||
		hcfg.Projects[projA].ProfileRefs.Coordinator.Name != "coord" ||
		hcfg.Projects[projA].ProfileRefs.Review == nil ||
		hcfg.Projects[projA].ProfileRefs.Research == nil ||
		hcfg.Projects[projA].ProfileRefs.DeliveryChecks == nil ||
		hcfg.Projects[projA].MaxConcurrentRequests != 2 {
		t.Fatalf("unexpected resolved hybrid project A: %+v", hcfg.Projects[projA])
	}
	if hcfg.Projects[projB].ProfileRefs.Coordinator != nil || hcfg.Projects[projB].ProfileRefs.Developer == nil {
		t.Fatalf("unexpected resolved hybrid project B refs: %+v", hcfg.Projects[projB].ProfileRefs)
	}
}

func TestReadConfigCatalogInvalidCasesSanitized(t *testing.T) {
	projA := uuid.NewV4().String()
	badCases := map[string]string{
		"empty_both":            `{"artelctl":"/test/artelctl","projects":{}}`,
		"null_profile_entry":    `{"artelctl":"/test/artelctl","profiles":{"p":null}}`,
		"bad_profile_name":      `{"artelctl":"/test/artelctl","profiles":{"../escape":{"command":["/test/a"],"home":"/test/h","model":"m"}}}`,
		"dual_coord":            `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/h","model":"m"}},"projects":{"` + projA + `":{"coordinator":{"command":["/test/a"],"home":"/test/h","model":"m"},"coordinator_profile":"c","developer_profile":"c"}}}`,
		"unknown_role_ref":      `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/h","model":"m"}},"projects":{"` + projA + `":{"coordinator_profile":"c","developer_profile":"missing-secret-name"}}}`,
		"unknown_review_ref":    `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/h","model":"m"}},"projects":{"` + projA + `":{"coordinator_profile":"c","developer_profile":"c","review_profile":"missing"}}}`,
		"unknown_research_ref":  `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/h","model":"m"}},"projects":{"` + projA + `":{"coordinator_profile":"c","developer_profile":"c","research_profile":"missing"}}}`,
		"unknown_checks_ref":    `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/h","model":"m"}},"projects":{"` + projA + `":{"coordinator_profile":"c","developer_profile":"c","delivery_check_profile":"missing"}}}`,
		"research_home_overlap": `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/secret-home","model":"m"}},"research_profiles":{"r":{"mode":"native","trusted_adapter":true,"profile":{"command":["/test/a"],"home":"/test/secret-home","model":"m"},"sandbox_option":{"id":"mode","value":"safe"},"policy_file":"/test/secret-home/policy.toml"}}}`,
		"two_research_overlap":  `{"artelctl":"/test/artelctl","profiles":{"c":{"command":["/test/a"],"home":"/test/coord","model":"m"}},"research_profiles":{"r1":{"mode":"native","trusted_adapter":true,"profile":{"command":["/test/a"],"home":"/test/res","model":"m"},"sandbox_option":{"id":"mode","value":"safe"},"policy_file":"/test/res/policy.toml"},"r2":{"mode":"native","trusted_adapter":true,"profile":{"command":["/test/a"],"home":"/test/res/sub","model":"m"},"sandbox_option":{"id":"mode","value":"safe"},"policy_file":"/test/res/sub/policy.toml"}}}`,
	}
	for name, raw := range badCases {
		t.Run(name, func(t *testing.T) {
			_, err := ReadConfig(writePrivateConfig(t, raw))
			if err == nil {
				t.Fatalf("accepted invalid config %s", name)
			}
			for _, secret := range []string{"/test/", "missing-secret-name", "secret-home"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaked sensitive value %q: %v", secret, err)
				}
			}
		})
	}
}

func TestProfileVersionDeterminismAndSafeCatalogSummary(t *testing.T) {
	base := Profile{
		Command: []string{"/opt/secret-bin/adapter", "--secret-flag"},
		Home:    "/srv/secret-home/coord",
		Model:   "gpt-5.4",
		Level:   &Level{ID: "reasoning_effort", Value: "high"},
	}
	v1 := base.Version()
	if !domain.ValidProfileVersion(v1) {
		t.Fatalf("invalid profile version digest: %q", v1)
	}
	emptyOpts := base
	emptyOpts.Options = []Option{}
	if emptyOpts.Version() != v1 {
		t.Fatal("nil and empty options must yield identical version digest")
	}
	changedModel := base
	changedModel.Model = "gpt-5.5"
	if changedModel.Version() == v1 {
		t.Fatal("model change did not alter profile version")
	}
	changedCmd := base
	changedCmd.Command = []string{"/opt/secret-bin/other-adapter"}
	if changedCmd.Version() == v1 {
		t.Fatal("command change did not alter profile version")
	}

	revDefault := ReviewConfig{Binary: "/opt/secret/revmux", ConfigDir: "/srv/secret/rev-cfg", Home: "/srv/secret/rev-home"}
	revExplicit := revDefault
	revExplicit.MaxRounds = DefaultReviewMaxRounds
	revExplicit.TimeoutSeconds = DefaultReviewTimeoutSeconds
	revExplicit.InitialProfile = DefaultReviewInitialProfile
	revExplicit.ConfirmProfile = DefaultReviewConfirmProfile
	revExplicit.CodexSandbox = DefaultReviewCodexSandbox
	if revDefault.Version() != revExplicit.Version() {
		t.Fatal("default and explicit default ReviewConfig must share version digest")
	}
	revChanged := revExplicit
	revChanged.MaxRounds = 4
	if revChanged.Version() == revDefault.Version() {
		t.Fatal("ReviewConfig change did not alter version")
	}

	res := ResearchConfig{
		Mode:           ResearchNative,
		TrustedAdapter: true,
		Profile:        &Profile{Command: []string{"/opt/secret/res-bin"}, Home: "/srv/secret/res-home", Model: "gpt-5.4"},
		SandboxOption:  &Option{ID: "mode", Value: "read-only"},
		PolicyFile:     "/srv/secret/res-home/secret-policy.toml",
	}
	resImplicit := res
	resImplicit.Mode = ""
	if res.Version() != resImplicit.Version() {
		t.Fatal("implicit and explicit native research mode must share version")
	}

	chk := DeliveryChecksConfig{
		Default: "unit",
		Checks:  map[string]DeliveryCheck{"unit": {Command: []string{"/opt/secret/check-bin", "--secret-arg"}}},
	}
	chkExplicit := chk
	chkExplicit.TimeoutSeconds = DefaultDeliveryCheckTimeoutSeconds
	if chk.Version() != chkExplicit.Version() {
		t.Fatal("default and explicit default delivery checks must share version")
	}

	summary := SummarizeCatalog(Config{
		Artelctl: "/opt/secret/artelctl",
		Profiles: map[string]Profile{
			"coord":        base,
			"codex-env":    {Command: []string{"/usr/bin/env", "CODEX_PATH=/opt/secret/codex", "/opt/secret/codex-acp"}, Home: "/srv/secret-home/codex", Model: "gpt-5.4"},
			"agy-dev":      {Command: []string{"/opt/secret/agy", "acp", "--sandbox"}, Home: "/srv/secret-home/agy", Model: "gemini-neon"},
			"claude-dev":   {Command: []string{"/opt/secret/claude-agent-acp"}, Home: "/srv/secret-home/claude", Model: "claude-opus-4-6"},
			"pi-dev":       {Command: []string{"/opt/secret/openma-pi-acp", "--no-delegation"}, Home: "/srv/secret-home/pi", Model: "gpt-5.4"},
			"plain-claude": {Command: []string{"/opt/secret/claude"}, Home: "/srv/secret-home/plain", Model: "claude-opus-4-6"},
		},
		ReviewProfiles:        map[string]ReviewConfig{"rev": revDefault},
		ResearchProfiles:      map[string]ResearchConfig{"res": res},
		DeliveryCheckProfiles: map[string]DeliveryChecksConfig{"chk": chk},
	})
	wantAdapters := map[string]string{
		"coord":        "",
		"codex-env":    AdapterCodex,
		"agy-dev":      AdapterAgy,
		"claude-dev":   AdapterClaude,
		"pi-dev":       AdapterPi,
		"plain-claude": "",
	}
	for _, p := range summary.Profiles {
		got := ""
		if p.Adapter != nil {
			got = *p.Adapter
		}
		if got != wantAdapters[p.Name] {
			t.Fatalf("profile %s adapter: got %q want %q", p.Name, got, wantAdapters[p.Name])
		}
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"/opt/secret", "/srv/secret", "--secret-flag", "--secret-arg", "secret-policy.toml", "CODEX_PATH"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("SummarizeCatalog leaked sensitive field %q: %s", forbidden, raw)
		}
	}
}

func TestResolveBindingsFailClosedWithoutSilentSubstitution(t *testing.T) {
	coord := Profile{Command: []string{"/test/coord"}, Home: "/test/coord-home", Model: "gpt-5.4"}
	devA := Profile{Command: []string{"/test/dev-a"}, Home: "/test/dev-a-home", Model: "gemini-neon"}
	devB := Profile{Command: []string{"/test/dev-b"}, Home: "/test/dev-b-home", Model: "claude-opus"}
	rev := ReviewConfig{Binary: "/test/revmux", ConfigDir: "/test/rev-cfg", Home: "/test/rev-home"}
	res := ResearchConfig{
		Mode:           ResearchNative,
		TrustedAdapter: true,
		Profile:        &Profile{Command: []string{"/test/res"}, Home: "/test/res-home", Model: "gpt-5.4"},
		SandboxOption:  &Option{ID: "mode", Value: "read-only"},
		PolicyFile:     "/test/res-home/policy.toml",
	}
	chk := DeliveryChecksConfig{Default: "unit", Checks: map[string]DeliveryCheck{"unit": {Command: []string{"/usr/bin/true"}}}}

	base := Config{
		Artelctl:              "/test/artelctl",
		TurnTimeoutSeconds:    600,
		Profiles:              map[string]Profile{"coord": coord, "dev-a": devA, "dev-b": devB},
		ReviewProfiles:        map[string]ReviewConfig{"rev": rev},
		ResearchProfiles:      map[string]ResearchConfig{"res": res},
		DeliveryCheckProfiles: map[string]DeliveryChecksConfig{"chk": chk},
	}

	projA := domain.Project{ID: uuid.NewV4().String(), Name: "A", RootPath: "/repos/a"}
	projB := domain.Project{ID: uuid.NewV4().String(), Name: "B", RootPath: "/repos/b"}
	projC := domain.Project{ID: uuid.NewV4().String(), Name: "C", RootPath: "/repos/c"}
	projD := domain.Project{ID: uuid.NewV4().String(), Name: "D", RootPath: "/repos/d"}
	projLegacyRes := domain.Project{ID: uuid.NewV4().String(), Name: "LegacyRes", RootPath: "/repos/legacy-res"}
	projArchived := domain.Project{ID: uuid.NewV4().String(), Name: "Arch", RootPath: "/repos/arch", Archived: true}
	projStatic := domain.Project{ID: uuid.NewV4().String(), Name: "Static", RootPath: "/repos/static"}
	base.Projects = map[string]Project{
		projStatic.ID: {Coordinator: coord, Developer: devA},
	}

	projects := map[string]domain.Project{
		projA.ID:         projA,
		projB.ID:         projB,
		projC.ID:         projC,
		projD.ID:         projD,
		projLegacyRes.ID: projLegacyRes,
		projArchived.ID:  projArchived,
		projStatic.ID:    projStatic,
	}

	// Exact v0.2.0 ResearchConfig.Version() digest for the fixed native fixture
	// below; both explicit mode="native" and omitted mode="" must resolve it.
	const v020NativeResearchDigest = "765133e4636db4a7d92041b9ab264b1209de088c9400fbb133f7b001bc811ab4"
	resImplicit := res
	resImplicit.Mode = ""
	if res.Version() != v020NativeResearchDigest || resImplicit.Version() != v020NativeResearchDigest {
		t.Fatalf("native research digest drifted from v0.2.0: explicit=%s implicit=%s want=%s", res.Version(), resImplicit.Version(), v020NativeResearchDigest)
	}

	bindingA := domain.ProjectACPBinding{
		ProjectID:             projA.ID,
		Version:               1,
		CanonicalRoot:         projA.RootPath,
		RepoCommonDir:         projA.RootPath + "/.git",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: coord.Version()},
		Developer:             domain.ProfileRef{Name: "dev-a", Version: devA.Version()},
		Review:                &domain.ProfileRef{Name: "rev", Version: rev.Version()},
		Research:              &domain.ProfileRef{Name: "res", Version: v020NativeResearchDigest},
		DeliveryChecks:        &domain.ProfileRef{Name: "chk", Version: chk.Version()},
		MaxConcurrentRequests: 2,
	}
	// B has a stale/mismatched developer profile version (must NOT be silently substituted).
	bindingB := bindingA
	bindingB.ProjectID = projB.ID
	bindingB.CanonicalRoot = projB.RootPath
	bindingB.RepoCommonDir = projB.RootPath + "/.git"
	bindingB.Developer = domain.ProfileRef{Name: "dev-b", Version: strings.Repeat("0", 64)}

	// C references a missing profile.
	bindingC := bindingA
	bindingC.ProjectID = projC.ID
	bindingC.CanonicalRoot = projC.RootPath
	bindingC.RepoCommonDir = projC.RootPath + "/.git"
	bindingC.Review = &domain.ProfileRef{Name: "gone-profile-secret", Version: rev.Version()}

	// D has mismatched canonical root.
	bindingD := bindingA
	bindingD.ProjectID = projD.ID
	bindingD.CanonicalRoot = "/repos/other"
	bindingD.RepoCommonDir = "/repos/other/.git"

	// LegacyRes references a removed research profile (e.g. a former landlock catalog entry).
	bindingLegacyRes := bindingA
	bindingLegacyRes.ProjectID = projLegacyRes.ID
	bindingLegacyRes.CanonicalRoot = projLegacyRes.RootPath
	bindingLegacyRes.RepoCommonDir = projLegacyRes.RootPath + "/.git"
	bindingLegacyRes.Research = &domain.ProfileRef{Name: "landlock-removed", Version: strings.Repeat("d", 64)}

	// Archived project with stale profile must be ignored cleanly (no active error).
	bindingArchived := bindingB
	bindingArchived.ProjectID = projArchived.ID
	bindingArchived.CanonicalRoot = projArchived.RootPath
	bindingArchived.RepoCommonDir = projArchived.RootPath + "/.git"

	// Static conflict: both static config and durable binding for projStatic.
	bindingStatic := bindingA
	bindingStatic.ProjectID = projStatic.ID
	bindingStatic.CanonicalRoot = projStatic.RootPath
	bindingStatic.RepoCommonDir = projStatic.RootPath + "/.git"

	resolved := ResolveBindings(base, projects, []domain.ProjectACPBinding{
		bindingA, bindingB, bindingC, bindingD, bindingLegacyRes, bindingArchived, bindingStatic,
	})

	// Project A resolved cleanly despite sibling failures.
	if _, ok := resolved.Config.Projects[projA.ID]; !ok {
		t.Fatal("healthy project A failed to resolve")
	}
	if got := resolved.Config.Projects[projA.ID]; got.MaxConcurrentRequests != 2 || got.Review == nil || got.Research == nil || got.DeliveryChecks == nil {
		t.Fatalf("incomplete resolution for A: %+v", got)
	}

	// B, C, D, LegacyRes, Archived, Static must NOT be active in resolved.Config.Projects.
	for name, id := range map[string]string{
		"B_version_mismatch": projB.ID,
		"C_missing_profile":  projC.ID,
		"D_root_mismatch":    projD.ID,
		"LegacyRes_missing":  projLegacyRes.ID,
		"Archived":           projArchived.ID,
		"Static_conflict":    projStatic.ID,
	} {
		if _, ok := resolved.Config.Projects[id]; ok {
			t.Fatalf("%s must not be active in resolved config", name)
		}
	}

	if issues := resolved.BindingIssues[projB.ID]; len(issues) != 1 || issues[0].Code != BindingIssueProfileVersionMismatch {
		t.Fatalf("expected version mismatch for B, got %+v", issues)
	}
	assertBindingIssueCode(t, resolved.BindingIssues[projC.ID], BindingIssueProfileMissing, "")
	if strings.Contains(resolved.BindingIssues[projC.ID][0].Message, "gone-profile-secret") {
		t.Fatalf("binding issue leaked profile name: %+v", resolved.BindingIssues[projC.ID])
	}
	assertBindingIssueCode(t, resolved.BindingIssues[projLegacyRes.ID], BindingIssueProfileMissing, "research")
	assertBindingIssueCode(t, resolved.BindingIssues[projD.ID], BindingIssueRootMismatch, "")
	assertBindingIssueCode(t, resolved.BindingIssues[projStatic.ID], BindingIssueStaticConflict, "")
	if _, hasArchIssue := resolved.BindingIssues[projArchived.ID]; hasArchIssue {
		t.Fatalf("archived project should not emit active binding issues: %+v", resolved.BindingIssues[projArchived.ID])
	}

	// Omitted mode="" in catalog still resolves the same v0.2.0 digest binding.
	baseImplicit := CloneConfig(base)
	baseImplicit.ResearchProfiles["res"] = resImplicit
	resolvedImplicit := ResolveBindings(baseImplicit, map[string]domain.Project{projA.ID: projA}, []domain.ProjectACPBinding{bindingA})
	if _, ok := resolvedImplicit.Config.Projects[projA.ID]; !ok || len(resolvedImplicit.BindingIssues) != 0 {
		t.Fatalf("omitted mode native catalog entry failed to resolve v0.2.0 binding: issues=%+v", resolvedImplicit.BindingIssues)
	}
}

func assertBindingIssueCode(t *testing.T, issues []BindingIssue, code BindingIssueCode, role string) {
	t.Helper()
	if len(issues) != 1 || issues[0].Code != code || (role != "" && issues[0].Role != role) {
		t.Fatalf("expected binding issue code=%s role=%q, got %+v", code, role, issues)
	}
}
