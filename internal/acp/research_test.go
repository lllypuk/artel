package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func isolatedTestGitEnv(gitHome string) []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name == "HOME" || strings.HasPrefix(name, "GIT_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"HOME="+gitHome,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_NO_REPLACE_OBJECTS=1",
	)
}

func runIsolatedTestGit(t *testing.T, gitHome, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)
	// #nosec G204 -- Fixed local git executable for temporary test fixture.
	cmd := exec.CommandContext(t.Context(), "git", fullArgs...)
	cmd.Env = isolatedTestGitEnv(gitHome)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupResearchGitRepo(t *testing.T) (repoDir, commonDir, wtDir, headSHA, gitHome string) {
	t.Helper()
	base := t.TempDir()
	repoDir = filepath.Join(base, "repo")
	wtDir = filepath.Join(base, "wt")
	gitHome = filepath.Join(base, "git-home")
	for _, d := range []string{repoDir, gitHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		return runIsolatedTestGit(t, gitHome, dir, args...)
	}
	runGit(repoDir, "init", "-q", "-b", "main")
	runGit(repoDir, "config", "user.name", "Artel Test")
	runGit(repoDir, "config", "user.email", "artel-test@localhost")
	runGit(repoDir, "config", "remote.origin.url", "https://fixture:secret-remote-token@example.invalid/repo.git")
	runGit(repoDir, "config", "http.extraHeader", "Authorization: Bearer fixture-header-secret")
	if err := os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("tracked-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(repoDir, "add", "a.txt")
	runGit(repoDir, "commit", "-qm", "init")
	headSHA = runGit(repoDir, "rev-parse", "HEAD")
	commonDir = runGit(repoDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	runGit(repoDir, "worktree", "add", "--detach", "-q", wtDir, headSHA)
	return repoDir, commonDir, wtDir, headSHA, gitHome
}

func researchAdapterScript(t *testing.T) (python, script string) {
	t.Helper()
	var err error
	python, err = exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err = filepath.Abs("testdata/research_agent.py")
	if err != nil {
		t.Fatal(err)
	}
	return python, script
}

func baseResearchTurn(t *testing.T, mode string, extraArgs ...string) (ResearchTurn, string, string, string) {
	t.Helper()
	python, script := researchAdapterScript(t)
	repoDir, commonDir, wtDir, _, gitHome := setupResearchGitRepo(t)
	runtimeRoot := t.TempDir()
	tmpDir := filepath.Join(runtimeRoot, "tmp")
	profileHome := filepath.Join(runtimeRoot, "profile-home")
	for _, d := range []string{tmpDir, profileHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := append([]string{python, script, mode}, extraArgs...)
	turn := ResearchTurn{
		Mode: ResearchNative,
		Profile: Profile{
			Command: cmd,
			Home:    profileHome,
			Model:   "gpt-6.2-astra",
			Level:   &Level{ID: "reasoning_effort", Value: "high"},
		},
		SandboxOption: &Option{ID: "mode", Value: "native-safe"},
		Workspace:     wtDir,
		RepoCommonDir: commonDir,
		ProjectRoot:   repoDir,
		HomeDir:       profileHome,
		TempDir:       tmpDir,
		Prompt:        "Read-only research turn",
	}
	return turn, repoDir, profileHome, gitHome
}

func TestRunResearchNativeConfirmsPolicyAndRejectsLoss(t *testing.T) {
	t.Setenv("ARTEL_OWNER_TOKEN", "synthetic env secret")
	t.Setenv("ARTEL_ACP_ENDPOINT", "http://127.0.0.1:9999")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/fake.grant")
	for _, tt := range []struct {
		mode    string
		wantErr error
		prompts bool
	}{
		{mode: "native-ok", prompts: true},
		{mode: "native-unconfirmed", wantErr: ErrResearchPolicyUnconfirmed},
		{mode: "native-auth-refused", wantErr: ErrResearchSessionRefused},
		{mode: "native-reset-after-prompt", wantErr: ErrResearchPolicyLost, prompts: true},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			turn, _, home, _ := baseResearchTurn(t, tt.mode)
			if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
				t.Fatal(err)
			}
			gate := 0
			turn.BeforePrompt = func(string, SessionInfo) error { gate++; return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := RunResearch(ctx, turn)
			if !errors.Is(err, tt.wantErr) || (res.Output != "") != (tt.wantErr == nil) {
				t.Fatalf("unexpected result %+v, %v", res, err)
			}
			if tt.prompts {
				// #nosec G304 -- Synthetic log in this test's private HOME.
				data, err := os.ReadFile(filepath.Join(home, "prompts"))
				if err != nil || string(data) != "prompt\n" || gate != 1 {
					t.Fatalf("expected one prompt and one gate, got %q %d %v", data, gate, err)
				}
			} else if _, err := os.Stat(filepath.Join(home, "prompts")); !errors.Is(err, os.ErrNotExist) || gate != 0 {
				t.Fatalf("unconfirmed policy reached prompt or gate: %v %d", err, gate)
			}
		})
	}

	// Verify native turn strips forbidden daemon/owner environment variables and reads detached worktree.
	t.Run("strips_forbidden_env_keys", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "ok")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil {
			t.Fatalf("RunResearch ok failed: %v", err)
		}
		var report struct {
			Sample  string   `json:"sample"`
			EnvKeys []string `json:"env_keys"`
		}
		if err := json.Unmarshal([]byte(res.Output), &report); err != nil {
			t.Fatalf("invalid ok JSON %q: %v", res.Output, err)
		}
		if report.Sample != "tracked-v1" {
			t.Fatalf("unexpected worktree sample: %q", report.Sample)
		}
		for _, forbidden := range []string{
			"ARTEL_OWNER_TOKEN",
			"ARTEL_ACP_CLI",
			"ARTEL_ACP_ENDPOINT",
			"ARTEL_ACP_REQUEST",
			"ARTEL_REQUEST_CREDENTIAL_FILE",
		} {
			if slices.Contains(report.EnvKeys, forbidden) {
				t.Fatalf("forbidden env key %s exposed to research adapter: %v", forbidden, report.EnvKeys)
			}
		}
	})
}

func TestRunResearchNativeBeforePromptErrorBlocksPrompt(t *testing.T) {
	turn, _, home, _ := baseResearchTurn(t, "native-ok")
	if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinelErr := errors.New("synthetic before-prompt rejection")
	calls := 0
	turn.BeforePrompt = func(sessionID string, _ SessionInfo) error {
		calls++
		if sessionID == "" {
			t.Error("expected non-empty sessionID in BeforePrompt")
		}
		return sentinelErr
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := RunResearch(ctx, turn)
	if calls != 1 {
		t.Fatalf("BeforePrompt calls = %d, want 1", calls)
	}
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("RunResearch error = %v, want %v", err, sentinelErr)
	}
	if res.Output != "" || res.Observation.PromptStarted || res.Observation.PromptFinished {
		t.Fatalf("expected no prompt sent after BeforePrompt error, got res=%+v", res)
	}
	if _, statErr := os.Stat(filepath.Join(home, "prompts")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected prompts file in private HOME after BeforePrompt error: %v", statErr)
	}
}

func TestRunResearchPreservesArgvZeroWithCanonicalExecutable(t *testing.T) {
	turn, _, _, _ := baseResearchTurn(t, "native-argv-zero")
	canonical, err := filepath.EvalSymlinks(turn.Profile.Command[0])
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "synthetic-adapter")
	if err := os.Symlink(canonical, alias); err != nil {
		t.Fatal(err)
	}
	turn.Profile.Command[0], turn.Executable = alias, canonical
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := RunResearch(ctx, turn)
	if err != nil || result.Output != alias {
		t.Fatalf("expected the original argv[0], got %q, %v", result.Output, err)
	}
	turn.Executable = "/usr/bin/true"
	result, err = RunResearch(ctx, turn)
	if err == nil || result.Output != "" || result.Observation.FailureKind != FailurePreflight {
		t.Fatalf("unexpected result with changed executable: %+v, %v", result, err)
	}
}

func TestResearchUpdateRouting(t *testing.T) {
	x := &researchExchange{
		desired:      []desiredOption{{id: "permission", value: "safe"}},
		sandbox:      &Option{ID: "permission", Value: "safe"},
		trackingMode: true,
		mode:         researchModeSelection{id: "permission", category: "mode", value: "safe"},
	}
	for _, tt := range []struct {
		name string
		raw  string
		err  error
	}{
		{"opaque tool keys", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ours","update":{"sessionUpdate":"tool_call_update","rawOutput":{"Foo":1,"foo":2}}}}`, nil},
		{"ambiguous method", `{"jsonrpc":"2.0","method":"session/update","Method":"another","params":{}}`, errWire},
		{"ambiguous response", `{"jsonrpc":"2.0","id":4,"result":{},"ID":5}`, errWire},
		{"ambiguous session", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ours","SESSIONID":"other","update":{"sessionUpdate":"current_mode_update","currentModeId":"write"}}}`, ErrResearchPolicyLost},
		{"missing session", `{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"current_mode_update","currentModeId":"write"}}}`, ErrResearchPolicyLost},
		{"ambiguous kind", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ours","update":{"sessionUpdate":"current_mode_update","SessionUpdate":"tool_call_update","currentModeId":"write"}}}`, ErrResearchPolicyLost},
		{"ambiguous mode", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"ours","update":{"sessionUpdate":"current_mode_update","currentModeId":"safe","CurrentModeId":"write"}}}`, ErrResearchPolicyLost},
		{"foreign session", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"other","update":{"sessionUpdate":"current_mode_update","currentModeId":"write"}}}`, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frame, err := decodeResearchFrame([]byte(tt.raw))
			if err == nil {
				err = x.checkUpdate(frame, "ours")
			}
			if !errors.Is(err, tt.err) {
				t.Fatalf("got %v, want %v", err, tt.err)
			}
		})
	}
}

func TestRunResearchFailsClosedBeforeStartWhenPreflightFails(t *testing.T) {
	t.Run("supervision_unavailable_blocks_before_start", testRunResearchSupervisionUnavailable)
	t.Run("mode_probe_matrix_and_unsupported_modes_rejected", testProbeResearchModeMatrixAndUnknownMode)

	t.Run("overlapping_writable_and_protected_paths", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.HomeDir = turn.Workspace
		turn.Profile.Home = turn.Workspace
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight {
			t.Fatalf("expected preflight overlap rejection, got res=%+v err=%v", res, err)
		}
	})

	t.Run("workspace_overlapping_project_root", func(t *testing.T) {
		turn, repoDir, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.Workspace = repoDir
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight {
			t.Fatalf("expected preflight rejection when Workspace overlaps ProjectRoot, got res=%+v err=%v", res, err)
		}
	})
}

func testRunResearchSupervisionUnavailable(t *testing.T) {
	researchTestMu.Lock()
	researchSupervisionProbeHook = func() error { return ErrResearchSupervisionUnavailable }
	researchTestMu.Unlock()
	t.Cleanup(func() {
		researchTestMu.Lock()
		researchSupervisionProbeHook = nil
		researchTestMu.Unlock()
	})

	turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := RunResearch(ctx, turn)
	if !errors.Is(err, ErrResearchSupervisionUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
		t.Fatalf("expected preflight ErrResearchSupervisionUnavailable, got res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("adapter spawned despite unavailable supervision")
	}
}

func testProbeResearchModeMatrixAndUnknownMode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         ResearchMode
		supErr       error
		wantErr      error
		wantSupCalls int
	}{
		{name: "native_available", mode: ResearchNative, wantSupCalls: 1},
		{name: "native_missing_supervision", mode: ResearchNative, supErr: ErrResearchSupervisionUnavailable, wantErr: ErrResearchSupervisionUnavailable, wantSupCalls: 1},
		{name: "removed_landlock_rejected", mode: ResearchMode("landlock"), wantErr: ErrResearchModeUnsupported, wantSupCalls: 0},
		{name: "empty_mode_rejected", mode: "", wantErr: ErrResearchModeUnsupported, wantSupCalls: 0},
		{name: "unknown_mode_rejected", mode: ResearchMode("unsupported"), wantErr: ErrResearchModeUnsupported, wantSupCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var supCalls int
			err := ProbeResearchModeWith(
				tc.mode,
				func() error { supCalls++; return tc.supErr },
			)
			if !errors.Is(err, tc.wantErr) || supCalls != tc.wantSupCalls {
				t.Fatalf("ProbeResearchModeWith(%q) = %v (sup=%d), want %v (sup=%d)",
					tc.mode, err, supCalls, tc.wantErr, tc.wantSupCalls)
			}
		})
	}

	for _, badMode := range []ResearchMode{"", ResearchMode("landlock"), ResearchMode("unsupported")} {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.Mode = badMode
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		res, err := RunResearch(ctx, turn)
		cancel()
		if !errors.Is(err, ErrResearchModeUnsupported) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("mode %q: expected preflight ErrResearchModeUnsupported, got res=%+v err=%v", badMode, res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned for unsupported mode %q", badMode)
		}
	}
}

func TestRunResearchReapsSetsidDescendantsOnCancelAndEarlyExit(t *testing.T) {
	waitPIDFile := func(t *testing.T, path string) (int, int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			// #nosec G304 -- Path is inside this test's temporary directory.
			data, err := os.ReadFile(path)
			if err == nil {
				var pids struct {
					Adapter    int `json:"adapter"`
					Grandchild int `json:"grandchild"`
				}
				if json.Unmarshal(data, &pids) == nil && pids.Adapter > 0 && pids.Grandchild > 0 {
					return pids.Adapter, pids.Grandchild
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pids file %s", path)
		return 0, 0
	}
	assertDead := func(t *testing.T, label string, pid int) {
		t.Helper()
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("%s pid %d still alive after RunResearch returned: err=%v", label, pid, err)
		}
	}

	t.Run("cancel_reaps_setsid_grandchild", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "hang-setsid")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		pidFile := filepath.Join(turn.TempDir, "pids.json")

		done := make(chan struct {
			res ResearchTurnResult
			err error
		}, 1)
		go func() {
			r, e := RunResearch(ctx, turn)
			done <- struct {
				res ResearchTurnResult
				err error
			}{r, e}
		}()

		adapterPID, gcPID := waitPIDFile(t, pidFile)
		cancel()
		out := <-done
		if out.err == nil || out.res.Output != "" {
			t.Fatalf("expected error and empty output on cancel, got res=%+v err=%v", out.res, out.err)
		}
		assertDead(t, "adapter", adapterPID)
		assertDead(t, "setsid grandchild", gcPID)
	})

	t.Run("early_exit_reaps_setsid_grandchild", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "early-exit-setsid")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil {
			t.Fatalf("early-exit-setsid failed: %v", err)
		}
		if res.Output != `{"status":"early-exit-ok"}` {
			t.Fatalf("unexpected output: %q", res.Output)
		}
		adapterPID, gcPID := waitPIDFile(t, filepath.Join(turn.TempDir, "pids.json"))
		assertDead(t, "adapter", adapterPID)
		assertDead(t, "setsid grandchild", gcPID)
	})
}

func TestRunResearchRejectsUnconfirmedReapingAndOutputViolations(t *testing.T) {
	t.Run("missing_reap_receipt_fails_closed", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "ok")
		researchTestMu.Lock()
		researchSkipReapReceipt = true
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchSkipReapReceipt = false
			researchTestMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrCleanupPending) || res.Output != "" || res.Observation.SetupRetryable || res.Observation.SetupMissingModelOption {
			t.Fatalf("expected ErrCleanupPending with withheld output and cleared setup flags, got res=%+v err=%v", res, err)
		}
	})

	t.Run("oversize_output_rejected", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "oversize")
		turn.MaxOutputBytes = 128
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrOutputTooLarge) || res.Output != "" {
			t.Fatalf("expected ErrOutputTooLarge with withheld output, got res=%+v err=%v", res, err)
		}
	})

	t.Run("non_end_turn_withholds_output", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "non-end-turn")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailureNonEndTurn || res.Output != "" {
			t.Fatalf("expected FailureNonEndTurn with empty output, got res=%+v err=%v", res, err)
		}
	})

	t.Run("ignores_foreign_session_chunks", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "wrong-session-update")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil {
			t.Fatalf("wrong-session-update failed: %v", err)
		}
		if res.Output != "REAL-OUTPUT" {
			t.Fatalf("expected only own session chunk, got %q", res.Output)
		}
	})

	t.Run("rejects_invalid_raw_utf8_chunk", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "invalid-utf8")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrInvalidResearchOutput) || res.Output != "" {
			t.Fatalf("expected ErrInvalidResearchOutput on raw invalid UTF-8, got res=%+v err=%v", res, err)
		}
	})

	t.Run("rejects_unpaired_utf16_surrogate_chunk", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "unpaired-surrogate")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrInvalidResearchOutput) || res.Output != "" {
			t.Fatalf("expected ErrInvalidResearchOutput on unpaired surrogate, got res=%+v err=%v", res, err)
		}
	})
}

func TestRunResearchBlocksManagedWorktreesRootExposure(t *testing.T) {
	managedRoot := t.TempDir()
	siblingDir := filepath.Join(managedRoot, "sibling-req")
	if err := os.Mkdir(siblingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingExec := filepath.Join(siblingDir, "exec.sh")
	// #nosec G306 -- Temporary executable test fixture in private t.TempDir().
	if err := os.WriteFile(siblingExec, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	execAlias := filepath.Join(t.TempDir(), "exec-alias")
	if err := os.Symlink(siblingExec, execAlias); err != nil {
		t.Fatal(err)
	}

	t.Run("command_symlink_into_managed_worktrees", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.ManagedWorktreesRoot = managedRoot
		turn.Profile.Command = []string{execAlias}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight {
			t.Fatalf("expected preflight rejection for command resolving into ManagedWorktreesRoot, got res=%+v err=%v", res, err)
		}
	})
}

func TestRunResearchLaunchDependenciesAndPinMismatch(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	python, script := researchAdapterScript(t)

	t.Run("native_allows_wrapped_command", func(t *testing.T) {
		turn, _, home, _ := baseResearchTurn(t, "native-ok")
		if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		codexCLI := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "codex"), "synthetic-codex", 0o700)
		turn.Profile.Command = []string{envBin, "CODEX_PATH=" + codexCLI, python, script, "native-ok"}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil || res.Output == "" {
			t.Fatalf("expected native wrapped research turn to succeed, got res=%+v err=%v", res, err)
		}
	})

	t.Run("pinned_dependency_symlink_change_rejected_before_spawn", func(t *testing.T) {
		turn, _, home, _ := baseResearchTurn(t, "marker-if-spawned")
		dir := t.TempDir()
		cliV1 := writeLaunchFixtureFile(t, filepath.Join(dir, "codex-v1"), "synthetic-v1", 0o700)
		cliV2 := writeLaunchFixtureFile(t, filepath.Join(dir, "codex-v2"), "synthetic-v2", 0o700)
		cliLink := filepath.Join(dir, "codex-link")
		if err := os.Symlink(cliV1, cliLink); err != nil {
			t.Fatal(err)
		}
		turn.Profile.Command = []string{envBin, "CODEX_PATH=" + cliLink, python, script, "marker-if-spawned"}
		pinned, err := ValidateResearchLaunch(turn.Profile.Command, ResearchLaunchOptions{
			Mode: ResearchNative,
		})
		if err != nil {
			t.Fatal(err)
		}
		turn.Executable = pinned.Executable
		turn.Dependencies = pinned.Dependencies

		// Retarget secondary symlink after pinning.
		if err := os.Remove(cliLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(cliV2, cliLink); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected preflight pin mismatch after secondary symlink change, got res=%+v err=%v", res, err)
		}
		assertLaunchError(t, err, "launch_pin_mismatch", dir, cliV1, cliV2)
		if _, statErr := os.Stat(filepath.Join(home, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite secondary symlink retarget")
		}
	})
}

func TestRunResearchNativeBlockedLaunchPathsSeparateFromDeniedPaths(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	python, script := researchAdapterScript(t)
	turn, repoMain, home, _ := baseResearchTurn(t, "native-ok")
	if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	extDir := t.TempDir()
	siblingDir := filepath.Join(t.TempDir(), "sibling-wt")
	if err := os.MkdirAll(siblingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(extDir, "spawned.marker")
	writeExec := func(path string) string {
		t.Helper()
		return writeLaunchFixtureFile(t, path, "#!/bin/sh\necho spawned > "+markerPath+"\nexit 0\n", 0o700)
	}
	siblingCodex := writeLaunchFixtureFile(t, filepath.Join(siblingDir, "codex"), "synthetic-codex", 0o700)
	extCodex := writeLaunchFixtureFile(t, filepath.Join(extDir, "codex"), "synthetic-codex", 0o700)
	extExec := writeExec(filepath.Join(extDir, "ext-coord"))
	inMainExec := writeExec(filepath.Join(repoMain, "main-coord"))
	inSiblingExec := writeExec(filepath.Join(siblingDir, "sibling-coord"))
	siblingHop := filepath.Join(siblingDir, "hop-coord")
	if err := os.Symlink(extExec, siblingHop); err != nil {
		t.Fatal(err)
	}
	coordLink := filepath.Join(extDir, "coord-link")

	// Passing Workspace/ProjectRoot/RepoCommonDir/siblingDir in BlockedLaunchPaths
	// must NOT conflict with validateResearchPathBoundaries while blocking repo/sibling dependencies.
	blockedLaunch := []string{turn.Workspace, repoMain, turn.RepoCommonDir, siblingDir}
	turn.BlockedLaunchPaths = blockedLaunch

	turn.Profile.Command = []string{envBin, "CODEX_PATH=" + siblingCodex, python, script, "marker-if-spawned"}
	ctxBad, cancelBad := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelBad()
	resBad, errBad := RunResearch(ctxBad, turn)
	if errBad == nil || resBad.Observation.FailureKind != FailurePreflight {
		t.Fatalf("expected preflight rejection for native dependency in sibling BlockedLaunchPaths, got res=%+v err=%v", resBad, errBad)
	}
	assertLaunchError(t, errBad, "launch_path_blocked", siblingDir, siblingCodex)

	opts := ResearchLaunchOptions{
		Mode:               ResearchNative,
		Workspace:          turn.Workspace,
		ProjectRoot:        turn.ProjectRoot,
		RepoCommonDir:      turn.RepoCommonDir,
		HomeDir:            turn.HomeDir,
		TempDir:            turn.TempDir,
		BlockedLaunchPaths: blockedLaunch,
	}
	for _, tc := range []struct {
		name   string
		target string
	}{
		{name: "main-checkout", target: inMainExec},
		{name: "sibling-worktree", target: inSiblingExec},
		{name: "sibling-hop", target: siblingHop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(coordLink)
			if err := os.Symlink(tc.target, coordLink); err != nil {
				t.Fatal(err)
			}
			if _, err := ValidateResearchLaunch([]string{coordLink}, opts); err == nil {
				t.Fatalf("expected ValidateResearchLaunch to block %s", tc.name)
			} else {
				assertLaunchError(t, err, "launch_path_blocked", repoMain, siblingDir, tc.target)
			}
			runTurn := turn
			runTurn.Profile.Command = []string{coordLink}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := RunResearch(ctx, runTurn)
			if err == nil || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
				t.Fatalf("expected RunResearch preflight block for %s, got res=%+v err=%v", tc.name, res, err)
			}
			assertLaunchError(t, err, "launch_path_blocked", repoMain, siblingDir, tc.target)
			if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("adapter spawned despite blocked launch path (%s)", tc.name)
			}
		})
	}

	turn.Profile.Command = []string{envBin, "CODEX_PATH=" + extCodex, python, script, "native-ok"}
	ctxOK, cancelOK := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelOK()
	resOK, errOK := RunResearch(ctxOK, turn)
	if errOK != nil || resOK.Output == "" {
		t.Fatalf("expected external native command to succeed with repo roots in BlockedLaunchPaths, got res=%+v err=%v", resOK, errOK)
	}
}
