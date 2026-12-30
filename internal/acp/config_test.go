package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/local"
)

func TestConfigRequiresPrivateExplicitProjectProfiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "profiles.json")
	id := uuid.NewV4().String()
	p := Profile{Command: []string{"/test/adapter", "acp"}, Home: "/test/private", Model: "exact-model"}
	c := Config{Artelctl: "/test/artelctl", Projects: map[string]Project{id: {Coordinator: p, Developer: p}}}
	data, e := json.Marshal(c)
	if e != nil {
		t.Fatal(e)
	}
	if e = local.WritePrivateFile(path, data, false); e != nil {
		t.Fatal(e)
	}
	got, e := ReadConfig(path)
	if e != nil || got.Projects[id].Developer.Model != p.Model || got.TurnTimeoutSeconds != 900 {
		t.Fatal(got, e)
	}
	// #nosec G302 -- Deliberately weaken the synthetic fixture to test config rejection.
	if e = os.Chmod(path, 0o644); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadConfig(path); e == nil {
		t.Fatal("accepted public config")
	}
	for _, invalid := range []Profile{
		{Command: []string{"adapter"}, Home: p.Home, Model: p.Model},
		{Command: p.Command, Home: p.Home},
		{Command: p.Command, Home: p.Home, Model: p.Model, Level: &Level{ID: "model", Value: "another"}},
	} {
		if invalid.valid() {
			t.Fatal("accepted unpinned or ambiguous role")
		}
	}
}

func TestConfigResearchModes(t *testing.T) {
	role := Profile{Command: []string{"/test/adapter"}, Home: "/test/role", Model: "model"}
	id := uuid.NewV4().String()
	cases := []struct {
		name              string
		mutate            func(*ResearchConfig) *ResearchConfig
		wantError         bool
		wantMigrationHint bool
	}{
		{name: "absent", mutate: func(*ResearchConfig) *ResearchConfig { return nil }},
		{name: "native-implicit", mutate: func(r *ResearchConfig) *ResearchConfig { return r }},
		{name: "native-explicit", mutate: func(r *ResearchConfig) *ResearchConfig { r.Mode = ResearchNative; return r }},
		{name: "landlock", mutate: func(*ResearchConfig) *ResearchConfig { return &ResearchConfig{Mode: "landlock"} }, wantError: true, wantMigrationHint: true},
		{name: "unknown", mutate: func(r *ResearchConfig) *ResearchConfig { r.Mode = "switch"; return r }, wantError: true},
		{name: "untrusted", mutate: func(r *ResearchConfig) *ResearchConfig { r.TrustedAdapter = false; return r }, wantError: true},
		{name: "shared-home", mutate: func(r *ResearchConfig) *ResearchConfig {
			r.Profile.Home = role.Home
			r.PolicyFile = filepath.Join(role.Home, "policy.toml")
			return r
		}, wantError: true},
		{name: "conflict", mutate: func(r *ResearchConfig) *ResearchConfig { r.Profile.Level = &Level{ID: "mode", Value: "safe"}; return r }, wantError: true},
		{name: "auth-file", mutate: func(r *ResearchConfig) *ResearchConfig { r.PolicyFile = "/test/research/auth.json"; return r }, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			research := tc.mutate(&ResearchConfig{
				TrustedAdapter: true,
				Profile:        &Profile{Command: role.Command, Home: "/test/research", Model: role.Model},
				SandboxOption:  &Option{ID: "mode", Value: "safe"},
				PolicyFile:     "/test/research/policy.toml",
			})
			assertConfigResearchCase(t, id, role, research, tc.wantError, tc.wantMigrationHint)
		})
	}

	// Catalog named research_profiles with removed landlock mode also return an actionable migration error.
	catPath := filepath.Join(t.TempDir(), "private", "catalog-landlock.json")
	catRaw := `{"artelctl":"/test/artelctl","profiles":{"coord":{"command":["/test/adapter"],"home":"/test/role","model":"model"}},"research_profiles":{"legacy":{"mode":"landlock"}}}`
	if err := local.WritePrivateFile(catPath, []byte(catRaw), false); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConfig(catPath); err == nil ||
		!strings.Contains(err.Error(), "landlock") ||
		!strings.Contains(err.Error(), "research_profiles") ||
		!strings.Contains(err.Error(), "research_profile") {
		t.Fatalf("expected catalog-specific migration error for named landlock research profile, got %v", err)
	}
}

func assertConfigResearchCase(t *testing.T, id string, role Profile, research *ResearchConfig, wantError, wantMigrationHint bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private", "profiles.json")
	cfg := Config{Artelctl: "/test/artelctl", Projects: map[string]Project{
		id: {Coordinator: role, Developer: role, Research: research},
	}}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(path, data, false); err != nil {
		t.Fatal(err)
	}
	got, err := ReadConfig(path)
	if wantError {
		if err == nil || strings.Contains(err.Error(), "/test/") {
			t.Fatalf("expected sanitized configuration error, got %v", err)
		}
		if wantMigrationHint && (!strings.Contains(err.Error(), "landlock") || !strings.Contains(err.Error(), "native")) {
			t.Fatalf("expected actionable landlock migration error, got %v", err)
		}
		return
	}
	p := got.Projects[id]
	if err != nil || p.Research.EffectiveMode() != ResearchNative || p.Developer.Home != role.Home {
		t.Fatalf("unexpected loaded configuration: %+v, %v", p, err)
	}
}

func TestConfigReviewValidationAndDefaults(t *testing.T) {
	write := func(t *testing.T, rev *ReviewConfig) (Config, error) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		path := filepath.Join(dir, "profiles.json")
		id := uuid.NewV4().String()
		p := Profile{Command: []string{"/test/adapter", "acp"}, Home: "/test/private", Model: "exact-model"}
		c := Config{Artelctl: "/test/artelctl", Projects: map[string]Project{id: {Coordinator: p, Developer: p, Review: rev}}}
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := local.WritePrivateFile(path, data, false); err != nil {
			t.Fatal(err)
		}
		return ReadConfig(path)
	}

	got, err := write(t, &ReviewConfig{
		Binary:    "/test/revmux",
		ConfigDir: "/test/revmux-config",
		Home:      "/test/revmux-home",
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj Project
	for _, p := range got.Projects {
		proj = p
	}
	if proj.Review == nil ||
		proj.Review.TimeoutSeconds != DefaultReviewTimeoutSeconds ||
		proj.Review.MaxRounds != DefaultReviewMaxRounds ||
		proj.Review.InitialProfile != DefaultReviewInitialProfile ||
		proj.Review.ConfirmProfile != DefaultReviewConfirmProfile ||
		proj.Review.CodexSandbox != DefaultReviewCodexSandbox {
		t.Fatalf("unexpected review defaults: %+v", proj.Review)
	}

	got, err = write(t, &ReviewConfig{
		Binary:         "/test/revmux",
		ConfigDir:      "/test/revmux-config",
		Home:           "/test/revmux-home",
		PathDirs:       []string{"/test/bin"},
		TimeoutSeconds: 120,
		InitialProfile: "custom_init",
		ConfirmProfile: "custom-final",
		MaxRounds:      5,
		AgyBin:         "/test/agy",
		CodexSandbox:   "workspace-write",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got.Projects {
		if p.Review.MaxRounds != 5 || p.Review.TimeoutSeconds != 120 || p.Review.CodexSandbox != "workspace-write" {
			t.Fatalf("unexpected custom review config: %+v", p.Review)
		}
	}

	for name, bad := range map[string]ReviewConfig{
		"relative-binary":    {Binary: "revmux", ConfigDir: "/test/cfg", Home: "/test/home"},
		"relative-config":    {Binary: "/test/revmux", ConfigDir: "cfg", Home: "/test/home"},
		"relative-home":      {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "home"},
		"relative-path-dir":  {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", PathDirs: []string{"bin"}},
		"relative-agy":       {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", AgyBin: "agy"},
		"max-rounds-too-big": {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", MaxRounds: 6},
		"max-rounds-neg":     {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", MaxRounds: -1},
		"timeout-too-big":    {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", TimeoutSeconds: 3601},
		"timeout-neg":        {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", TimeoutSeconds: -5},
		"bad-sandbox":        {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", CodexSandbox: "none"},
		"bad-init-profile":   {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", InitialProfile: "--force"},
		"bad-conf-profile":   {Binary: "/test/revmux", ConfigDir: "/test/cfg", Home: "/test/home", ConfirmProfile: "bad/profile"},
	} {
		t.Run(name, func(t *testing.T) {
			b := bad
			if _, err := write(t, &b); err == nil {
				t.Fatalf("accepted invalid review config %s", name)
			}
		})
	}
}

func TestConfigMaxConcurrentRequestsValidationAndDefaults(t *testing.T) {
	writeRaw := func(t *testing.T, extra string) (Config, string, error) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		path := filepath.Join(dir, "profiles.json")
		id := uuid.NewV4().String()
		projBody := `{"coordinator":{"command":["/test/adapter","acp"],"home":"/test/private","model":"exact-model"},"developer":{"command":["/test/adapter","acp"],"home":"/test/private","model":"exact-model"}`
		if extra != "" {
			projBody += "," + extra
		}
		projBody += "}"
		raw := `{"artelctl":"/test/artelctl","projects":{"` + id + `":` + projBody + `}}`
		if err := local.WritePrivateFile(path, []byte(raw), false); err != nil {
			t.Fatal(err)
		}
		cfg, err := ReadConfig(path)
		return cfg, id, err
	}

	// Omitted defaults to sequential (1).
	cfg, id, err := writeRaw(t, "")
	if err != nil || cfg.Projects[id].MaxConcurrentRequests != DefaultMaxConcurrentRequests || cfg.Projects[id].EffectiveMaxConcurrentRequests() != 1 {
		t.Fatalf("expected default concurrency 1, got %+v err=%v", cfg.Projects[id], err)
	}

	for _, valid := range []struct {
		raw  string
		want int
	}{
		{`"max_concurrent_requests":1`, 1},
		{`"max_concurrent_requests":2`, 2},
		{`"max_concurrent_requests":8`, MaxConcurrentRequestsLimit},
	} {
		cfg, id, err = writeRaw(t, valid.raw)
		if err != nil || cfg.Projects[id].MaxConcurrentRequests != valid.want || cfg.Projects[id].EffectiveMaxConcurrentRequests() != valid.want {
			t.Fatalf("expected valid %s -> %d, got %+v err=%v", valid.raw, valid.want, cfg.Projects[id], err)
		}
	}

	for _, invalid := range []string{
		`"max_concurrent_requests":null`,
		`"max_concurrent_requests":0`,
		`"max_concurrent_requests":-1`,
		`"max_concurrent_requests":9`,
		`"max_concurrent_requests":1.5`,
		`"max_concurrent_requests":"2"`,
	} {
		if _, _, err := writeRaw(t, invalid); err == nil {
			t.Fatalf("accepted invalid concurrency config: %s", invalid)
		}
	}

	if got := (Project{}).EffectiveMaxConcurrentRequests(); got != 1 {
		t.Fatalf("zero Project effective limit: got %d want 1", got)
	}
	if got := (Project{MaxConcurrentRequests: 99}).EffectiveMaxConcurrentRequests(); got != MaxConcurrentRequestsLimit {
		t.Fatalf("clamped Project effective limit: got %d want %d", got, MaxConcurrentRequestsLimit)
	}
}

func TestConfigProfileOptionsValidationAndKeyStability(t *testing.T) {
	base := Profile{
		Command: []string{"/opt/artel/claude-acp/node_modules/.bin/claude-agent-acp"},
		Home:    "/srv/artel/claude-home",
		Model:   "claude-opus-4-6[1m]",
		Level:   &Level{ID: "thought_level", Value: "high"},
	}
	emptyOpts := base
	emptyOpts.Options = []Option{}
	if base.Key("/workspace/repo") != emptyOpts.Key("/workspace/repo") {
		t.Fatal("omitted and empty options must preserve identical profile key")
	}

	withMode := base
	withMode.Options = []Option{{ID: "mode", Value: "dontAsk"}}
	if !withMode.valid() {
		t.Fatal("valid profile with level and options rejected")
	}
	if withMode.Key("/workspace/repo") == base.Key("/workspace/repo") {
		t.Fatal("configured options must change profile key")
	}

	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "profiles.json")
	id := uuid.NewV4().String()
	cfg := Config{
		Artelctl: "/test/artelctl",
		Projects: map[string]Project{id: {Coordinator: withMode, Developer: base}},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(path, data, false); err != nil {
		t.Fatal(err)
	}
	got, err := ReadConfig(path)
	if err != nil {
		t.Fatalf("ReadConfig valid profile with options: %v", err)
	}
	if len(got.Projects[id].Coordinator.Options) != 1 || got.Projects[id].Coordinator.Options[0] != (Option{ID: "mode", Value: "dontAsk"}) {
		t.Fatalf("unexpected decoded options: %+v", got.Projects[id].Coordinator.Options)
	}

	tooMany := make([]Option, MaxProfileOptions+1)
	for i := range tooMany {
		tooMany[i] = Option{ID: "opt_" + string(rune('a'+i)), Value: "v"}
	}
	for name, invalid := range map[string]Profile{
		"empty-option-id":       {Command: base.Command, Home: base.Home, Model: base.Model, Options: []Option{{ID: "", Value: "dontAsk"}}},
		"empty-option-value":    {Command: base.Command, Home: base.Home, Model: base.Model, Options: []Option{{ID: "mode", Value: ""}}},
		"option-id-model":       {Command: base.Command, Home: base.Home, Model: base.Model, Options: []Option{{ID: "model", Value: "sonnet"}}},
		"option-collides-level": {Command: base.Command, Home: base.Home, Model: base.Model, Level: base.Level, Options: []Option{{ID: "thought_level", Value: "low"}}},
		"duplicate-option-id":   {Command: base.Command, Home: base.Home, Model: base.Model, Options: []Option{{ID: "mode", Value: "dontAsk"}, {ID: "mode", Value: "acceptEdits"}}},
		"too-many-options":      {Command: base.Command, Home: base.Home, Model: base.Model, Options: tooMany},
	} {
		t.Run(name, func(t *testing.T) {
			if invalid.valid() {
				t.Fatalf("accepted invalid profile options case %s", name)
			}
		})
	}
}

func writePlanningSkillConfigRaw(t *testing.T, coordSkillJSON, devSkillJSON string) (Config, string, error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(dir, "profiles.json")
	id := uuid.NewV4().String()
	coordJSON := `{"command":["/test/adapter","acp"],"home":"/test/coord-home","model":"exact-model"`
	if coordSkillJSON != "" {
		coordJSON += `,"planning_skill":` + coordSkillJSON
	}
	coordJSON += `}`
	devJSON := `{"command":["/test/adapter","acp"],"home":"/test/dev-home","model":"exact-model"`
	if devSkillJSON != "" {
		devJSON += `,"planning_skill":` + devSkillJSON
	}
	devJSON += `}`
	raw := `{"artelctl":"/test/artelctl","projects":{"` + id + `":{"coordinator":` + coordJSON + `,"developer":` + devJSON + `}}}`
	if err := local.WritePrivateFile(path, []byte(raw), false); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadConfig(path)
	return cfg, id, err
}

func TestConfigPlanningSkillValidationKeyStabilityAndSafeMeta(t *testing.T) {
	base := Profile{
		Command: []string{"/test/adapter", "acp"},
		Home:    "/test/private-home",
		Model:   "exact-model",
		Level:   &Level{ID: "reasoning_effort", Value: "high"},
	}
	baseKey := base.Key("/workspace/repo")

	withNameOnly := base
	withNameOnly.PlanningSkill = &PlanningSkill{Name: "custom-plan.v1", OnMissing: PlanningSkillMissingFallback}
	withTrustedFile := base
	withTrustedFile.PlanningSkill = &PlanningSkill{
		Name:      "custom-plan.v1",
		File:      "/srv/private-skills/custom-plan/SKILL.md",
		OnMissing: PlanningSkillMissingBlock,
	}
	if !withNameOnly.valid() || !withTrustedFile.valid() {
		t.Fatal("rejected valid planning_skill profiles")
	}
	if withNameOnly.Key("/workspace/repo") == baseKey || withTrustedFile.Key("/workspace/repo") == withNameOnly.Key("/workspace/repo") {
		t.Fatal("planning_skill must participate in profile key without breaking nil profiles")
	}

	metaJSON, err := json.Marshal(withTrustedFile.SafeMeta("/workspace/repo"))
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"custom-plan", "private-skills", "SKILL.md", "block"} {
		if strings.Contains(string(metaJSON), forbidden) {
			t.Fatalf("SafeMeta leaked planning_skill detail %q: %s", forbidden, metaJSON)
		}
	}

	cfg, id, err := writePlanningSkillConfigRaw(
		t,
		`{"name":"coord-plan","on_missing":"fallback"}`,
		`{"name":"dev-plan","file":"/srv/private/dev-skill/SKILL.md","on_missing":"block"}`,
	)
	if err != nil {
		t.Fatalf("ReadConfig valid planning_skill: %v", err)
	}
	wantCoord := PlanningSkill{Name: "coord-plan", OnMissing: PlanningSkillMissingFallback}
	wantDev := PlanningSkill{Name: "dev-plan", File: "/srv/private/dev-skill/SKILL.md", OnMissing: PlanningSkillMissingBlock}
	if got := cfg.Projects[id].Coordinator.PlanningSkill; got == nil || *got != wantCoord {
		t.Fatalf("unexpected coordinator planning_skill: %+v", got)
	}
	if got := cfg.Projects[id].Developer.PlanningSkill; got == nil || *got != wantDev {
		t.Fatalf("unexpected developer planning_skill: %+v", got)
	}

	plainCfg, plainID, err := writePlanningSkillConfigRaw(t, "", "")
	if err != nil {
		t.Fatalf("ReadConfig without planning_skill: %v", err)
	}
	if plainCfg.Projects[plainID].Coordinator.PlanningSkill != nil || plainCfg.Projects[plainID].Developer.PlanningSkill != nil {
		t.Fatalf("expected nil planning_skill when omitted: %+v", plainCfg.Projects[plainID])
	}
}

func TestConfigPlanningSkillRejectsInvalidInputsWithoutLeakingDetails(t *testing.T) {
	for name, badJSON := range map[string]string{
		"missing-on-missing":  `{"name":"custom-plan"}`,
		"empty-on-missing":    `{"name":"custom-plan","on_missing":""}`,
		"invalid-on-missing":  `{"name":"custom-plan","on_missing":"warn"}`,
		"empty-name":          `{"name":"","on_missing":"block"}`,
		"path-in-name":        `{"name":"dir/custom-plan","on_missing":"block"}`,
		"dotdot-in-name":      `{"name":"a..b","on_missing":"block"}`,
		"space-in-name":       `{"name":"custom plan","on_missing":"block"}`,
		"leading-dash-name":   `{"name":"-plan","on_missing":"block"}`,
		"too-long-name":       `{"name":"` + strings.Repeat("a", MaxPlanningSkillNameBytes+1) + `","on_missing":"block"}`,
		"relative-file":       `{"name":"custom-plan","file":"skills/SKILL.md","on_missing":"block"}`,
		"unclean-file":        `{"name":"custom-plan","file":"/srv/skills/../SKILL.md","on_missing":"block"}`,
		"root-file":           `{"name":"custom-plan","file":"/","on_missing":"block"}`,
		"unknown-skill-field": `{"name":"custom-plan","on_missing":"block","extra":"nope"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := writePlanningSkillConfigRaw(t, "", badJSON)
			if err == nil {
				t.Fatalf("accepted invalid planning_skill %s: %s", name, badJSON)
			}
			for _, secret := range []string{"/srv/skills", "custom-plan", "SKILL.md"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("ReadConfig error leaked %q: %v", secret, err)
				}
			}
		})
	}
}

func TestConfigDeliveryChecksValidationAndDefaults(t *testing.T) {
	// Observable failure: invalid delivery_checks config (unknown default check,
	// relative executable, timeout > 600s, or unknown fields) passes daemon startup
	// or leaks configured check names/paths in startup errors.
	writeRaw := func(t *testing.T, extra string) (Config, string, error) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "private")
		path := filepath.Join(dir, "profiles.json")
		id := uuid.NewV4().String()
		projBody := `{"coordinator":{"command":["/test/adapter","acp"],"home":"/test/coord-home","model":"exact-model"},"developer":{"command":["/test/adapter","acp"],"home":"/test/dev-home","model":"exact-model"}`
		if extra != "" {
			projBody += "," + extra
		}
		projBody += "}"
		raw := `{"artelctl":"/test/artelctl","projects":{"` + id + `":` + projBody + `}}`
		if err := local.WritePrivateFile(path, []byte(raw), false); err != nil {
			t.Fatal(err)
		}
		cfg, err := ReadConfig(path)
		return cfg, id, err
	}

	// Omitted delivery_checks stays nil.
	cfg, id, err := writeRaw(t, "")
	if err != nil || cfg.Projects[id].DeliveryChecks != nil {
		t.Fatalf("expected nil delivery_checks when omitted, got %+v err=%v", cfg.Projects[id].DeliveryChecks, err)
	}

	// Default timeout_seconds=30 when omitted.
	cfg, id, err = writeRaw(t, `"delivery_checks":{"default":"smoke","checks":{"smoke":{"command":["/srv/checks/smoke.sh","--fast"]}}}`)
	if err != nil {
		t.Fatalf("valid delivery_checks failed: %v", err)
	}
	dc := cfg.Projects[id].DeliveryChecks
	if dc == nil || dc.Default != "smoke" || dc.TimeoutSeconds != DefaultDeliveryCheckTimeoutSeconds || len(dc.Checks) != 1 || len(dc.Checks["smoke"].Command) != 2 {
		t.Fatalf("unexpected delivery_checks defaults: %+v", dc)
	}

	// Explicit timeout_seconds up to 600 and multiple named checks.
	cfg, id, err = writeRaw(t, `"delivery_checks":{"default":"unit_v1","timeout_seconds":600,"checks":{"unit_v1":{"command":["/usr/bin/env","true"]},"lint.fast":{"command":["/srv/checks/lint"]}}}`)
	if err != nil {
		t.Fatalf("valid custom delivery_checks failed: %v", err)
	}
	dc = cfg.Projects[id].DeliveryChecks
	if dc == nil || dc.Default != "unit_v1" || dc.TimeoutSeconds != MaxDeliveryCheckTimeoutSeconds || len(dc.Checks) != 2 {
		t.Fatalf("unexpected custom delivery_checks: %+v", dc)
	}

	for name, badJSON := range map[string]string{
		"empty-object":          `{}`,
		"missing-default":       `{"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"unknown-default":       `{"default":"missing","checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"empty-checks":          `{"default":"smoke","checks":{}}`,
		"bad-check-name-slash":  `{"default":"a/b","checks":{"a/b":{"command":["/srv/checks/smoke"]}}}`,
		"bad-check-name-dotdot": `{"default":"a..b","checks":{"a..b":{"command":["/srv/checks/smoke"]}}}`,
		"bad-check-name-dash":   `{"default":"-smoke","checks":{"-smoke":{"command":["/srv/checks/smoke"]}}}`,
		"empty-command":         `{"default":"smoke","checks":{"smoke":{"command":[]}}}`,
		"null-command":          `{"default":"smoke","checks":{"smoke":{"command":null}}}`,
		"null-argv-element":     `{"default":"smoke","checks":{"smoke":{"command":["/srv/checks/smoke",null]}}}`,
		"null-argv-first":       `{"default":"smoke","checks":{"smoke":{"command":[null]}}}`,
		"magic-link-proc":       `{"default":"smoke","checks":{"smoke":{"command":["/proc/self/exe"]}}}`,
		"magic-link-dev-fd":     `{"default":"smoke","checks":{"smoke":{"command":["/dev/fd/3"]}}}`,
		"relative-command":      `{"default":"smoke","checks":{"smoke":{"command":["./smoke.sh"]}}}`,
		"unclean-command":       `{"default":"smoke","checks":{"smoke":{"command":["/srv/checks/../smoke.sh"]}}}`,
		"root-command":          `{"default":"smoke","checks":{"smoke":{"command":["/"]}}}`,
		"timeout-zero":          `{"default":"smoke","timeout_seconds":0,"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"timeout-negative":      `{"default":"smoke","timeout_seconds":-1,"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"timeout-above-max":     `{"default":"smoke","timeout_seconds":601,"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"timeout-null":          `{"default":"smoke","timeout_seconds":null,"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"timeout-float":         `{"default":"smoke","timeout_seconds":10.5,"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"unknown-field":         `{"default":"smoke","path_dirs":["/bin"],"checks":{"smoke":{"command":["/srv/checks/smoke"]}}}`,
		"unknown-check-field":   `{"default":"smoke","checks":{"smoke":{"command":["/srv/checks/smoke"],"timeout_seconds":10}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := writeRaw(t, `"delivery_checks":`+badJSON)
			if err == nil {
				t.Fatalf("accepted invalid delivery_checks %s: %s", name, badJSON)
			}
			for _, secret := range []string{"/srv/checks", "smoke", "missing"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("ReadConfig error leaked %q: %v", secret, err)
				}
			}
		})
	}
}

func TestReviewConfigTimeoutKnobsValidationAndVersionInvariance(t *testing.T) {
	base := ReviewConfig{
		Binary:         "/usr/local/bin/revmux",
		ConfigDir:      "/srv/revmux/cfg",
		Home:           "/srv/revmux/home",
		TimeoutSeconds: 900,
	}
	if !base.normalizeAndValidate() {
		t.Fatal("base ReviewConfig should validate")
	}
	// Pre-change canonical digest of ReviewConfig without idle/hard timeout fields.
	preChangePayload := []byte(`{"binary":"/usr/local/bin/revmux","config_dir":"/srv/revmux/cfg","home":"/srv/revmux/home","timeout_seconds":900,"initial_profile":"hybrid","confirm_profile":"hybrid-final","max_rounds":3,"codex_sandbox":"read-only"}`)
	wantPreChangeDigest := domainTaggedDigest("artel.acp.review.v1\x00", preChangePayload)

	vBase := base.Version()
	if vBase != wantPreChangeDigest {
		t.Fatalf("ReviewConfig.Version() drifted from pre-change digest: got %s want %s", vBase, wantPreChangeDigest)
	}

	// Explicit zeros must hash identically to the pre-change digest so existing
	// durable project bindings remain valid without rebinding.
	withZeros := base
	withZeros.IdleTimeoutSeconds = 0
	withZeros.HardTimeoutSeconds = 0
	if got := withZeros.Version(); got != wantPreChangeDigest {
		t.Fatalf("zero timeout knobs changed ReviewConfig.Version(): got %s want %s", got, wantPreChangeDigest)
	}

	// Each non-zero timeout knob validates and changes Version() independently.
	withIdleOnly := base
	withIdleOnly.IdleTimeoutSeconds = 360
	if !withIdleOnly.normalizeAndValidate() || withIdleOnly.Version() == vBase {
		t.Fatal("non-zero idle_timeout_seconds must validate and change Version() independently")
	}
	withHardOnly := base
	withHardOnly.HardTimeoutSeconds = 900
	if !withHardOnly.normalizeAndValidate() || withHardOnly.Version() == vBase || withHardOnly.Version() == withIdleOnly.Version() {
		t.Fatal("non-zero hard_timeout_seconds must validate and change Version() independently")
	}
	withBoth := base
	withBoth.IdleTimeoutSeconds = 360
	withBoth.HardTimeoutSeconds = 900
	if !withBoth.normalizeAndValidate() || withBoth.Version() == withIdleOnly.Version() || withBoth.Version() == withHardOnly.Version() {
		t.Fatal("combined idle/hard timeout knobs must produce a distinct valid Version()")
	}

	// Invalid bounds fail closed.
	for name, mutate := range map[string]func(*ReviewConfig){
		"negative-idle":   func(r *ReviewConfig) { r.IdleTimeoutSeconds = -1 },
		"negative-hard":   func(r *ReviewConfig) { r.HardTimeoutSeconds = -1 },
		"idle-gt-timeout": func(r *ReviewConfig) { r.IdleTimeoutSeconds = 901 },
		"hard-gt-timeout": func(r *ReviewConfig) { r.HardTimeoutSeconds = 901 },
		"idle-gt-hard":    func(r *ReviewConfig) { r.IdleTimeoutSeconds = 400; r.HardTimeoutSeconds = 300 },
		"idle-gt-max-global": func(r *ReviewConfig) {
			r.TimeoutSeconds = MaxReviewTimeoutSeconds
			r.IdleTimeoutSeconds = MaxReviewTimeoutSeconds + 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			if cfg.normalizeAndValidate() {
				t.Fatalf("invalid ReviewConfig %s was accepted: %+v", name, cfg)
			}
		})
	}
}
