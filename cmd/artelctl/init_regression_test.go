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
	"github.com/lllypuk/artel/internal/domain"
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
	assertInitPinnedReplayAcrossProjectReviewModeChange(t, true)
	assertInitPinnedReplayAcrossProjectReviewModeChange(t, false)
	assertInitPinnedReplayAcrossResearchProbeFailure(t)
	assertInitFullyPinnedReplayAcrossEmptyCatalogAndProjectsListFailure(t)
}

func assertInitPinnedReplayAcrossProjectReviewModeChange(t *testing.T, explicit bool) {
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
		"--request-id", reqKey,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if explicit {
		attachArgs = append(attachArgs, "--review-mode", "revmux", "--review", "revmux-std")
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

func TestInitNonGitExplicitRootBlocksHostileBinariesAndDestinations(t *testing.T) {
	assertInitNonGitRootRejectsHostileToolsAndDestinations(t)
	assertInitColdStartFromHomeStillWorks(t)
}

func assertInitNonGitRootRejectsHostileToolsAndDestinations(t *testing.T) {
	t.Helper()
	fx := newInitOfflineFixture(t, nil)
	base := canonicalProjectTempDir(t)
	extArtelDir := filepath.Join(base, "ext-artel")
	nonGitDir := filepath.Join(base, "non-git-target")
	nonGitBin := filepath.Join(nonGitDir, "bin")
	for _, d := range []string{extArtelDir, nonGitBin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	extArtelctl := writeProjectSentinel(t, extArtelDir, "artelctl", fx.marker)
	extAgy := writeProjectSentinel(t, fx.binDir, "agy", fx.marker)
	_ = extAgy
	hostileArteld := writeProjectSentinel(t, nonGitBin, "arteld", fx.marker)
	hostileArtelctl := writeProjectSentinel(t, nonGitBin, "artelctl", fx.marker)
	hostileAgy := writeProjectSentinel(t, nonGitBin, "agy", fx.marker)
	hostileRevmux := writeProjectSentinel(t, nonGitBin, "revmux", fx.marker)
	t.Setenv("PATH", nonGitBin+string(os.PathListSeparator)+fx.binDir)

	// 1. Explicit non-Git --root blocks hostile arteld/agy/revmux on PATH (no sibling arteld next to extArtelctl).
	prev, _ := runInitWithArgsJSON(t, 0, "--json", "--root", nonGitDir, "--artelctl", extArtelctl)
	if prev.Installation.ArteldOK || prev.Installation.ArteldPath != "" {
		t.Fatalf("explicit non-Git --root must reject PATH arteld %s: inst=%+v", hostileArteld, prev.Installation)
	}
	if prev.Dependencies.RevmuxInstalled || prev.Dependencies.RevmuxPath != "" {
		t.Fatalf("explicit non-Git --root must reject PATH revmux %s: deps=%+v", hostileRevmux, prev.Dependencies)
	}
	if agy := findInitAgent(prev.Agents, "agy"); agy == nil || agy.AdapterPath == hostileAgy || agy.ACPReady {
		t.Fatalf("explicit non-Git --root must reject first-match PATH agy %s: %+v", hostileAgy, agy)
	}
	if next := strings.Join(prev.NextSteps, "\n"); strings.Contains(next, hostileArteld) || strings.Contains(next, "arteld --data-dir") {
		t.Fatalf("non-Git --root preview next_steps must not recommend hostile or bare arteld:\n%s", next)
	}

	// 2. Explicit --arteld / --artelctl inside non-Git --root block preview and --apply with zero writes.
	for _, override := range [][]string{
		{"--artelctl", extArtelctl, "--arteld", hostileArteld},
		{"--artelctl", hostileArtelctl, "--arteld", fx.arteld},
	} {
		args := append([]string{
			"--root", nonGitDir, "--coordinator", "agy", "--developer", "agy",
			"--coordinator-model", "m1", "--developer-model", "m1",
		}, override...)
		p, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, args...)...)
		if len(p.Blockers) == 0 {
			t.Fatalf("override %v inside non-Git --root must block preview: %+v", override, p)
		}
		_, _ = runInitCLI(t, 1, append([]string{"--apply"}, args...)...)
		assertPathsAbsent(t, fx.acpCfgPath)
	}

	// 3. Private destinations inside explicit non-Git --root block preview and --apply with zero writes.
	assertInitNonGitDestinationsAndSymlinkBlocked(t, fx, base, nonGitDir, extArtelctl)

	// 5. External tools and external private destinations on explicit non-Git --root still prepare cleanly.
	appliedOK, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json", "--root", nonGitDir,
		"--artelctl", extArtelctl, "--arteld", fx.arteld,
		"--agy-bin", filepath.Join(fx.binDir, "agy"),
		"--coordinator", "agy", "--developer", "agy",
		"--coordinator-model", "m1", "--developer-model", "m1",
	)
	if appliedOK.Status != "prepared" || appliedOK.Prepared == nil || !appliedOK.Prepared.ConfigValid {
		t.Fatalf("external tools/destinations on explicit non-Git --root must prepare cleanly: %+v", appliedOK)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func assertInitNonGitDestinationsAndSymlinkBlocked(t *testing.T, fx initTestFixture, base, nonGitDir, extArtelctl string) {
	t.Helper()
	for _, dest := range [][]string{
		{"--acp-config", filepath.Join(nonGitDir, "acp.json")},
		{"--profiles-dir", filepath.Join(nonGitDir, "profiles")},
		{"--data-dir", filepath.Join(nonGitDir, "data")},
		{"--token-file", filepath.Join(nonGitDir, "owner.token")},
	} {
		args := append([]string{
			"--root", nonGitDir, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
			"--agy-bin", filepath.Join(fx.binDir, "agy"),
			"--coordinator", "agy", "--developer", "agy",
			"--coordinator-model", "m1", "--developer-model", "m1",
		}, dest...)
		p, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, args...)...)
		if !hasInitIssueCode(p.Blockers, "offline_destination_invalid") {
			t.Fatalf("destination %v inside non-Git --root must block with offline_destination_invalid: %+v", dest, p.Blockers)
		}
		_, _ = runInitCLI(t, 1, append([]string{"--apply"}, args...)...)
	}
	assertPathsAbsent(t, filepath.Join(nonGitDir, "acp.json"), filepath.Join(nonGitDir, "profiles"), fx.acpCfgPath)

	// 4. Symlinked --root pointing to nonGitDir and implicit cwd inside nonGitDir also reject hostileArteld.
	linkNonGit := filepath.Join(base, "link-non-git")
	if err := os.Symlink(nonGitDir, linkNonGit); err != nil {
		t.Fatal(err)
	}
	prevLink, _ := runInitWithArgsJSON(t, 0, "--json", "--root", linkNonGit, "--artelctl", extArtelctl)
	if prevLink.Installation.ArteldOK || prevLink.Installation.ArteldPath != "" {
		t.Fatalf("symlinked non-Git --root must reject hostile arteld: %+v", prevLink.Installation)
	}
	t.Chdir(nonGitDir)
	prevCWD, _ := runInitWithArgsJSON(t, 0, "--json", "--artelctl", extArtelctl)
	if prevCWD.Installation.ArteldOK || prevCWD.Installation.ArteldPath != "" {
		t.Fatalf("implicit cwd inside non-Git dir must reject hostile arteld: %+v", prevCWD.Installation)
	}
	for _, flag := range []string{"--data-dir", "--token-file"} {
		dest := filepath.Join(nonGitDir, "private", "dest")
		cfg := filepath.Join(nonGitDir, "config", "acp.json")
		args := []string{"--json", "--artelctl", extArtelctl, flag, dest, "--acp-config", cfg,
			"--agy-bin", filepath.Join(fx.binDir, "agy"), "--coordinator", "agy", "--developer", "agy",
			"--coordinator-model", "m1", "--developer-model", "m1"}
		rep, _ := runInitWithArgsJSON(t, 0, args...)
		if rep.Installation.ArteldOK || rep.Installation.ArteldPath != "" || len(rep.Blockers) == 0 {
			t.Fatalf("nested %s must not admit workspace binaries or private destinations: %+v", flag, rep.Installation)
		}
		runInitCLI(t, 1, append(args, "--apply")...)
		assertPathsAbsent(t, dest, cfg)
	}
}

func assertInitColdStartFromHomeStillWorks(t *testing.T) {
	t.Helper()
	base := canonicalProjectTempDir(t)
	home := filepath.Join(base, "home")
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	marker := filepath.Join(base, "home-sentinel.log")
	artelctlBin := writeProjectSentinel(t, localBin, "artelctl", marker)
	arteldBin := writeProjectSentinel(t, localBin, "arteld", marker)
	writeProjectSentinel(t, localBin, "agy", marker)
	t.Setenv("PATH", localBin+string(os.PathListSeparator)+local.TrustedSystemPATH)
	t.Chdir(home)

	applied, _ := runInitWithArgsJSON(t, 0,
		"--apply", "--json",
		"--artelctl", artelctlBin, "--arteld", arteldBin,
		"--coordinator", "agy", "--developer", "agy",
		"--coordinator-model", "m1", "--developer-model", "m1",
	)
	if applied.Status != "prepared" || applied.Prepared == nil || !applied.Prepared.ConfigValid || applied.Prepared.ManualStartShell == "" {
		t.Fatalf("clean cold start from cwd==$HOME without --root must succeed: %+v", applied)
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitOfflineCatalogUnselectedProfileOverlapRejected(t *testing.T) {
	fx := newInitOfflineFixture(t, []string{"agy"})
	base := canonicalProjectTempDir(t)
	sepGitDir := filepath.Join(base, "unselected-sep-git")
	mainRepo := filepath.Join(base, "unselected-main")
	if err := os.MkdirAll(mainRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "init", "--separate-git-dir="+sepGitDir, "-q")
	runCLIGit(t, mainRepo, "-c", "user.name=Artel Test", "-c", "user.email=test@artel.local", "commit", "--allow-empty", "-q", "-m", "root")
	linkedWT := filepath.Join(base, "unselected-linked-wt")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-unsel", linkedWT, "HEAD")

	// Also add a normal managed worktree under <data-dir>.worktrees/<request-id> to prove no false positive when catalog is clean.
	wtParent := filepath.Clean(fx.dataDir) + ".worktrees"
	managedWT := filepath.Join(wtParent, uuid.NewV4().String())
	if err := os.MkdirAll(wtParent, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "req-managed", managedWT, "HEAD")

	agyBin := filepath.Join(fx.binDir, "agy")
	goodCoordHome := filepath.Join(fx.profiles, "good-coord-home")
	goodDevHome := filepath.Join(fx.profiles, "good-dev-home")
	for _, d := range []string{filepath.Dir(fx.acpCfgPath), goodCoordHome, goodDevHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	writeCatalogWithExtra := func(extraHome string, inStaticProj bool) []byte {
		if err := os.MkdirAll(extraHome, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := acp.Config{
			Artelctl:           fx.artelctl,
			TurnTimeoutSeconds: 120,
			Profiles: map[string]acp.Profile{
				"good-coord": {Command: []string{agyBin}, Home: goodCoordHome, Model: "m1"},
				"good-dev":   {Command: []string{agyBin}, Home: goodDevHome, Model: "m1"},
			},
		}
		if inStaticProj {
			cfg.Projects = map[string]acp.Project{
				uuid.NewV4().String(): {
					Coordinator: acp.Profile{Command: []string{agyBin}, Home: extraHome, Model: "m1"},
					Developer:   acp.Profile{Command: []string{agyBin}, Home: goodDevHome, Model: "m1"},
				},
			}
		} else {
			cfg.Profiles["unselected-bad"] = acp.Profile{Command: []string{agyBin}, Home: extraHome, Model: "m1"}
		}
		raw, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		raw = append(raw, '\n')
		if err := local.WritePrivateFile(fx.acpCfgPath, raw, true); err != nil {
			t.Fatal(err)
		}
		return raw
	}

	selectHealthyArgs := []string{
		"--root", mainRepo, "--artelctl", fx.artelctl, "--arteld", fx.arteld,
		"--data-dir", fx.dataDir, "--token-file", fx.tokenPath,
		"--coordinator", "good-coord", "--developer", "good-dev",
	}

	for _, tc := range []struct {
		label        string
		badHome      string
		inStaticProj bool
	}{
		{"unselected-profile-in-main-repo", filepath.Join(mainRepo, "bad-home"), false},
		{"unselected-profile-in-linked-wt", filepath.Join(linkedWT, "bad-home"), false},
		{"unselected-profile-in-sep-git", filepath.Join(sepGitDir, "bad-home"), false},
		{"unselected-profile-in-daemon-data", filepath.Join(fx.dataDir, "bad-home"), false},
		{"unselected-static-project-in-linked-wt", filepath.Join(linkedWT, "static-home"), true},
	} {
		beforeBytes := writeCatalogWithExtra(tc.badHome, tc.inStaticProj)
		prev, _ := runInitWithArgsJSON(t, 0, append([]string{"--json"}, selectHealthyArgs...)...)
		if !hasInitIssueCode(prev.Blockers, "workspace_path_overlap") || strings.Contains(strings.Join(prev.NextSteps, "\n"), "--apply") {
			t.Fatalf("[%s] preview must block with workspace_path_overlap without --apply hint: blockers=%+v next=%+v", tc.label, prev.Blockers, prev.NextSteps)
		}
		_, errApply := runInitCLI(t, 1, append([]string{"--apply"}, selectHealthyArgs...)...)
		if errApply == "" {
			t.Fatalf("[%s] locked --apply must reject overlapping unselected catalog entry", tc.label)
		}
		assertOfflineConfigIntact(t, fx.acpCfgPath, beforeBytes)
	}

	// Verify locked-apply guard catches an overlapping unselected profile even if injected after preview (TOCTOU).
	toctouEnv := &initEnvironment{
		paths:             local.Paths{DataDir: fx.dataDir, TokenFile: fx.tokenPath},
		installation:      initInstallationInfo{ACPConfigPath: fx.acpCfgPath},
		repoBoundaryRoots: []string{mainRepo, linkedWT, sepGitDir},
		launchBlocked:     []string{mainRepo, linkedWT, sepGitDir},
	}
	toctouCfg := acp.Config{
		Artelctl: fx.artelctl,
		Profiles: map[string]acp.Profile{
			"good-coord":     {Command: []string{agyBin}, Home: goodCoordHome, Model: "m1"},
			"good-dev":       {Command: []string{agyBin}, Home: goodDevHome, Model: "m1"},
			"toctou-overlap": {Command: []string{agyBin}, Home: filepath.Join(linkedWT, "toctou-home"), Model: "m1"},
		},
	}
	if err := verifyLockedOfflineCandidate(initCLIOptions{}, toctouEnv, initTeamRecommendation{}, acp.Config{}, toctouCfg, nil); err == nil {
		t.Fatalf("verifyLockedOfflineCandidate must reject overlapping unselected profile under lock")
	}

	// Removing the overlapping unselected profile restores clean preview and --apply despite managedWT.
	cleanHome := filepath.Join(fx.profiles, "clean-third-home")
	writeCatalogWithExtra(cleanHome, false)
	okApplied, _ := runInitWithArgsJSON(t, 0, append([]string{"--apply", "--json"}, selectHealthyArgs...)...)
	if okApplied.Status != "prepared" || len(okApplied.Blockers) != 0 {
		t.Fatalf("clean catalog with managed .worktrees checkout must prepare cleanly: %+v", okApplied)
	}
	assertInitNoSentinelExec(t, fx.marker)
}

func extractCLIPrintedRequestID(t *testing.T, errText string) string {
	t.Helper()
	const prefix = "--request-id "
	idx := strings.LastIndex(errText, prefix)
	if idx < 0 {
		t.Fatalf("stderr did not contain retry --request-id hint: %q", errText)
	}
	rest := strings.TrimSpace(errText[idx+len(prefix):])
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		t.Fatalf("empty --request-id in stderr: %q", errText)
	}
	return strings.TrimRight(fields[0], ").,;")
}

func TestInitUnboundProjectRevmuxSingleReviewProfileUnifiedPayload(t *testing.T) {
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)

	// 1. First attach WITH explicit --request-id omitting --review-mode and --review on unbound revmux project:
	//    must inherit project review_mode=revmux and auto-select the single catalog review profile (no 409).
	repo1, head1 := newTempGitRepo(t, base, "unbound-revmux-explicit-id")
	proj1 := env.registerProject(t, "--name", "Unbound Revmux 1", "--root", repo1, "--review-mode", "revmux")
	raw1, err1 := runInitCLI(t, 0,
		"--apply", "--approve-attach", "--json",
		"--project", proj1.ID, "--root", repo1, "--expected-head", head1,
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if err1 != "" {
		t.Fatalf("explicit --request-id on unbound revmux project failed: %q", err1)
	}
	rep1 := decodeInitJSON(t, raw1)
	if rep1.Status != "attached" || rep1.Attachment == nil || rep1.Attachment.Binding.Review == nil ||
		rep1.Attachment.Binding.Review.Name != "revmux-std" || rep1.Team.ReviewProfile != "revmux-std" {
		t.Fatalf("expected auto-selected revmux-std review profile, got %+v", rep1)
	}

	// 2. First attach WITHOUT --request-id (CLI generates UUID) + dropped response + replay with CLI-printed --request-id:
	//    BOTH POST bodies must be byte-identical, recover stored receipt cleanly, and keep 1 project.
	repo2, head2 := newTempGitRepo(t, base, "unbound-revmux-cli-uuid")
	proj2 := env.registerProject(t, "--name", "Unbound Revmux 2", "--root", repo2, "--review-mode", "revmux")
	proxy := newDropFirstAnyAttachProxy(t, env)
	baseArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", proj2.ID, "--expected-head", head2,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	_, errDrop := runInitCLI(t, 1, baseArgs...)
	cliKey := extractCLIPrintedRequestID(t, errDrop)
	rawReplay, errReplay := runInitCLI(t, 0, append(slices.Clone(baseArgs), "--request-id", cliKey)...)
	if errReplay != "" {
		t.Fatalf("replay with CLI-generated --request-id %s failed: %q", cliKey, errReplay)
	}
	rep2 := decodeInitJSON(t, rawReplay)
	if rep2.Status != "attached" || rep2.Attachment == nil || rep2.Attachment.Project.ID != proj2.ID ||
		rep2.Attachment.Binding.Review == nil || rep2.Attachment.Binding.Review.Name != "revmux-std" {
		t.Fatalf("unexpected unbound revmux replay result: %+v", rep2)
	}
	bodies := proxy.recordedBodies()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("unbound revmux first POST vs CLI-UUID replay drifted:\nfirst:  %s\nsecond: %s", bodies[0], bodies[1])
	}
	if !strings.Contains(string(bodies[0]), `"revmux-std"`) || strings.Contains(string(bodies[0]), `"root_path"`) {
		t.Fatalf("expected review profile revmux-std and omitted root_path in payload, got %s", bodies[0])
	}
	assertInitNoSentinelExec(t, marker)
}

type dropAnyAttachProxy struct {
	url            string
	mu             sync.Mutex
	dropped        int
	bodies         [][]byte
	failProjectLst bool
}

func (p *dropAnyAttachProxy) setFailProjectsList(v bool) {
	p.mu.Lock()
	p.failProjectLst = v
	p.mu.Unlock()
}

func (p *dropAnyAttachProxy) recordedBodies() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]byte, len(p.bodies))
	for i, b := range p.bodies {
		out[i] = slices.Clone(b)
	}
	return out
}

func newDropFirstAnyAttachProxy(t *testing.T, env *projectCLITestEnv) *dropAnyAttachProxy {
	t.Helper()
	st := &dropAnyAttachProxy{}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		failProj := st.failProjectLst
		st.mu.Unlock()
		if failProj && r.Method == http.MethodGet && r.URL.Path == "/v1/projects" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"projects_unavailable"}`))
			return
		}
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
		isAttach := r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach"
		if isAttach {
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
		if isAttach {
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
	}))
	t.Cleanup(srv.Close)
	st.url = srv.URL
	return st
}

func TestInitReplayProjectWithoutRootAndVanishedRootSubdir(t *testing.T) {
	t.Run("project-without-root-foreign-cwd-503", assertInitReplayProjectWithoutRootFromForeignRepoAnd503)
	t.Run("project-without-root-revmux-inheritance-503", assertInitReplayProjectWithoutRootRevmuxInheritanceAnd503)
	t.Run("vanished-subdir-main-and-linked-wt", assertInitReplayVanishedSubdirMainAndLinkedWorktree)
	t.Run("vanished-subdir-fail-closed-guards", assertInitReplayVanishedSubdirFailClosedGuards)
	t.Run("fresh-uuid-nonexistent-subdir-never-substitutes", assertInitFreshUUIDNonexistentSubdirNeverSubstitutesUnboundCheckout)
}

func assertInitReplayProjectWithoutRootFromForeignRepoAnd503(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	repoA, _ := newTempGitRepo(t, base, "proj-no-root-target")
	foreignRepo, _ := newTempGitRepo(t, base, "foreign-cwd-repo")
	t.Chdir(foreignRepo)

	// Test BOTH explicit --request-id AND CLI-generated --request-id (first call without --request-id).
	for _, tc := range []struct {
		name        string
		explicitKey bool
		repoSuffix  string
	}{
		{"explicit-request-id", true, "a"},
		{"cli-generated-request-id", false, "b"},
	} {
		repo := repoA
		if tc.repoSuffix == "b" {
			repo, _ = newTempGitRepo(t, base, "proj-no-root-target-b")
		}
		proj := env.registerProject(t, "--name", "NoRoot "+tc.name, "--root", repo)
		proxy := newDropFirstAnyAttachProxy(t, env)
		args := []string{
			"--apply", "--approve-attach", "--json",
			"--project", proj.ID,
			"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
		}
		var key string
		if tc.explicitKey {
			key = uuid.NewV4().String()
			args = append(args, "--request-id", key)
		}
		_, errDrop := runInitCLI(t, 1, args...)
		if !tc.explicitKey {
			key = extractCLIPrintedRequestID(t, errDrop)
			args = append(args, "--request-id", key)
		} else if !strings.Contains(errDrop, key) {
			t.Fatalf("[%s] expected dropped response hint with key %s, got %q", tc.name, key, errDrop)
		}

		// Now GET /v1/projects fails with HTTP 503 while cwd is STILL foreignRepo!
		proxy.setFailProjectsList(true)
		rawReplay, errReplay := runInitCLI(t, 0, args...)
		if errReplay != "" {
			t.Fatalf("[%s] replay from foreignRepo with GET /v1/projects 503 failed: %q", tc.name, errReplay)
		}
		rep := decodeInitJSON(t, rawReplay)
		if rep.Status != "attached" || !rep.Applied || rep.Attachment == nil ||
			rep.Attachment.Project.ID != proj.ID || rep.Attachment.Project.RootPath != repo ||
			len(rep.Blockers) != 0 {
			t.Fatalf("[%s] unexpected replay result: %+v", tc.name, rep)
		}
		bodies := proxy.recordedBodies()
		if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
			t.Fatalf("[%s] replay payload drifted from foreignRepo+503:\nfirst:  %s\nsecond: %s", tc.name, bodies[0], bodies[1])
		}
		if strings.Contains(string(bodies[0]), `"root_path"`) || strings.Contains(string(bodies[0]), foreignRepo) {
			t.Fatalf("[%s] --project without --root must omit root_path and ignore foreign cwd: %s", tc.name, bodies[0])
		}
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitReplayVanishedSubdirMainAndLinkedWorktree(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	mainRepo, mainHead := newTempGitRepo(t, base, "vanished-main")
	linkedWT := filepath.Join(base, "vanished-linked-wt")
	runCLIGit(t, mainRepo, "worktree", "add", "-q", "-b", "wt-vanish", linkedWT, "HEAD")
	commonDir := filepath.Join(mainRepo, ".git")

	// Only the CLI sees the hostile PATH. Fixture setup and daemon-side
	// activation share this test process and must use the normal Git.
	hostileGitDir := filepath.Join(mainRepo, "bin")
	writeProjectSentinel(t, hostileGitDir, "git", marker)
	for _, tc := range []struct {
		label      string
		checkout   string
		pinAll     bool
		advanceGit bool
	}{
		{"main-repo-full-pins-head-moved", mainRepo, true, true},
		{"linked-worktree-only-expected-head", linkedWT, false, false},
	} {
		archived := env.registerProject(t, "--name", "Archived "+tc.label, "--root", tc.checkout)
		if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPatch, "/v1/projects/"+archived.ID, uuid.NewV4().String(), projectDefaultClientTimeout, map[string]any{
			"archived": true, "expected_version": archived.Version,
		}, new(map[string]any)); err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(tc.checkout, "nested", "vanish-me")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		reqKey := uuid.NewV4().String()
		proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
		args := []string{
			"--apply", "--approve-attach", "--json",
			"--name", "Vanished " + tc.label, "--root", subDir,
			"--expected-head", mainHead,
			"--request-id", reqKey,
			"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
		}
		if tc.pinAll {
			args = append(args, "--expected-repo-common-dir", commonDir, "--expected-object-format", "sha1")
		}
		if _, errDrop := runInitCLI(t, 1, args...); !strings.Contains(errDrop, reqKey) {
			t.Fatalf("[%s] expected dropped response with key %s, got %q", tc.label, reqKey, errDrop)
		}

		// Delete nested/vanish-me after commit (and optionally advance HEAD).
		if err := os.RemoveAll(filepath.Join(tc.checkout, "nested")); err != nil {
			t.Fatal(err)
		}
		if tc.advanceGit {
			_ = commitNewFileForInitTest(t, tc.checkout, "post-commit.txt", "after\n")
		}

		t.Run(tc.label, func(t *testing.T) {
			assertInitRecoveryIgnoresHostileGit(t, args, hostileGitDir, tc.checkout, commonDir, marker)
		})
		before := len(env.listProjects(t))
		_, freshErr := runInitCLI(t, 1, "--apply", "--approve-attach", "--json",
			"--root", subDir, "--request-id", uuid.NewV4().String(),
			"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir)
		if freshErr == "" || len(env.listProjects(t)) != before {
			t.Fatalf("new key must not attach a missing directory: %s", freshErr)
		}
		rawReplay, errReplay := runInitCLI(t, 0, args...)
		if errReplay != "" {
			t.Fatalf("[%s] replay after subdir vanished failed: %q", tc.label, errReplay)
		}
		rep := decodeInitJSON(t, rawReplay)
		if rep.Status != "attached" || rep.Attachment == nil || rep.Attachment.Project.RootPath != tc.checkout {
			t.Fatalf("[%s] unexpected vanished-subdir replay result: %+v", tc.label, rep)
		}
		_, bodies := proxy.snapshot()
		if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
			t.Fatalf("[%s] vanished-subdir replay drifted payload:\nfirst:  %s\nsecond: %s", tc.label, bodies[0], bodies[1])
		}
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitReplayVanishedSubdirFailClosedGuards(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)

	// 1. Deleted nested repo inside unrelated outer repo: with --expected-repo-common-dir,
	//    NEVER substitute outer repo on fresh UUID, and STILL recover stored receipt on original UUID.
	outerRepo, _ := newTempGitRepo(t, base, "outer-repo")
	innerRepo, innerHead := newTempGitRepo(t, outerRepo, "inner-repo")
	innerCommon := filepath.Join(innerRepo, ".git")
	// The digits 409 in an ID are unrelated to the daemon response status.
	const reqKey = "bc2ee409-a925-4121-86b0-ffe702214867"
	proxy := newDropFirstAttachResponseProxy(t, env, reqKey)
	innerArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--name", "Inner Repo", "--root", innerRepo,
		"--expected-head", innerHead,
		"--expected-repo-common-dir", innerCommon,
		"--expected-object-format", "sha1",
		"--request-id", reqKey,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errDrop := runInitCLI(t, 1, innerArgs...); !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected dropped inner attach, got %q", errDrop)
	}
	parkedInner := filepath.Join(base, "parked-inner-repo")
	if err := os.Rename(innerRepo, parkedInner); err != nil {
		t.Fatal(err)
	}
	// While innerRepo is absent, original UUID sends byte-identical RootPath=innerRepo (never substituting outerRepo),
	// so daemon matches the stored receipt and returns retryable 503 (never 409 payload mismatch).
	_, errAbsentReplay := runInitCLI(t, 1, innerArgs...)
	proxy.mu.Lock()
	statuses := slices.Clone(proxy.statuses)
	proxy.mu.Unlock()
	if !strings.Contains(errAbsentReplay, reqKey) || !slices.Equal(statuses, []int{http.StatusCreated, http.StatusServiceUnavailable}) {
		t.Fatalf("expected committed attachment and retryable replay, got %v: %q", statuses, errAbsentReplay)
	}
	_, innerBodies := proxy.snapshot()
	if len(innerBodies) != 2 || !bytes.Equal(innerBodies[0], innerBodies[1]) {
		t.Fatalf("absent inner-repo replay drifted payload:\nfirst:  %s\nsecond: %s", innerBodies[0], innerBodies[1])
	}
	// Fresh UUID targeting missing innerRepo must NEVER substitute or attach outerRepo.
	_, errFreshInner := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "Inner Fresh", "--root", innerRepo,
		"--expected-head", innerHead,
		"--expected-repo-common-dir", innerCommon,
		"--expected-object-format", "sha1",
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errFreshInner == "" || len(env.listProjects(t)) != 1 {
		t.Fatalf("fresh UUID on absent inner repo must fail without attaching outerRepo: err=%q items=%+v", errFreshInner, env.listProjects(t))
	}
	// Restoring innerRepo lets the exact original UUID recover the stored receipt cleanly.
	if err := os.Rename(parkedInner, innerRepo); err != nil {
		t.Fatal(err)
	}
	rawInnerReplay, errInnerReplay := runInitCLI(t, 0, innerArgs...)
	if errInnerReplay != "" {
		t.Fatalf("unexpected stderr on restored inner-repo replay: %q", errInnerReplay)
	}
	if rep := decodeInitJSON(t, rawInnerReplay); rep.Attachment == nil || rep.Attachment.Project.RootPath != innerRepo {
		t.Fatalf("restored inner-repo replay must return innerRepo receipt: %+v", rep)
	}

	// 2. Symlink or regular-file replacement along missing subdir prefix fails closed.
	otherRepo, _ := newTempGitRepo(t, base, "other-repo")
	symParent := filepath.Join(outerRepo, "sym-parent")
	if err := os.Symlink(otherRepo, symParent); err != nil {
		t.Fatal(err)
	}
	_, errSym := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "Sym Fail", "--root", filepath.Join(symParent, "missing-leaf"),
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if !strings.Contains(errSym, "symlinks") {
		t.Fatalf("symlinked missing subdir ancestor must fail closed, got %q", errSym)
	}
	fileAncestor := filepath.Join(outerRepo, "file-ancestor")
	if err := os.WriteFile(fileAncestor, []byte("not-a-dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errFileAnc := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "File Ancestor Fail", "--root", filepath.Join(fileAncestor, "missing-leaf"),
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errFileAnc == "" || len(env.listProjects(t)) != 1 {
		t.Fatalf("regular-file ancestor must fail closed with zero new projects: err=%q items=%+v", errFileAnc, env.listProjects(t))
	}
	assertInitNoSentinelExec(t, marker)
}

func assertInitReplayProjectWithoutRootRevmuxInheritanceAnd503(t *testing.T) {
	t.Helper()
	env, _, marker, cfg := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)
	foreignRepo, _ := newTempGitRepo(t, base, "foreign-revmux-cwd")
	t.Chdir(foreignRepo)

	// 1. Both explicit --request-id and CLI-generated UUID on unbound revmux project without --root/--review-mode/--review:
	//    replay under GET /v1/projects HTTP 503 must inherit revmux via verified project readiness and send byte-identical POST.
	for _, tc := range []struct {
		name        string
		explicitKey bool
	}{
		{"revmux-explicit-uuid-503", true},
		{"revmux-cli-uuid-503", false},
	} {
		assertRevmuxInheritanceReplayUnder503(t, env, base, foreignRepo, tc.name, tc.explicitKey)
	}

	// 2. Explicitly pinned selectors (--review-mode + --review + --review-version) under GET /v1/projects 503
	//    must NOT perform any pre-POST GET /v1/projects/{id}/readiness and must preserve explicit selectors unchanged.
	assertRevmuxExplicitSelectorsNoPrePostReadinessUnder503(t, env, base, cfg)
	assertInitNoSentinelExec(t, marker)
}

func assertRevmuxInheritanceReplayUnder503(t *testing.T, env *projectCLITestEnv, base, foreignRepo, name string, explicitKey bool) {
	t.Helper()
	repo, _ := newTempGitRepo(t, base, "revmux-no-root-"+name)
	proj := env.registerProject(t, "--name", "Revmux503 "+name, "--root", repo, "--review-mode", "revmux")
	proxy := newDropFirstAnyAttachProxy(t, env)
	args := []string{
		"--apply", "--approve-attach", "--json",
		"--project", proj.ID,
		"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	var key string
	if explicitKey {
		key = uuid.NewV4().String()
		args = append(args, "--request-id", key)
	}
	_, errDrop := runInitCLI(t, 1, args...)
	if !explicitKey {
		key = extractCLIPrintedRequestID(t, errDrop)
		args = append(args, "--request-id", key)
	} else if !strings.Contains(errDrop, key) {
		t.Fatalf("[%s] expected dropped response hint with key %s, got %q", name, key, errDrop)
	}

	proxy.setFailProjectsList(true)
	rawReplay, errReplay := runInitCLI(t, 0, args...)
	if errReplay != "" {
		t.Fatalf("[%s] revmux replay under GET /v1/projects 503 failed: %q", name, errReplay)
	}
	rep := decodeInitJSON(t, rawReplay)
	if rep.Status != "attached" || !rep.Applied || rep.Attachment == nil ||
		rep.Attachment.Project.ID != proj.ID || rep.Attachment.Project.RootPath != repo ||
		rep.Attachment.Binding.Review == nil || rep.Attachment.Binding.Review.Name != "revmux-std" ||
		rep.Team.ReviewProfile != "revmux-std" || len(rep.Blockers) != 0 {
		t.Fatalf("[%s] unexpected revmux replay result: %+v", name, rep)
	}
	bodies := proxy.recordedBodies()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("[%s] revmux replay payload drifted under 503:\nfirst:  %s\nsecond: %s", name, bodies[0], bodies[1])
	}
	if !strings.Contains(string(bodies[0]), `"revmux-std"`) || strings.Contains(string(bodies[0]), `"root_path"`) || strings.Contains(string(bodies[0]), foreignRepo) {
		t.Fatalf("[%s] unexpected revmux payload: %s", name, bodies[0])
	}
}

func assertRevmuxExplicitSelectorsNoPrePostReadinessUnder503(t *testing.T, env *projectCLITestEnv, base string, cfg acp.Config) {
	t.Helper()
	repoPinned, _ := newTempGitRepo(t, base, "revmux-explicit-selectors-503")
	projPinned := env.registerProject(t, "--name", "Revmux Pinned Selectors", "--root", repoPinned, "--review-mode", "revmux")
	revVer := cfg.ReviewProfiles["revmux-std"].Version()
	reqKey := uuid.NewV4().String()
	var mu sync.Mutex
	dropped := false
	prePostReadinessCalls := 0
	postSawSecond := false
	pinnedProxy := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isDropped := dropped
		sawSecond := postSawSecond
		mu.Unlock()
		if isDropped && r.Method == http.MethodGet && r.URL.Path == "/v1/projects" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if isDropped && !sawSecond && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/readiness") {
			mu.Lock()
			prePostReadinessCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach" {
			mu.Lock()
			if !dropped {
				dropped = true
				mu.Unlock()
				rec := newDiscardResponseRecorder()
				forwardInitProxy(t, env, rec, r)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			postSawSecond = true
			mu.Unlock()
		}
		forwardInitProxy(t, env, w, r)
	}))
	defer pinnedProxy.Close()

	pinnedArgs := []string{
		"--apply", "--approve-attach", "--json",
		"--project", projPinned.ID,
		"--review-mode", "revmux", "--review", "revmux-std", "--review-version", revVer,
		"--request-id", reqKey,
		"--endpoint", pinnedProxy.URL, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	}
	if _, errDrop := runInitCLI(t, 1, pinnedArgs...); !strings.Contains(errDrop, reqKey) {
		t.Fatalf("expected dropped explicit-selector revmux attach, got %q", errDrop)
	}
	rawPinnedReplay, errPinnedReplay := runInitCLI(t, 0, pinnedArgs...)
	if errPinnedReplay != "" {
		t.Fatalf("explicit-selector revmux replay under 503 failed: %q", errPinnedReplay)
	}
	if rep := decodeInitJSON(t, rawPinnedReplay); rep.Status != "attached" || rep.Attachment == nil || rep.Attachment.Project.ID != projPinned.ID {
		t.Fatalf("unexpected explicit-selector revmux replay: %+v", rep)
	}
	mu.Lock()
	gotPrePostCalls := prePostReadinessCalls
	mu.Unlock()
	if gotPrePostCalls != 0 {
		t.Fatalf("explicitly pinned selectors must not depend on pre-POST readiness lookup, got %d calls", gotPrePostCalls)
	}
}

type discardResponseRecorder struct {
	hdr http.Header
}

func newDiscardResponseRecorder() *discardResponseRecorder {
	return &discardResponseRecorder{hdr: make(http.Header)}
}

func (d *discardResponseRecorder) Header() http.Header         { return d.hdr }
func (d *discardResponseRecorder) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardResponseRecorder) WriteHeader(int)             {}

func assertInitFreshUUIDNonexistentSubdirNeverSubstitutesUnboundCheckout(t *testing.T) {
	t.Helper()
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	base := canonicalProjectTempDir(t)

	// 1. Unregistered external Git repo with nonexistent subdir + fresh UUID without --expected-repo-common-dir:
	//    MUST fail without creating or attaching the parent repository!
	unregRepo, _ := newTempGitRepo(t, base, "unregistered-parent")
	_, errUnreg := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "Should Not Attach Unreg",
		"--root", filepath.Join(unregRepo, "does-not-exist", "nested"),
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errUnreg == "" || len(env.listProjects(t)) != 0 {
		t.Fatalf("fresh UUID on nonexistent subdir of unregistered repo must fail with 0 projects: err=%q items=%+v", errUnreg, env.listProjects(t))
	}

	// 2. Unregistered linked worktree of an ALREADY-ATTACHED main repo with nonexistent subdir + fresh UUID:
	//    MUST fail without creating or attaching the linked worktree!
	boundMain, boundHead := newTempGitRepo(t, base, "bound-main-for-wt")
	runInitCLI(t, 0,
		"--apply", "--approve-attach", "--json",
		"--name", "Bound Main", "--root", boundMain, "--expected-head", boundHead,
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	unregWT := filepath.Join(base, "unregistered-linked-wt")
	runCLIGit(t, boundMain, "worktree", "add", "-q", "-b", "wt-unreg", unregWT, "HEAD")
	_, errUnregWT := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--name", "Should Not Attach Unreg WT",
		"--root", filepath.Join(unregWT, "missing-subdir"),
		"--expected-head", boundHead,
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errUnregWT == "" || len(env.listProjects(t)) != 1 {
		t.Fatalf("fresh UUID on nonexistent subdir of unregistered linked worktree must fail without creating project: err=%q items=%+v", errUnregWT, env.listProjects(t))
	}

	// 3. Registered but UNBOUND project with nonexistent subdir + fresh UUID:
	//    MUST fail and leave the project unbound!
	unboundRepo, _ := newTempGitRepo(t, base, "registered-unbound-parent")
	unboundProj := env.registerProject(t, "--name", "Registered Unbound", "--root", unboundRepo)
	_, errUnbound := runInitCLI(t, 1,
		"--apply", "--approve-attach", "--json",
		"--project", unboundProj.ID,
		"--root", filepath.Join(unboundRepo, "missing-subdir"),
		"--request-id", uuid.NewV4().String(),
		"--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir,
	)
	if errUnbound == "" {
		t.Fatalf("fresh UUID on nonexistent subdir of unbound registered project must fail")
	}
	readinessAfter, _ := env.checkReadiness(t, unboundProj.ID, projectNotReadyExitCode)
	if readinessAfter.Configured.ACPProjectConfigured {
		t.Fatalf("unbound registered project must remain unbound after nonexistent-subdir fresh UUID: %+v", readinessAfter.Configured)
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitProjectOnlyRejectsChangeAfterInspection(t *testing.T) {
	for _, failList := range []bool{false, true} {
		env, _, marker, _ := newProjectAttachCLITestEnv(t)
		base := canonicalProjectTempDir(t)
		repo, head := newTempGitRepo(t, base, "target")
		foreign, _ := newTempGitRepo(t, base, "foreign")
		t.Chdir(foreign)
		proj := env.registerProject(t, "--name", "Target", "--root", repo)
		proxy := newDropFirstAnyAttachProxy(t, env)
		proxy.setFailProjectsList(failList)
		args := []string{"--apply", "--approve-attach", "--json", "--project", proj.ID,
			"--endpoint", proxy.url, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
		if failList {
			args = append(args, "--request-id", uuid.NewV4().String())
		}
		opts, _, msg := parseInitFlags(args, io.Discard)
		if msg != "" {
			t.Fatal(msg)
		}
		probe, err := inspectInitEnvironment(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		commitNewFileForInitTest(t, repo, "move.txt", "move")
		body, _, err := buildNormalizedLiveAttachPayload(opts, probe, nil)
		if err != nil || body.RootPath != "" || body.ExpectedProjectVersion != proj.Version || body.ExpectedHead != head || body.ExpectedRepoCommonDir != filepath.Join(repo, ".git") || body.ExpectedObjectFormat != "sha1" {
			t.Fatalf("inspected identity lost, list unavailable=%v: %+v %v", failList, body, err)
		}
		if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPost, "/v1/projects/attach", uuid.NewV4().String(), projectReadinessClientTimeout, body, new(domain.ProjectAttachmentReceipt)); err == nil || !strings.Contains(formatProjectError(err, "", false), "expected_head") {
			t.Fatalf("changed HEAD should reject initial attachment, got %v", err)
		}
		// Moving registration to a linked checkout with identical Git pins
		// must also reject the pre-move request.
		linked := filepath.Join(base, "linked")
		runCLIGit(t, repo, "worktree", "add", "--detach", linked, head)
		if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPatch, "/v1/projects/"+proj.ID, uuid.NewV4().String(), projectDefaultClientTimeout, map[string]any{
			"root_path": linked, "expected_version": proj.Version,
		}, new(map[string]any)); err != nil {
			t.Fatal(err)
		}
		if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPost, "/v1/projects/attach", uuid.NewV4().String(), projectReadinessClientTimeout, body, new(domain.ProjectAttachmentReceipt)); err == nil || !strings.Contains(formatProjectError(err, "", false), "project version") {
			t.Fatalf("changed registration must reject original request: %v", err)
		}
		assertInitNoSentinelExec(t, marker)
	}
}

func assertInitRecoveryIgnoresHostileGit(t *testing.T, args []string, hostileGitDir, checkout, commonDir, marker string) {
	t.Helper()
	t.Setenv("PATH", hostileGitDir+string(os.PathListSeparator)+local.TrustedSystemPATH)
	opts, _, msg := parseInitFlags(args, io.Discard)
	if msg != "" {
		t.Fatal(msg)
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := lookupInitAttachment(opts, localtest.Daemon(t, opts.endpoint), token)
	if err != nil || saved == nil {
		t.Fatalf("no committed receipt for retry: %v", err)
	}
	ws, err := resolveLiveAttachWorkspace(opts, &initEnvironment{}, saved)
	if err != nil || ws.rootPath != checkout || ws.repoCommonDir != commonDir || ws.objectFormat != "sha1" {
		t.Fatalf("wrong saved checkout under hostile PATH: %+v %v", ws, err)
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitProjectRootRejectsChangedReviewPolicy(t *testing.T) {
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "target")
	proj := env.registerProject(t, "--name", "Target", "--root", repo, "--review-mode", "revmux")
	opts, _, msg := parseInitFlags([]string{"--apply", "--approve-attach", "--project", proj.ID,
		"--root", repo, "--request-id", uuid.NewV4().String(), "--endpoint", env.endpoint,
		"--token-file", env.tokenPath, "--data-dir", env.dataDir}, io.Discard)
	if msg != "" {
		t.Fatal(msg)
	}
	probe, err := inspectInitEnvironment(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	report := buildInitReport(opts, probe)
	if _, err := doProjectRequest(env.endpoint, env.token, http.MethodPatch, "/v1/projects/"+proj.ID, uuid.NewV4().String(), projectDefaultClientTimeout, map[string]any{
		"review_mode": "coordinator", "expected_version": proj.Version,
	}, new(map[string]any)); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := applyInitLiveDaemon(opts, probe, report, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "project version") {
		t.Fatalf("changed review policy must stop attachment: code=%d %s", code, stderr.String())
	}
	res, _ := env.checkReadiness(t, proj.ID, projectNotReadyExitCode)
	if res.Configured.ACPProjectConfigured {
		t.Fatal("changed project was attached")
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitRecoveryCannotCreateInReplacementDatabase(t *testing.T) {
	first, drop, marker, _ := newProjectAttachCLITestEnv(t)
	second, _, otherMarker, _ := newProjectAttachCLITestEnv(t)
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "target")
	key := uuid.NewV4().String()
	drop.Store(&key)
	args := []string{"--apply", "--approve-attach", "--json", "--root", repo, "--request-id", key, "--data-dir", first.dataDir}
	original := append(slices.Clone(args), "--endpoint", first.endpoint, "--token-file", first.tokenPath)
	if _, msg := runInitCLI(t, 1, original...); !strings.Contains(msg, "--replay-only") || !strings.Contains(msg, key) {
		t.Fatalf("lost response must suggest receipt-only recovery: %s", msg)
	}
	if len(first.listProjects(t)) != 1 {
		t.Fatal("original attach did not commit")
	}
	replacement := append(slices.Clone(args), "--endpoint", second.endpoint, "--token-file", second.tokenPath, "--replay-only")
	if _, msg := runInitCLI(t, 1, replacement...); !strings.Contains(msg, "no verified attachment receipt") || len(second.listProjects(t)) != 0 {
		t.Fatalf("recovery in replacement database must not create: %s", msg)
	}
	raw, _ := runInitCLI(t, 0, append(original, "--replay-only")...)
	if rep := decodeInitJSON(t, raw); rep.Attachment == nil || rep.Attachment.Project.ID != first.listProjects(t)[0].ID {
		t.Fatalf("original receipt not recovered: %+v", rep.Attachment)
	}
	runInitCLI(t, 2, "--replay-only", "--apply", "--approve-attach")
	runInitCLI(t, 2, "--replay-only", "--request-id", key)
	assertInitNoSentinelExec(t, marker)
	assertInitNoSentinelExec(t, otherMarker)
}

func TestInitKeepsVerifiedConnectionThroughAttachment(t *testing.T) {
	env, _, marker, _ := newProjectAttachCLITestEnv(t)
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "pinned")
	other := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("init sent a request to a replacement database")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer other.Close()
	original := discoverDaemon
	t.Cleanup(func() { discoverDaemon = original })
	first, next := localtest.Daemon(t, env.endpoint), localtest.Daemon(t, other.URL)
	discoverDaemon = func(string) (local.DaemonConnection, error) {
		discoverDaemon = func(string) (local.DaemonConnection, error) { return next, nil }
		return first, nil
	}
	raw, _ := runInitCLI(t, 0, "--apply", "--approve-attach", "--json", "--root", repo,
		"--request-id", uuid.NewV4().String(), "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--data-dir", env.dataDir)
	if rep := decodeInitJSON(t, raw); rep.Status != "attached" || rep.Attachment == nil || rep.Attachment.Project.RootPath != repo {
		t.Fatal("attachment was not completed on the verified database")
	}
	assertInitNoSentinelExec(t, marker)
}

func TestInitFreshUUIDRequiresReviewChoice(t *testing.T) {
	env, _, _, _ := newProjectAttachCLITestEnv(t)
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "ambiguous")
	var catalog app.ACPProfileCatalogResponse
	if _, err := doProjectRequest(env.endpoint, env.token, http.MethodGet, "/v1/acp/profiles", "", projectDefaultClientTimeout, nil, &catalog); err != nil {
		t.Fatal(err)
	}
	second := catalog.ReviewProfiles[0]
	second.Name = "other"
	catalog.ReviewProfiles = append(catalog.ReviewProfiles, second)
	proxy := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/acp/profiles" {
			_ = json.NewEncoder(w).Encode(catalog)
			return
		}
		if r.Method == http.MethodPost {
			t.Error("unexpected attach with ambiguous review profile")
		}
		forwardInitProxy(t, env, w, r)
	}))
	defer proxy.Close()
	for _, keyArgs := range [][]string{nil, {"--request-id", uuid.NewV4().String()}} {
		args := []string{"--apply", "--approve-attach", "--root", repo, "--review-mode", "revmux", "--endpoint", proxy.URL, "--token-file", env.tokenPath, "--data-dir", env.dataDir}
		if _, msg := runInitCLI(t, 2, append(args, keyArgs...)...); !strings.Contains(msg, "--review") {
			t.Fatalf("missing review choice: %s", msg)
		}
	}
}
