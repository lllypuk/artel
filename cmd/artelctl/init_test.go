package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

type initTestFixture struct {
	home       string
	binDir     string
	marker     string
	dataDir    string
	tokenPath  string
	acpCfgPath string
	profiles   string
	artelctl   string
	arteld     string
}

func newInitOfflineFixture(t *testing.T, tools []string) initTestFixture {
	t.Helper()
	base := canonicalProjectTempDir(t)
	home := filepath.Join(base, "home")
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git unavailable in test environment: %v", err)
	}
	if err := os.Symlink(gitBin, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	// Restrict PATH strictly to binDir so host agent binaries in /usr/bin never pollute detection.
	t.Setenv("PATH", binDir)

	marker := filepath.Join(base, "sentinel.log")
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	arteldBin := writeProjectSentinel(t, binDir, "arteld", marker)
	for _, name := range tools {
		writeProjectSentinel(t, binDir, name, marker)
	}
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	return initTestFixture{
		home:       home,
		binDir:     binDir,
		marker:     marker,
		dataDir:    paths.DataDir,
		tokenPath:  paths.TokenFile,
		acpCfgPath: filepath.Join(filepath.Dir(paths.TokenFile), "acp.json"),
		profiles:   filepath.Join(filepath.Dir(paths.TokenFile), "profiles"),
		artelctl:   artelctlBin,
		arteld:     arteldBin,
	}
}

func runInitCLI(t *testing.T, wantCode int, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	got := run(append([]string{"init"}, args...), &out, &errOut)
	if got != wantCode {
		t.Fatalf("init %v: got exit %d want %d\nstdout=%s\nstderr=%s", args, got, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func decodeInitJSON(t *testing.T, raw string) initReport {
	t.Helper()
	var rep initReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		t.Fatalf("decode init JSON: %v\n%s", err, raw)
	}
	return rep
}

func assertInitNoSentinelExec(t *testing.T, marker string) {
	t.Helper()
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("artelctl init unexpectedly executed a sentinel binary (%s): %v", marker, err)
	}
}

func findAgentInfo(t *testing.T, agents []initAgentInfo, id string) initAgentInfo {
	t.Helper()
	for _, a := range agents {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("agent %q missing from report: %+v", id, agents)
	return initAgentInfo{}
}

func assertOfflineMixedPreviewAgents(t *testing.T, agents []initAgentInfo) {
	t.Helper()
	if !findAgentInfo(t, agents, "codex").ACPReady || !findAgentInfo(t, agents, "agy").ACPReady {
		t.Fatalf("expected codex and agy ACP-ready: %+v", agents)
	}
	for _, id := range []string{"claude", "pi"} {
		info := findAgentInfo(t, agents, id)
		if !info.CLIInstalled || info.ACPReady || len(info.MissingDependencies) == 0 {
			t.Fatalf("plain %s without ACP adapter must not be ACP-ready: %+v", id, info)
		}
	}
}

func assertOfflineMixedPreview(t *testing.T, fx initTestFixture, repo, head string, baseArgs []string) {
	t.Helper()
	rawPreview, errPreview := runInitCLI(t, 0, append([]string{"--json"}, baseArgs...)...)
	preview := decodeInitJSON(t, rawPreview)
	if errPreview != "" || preview.Mode != "preview" || preview.Status != "preview" || preview.Applied {
		t.Fatalf("unexpected preview mode/status: %+v stderr=%q", preview, errPreview)
	}
	if !preview.Workspace.GitRepository || preview.Workspace.GitRoot != repo || preview.Workspace.HeadRevision != head {
		t.Fatalf("preview failed to resolve Git root/HEAD from subdir: %+v", preview.Workspace)
	}
	if preview.Daemon.State != "not_running" || preview.Team.Mode != "mixed" ||
		preview.Team.Coordinator.Agent != "codex" || preview.Team.Developer.Agent != "agy" {
		t.Fatalf("unexpected daemon/team preview: daemon=%+v team=%+v", preview.Daemon, preview.Team)
	}
	assertOfflineMixedPreviewAgents(t, preview.Agents)
	if len(preview.MissingInputs) != 2 || !preview.Isolation.NativeSandboxDefault || preview.Isolation.LandlockOptIn || preview.Isolation.LandlockSupported {
		t.Fatalf("unexpected missing_inputs or isolation: missing=%+v iso=%+v", preview.MissingInputs, preview.Isolation)
	}
	textOut, textErr := runInitCLI(t, 0, baseArgs...)
	if textErr != "" || !strings.Contains(textOut, "Artel init (preview): preview") || !strings.Contains(textOut, "Unverified") {
		t.Fatalf("unexpected human preview text:\n%s\nstderr=%s", textOut, textErr)
	}
	assertPathsAbsent(t, fx.acpCfgPath, fx.profiles, fx.dataDir, fx.tokenPath)
}

func assertPathsAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, absent := range paths {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("preview unexpectedly created %s", absent)
		}
	}
}

func assertPreparedMixedConfigValid(t *testing.T, fx initTestFixture, applied initReport) {
	t.Helper()
	if applied.Status != "prepared" || !applied.Applied || applied.Prepared == nil || !applied.Prepared.ConfigValid || !applied.Prepared.Changed {
		t.Fatalf("unexpected prepared result: %+v", applied)
	}
	if !strings.Contains(applied.Prepared.ManualStartShell, "--acp-config") || !strings.Contains(applied.Prepared.ManualStartShell, fx.arteld) {
		t.Fatalf("missing manual arteld start command: %+v", applied.Prepared)
	}
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatalf("prepared acp.json failed acp.ReadConfig: %v", err)
	}
	if len(cfg.Projects) != 0 {
		t.Fatalf("offline init must not create trial projects in acp.json, got %d", len(cfg.Projects))
	}
	if cfg.Profiles["codex-coordinator"].Model != "gpt-5.4" || cfg.Profiles["agy-developer"].Model != "gemini-neon" {
		t.Fatalf("unexpected prepared profiles: %+v", cfg.Profiles)
	}
	if dev := cfg.Profiles["agy-developer"]; dev.Level == nil || *dev.Level != (acp.Level{ID: "mode", Value: "accept-edits"}) || len(dev.Options) != 0 {
		t.Fatalf("explicit agy mode must take precedence: %+v", dev)
	}
	if !strings.Contains(strings.Join(cfg.Profiles["agy-developer"].Command, " "), "--sandbox") {
		t.Fatalf("expected native --sandbox in agy profile: %+v", cfg.Profiles["agy-developer"].Command)
	}
	if cfg.ReviewProfiles["revmux-default"].CodexSandbox != "read-only" {
		t.Fatalf("expected read-only codex_sandbox in prepared revmux profile: %+v", cfg.ReviewProfiles["revmux-default"])
	}
	if res, ok := cfg.ResearchProfiles["codex-native"]; !ok || res.EffectiveMode() != acp.ResearchNative || !res.ValidNative() {
		t.Fatalf("expected valid native codex research profile, got %+v", cfg.ResearchProfiles)
	}
}

func TestInitOfflinePreviewNoWriteMixedTeamAndPrepare(t *testing.T) {
	origLandlock := probeLandlockIsolation
	probeLandlockIsolation = func() error { return errors.New("landlock disabled in test") }
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy", "claude", "pi", "revmux"})
	reposDir := canonicalProjectTempDir(t)
	repo, head := newTempGitRepo(t, reposDir, "demo-repo")
	subDir := filepath.Join(repo, "nested", "pkg")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}

	baseArgs := []string{"--root", subDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld}
	assertOfflineMixedPreview(t, fx, repo, head, baseArgs)

	// --apply without explicit models fails (exit 2) without writing files (never guesses models).
	_, errNoModel := runInitCLI(t, 2, append([]string{"--apply"}, baseArgs...)...)
	if !strings.Contains(errNoModel, "--coordinator-model") {
		t.Fatalf("expected explicit model requirement error, got %q", errNoModel)
	}
	if _, err := os.Stat(fx.acpCfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed apply created %s", fx.acpCfgPath)
	}

	// --apply with explicit models + native research + revmux prepares and validates private 0600 acp.json.
	applyArgs := append([]string{
		"--apply", "--json",
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4", "--coordinator-level", "reasoning_effort=high",
		"--developer", "agy", "--developer-model", "gemini-neon", "--developer-level", "mode=accept-edits",
		"--review-mode", "revmux",
		"--with-research",
	}, baseArgs...)
	rawApplied, errApplied := runInitCLI(t, 0, applyArgs...)
	if errApplied != "" {
		t.Fatalf("unexpected apply stderr: %s", errApplied)
	}
	assertPreparedMixedConfigValid(t, fx, decodeInitJSON(t, rawApplied))

	// Repeating the exact same --apply is idempotent (changed=false, preserves existing profiles).
	rawRepeat, errRepeat := runInitCLI(t, 0, applyArgs...)
	repeat := decodeInitJSON(t, rawRepeat)
	if errRepeat != "" || repeat.Status != "prepared" || repeat.Prepared == nil || repeat.Prepared.Changed || len(repeat.Prepared.CreatedProfiles) != 0 {
		t.Fatalf("expected idempotent repeat with changed=false, got %+v stderr=%q", repeat.Prepared, errRepeat)
	}

	// Attempting to overwrite an existing profile with a different model fails closed without modifying acp.json.
	conflictArgs := append([]string{
		"--apply", "--coordinator", "codex", "--coordinator-model", "different-model",
		"--developer", "agy", "--developer-model", "gemini-neon",
	}, baseArgs...)
	_, errConflict := runInitCLI(t, 1, conflictArgs...)
	if !strings.Contains(errConflict, "refusing to overwrite") {
		t.Fatalf("expected existing profile conflict error, got %q", errConflict)
	}
	if afterCfg, err := acp.ReadConfig(fx.acpCfgPath); err != nil || afterCfg.Profiles["codex-coordinator"].Model != "gpt-5.4" {
		t.Fatalf("existing profile was modified after conflict: %+v err=%v", afterCfg.Profiles, err)
	}

	// --isolation landlock fails closed when host lacks Landlock ABI >= 9.
	if _, errLandlock := runInitCLI(t, 1, append([]string{"--apply", "--isolation", "landlock"}, baseArgs...)...); !strings.Contains(errLandlock, "landlock") {
		t.Fatalf("expected fail-closed landlock error, got %q", errLandlock)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func injectStaticProjectIntoACPConfig(t *testing.T, acpCfgPath, staticProjID string) {
	t.Helper()
	rawExisting, err := local.ReadPrivateFile(acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var existingDoc map[string]json.RawMessage
	if err := json.Unmarshal(rawExisting, &existingDoc); err != nil {
		t.Fatal(err)
	}
	existingDoc["projects"] = json.RawMessage(`{"` + staticProjID + `":{"coordinator_profile":"agy-coordinator","developer_profile":"agy-developer"}}`)
	updatedExisting, err := json.MarshalIndent(existingDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(acpCfgPath, append(updatedExisting, '\n'), true); err != nil {
		t.Fatal(err)
	}
}

func assertOfflinePreserveStaticAndUnsafeRejected(t *testing.T, fx initTestFixture, emptyDir string) {
	t.Helper()
	staticProjID := uuid.NewV4().String()
	injectStaticProjectIntoACPConfig(t, fx.acpCfgPath, staticProjID)
	writeProjectSentinel(t, fx.binDir, "claude-agent-acp", fx.marker)
	rawAdd, _ := runInitCLI(t, 0,
		"--apply", "--json", "--root", emptyDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--developer", "claude", "--developer-model", "claude-opus-4-6",
	)
	if added := decodeInitJSON(t, rawAdd); added.Status != "prepared" || !added.Prepared.Changed {
		t.Fatalf("expected new claude profile added while preserving agy-coordinator: %+v", added.Prepared)
	}
	cfg2, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil || cfg2.Profiles["claude-developer"].Model != "claude-opus-4-6" {
		t.Fatalf("unexpected updated config: err=%v profiles=%+v", err, cfg2.Profiles)
	}
	if _, ok := cfg2.Projects[staticProjID]; !ok || cfg2.Profiles["agy-coordinator"].Home == "" || cfg2.Profiles["agy-developer"].Home == "" {
		t.Fatalf("existing static project or profiles were lost: %+v", cfg2)
	}

	unsafeCfg := filepath.Join(canonicalProjectTempDir(t), "unsafe-acp.json")
	// #nosec G306 -- Intentional unsafe permissions for fail-closed test.
	if err := os.WriteFile(unsafeCfg, []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errUnsafe := runInitCLI(t, 1, "--apply", "--acp-config", unsafeCfg, "--root", emptyDir, "--artelctl", fx.artelctl); !strings.Contains(errUnsafe, "invalid or unsafe") {
		t.Fatalf("expected fail-closed unsafe config error, got %q", errUnsafe)
	}
}

func TestInitOfflineSingleAgentIsolatedSessionsAndLandlockOptIn(t *testing.T) {
	origLandlock := probeLandlockIsolation
	probeLandlockIsolation = func() error { return nil }
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	fx := newInitOfflineFixture(t, []string{"agy"})
	emptyDir := canonicalProjectTempDir(t)

	rawPrev, _ := runInitCLI(t, 0, "--json", "--root", emptyDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld)
	prev := decodeInitJSON(t, rawPrev)
	if prev.Workspace.GitRepository || len(prev.Blockers) != 0 || prev.Team.Mode != "single_agent_isolated_sessions" || !prev.Team.SeparateSessionsEnforced {
		t.Fatalf("expected cold-start single_agent_isolated_sessions, got ws=%+v blockers=%+v team=%+v", prev.Workspace, prev.Blockers, prev.Team)
	}
	if prev.Team.Coordinator.ProfileName != "agy-coordinator" || prev.Team.Developer.ProfileName != "agy-developer" {
		t.Fatalf("expected distinct role profile names for single agent, got %+v", prev.Team)
	}

	rawApply, _ := runInitCLI(t, 0,
		"--apply", "--json", "--root", emptyDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator-model", "gemini-2.5-pro", "--developer-model", "gemini-2.5-pro", "--isolation", "landlock",
	)
	if res := decodeInitJSON(t, rawApply); res.Status != "prepared" || res.Prepared == nil || !res.Prepared.ConfigValid {
		t.Fatalf("unexpected cold-start single-agent apply result: %+v", res)
	}
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatalf("acp.ReadConfig failed: %v", err)
	}
	for _, name := range []string{"agy-coordinator", "agy-developer"} {
		if got := cfg.Profiles[name].Options; !slices.Equal(got, []acp.Option{{ID: "mode", Value: "auto"}}) {
			t.Fatalf("%s: expected ACP auto mode, got %+v", name, got)
		}
	}
	if cfg.Profiles["agy-coordinator"].Home == "" || cfg.Profiles["agy-coordinator"].Home == cfg.Profiles["agy-developer"].Home {
		t.Fatalf("single-agent roles must get separate private HOMEs: %+v", cfg.Profiles)
	}
	if resCfg, ok := cfg.ResearchProfiles["landlock"]; !ok || resCfg.EffectiveMode() != acp.ResearchLandlock {
		t.Fatalf("expected opt-in landlock research profile, got %+v", cfg.ResearchProfiles)
	}

	assertOfflinePreserveStaticAndUnsafeRejected(t, fx, emptyDir)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitOutputNoLeaks(t *testing.T, label, raw string, forbidden ...string) {
	t.Helper()
	for _, secret := range forbidden {
		if strings.Contains(raw, secret) {
			t.Fatalf("%s leaked %q:\n%s", label, secret, raw)
		}
	}
}

func assertLiveInitRepeatAndGuards(t *testing.T, env *projectCLITestEnv, repoA string, attached initReport, common []string) {
	t.Helper()
	rawRepeat, errRepeat := runInitCLI(t, 0, append([]string{"--apply", "--json"}, common...)...)
	repeat := decodeInitJSON(t, rawRepeat)
	if errRepeat != "" || repeat.Status != "already_configured" || repeat.Applied || repeat.CurrentProject == nil || !repeat.CurrentProject.Attached {
		t.Fatalf("expected already_configured on repeat, got %+v stderr=%q", repeat, errRepeat)
	}
	if repeat.Team.Coordinator.ProfileName != "coord" || repeat.Team.Developer.ProfileName != "dev" ||
		repeat.Team.ReviewProfile != "revmux-std" || repeat.Team.MaxConcurrentRequests != 2 {
		t.Fatalf("repeat did not show actual bound configuration: %+v", repeat.Team)
	}
	if items := env.listProjects(t); len(items) != 1 {
		t.Fatalf("repeat init duplicated project: %+v", items)
	}

	if _, errWeaken := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--review-mode", "coordinator"}, common...)...); !strings.Contains(errWeaken, "weaken") {
		t.Fatalf("expected policy weakening rejection, got %q", errWeaken)
	}
	if _, errSwap := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--coordinator", "dev"}, common...)...); !strings.Contains(errSwap, "already configured") {
		t.Fatalf("expected existing binding immutability error, got %q", errSwap)
	}

	rawBadEp, _ := runInitCLI(t, 0, "--json", "--root", repoA, "--endpoint", "https://127.0.0.1:65432", "--token-file", env.tokenPath)
	if badEp := decodeInitJSON(t, rawBadEp); badEp.Daemon.State != "discovery_error" {
		t.Fatalf("expected discovery_error for unverified endpoint, got %+v", badEp.Daemon)
	}
	_, _ = runInitCLI(t, 1, "--apply", "--approve-attach", "--root", repoA, "--endpoint", "https://127.0.0.1:65432", "--token-file", env.tokenPath)

	archived := true
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+attached.Attachment.Project.ID, app.Command{
		Action:          app.EditProject,
		ProjectID:       attached.Attachment.Project.ID,
		Archived:        &archived,
		ExpectedVersion: attached.Attachment.Project.Version,
	}); err != nil {
		t.Fatal(err)
	}
	rawNotReady, errNotReady := runInitCLI(t, 3, append([]string{"--apply", "--json", "--project", attached.Attachment.Project.ID}, common...)...)
	if errNotReady != "" {
		t.Fatalf("expected empty stderr on readiness exit 3, got %q", errNotReady)
	}
	if notReady := decodeInitJSON(t, rawNotReady); notReady.Readiness == nil || notReady.Readiness.Ready {
		t.Fatalf("expected ready=false on exit 3, got %+v", notReady.Readiness)
	}
}

func assertLiveInitPreviewAndApprovalGate(t *testing.T, env *projectCLITestEnv, cfg acp.Config, headA string, common, forbidden []string) {
	t.Helper()
	rawPrev, errPrev := runInitCLI(t, 0, append([]string{"--json"}, common...)...)
	prev := decodeInitJSON(t, rawPrev)
	if errPrev != "" || prev.Daemon.State != "running" || !prev.Daemon.OwnerAuthOK || !prev.Daemon.ACPConfigLoaded {
		t.Fatalf("expected running authenticated daemon in preview: %+v stderr=%q", prev.Daemon, errPrev)
	}
	if prev.Team.Mode != "indeterminate" || prev.Team.Coordinator.ProfileName != "coord" || prev.Team.Developer.ProfileName != "dev" ||
		prev.Team.Coordinator.ProfileVersion != cfg.Profiles["coord"].Version() {
		t.Fatalf("expected pinned indeterminate daemon catalog recommendation for unknown adapter binaries, got %+v", prev.Team)
	}
	if !strings.Contains(strings.Join(prev.NextSteps, "\n"), "--expected-head "+headA) {
		t.Fatalf("live preview must pin --expected-head %s in generated apply command: %+v", headA, prev.NextSteps)
	}
	assertInitOutputNoLeaks(t, "live preview", rawPrev, forbidden...)
	if items := env.listProjects(t); len(items) != 0 {
		t.Fatalf("live preview must not create any project, got %+v", items)
	}
	if _, errNoApprove := runInitCLI(t, 2, append([]string{"--apply"}, common...)...); !strings.Contains(errNoApprove, "--approve-attach") {
		t.Fatalf("expected --approve-attach requirement, got %q", errNoApprove)
	}
	if items := env.listProjects(t); len(items) != 0 {
		t.Fatalf("unapproved apply must not create any project, got %+v", items)
	}
}

func TestInitLiveDaemonReuseAttachReadinessRepeatAndGuards(t *testing.T) {
	env, _, marker, cfg := newProjectAttachCLITestEnv(t)
	reposDir := canonicalProjectTempDir(t)
	repoA, headA := newTempGitRepo(t, reposDir, "live-init-a")
	common := []string{"--root", repoA, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
	forbidden := []string{env.token, "private-cli-bins", "private-coord-home", "fake-acp"}

	assertLiveInitPreviewAndApprovalGate(t, env, cfg, headA, common, forbidden)

	attachArgs := append([]string{
		"--apply", "--approve-attach", "--json",
		"--name", "Live Init A", "--review-mode", "revmux", "--review", "revmux-std",
		"--delivery-checks", "checks-std", "--max-concurrent", "2", "--request-id", uuid.NewV4().String(),
	}, common...)
	rawAttached, errAttached := runInitCLI(t, 0, attachArgs...)
	attached := decodeInitJSON(t, rawAttached)
	if errAttached != "" || attached.Status != "attached" || !attached.Applied || attached.Attachment == nil || attached.Readiness == nil {
		t.Fatalf("unexpected live attach output: %+v stderr=%q", attached, errAttached)
	}
	if attached.Attachment.HeadRevision != headA || !attached.Readiness.Ready ||
		attached.Readiness.Configured.BindingSource != app.BindingSourceDurable ||
		attached.Readiness.Configured.CoordinatorProfile == nil || len(attached.Unverified) == 0 {
		t.Fatalf("unexpected attach receipt or readiness: receipt=%+v readiness=%+v", attached.Attachment, attached.Readiness)
	}
	assertInitOutputNoLeaks(t, "live attach", rawAttached, forbidden...)

	assertLiveInitRepeatAndGuards(t, env, repoA, attached, common)
	assertInitNoSentinelExec(t, marker)
}

func TestInitLiveManualModeDaemonRefusesAttachWithoutRestart(t *testing.T) {
	home := canonicalProjectTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := local.InitToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(paths.DataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, false, acp.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachSvc)))

	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "manual-repo")
	rawPrev, _ := runInitCLI(t, 0, "--json", "--root", repo, "--endpoint", server.URL, "--token-file", paths.TokenFile, "--data-dir", paths.DataDir)
	prev := decodeInitJSON(t, rawPrev)
	if prev.Daemon.State != "running" || prev.Daemon.ACPConfigLoaded {
		t.Fatalf("expected running manual-mode daemon, got %+v", prev.Daemon)
	}
	_, errApply := runInitCLI(t, 1, "--apply", "--approve-attach", "--root", repo, "--endpoint", server.URL, "--token-file", paths.TokenFile, "--data-dir", paths.DataDir)
	if !strings.Contains(errApply, "--acp-config") {
		t.Fatalf("expected manual-mode refusal message, got %q", errApply)
	}
}

func TestInitCLIFlagValidationAndHelp(t *testing.T) {
	helpOut, helpErr := runInitCLI(t, 0, "--help")
	if helpErr != "" || !strings.Contains(helpOut, "Usage: artelctl init [flags]") || !strings.Contains(helpOut, "--approve-attach") {
		t.Fatalf("unexpected init --help output:\n%s\nstderr=%s", helpOut, helpErr)
	}
	for _, bad := range [][]string{
		{"--isolation", "none"},
		{"--review-mode", "invalid"},
		{"--coordinator", ""},
		{"--coordinator-version", strings.Repeat("a", 64)},
		{"--expected-head", "not-a-valid-sha"},
		{"--max-concurrent", "9"},
		{"extra-positional"},
	} {
		out, errText := runInitCLI(t, 2, bad...)
		if out != "" || errText == "" {
			t.Fatalf("expected exit 2 stderr for %v, got out=%q err=%q", bad, out, errText)
		}
	}
}

func newLiveInitEnvWithResearch(t *testing.T, includeLandlock bool) (*projectCLITestEnv, string, acp.Config) {
	t.Helper()
	home := canonicalProjectTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := local.InitToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(paths.DataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	baseDir := canonicalProjectTempDir(t)
	marker := filepath.Join(baseDir, "sentinel.log")
	binDir := filepath.Join(baseDir, "bins")
	coordHome := filepath.Join(baseDir, "coord-home")
	devHome := filepath.Join(baseDir, "dev-home")
	for _, dir := range []string{binDir, coordHome, devHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	adapterBin := writeProjectSentinel(t, binDir, "fake-acp", marker)
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"},
		},
	}
	if includeLandlock {
		cfg.ResearchProfiles = map[string]acp.ResearchConfig{
			"landlock-std": {Mode: acp.ResearchLandlock},
		}
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachSvc)))
	return &projectCLITestEnv{
		home: home, dataDir: paths.DataDir, tokenPath: paths.TokenFile, token: token, store: st, server: server, endpoint: server.URL,
	}, marker, cfg
}

func TestInitLiveExplicitProjectRootReadinessAndDiscoveryGuards(t *testing.T) {
	env, marker, _ := newLiveInitEnvWithResearch(t, false)
	reposDir := canonicalProjectTempDir(t)
	repoA, _ := newTempGitRepo(t, reposDir, "repo-a")
	repoB, _ := newTempGitRepo(t, reposDir, "repo-b")

	// 1. Unknown --project UUID must fail closed and create zero projects.
	unknownID := uuid.NewV4().String()
	_, errUnknown := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--project", unknownID, "--root", repoA,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !strings.Contains(errUnknown, "--project UUID was not found") || len(env.listProjects(t)) != 0 {
		t.Fatalf("unknown --project must fail without creating project: err=%q items=%+v", errUnknown, env.listProjects(t))
	}

	// 2. Existing unbound project with mismatched --root fails closed before write.
	projA := env.registerProject(t, "--name", "Unbound A", "--root", repoA)
	_, errMismatch := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--project", projA.ID, "--root", repoB,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !strings.Contains(errMismatch, "does not match registered project root") {
		t.Fatalf("expected root mismatch error on unbound project, got %q", errMismatch)
	}

	// Attach projA properly, then verify repeat with mismatched --root also fails closed.
	runInitCLI(t, 0,
		"--apply", "--approve-attach", "--json", "--project", projA.ID, "--root", repoA,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	_, errRepeatMismatch := runInitCLI(t, 1,
		"--apply", "--project", projA.ID, "--root", repoB,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !strings.Contains(errRepeatMismatch, "does not match registered project root") {
		t.Fatalf("expected root mismatch error on repeat, got %q", errRepeatMismatch)
	}

	// 3. Failing readiness check on matched project blocks apply before any attach call.
	assertInitBlocksOnReadinessFetchError(t, env, projA.ID, repoA)

	// 4. Sibling Git roots differing by trailing space and non-containing Git toplevels must never select or attach a neighbor.
	assertInitDistinctGitRootsAndContainment(t)

	// 5. Corrupted/incompatible daemon discovery without --endpoint must NOT fall back to offline prepare.
	origDiscover := discoverDaemon
	discoverDaemon = func(string) (local.DaemonConnection, error) {
		return local.DaemonConnection{}, errors.New("incompatible daemon discovery version")
	}
	t.Cleanup(func() { discoverDaemon = origDiscover })
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp"})
	rawDamaged, _ := runInitCLI(t, 0, "--json", "--root", repoA, "--artelctl", fx.artelctl)
	if damaged := decodeInitJSON(t, rawDamaged); damaged.Daemon.State != "discovery_error" {
		t.Fatalf("expected discovery_error without --endpoint on corrupt discovery, got %+v", damaged.Daemon)
	}
	_, _ = runInitCLI(t, 1, "--apply", "--root", repoA, "--artelctl", fx.artelctl, "--coordinator-model", "gpt-5.4", "--developer-model", "gpt-5.4")
	assertPathsAbsent(t, fx.acpCfgPath)
	assertInitNoSentinelExec(t, marker)
}

func assertInitDistinctGitRootsAndContainment(t *testing.T) {
	t.Helper()
	env, marker, _ := newLiveInitEnvWithResearch(t, false)
	dir := canonicalProjectTempDir(t)
	sibling, _ := newTempGitRepo(t, dir, "alpha")
	target, targetHead := newTempGitRepo(t, dir, "alpha ")
	sub := filepath.Join(target, "src")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	common := []string{"--root", sub, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}

	rawPrev, errPrev := runInitCLI(t, 0, append([]string{"--json"}, common...)...)
	if errPrev != "" {
		t.Fatalf("unexpected stderr on trailing-space repo preview: %q", errPrev)
	}
	prev := decodeInitJSON(t, rawPrev)
	if !prev.Workspace.GitRepository || prev.Workspace.GitRoot != target || prev.Workspace.HeadRevision != targetHead {
		t.Fatalf("preview selected wrong root for %q: got %+v want root=%q (not sibling %q)", sub, prev.Workspace, target, sibling)
	}

	rawAttach, errAttach := runInitCLI(t, 0, append([]string{"--apply", "--approve-attach", "--json"}, common...)...)
	if errAttach != "" {
		t.Fatalf("unexpected stderr on trailing-space repo attach: %q", errAttach)
	}
	attached := decodeInitJSON(t, rawAttach)
	if attached.Status != "attached" || attached.Attachment == nil || attached.Attachment.Project.RootPath != target || attached.Attachment.HeadRevision != targetHead {
		t.Fatalf("attach registered wrong root: got %+v want root=%q head=%q", attached.Attachment, target, targetHead)
	}
	items := env.listProjects(t)
	if len(items) != 1 || items[0].RootPath != target {
		t.Fatalf("expected exactly target %q registered, got %+v", target, items)
	}

	rawRepeat, errRepeat := runInitCLI(t, 0, append([]string{"--json"}, common...)...)
	if errRepeat != "" {
		t.Fatalf("unexpected stderr on trailing-space repeat: %q", errRepeat)
	}
	if rep := decodeInitJSON(t, rawRepeat); rep.Status != "already_configured" || rep.CurrentProject == nil || rep.CurrentProject.Project.RootPath != target {
		t.Fatalf("expected already_configured for %q on repeat, got status=%q current=%+v", target, rep.Status, rep.CurrentProject)
	}

	assertInitRedirectedGitTopLevelBlocked(t, env, dir, sibling, target)
	assertInitNoSentinelExec(t, marker)
}

func assertInitRedirectedGitTopLevelBlocked(t *testing.T, env *projectCLITestEnv, dir, sibling, target string) {
	t.Helper()
	// Non-containing git toplevel (core.worktree pointing to a sibling) must fail closed without selecting or attaching the sibling.
	redirectDir := filepath.Join(dir, "redirected")
	if err := os.Mkdir(redirectDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, redirectDir, "init")
	runCLIGit(t, redirectDir, "config", "core.worktree", sibling)
	redirectCommon := []string{"--root", redirectDir, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
	rawRedir, _ := runInitCLI(t, 0, append([]string{"--json"}, redirectCommon...)...)
	redirPrev := decodeInitJSON(t, rawRedir)
	if redirPrev.Workspace.GitRepository || redirPrev.Workspace.GitRoot != "" || len(redirPrev.Blockers) == 0 ||
		strings.Contains(strings.Join(redirPrev.NextSteps, "\n"), "--approve-attach") {
		t.Fatalf("redirected non-containing git root must be blocked: ws=%+v blockers=%+v next=%+v", redirPrev.Workspace, redirPrev.Blockers, redirPrev.NextSteps)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply", "--approve-attach"}, redirectCommon...)...)
	if itemsAfter := env.listProjects(t); len(itemsAfter) != 1 || itemsAfter[0].RootPath != target {
		t.Fatalf("redirected non-containing git root must not attach sibling: %+v", itemsAfter)
	}
}

func assertInitBlocksOnReadinessFetchError(t *testing.T, env *projectCLITestEnv, projID, repoA string) {
	t.Helper()
	attachCalled := false
	errSrv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/acp/profiles":
			_, _ = w.Write([]byte(`{"acp_config_loaded":true,"profiles":[{"name":"coord","version":"` + strings.Repeat("a", 64) + `"}],"review_profiles":[],"research_profiles":[],"delivery_check_profiles":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/attach":
			_ = json.NewEncoder(w).Encode(map[string]string{"request_id": r.Header.Get("Idempotency-Key")})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects":
			_, _ = w.Write([]byte(`{"items":[{"id":"` + projID + `","name":"A","root_path":"` + repoA + `","review_mode":"coordinator","archived":false,"version":1}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/"+projID+"/readiness":
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach":
			attachCalled = true
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer errSrv.Close()
	for _, keyArgs := range [][]string{nil, {"--request-id", uuid.NewV4().String()}} {
		args := []string{"--apply", "--approve-attach", "--project", projID, "--root", repoA,
			"--endpoint", errSrv.URL, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
		_, errReadiness := runInitCLI(t, 1, append(args, keyArgs...)...)
		if attachCalled || !strings.Contains(errReadiness, "readiness") {
			t.Fatalf("readiness fetch error must block before attach: attachCalled=%v err=%q", attachCalled, errReadiness)
		}
	}
}

func TestInitLiveIsolationLandlockAndRepeatActualIsolation(t *testing.T) {
	origLandlock := probeLandlockIsolation
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	// 1. Unavailable Landlock + missing research profile: preview reports effective_mode=unavailable and apply creates zero projects.
	probeLandlockIsolation = func() error { return errors.New("landlock disabled") }
	envNoRes, markerNoRes, _ := newLiveInitEnvWithResearch(t, false)
	repoA, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "iso-a")
	commonNoRes := []string{"--root", repoA, "--endpoint", envNoRes.endpoint, "--token-file", envNoRes.tokenPath, "--data-dir", envNoRes.dataDir}
	rawPrev, _ := runInitCLI(t, 0, append([]string{"--json", "--isolation", "landlock"}, commonNoRes...)...)
	if prev := decodeInitJSON(t, rawPrev); prev.Isolation.EffectiveMode == "landlock" || len(prev.Blockers) == 0 {
		t.Fatalf("unsupported live landlock must not claim effective_mode=landlock: iso=%+v blockers=%+v", prev.Isolation, prev.Blockers)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--isolation", "landlock"}, commonNoRes...)...)
	if len(envNoRes.listProjects(t)) != 0 {
		t.Fatalf("unsupported live landlock created project: %+v", envNoRes.listProjects(t))
	}

	// 2. Supported Landlock but no landlock research profile in catalog still blocks before write.
	probeLandlockIsolation = func() error { return nil }
	_, errMissingRes := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--isolation", "landlock"}, commonNoRes...)...)
	if !strings.Contains(errMissingRes, "landlock research profile") || len(envNoRes.listProjects(t)) != 0 {
		t.Fatalf("missing landlock profile must block: err=%q items=%+v", errMissingRes, envNoRes.listProjects(t))
	}
	assertInitNoSentinelExec(t, markerNoRes)

	// 3. Supported Landlock + landlock profile in catalog: on Landlock-capable hosts attaches cleanly,
	//    repeat shows actual landlock isolation, weakening to native refused; on hosts without Landlock ABI >= 9
	//    the daemon must still refuse the attach fail-closed with zero projects created.
	envWithRes, markerWithRes, _ := newLiveInitEnvWithResearch(t, true)
	repoB, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "iso-b")
	commonWithRes := []string{"--root", repoB, "--endpoint", envWithRes.endpoint, "--token-file", envWithRes.tokenPath, "--data-dir", envWithRes.dataDir}
	if acp.ProbeResearchIsolation() != nil {
		if _, errDaemon := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--json", "--isolation", "landlock"}, commonWithRes...)...); !strings.Contains(errDaemon, "research isolation is unavailable on this host") || !strings.Contains(errDaemon, "HTTP 409") || len(envWithRes.listProjects(t)) != 0 {
			t.Fatalf("daemon must refuse Landlock attach on host without ABI >= 9: err=%q items=%+v", errDaemon, envWithRes.listProjects(t))
		}
		assertInitNoSentinelExec(t, markerWithRes)
		return
	}
	rawAtt, _ := runInitCLI(t, 0, append([]string{"--apply", "--approve-attach", "--json", "--isolation", "landlock"}, commonWithRes...)...)
	if att := decodeInitJSON(t, rawAtt); att.Status != "attached" || att.Isolation.EffectiveMode != "landlock" {
		t.Fatalf("expected attached project with effective landlock isolation: %+v", att.Isolation)
	}
	rawRep, _ := runInitCLI(t, 0, append([]string{"--json"}, commonWithRes...)...)
	if rep := decodeInitJSON(t, rawRep); rep.Status != "already_configured" || rep.Isolation.EffectiveMode != "landlock" || !rep.Isolation.LandlockOptIn {
		t.Fatalf("repeat must show actual bound landlock isolation: %+v", rep.Isolation)
	}
	if _, errWeaken := runInitCLI(t, 1, append([]string{"--apply", "--isolation", "native"}, commonWithRes...)...); !strings.Contains(errWeaken, "weaken") {
		t.Fatalf("expected policy weakening rejection on landlock->native repeat, got %q", errWeaken)
	}
	assertInitNoSentinelExec(t, markerWithRes)
}

func TestInitOfflineAtomicValidationCollisionPolicyAndHints(t *testing.T) {
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy", "revmux"})
	reposDir := canonicalProjectTempDir(t)
	repoWithSpace, _ := newTempGitRepo(t, reposDir, "demo repo")

	// 1. Prepare with revmux + max-concurrent 3 + non-default paths: follow-up attach hint preserves all selected parameters safely quoted.
	rawPrep, _ := runInitCLI(t, 0,
		"--apply", "--json", "--root", repoWithSpace, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--data-dir", fx.dataDir, "--token-file", fx.tokenPath,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--review-mode", "revmux", "--max-concurrent", "3",
	)
	prep := decodeInitJSON(t, rawPrep)
	joinedSteps := strings.Join(prep.NextSteps, "\n")
	for _, want := range []string{"--review-mode revmux", "--review revmux-default", "--max-concurrent 3", "--coordinator codex-coordinator", "--developer agy-developer", "'" + repoWithSpace + "'"} {
		if !strings.Contains(joinedSteps, want) {
			t.Fatalf("prepared follow-up hint lost %q:\n%s", want, joinedSteps)
		}
	}
	beforeBytes, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Conflicting research HOME (--research codex-coordinator) fails closed WITHOUT corrupting acp.json or writing into codex-coordinator-home.
	_, errCollision := runInitCLI(t, 1,
		"--apply", "--root", repoWithSpace, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "codex-coordinator", "--research-model", "gpt-5.4",
	)
	if !strings.Contains(errCollision, "overlaps") {
		t.Fatalf("expected HOME overlap error, got %q", errCollision)
	}
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)
	assertPathsAbsent(t, filepath.Join(fx.profiles, "codex-coordinator-home", ".codex", "config.toml"))

	// 3. Unverified pre-existing native research policy file (0600, arbitrary contents) must NOT be marked trusted.
	unverifiedPolicyDir := filepath.Join(fx.profiles, "unverified-res-home", ".codex")
	if err := os.MkdirAll(unverifiedPolicyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unverifiedPolicy := filepath.Join(unverifiedPolicyDir, "config.toml")
	if err := local.WritePrivateFile(unverifiedPolicy, []byte("[permissions.net]\nenabled = true\n"), false); err != nil {
		t.Fatal(err)
	}
	_, errUnverified := runInitCLI(t, 1,
		"--apply", "--root", repoWithSpace, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "unverified-res", "--research-model", "gpt-5.4",
	)
	if !strings.Contains(errUnverified, "unverified contents") {
		t.Fatalf("expected unverified policy refusal, got %q", errUnverified)
	}
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)

	// 4. Explicit null optional section in existing acp.json must not panic when adding a new profile.
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(beforeBytes, &doc); err != nil {
		t.Fatal(err)
	}
	doc["research_profiles"] = json.RawMessage("null")
	withNull, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(fx.acpCfgPath, append(withNull, '\n'), true); err != nil {
		t.Fatal(err)
	}
	runInitCLI(t, 0,
		"--apply", "--json", "--root", repoWithSpace, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "fresh-res", "--research-model", "gpt-5.4",
	)
	if cfgAfter, err := acp.ReadConfig(fx.acpCfgPath); err != nil || cfgAfter.ResearchProfiles["fresh-res"].Profile == nil {
		t.Fatalf("expected valid research profile after null section, err=%v cfg=%+v", err, cfgAfter.ResearchProfiles)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertOfflineConfigIntact(t *testing.T, acpCfgPath string, want []byte) {
	t.Helper()
	got, err := local.ReadPrivateFile(acpCfgPath)
	if err != nil {
		t.Fatalf("read acp.json after failed apply: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("acp.json was modified after failed apply:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if _, err := acp.ReadConfig(acpCfgPath); err != nil {
		t.Fatalf("acp.json became invalid after failed apply: %v", err)
	}
}

func TestInitNamedLandlockResearchChecksHostAndNativeConflict(t *testing.T) {
	origLandlock := probeLandlockIsolation
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	env, marker, _ := newLiveInitEnvWithResearch(t, true)
	repoA, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "named-ll-a")
	common := []string{"--root", repoA, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}

	// 1. Live: --research landlock-std without --isolation when Landlock is unavailable must block before attach.
	probeLandlockIsolation = func() error { return errors.New("landlock disabled") }
	rawBlocked, _ := runInitCLI(t, 0, append([]string{"--json", "--research", "landlock-std"}, common...)...)
	blocked := decodeInitJSON(t, rawBlocked)
	if blocked.Isolation.EffectiveMode == "landlock" || len(blocked.Blockers) == 0 {
		t.Fatalf("named landlock profile without host support must block: iso=%+v blockers=%+v", blocked.Isolation, blocked.Blockers)
	}
	if strings.Contains(strings.Join(blocked.NextSteps, "\n"), "--approve-attach") {
		t.Fatalf("blocked preview must not suggest executable attach command: %+v", blocked.NextSteps)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--research", "landlock-std"}, common...)...)
	if len(env.listProjects(t)) != 0 {
		t.Fatalf("blocked named landlock attach created project: %+v", env.listProjects(t))
	}

	// 2. Live: explicit --isolation native conflicts with --research landlock-std even when Landlock is available.
	probeLandlockIsolation = func() error { return nil }
	_, errConflict := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--isolation", "native", "--research", "landlock-std"}, common...)...)
	if !strings.Contains(errConflict, "conflicts with --isolation native") || len(env.listProjects(t)) != 0 {
		t.Fatalf("expected native vs landlock conflict, err=%q items=%+v", errConflict, env.listProjects(t))
	}

	// 3. Live: --research landlock-std succeeds when host supports Landlock; repeat still shows actual bound landlock isolation even if host support later changes.
	if acp.ProbeResearchIsolation() != nil {
		if _, errDaemon := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--json", "--research", "landlock-std"}, common...)...); !strings.Contains(errDaemon, "research isolation is unavailable on this host") || !strings.Contains(errDaemon, "HTTP 409") || len(env.listProjects(t)) != 0 {
			t.Fatalf("daemon must refuse named Landlock attach on host without ABI >= 9: err=%q items=%+v", errDaemon, env.listProjects(t))
		}
		assertInitNoSentinelExec(t, marker)
		return
	}
	rawOK, _ := runInitCLI(t, 0, append([]string{"--apply", "--approve-attach", "--json", "--research", "landlock-std"}, common...)...)
	if okRep := decodeInitJSON(t, rawOK); okRep.Status != "attached" || okRep.Isolation.EffectiveMode != "landlock" {
		t.Fatalf("expected attached landlock project, got status=%s iso=%+v", okRep.Status, okRep.Isolation)
	}
	probeLandlockIsolation = func() error { return errors.New("landlock toggled off") }
	rawRepeat, _ := runInitCLI(t, 0, append([]string{"--json"}, common...)...)
	if rep := decodeInitJSON(t, rawRepeat); rep.Status != "already_configured" || rep.Isolation.EffectiveMode != "landlock" {
		t.Fatalf("repeat must continue reporting actual bound landlock isolation, got %+v", rep.Isolation)
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitOfflineExplicitVersionsResearchAndBlockedPreviewHints(t *testing.T) {
	origLandlock := probeLandlockIsolation
	probeLandlockIsolation = func() error { return nil }
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy", "revmux"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "ver-repo")
	codexBin := filepath.Join(fx.binDir, "codex")
	codexACP := filepath.Join(fx.binDir, "codex-acp")
	agyBin := filepath.Join(fx.binDir, "agy")

	// 1. Offline preview preserves explicit adapter override flags in the prepare hint.
	rawPrev, _ := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--codex-bin", codexBin, "--codex-acp-bin", codexACP, "--agy-bin", agyBin)
	prevSteps := strings.Join(decodeInitJSON(t, rawPrev).NextSteps, "\n")
	for _, want := range []string{"--codex-bin " + codexBin, "--codex-acp-bin " + codexACP, "--agy-bin " + agyBin} {
		if !strings.Contains(prevSteps, want) {
			t.Fatalf("offline preview prepare hint lost %q:\n%s", want, prevSteps)
		}
	}

	// 2. Prepare valid catalog with landlock research + revmux (direct agy coordinator is Landlock-compatible).
	runInitCLI(t, 0, "--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "codex", "--developer-model", "gpt-5.4",
		"--review-mode", "revmux", "--isolation", "landlock")
	beforeBytes, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Wrong explicit version on offline prepare fails closed without replacing version or touching acp.json,
	//    and preview omits executable --apply hints when blocked.
	badDigest := strings.Repeat("a", 64)
	rawBadPrev, _ := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--coordinator-version", badDigest, "--developer", "codex-developer")
	badPrev := decodeInitJSON(t, rawBadPrev)
	if len(badPrev.Blockers) == 0 || strings.Contains(strings.Join(badPrev.NextSteps, "\n"), "--apply") {
		t.Fatalf("blocked offline preview must not suggest executable --apply: blockers=%+v next=%+v", badPrev.Blockers, badPrev.NextSteps)
	}
	_, errBadVer := runInitCLI(t, 1, "--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--coordinator-version", badDigest, "--developer", "codex-developer")
	if !strings.Contains(errBadVer, "version") {
		t.Fatalf("expected version mismatch error, got %q", errBadVer)
	}
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)

	// 4. Existing --research landlock selected WITHOUT --with-research or --isolation checks Landlock availability
	//    and preserves --research + explicit versions in follow-up attach hint.
	probeLandlockIsolation = func() error { return errors.New("landlock disabled") }
	_, errOfflineLL := runInitCLI(t, 1, "--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--developer", "codex-developer", "--research", "landlock")
	if !strings.Contains(errOfflineLL, "Landlock") {
		t.Fatalf("expected offline named landlock failure when unsupported, got %q", errOfflineLL)
	}

	probeLandlockIsolation = func() error { return nil }
	coordVer := cfg.Profiles["agy-coordinator"].Version()
	resVer := cfg.ResearchProfiles["landlock"].Version()
	rawMatch, _ := runInitCLI(t, 0, "--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--coordinator-version", coordVer,
		"--developer", "codex-developer",
		"--research", "landlock", "--research-version", resVer)
	matchSteps := strings.Join(decodeInitJSON(t, rawMatch).NextSteps, "\n")
	for _, want := range []string{"--coordinator-version " + coordVer, "--research landlock", "--research-version " + resVer} {
		if !strings.Contains(matchSteps, want) {
			t.Fatalf("offline prepare attach hint lost %q:\n%s", want, matchSteps)
		}
	}

	// 5. Live preview with mismatched --coordinator-version omits executable --apply/--approve-attach command.
	env, liveMarker, _ := newLiveInitEnvWithResearch(t, false)
	rawLiveMismatch, _ := runInitCLI(t, 0, "--json", "--root", repo, "--endpoint", env.endpoint, "--token-file", env.tokenPath,
		"--data-dir", env.dataDir, "--coordinator", "coord", "--coordinator-version", badDigest, "--developer", "dev")
	liveMismatch := decodeInitJSON(t, rawLiveMismatch)
	if len(liveMismatch.Blockers) == 0 || strings.Contains(strings.Join(liveMismatch.NextSteps, "\n"), "--approve-attach") {
		t.Fatalf("blocked live preview must omit executable --approve-attach: blockers=%+v next=%+v", liveMismatch.Blockers, liveMismatch.NextSteps)
	}
	assertInitNoSentinelExec(t, fx.marker)
	assertInitNoSentinelExec(t, liveMarker)
}

func commitNewFileForInitTest(t *testing.T, repoDir, filename, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repoDir, filename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, repoDir, "add", filename)
	runCLIGit(t, repoDir, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "-q", "-m", "advance "+filename)
	return runCLIGit(t, repoDir, "rev-parse", "HEAD")
}

type dropFirstAttachResponseProxy struct {
	url      string
	mu       sync.Mutex
	dropped  int
	statuses []int
	bodies   [][]byte
}

func (p *dropFirstAttachResponseProxy) snapshot() (int, [][]byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]byte, len(p.bodies))
	for i, b := range p.bodies {
		out[i] = slices.Clone(b)
	}
	return p.dropped, out
}

func newDropFirstAttachResponseProxy(t *testing.T, env *projectCLITestEnv, targetKey string) *dropFirstAttachResponseProxy {
	t.Helper()
	state := &dropFirstAttachResponseProxy{}
	proxy := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody []byte
		if r.Body != nil {
			var err error
			reqBody, err = io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = r.Body.Close()
		}
		isTarget := r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach" && r.Header.Get("Idempotency-Key") == targetKey
		if isTarget {
			state.mu.Lock()
			state.bodies = append(state.bodies, slices.Clone(reqBody))
			state.mu.Unlock()
		}
		reqClone := r.Clone(r.Context())
		reqClone.RequestURI = ""
		reqClone.URL.Scheme = "https"
		reqClone.URL.Host = env.server.Listener.Addr().String()
		reqClone.Host = env.server.Listener.Addr().String()
		reqClone.Body = io.NopCloser(bytes.NewReader(reqBody))
		reqClone.ContentLength = int64(len(reqBody))
		// #nosec G704 -- Loopback test proxy forwarding exclusively to in-process httptest server.
		resp, err := env.server.Client().Do(reqClone)
		if err != nil {
			t.Errorf("proxy forward failed: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if isTarget {
			state.mu.Lock()
			state.statuses = append(state.statuses, resp.StatusCode)
			shouldDrop := state.dropped == 0
			if shouldDrop {
				state.dropped++
			}
			state.mu.Unlock()
			if shouldDrop {
				_, _ = io.Copy(io.Discard, resp.Body)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(proxy.Close)
	state.url = proxy.URL
	return state
}

func TestInitLostResponseIdempotentReplayAndExpectedHeadPinning(t *testing.T) {
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	reposDir := canonicalProjectTempDir(t)

	// 1. docs+tests-1: preview pins --expected-head A; advancing A->B blocks preview and live attach with zero side effects.
	repoHead, headA := newTempGitRepo(t, reposDir, "head-pin-repo")
	headB := assertInitExpectedHeadDriftRejected(t, env, repoHead, headA)

	// 2. adversarial-7 (CLI): lost response on NEW project attach + replay with same --request-id (even after HEAD moves B->C).
	assertInitNewProjectLostResponseReplay(t, env, repoHead, headB)

	// 3. Existing unbound project attached by --project ID also replays cleanly after lost response and rejects parameter drift.
	assertInitExistingProjectLostResponseReplay(t, env, reposDir)
	assertInitNoSentinelExec(t, marker)
}

func assertInitExpectedHeadDriftRejected(t *testing.T, env *projectCLITestEnv, repoHead, headA string) string {
	t.Helper()
	headCommon := []string{"--root", repoHead, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
	rawPrev, _ := runInitCLI(t, 0, append([]string{"--json"}, headCommon...)...)
	prev := decodeInitJSON(t, rawPrev)
	if !strings.Contains(strings.Join(prev.NextSteps, "\n"), "--expected-head "+headA) {
		t.Fatalf("live preview did not pin --expected-head %s: %+v", headA, prev.NextSteps)
	}
	headB := commitNewFileForInitTest(t, repoHead, "b.txt", "second\n")
	if headB == headA {
		t.Fatalf("expected distinct commit SHA after advancing HEAD")
	}

	rawStalePrev, _ := runInitCLI(t, 0, append([]string{"--json", "--expected-head", headA}, headCommon...)...)
	stalePrev := decodeInitJSON(t, rawStalePrev)
	if len(stalePrev.Blockers) == 0 || strings.Contains(strings.Join(stalePrev.NextSteps, "\n"), "--approve-attach") {
		t.Fatalf("stale --expected-head preview must be blocked without executable apply hint: blockers=%+v next=%+v", stalePrev.Blockers, stalePrev.NextSteps)
	}
	_, errStaleApply := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--expected-head", headA}, headCommon...)...)
	if !strings.Contains(errStaleApply, "expected-head") || len(env.listProjects(t)) != 0 {
		t.Fatalf("stale --expected-head apply must fail without side effects: err=%q items=%+v", errStaleApply, env.listProjects(t))
	}
	_, errStaleReqID := runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--expected-head", headA, "--request-id", uuid.NewV4().String()}, headCommon...)...)
	if !strings.Contains(errStaleReqID, "expected_head") || len(env.listProjects(t)) != 0 {
		t.Fatalf("fresh stale --expected-head with --request-id must be rejected without side effects: err=%q items=%+v", errStaleReqID, env.listProjects(t))
	}
	return headB
}

func assertInitNewProjectLostResponseReplay(t *testing.T, env *projectCLITestEnv, repoHead, headB string) {
	t.Helper()
	reqKeyNew := uuid.NewV4().String()
	proxyNew := newDropFirstAttachResponseProxy(t, env, reqKeyNew)
	newArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Head Pin Repo", "--root", repoHead, "--expected-head", headB,
		"--review-mode", "revmux", "--review", "revmux-std", "--max-concurrent", "2",
		"--request-id", reqKeyNew, "--endpoint", proxyNew.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDropped := runInitCLI(t, 1, newArgs...)
	droppedNew, _ := proxyNew.snapshot()
	if droppedNew != 1 || !strings.Contains(errDropped, reqKeyNew) {
		t.Fatalf("expected dropped response with --request-id retry hint, dropped=%d err=%q", droppedNew, errDropped)
	}
	// Advance HEAD B->C after commit; exact replay with same --request-id and --expected-head B must still replay cleanly!
	_ = commitNewFileForInitTest(t, repoHead, "c.txt", "third\n")
	rawReplay, errReplay := runInitCLI(t, 0, newArgs...)
	if errReplay != "" {
		t.Fatalf("exact new-project retry with same --request-id must succeed, stderr=%q", errReplay)
	}
	replayed := decodeInitJSON(t, rawReplay)
	if replayed.Status != "attached" || replayed.Attachment == nil || replayed.Attachment.HeadRevision != headB || len(env.listProjects(t)) != 1 {
		t.Fatalf("unexpected new-project replay result: %+v items=%+v", replayed, env.listProjects(t))
	}
	_, bodiesNew := proxyNew.snapshot()
	if len(bodiesNew) != 2 || !bytes.Equal(bodiesNew[0], bodiesNew[1]) {
		t.Fatalf("new-project retry changed mutation payload:\nfirst:  %s\nsecond: %s", bodiesNew[0], bodiesNew[1])
	}

	// Changed parameter with same --request-id must fail with server idempotency conflict (no silent already_configured).
	conflictArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Different Name", "--root", repoHead, "--expected-head", headB,
		"--review-mode", "revmux", "--review", "revmux-std", "--max-concurrent", "2",
		"--request-id", reqKeyNew, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errConflict := runInitCLI(t, 1, conflictArgs...); errConflict == "" {
		t.Fatalf("expected idempotency conflict when --name changes with same --request-id")
	}
}

func assertInitExistingProjectLostResponseReplay(t *testing.T, env *projectCLITestEnv, reposDir string) {
	t.Helper()
	repoExisting, headEx := newTempGitRepo(t, reposDir, "existing-replay-repo")
	projEx := env.registerProject(t, "--name", "Existing Unbound", "--root", repoExisting)
	reqKeyEx := uuid.NewV4().String()
	proxyEx := newDropFirstAttachResponseProxy(t, env, reqKeyEx)
	exArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", projEx.ID, "--root", repoExisting, "--expected-head", headEx,
		"--request-id", reqKeyEx, "--endpoint", proxyEx.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errExDrop := runInitCLI(t, 1, exArgs...)
	droppedEx, _ := proxyEx.snapshot()
	if droppedEx != 1 || !strings.Contains(errExDrop, reqKeyEx) {
		t.Fatalf("expected dropped existing-project response, dropped=%d err=%q", droppedEx, errExDrop)
	}
	// Verify the durable binding ALREADY committed on the server before invoking replay.
	preReplayReadiness, _ := env.checkReadiness(t, projEx.ID, 0)
	if !preReplayReadiness.Configured.ACPProjectConfigured || preReplayReadiness.Configured.BindingSource != app.BindingSourceDurable {
		t.Fatalf("expected durable binding committed before replay, got %+v", preReplayReadiness.Configured)
	}
	rawExReplay, errExReplay := runInitCLI(t, 0, exArgs...)
	if errExReplay != "" {
		t.Fatalf("existing-project replay failed: %q", errExReplay)
	}
	if exRep := decodeInitJSON(t, rawExReplay); exRep.Status != "attached" || exRep.Attachment == nil || exRep.Attachment.Project.ID != projEx.ID {
		t.Fatalf("unexpected existing-project replay: %+v", exRep)
	}
	_, bodiesEx := proxyEx.snapshot()
	if len(bodiesEx) != 2 || !bytes.Equal(bodiesEx[0], bodiesEx[1]) {
		t.Fatalf("existing-project retry changed mutation payload:\nfirst:  %s\nsecond: %s", bodiesEx[0], bodiesEx[1])
	}
	exConflict := append(slices.Clone(exArgs), "--max-concurrent", "3")
	if _, errExConflict := runInitCLI(t, 1, exConflict...); errExConflict == "" {
		t.Fatalf("expected conflict when existing-project retry changes --max-concurrent")
	}
}

func newLiveInitEnvWithNamedAdapters(t *testing.T, coordBinName, devBinName string) (*projectCLITestEnv, string) {
	t.Helper()
	home := canonicalProjectTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := local.InitToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(paths.DataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	baseDir := canonicalProjectTempDir(t)
	marker := filepath.Join(baseDir, "sentinel.log")
	binDir := filepath.Join(baseDir, "bins")
	coordHome := filepath.Join(baseDir, "coord-home")
	devHome := filepath.Join(baseDir, "dev-home")
	for _, dir := range []string{binDir, coordHome, devHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	coordBin := writeProjectSentinel(t, binDir, coordBinName, marker)
	devBin := coordBin
	if devBinName != coordBinName {
		devBin = writeProjectSentinel(t, binDir, devBinName, marker)
	}
	coordCmd := []string{coordBin}
	if coordBinName == "codex-acp" {
		coordCmd = []string{"/usr/bin/env", "CODEX_PATH=" + coordBin, coordBin}
	}
	devCmd := []string{devBin}
	if devBinName == "codex-acp" {
		devCmd = []string{"/usr/bin/env", "CODEX_PATH=" + devBin, devBin}
	}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"role-a-coord": {Command: coordCmd, Home: coordHome, Model: "gpt-5.4"},
			"role-b-dev":   {Command: devCmd, Home: devHome, Model: "gemini-neon"},
		},
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachSvc)))
	return &projectCLITestEnv{
		home: home, dataDir: paths.DataDir, tokenPath: paths.TokenFile, token: token, store: st, server: server, endpoint: server.URL,
	}, marker
}

func TestInitTeamModeAdapterClassificationAndOfflineDefaultConflicts(t *testing.T) {
	// 1. adversarial-10: live daemon catalog classifies by safe adapter slug, NEVER by differing profile names.
	reposDir := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, reposDir, "team-mode-repo")
	for _, tc := range []struct {
		name, coordBin, devBin, wantMode string
	}{
		{"same-adapter-distinct-names", "codex-acp", "codex-acp", "single_agent_isolated_sessions"},
		{"unknown-adapters-distinct-names", "custom-a", "custom-b", "indeterminate"},
		{"distinct-known-adapters", "codex-acp", "agy", "mixed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, marker := newLiveInitEnvWithNamedAdapters(t, tc.coordBin, tc.devBin)
			raw, errText := runInitCLI(t, 0, "--json", "--root", repo, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir)
			if errText != "" {
				t.Fatalf("unexpected stderr: %q", errText)
			}
			rep := decodeInitJSON(t, raw)
			if rep.Team.Mode != tc.wantMode {
				t.Fatalf("live team.mode=%q want %q (team=%+v)", rep.Team.Mode, tc.wantMode, rep.Team)
			}
			assertInitNoSentinelExec(t, marker)
		})
	}

	// 2. bugs+impl-3 & adversarial-10 offline: existing default profiles check model & level conflicts for BOTH roles without selectors.
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp"})
	runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator-model", "gpt-5.4", "--coordinator-level", "reasoning_effort=high",
		"--developer-model", "gpt-5.4", "--developer-level", "reasoning_effort=medium",
	)
	beforeBytes, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Re-preview without selectors: two distinct Codex profile names must still report single_agent_isolated_sessions, NOT mixed.
	rawSamePrev, _ := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld)
	if samePrev := decodeInitJSON(t, rawSamePrev); samePrev.Team.Mode != "single_agent_isolated_sessions" || len(samePrev.Blockers) != 0 {
		t.Fatalf("expected single_agent_isolated_sessions with zero blockers, got mode=%q blockers=%+v", samePrev.Team.Mode, samePrev.Blockers)
	}

	// Conflicting models & levels for BOTH roles WITHOUT --coordinator / --developer selectors must block preview and apply!
	rawConflictPrev, _ := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator-model", "other-coord", "--coordinator-level", "reasoning_effort=low",
		"--developer-model", "other-dev", "--developer-level", "reasoning_effort=low",
	)
	conflictPrev := decodeInitJSON(t, rawConflictPrev)
	codes := make(map[string]bool, len(conflictPrev.Blockers))
	for _, b := range conflictPrev.Blockers {
		codes[b.Code] = true
	}
	for _, wantCode := range []string{
		"existing_coordinator_model_conflict",
		"existing_coordinator_level_conflict",
		"existing_developer_model_conflict",
		"existing_developer_level_conflict",
	} {
		if !codes[wantCode] {
			t.Fatalf("offline default preview missed blocker %q: got %+v", wantCode, conflictPrev.Blockers)
		}
	}
	if strings.Contains(strings.Join(conflictPrev.NextSteps, "\n"), "--apply") {
		t.Fatalf("blocked offline preview must not suggest executable --apply: %+v", conflictPrev.NextSteps)
	}
	_, _ = runInitCLI(t, 1, "--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--developer-model", "other-dev", "--developer-level", "reasoning_effort=low",
	)
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitOfflineUnverifiedHeadHintsAndLiveIntentRejection(t *testing.T) {
	// 1. Offline preview & prepared next-steps must NEVER emit --approve-attach without a verified committed HEAD
	//    (unborn repo or --project UUID from non-Git dir); instead suggest read-only live preview preserving flags.
	projectID := uuid.NewV4().String()
	explicitSHA := strings.Repeat("a", 40)
	for _, kind := range []string{"unborn", "project-id", "project-id-with-head", "committed"} {
		t.Run(kind, func(t *testing.T) {
			fx := newInitOfflineFixture(t, []string{"codex", "codex-acp"})
			dir := canonicalProjectTempDir(t)
			args := []string{"--json", "--artelctl", fx.artelctl, "--arteld", fx.arteld, "--coordinator-model", "gpt-5.4", "--developer-model", "gpt-5.4"}
			var wantHead string
			switch kind {
			case "unborn":
				runCLIGit(t, dir, "init", "-q")
				args = append(args, "--root", dir)
			case "project-id":
				t.Chdir(dir)
				args = append(args, "--project", projectID)
			case "project-id-with-head":
				t.Chdir(dir)
				args = append(args, "--project", projectID, "--expected-head", explicitSHA)
			case "committed":
				repo, sha := newTempGitRepo(t, dir, "committed")
				wantHead = sha
				args = append(args, "--root", repo)
			}
			for _, step := range []string{"preview", "prepare"} {
				stepArgs := slices.Clone(args)
				if step == "prepare" {
					stepArgs = append(stepArgs, "--apply")
				}
				raw, errText := runInitCLI(t, 0, stepArgs...)
				if errText != "" {
					t.Fatalf("%s unexpected stderr: %q", step, errText)
				}
				rep := decodeInitJSON(t, raw)
				joined := strings.Join(rep.NextSteps, "\n")
				if kind == "committed" {
					if !strings.Contains(joined, "--approve-attach") || !strings.Contains(joined, "--expected-head "+wantHead) {
						t.Fatalf("%s committed repo must include --approve-attach with --expected-head %s:\n%s", step, wantHead, joined)
					}
				} else {
					if strings.Contains(joined, "--approve-attach") {
						t.Fatalf("%s without verified HEAD must not suggest --approve-attach:\n%s", step, joined)
					}
					if !strings.Contains(joined, "live preview") || !strings.Contains(joined, "--coordinator codex-coordinator") {
						t.Fatalf("%s without verified HEAD must suggest live preview with selected roles:\n%s", step, joined)
					}
					if kind == "project-id-with-head" && !strings.Contains(joined, "--expected-head "+explicitSHA) {
						t.Fatalf("%s lost explicit --expected-head %s:\n%s", step, explicitSHA, joined)
					}
				}
			}
			assertInitNoSentinelExec(t, fx.marker)
		})
	}

	// 2. Live-attach intent (--approve-attach / --request-id) when no daemon is running must fail closed without writing acp.json.
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp"})
	repo, sha := newTempGitRepo(t, canonicalProjectTempDir(t), "live-intent-offline")
	base := []string{"--json", "--apply", "--root", repo, "--expected-head", sha, "--artelctl", fx.artelctl, "--arteld", fx.arteld, "--coordinator-model", "gpt-5.4", "--developer-model", "gpt-5.4"}
	for _, extra := range [][]string{
		{"--approve-attach", "--request-id", uuid.NewV4().String()},
		{"--approve-attach"},
		{"--request-id", uuid.NewV4().String()},
	} {
		out, errText := runInitCLI(t, 1, append(slices.Clone(base), extra...)...)
		if out != "" || !strings.Contains(errText, "running verified arteld") {
			t.Fatalf("offline live-intent %v must fail closed: out=%q err=%q", extra, out, errText)
		}
		assertPathsAbsent(t, fx.acpCfgPath)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func writeInitCustomShebangSentinel(t *testing.T, dir, name, shebang, marker string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	body := shebang + "\necho " + name + " >> " + marker + "\nexit 0\n"
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil { // #nosec G306 -- Isolated executable test fixture.
		t.Fatal(err)
	}
	return p
}

func runInitJSONClean(t *testing.T, repo, artelctl, arteld string) initReport {
	t.Helper()
	raw, errText := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", artelctl, "--arteld", arteld)
	if errText != "" {
		t.Fatalf("unexpected stderr: %q", errText)
	}
	return decodeInitJSON(t, raw)
}

func writeInitSavedArtelctlConfig(t *testing.T, cfgPath, savedArtelctl, agyBin, savedHome string) {
	t.Helper()
	if err := os.MkdirAll(savedHome, 0o700); err != nil {
		t.Fatal(err)
	}
	savedCfg := map[string]any{
		"artelctl": savedArtelctl,
		"profiles": map[string]any{
			"agy-coord": map[string]any{
				"command": []string{agyBin, "--experimental-acp"},
				"home":    savedHome,
				"model":   "gemini-2.5-pro",
			},
		},
	}
	cfgBytes, err := json.MarshalIndent(savedCfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertInitAgentsReadyState(t *testing.T, label string, rep initReport, ids []string, wantReady bool) {
	t.Helper()
	for _, id := range ids {
		info := findAgentInfo(t, rep.Agents, id)
		if wantReady && !info.ACPReady {
			t.Fatalf("%s: %s must be ACP-ready: %+v", label, id, info)
		}
		if !wantReady && (info.ACPReady || len(info.MissingDependencies) == 0) {
			t.Fatalf("%s: %s must fail launch check with missing dependency: %+v", label, id, info)
		}
	}
}

func writeInitSyntheticBinary(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	// Non-shebang synthetic executable so VerifyRoleLaunchWithBlockedPaths never treats it as a nested shebang.
	if err := os.WriteFile(p, []byte("synthetic-binary\n"), 0o700); err != nil { // #nosec G306 -- Isolated test fixture.
		t.Fatal(err)
	}
	return p
}

func assertInitSavedArtelctlLaunchCases(t *testing.T, fx initTestFixture, base, repo, cliArtelctl, cliArteld, savedArtelDir, absInterpDir, cliInterp string) {
	t.Helper()
	savedArtelctl := writeProjectSentinel(t, savedArtelDir, "artelctl", fx.marker)
	writeInitSavedArtelctlConfig(t, fx.acpCfgPath, savedArtelctl, filepath.Join(fx.binDir, "agy"), filepath.Join(base, "saved-home"))

	// 3a. Interpreter is only in cliArtelDir, NOT in savedArtelDir -> must fail because saved artelctl is preserved.
	rep := runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	assertInitAgentsReadyState(t, "saved-artelctl-missing-interp", rep, []string{"claude", "pi", "codex"}, false)

	// 3b. Move interpreter to savedArtelDir -> must succeed.
	if err := os.Remove(cliInterp); err != nil {
		t.Fatal(err)
	}
	savedInterp := writeInitSyntheticBinary(t, savedArtelDir, "artel-test-interp")
	rep = runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	assertInitAgentsReadyState(t, "saved-artelctl-with-interp", rep, []string{"claude", "pi", "codex"}, true)

	// 4. First-match repo-overlapping node symlink in savedArtelDir must fail closed even if host /usr/bin/node exists.
	if err := os.Remove(savedInterp); err != nil {
		t.Fatal(err)
	}
	repoNode := writeInitSyntheticBinary(t, repo, "node")
	savedNode := filepath.Join(savedArtelDir, "node")
	if err := os.Symlink(repoNode, savedNode); err != nil {
		t.Fatal(err)
	}
	writeInitCustomShebangSentinel(t, fx.binDir, "claude-agent-acp", "#!/usr/bin/env node", fx.marker)
	rep = runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	if rep.Dependencies.NodeInstalled {
		t.Fatalf("repo-overlapping first-match node symlink must fail closed rather than falling through: %+v", rep.Dependencies)
	}
	assertInitAgentsReadyState(t, "repo-overlapping-first-match-node", rep, []string{"claude"}, false)
	if err := os.Remove(savedNode); err != nil {
		t.Fatal(err)
	}

	// 5. Absolute interpreter shebang: valid outside-repo binary passes; repo-local binary fails.
	absNode := writeInitSyntheticBinary(t, absInterpDir, "node")
	writeInitCustomShebangSentinel(t, fx.binDir, "claude-agent-acp", "#!"+absNode, fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "openma-pi-acp", "#!"+repoNode, fx.marker)
	rep = runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	assertInitAgentsReadyState(t, "abs-node-outside-repo", rep, []string{"claude"}, true)
	assertInitAgentsReadyState(t, "abs-node-in-repo", rep, []string{"pi"}, false)
}

func TestInitNodeExecutionPathParityAndSavedArtelctl(t *testing.T) {
	fx := newInitOfflineFixture(t, nil)
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "init-node-parity")

	nvmBinDir := filepath.Join(base, "nvm-bin")
	cliArtelDir := filepath.Join(base, "cli-artel-bin")
	savedArtelDir := filepath.Join(base, "saved-artel-bin")
	absInterpDir := filepath.Join(base, "abs-interp-bin")
	for _, d := range []string{nvmBinDir, cliArtelDir, savedArtelDir, absInterpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	cliArtelctl := writeProjectSentinel(t, cliArtelDir, "artelctl", fx.marker)
	cliArteld := writeProjectSentinel(t, cliArtelDir, "arteld", fx.marker)

	writeInitSyntheticBinary(t, nvmBinDir, "artel-test-interp")
	writeInitCustomShebangSentinel(t, fx.binDir, "claude-agent-acp", "#!/usr/bin/env artel-test-interp", fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "openma-pi-acp", "#!/usr/bin/env artel-test-interp", fx.marker)
	writeProjectSentinel(t, fx.binDir, "codex", fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "codex-acp", "#!/usr/bin/env artel-test-interp", fx.marker)
	writeProjectSentinel(t, fx.binDir, "agy", fx.marker)

	// 1. Ambient PATH contains nvm-only interpreter, but RoleLaunchPATH(cliArtelctl) does NOT.
	t.Setenv("PATH", nvmBinDir+string(os.PathListSeparator)+fx.binDir)
	rep := runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	assertInitAgentsReadyState(t, "nvm-only", rep, []string{"claude", "pi", "codex"}, false)
	if !findAgentInfo(t, rep.Agents, "agy").ACPReady {
		t.Fatalf("non-shebang agy must remain ACP-ready: %+v", findAgentInfo(t, rep.Agents, "agy"))
	}

	// 2. Interpreter in filepath.Dir(artelctl) (NOT on ambient PATH) MUST be detected via RoleLaunchPATH.
	t.Setenv("PATH", fx.binDir)
	cliInterp := writeInitSyntheticBinary(t, cliArtelDir, "artel-test-interp")
	rep = runInitJSONClean(t, repo, cliArtelctl, cliArteld)
	assertInitAgentsReadyState(t, "cli-artelctl-dir", rep, []string{"claude", "pi", "codex"}, true)

	assertInitSavedArtelctlLaunchCases(t, fx, base, repo, cliArtelctl, cliArteld, savedArtelDir, absInterpDir, cliInterp)
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitEnvSplitStringNodeShebang(t *testing.T) {
	fx := newInitOfflineFixture(t, nil)
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "init-env-split")

	artelDir := filepath.Join(base, "artel-bin")
	emptyDir := filepath.Join(base, "empty-path-dir")
	altNodeDir := filepath.Join(base, "alt-node-dir")
	for _, d := range []string{artelDir, emptyDir, altNodeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	artelctlBin := writeProjectSentinel(t, artelDir, "artelctl", fx.marker)
	arteldBin := writeProjectSentinel(t, artelDir, "arteld", fx.marker)
	writeInitSyntheticBinary(t, artelDir, "node")
	writeProjectSentinel(t, fx.binDir, "agy", fx.marker)
	writeProjectSentinel(t, fx.binDir, "codex", fx.marker)
	t.Setenv("PATH", fx.binDir)

	// 1. Under 20.4 VerifyRoleLaunchWithBlockedPaths, unsupported shebangs fail closed even when node is next to artelctl:
	//    attached -Snode, quoted -S 'node', CRLF, extra args after prog, -u/-i, dynamic PATH=${HOME},
	//    relative PATH, symlinked PATH traversing repo or .git, and unsplit env without -S.
	repoBin := filepath.Join(repo, "bin")
	if err := os.MkdirAll(repoBin, 0o700); err != nil {
		t.Fatal(err)
	}
	repoGitHooks := filepath.Join(repo, ".git", "hooks")
	if err := os.MkdirAll(repoGitHooks, 0o700); err != nil {
		t.Fatal(err)
	}
	writeInitSyntheticBinary(t, repo, "node")
	writeInitSyntheticBinary(t, filepath.Join(repo, ".git"), "node")
	dotDotBase := filepath.Join(base, "dotdot-base")
	if err := os.MkdirAll(dotDotBase, 0o700); err != nil {
		t.Fatal(err)
	}
	writeInitSyntheticBinary(t, dotDotBase, "node")
	if err := os.Symlink(repoBin, filepath.Join(dotDotBase, "link-repo")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoGitHooks, filepath.Join(dotDotBase, "link-git")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		claudeH string
		piH     string
	}{
		{"attached-and-quoted-S", "#!/usr/bin/env -Snode", "#!/usr/bin/env -S 'node'"},
		{"crlf-and-extra-args", "#!/usr/bin/env -S node\r", "#!/usr/bin/env -S node --no-warnings"},
		{"empty-path-override", "#!/usr/bin/env -S PATH=" + emptyDir + " node", "#!/usr/bin/env -S -u PATH node"},
		{"ignore-env-and-dynamic-path", "#!/usr/bin/env -S -i node", "#!/usr/bin/env -S PATH=${HOME}/bin node"},
		{"relative-path-and-unclosed-quote", "#!/usr/bin/env -S PATH=.:" + artelDir + " node", "#!/usr/bin/env -S 'node --no-warnings"},
		{"dotdot-symlink-repo-and-git", "#!/usr/bin/env -S PATH=" + dotDotBase + "/link-repo/.. node", "#!/usr/bin/env -S PATH=" + dotDotBase + "/link-git/.. node"},
		{"unsplit-env-without-S", "#!/usr/bin/env node --no-warnings", "#!/usr/bin/env NODE_ENV=prod node"},
		{"direct-node-with-arg-and-unsafe-sh", "#!" + filepath.Join(artelDir, "node") + " --flag", "#!/bin/sh -c evil"},
	} {
		writeInitCustomShebangSentinel(t, fx.binDir, "claude-agent-acp", tc.claudeH, fx.marker)
		writeInitCustomShebangSentinel(t, fx.binDir, "openma-pi-acp", tc.piH, fx.marker)
		rep := runInitJSONClean(t, repo, artelctlBin, arteldBin)
		assertInitAgentsReadyState(t, tc.name, rep, []string{"claude", "pi"}, false)
	}

	// 2. Supported static outside-repo PATH override passes; repo-local PATH override fails; allowed bound shell switch passes.
	writeInitSyntheticBinary(t, altNodeDir, "node")
	writeInitCustomShebangSentinel(t, fx.binDir, "claude-agent-acp", "#!/usr/bin/env -S NAME=val PATH="+altNodeDir+" node", fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "openma-pi-acp", "#!/usr/bin/env -S PATH="+repo+" node", fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "agy", "#!/bin/sh -e", fx.marker)
	rep := runInitJSONClean(t, repo, artelctlBin, arteldBin)
	assertInitAgentsReadyState(t, "valid-static-path-override", rep, []string{"claude", "agy"}, true)
	assertInitAgentsReadyState(t, "repo-path-override", rep, []string{"pi"}, false)

	// 3. Direct script interpreter binary without an explicit script fails bound profile verification.
	fakePython := writeInitSyntheticBinary(t, altNodeDir, "python3")
	rawInterp, errInterp := runInitCLI(t, 0, "--json", "--root", repo, "--artelctl", artelctlBin, "--arteld", arteldBin, "--claude-acp-bin", fakePython)
	if errInterp != "" {
		t.Fatalf("unexpected stderr: %q", errInterp)
	}
	assertInitAgentsReadyState(t, "bare-script-interpreter-rejected", decodeInitJSON(t, rawInterp), []string{"claude"}, false)
	assertInitNoSentinelExec(t, fx.marker)
}

func runInitWithArgsJSON(t *testing.T, wantCode int, args ...string) (initReport, string) {
	t.Helper()
	raw, errText := runInitCLI(t, wantCode, args...)
	if wantCode != 0 {
		return initReport{}, errText
	}
	if errText != "" {
		t.Fatalf("unexpected stderr: %q", errText)
	}
	return decodeInitJSON(t, raw), ""
}

func assertInitResearchBlocked(t *testing.T, label string, rep initReport) {
	t.Helper()
	if rep.Team.ResearchProfile != "" {
		t.Fatalf("%s: expected research blocked (empty ResearchProfile), got %+v blockers=%+v", label, rep.Team, rep.Blockers)
	}
	if len(rep.Blockers) == 0 {
		t.Fatalf("%s: expected non-empty blockers when research is unavailable: %+v", label, rep)
	}
}

func TestInitResearchExecutionPathMatrixAndCRLFShebang(t *testing.T) {
	fx := newInitOfflineFixture(t, nil)
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "init-research-path-matrix")

	artelDir := filepath.Join(base, "artel-bin")
	if err := os.MkdirAll(artelDir, 0o700); err != nil {
		t.Fatal(err)
	}

	origLandlock := probeLandlockIsolation
	origSup := probeResearchSupervision
	probeLandlockIsolation = func() error { return nil }
	probeResearchSupervision = func() error { return nil }
	t.Cleanup(func() {
		probeLandlockIsolation = origLandlock
		probeResearchSupervision = origSup
	})

	artelctlBin := writeProjectSentinel(t, artelDir, "artelctl", fx.marker)
	arteldBin := writeProjectSentinel(t, artelDir, "arteld", fx.marker)
	writeProjectSentinel(t, fx.binDir, "codex", fx.marker)
	writeInitCustomShebangSentinel(t, fx.binDir, "codex-acp", "#!/usr/bin/env artel-test-interp", fx.marker)
	writeProjectSentinel(t, fx.binDir, "agy", fx.marker)
	t.Setenv("PATH", fx.binDir)

	commonArgs := []string{
		"--json", "--root", repo, "--artelctl", artelctlBin, "--arteld", arteldBin,
		"--coordinator", "agy", "--coordinator-model", "gemini-2.5-pro",
		"--developer", "agy", "--developer-model", "gemini-2.5-pro",
		"--with-research", "--research-model", "gpt-5.4",
	}

	// 1. Interpreter ONLY next to artelctl (NOT in researchFixedPATH): ordinary codex ACPReady=true,
	//    but native --with-research preview AND --apply MUST be blocked without writing acp.json.
	//    With Landlock disabled and no catalog, roles.available_roles must also exclude "research".
	writeInitSyntheticBinary(t, artelDir, "artel-test-interp")
	probeLandlockIsolation = func() error { return errors.New("landlock disabled") }
	rep, _ := runInitWithArgsJSON(t, 0, commonArgs...)
	assertInitAgentsReadyState(t, "interp-only-artelctl-role-ready", rep, []string{"codex"}, true)
	assertInitResearchBlocked(t, "interp-only-artelctl-native-research", rep)
	if slices.Contains(rep.Roles.AvailableRoles, "research") {
		t.Fatalf("interp-only-artelctl without Landlock/catalog must exclude research from available_roles: %+v", rep.Roles)
	}
	probeLandlockIsolation = func() error { return nil }
	rep, _ = runInitWithArgsJSON(t, 0, commonArgs...)
	if !slices.Contains(rep.Roles.AvailableRoles, "research") {
		t.Fatalf("Landlock support alone must keep research in available_roles: %+v", rep.Roles)
	}
	_, errApply := runInitWithArgsJSON(t, 1, append(slices.Clone(commonArgs), "--apply")...)
	if !strings.Contains(errApply, "research execution PATH") {
		t.Fatalf("expected --apply failure citing research execution PATH, got %q", errApply)
	}
	assertPathsAbsent(t, fx.acpCfgPath)

	// Landlock with a #!/usr/bin/env artel-test-interp coordinator when interpreter is ONLY next to artelctl must also be blocked.
	landlockArgs := []string{
		"--json", "--root", repo, "--artelctl", artelctlBin, "--arteld", arteldBin,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-2.5-pro",
		"--isolation", "landlock",
	}
	rep, _ = runInitWithArgsJSON(t, 0, landlockArgs...)
	assertInitResearchBlocked(t, "interp-only-artelctl-landlock-research", rep)

	// 2. Interpreter on researchFixedPATH (#!/bin/sh): native research preview and --apply succeed.
	writeProjectSentinel(t, fx.binDir, "codex-acp", fx.marker)
	rep, _ = runInitWithArgsJSON(t, 0, commonArgs...)
	if rep.Team.ResearchProfile != "codex-native" || len(rep.Blockers) != 0 {
		t.Fatalf("sh-in-research-path: expected codex-native ready, got team=%+v blockers=%+v", rep.Team, rep.Blockers)
	}

	// 3. When host research supervision is unavailable (ProbeResearchMode fails), BOTH native and landlock fail closed.
	probeResearchSupervision = func() error { return acp.ErrResearchSupervisionUnavailable }
	rep, _ = runInitWithArgsJSON(t, 0, commonArgs...)
	assertInitResearchBlocked(t, "supervision-unavailable-native", rep)
	rep, _ = runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", artelctlBin, "--arteld", arteldBin,
		"--coordinator", "agy", "--coordinator-model", "gemini-2.5-pro",
		"--developer", "agy", "--developer-model", "gemini-2.5-pro",
		"--isolation", "landlock",
	)
	assertInitResearchBlocked(t, "supervision-unavailable-landlock", rep)
	if rep.Dependencies.LandlockSupported || rep.Dependencies.ResearchSupervisionSupported {
		t.Fatalf("supervision failure must mark both ResearchSupervisionSupported and LandlockSupported false: %+v", rep.Dependencies)
	}
	probeResearchSupervision = func() error { return nil }

	// 4. Prepare acp.json with valid native research, then break codex-acp with CRLF shebang:
	//    BOTH ACPReady and reusing saved codex-native profile MUST fail closed.
	rep, _ = runInitWithArgsJSON(t, 0, append(slices.Clone(commonArgs), "--apply")...)
	if !rep.Applied {
		t.Fatalf("expected --apply to succeed with valid codex-acp: %+v", rep)
	}
	for _, tc := range []struct{ name, raw string }{
		{"crlf-env-node", "#!/usr/bin/env node\r\nexit 0\n"},
		{"crlf-direct-sh", "#!/bin/sh\r\nexit 0\n"},
	} {
		if err := os.WriteFile(filepath.Join(fx.binDir, "codex-acp"), []byte(tc.raw), 0o700); err != nil { // #nosec G306 -- Isolated executable test fixture.
			t.Fatal(err)
		}
		rep, _ = runInitWithArgsJSON(t, 0, commonArgs...)
		assertInitAgentsReadyState(t, tc.name+"-role", rep, []string{"codex"}, false)
		assertInitResearchBlocked(t, tc.name+"-research", rep)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInit204BoundariesLinkedWorktreeSeparateGitAndStaleConfig(t *testing.T) {
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)

	// 1. Separate Git directory + linked worktree: adapters and offline destinations overlapping
	//    either the separate .git dir, main checkout, or linked worktree must fail closed.
	sepGitDir := filepath.Join(base, "separate-git-dir")
	mainRepo := filepath.Join(base, "main-checkout")
	if err := os.MkdirAll(mainRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "init", "--separate-git-dir="+sepGitDir, "-q")
	if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "add", "README.md")
	runCLIGit(t, mainRepo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "-q", "-m", "initial")

	linkedWT := filepath.Join(base, "linked-worktree")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-branch", linkedWT, "HEAD")

	// Spoofed adapter inside linked worktree and inside separate git dir must be rejected when targeting mainRepo.
	wtAgy := writeProjectSentinel(t, linkedWT, "agy", fx.marker)
	sepGitAgy := writeProjectSentinel(t, sepGitDir, "agy", fx.marker)
	mainAgy := writeProjectSentinel(t, mainRepo, "agy", fx.marker)
	for _, tc := range []struct {
		name, targetRoot, agyBin string
	}{
		{"adapter-in-linked-worktree", mainRepo, wtAgy},
		{"adapter-in-separate-git-dir", mainRepo, sepGitAgy},
		{"adapter-in-main-from-linked-wt", linkedWT, mainAgy},
	} {
		raw, errText := runInitCLI(t, 0, "--json", "--root", tc.targetRoot, "--artelctl", fx.artelctl, "--arteld", fx.arteld, "--agy-bin", tc.agyBin)
		if errText != "" {
			t.Fatalf("%s unexpected stderr: %q", tc.name, errText)
		}
		if agy := findAgentInfo(t, decodeInitJSON(t, raw).Agents, "agy"); agy.ACPReady || agy.AdapterInstalled {
			t.Fatalf("%s must reject spoofed adapter path %s: %+v", tc.name, tc.agyBin, agy)
		}
	}

	// Destination --profiles-dir inside linked worktree must fail closed on --apply.
	_, errWTProf := runInitCLI(t, 1,
		"--apply", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--profiles-dir", filepath.Join(linkedWT, "profiles"),
		"--coordinator-model", "gemini-2.5-pro", "--developer-model", "gemini-2.5-pro",
	)
	if !strings.Contains(errWTProf, "overlaps repository") {
		t.Fatalf("expected linked worktree profiles-dir overlap refusal, got %q", errWTProf)
	}
	assertPathsAbsent(t, fx.acpCfgPath)

	// 2. Stale/unsafe existing offline profile (unsafe HOME permissions or HOME inside linked worktree) blocks apply.
	runInitCLI(t, 0,
		"--apply", "--json", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator-model", "gemini-2.5-pro", "--developer-model", "gemini-2.5-pro",
	)
	beforeBytes, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	coordHome := cfg.Profiles["agy-coordinator"].Home
	// #nosec G302 -- Intentional overly permissive directory mode for fail-closed test.
	if err := os.Chmod(coordHome, 0o755); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Restore private 0700 directory permission after test.
	t.Cleanup(func() { _ = os.Chmod(coordHome, 0o700) })
	rawBadHome, _ := runInitCLI(t, 0, "--json", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld)
	badHomeRep := decodeInitJSON(t, rawBadHome)
	if len(badHomeRep.Blockers) == 0 || !strings.Contains(badHomeRep.Blockers[0].Code, "home_invalid") {
		t.Fatalf("expected existing_coordinator_home_invalid blocker for 0755 HOME, got %+v", badHomeRep.Blockers)
	}
	_, _ = runInitCLI(t, 1, "--apply", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld)
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitPreviewUsesTrustedGitAndIgnoresRepoBinGitInPATH(t *testing.T) {
	base := canonicalProjectTempDir(t)
	home := filepath.Join(base, "home")
	repo := filepath.Join(base, "repo")
	repoBin := filepath.Join(repo, "bin")
	for _, dir := range []string{home, repoBin} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")

	// Initialize temporary repo with an empty commit using real system git.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git unavailable in test environment: %v", err)
	}
	runCLIGit(t, repo, "init", "-q")
	runCLIGit(t, repo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "--allow-empty", "-q", "-m", "empty root")
	head := runCLIGit(t, repo, "rev-parse", "HEAD")

	// Place a hostile wrapper at $repo/bin/git that logs a marker and delegates to real system git,
	// then prepend $repo/bin to PATH (without modifying global PATH outside t.Setenv).
	marker := filepath.Join(base, "repo-git-executed.log")
	wrapper := "#!/bin/sh\necho \"$*\" >> '" + marker + "'\nexec '" + realGit + "' \"$@\"\n"
	fakeGit := filepath.Join(repoBin, "git")
	if err := os.WriteFile(fakeGit, []byte(wrapper), 0o700); err != nil { // #nosec G306 -- Isolated executable test fixture.
		t.Fatal(err)
	}
	t.Setenv("PATH", repoBin+":/usr/bin:/bin")

	raw, errText := runInitCLI(t, 0, "--json", "--root", repo)
	if errText != "" {
		t.Fatalf("unexpected stderr on preview: %q", errText)
	}
	rep := decodeInitJSON(t, raw)
	if rep.Mode != "preview" || rep.Applied {
		t.Fatalf("expected read-only preview with applied=false, got mode=%q applied=%v", rep.Mode, rep.Applied)
	}
	if !rep.Workspace.GitRepository || rep.Workspace.GitRoot != repo || !rep.Workspace.HeadPresent || rep.Workspace.HeadRevision != head {
		t.Fatalf("expected verified repo=%s head=%s, got workspace=%+v", repo, head, rep.Workspace)
	}
	if data, statErr := os.ReadFile(marker); statErr == nil { // #nosec G304 -- Test-owned marker path.
		t.Fatalf("artelctl init executed untrusted $repo/bin/git (%d lines):\n%s", len(strings.Split(strings.TrimSpace(string(data)), "\n")), string(data))
	} else if !os.IsNotExist(statErr) {
		t.Fatalf("unexpected error checking marker %s: %v", marker, statErr)
	}
	if rep.Dependencies.GitPath == fakeGit {
		t.Fatalf("dependencies.git_path selected untrusted repo git %q", rep.Dependencies.GitPath)
	}
}

func TestInitLandlockAllowlistAndColonArtelctlRejection(t *testing.T) {
	origLandlock := probeLandlockIsolation
	probeLandlockIsolation = func() error { return nil }
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "init-ll-allowlist")

	// 1. Private wrapped codex coordinator is outside Landlock allowlist -> --isolation landlock must block preview & --apply.
	codexLLArgs := []string{
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-2.5-pro",
		"--isolation", "landlock",
	}
	rep, _ := runInitWithArgsJSON(t, 0, codexLLArgs...)
	assertInitResearchBlocked(t, "codex-private-wrapped-landlock", rep)
	_, errApply := runInitWithArgsJSON(t, 1, append(slices.Clone(codexLLArgs), "--apply")...)
	if !strings.Contains(errApply, "Landlock") {
		t.Fatalf("expected Landlock refusal on --apply, got %q", errApply)
	}
	assertPathsAbsent(t, fx.acpCfgPath)

	// 2. Direct private agy coordinator with #!/bin/sh interpreter IS allowed under Landlock.
	agyLLArgs := []string{
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-2.5-pro",
		"--developer", "codex", "--developer-model", "gpt-5.4",
		"--isolation", "landlock",
	}
	rep, _ = runInitWithArgsJSON(t, 0, agyLLArgs...)
	if rep.Team.ResearchProfile != "landlock" || len(rep.Blockers) != 0 {
		t.Fatalf("direct private agy with /bin/sh must be allowed under Landlock: team=%+v blockers=%+v", rep.Team, rep.Blockers)
	}

	// 3. artelctl inside a directory containing ':' must be rejected with artelctl_path_invalid.
	colonDir := filepath.Join(base, "bad:bin")
	if err := os.MkdirAll(colonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	colonArtelctl := writeProjectSentinel(t, colonDir, "artelctl", fx.marker)
	colonArgs := []string{
		"--json", "--root", repo, "--artelctl", colonArtelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-2.5-pro",
		"--developer", "agy", "--developer-model", "gemini-2.5-pro",
	}
	rep, _ = runInitWithArgsJSON(t, 0, colonArgs...)
	if rep.Installation.ArtelctlOK || len(rep.Blockers) == 0 || rep.Blockers[0].Code != "artelctl_path_invalid" {
		t.Fatalf("expected artelctl_path_invalid for colon artelctl dir: inst=%+v blockers=%+v", rep.Installation, rep.Blockers)
	}
	_, errColonApply := runInitWithArgsJSON(t, 1, append(slices.Clone(colonArgs), "--apply")...)
	if !strings.Contains(errColonApply, "PATH separator") {
		t.Fatalf("expected PATH separator error on --apply, got %q", errColonApply)
	}
	assertPathsAbsent(t, fx.acpCfgPath)
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitOfflineRedirectedWorktreeAndUntrustedArteldHintRegression(t *testing.T) {
	t.Run("redirected-core-worktree-blocks-profiles-and-config", func(t *testing.T) {
		assertInitRedirectedCoreWorktreeOfflineBlocked(t)
	})
	t.Run("repo-roots-unavailable-and-broken-dotgit-vs-unborn-head", func(t *testing.T) {
		assertInitIncompleteBoundariesAndUnbornHead(t)
	})
	t.Run("symlink-separate-git-and-linked-worktree-destinations-blocked", func(t *testing.T) {
		assertInitSymlinkAndSeparateGitDestinationsBlocked(t)
	})
	t.Run("repo-bin-arteld-in-path-never-recommended", func(t *testing.T) {
		assertInitRepoBinArteldInPATHNeverRecommended(t)
	})
	t.Run("untrusted-arteld-artelctl-and-claude-hints-via-symlink-worktree-and-sepgit", func(t *testing.T) {
		assertInitUntrustedHintsAcrossSymlinkWorktreeAndSepGit(t)
	})
}

func assertInitRedirectedCoreWorktreeOfflineBlocked(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	sibling := filepath.Join(base, "sibling")
	repo := filepath.Join(base, "redirected")
	for _, d := range []string{sibling, repo} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runCLIGit(t, repo, "init", "-q")
	runCLIGit(t, repo, "config", "core.worktree", sibling)

	badProfiles := filepath.Join(repo, ".git", "profiles")
	badConfig := filepath.Join(repo, ".git", "acp.json")
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"profiles-in-dotgit", []string{"--profiles-dir", badProfiles}},
		{"config-in-dotgit", []string{"--acp-config", badConfig}},
		{"external-destinations-still-blocked", nil},
	} {
		args := append([]string{
			"--json", "--root", repo,
			"--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--coordinator", "agy", "--developer", "agy",
			"--coordinator-model", "test", "--developer-model", "test",
		}, tc.extra...)
		prev, _ := runInitWithArgsJSON(t, 0, args...)
		if len(prev.Blockers) == 0 || strings.Contains(strings.Join(prev.NextSteps, "\n"), "--apply") {
			t.Fatalf("%s: preview must block without --apply hint: ws=%+v blockers=%+v next=%+v", tc.name, prev.Workspace, prev.Blockers, prev.NextSteps)
		}
		if _, errApply := runInitCLI(t, 1, append([]string{"--apply"}, args...)...); errApply == "" {
			t.Fatalf("%s: expected non-empty stderr on blocked --apply", tc.name)
		}
	}
	assertPathsAbsent(t, badProfiles, badConfig, offlineConfigLockPath(badConfig), fx.acpCfgPath, offlineConfigLockPath(fx.acpCfgPath), fx.profiles)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitIncompleteBoundariesAndUnbornHead(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "normal-repo")

	// 1. repo_roots_unavailable must block preview and --apply before writing config, lock, HOME, or policy.
	origCollect := collectInitRepoBoundaryRoots
	collectInitRepoBoundaryRoots = func(context.Context, string, string, string) ([]string, error) {
		return nil, errors.New("simulated worktree list failure")
	}
	t.Cleanup(func() { collectInitRepoBoundaryRoots = origCollect })

	unavailArgs := []string{
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--developer", "agy",
		"--coordinator-model", "gpt-5.4", "--developer-model", "gemini-neon",
		"--with-research", "--research-model", "gpt-5.4",
	}
	prevUnavail, _ := runInitWithArgsJSON(t, 0, unavailArgs...)
	if len(prevUnavail.Blockers) == 0 || prevUnavail.Blockers[0].Code != "repo_roots_unavailable" {
		t.Fatalf("expected repo_roots_unavailable blocker, got %+v", prevUnavail.Blockers)
	}
	if _, errApply := runInitCLI(t, 1, append([]string{"--apply"}, unavailArgs...)...); !strings.Contains(errApply, "worktree roots") {
		t.Fatalf("expected worktree roots error on --apply, got %q", errApply)
	}
	assertPathsAbsent(t, fx.acpCfgPath, offlineConfigLockPath(fx.acpCfgPath), fx.profiles)
	collectInitRepoBoundaryRoots = origCollect

	// 2. Broken .git pointer file must fail closed on offline --apply with zero writes.
	brokenDir := filepath.Join(base, "broken-dotgit")
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, ".git"), []byte("gitdir: /nonexistent/artel-missing-gitdir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenArgs := []string{
		"--json", "--root", brokenDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--developer", "agy", "--coordinator-model", "test", "--developer-model", "test",
	}
	if prevBroken, _ := runInitWithArgsJSON(t, 0, brokenArgs...); len(prevBroken.Blockers) == 0 {
		t.Fatalf("broken .git preview must report blocker: ws=%+v", prevBroken.Workspace)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply"}, brokenArgs...)...)
	assertPathsAbsent(t, fx.acpCfgPath, offlineConfigLockPath(fx.acpCfgPath), fx.profiles)

	// 3. Unborn repo (valid Git repo without committed HEAD): blocks --profiles-dir inside .git,
	//    and still succeeds cleanly with external private destinations.
	unborn := filepath.Join(base, "unborn-repo")
	if err := os.MkdirAll(unborn, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, unborn, "init", "-q")
	unbornBadProf := filepath.Join(unborn, ".git", "profiles")
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", unborn, "--profiles-dir", unbornBadProf,
		"--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--developer", "agy", "--coordinator-model", "test", "--developer-model", "test",
	)
	assertPathsAbsent(t, unbornBadProf, fx.acpCfgPath)

	repUnborn, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", unborn,
		"--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--developer", "agy", "--coordinator-model", "test", "--developer-model", "test",
	)
	if repUnborn.Status != "prepared" || !repUnborn.Applied {
		t.Fatalf("valid unborn repo without HEAD must still prepare cleanly: %+v", repUnborn)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitSymlinkAndSeparateGitDestinationsBlocked(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	sepGitDir := filepath.Join(base, "sep-git")
	mainRepo := filepath.Join(base, "main-repo")
	if err := os.MkdirAll(mainRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "init", "--separate-git-dir="+sepGitDir, "-q")
	runCLIGit(t, mainRepo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "--allow-empty", "-q", "-m", "root")
	linkedWT := filepath.Join(base, "linked-wt")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt", linkedWT, "HEAD")

	linkProf := filepath.Join(base, "link-prof")
	if err := os.Symlink(filepath.Join(linkedWT, "profiles"), linkProf); err != nil {
		t.Fatal(err)
	}
	linkCfg := filepath.Join(base, "link-cfg")
	if err := os.Symlink(filepath.Join(sepGitDir, "acp.json"), linkCfg); err != nil {
		t.Fatal(err)
	}
	for _, extra := range [][]string{
		{"--profiles-dir", linkProf},
		{"--acp-config", linkCfg},
		{"--acp-config", filepath.Join(sepGitDir, "acp.json")},
		{"--profiles-dir", filepath.Join(sepGitDir, "profiles")},
	} {
		args := append([]string{
			"--apply", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--coordinator", "agy", "--developer", "agy", "--coordinator-model", "test", "--developer-model", "test",
		}, extra...)
		_, _ = runInitCLI(t, 1, args...)
	}
	assertPathsAbsent(t, filepath.Join(linkedWT, "profiles"), filepath.Join(sepGitDir, "acp.json"), filepath.Join(sepGitDir, "profiles"), fx.acpCfgPath)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitRepoBinArteldInPATHNeverRecommended(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "repo")
	extArtelDir := filepath.Join(base, "ext-artel")
	repoBin := filepath.Join(repo, "bin")
	for _, d := range []string{extArtelDir, repoBin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	extArtelctl := writeProjectSentinel(t, extArtelDir, "artelctl", fx.marker)
	repoArteld := writeProjectSentinel(t, repoBin, "arteld", fx.marker)
	t.Setenv("PATH", repoBin+string(os.PathListSeparator)+fx.binDir)

	common := []string{
		"--json", "--root", repo, "--artelctl", extArtelctl,
		"--coordinator", "agy", "--developer", "agy",
		"--coordinator-model", "test", "--developer-model", "test",
	}
	prev, _ := runInitWithArgsJSON(t, 0, common...)
	if prev.Installation.ArteldOK || prev.Installation.ArteldPath != "" {
		t.Fatalf("preview must reject repo arteld %s: inst=%+v", repoArteld, prev.Installation)
	}
	prevNext := strings.Join(prev.NextSteps, "\n")
	if strings.Contains(prevNext, repoArteld) || strings.Contains(prevNext, "arteld --data-dir") {
		t.Fatalf("preview next_steps must not recommend repo or bare arteld:\n%s", prevNext)
	}

	applied, _ := runInitWithArgsJSON(t, 0, append([]string{"--apply"}, common...)...)
	if applied.Status != "prepared" || applied.Prepared == nil {
		t.Fatalf("expected prepared status with external profiles: %+v", applied)
	}
	if len(applied.Prepared.ManualStartCommand) != 0 || applied.Prepared.ManualStartShell != "" {
		t.Fatalf("prepared must omit unsafe manual_start command/shell when arteld is blocked: %+v", applied.Prepared)
	}
	appliedNext := strings.Join(applied.NextSteps, "\n")
	if strings.Contains(appliedNext, repoArteld) || strings.Contains(appliedNext, "arteld --data-dir") {
		t.Fatalf("prepared next_steps must not recommend repo or bare arteld:\n%s", appliedNext)
	}
	if !strings.Contains(strings.ToLower(appliedNext), "arteld") {
		t.Fatalf("prepared next_steps must explain missing/blocked arteld obstacle:\n%s", appliedNext)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitUntrustedHintsAcrossSymlinkWorktreeAndSepGit(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy", "claude-agent-acp"})
	base := canonicalProjectTempDir(t)
	sepGitDir := filepath.Join(base, "sep-git")
	mainRepo := filepath.Join(base, "main-repo")
	if err := os.MkdirAll(mainRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "init", "--separate-git-dir="+sepGitDir, "-q")
	runCLIGit(t, mainRepo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "--allow-empty", "-q", "-m", "root")
	linkedWT := filepath.Join(base, "linked-wt")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt", linkedWT, "HEAD")

	repoBin := filepath.Join(mainRepo, "bin")
	wtBin := filepath.Join(linkedWT, "bin")
	extDir := filepath.Join(base, "ext-artel")
	for _, d := range []string{repoBin, wtBin, extDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	extArtelctl := writeProjectSentinel(t, extDir, "artelctl", fx.marker)
	repoArtelctl := writeProjectSentinel(t, repoBin, "artelctl", fx.marker)
	repoArteld := writeProjectSentinel(t, repoBin, "arteld", fx.marker)
	wtArteld := writeProjectSentinel(t, wtBin, "arteld", fx.marker)
	sepGitArteld := writeProjectSentinel(t, sepGitDir, "arteld", fx.marker)
	repoClaude := writeProjectSentinel(t, repoBin, "claude", fx.marker)

	assertInitUntrustedArteldOverrideAndSiblingSymlinks(t, fx, mainRepo, extDir, extArtelctl, wtArteld, sepGitArteld)
	assertInitUntrustedSymlinkPATHArtelctlAndClaudeHints(t, fx, base, mainRepo, repoBin, extArtelctl, repoArtelctl, repoArteld, repoClaude)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitUntrustedArteldOverrideAndSiblingSymlinks(t *testing.T, fx initTestFixture, mainRepo, extDir, extArtelctl, wtArteld, sepGitArteld string) {
	t.Helper()
	// 1. Explicit --arteld inside linked worktree blocks preview & --apply with zero writes.
	explicitBad := []string{
		"--json", "--root", mainRepo, "--artelctl", extArtelctl, "--arteld", wtArteld,
		"--coordinator", "agy", "--developer", "agy", "--coordinator-model", "test", "--developer-model", "test",
	}
	if prev, _ := runInitWithArgsJSON(t, 0, explicitBad...); prev.Installation.ArteldOK || len(prev.Blockers) == 0 {
		t.Fatalf("explicit --arteld in linked worktree must block: inst=%+v blockers=%+v", prev.Installation, prev.Blockers)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply"}, explicitBad...)...)
	assertPathsAbsent(t, fx.acpCfgPath)

	// 2. Sibling symlink arteld -> linkedWT/bin/arteld and arteld -> sepGit/arteld must be rejected.
	siblingLink := filepath.Join(extDir, "arteld")
	for _, target := range []string{wtArteld, sepGitArteld} {
		_ = os.Remove(siblingLink)
		if err := os.Symlink(target, siblingLink); err != nil {
			t.Fatal(err)
		}
		prev, _ := runInitWithArgsJSON(t, 0, "--json", "--root", mainRepo, "--artelctl", extArtelctl)
		if prev.Installation.ArteldOK || prev.Installation.ArteldPath != "" || strings.Contains(strings.Join(prev.NextSteps, "\n"), target) {
			t.Fatalf("sibling symlink arteld -> %s must be rejected: inst=%+v next=%+v", target, prev.Installation, prev.NextSteps)
		}
	}
	_ = os.Remove(siblingLink)
}

func assertInitUntrustedSymlinkPATHArtelctlAndClaudeHints(t *testing.T, fx initTestFixture, base, mainRepo, repoBin, extArtelctl, repoArtelctl, repoArteld, repoClaude string) {
	t.Helper()
	// 3. Symlinked PATH directory pointing to repo/bin must reject arteld and claude CLI without bare-name fallback.
	linkBin := filepath.Join(base, "link-bin")
	if err := os.Symlink(repoBin, linkBin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", linkBin+string(os.PathListSeparator)+fx.binDir)

	// Explicit --artelctl inside repo blocks without emitting repo or bare artelctl in next_steps.
	badCLI, _ := runInitWithArgsJSON(t, 0, "--json", "--root", mainRepo, "--artelctl", repoArtelctl)
	if badCLI.Installation.ArtelctlOK || len(badCLI.Blockers) == 0 || strings.Contains(strings.Join(badCLI.NextSteps, "\n"), repoArtelctl) {
		t.Fatalf("repo --artelctl must block without recommending it: inst=%+v blockers=%+v next=%+v", badCLI.Installation, badCLI.Blockers, badCLI.NextSteps)
	}

	// Claude prepared with external claude-agent-acp while R/bin/claude is first in PATH must NEVER emit R/bin/claude or bare "claude login".
	claudeApplied, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", mainRepo, "--artelctl", extArtelctl,
		"--coordinator", "claude", "--developer", "claude",
		"--coordinator-model", "claude-opus-4-6", "--developer-model", "claude-opus-4-6",
	)
	if claudeApplied.Status != "prepared" || claudeApplied.Prepared == nil {
		t.Fatalf("expected prepared claude config: %+v", claudeApplied)
	}
	if len(claudeApplied.Prepared.ManualStartCommand) != 0 || claudeApplied.Prepared.ManualStartShell != "" ||
		strings.Contains(strings.Join(claudeApplied.NextSteps, "\n"), repoArteld) {
		t.Fatalf("symlinked PATH repo arteld must be omitted from prepared hints: %+v next=%+v", claudeApplied.Prepared, claudeApplied.NextSteps)
	}
	loginText := strings.Join(claudeApplied.Prepared.LoginSteps, "\n")
	if strings.Contains(loginText, repoClaude) || strings.Contains(loginText, " claude login") || strings.Contains(loginText, " auth login") {
		t.Fatalf("login_steps must not recommend repo or bare claude login:\n%s", loginText)
	}
}

func TestInitOfflineProjectDoesNotUseForeignCheckout(t *testing.T) {
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp"})
	repo, head := newTempGitRepo(t, canonicalProjectTempDir(t), "foreign")
	t.Chdir(repo)
	id := uuid.NewV4().String()
	args := []string{"--json", "--project", id, "--artelctl", fx.artelctl, "--arteld", fx.arteld, "--coordinator-model", "m", "--developer-model", "m"}
	research := append(slices.Clone(args), "--with-research", "--research-model", "research")
	preview, _ := runInitWithArgsJSON(t, 0, research...)
	if !hasInitIssueCode(preview.Blockers, "native_research_checkout_unavailable") {
		t.Fatalf("missing checkout blocker for research: %+v", preview.Blockers)
	}
	runInitCLI(t, 1, append(research, "--apply")...)
	assertPathsAbsent(t, fx.acpCfgPath, fx.profiles)
	for _, flags := range [][]string{args, append(slices.Clone(args), "--apply")} {
		rep, _ := runInitWithArgsJSON(t, 0, flags...)
		steps := strings.Join(rep.NextSteps, "\n")
		if rep.Workspace.GitRoot != "" || strings.Contains(steps, repo) || strings.Contains(steps, head) || strings.Contains(steps, "--root ") || !strings.Contains(steps, "--project "+id) {
			t.Fatalf("foreign checkout used as project target: %+v %s", rep.Workspace, steps)
		}
	}
	assertInitNoSentinelExec(t, fx.marker)
}
