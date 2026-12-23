package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("simulated stdout write error")
}

func hasInitIssueCode(issues []initIssue, code string) bool {
	for _, iss := range issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func TestInitOfflineResearchPolicyAndSafeHints(t *testing.T) {
	origLandlock := probeLandlockIsolation
	probeLandlockIsolation = func() error { return nil }
	t.Cleanup(func() { probeLandlockIsolation = origLandlock })

	assertInitNativeResearchHomeAndPolicyPerms(t)
	assertInitSeparateGitDirNativeResearch(t)
	assertInitNonCodexJSONNativeResearchOffline(t)
	assertInitNativeResearchRequiresCheckoutAndValidReusedPolicy(t)
	assertInitResearchModelConflicts(t)
	assertInitSafeManualStartAndLoginHints(t)
}

func assertInitNonCodexJSONNativeResearchOffline(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "json-native-repo")

	// Trusted non-Codex native research adapter using a private JSON policy (as in internal/app/project_attach_test.go).
	extBin := writeProjectSentinel(t, filepath.Join(base, "ext-native"), "custom-research-acp", fx.marker)
	agyBin := filepath.Join(fx.binDir, "agy")
	coordHome := filepath.Join(fx.profiles, "agy-c-home")
	devHome := filepath.Join(fx.profiles, "agy-d-home")
	resHome := filepath.Join(fx.profiles, "json-res-home")
	for _, d := range []string{filepath.Dir(fx.acpCfgPath), coordHome, devHome, resHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	jsonPolicy := filepath.Join(resHome, "policy.json")
	validJSON := []byte(`{"sandbox":"read-only"}` + "\n")
	if err := local.WritePrivateFile(jsonPolicy, validJSON, true); err != nil {
		t.Fatal(err)
	}
	cfg := acp.Config{
		Artelctl:           fx.artelctl,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"agy-c": {Command: []string{agyBin}, Home: coordHome, Model: "m1"},
			"agy-d": {Command: []string{agyBin}, Home: devHome, Model: "m1"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"custom-json": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{extBin}, Home: resHome, Model: "custom-model"},
				SandboxOption:  &acp.Option{ID: "sandbox", Value: "read-only"},
				PolicyFile:     jsonPolicy,
			},
		},
	}
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(fx.acpCfgPath, append(rawCfg, '\n'), true); err != nil {
		t.Fatal(err)
	}
	reuseArgs := []string{
		"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-c", "--developer", "agy-d",
		"--research", "custom-json",
	}

	// 1. Valid private single-link JSON policy succeeds offline in BOTH preview and locked --apply (no Codex TOML required).
	prevOK, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, reuseArgs...)...)
	if len(prevOK.Blockers) != 0 || prevOK.Team.ResearchProfile != "custom-json" {
		t.Fatalf("non-Codex JSON native research must pass offline preview: blockers=%+v team=%+v", prevOK.Blockers, prevOK.Team)
	}
	appliedOK, _ := runInitWithArgsJSON(t, 0, append([]string{"--apply", "--json"}, reuseArgs...)...)
	if appliedOK.Status != "prepared" {
		t.Fatalf("non-Codex JSON native research must pass locked offline --apply: %+v", appliedOK)
	}

	// 2. General private single-link non-empty policy checks STILL apply to the JSON adapter.
	assertTamperedPolicyRejected(t, "json-empty", reuseArgs, func() {
		_ = local.WritePrivateFile(jsonPolicy, []byte("  \n"), true)
	})
	assertTamperedPolicyRejected(t, "json-mode-0644", reuseArgs, func() {
		_ = local.WritePrivateFile(jsonPolicy, validJSON, true)
		// #nosec G302 -- Intentionally sets 0644 permissions to verify fail-closed 0600 policy enforcement.
		_ = os.Chmod(jsonPolicy, 0o644)
	})
	hlPath := filepath.Join(resHome, "policy-hardlink.json")
	assertTamperedPolicyRejected(t, "json-hard-linked", reuseArgs, func() {
		_ = os.Remove(hlPath)
		_ = os.Chmod(jsonPolicy, 0o600)
		_ = local.WritePrivateFile(jsonPolicy, validJSON, true)
		if err := os.Link(jsonPolicy, hlPath); err != nil {
			t.Fatal(err)
		}
	})
	_ = os.Remove(hlPath)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitSeparateGitDirNativeResearch(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	sepGitDir := filepath.Join(base, "sep-git")
	mainRepo := filepath.Join(base, "sep-main")
	if err := os.MkdirAll(mainRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "init", "--separate-git-dir="+sepGitDir, "-q")
	runCLIGit(t, mainRepo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "--allow-empty", "-q", "-m", "root")
	linkedWT := filepath.Join(base, "sep-linked-wt")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-sep", linkedWT, "HEAD")

	// 1. From main checkout of --separate-git-dir repo: untrusted entry targets mainRepo (NOT sepGitDir).
	runInitCLI(t, 0,
		"--apply", "--json", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "sep-main-res", "--research-model", "gpt-5.4",
	)
	mainPolicyPath := filepath.Join(fx.profiles, "sep-main-res-home", ".codex", "config.toml")
	mainPolicy, err := local.ReadSingleLinkPrivateFile(mainPolicyPath)
	if err != nil {
		t.Fatalf("read separate-git-dir main policy: %v", err)
	}
	wantMainHeader := "[projects." + app.TOMLBasicString(mainRepo) + "]"
	if !strings.Contains(string(mainPolicy), wantMainHeader) || strings.Contains(string(mainPolicy), sepGitDir) {
		t.Fatalf("separate-git-dir policy must target main checkout %q, not %q:\n%s", mainRepo, sepGitDir, mainPolicy)
	}
	beforeCfg, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 2. From linked worktree when Git reports sepGitDir as metadata (no core.worktree):
	//    creating or reusing native research must fail closed instead of targeting sepGitDir,
	//    while normal offline preparation without native research still succeeds.
	prevCreateWT, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "sep-wt-res", "--research-model", "gpt-5.4",
	)
	if !hasInitIssueCode(prevCreateWT.Blockers, "native_research_checkout_unavailable") {
		t.Fatalf("separate-git-dir linked worktree without identifiable main checkout must block native research creation: %+v", prevCreateWT.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "sep-wt-res", "--research-model", "gpt-5.4",
	)
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeCfg)
	assertPathsAbsent(t, filepath.Join(fx.profiles, "sep-wt-res-home", ".codex", "config.toml"))

	prevReuseWT, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--research", "sep-main-res",
	)
	if !hasInitIssueCode(prevReuseWT.Blockers, "native_research_policy_invalid") {
		t.Fatalf("separate-git-dir linked worktree without identifiable main checkout must block native research reuse: %+v", prevReuseWT.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--research", "sep-main-res",
	)
	assertOfflineConfigIntact(t, fx.acpCfgPath, beforeCfg)

	// Normal preparation WITHOUT native research still succeeds on linkedWT.
	normalWT, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
	)
	if normalWT.Status != "prepared" {
		t.Fatalf("normal preparation without native research must succeed on separate-git-dir linked worktree: %+v", normalWT)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitNativeResearchHomeAndPolicyPerms(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "demo #repo")

	// 1. Pre-existing 0755 research HOME blocks before commit with zero writes.
	if err := os.MkdirAll(fx.profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	badResHome := filepath.Join(fx.profiles, "bad-res-home")
	// #nosec G301 -- Intentionally creates a 0755 directory to test fail-closed 0700 HOME validation.
	if err := os.Mkdir(badResHome, 0o755); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Intentionally sets 0755 permissions to test fail-closed 0700 HOME validation.
	if err := os.Chmod(badResHome, 0o755); err != nil {
		t.Fatal(err)
	}
	_, errBadHome := runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "bad-res", "--research-model", "gpt-5.4",
	)
	if !strings.Contains(errBadHome, "0700") {
		t.Fatalf("expected 0700 refusal for pre-existing 0755 research HOME, got %q", errBadHome)
	}
	assertPathsAbsent(t, fx.acpCfgPath, filepath.Join(badResHome, ".codex", "config.toml"))

	// 2. Fresh native research creates 0700 resHome, 0700 .codex, 0600 config.toml with escaped checkout entry.
	rawOK, _ := runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "codex-native", "--research-model", "gpt-5.4",
	)
	rep := decodeInitJSON(t, rawOK)
	if rep.Status != "prepared" {
		t.Fatalf("expected prepared status, got %+v", rep)
	}
	resHome := filepath.Join(fx.profiles, "codex-native-home")
	codexDir := filepath.Join(resHome, ".codex")
	policyPath := filepath.Join(codexDir, "config.toml")
	for _, dir := range []string{resHome, codexDir} {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("expected 0700 dir %s, err=%v mode=%v", dir, err, info)
		}
	}
	policyBytes, err := local.ReadSingleLinkPrivateFile(policyPath)
	if err != nil {
		t.Fatalf("read generated policy file: %v", err)
	}
	wantHeader := "[projects." + app.TOMLBasicString(repo) + "]"
	if !strings.Contains(string(policyBytes), wantHeader) || !strings.Contains(string(policyBytes), `trust_level = "untrusted"`) {
		t.Fatalf("generated native research policy missing untrusted entry for %q:\n%s", repo, policyBytes)
	}

	// 3. Linked worktree targets the canonical MAIN checkout in generated policy file, not the linked worktree.
	linkedWT := filepath.Join(base, "linked-wt")
	runCLIGit(t, repo, "worktree", "add", "-q", "-b", "wt-pol", linkedWT, "HEAD")
	runInitCLI(t, 0,
		"--apply", "--json", "--root", linkedWT, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--with-research", "--research", "wt-native", "--research-model", "gpt-5.4",
	)
	wtPolicyPath := filepath.Join(fx.profiles, "wt-native-home", ".codex", "config.toml")
	wtPolicy, err := local.ReadSingleLinkPrivateFile(wtPolicyPath)
	if err != nil {
		t.Fatalf("read linked-wt policy: %v", err)
	}
	if !strings.Contains(string(wtPolicy), wantHeader) || strings.Contains(string(wtPolicy), linkedWT) {
		t.Fatalf("linked worktree research policy must target main checkout %q, not %q:\n%s", repo, linkedWT, wtPolicy)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitNativeResearchRequiresCheckoutAndValidReusedPolicy(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	nonGit := filepath.Join(base, "plain-dir")
	if err := os.MkdirAll(nonGit, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Offline --with-research outside Git must block with native_research_checkout_unavailable.
	prevNonGit, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", nonGit, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research-model", "gpt-5.4",
	)
	if !hasInitIssueCode(prevNonGit.Blockers, "native_research_checkout_unavailable") {
		t.Fatalf("expected native_research_checkout_unavailable blocker, got %+v", prevNonGit.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", nonGit, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research-model", "gpt-5.4",
	)
	assertPathsAbsent(t, fx.acpCfgPath)

	// 2. Prepare valid native research, then tamper with policy file and verify BOTH preview and --apply fail.
	repo, _ := newTempGitRepo(t, base, "policy-tamper")
	runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "native-check", "--research-model", "gpt-5.4",
	)
	policyPath := filepath.Join(fx.profiles, "native-check-home", ".codex", "config.toml")
	goodPolicy, err := local.ReadSingleLinkPrivateFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	reuseArgs := []string{
		"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--research", "native-check",
	}

	assertTamperedPolicyRejected(t, "missing-untrusted", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte(app.CodexResearchPolicyHeaderTOML), true)
	})
	multilineBasicSpoof := app.CodexResearchPolicyHeaderTOML + "\nnote = \"\"\"\n[projects." + app.TOMLBasicString(repo) + "]\ntrust_level = \"untrusted\"\n\"\"\"\n"
	assertTamperedPolicyRejected(t, "multiline-basic-spoof", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte(multilineBasicSpoof), true)
	})
	if got, readErr := local.ReadSingleLinkPrivateFile(policyPath); readErr != nil || string(got) != multilineBasicSpoof {
		t.Fatalf("rejected multiline-basic-spoof policy must not be overwritten: err=%v", readErr)
	}
	multilineLiteralSpoof := app.CodexResearchPolicyHeaderTOML + "\nnote = '''\n[projects." + app.TOMLBasicString(repo) + "]\ntrust_level = \"untrusted\"\n'''\n"
	assertTamperedPolicyRejected(t, "multiline-literal-spoof", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte(multilineLiteralSpoof), true)
	})
	multilineInsideSection := app.CodexResearchPolicyHeaderTOML + "\n[projects." + app.TOMLBasicString(repo) + "]\nnote = \"\"\"\ntrust_level = \"untrusted\"\n\"\"\"\n"
	assertTamperedPolicyRejected(t, "multiline-inside-section", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte(multilineInsideSection), true)
	})
	dupTrustOverride := string(goodPolicy) + "trust_level = \"trusted\"\n"
	assertTamperedPolicyRejected(t, "duplicate-trust-override", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte(dupTrustOverride), true)
	})
	assertTamperedPolicyRejected(t, "empty", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, []byte("   \n"), true)
	})
	assertTamperedPolicyRejected(t, "mode-0644", reuseArgs, func() {
		_ = local.WritePrivateFile(policyPath, goodPolicy, true)
		// #nosec G302 -- Intentionally sets 0644 permissions to test fail-closed 0600 policy file validation.
		_ = os.Chmod(policyPath, 0o644)
	})
	hardLinkPath := filepath.Join(fx.profiles, "native-check-home", ".codex", "hardlink.toml")
	assertTamperedPolicyRejected(t, "hard-linked", reuseArgs, func() {
		_ = os.Remove(hardLinkPath)
		_ = os.Chmod(policyPath, 0o600)
		_ = local.WritePrivateFile(policyPath, goodPolicy, true)
		if err := os.Link(policyPath, hardLinkPath); err != nil {
			t.Fatal(err)
		}
	})
	_ = os.Remove(hardLinkPath)
	assertTamperedPolicyRejected(t, "deleted", reuseArgs, func() {
		_ = os.Remove(policyPath)
	})
	assertInitNoSentinelExec(t, fx.marker)
}

func assertTamperedPolicyRejected(t *testing.T, label string, reuseArgs []string, tamper func()) {
	t.Helper()
	tamper()
	prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, reuseArgs...)...)
	if !hasInitIssueCode(prev.Blockers, "native_research_policy_invalid") {
		t.Fatalf("[%s] preview must block with native_research_policy_invalid, got %+v", label, prev.Blockers)
	}
	_, errApply := runInitCLI(t, 1, append([]string{"--apply"}, reuseArgs...)...)
	if errApply == "" {
		t.Fatalf("[%s] expected --apply refusal for tampered policy file", label)
	}
}

func assertInitResearchModelConflicts(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "res-model-repo")

	// 1. --research-model rejected for Landlock in preview & apply.
	prevLL, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "codex", "--developer-model", "gpt-5.4",
		"--isolation", "landlock", "--research-model", "gpt-5.4",
	)
	if !hasInitIssueCode(prevLL.Blockers, "research_model_unsupported_for_landlock") {
		t.Fatalf("expected research_model_unsupported_for_landlock blocker, got %+v", prevLL.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "codex", "--developer-model", "gpt-5.4",
		"--isolation", "landlock", "--research-model", "gpt-5.4",
	)
	assertPathsAbsent(t, fx.acpCfgPath)

	// 2. Prepare native research with model gpt-5.4, then conflict with --research-model gpt-5.9.
	runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "native-m", "--research-model", "gpt-5.4",
	)
	before, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	prevConf, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--research", "native-m", "--research-model", "gpt-5.9",
	)
	if !hasInitIssueCode(prevConf.Blockers, "existing_research_model_conflict") {
		t.Fatalf("expected existing_research_model_conflict blocker, got %+v", prevConf.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
		"--research", "native-m", "--research-model", "gpt-5.9",
	)
	assertOfflineConfigIntact(t, fx.acpCfgPath, before)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitSafeManualStartAndLoginHints(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy", "claude-agent-acp"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "safe-hints-repo")

	// Write a claude CLI script requiring a missing interpreter so login_steps must omit runnable claude login.
	badClaude := filepath.Join(fx.binDir, "claude")
	// #nosec G306 -- Test fixture executable script for verifying login hint interpreter checks.
	if err := os.WriteFile(badClaude, []byte("#!/usr/bin/env nonexistent-artel-interp-xyz\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	applied, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "claude", "--developer-model", "claude-opus-4-6",
		"--with-research", "--research", "codex-res", "--research-model", "gpt-5.4",
	)
	if applied.Prepared == nil {
		t.Fatalf("expected prepared section: %+v", applied)
	}
	cmd := applied.Prepared.ManualStartCommand
	if len(cmd) < 4 || cmd[0] != "/usr/bin/env" || cmd[1] != "PATH="+local.TrustedSystemPATH || cmd[2] != fx.arteld {
		t.Fatalf("manual_start_command must pin /usr/bin/env PATH=%s %s, got %+v", local.TrustedSystemPATH, fx.arteld, cmd)
	}
	if !strings.HasPrefix(applied.Prepared.ManualStartShell, "/usr/bin/env 'PATH="+local.TrustedSystemPATH+"'") {
		t.Fatalf("manual_start_shell must pin safe PATH, got %q", applied.Prepared.ManualStartShell)
	}
	logins := strings.Join(applied.Prepared.LoginSteps, "\n")
	if !strings.Contains(logins, "/usr/bin/env -u CODEX_HOME") || !strings.Contains(logins, "PATH="+shellQuote(acp.RoleLaunchPATH(fx.artelctl))) {
		t.Fatalf("codex role login hint must pin safe role PATH:\n%s", logins)
	}
	if !strings.Contains(logins, "PATH="+shellQuote(local.TrustedSystemPATH)) {
		t.Fatalf("codex research login hint must pin trusted system PATH:\n%s", logins)
	}
	if strings.Contains(logins, badClaude+" login") || !strings.Contains(logins, "Manual login command omitted for claude") {
		t.Fatalf("claude login hint with unverified interpreter must be omitted with explanation:\n%s", logins)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitOfflineCatalogIntegrityAndBoundaries(t *testing.T) {
	assertInitOfflinePartialFallbackAndEmptyCatalogBlocker(t)
	assertInitSavedArtelctlAlwaysValidated(t)
	assertInitDuplicateAndNonCanonicalConfigKeysRejected(t)
	assertInitInvalidPiPackageDirAndRefusedEndpoint(t)
	assertInitGitTraceEnvIgnoredAndFIFODotGitSafe(t)
}

func TestInitOfflineDeliveryChecksAndRevmuxDirValidation(t *testing.T) {
	assertInitOfflineDeliveryChecksValidated(t)
	assertInitOfflineRevmuxDirsValidatedOnReuse(t)
}

func assertInitOfflineDeliveryChecksValidated(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	mainRepo, _ := newTempGitRepo(t, base, "chk-main")
	siblingWT := filepath.Join(base, "chk-sibling")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "chk-wt", siblingWT, "HEAD")

	extCheck := writeProjectSentinel(t, filepath.Join(base, "ext-checks"), "run-check", fx.marker)
	missingCheck := filepath.Join(base, "ext-checks", "missing-check")
	siblingCheck := writeProjectSentinel(t, filepath.Join(siblingWT, "bin"), "wt-check", fx.marker)
	agyBin := filepath.Join(fx.binDir, "agy")
	coordHome := filepath.Join(fx.profiles, "agy-coord-home")
	devHome := filepath.Join(fx.profiles, "agy-dev-home")
	for _, d := range []string{filepath.Dir(fx.acpCfgPath), coordHome, devHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := acp.Config{
		Artelctl:           fx.artelctl,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"agy-coord": {Command: []string{agyBin}, Home: coordHome, Model: "m1"},
			"agy-dev":   {Command: []string{agyBin}, Home: devHome, Model: "m1"},
		},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"chk-valid":   {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{extCheck}}}},
			"chk-missing": {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{missingCheck}}}},
			"chk-sibling": {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{siblingCheck}}}},
		},
	}
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(fx.acpCfgPath, append(rawCfg, '\n'), true); err != nil {
		t.Fatal(err)
	}
	beforeCfg, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Missing executable and executable in sibling worktree must BOTH block in preview and --apply.
	for _, profile := range []string{"chk-missing", "chk-sibling"} {
		args := []string{
			"--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--coordinator", "agy-coord", "--developer", "agy-dev",
			"--delivery-checks", profile,
		}
		prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, args...)...)
		if !hasInitIssueCode(prev.Blockers, "delivery_checks_invalid") {
			t.Fatalf("[%s] preview must block with delivery_checks_invalid, got %+v", profile, prev.Blockers)
		}
		if _, errApply := runInitCLI(t, 1, append([]string{"--apply"}, args...)...); errApply == "" {
			t.Fatalf("[%s] expected --apply refusal", profile)
		}
		assertOfflineConfigIntact(t, fx.acpCfgPath, beforeCfg)
	}

	// 2. Valid external executable succeeds cleanly without executing it.
	applied, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coord", "--developer", "agy-dev",
		"--delivery-checks", "chk-valid",
	)
	if applied.Status != "prepared" {
		t.Fatalf("expected valid external delivery checks to prepare cleanly, got %+v", applied)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitOfflineRevmuxDirsValidatedOnReuse(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy", "revmux"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "revmux-reuse")
	extraPathDir := filepath.Join(base, "revmux-extra-path")
	if err := os.MkdirAll(extraPathDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Fresh revmux profile creation still succeeds cleanly.
	fresh, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
		"--review-mode", "revmux",
	)
	if fresh.Status != "prepared" {
		t.Fatalf("fresh revmux profile creation must succeed, got %+v", fresh)
	}

	// Add an explicit path_dirs entry to the saved review profile so we test config_dir, home, and path_dirs.
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rev := cfg.ReviewProfiles["revmux-default"]
	rev.PathDirs = []string{extraPathDir}
	cfg.ReviewProfiles["revmux-default"] = rev
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(fx.acpCfgPath, append(rawCfg, '\n'), true); err != nil {
		t.Fatal(err)
	}
	beforeCfg, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil {
		t.Fatal(err)
	}

	reuseArgs := []string{
		"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--developer", "agy-developer",
		"--review-mode", "revmux", "--review", "revmux-default",
	}

	// 2. Removing config_dir, home, or a path_dirs entry must block BOTH preview and locked --apply even with a healthy binary.
	for _, tc := range []struct {
		label string
		dir   string
	}{
		{"missing-config-dir", rev.ConfigDir},
		{"missing-home", rev.Home},
		{"missing-path-dir", extraPathDir},
	} {
		if err := os.RemoveAll(tc.dir); err != nil {
			t.Fatal(err)
		}
		prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, reuseArgs...)...)
		if !hasInitIssueCode(prev.Blockers, "existing_review_invalid") {
			t.Fatalf("[%s] preview must block with existing_review_invalid, got %+v", tc.label, prev.Blockers)
		}
		if _, errApply := runInitCLI(t, 1, append([]string{"--apply"}, reuseArgs...)...); errApply == "" {
			t.Fatalf("[%s] expected --apply refusal for removed revmux dir", tc.label)
		}
		assertOfflineConfigIntact(t, fx.acpCfgPath, beforeCfg)
		if err := os.MkdirAll(tc.dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 3. After restoring all directories, reusing revmux succeeds cleanly.
	restored, _ := runInitWithArgsJSON(t, 0, append([]string{"--apply", "--json"}, reuseArgs...)...)
	if restored.Status != "prepared" {
		t.Fatalf("expected restored revmux reuse to succeed, got %+v", restored)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitOfflinePartialFallbackAndEmptyCatalogBlocker(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "fallback-repo")

	// Prepare initial catalog with codex-coordinator and agy-developer.
	runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
	)
	// Specify only --coordinator; omitted --developer falls back to existing catalog profile.
	prevPartial, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "codex-coordinator",
	)
	if len(prevPartial.Blockers) != 0 || prevPartial.Team.Developer.ProfileName == "" {
		t.Fatalf("omitted developer with existing catalog should fall back cleanly: blockers=%+v team=%+v", prevPartial.Blockers, prevPartial.Team)
	}

	// Empty catalog + no ready agents must block with incomplete_offline_team (both preview and --apply).
	fxEmpty := newInitOfflineFixture(t, nil)
	if err := os.MkdirAll(filepath.Dir(fxEmpty.acpCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	emptyCfg := `{"artelctl":` + mustJSONString(t, fxEmpty.artelctl) + `,"turn_timeout_seconds":120,"profiles":{}}` + "\n"
	if err := local.WritePrivateFile(fxEmpty.acpCfgPath, []byte(emptyCfg), true); err != nil {
		t.Fatal(err)
	}
	prevEmpty, _ := runInitWithArgsJSON(t, 0, "--json", "--root", repo, "--artelctl", fxEmpty.artelctl)
	if !hasInitIssueCode(prevEmpty.Blockers, "incomplete_offline_team") {
		t.Fatalf("empty catalog with no ready agents must report incomplete_offline_team: %+v", prevEmpty.Blockers)
	}
	_, _ = runInitCLI(t, 1, "--apply", "--root", repo, "--artelctl", fxEmpty.artelctl)
	assertInitNoSentinelExec(t, fx.marker)
	assertInitNoSentinelExec(t, fxEmpty.marker)
}

func assertInitSavedArtelctlAlwaysValidated(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "saved-cli-repo")
	savedCLI := writeProjectSentinel(t, filepath.Join(canonicalProjectTempDir(t), "saved"), "artelctl", fx.marker)

	runInitCLI(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", savedCLI, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "agy", "--developer-model", "gemini-neon",
	)
	// Make saved artelctl non-executable; even passing a valid --artelctl override must fail closed.
	if err := os.Chmod(savedCLI, 0o600); err != nil {
		t.Fatal(err)
	}
	prev, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--developer", "agy-developer",
	)
	if !hasInitIssueCode(prev.Blockers, "existing_artelctl_unavailable") {
		t.Fatalf("non-executable saved artelctl must block preview even with --artelctl override: %+v", prev.Blockers)
	}
	_, errApply := runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy-coordinator", "--developer", "agy-developer",
	)
	if !strings.Contains(errApply, "artelctl") {
		t.Fatalf("expected saved artelctl failure on --apply, got %q", errApply)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitDuplicateAndNonCanonicalConfigKeysRejected(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "dup-keys-repo")
	staticHome := filepath.Join(canonicalProjectTempDir(t), "static-home")
	if err := os.MkdirAll(staticHome, 0o700); err != nil {
		t.Fatal(err)
	}
	agyBin := filepath.Join(fx.binDir, "agy")
	if err := os.MkdirAll(filepath.Dir(fx.acpCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}

	dupDoc := `{
  "artelctl": ` + mustJSONString(t, fx.artelctl) + `,
  "turn_timeout_seconds": 120,
  "profiles": {},
  "projects": {},
  "Projects": {
    "p-static": {
      "coordinator": {"command": [` + mustJSONString(t, agyBin) + `], "home": ` + mustJSONString(t, staticHome) + `, "model": "m1"},
      "developer": {"command": [` + mustJSONString(t, agyBin) + `], "home": ` + mustJSONString(t, staticHome) + `, "model": "m1"}
    }
  }
}
`
	if err := local.WritePrivateFile(fx.acpCfgPath, []byte(dupDoc), true); err != nil {
		t.Fatal(err)
	}
	prev, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "m2",
		"--developer", "agy", "--developer-model", "m2",
	)
	if prev.ExistingConfig.Valid || !hasInitIssueCode(prev.Blockers, "existing_config_invalid") {
		t.Fatalf("duplicate/case-equivalent top-level keys must invalidate existing config: cfg=%+v blockers=%+v", prev.ExistingConfig, prev.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "m2",
		"--developer", "agy", "--developer-model", "m2",
	)
	gotAfter, err := local.ReadPrivateFile(fx.acpCfgPath)
	if err != nil || string(gotAfter) != dupDoc {
		t.Fatalf("duplicate-key acp.json must remain untouched after rejected apply: err=%v", err)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitInvalidPiPackageDirAndRefusedEndpoint(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"openma-pi-acp", "agy"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "pi-refused-repo")

	// 1. Invalid explicit --pi-package-dir must mark Pi acp_ready=false with pi_package_dir_invalid.
	missingPkg := filepath.Join(canonicalProjectTempDir(t), "does-not-exist")
	prevPi, _ := runInitWithArgsJSON(t, 0, "--json", "--root", repo, "--pi-package-dir", missingPkg)
	var piAgent *initAgentInfo
	for i := range prevPi.Agents {
		if prevPi.Agents[i].ID == "pi" {
			piAgent = &prevPi.Agents[i]
		}
	}
	if piAgent == nil || piAgent.ACPReady || !strings.Contains(strings.Join(piAgent.MissingDependencies, ","), "pi_package_dir_invalid") {
		t.Fatalf("invalid explicit --pi-package-dir must mark Pi unavailable: %+v", piAgent)
	}

	// 2. Explicit --endpoint pointing to a closed loopback daemon must return discovery_error (NOT not_running) and block --apply.
	deadSrv := localtest.NewServer(t, http.NotFoundHandler())
	closedEndpoint := deadSrv.URL
	deadSrv.Close()

	prevRefused, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--endpoint", closedEndpoint,
		"--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
	)
	if prevRefused.Daemon.State != "discovery_error" || !prevRefused.Daemon.StaleDiscovery ||
		prevRefused.Daemon.Issue == nil || prevRefused.Daemon.Issue.Code != "daemon_endpoint_unreachable" {
		t.Fatalf("refused explicit --endpoint must report discovery_error/daemon_endpoint_unreachable: %+v", prevRefused.Daemon)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", repo, "--endpoint", closedEndpoint,
		"--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
	)
	assertPathsAbsent(t, fx.acpCfgPath)
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitGitTraceEnvIgnoredAndFIFODotGitSafe(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "trace-repo")

	trace1 := filepath.Join(base, "git-trace.log")
	trace2 := filepath.Join(base, "git-trace2.log")
	t.Setenv("GIT_TRACE", trace1)
	t.Setenv("GIT_TRACE2_EVENT", trace2)

	prev, _ := runInitWithArgsJSON(t, 0, "--json", "--root", repo)
	if !prev.Workspace.GitRepository || prev.Workspace.GitRoot != repo {
		t.Fatalf("expected valid git workspace preview, got %+v", prev.Workspace)
	}
	assertPathsAbsent(t, trace1, trace2)

	// FIFO .git must not hang conservative workspace probing.
	fifoDir := filepath.Join(base, "fifo-ws")
	if err := os.MkdirAll(fifoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoDir, ".git"), 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPrev, _ := runInitWithArgsJSON(t, 0, "--json", "--root", fifoDir)
	if fifoPrev.Workspace.GitRepository {
		t.Fatalf("FIFO .git workspace must not be treated as valid Git repository: %+v", fifoPrev.Workspace)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitLiveProjectReprobePinsAndCommittedOutputErrors(t *testing.T) {
	assertInitProjectWithoutRootReprobesMatchedRoot(t)
	assertInitLiveRepoCommonDirAndObjectFormatPins(t)
	assertInitCommittedPostAttachReadinessAndStdoutErrors(t)
	assertInitLiveCodexResearchPolicyTargetRepoEnforcement(t)
}

func newLiveInitEnvWithCodexResearch(t *testing.T, resHome, policyPath string) (*projectCLITestEnv, string, acp.Config) {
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
	f := newReadinessSentinelFixture(t)
	codexACP := writeProjectSentinel(t, filepath.Join(f.toolRoot, "bin"), "codex-acp", f.marker)
	cfg := acp.Config{
		Artelctl:           f.artelctlBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{f.coordBin}, Home: f.coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{f.devBin}, Home: f.devHome, Model: "gemini-neon"},
		},
		ResearchProfiles: map[string]acp.ResearchConfig{
			"codex-native": {
				Mode:           acp.ResearchNative,
				TrustedAdapter: true,
				Profile:        &acp.Profile{Command: []string{codexACP}, Home: resHome, Model: "gpt-5.4"},
				SandboxOption:  &acp.Option{ID: "mode", Value: "permission-profile:artel-research"},
				PolicyFile:     policyPath,
			},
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
	}, f.marker, cfg
}

func assertInitLiveCodexResearchPolicyTargetRepoEnforcement(t *testing.T) {
	t.Helper()
	if acp.ProbeResearchSupervision() != nil {
		t.Skip("host lacks Linux research supervision support")
	}

	base := canonicalProjectTempDir(t)
	repoA, _ := newTempGitRepo(t, base, "codex-res-a")
	repoB, headB := newTempGitRepo(t, base, "codex-res-b")
	linkedWTB := filepath.Join(base, "codex-res-b-wt")
	runCLIGit(t, repoB, "worktree", "add", "-q", "-b", "wt-b", linkedWTB, "HEAD")

	resBase := canonicalProjectTempDir(t)
	resHome := filepath.Join(resBase, "codex-res-home")
	codexDir := filepath.Join(resHome, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(codexDir, "config.toml")
	if err := local.WritePrivateFile(policyPath, []byte(app.RenderCodexResearchPolicyTOML(repoA)), true); err != nil {
		t.Fatal(err)
	}

	env, marker, loadedCfg := newLiveInitEnvWithCodexResearch(t, resHome, policyPath)

	// 1. Daemon-side enforcement without local acp.json: repoB and linkedWTB are rejected before SQLite write.
	for _, target := range []string{repoB, linkedWTB} {
		_, errAttach := runInitCLI(t, 1,
			"--apply", "--approve-attach", "--json",
			"--name", "Repo B", "--root", target, "--expected-head", headB,
			"--coordinator", "coord", "--developer", "dev",
			"--research", "codex-native",
			"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
		)
		if !strings.Contains(errAttach, "untrusted") || len(env.listProjects(t)) != 0 {
			t.Fatalf("expected daemon refusal for missing repoB untrusted entry on %s: err=%q items=%+v", target, errAttach, env.listProjects(t))
		}
	}

	// 2. When local acp.json matches daemon catalog version, live preview ALSO catches missing repoB untrusted entry.
	localCfgPath := filepath.Join(filepath.Dir(env.tokenPath), "acp.json")
	rawLocalCfg, err := json.MarshalIndent(loadedCfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(localCfgPath, append(rawLocalCfg, '\n'), true); err != nil {
		t.Fatal(err)
	}
	prevBadB, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", linkedWTB, "--acp-config", localCfgPath,
		"--coordinator", "coord", "--developer", "dev", "--research", "codex-native",
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !hasInitIssueCode(prevBadB.Blockers, "native_research_policy_invalid") {
		t.Fatalf("live preview with matching local catalog must flag missing repoB untrusted entry: %+v", prevBadB.Blockers)
	}

	// 3. Add repoB untrusted entry (catalog profile version unchanged!) -> linkedWTB attaches cleanly and lost-response replays.
	bothPolicy := app.RenderCodexResearchPolicyTOML(repoA) + "\n[projects." + app.TOMLBasicString(repoB) + "]\ntrust_level = \"untrusted\"\n"
	if err := local.WritePrivateFile(policyPath, []byte(bothPolicy), true); err != nil {
		t.Fatal(err)
	}
	reqKey := uuid.NewV4().String()
	proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
	attachArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Repo B Linked", "--root", linkedWTB, "--expected-head", headB,
		"--coordinator", "coord", "--developer", "dev", "--research", "codex-native",
		"--request-id", reqKey, "--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDrop := runInitCLI(t, 1, attachArgs...)
	if !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected dropped response hint with key %s, got %q", reqKey, errDrop)
	}
	// Exact replay succeeds even if policy file later reverts to repoA only.
	if err := local.WritePrivateFile(policyPath, []byte(app.RenderCodexResearchPolicyTOML(repoA)), true); err != nil {
		t.Fatal(err)
	}
	rawReplay, errReplay := runInitCLI(t, 0, attachArgs...)
	if errReplay != "" {
		t.Fatalf("expected clean replay after policy edit, stderr=%q", errReplay)
	}
	if rep := decodeInitJSON(t, rawReplay); rep.Status != "attached" || rep.Attachment == nil || len(env.listProjects(t)) != 1 {
		t.Fatalf("unexpected linkedWTB Codex native research replay result: %+v items=%+v", rep, env.listProjects(t))
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitPinnedReplayAcrossUnbornHeadAndBlockedNamespace(t *testing.T) {
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)

	// 1. Lost response followed by unborn HEAD: exact replay recovers stored receipt (exit 3 because readiness is now not ready),
	//    payload is byte-identical, zero duplicates, and a fresh UUID is rejected by the daemon.
	repoUnborn, headUnborn := newTempGitRepo(t, base, "replay-unborn")
	assertInitPinnedReplayAfterWorkspaceDrift(t, env, repoUnborn, headUnborn, "Replay Unborn", func() {
		runCLIGit(t, repoUnborn, "checkout", "--orphan", "unborn-after-attach")
		runCLIGit(t, repoUnborn, "rm", "-rf", "--quiet", ".")
	})

	// 2. Lost response followed by branch blocking artel/request namespace: exact replay recovers stored receipt (exit 3),
	//    payload is byte-identical, zero duplicates, and a fresh UUID is rejected by the daemon.
	repoBranch, headBranch := newTempGitRepo(t, base, "replay-blocked-ns")
	assertInitPinnedReplayAfterWorkspaceDrift(t, env, repoBranch, headBranch, "Replay Blocked NS", func() {
		runCLIGit(t, repoBranch, "branch", "artel/request", headBranch)
	})

	// 3. Verify actual already_configured JSON matches SKILL.md contract (current_project.configured is an object with acp_project_configured=true).
	repoReady, headReady := newTempGitRepo(t, base, "already-cfg-json")
	runInitCLI(t, 0,
		"--apply", "--approve-attach", "--json",
		"--name", "Already Configured JSON", "--root", repoReady, "--expected-head", headReady,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	rawRepeat, errRepeat := runInitCLI(t, 0,
		"--apply", "--json", "--root", repoReady,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errRepeat != "" {
		t.Fatalf("unexpected repeat stderr: %q", errRepeat)
	}
	var repeatDoc map[string]any
	if err := json.Unmarshal([]byte(rawRepeat), &repeatDoc); err != nil {
		t.Fatalf("unmarshal already_configured JSON: %v", err)
	}
	if repeatDoc["status"] != "already_configured" || repeatDoc["applied"] != false {
		t.Fatalf("unexpected already_configured top-level fields: %+v", repeatDoc)
	}
	if _, hasAttachment := repeatDoc["attachment"]; hasAttachment {
		t.Fatalf("already_configured must omit attachment receipt: %s", rawRepeat)
	}
	curObj, ok := repeatDoc["current_project"].(map[string]any)
	if !ok || curObj["attached"] != true {
		t.Fatalf("expected current_project.attached == true: %s", rawRepeat)
	}
	cfgObj, ok := curObj["configured"].(map[string]any)
	if !ok || cfgObj["acp_project_configured"] != true || cfgObj["coordinator_profile"] == nil || cfgObj["developer_profile"] == nil {
		t.Fatalf("expected current_project.configured object with acp_project_configured=true and profile refs: %s", rawRepeat)
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitPinnedReplayAfterWorkspaceDrift(t *testing.T, env *projectCLITestEnv, repo, head, name string, mutateRepo func()) {
	t.Helper()
	commonDir := filepath.Join(repo, ".git")
	beforeCount := len(env.listProjects(t))
	reqKey := uuid.NewV4().String()
	proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
	args := []string{
		"--apply", "--approve-attach", "--json",
		"--name", name, "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", commonDir,
		"--expected-object-format", "sha1",
		"--request-id", reqKey,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDrop := runInitCLI(t, 1, args...)
	dropped, _ := proxy.snapshot()
	if dropped != 1 || !strings.Contains(errDrop, reqKey) {
		t.Fatalf("[%s] expected dropped first attach response with key %s, dropped=%d err=%q", name, reqKey, dropped, errDrop)
	}

	mutateRepo()

	// Exact pinned replay with original UUID reaches saved receipt (exit 3 because current workspace is not ready).
	rawReplay, errReplay := runInitCLI(t, projectNotReadyExitCode, args...)
	if errReplay != "" {
		t.Fatalf("[%s] exact pinned replay must print JSON with empty stderr, got stderr=%q", name, errReplay)
	}
	rep := decodeInitJSON(t, rawReplay)
	if rep.Status != "attached_not_ready" || rep.Attachment == nil || rep.Attachment.HeadRevision != head || rep.Readiness == nil || rep.Readiness.Ready {
		t.Fatalf("[%s] unexpected replay report: %+v", name, rep)
	}
	_, bodies := proxy.snapshot()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("[%s] replay changed attach request payload:\nfirst:  %s\nsecond: %s", name, bodies[0], bodies[1])
	}
	if gotCount := len(env.listProjects(t)); gotCount != beforeCount+1 {
		t.Fatalf("[%s] expected exactly %d projects (no duplicates), got %d", name, beforeCount+1, gotCount)
	}

	// A fresh UUID on the degraded workspace must STILL be rejected by the daemon with zero duplicates.
	freshKey := uuid.NewV4().String()
	freshArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", name + " Fresh", "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", commonDir,
		"--expected-object-format", "sha1",
		"--request-id", freshKey,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errFresh := runInitCLI(t, 1, freshArgs...); errFresh == "" {
		t.Fatalf("[%s] fresh UUID on degraded workspace must be rejected by daemon", name)
	}
	if gotCount := len(env.listProjects(t)); gotCount != beforeCount+1 {
		t.Fatalf("[%s] fresh UUID rejection must not create duplicate projects: got %d want %d", name, gotCount, beforeCount+1)
	}
}

func assertInitProjectWithoutRootReprobesMatchedRoot(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	repoA, _ := newTempGitRepo(t, base, "reprobe-a")
	otherDir := filepath.Join(base, "other-cwd")
	repoBin := filepath.Join(repoA, "bin")
	for _, d := range []string{otherDir, repoBin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	spoofArteld := writeProjectSentinel(t, repoBin, "arteld", marker)
	spoofAgy := writeProjectSentinel(t, repoBin, "agy", marker)
	spoofRevmux := writeProjectSentinel(t, repoBin, "revmux", marker)
	proj := env.registerProject(t, "--name", "Reprobe Project", "--root", repoA)

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(otherDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	t.Setenv("PATH", repoBin+string(os.PathListSeparator)+local.TrustedSystemPATH)

	// Control check from external cwd without --project: spoofed agy and revmux in repoA/bin ARE visible outside repoA.
	extPrev, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", otherDir,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	extAgy := findInitAgent(extPrev.Agents, "agy")
	if extAgy == nil || !extAgy.ACPReady || extAgy.AdapterPath != spoofAgy {
		t.Fatalf("control check: expected repoA/bin/agy visible from external cwd, got %+v", extAgy)
	}
	if !extPrev.Dependencies.RevmuxInstalled || extPrev.Dependencies.RevmuxPath != spoofRevmux {
		t.Fatalf("control check: expected repoA/bin/revmux visible from external cwd, got %+v", extPrev.Dependencies)
	}

	// With --project and no --root from external cwd: matched root reprobe must reject repoA's arteld, agy, and revmux.
	prev, _ := runInitWithArgsJSON(t, 0,
		"--json", "--project", proj.ID,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if prev.Workspace.GitRoot != repoA {
		t.Fatalf("expected matched project root %q after reprobe, got %+v", repoA, prev.Workspace)
	}
	if prev.Installation.ArteldOK || prev.Installation.ArteldPath == spoofArteld {
		t.Fatalf("reprobing matched project root must reject repo arteld %s: inst=%+v", spoofArteld, prev.Installation)
	}
	reprobedAgy := findInitAgent(prev.Agents, "agy")
	if reprobedAgy == nil || reprobedAgy.ACPReady || reprobedAgy.AdapterPath != "" {
		t.Fatalf("reprobing matched project root must reject repo agy %s: agent=%+v", spoofAgy, reprobedAgy)
	}
	if prev.Dependencies.RevmuxInstalled || prev.Dependencies.RevmuxPath != "" {
		t.Fatalf("reprobing matched project root must reject repo revmux %s: deps=%+v", spoofRevmux, prev.Dependencies)
	}
	assertInitNoSentinelExec(t, marker)
}

func findInitAgent(agents []initAgentInfo, id string) *initAgentInfo {
	for i := range agents {
		if agents[i].ID == id {
			return &agents[i]
		}
	}
	return nil
}

func assertInitLiveRepoCommonDirAndObjectFormatPins(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	repo, head := newTempGitRepo(t, base, "pin-identity")
	common := []string{"--root", repo, "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir}

	prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, common...)...)
	steps := strings.Join(prev.NextSteps, "\n")
	if !strings.Contains(steps, "--expected-repo-common-dir "+prev.Workspace.RepoCommonDir) ||
		!strings.Contains(steps, "--expected-object-format "+prev.Workspace.ObjectFormat) {
		t.Fatalf("live preview must pin --expected-repo-common-dir and --expected-object-format:\n%s", steps)
	}

	wrongCommon := filepath.Join(base, "wrong.git")
	prevBadDir, _ := runInitWithArgsJSON(t, 0, append([]string{"--json", "--expected-repo-common-dir", wrongCommon}, common...)...)
	if !hasInitIssueCode(prevBadDir.Blockers, "expected_repo_common_dir_mismatch") {
		t.Fatalf("expected expected_repo_common_dir_mismatch blocker, got %+v", prevBadDir.Blockers)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--expected-repo-common-dir", wrongCommon}, common...)...)
	if len(env.listProjects(t)) != 0 {
		t.Fatalf("mismatched --expected-repo-common-dir must not attach project")
	}

	wrongFmt := "sha256"
	if prev.Workspace.ObjectFormat == "sha256" {
		wrongFmt = "sha1"
	}
	prevBadFmt, _ := runInitWithArgsJSON(t, 0, append([]string{"--json", "--expected-object-format", wrongFmt}, common...)...)
	if !hasInitIssueCode(prevBadFmt.Blockers, "expected_object_format_mismatch") {
		t.Fatalf("expected expected_object_format_mismatch blocker, got %+v", prevBadFmt.Blockers)
	}
	_, _ = runInitCLI(t, 1, append([]string{"--apply", "--approve-attach", "--expected-object-format", wrongFmt}, common...)...)
	if len(env.listProjects(t)) != 0 {
		t.Fatalf("mismatched --expected-object-format must not attach project")
	}

	// Explicit pins succeed and replay identically after lost response even if HEAD moves.
	reqKey := uuid.NewV4().String()
	proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
	pinArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Pinned Identity", "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", prev.Workspace.RepoCommonDir,
		"--expected-object-format", prev.Workspace.ObjectFormat,
		"--request-id", reqKey, "--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDrop := runInitCLI(t, 1, pinArgs...)
	if !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected lost-response error with key %s, got %q", reqKey, errDrop)
	}
	_ = commitNewFileForInitTest(t, repo, "moved.txt", "after\n")
	rawReplay, errReplay := runInitCLI(t, 0, pinArgs...)
	if errReplay != "" {
		t.Fatalf("pinned replay failed: %q", errReplay)
	}
	if rep := decodeInitJSON(t, rawReplay); rep.Status != "attached" || rep.Attachment == nil {
		t.Fatalf("unexpected pinned replay report: %+v", rep)
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitCommittedPostAttachReadinessAndStdoutErrors(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)

	// 1. Post-commit readiness HTTP 500 preserves both committed project ID and --request-id in stderr.
	repo1, head1 := newTempGitRepo(t, base, "post-commit-readiness-fail")
	failReadinessProxy := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/readiness") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"readiness_boom"}`))
			return
		}
		forwardInitProxy(t, env, w, r)
	}))
	defer failReadinessProxy.Close()

	key1 := uuid.NewV4().String()
	_, errReadiness := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json", "--name", "Post Commit Fail",
		"--root", repo1, "--expected-head", head1, "--request-id", key1,
		"--endpoint", failReadinessProxy.URL, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	items := env.listProjects(t)
	if len(items) != 1 {
		t.Fatalf("expected 1 committed project, got %+v", items)
	}
	if !strings.Contains(errReadiness, items[0].ID) || !strings.Contains(errReadiness, key1) {
		t.Fatalf("post-commit readiness error must preserve project ID %s and key %s, got %q", items[0].ID, key1, errReadiness)
	}

	// 2. Failing stdout writer after commit preserves project ID and --request-id in stderr (printCommittedResult).
	repo2, head2 := newTempGitRepo(t, base, "post-commit-stdout-fail")
	key2 := uuid.NewV4().String()
	var errOut bytes.Buffer
	code := run([]string{
		"init", "--apply", "--approve-attach", "--json", "--name", "Stdout Fail",
		"--root", repo2, "--expected-head", head2, "--request-id", key2,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}, failingWriter{}, &errOut)
	if code != 1 {
		t.Fatalf("expected exit 1 on failing stdout writer, got %d stderr=%q", code, errOut.String())
	}
	itemsAfter := env.listProjects(t, "--name", "Stdout Fail")
	if len(itemsAfter) != 1 {
		t.Fatalf("expected committed project Stdout Fail, got %+v", itemsAfter)
	}
	if !strings.Contains(errOut.String(), itemsAfter[0].ID) || !strings.Contains(errOut.String(), key2) {
		t.Fatalf("failing stdout after commit must include project ID %s and key %s, got %q", itemsAfter[0].ID, key2, errOut.String())
	}
	assertInitNoSentinelExec(t, marker)
}

func forwardInitProxy(t *testing.T, env *projectCLITestEnv, w http.ResponseWriter, r *http.Request) {
	t.Helper()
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
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInitLoginHintsIsolationAndCodexNativeResearchCommand(t *testing.T) {
	assertInitClaudeAndAllLoginHintsIsolated(t)
	assertInitCodexNativeResearchPreservesCodexPath(t)
}

func assertInitClaudeAndAllLoginHintsIsolated(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"claude", "claude-agent-acp", "codex", "codex-acp", "agy", "openma-pi-acp"})
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "login-hints-repo")
	claudeCLI := filepath.Join(fx.binDir, "claude")
	codexCLI := filepath.Join(fx.binDir, "codex")
	agyBin := filepath.Join(fx.binDir, "agy")

	// 1. Claude + Codex: Claude must emit "auth login" with -u CLAUDE_CONFIG_DIR (never bare "login").
	appliedCC, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--coordinator", "claude", "--coordinator-model", "claude-opus-4-6",
		"--developer", "codex", "--developer-model", "gpt-5.4",
	)
	if appliedCC.Prepared == nil {
		t.Fatalf("expected prepared section: %+v", appliedCC)
	}
	loginsCC := strings.Join(appliedCC.Prepared.LoginSteps, "\n")
	if !strings.Contains(loginsCC, "-u CLAUDE_CONFIG_DIR") ||
		!strings.Contains(loginsCC, shellQuote(claudeCLI)+" auth login") ||
		strings.Contains(loginsCC, shellQuote(claudeCLI)+" login") {
		t.Fatalf("Claude login hint must unset CLAUDE_CONFIG_DIR and use 'auth login':\n%s", loginsCC)
	}
	if !strings.Contains(loginsCC, "-u CODEX_HOME") || !strings.Contains(loginsCC, shellQuote(codexCLI)+" login") {
		t.Fatalf("Codex login hint must unset CODEX_HOME and use 'login':\n%s", loginsCC)
	}

	// 2. agy + Pi: agy uses isolated 'login'; Pi emits textual guidance without guessing a CLI subcommand.
	fxAP := newInitOfflineFixture(t, []string{"agy", "openma-pi-acp"})
	appliedAP, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fxAP.artelctl, "--arteld", fxAP.arteld,
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "pi", "--developer-model", "provider/model-id",
	)
	if appliedAP.Prepared == nil {
		t.Fatalf("expected prepared section for agy+pi: %+v", appliedAP)
	}
	loginsAP := strings.Join(appliedAP.Prepared.LoginSteps, "\n")
	if !strings.Contains(loginsAP, "-u XDG_CONFIG_HOME") || !strings.Contains(loginsAP, filepath.Join(fxAP.binDir, "agy")+" login") {
		t.Fatalf("agy login hint must unset XDG vars and use 'login':\n%s", loginsAP)
	}
	if !strings.Contains(loginsAP, "Configure provider credentials manually") || strings.Contains(loginsAP, "pi login") {
		t.Fatalf("Pi login hint must stay textual without guessing a CLI command:\n%s", loginsAP)
	}
	// Empty/ambiguous subcommand spec must never emit a runnable shell command.
	if ambiguous := buildSafeLoginHint(nil, initLoginHintSpec{binPath: agyBin, homeDir: fx.profiles, label: "unknown"}); strings.Contains(ambiguous, "/usr/bin/env") {
		t.Fatalf("ambiguous login hint must omit runnable command, got %q", ambiguous)
	}
	assertInitNoSentinelExec(t, fx.marker)
	assertInitNoSentinelExec(t, fxAP.marker)
}

func assertInitCodexNativeResearchPreservesCodexPath(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "codex-res-cmd-repo")
	customDir := filepath.Join(base, "custom-codex")
	if err := os.MkdirAll(customDir, 0o700); err != nil {
		t.Fatal(err)
	}
	customCodex := writeProjectSentinel(t, customDir, "codex-custom", fx.marker)
	codexACP := filepath.Join(fx.binDir, "codex-acp")

	// 1. --with-research with explicit --codex-bin must save exact ["/usr/bin/env", "CODEX_PATH=<customCodex>", "<codexACP>"].
	applied, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--codex-bin", customCodex, "--codex-acp-bin", codexACP,
		"--coordinator", "codex", "--coordinator-model", "gpt-5.4",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research", "codex-native", "--research-model", "gpt-5.4",
	)
	if applied.Status != "prepared" {
		t.Fatalf("expected prepared status, got %+v", applied)
	}
	cfg, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatalf("read prepared acp.json: %v", err)
	}
	resProf := cfg.ResearchProfiles["codex-native"]
	wantCmd := []string{"/usr/bin/env", "CODEX_PATH=" + customCodex, codexACP}
	if resProf.Profile == nil || !strings.EqualFold(strings.Join(resProf.Profile.Command, "\x00"), strings.Join(wantCmd, "\x00")) {
		t.Fatalf("native research profile must preserve exact CODEX_PATH command %v, got %+v", wantCmd, resProf.Profile)
	}

	// 2. Unverified --codex-bin (missing interpreter on research TrustedSystemPATH) must block native research instead of falling back.
	badCodex := filepath.Join(customDir, "bad-codex")
	// #nosec G306 -- Test fixture script with missing interpreter for fail-closed research launch validation.
	if err := os.WriteFile(badCodex, []byte("#!/usr/bin/env nonexistent-research-interp-xyz\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fxBad := newInitOfflineFixture(t, []string{"codex", "codex-acp", "agy"})
	prevBad, _ := runInitWithArgsJSON(t, 0,
		"--json", "--root", repo, "--artelctl", fxBad.artelctl, "--arteld", fxBad.arteld,
		"--codex-bin", badCodex, "--codex-acp-bin", filepath.Join(fxBad.binDir, "codex-acp"),
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research-model", "gpt-5.4",
	)
	if !hasInitIssueCode(prevBad.Blockers, "native_research_agent_unavailable") {
		t.Fatalf("unverified --codex-bin must block native research creation: %+v", prevBad.Blockers)
	}
	_, _ = runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fxBad.artelctl, "--arteld", fxBad.arteld,
		"--codex-bin", badCodex, "--codex-acp-bin", filepath.Join(fxBad.binDir, "codex-acp"),
		"--coordinator", "agy", "--coordinator-model", "gemini-neon",
		"--developer", "agy", "--developer-model", "gemini-neon",
		"--with-research", "--research-model", "gpt-5.4",
	)
	assertPathsAbsent(t, fxBad.acpCfgPath)
	assertInitNoSentinelExec(t, fx.marker)
	assertInitNoSentinelExec(t, fxBad.marker)
}

func TestInitOfflineNewRevmuxBinaryDirAndManagedWorktreeDestination(t *testing.T) {
	assertInitNewRevmuxBinaryDirRulesEnforced(t)
	assertInitManagedWorktreeParentAllowedWhileUnsafeDestBlocked(t)
}

func assertInitNewRevmuxBinaryDirRulesEnforced(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "repo")

	// 1. /tmp/.../base/revmux when repo is /tmp/.../base/repo: filepath.Dir(revmux) contains repo -> MUST NOT prepare.
	parentOverlapRevmux := writeProjectSentinel(t, base, "revmux", fx.marker)
	// 2. /tmp/.../data-base/revmux when data-dir is /tmp/.../data-base/data: filepath.Dir(revmux) contains data-dir -> MUST NOT prepare.
	dataBase := filepath.Join(base, "data-base")
	if err := os.MkdirAll(dataBase, 0o700); err != nil {
		t.Fatal(err)
	}
	dataOverlapRevmux := writeProjectSentinel(t, dataBase, "revmux", fx.marker)
	// 3. Colon in revmux binary directory -> MUST NOT prepare.
	colonDir := filepath.Join(base, "rev:colon")
	if err := os.MkdirAll(colonDir, 0o700); err != nil {
		t.Fatal(err)
	}
	colonRevmux := writeProjectSentinel(t, colonDir, "revmux", fx.marker)

	for _, tc := range []struct {
		label   string
		revBin  string
		dataDir string
	}{
		{"dir-overlaps-repo", parentOverlapRevmux, fx.dataDir},
		{"dir-overlaps-daemon-data", dataOverlapRevmux, filepath.Join(dataBase, "data")},
		{"dir-contains-colon", colonRevmux, fx.dataDir},
	} {
		args := []string{
			"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--data-dir", tc.dataDir, "--revmux-bin", tc.revBin,
			"--coordinator", "agy", "--coordinator-model", "m1",
			"--developer", "agy", "--developer-model", "m1",
			"--review-mode", "revmux",
		}
		prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, args...)...)
		if prev.Dependencies.RevmuxInstalled || len(prev.Blockers) == 0 {
			t.Fatalf("[%s] invalid revmux binary dir must block preview: deps=%+v blockers=%+v", tc.label, prev.Dependencies, prev.Blockers)
		}
		if _, errApply := runInitCLI(t, 1, append([]string{"--apply"}, args...)...); errApply == "" {
			t.Fatalf("[%s] invalid revmux binary dir must block --apply", tc.label)
		}
		assertPathsAbsent(t, fx.acpCfgPath)
	}

	// 4. Clean external revmux binary dir prepares cleanly (and rejects a pre-existing regular file at revmux-default-config).
	cleanRevDir := filepath.Join(base, "clean-revmux")
	if err := os.MkdirAll(cleanRevDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cleanRevmux := writeProjectSentinel(t, cleanRevDir, "revmux", fx.marker)
	badCfgPath := filepath.Join(fx.profiles, "revmux-default-config")
	if err := os.MkdirAll(fx.profiles, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(badCfgPath, []byte("not-a-dir\n"), true); err != nil {
		t.Fatal(err)
	}
	_, errNotDir := runInitCLI(t, 1,
		"--apply", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--revmux-bin", cleanRevmux,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
		"--review-mode", "revmux",
	)
	if errNotDir == "" {
		t.Fatalf("pre-existing non-directory at staged revmux config_dir must fail before commit")
	}
	assertPathsAbsent(t, fx.acpCfgPath)
	_ = os.Remove(badCfgPath)

	okPrep, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--revmux-bin", cleanRevmux,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
		"--review-mode", "revmux",
	)
	if okPrep.Status != "prepared" {
		t.Fatalf("clean external revmux must prepare cleanly: %+v", okPrep)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitManagedWorktreeParentAllowedWhileUnsafeDestBlocked(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	repo, _ := newTempGitRepo(t, base, "managed-wt-repo")

	// Create a managed request checkout inside <data-dir>.worktrees/<request-id>, matching arteld's normal layout.
	wtParent := filepath.Clean(fx.dataDir) + ".worktrees"
	managedWT := filepath.Join(wtParent, uuid.NewV4().String())
	if err := os.MkdirAll(wtParent, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, repo, "worktree", "add", "-q", "-b", "req-saved", managedWT, "HEAD")

	// 1. Repeat offline preview and --apply with standard external private destinations must SUCCEED (no false offline_destination_invalid).
	common := []string{
		"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--data-dir", fx.dataDir, "--token-file", fx.tokenPath,
		"--coordinator", "agy", "--coordinator-model", "m1",
		"--developer", "agy", "--developer-model", "m1",
	}
	prevOK, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, common...)...)
	if hasInitIssueCode(prevOK.Blockers, "offline_destination_invalid") {
		t.Fatalf("managed .worktrees/<request-id> must not trigger offline_destination_invalid: %+v", prevOK.Blockers)
	}
	appliedOK, _ := runInitWithArgsJSON(t, 0, append([]string{"--apply", "--json"}, common...)...)
	if appliedOK.Status != "prepared" {
		t.Fatalf("repeat offline prepare with managed .worktrees/<request-id> must succeed: %+v", appliedOK)
	}

	// 2. Private destinations inside managedWT or inside repo MUST STILL be blocked!
	for _, extra := range [][]string{
		{"--acp-config", filepath.Join(managedWT, "acp.json")},
		{"--profiles-dir", filepath.Join(managedWT, "profiles")},
		{"--token-file", filepath.Join(managedWT, "owner.token")},
		{"--acp-config", filepath.Join(repo, "acp.json")},
		{"--data-dir", filepath.Join(repo, "data")},
	} {
		args := append([]string{
			"--root", repo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--coordinator", "agy-coordinator", "--developer", "agy-developer",
		}, extra...)
		prevBad, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, args...)...)
		if !hasInitIssueCode(prevBad.Blockers, "offline_destination_invalid") {
			t.Fatalf("unsafe destination %v must still block with offline_destination_invalid: %+v", extra, prevBad.Blockers)
		}
		_, _ = runInitCLI(t, 1, append([]string{"--apply"}, args...)...)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func TestInitPinnedReplayResilienceAcrossMutableStateAndTampering(t *testing.T) {
	assertInitPinnedReplayAcrossProjectReviewModeChange(t)
	assertInitPinnedReplayAcrossResearchProbeFailure(t)
	assertInitFullyPinnedReplayAcrossEmptyCatalogAndProjectsListFailure(t)
}

func assertInitPinnedReplayAcrossProjectReviewModeChange(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	repo, head := newTempGitRepo(t, base, "replay-revmode-change")
	commonDir := filepath.Join(repo, ".git")

	// Register unbound project with review_mode=revmux.
	proj := env.registerProject(t, "--name", "RevMode Replay", "--root", repo, "--review-mode", "revmux")
	reqKey := uuid.NewV4().String()
	proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
	attachArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", proj.ID, "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", commonDir,
		"--expected-object-format", "sha1",
		"--review-mode", "revmux", "--review", "revmux-std",
		"--request-id", reqKey,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDrop := runInitCLI(t, 1, attachArgs...)
	dropped, _ := proxy.snapshot()
	if dropped != 1 || !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected dropped response with key %s, dropped=%d err=%q", reqKey, dropped, errDrop)
	}

	// Mutate registered project's review_mode from revmux -> coordinator AFTER commit via PATCH /v1/projects/{id}!
	curProj, found, err := env.store.Project(t.Context(), proj.ID)
	if err != nil || !found {
		t.Fatalf("load project after attach: found=%v err=%v", found, err)
	}
	var updated map[string]any
	if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPatch, "/v1/projects/"+proj.ID, uuid.NewV4().String(), projectDefaultClientTimeout, map[string]any{
		"review_mode":      "coordinator",
		"expected_version": curProj.Version,
	}, &updated); err != nil {
		t.Fatalf("PATCH project review_mode failed: %v", err)
	}

	// Exact pinned replay with original flags & original UUID MUST still recover the stored receipt!
	rawReplay, errReplay := runInitCLI(t, 0, attachArgs...)
	if errReplay != "" {
		t.Fatalf("exact replay after project review_mode change failed: %q", errReplay)
	}
	rep := decodeInitJSON(t, rawReplay)
	if rep.Status != "attached" || rep.Attachment == nil || rep.Attachment.Project.ID != proj.ID {
		t.Fatalf("unexpected replay after review_mode change: %+v", rep)
	}
	_, bodies := proxy.snapshot()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("replay payload drifted after review_mode change:\nfirst:  %s\nsecond: %s", bodies[0], bodies[1])
	}

	// Tampering payload with the SAME --request-id (e.g., switching --review-mode to coordinator) must fail with idempotency conflict.
	tamperedArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", proj.ID, "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", commonDir,
		"--expected-object-format", "sha1",
		"--review-mode", "coordinator", "--review", "revmux-std",
		"--request-id", reqKey,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errTamper := runInitCLI(t, 1, tamperedArgs...); errTamper == "" {
		t.Fatalf("tampered replay payload with same --request-id must be rejected")
	}

	// Fresh UUID with mismatched --review-mode revmux on the now-coordinator project must be rejected by daemon.
	freshArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", proj.ID, "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", commonDir,
		"--expected-object-format", "sha1",
		"--review-mode", "revmux", "--review", "revmux-std",
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errFresh := runInitCLI(t, 1, freshArgs...); errFresh == "" {
		t.Fatalf("fresh UUID with mismatched --review-mode must be rejected by daemon")
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitPinnedReplayAcrossResearchProbeFailure(t *testing.T) {
	t.Helper()
	if acp.ProbeResearchSupervision() != nil {
		t.Skip("host lacks Linux research supervision support")
	}
	origSup := probeResearchSupervision
	origLL := probeLandlockIsolation
	t.Cleanup(func() {
		probeResearchSupervision = origSup
		probeLandlockIsolation = origLL
	})

	// 1. Native research: commit succeeds, response dropped, then local supervision probe FAILS -> exact replay still recovers receipt!
	base := canonicalProjectTempDir(t)
	repoN, headN := newTempGitRepo(t, base, "replay-native-probe-fail")
	resHome := filepath.Join(canonicalProjectTempDir(t), "res-home")
	if err := os.MkdirAll(filepath.Join(resHome, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(resHome, ".codex", "config.toml")
	if err := local.WritePrivateFile(polPath, []byte(app.RenderCodexResearchPolicyTOML(repoN)), true); err != nil {
		t.Fatal(err)
	}
	envN, markerN, _ := newLiveInitEnvWithCodexResearch(t, resHome, polPath)
	keyN := uuid.NewV4().String()
	proxyN := newDropFirstAttachResponseProxy(t, envN, keyN)
	argsN := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Native Probe Replay", "--root", repoN,
		"--expected-head", headN,
		"--expected-repo-common-dir", filepath.Join(repoN, ".git"),
		"--expected-object-format", "sha1",
		"--coordinator", "coord", "--developer", "dev", "--research", "codex-native",
		"--request-id", keyN,
		"--endpoint", proxyN.url, "--token-file", envN.tokenPath, "--data-dir", envN.dataDir,
	}
	if _, errDrop := runInitCLI(t, 1, argsN...); !strings.Contains(errDrop, keyN) {
		t.Fatalf("expected dropped native research attach with key %s, got %q", keyN, errDrop)
	}
	// Simulate local supervision probe failure after commit.
	probeResearchSupervision = func() error { return acp.ErrResearchSupervisionUnavailable }
	rawReplayN, errReplayN := runInitCLI(t, 0, argsN...)
	if errReplayN != "" {
		t.Fatalf("exact native research replay must succeed despite local probe failure: %q", errReplayN)
	}
	if rep := decodeInitJSON(t, rawReplayN); rep.Status != "attached" || rep.Attachment == nil || len(envN.listProjects(t)) != 1 {
		t.Fatalf("unexpected native research replay result: %+v items=%+v", rep, envN.listProjects(t))
	}
	_, bodiesN := proxyN.snapshot()
	if len(bodiesN) != 2 || !bytes.Equal(bodiesN[0], bodiesN[1]) {
		t.Fatalf("native research replay payload drifted")
	}

	// 2. Landlock research: if host supports Landlock, commit + drop + fail local Landlock probe -> exact replay recovers receipt;
	//    on hosts without Landlock ABI >= 9, fresh UUID with --isolation landlock --research landlock-std still reaches daemon and fails closed with 0 projects.
	probeResearchSupervision = origSup
	envLL, markerLL, _ := newLiveInitEnvWithResearch(t, true)
	repoLL, headLL := newTempGitRepo(t, base, "replay-landlock-probe-fail")
	keyLL := uuid.NewV4().String()
	proxyLL := newDropFirstAttachResponseProxy(t, envLL, keyLL)
	argsLL := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Landlock Probe Replay", "--root", repoLL,
		"--expected-head", headLL,
		"--expected-repo-common-dir", filepath.Join(repoLL, ".git"),
		"--expected-object-format", "sha1",
		"--coordinator", "coord", "--developer", "dev",
		"--isolation", "landlock", "--research", "landlock-std",
		"--request-id", keyLL,
		"--endpoint", proxyLL.url, "--token-file", envLL.tokenPath, "--data-dir", envLL.dataDir,
	}
	if acp.ProbeResearchIsolation() == nil {
		if _, errDrop := runInitCLI(t, 1, argsLL...); !strings.Contains(errDrop, keyLL) {
			t.Fatalf("expected dropped landlock attach with key %s, got %q", keyLL, errDrop)
		}
		probeLandlockIsolation = func() error { return errors.New("landlock toggled unavailable") }
		rawReplayLL, errReplayLL := runInitCLI(t, 0, argsLL...)
		if errReplayLL != "" {
			t.Fatalf("exact landlock replay must succeed despite local Landlock probe failure: %q", errReplayLL)
		}
		if rep := decodeInitJSON(t, rawReplayLL); rep.Status != "attached" || rep.Attachment == nil || len(envLL.listProjects(t)) != 1 {
			t.Fatalf("unexpected landlock replay result: %+v items=%+v", rep, envLL.listProjects(t))
		}
	} else {
		probeLandlockIsolation = func() error { return errors.New("landlock unavailable") }
		if _, errDaemon := runInitCLI(t, 1, argsLL...); !strings.Contains(errDaemon, "Landlock") || len(envLL.listProjects(t)) != 0 {
			t.Fatalf("fresh UUID with Landlock on unsupported host must be rejected by daemon with 0 projects: err=%q items=%+v", errDaemon, envLL.listProjects(t))
		}
	}
	assertInitNoSentinelExec(t, markerN)
	assertInitNoSentinelExec(t, markerLL)
}

type mutableCatalogReplayProxy struct {
	url            string
	mu             sync.Mutex
	dropped        int
	bodies         [][]byte
	emptyCatalog   bool
	failProjectLst bool
}

func (p *mutableCatalogReplayProxy) setMode(emptyCat, failProj bool) {
	p.mu.Lock()
	p.emptyCatalog = emptyCat
	p.failProjectLst = failProj
	p.mu.Unlock()
}

func (p *mutableCatalogReplayProxy) recordedBodies() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]byte, len(p.bodies))
	for i, b := range p.bodies {
		out[i] = slices.Clone(b)
	}
	return out
}

func newMutableCatalogReplayProxy(t *testing.T, env *projectCLITestEnv, reqKey string) *mutableCatalogReplayProxy {
	t.Helper()
	st := &mutableCatalogReplayProxy{}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		wantEmptyCat, wantFailProj := st.emptyCatalog, st.failProjectLst
		st.mu.Unlock()
		if wantEmptyCat && r.Method == http.MethodGet && r.URL.Path == "/v1/acp/profiles" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"acp_config_loaded":true,"profiles":[],"review_profiles":[],"research_profiles":[{"name":"codex-native","version":"` + strings.Repeat("b", 64) + `","mode":"landlock"}],"delivery_check_profiles":[]}`))
			return
		}
		if wantFailProj && r.Method == http.MethodGet && r.URL.Path == "/v1/projects" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"projects_list_temporarily_unavailable"}`))
			return
		}
		forwardOrDropReplayProxy(t, env, st, reqKey, w, r)
	}))
	t.Cleanup(srv.Close)
	st.url = srv.URL
	return st
}

func forwardOrDropReplayProxy(t *testing.T, env *projectCLITestEnv, st *mutableCatalogReplayProxy, reqKey string, w http.ResponseWriter, r *http.Request) {
	t.Helper()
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
	isTarget := r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach" && r.Header.Get("Idempotency-Key") == reqKey
	if isTarget {
		st.mu.Lock()
		st.bodies = append(st.bodies, slices.Clone(reqBody))
		st.mu.Unlock()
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
		st.mu.Lock()
		shouldDrop := st.dropped == 0
		if shouldDrop {
			st.dropped++
		}
		st.mu.Unlock()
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
}

func assertInitFullyPinnedReplayAcrossEmptyCatalogAndProjectsListFailure(t *testing.T) {
	t.Helper()
	if acp.ProbeResearchSupervision() != nil {
		t.Skip("host lacks Linux research supervision support")
	}
	base := canonicalProjectTempDir(t)
	repo, head := newTempGitRepo(t, base, "fully-pinned-replay")
	resHome := filepath.Join(canonicalProjectTempDir(t), "fp-res-home")
	if err := os.MkdirAll(filepath.Join(resHome, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	polPath := filepath.Join(resHome, ".codex", "config.toml")
	if err := local.WritePrivateFile(polPath, []byte(app.RenderCodexResearchPolicyTOML(repo)), true); err != nil {
		t.Fatal(err)
	}
	env, marker, cfg := newLiveInitEnvWithCodexResearch(t, resHome, polPath)
	coordVer := cfg.Profiles["coord"].Version()
	devVer := cfg.Profiles["dev"].Version()
	resVer := cfg.ResearchProfiles["codex-native"].Version()
	reqKey := uuid.NewV4().String()
	proxy := newMutableCatalogReplayProxy(t, env, reqKey)

	pinnedArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Fully Pinned", "--root", repo,
		"--expected-head", head,
		"--expected-repo-common-dir", filepath.Join(repo, ".git"),
		"--expected-object-format", "sha1",
		"--coordinator", "coord", "--coordinator-version", coordVer,
		"--developer", "dev", "--developer-version", devVer,
		"--isolation", "native", "--research", "codex-native", "--research-version", resVer,
		"--request-id", reqKey,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}

	// 1. First attempt commits on daemon, proxy drops response.
	if _, errDrop := runInitCLI(t, 1, pinnedArgs...); !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected dropped response with key %s, got %q", reqKey, errDrop)
	}

	// 2. Replay while /v1/acp/profiles returns profiles:[] and a different-version/different-mode research profile:
	//    must NOT panic, must recover stored receipt with clean JSON (zero blockers, full attached team).
	proxy.setMode(true, false)
	rawEmptyCat, errEmptyCat := runInitCLI(t, 0, pinnedArgs...)
	if errEmptyCat != "" {
		t.Fatalf("fully pinned replay with empty catalog failed: %q", errEmptyCat)
	}
	assertRecoveredAttachedJSON(t, "empty-catalog", rawEmptyCat, coordVer, devVer, resVer)

	// Unpinned request (no explicit --coordinator/--developer) against empty catalog must fail cleanly without panic or mutation.
	_, errUnpinned := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "Unpinned Empty Cat", "--root", repo,
		"--expected-head", head, "--request-id", uuid.NewV4().String(),
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !strings.Contains(errUnpinned, "both coordinator and developer") {
		t.Fatalf("expected clean error for unpinned request on empty catalog, got %q", errUnpinned)
	}

	// 3. Replay while GET /v1/projects fails with HTTP 503 (POST /v1/projects/attach & readiness remain available):
	//    must STILL reach POST for receipt recovery with clean JSON and zero stale blockers.
	proxy.setMode(false, true)
	rawFailProj, errFailProj := runInitCLI(t, 0, pinnedArgs...)
	if errFailProj != "" {
		t.Fatalf("fully pinned replay with failing GET /v1/projects failed: %q", errFailProj)
	}
	assertRecoveredAttachedJSON(t, "failed-projects-list", rawFailProj, coordVer, devVer, resVer)

	gotBodies := proxy.recordedBodies()
	if len(gotBodies) != 3 || !bytes.Equal(gotBodies[0], gotBodies[1]) || !bytes.Equal(gotBodies[0], gotBodies[2]) {
		t.Fatalf("fully pinned replays drifted request bodies: count=%d", len(gotBodies))
	}
	if items := env.listProjects(t); len(items) != 1 {
		t.Fatalf("expected exactly 1 attached project (no duplicates), got %+v", items)
	}
	assertInitNoSentinelExec(t, marker)
}

func assertRecoveredAttachedJSON(t *testing.T, label, raw, coordVer, devVer, resVer string) {
	t.Helper()
	rep := decodeInitJSON(t, raw)
	if rep.Status != "attached" || !rep.Applied || rep.Attachment == nil || rep.Readiness == nil || !rep.Readiness.Ready {
		t.Fatalf("[%s] expected attached+ready report, got %+v", label, rep)
	}
	if len(rep.Blockers) != 0 || len(rep.MissingInputs) != 0 {
		t.Fatalf("[%s] recovered attached+ready report must not retain stale blockers/missing_inputs: blockers=%+v missing=%+v", label, rep.Blockers, rep.MissingInputs)
	}
	if rep.Team.Coordinator.ProfileName != "coord" || rep.Team.Coordinator.ProfileVersion != coordVer ||
		rep.Team.Developer.ProfileName != "dev" || rep.Team.Developer.ProfileVersion != devVer ||
		rep.Team.ResearchProfile != "codex-native" || rep.Team.ResearchProfileVersion != resVer {
		t.Fatalf("[%s] recovered attached report must reflect authoritative team/research from receipt+readiness: %+v", label, rep.Team)
	}
}
