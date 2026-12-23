package acp

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeLaunchFixtureFile(t *testing.T, path, content string, perm os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G306 -- Temporary synthetic test fixture owned by t.TempDir().
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireSystemEnvBinary(t *testing.T) string {
	t.Helper()
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(envBin)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(resolved) != "env" {
		t.Skipf("host env binary resolves to %s", resolved)
	}
	return envBin
}

func assertLaunchError(t *testing.T, err error, wantCode string, forbidden ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected LaunchError %q, got nil", wantCode)
	}
	var lerr *LaunchError
	if !errors.As(err, &lerr) {
		t.Fatalf("expected *LaunchError %q, got %T (%v)", wantCode, err, err)
	}
	if lerr.Code != wantCode {
		t.Fatalf("LaunchError.Code = %q, want %q (msg=%q)", lerr.Code, wantCode, lerr.Message)
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(lerr.Message, secret) {
			t.Fatalf("LaunchError message leaked %q: %q", secret, lerr.Message)
		}
	}
}

// TestLaunchReproducesCommandZeroBlindSpot demonstrates why checking only
// command[0] misses a missing Node script or missing CODEX_PATH CLI while
// verifyLaunch catches both before spawning any process.
func TestLaunchReproducesCommandZeroBlindSpot(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	root := t.TempDir()
	fakeNode := writeLaunchFixtureFile(t, filepath.Join(root, "bin", "node"), "synthetic-node-binary", 0o700)
	missingScript := filepath.Join(root, "missing-adapter.mjs")
	missingCodex := filepath.Join(root, "missing-codex-cli")
	validAdapter := writeLaunchFixtureFile(t, filepath.Join(root, "bin", "codex-acp"), "synthetic-adapter-binary", 0o700)

	cases := []struct {
		name     string
		command  []string
		wantCode string
	}{
		{
			name:     "node_present_but_script_missing",
			command:  []string{fakeNode, missingScript, "--flag"},
			wantCode: "launch_script_not_found",
		},
		{
			name:     "env_present_but_codex_path_missing",
			command:  []string{envBin, "CODEX_PATH=" + missingCodex, validAdapter},
			wantCode: "launch_codex_path_not_found",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A naive command[0]-only check passes because command[0] exists and is executable.
			if _, err := verifyRegularFile(tc.command[0], true, "executable"); err != nil {
				t.Fatalf("expected command[0]-only check to pass on %q, got %v", tc.command[0], err)
			}
			_, err := verifyLaunch(tc.command, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
			assertLaunchError(t, err, tc.wantCode, root, missingScript, missingCodex, "--flag")
		})
	}
}

func TestVerifyRoleLaunchWithBlockedPathsRejectsInRepoSymlinksAndAllowsExternal(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	extDir := filepath.Join(base, "external-tools")
	repoRoot := filepath.Join(base, "attached-repo")
	repoCommonDir := filepath.Join(base, "shared-git-common")
	for _, dir := range []string{extDir, repoRoot, repoCommonDir, filepath.Join(repoRoot, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	fakeNode := writeLaunchFixtureFile(t, filepath.Join(extDir, "node"), "synthetic-node-binary", 0o700)
	extScript := writeLaunchFixtureFile(t, filepath.Join(extDir, "adapter.mjs"), "console.log('ok')\n", 0o600)
	extCodex := writeLaunchFixtureFile(t, filepath.Join(extDir, "codex"), "synthetic-codex-binary", 0o700)
	extAdapter := writeLaunchFixtureFile(t, filepath.Join(extDir, "codex-acp"), "synthetic-adapter-binary", 0o700)
	extArtelctl := writeLaunchFixtureFile(t, filepath.Join(extDir, "artelctl"), "synthetic-artelctl-binary", 0o700)

	makeLink := func(linkPath, target string) string {
		t.Helper()
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		return linkPath
	}
	repoNodeScriptLink := makeLink(filepath.Join(repoRoot, "node-link.mjs"), extScript)
	commonNodeScriptLink := makeLink(filepath.Join(repoCommonDir, "common-node-link.mjs"), extScript)
	repoCodexLink := makeLink(filepath.Join(repoRoot, "codex-link"), extCodex)
	repoAdapterLink := makeLink(filepath.Join(repoRoot, "adapter-link"), extAdapter)
	repoArtelctlLink := makeLink(filepath.Join(repoRoot, "artelctl-link"), extArtelctl)
	repoHop := makeLink(filepath.Join(repoRoot, "hop.mjs"), extScript)
	extTwoHopLink := makeLink(filepath.Join(extDir, "two-hop.mjs"), repoHop)

	blocked := []string{repoRoot, repoCommonDir}
	for _, tc := range []struct {
		name     string
		cmd      []string
		artelctl string
	}{
		{"node script symlink inside repoRoot to external file", []string{fakeNode, repoNodeScriptLink}, extArtelctl},
		{"node script symlink inside repoCommonDir to external file", []string{fakeNode, commonNodeScriptLink}, extArtelctl},
		{"CODEX_PATH symlink inside repoRoot to external file", []string{envBin, "CODEX_PATH=" + repoCodexLink, extAdapter}, extArtelctl},
		{"direct executable symlink inside repoRoot to external file", []string{repoAdapterLink}, extArtelctl},
		{"env PATH directory inside repoRoot", []string{envBin, "PATH=" + filepath.Join(repoRoot, "bin") + ":/usr/bin:/bin", extAdapter}, extArtelctl},
		{"two-hop external symlink traversing repoRoot", []string{fakeNode, extTwoHopLink}, extArtelctl},
		{"artelctl symlink inside repoRoot to external file", []string{extAdapter}, repoArtelctlLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := VerifyRoleLaunchWithBlockedPaths(tc.cmd, tc.artelctl, blocked...)
			assertLaunchError(t, err, "launch_path_blocked", base, repoRoot, repoCommonDir, extDir)
		})
	}

	t.Run("bound interpreter script", func(t *testing.T) {
		python := writeLaunchFixtureFile(t, filepath.Join(extDir, "python3.14"), "synthetic-python", 0o700)
		alias := makeLink(filepath.Join(extDir, "alias"), python)
		for _, cmd := range [][]string{{python, repoNodeScriptLink}, {alias, "--", extTwoHopLink}, {envBin, python, "relative.py"}, {python, "-m", "module"}, {python, "-c", "pass"}, {python}} {
			if _, err := VerifyRoleLaunchWithBlockedPaths(cmd, extArtelctl, blocked...); err == nil {
				t.Errorf("accepted ambiguous or repository-controlled script %v", cmd)
			}
		}
		got, err := VerifyRoleLaunchWithBlockedPaths([]string{alias, extScript}, extArtelctl, blocked...)
		if err != nil || len(got.Dependencies) != 2 || got.Dependencies[1].Resolved != extScript {
			t.Errorf("external script missing from launch dependencies: %+v %v", got, err)
		}
	})

	// Normal external commands pass with the exact same blocked roots.
	for _, cmd := range [][]string{
		{fakeNode, extScript},
		{envBin, "CODEX_PATH=" + extCodex, extAdapter},
		{extAdapter},
	} {
		if _, err := VerifyRoleLaunchWithBlockedPaths(cmd, extArtelctl, blocked...); err != nil {
			t.Fatalf("expected normal external command %v to pass, got %v", cmd, err)
		}
	}
}

func assertResolvedLaunch(t *testing.T, got ResolvedLaunch, wantCmd []string, wantExec string, wantDeps []LaunchDependency) {
	t.Helper()
	if !slices.Equal(got.Command, wantCmd) || got.Executable != wantExec {
		t.Fatalf("got command=%v exec=%q, want command=%v exec=%q", got.Command, got.Executable, wantCmd, wantExec)
	}
	if wantDeps != nil && !slices.Equal(got.Dependencies, wantDeps) {
		t.Fatalf("deps = %+v, want %+v", got.Dependencies, wantDeps)
	}
}

func TestParseAndVerifyLaunchPositiveForms(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	customNodeDir := filepath.Join(root, "custom-node")

	directBin := writeLaunchFixtureFile(t, filepath.Join(binDir, "agy"), "synthetic-elf", 0o700)
	directWithEquals := writeLaunchFixtureFile(t, filepath.Join(binDir, "prog=1"), "synthetic-elf", 0o700)
	codexCLI := writeLaunchFixtureFile(t, filepath.Join(binDir, "codex"), "synthetic-codex", 0o700)
	codexACP := writeLaunchFixtureFile(t, filepath.Join(binDir, "codex-acp"), "synthetic-codex-acp", 0o700)
	nodeA := writeLaunchFixtureFile(t, filepath.Join(customNodeDir, "node"), "synthetic-node-a", 0o700)
	scriptMJS := writeLaunchFixtureFile(t, filepath.Join(root, "dist", "adapter.mjs"), "console.log('ok')\n", 0o600)

	// Alias symlink to verify argv[0] preservation separately from canonical Executable.
	directAlias := filepath.Join(root, "agy-alias")
	if err := os.Symlink(directBin, directAlias); err != nil {
		t.Fatal(err)
	}
	resolvedEnv, err := filepath.EvalSymlinks(envBin)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("direct_executable_with_args_and_alias", func(t *testing.T) {
		cmd := []string{directAlias, "acp", "--sandbox", "--disable-telemetry"}
		spec, err := parseLaunch(cmd)
		if err != nil || spec.envWrapper != "" || !slices.Equal(spec.originalCommand, cmd) {
			t.Fatalf("unexpected parseLaunch result: spec=%+v err=%v", spec, err)
		}
		res, err := resolveLaunch(spec, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, directBin, []LaunchDependency{
			{Role: launchRoleExecutable, Access: launchAccessExecute, configured: directAlias, Resolved: directBin},
		})
	})

	t.Run("direct_executable_with_equals_in_path_without_env", func(t *testing.T) {
		cmd := []string{directWithEquals, "--flag=val"}
		res, err := verifyLaunch(cmd, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, directWithEquals, []LaunchDependency{
			{Role: launchRoleExecutable, Access: launchAccessExecute, configured: directWithEquals, Resolved: directWithEquals},
		})
	})

	t.Run("documented_codex_env_form", func(t *testing.T) {
		cmd := []string{envBin, "CODEX_PATH=" + codexCLI, codexACP}
		res, err := verifyLaunch(cmd, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, resolvedEnv, []LaunchDependency{
			{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: envBin, Resolved: resolvedEnv},
			{Role: launchRoleTargetExecutable, Access: launchAccessExecute, configured: codexACP, Resolved: codexACP},
			{Role: launchRoleCodexCLI, Access: launchAccessExecute, configured: codexCLI, Resolved: codexCLI},
		})
	})

	t.Run("env_assignments_with_node_and_readable_script", func(t *testing.T) {
		cmd := []string{envBin, "NAME=value", "CODEX_PATH=" + codexCLI, nodeA, scriptMJS, "--mode=acp"}
		res, err := verifyLaunch(cmd, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, resolvedEnv, []LaunchDependency{
			{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: envBin, Resolved: resolvedEnv},
			{Role: launchRoleTargetExecutable, Access: launchAccessExecute, configured: nodeA, Resolved: nodeA},
			{Role: launchRoleScript, Access: launchAccessRead, configured: scriptMJS, Resolved: scriptMJS},
			{Role: launchRoleCodexCLI, Access: launchAccessExecute, configured: codexCLI, Resolved: codexCLI},
		})
	})

	t.Run("env_assignments_with_direct_program_and_equals_flag", func(t *testing.T) {
		cmd := []string{envBin, "NAME=value", directBin, "acp", "--flag=val"}
		res, err := verifyLaunch(cmd, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, resolvedEnv, []LaunchDependency{
			{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: envBin, Resolved: resolvedEnv},
			{Role: launchRoleTargetExecutable, Access: launchAccessExecute, configured: directBin, Resolved: directBin},
		})
	})
}

func TestVerifyLaunchShebangAndPATHSelection(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	root := t.TempDir()
	customNodeDir := filepath.Join(root, "custom-node")
	otherNodeDir := filepath.Join(root, "other-node")
	codexCLI := writeLaunchFixtureFile(t, filepath.Join(root, "bin", "codex"), "synthetic-codex", 0o700)
	nodeA := writeLaunchFixtureFile(t, filepath.Join(customNodeDir, "node"), "synthetic-node-a", 0o700)
	nodeB := writeLaunchFixtureFile(t, filepath.Join(otherNodeDir, "node"), "synthetic-node-b", 0o700)
	shebangEnvNode := writeLaunchFixtureFile(t, filepath.Join(root, "bin", "env-node-adapter"), "#!/usr/bin/env node\nconsole.log('ok')\n", 0o700)
	shebangEnvS := writeLaunchFixtureFile(
		t,
		filepath.Join(root, "bin", "env-s-adapter"),
		"#!/usr/bin/env -S NAME=value CODEX_PATH="+codexCLI+" node\nconsole.log('ok')\n",
		0o700,
	)
	resolvedEnv, err := filepath.EvalSymlinks(envBin)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("shebang_env_node_and_path_selection", func(t *testing.T) {
		resA, err := verifyLaunch([]string{shebangEnvNode, "--arg"}, launchOptions{
			scope: launchScopeRole,
			path:  customNodeDir + ":/usr/bin:/bin",
		})
		if err != nil {
			t.Fatal(err)
		}
		resB, err := verifyLaunch([]string{shebangEnvNode, "--arg"}, launchOptions{
			scope: launchScopeRole,
			path:  otherNodeDir + ":/usr/bin:/bin",
		})
		if err != nil {
			t.Fatal(err)
		}
		if resA.Dependencies[2].Resolved != nodeA || resB.Dependencies[2].Resolved != nodeB {
			t.Fatalf("PATH did not select distinct node targets: A=%+v B=%+v", resA.Dependencies, resB.Dependencies)
		}
	})

	t.Run("shebang_env_s_with_codex_path_and_explicit_path_override", func(t *testing.T) {
		cmd := []string{envBin, "PATH=" + customNodeDir + ":/usr/bin:/bin", shebangEnvS, "--flag"}
		res, err := verifyLaunch(cmd, launchOptions{scope: launchScopeRole, path: researchFixedPATH})
		if err != nil {
			t.Fatal(err)
		}
		assertResolvedLaunch(t, res, cmd, resolvedEnv, []LaunchDependency{
			{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: envBin, Resolved: resolvedEnv},
			{Role: launchRoleTargetExecutable, Access: launchAccessReadExecute, configured: shebangEnvS, Resolved: shebangEnvS},
			{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: "/usr/bin/env", Resolved: resolvedEnv},
			{Role: launchRoleInterpreter, Access: launchAccessExecute, configured: nodeA, Resolved: nodeA},
			{Role: launchRoleCodexCLI, Access: launchAccessExecute, configured: codexCLI, Resolved: codexCLI},
		})
	})
}

func TestVerifyLaunchShebangLinuxLengthBound(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	resolvedEnv, err := filepath.EvalSymlinks(envBin)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	nodeDir := filepath.Join(root, "n")
	nodeBin := writeLaunchFixtureFile(t, filepath.Join(nodeDir, "node"), "synthetic-node", 0o700)
	codexCLI := writeLaunchFixtureFile(t, filepath.Join(root, "c"), "synthetic-codex", 0o700)

	prefix := "#!/usr/bin/env -S NAME=value CODEX_PATH=" + codexCLI + " NAME2="
	suffix := " node\n"
	buildShebang := func(totalLen int, fill byte) string {
		padLen := totalLen - len(prefix) - len(suffix)
		if padLen < 1 {
			t.Fatalf("fixture temp path too long for %d-byte shebang test (prefix=%d suffix=%d)", totalLen, len(prefix), len(suffix))
		}
		line := prefix + strings.Repeat(string(fill), padLen) + suffix
		if len(line) != totalLen {
			t.Fatalf("constructed shebang len=%d, want %d", len(line), totalLen)
		}
		return line + "console.log('ok')\n"
	}

	// Exact 252-byte shebang with LF fits cleanly within Linux BINPRM_BUF_SIZE (256).
	shebang252 := writeLaunchFixtureFile(t, filepath.Join(root, "s252"), buildShebang(252, 'v'), 0o700)
	res, err := verifyLaunch([]string{shebang252}, launchOptions{scope: launchScopeRole, path: nodeDir + ":/usr/bin:/bin"})
	if err != nil {
		t.Fatalf("252-byte shebang should pass, got %v", err)
	}
	assertResolvedLaunch(t, res, []string{shebang252}, shebang252, []LaunchDependency{
		{Role: launchRoleExecutable, Access: launchAccessReadExecute, configured: shebang252, Resolved: shebang252},
		{Role: launchRoleEnvWrapper, Access: launchAccessExecute, configured: "/usr/bin/env", Resolved: resolvedEnv},
		{Role: launchRoleInterpreter, Access: launchAccessExecute, configured: nodeBin, Resolved: nodeBin},
		{Role: launchRoleCodexCLI, Access: launchAccessExecute, configured: codexCLI, Resolved: codexCLI},
	})

	// 256-byte shebang ending with LF places '\n' at buf[255], past Linux strnchr(..., 255, '\n').
	shebang256 := writeLaunchFixtureFile(t, filepath.Join(root, "s256"), buildShebang(256, 'x'), 0o700)
	_, err = verifyLaunch([]string{shebang256}, launchOptions{scope: launchScopeRole, path: nodeDir + ":/usr/bin:/bin"})
	assertLaunchError(t, err, "launch_shebang_invalid", root, codexCLI, "xxxx")

	// Overlong >256-byte shebang where interpreter falls beyond BINPRM_BUF_SIZE must be rejected.
	shebang272 := writeLaunchFixtureFile(t, filepath.Join(root, "s272"), buildShebang(272, 'z'), 0o700)
	_, err = verifyLaunch([]string{shebang272}, launchOptions{scope: launchScopeRole, path: nodeDir + ":/usr/bin:/bin"})
	assertLaunchError(t, err, "launch_shebang_invalid", root, codexCLI, "zzzz")
}

func TestVerifyLaunchRejectionsAndPrivacy(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	root := t.TempDir()
	nodeDir := filepath.Join(root, "node-bin")
	nodeBin := writeLaunchFixtureFile(t, filepath.Join(nodeDir, "node"), "synthetic-node", 0o700)
	adapterBin := writeLaunchFixtureFile(t, filepath.Join(root, "adapter"), "synthetic-adapter", 0o700)
	progWithEquals := writeLaunchFixtureFile(t, filepath.Join(root, "p=1"), "synthetic-prog", 0o700)
	nonExecCLI := writeLaunchFixtureFile(t, filepath.Join(root, "non-exec-codex"), "not-exec", 0o600)
	unreadableScript := writeLaunchFixtureFile(t, filepath.Join(root, "secret-script.mjs"), "console.log(1)\n", 0o000)
	t.Cleanup(func() { _ = os.Chmod(unreadableScript, 0o600) })

	// Ambiguous multicall symlink named "env" and differently-named symlink to /usr/bin/env.
	multicallBin := writeLaunchFixtureFile(t, filepath.Join(root, "multicall-tool"), "synthetic-multicall", 0o700)
	ambiguousEnv := filepath.Join(root, "env")
	if err := os.Symlink(multicallBin, ambiguousEnv); err != nil {
		t.Fatal(err)
	}
	aliasedEnv := filepath.Join(root, "env-alias")
	if err := os.Symlink(envBin, aliasedEnv); err != nil {
		t.Fatal(err)
	}

	// Nested shebang fixtures: interpreters and top-level env scripts that start with #!.
	nestedEnvNodeDir := filepath.Join(root, "nested-env-node")
	writeLaunchFixtureFile(t, filepath.Join(nestedEnvNodeDir, "node"), "#!/usr/bin/env -S HOME=/tmp/secret-home /bin/sh\n", 0o700)
	nestedMissingNodeDir := filepath.Join(root, "nested-missing-node")
	writeLaunchFixtureFile(t, filepath.Join(nestedMissingNodeDir, "node"), "#!/nonexistent/interp\n", 0o700)
	scriptInterp := writeLaunchFixtureFile(t, filepath.Join(root, "script-interp"), "#!/bin/sh\n", 0o700)
	marker := filepath.Join(root, "never-ran.marker")
	fakeEnvHome := writeLaunchFixtureFile(t, filepath.Join(root, "fake-env-home", "env"), "#!/usr/bin/env -S HOME=/tmp/secret-home /bin/sh\nprintf ran > '"+marker+"'\n", 0o700)
	fakeEnvMissing := writeLaunchFixtureFile(t, filepath.Join(root, "fake-env-missing", "env"), "#!/nonexistent/interp\n", 0o700)

	shebangEnvNode := writeLaunchFixtureFile(t, filepath.Join(root, "env-node-script"), "#!/usr/bin/env node\n", 0o700)
	shebangDirectNested := writeLaunchFixtureFile(t, filepath.Join(root, "direct-nested-script"), "#!"+scriptInterp+"\n", 0o700)
	shebangEnvSEqualsTarget := writeLaunchFixtureFile(t, filepath.Join(root, "env-s-eq-target"), "#!/usr/bin/env -S "+progWithEquals+"\n", 0o700)
	shebangHomeOverride := writeLaunchFixtureFile(t, filepath.Join(root, "bad-home-shebang"), "#!/usr/bin/env -S HOME=/tmp/secret-home node\n", 0o700)
	shebangGitOverride := writeLaunchFixtureFile(t, filepath.Join(root, "bad-git-shebang"), "#!/usr/bin/env -S GIT_DIR=/tmp/secret-git node\n", 0o700)
	shebangQuoted := writeLaunchFixtureFile(t, filepath.Join(root, "quoted-shebang"), "#!/usr/bin/env -S FOO=\"bar\" node\n", 0o700)
	shebangSubst := writeLaunchFixtureFile(t, filepath.Join(root, "subst-shebang"), "#!/usr/bin/env -S FOO=$SECRET node\n", 0o700)
	shebangMulticallEnv := writeLaunchFixtureFile(t, filepath.Join(root, "multicall-shebang"), "#!"+ambiguousEnv+" node\n", 0o700)

	const secretVal = "SUPER_SECRET_CANARY_VALUE_999"

	cases := []struct {
		name     string
		command  []string
		opts     launchOptions
		wantCode string
		skipRoot bool
	}{
		{
			name:     "missing_script",
			command:  []string{nodeBin, filepath.Join(root, "missing-"+secretVal+".mjs")},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_script_not_found",
		},
		{
			name:     "unreadable_script",
			command:  []string{nodeBin, unreadableScript, "--arg=" + secretVal},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_script_not_readable",
			skipRoot: true,
		},
		{
			name:     "non_executable_codex_cli",
			command:  []string{envBin, "SECRET=" + secretVal, "CODEX_PATH=" + nonExecCLI, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_codex_path_not_executable",
		},
		{
			name:     "ambiguous_env_symlink_to_multicall",
			command:  []string{ambiguousEnv, "SECRET=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_ambiguous",
		},
		{
			name:     "ambiguous_alias_symlink_to_env",
			command:  []string{aliasedEnv, "SECRET=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_ambiguous",
		},
		{
			name:     "ambiguous_env_in_shebang",
			command:  []string{shebangMulticallEnv},
			opts:     launchOptions{scope: launchScopeRole, path: nodeDir},
			wantCode: "launch_env_ambiguous",
		},
		{
			name:     "command_zero_shebang_env_home_override_rejected",
			command:  []string{fakeEnvHome, "SECRET=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "command_zero_shebang_env_missing_interp_rejected",
			command:  []string{fakeEnvMissing, "SECRET=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "env_target_with_equals_rejected",
			command:  []string{envBin, progWithEquals, "HOME=" + root + "/" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_unsupported",
		},
		{
			name:     "env_s_shebang_target_with_equals_rejected",
			command:  []string{shebangEnvSEqualsTarget},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_unsupported",
		},
		{
			name:     "nested_shebang_env_node_with_env_s_rejected",
			command:  []string{shebangEnvNode},
			opts:     launchOptions{scope: launchScopeRole, path: nestedEnvNodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "nested_shebang_env_node_with_missing_interp_rejected",
			command:  []string{shebangEnvNode},
			opts:     launchOptions{scope: launchScopeRole, path: nestedMissingNodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "nested_shebang_direct_interp_rejected",
			command:  []string{shebangDirectNested},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "home_override_in_env",
			command:  []string{envBin, "HOME=" + root + "/" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "tmpdir_override_in_env",
			command:  []string{envBin, "TMPDIR=" + root + "/" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "artel_var_override_in_env",
			command:  []string{envBin, "ARTEL_ACP_MODE=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "home_override_in_env_s_shebang",
			command:  []string{shebangHomeOverride},
			opts:     launchOptions{scope: launchScopeRole, path: nodeDir},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "git_override_rejected_in_research_env",
			command:  []string{envBin, "GIT_OPTIONAL_LOCKS=" + secretVal, adapterBin},
			opts:     launchOptions{scope: launchScopeResearch, path: researchFixedPATH},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "git_override_rejected_in_research_shebang",
			command:  []string{shebangGitOverride},
			opts:     launchOptions{scope: launchScopeResearch, path: nodeDir},
			wantCode: "launch_env_forbidden",
		},
		{
			name:     "quoted_shebang_env_s_rejected",
			command:  []string{shebangQuoted},
			opts:     launchOptions{scope: launchScopeRole, path: nodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "substitution_shebang_env_s_rejected",
			command:  []string{shebangSubst},
			opts:     launchOptions{scope: launchScopeRole, path: nodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "nested_env_chain_rejected",
			command:  []string{envBin, "A=" + secretVal, envBin, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_env_unsupported",
		},
		{
			name:     "empty_path_override_rejected",
			command:  []string{envBin, "PATH=", adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_path_invalid",
		},
		{
			name:     "relative_path_override_rejected",
			command:  []string{envBin, "PATH=bin:/usr/bin", adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_path_invalid",
		},
		{
			name:     "missing_node_on_launch_path",
			command:  []string{shebangEnvNode, "--secret=" + secretVal},
			opts:     launchOptions{scope: launchScopeRole, path: filepath.Join(root, "empty-path")},
			wantCode: "launch_interpreter_not_found",
		},
		{
			name:     "node_eval_flag_rejected",
			command:  []string{nodeBin, "-e", secretVal},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_script_invalid",
		},
		{
			name:     "magic_link_executable_rejected",
			command:  []string{"/proc/self/exe"},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "executable_path_invalid",
		},
		{
			name:     "landlock_denies_script_outside_allowlist",
			command:  []string{nodeBin, writeLaunchFixtureFile(t, filepath.Join(root, "outside", "script.mjs"), "ok\n", 0o600)},
			opts:     launchOptions{scope: launchScopeResearch, path: researchFixedPATH, landlock: &launchLandlockPolicy{allowedDirs: []string{"/usr"}}},
			wantCode: "launch_landlock_denied",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipRoot && os.Geteuid() == 0 {
				t.Skip("chmod 0000 does not deny root")
			}
			_, err := verifyLaunch(tc.command, tc.opts)
			assertLaunchError(t, err, tc.wantCode, root, secretVal, "secret-home", "secret-git")
		})
	}

	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("verifyLaunch unexpectedly executed fake env script: %v", statErr)
	}
	// Non-research role scope still allows benign GIT_* overrides when not protected.
	if _, err := verifyLaunch([]string{envBin, "GIT_AUTHOR_NAME=Local", adapterBin}, launchOptions{scope: launchScopeRole, path: researchFixedPATH}); err != nil {
		t.Fatalf("ordinary role should allow non-research GIT_* override, got %v", err)
	}
}

func TestBoundShebangRejectsAlternateInterpreterEntrypoints(t *testing.T) {
	root := t.TempDir()
	ext := t.TempDir()
	python := writeLaunchFixtureFile(t, filepath.Join(ext, "python3"), "binary", 0o700)
	alias := filepath.Join(ext, "interp")
	if err := os.Symlink(python, alias); err != nil {
		t.Fatal(err)
	}
	cli := writeLaunchFixtureFile(t, filepath.Join(ext, "cli"), "binary", 0o700)
	target := writeLaunchFixtureFile(t, filepath.Join(root, "script.py"), "pass", 0o600)
	env := requireSystemEnvBinary(t)
	unknown := writeLaunchFixtureFile(t, filepath.Join(ext, "other-shell"), "binary", 0o700)
	for _, arg := range []string{"entry.sh", "-u", "--"} {
		shellScript := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "script"), "#!"+unknown+" "+arg+"\n", 0o700)
		if _, err := VerifyRoleLaunchWithBlockedPaths([]string{shellScript}, cli, root); err == nil {
			t.Errorf("accepted argument %q for unknown interpreter", arg)
		}
	}
	for _, arg := range []string{"script.py", target, "-c", "-m", "-"} {
		launcher := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "launcher"), "#!"+alias+" "+arg+"\n", 0o700)
		for _, cmd := range [][]string{{launcher}, {env, "CODEX_PATH=" + launcher, cli}} {
			if _, err := VerifyRoleLaunchWithBlockedPaths(cmd, cli, root); err == nil {
				t.Errorf("accepted alternate shebang entrypoint %q", arg)
			}
		}
		if _, err := VerifyRoleLaunch([]string{launcher}, cli); err != nil {
			t.Fatalf("unbound compatibility: %v", err)
		}
	}
	for _, arg := range []string{"", " -u", " -I"} {
		launcher := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "launcher"), "#!"+alias+arg+"\n", 0o700)
		if _, err := VerifyRoleLaunchWithBlockedPaths([]string{launcher}, cli, root); err != nil {
			t.Errorf("safe shebang %q: %v", arg, err)
		}
	}
}

func TestVerifyLaunchDirectNodeShebangNBSPAndPathResolution(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	root := t.TempDir()
	nodeDir := filepath.Join(root, "node-bin")
	nodeBin := writeLaunchFixtureFile(t, filepath.Join(nodeDir, "node"), "synthetic-node", 0o700)
	nodejsBin := writeLaunchFixtureFile(t, filepath.Join(nodeDir, "nodejs"), "synthetic-nodejs", 0o700)
	pythonBin := writeLaunchFixtureFile(t, filepath.Join(nodeDir, "python3"), "synthetic-python", 0o700)
	nodeAlias := filepath.Join(root, "runtime-alias")
	if err := os.Symlink(nodeBin, nodeAlias); err != nil {
		t.Fatal(err)
	}
	adapterBin := writeLaunchFixtureFile(t, filepath.Join(root, "adapter"), "synthetic-adapter", 0o700)

	// Allowed direct shebangs: #!/abs/node (with or without trailing ASCII spaces/tabs) and non-Node with arg.
	for _, tc := range []struct {
		name, header string
	}{
		{"direct_node_no_arg", "#!" + nodeBin + "\n"},
		{"direct_node_trailing_ascii_ws", "#!" + nodeBin + " \t \n"},
		{"direct_python_with_arg", "#!" + pythonBin + " -u\n"},
	} {
		script := writeLaunchFixtureFile(t, filepath.Join(root, tc.name), tc.header, 0o700)
		if _, err := verifyLaunch([]string{script}, launchOptions{scope: launchScopeRole, path: researchFixedPATH}); err != nil {
			t.Fatalf("%s unexpectedly failed: %v", tc.name, err)
		}
	}

	// Ordinary PATH absence skips missing directory and resolves valid node in subsequent directory.
	shebangEnvNode := writeLaunchFixtureFile(t, filepath.Join(root, "env-node"), "#!/usr/bin/env node\n", 0o700)
	resFound, err := verifyLaunch([]string{shebangEnvNode}, launchOptions{
		scope: launchScopeRole,
		path:  filepath.Join(root, "absent-dir") + ":" + nodeDir,
	})
	if err != nil || resFound.Dependencies[2].Resolved != nodeBin {
		t.Fatalf("PATH lookup should skip absent dir and find nodeBin, got res=%+v err=%v", resFound, err)
	}

	// Intermediate magic link, ELOOP, non-UTF-8 canonical target, direct Node shebang arg, and NBSP in env -S.
	cwdLink := filepath.Join(root, "cwd-link")
	if err := os.Symlink("/proc/self/cwd", cwdLink); err != nil {
		t.Fatal(err)
	}
	magicNodeDir := filepath.Join(root, "magic-node-bin")
	if err := os.MkdirAll(magicNodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/proc/self/cwd/node", filepath.Join(magicNodeDir, "node")); err != nil {
		t.Fatal(err)
	}
	eloopDir := filepath.Join(root, "eloop-bin")
	if err := os.MkdirAll(eloopDir, 0o700); err != nil {
		t.Fatal(err)
	}
	eloopNode := filepath.Join(eloopDir, "node")
	if err := os.Symlink(eloopNode, eloopNode); err != nil {
		t.Fatal(err)
	}
	badUTF8Target := writeLaunchFixtureFile(t, filepath.Join(root, "bad-\xff-target"), "synthetic-bin", 0o700)
	badUTF8Link := filepath.Join(root, "utf8-link")
	if err := os.Symlink(badUTF8Target, badUTF8Link); err != nil {
		t.Fatal(err)
	}

	const secretVal = "CANARY_SECRET_REVMUX_77"
	otherScript := filepath.Join(root, "other-"+secretVal+".mjs")
	directNodeArg := writeLaunchFixtureFile(t, filepath.Join(root, "direct-node-arg"), "#!"+nodeBin+" "+otherScript+"\n", 0o700)
	directNodeJSArg := writeLaunchFixtureFile(t, filepath.Join(root, "direct-nodejs-arg"), "#!"+nodejsBin+" -e "+secretVal+"\n", 0o700)
	directNodeAliasArg := writeLaunchFixtureFile(t, filepath.Join(root, "direct-node-alias-arg"), "#!"+nodeAlias+" "+otherScript+"\n", 0o700)
	envSNBSP := writeLaunchFixtureFile(t, filepath.Join(root, "env-s-nbsp"), "#!/usr/bin/env -S NAME="+secretVal+"\u00a0node\n", 0o700)

	for _, tc := range []struct {
		name     string
		cmd      []string
		opts     launchOptions
		wantCode string
	}{
		{
			name:     "direct_node_shebang_with_arg_rejected",
			cmd:      []string{directNodeArg},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "direct_nodejs_shebang_with_arg_rejected",
			cmd:      []string{directNodeJSArg},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "direct_node_alias_shebang_with_arg_rejected",
			cmd:      []string{directNodeAliasArg},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "env_s_shebang_nbsp_separator_rejected",
			cmd:      []string{envSNBSP},
			opts:     launchOptions{scope: launchScopeRole, path: nodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "intermediate_proc_self_cwd_executable_rejected",
			cmd:      []string{filepath.Join(cwdLink, "adapter")},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "executable_path_invalid",
		},
		{
			name:     "intermediate_proc_self_cwd_path_override_rejected",
			cmd:      []string{envBin, "PATH=" + cwdLink + ":" + nodeDir, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_path_invalid",
		},
		{
			name:     "intermediate_proc_self_cwd_path_candidate_stops_lookup",
			cmd:      []string{shebangEnvNode},
			opts:     launchOptions{scope: launchScopeRole, path: cwdLink + ":" + nodeDir},
			wantCode: "launch_path_invalid",
		},
		{
			name:     "intermediate_proc_self_cwd_node_symlink_stops_lookup",
			cmd:      []string{shebangEnvNode},
			opts:     launchOptions{scope: launchScopeRole, path: magicNodeDir + ":" + nodeDir},
			wantCode: "launch_shebang_invalid",
		},
		{
			name:     "non_utf8_canonical_executable_rejected",
			cmd:      []string{badUTF8Link},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "executable_path_invalid",
		},
		{
			name:     "non_utf8_canonical_codex_path_rejected",
			cmd:      []string{envBin, "CODEX_PATH=" + badUTF8Link, adapterBin},
			opts:     launchOptions{scope: launchScopeRole, path: researchFixedPATH},
			wantCode: "launch_codex_path_invalid",
		},
		{
			name:     "fatal_eloop_in_path_does_not_skip_to_next_node",
			cmd:      []string{shebangEnvNode},
			opts:     launchOptions{scope: launchScopeRole, path: eloopDir + ":" + nodeDir},
			wantCode: "launch_interpreter_not_executable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifyLaunch(tc.cmd, tc.opts)
			assertLaunchError(t, err, tc.wantCode, root, secretVal, otherScript, cwdLink, eloopDir, badUTF8Link)
		})
	}
}

func TestVerifyLaunchPATHSearchContinuationAndPolicyStop(t *testing.T) {
	requireSystemEnvBinary(t)
	root := t.TempDir()
	goodDir := filepath.Join(root, "good-bin")
	goodNode := writeLaunchFixtureFile(t, filepath.Join(goodDir, "node"), "synthetic-node-b", 0o700)
	shebangEnvNode := writeLaunchFixtureFile(t, filepath.Join(root, "env-node"), "#!/usr/bin/env node\n", 0o700)

	nonExecDir := filepath.Join(root, "non-exec-bin")
	writeLaunchFixtureFile(t, filepath.Join(nonExecDir, "node"), "not-executable", 0o600)

	dirCandidateDir := filepath.Join(root, "dir-candidate-bin")
	if err := os.MkdirAll(filepath.Join(dirCandidateDir, "node"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Positive cases: PATH=A:B continues past ENOENT, non-executable regular file (EACCES),
	// and directory candidate A/node, selecting working B/node.
	for _, tc := range []struct {
		name, firstDir string
	}{
		{"absent_first_dir", filepath.Join(root, "absent-bin")},
		{"non_executable_regular_file_in_first_dir", nonExecDir},
		{"directory_named_node_in_first_dir", dirCandidateDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := verifyLaunch([]string{shebangEnvNode}, launchOptions{
				scope: launchScopeRole,
				path:  tc.firstDir + ":" + goodDir,
			})
			if err != nil {
				t.Fatalf("expected fallback to B/node, got %v", err)
			}
			if res.Dependencies[2].Resolved != goodNode {
				t.Fatalf("selected %q, want %q", res.Dependencies[2].Resolved, goodNode)
			}
		})
	}

	// Negative cases: blocked/forbidden first candidate (even a non-executable regular file,
	// direct or via symlink) MUST stop with launch_path_blocked rather than skipping to B/node.
	blockedDir := filepath.Join(root, "protected-repo")
	blockedNonExecNode := writeLaunchFixtureFile(t, filepath.Join(blockedDir, "node"), "blocked-non-exec", 0o600)
	symlinkToBlockedDir := filepath.Join(root, "link-to-blocked-bin")
	if err := os.MkdirAll(symlinkToBlockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(blockedNonExecNode, filepath.Join(symlinkToBlockedDir, "node")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, firstDir string
	}{
		{"blocked_non_executable_first_candidate_stops", blockedDir},
		{"symlink_to_blocked_non_executable_first_candidate_stops", symlinkToBlockedDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifyLaunch([]string{shebangEnvNode}, launchOptions{
				scope:        launchScopeResearch,
				path:         tc.firstDir + ":" + goodDir,
				blockedPaths: []string{blockedDir},
			})
			assertLaunchError(t, err, "launch_path_blocked", root, blockedDir, symlinkToBlockedDir, goodNode)
		})
	}
}

func TestVerifyRoleLaunchRejectsUnsafeAssembledPATH(t *testing.T) {
	requireSystemEnvBinary(t)
	root := t.TempDir()
	cleanDir := filepath.Join(root, "clean-bin")
	cleanArtelctl := writeLaunchFixtureFile(t, filepath.Join(cleanDir, "artelctl"), "synthetic-ctl", 0o700)
	cleanNode := writeLaunchFixtureFile(t, filepath.Join(cleanDir, "node"), "synthetic-node", 0o700)
	shebangAdapter := writeLaunchFixtureFile(t, filepath.Join(root, "env-node-adapter"), "#!/usr/bin/env node\n", 0o700)
	directAdapter := writeLaunchFixtureFile(t, filepath.Join(root, "direct-adapter"), "synthetic-adapter", 0o700)

	// Valid artelctl directory continues to work and resolves node from dirname(artelctl).
	res, err := VerifyRoleLaunch([]string{shebangAdapter}, cleanArtelctl)
	if err != nil || res.Dependencies[2].Resolved != cleanNode {
		t.Fatalf("clean artelctl dir should resolve node, got res=%+v err=%v", res, err)
	}

	// Separator in artelctl parent dir is rejected before joining, even when the trailing fragment starts with '/'.
	relSegArtelctl := writeLaunchFixtureFile(t, filepath.Join(root, "artel:bin", "artelctl"), "synthetic-ctl", 0o700)
	absSegArtelctl := writeLaunchFixtureFile(t, filepath.Join(root, "artel:", "extra", "artelctl"), "synthetic-ctl", 0o700)
	for _, tc := range []struct {
		name     string
		cmd      []string
		artelctl string
	}{
		{"relative_fragment_with_shebang", []string{shebangAdapter}, relSegArtelctl},
		{"relative_fragment_with_direct_cmd", []string{directAdapter}, relSegArtelctl},
		{"absolute_fragment_after_colon_with_shebang", []string{shebangAdapter}, absSegArtelctl},
		{"absolute_fragment_after_colon_with_direct_cmd", []string{directAdapter}, absSegArtelctl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := VerifyRoleLaunch(tc.cmd, tc.artelctl)
			assertLaunchError(t, err, "launch_path_invalid", root, tc.artelctl, "artel:bin", "artel:")
		})
	}

	// Initial opts.path validation rejects relative/empty segments without silently skipping them.
	for _, badPATH := range []string{"bin:" + cleanDir, ":" + cleanDir, cleanDir + ":"} {
		_, err := verifyLaunch([]string{shebangAdapter}, launchOptions{scope: launchScopeRole, path: badPATH})
		assertLaunchError(t, err, "launch_path_invalid", root, badPATH)
	}
	if _, _, err := resolveShebangProgram("node", "bin:"+cleanDir, nil); err == nil {
		t.Fatal("expected resolveShebangProgram to reject relative PATH segment instead of skipping it")
	} else {
		assertLaunchError(t, err, "launch_path_invalid", root, cleanDir)
	}
}
