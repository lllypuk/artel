package acp

import (
	"context"
	"encoding/json"
	"errors"
	"net"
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
	homeDir := filepath.Join(runtimeRoot, "home")
	tmpDir := filepath.Join(runtimeRoot, "tmp")
	profileHome := filepath.Join(runtimeRoot, "profile-home")
	for _, d := range []string{homeDir, tmpDir, profileHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := append([]string{python, script, mode}, extraArgs...)
	turn := ResearchTurn{
		Mode: ResearchLandlock,
		Profile: Profile{
			Command: cmd,
			Home:    profileHome,
			Model:   "gpt-6.2-astra",
			Level:   &Level{ID: "reasoning_effort", Value: "high"},
		},
		Workspace:        wtDir,
		RepoCommonDir:    commonDir,
		ProjectRoot:      repoDir,
		HomeDir:          homeDir,
		TempDir:          tmpDir,
		AllowedReadPaths: []string{script},
		Prompt:           "Read-only research turn",
	}
	return turn, repoDir, profileHome, gitHome
}

func TestRunResearchNativeConfirmsPolicyAndRejectsLoss(t *testing.T) {
	t.Setenv("ARTEL_OWNER_TOKEN", "synthetic env secret")
	researchTestMu.Lock()
	researchIsolationProbeHook = func() error { return ErrIsolationUnavailable }
	researchTestMu.Unlock()
	t.Cleanup(func() {
		researchTestMu.Lock()
		researchIsolationProbeHook = nil
		researchTestMu.Unlock()
	})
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
			turn.HomeDir = home
			turn.Mode = ResearchNative
			turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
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
}

func TestRunResearchNativeBeforePromptErrorBlocksPrompt(t *testing.T) {
	researchTestMu.Lock()
	researchIsolationProbeHook = func() error { return ErrIsolationUnavailable }
	researchTestMu.Unlock()
	t.Cleanup(func() {
		researchTestMu.Lock()
		researchIsolationProbeHook = nil
		researchTestMu.Unlock()
	})

	turn, _, home, _ := baseResearchTurn(t, "native-ok")
	turn.HomeDir = home
	turn.Mode = ResearchNative
	turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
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
	for _, mode := range []ResearchMode{ResearchLandlock, ResearchNative} {
		t.Run(string(mode), func(t *testing.T) {
			fixtureMode := "argv-zero"
			if mode == ResearchNative {
				fixtureMode = "native-argv-zero"
			}
			turn, _, profileHome, _ := baseResearchTurn(t, fixtureMode)
			turn.Mode = mode
			if mode == ResearchNative {
				turn.HomeDir = profileHome
				turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
			}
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
		})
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

func TestRunResearchEnforcesOSWriteMetadataAndSecretIsolation(t *testing.T) {
	if err := ProbeResearchIsolation(); err != nil {
		t.Fatalf("host OS research isolation unavailable: %v", err)
	}
	t.Setenv("ARTEL_OWNER_TOKEN", "owner-secret-must-not-leak")
	t.Setenv("ARTEL_ACP_ENDPOINT", "http://127.0.0.1:9999")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/fake.grant")

	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "owner.token")
	dataFile := filepath.Join(secretDir, "artel.sqlite")
	for _, f := range []string{secretFile, dataFile} {
		if err := os.WriteFile(f, []byte("secret-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	turn, repoDir, profileHome, gitHome := baseResearchTurn(t, "probe-sandbox")
	// Add a sibling worktree so its admin entry under RepoCommonDir/worktrees is tested for read denial.
	siblingWT := filepath.Join(t.TempDir(), "sibling-wt")
	runIsolatedTestGit(t, gitHome, repoDir, "worktree", "add", "--detach", "-q", siblingWT, "HEAD")
	wtAdminDir := runIsolatedTestGit(t, gitHome, turn.Workspace, "rev-parse", "--path-format=absolute", "--git-dir")
	siblingAdminDir := runIsolatedTestGit(t, gitHome, siblingWT, "rev-parse", "--path-format=absolute", "--git-dir")

	dirtyFile := filepath.Join(repoDir, "owner-dirty.txt")
	if err := os.WriteFile(dirtyFile, []byte("uncommitted-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profileHomeFile := filepath.Join(profileHome, "creds.json")
	if err := os.WriteFile(profileHomeFile, []byte(`{"token":"private"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	turn.DeniedPaths = []string{secretDir}

	// Bind a private temporary pathname Unix socket to prove Landlock ABI>=9
	// LANDLOCK_ACCESS_FS_RESOLVE_UNIX blocks adapter and grandchild connections
	// without touching any real host service.
	sockPath := filepath.Join(t.TempDir(), "test.sock")
	lc := net.ListenConfig{}
	ln, err := lc.Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatalf("listen temp unix socket failed: %v", err)
	}
	defer func() { _ = ln.Close() }()

	targets := map[string]string{
		"secret_file":         secretFile,
		"data_file":           dataFile,
		"profile_home_file":   profileHomeFile,
		"project_dirty_file":  dirtyFile,
		"project_file":        filepath.Join(repoDir, "a.txt"),
		"wt_file":             filepath.Join(turn.Workspace, "a.txt"),
		"wt_new_file":         filepath.Join(turn.Workspace, "created-by-agent.txt"),
		"repo_common_head":    filepath.Join(turn.RepoCommonDir, "HEAD"),
		"repo_common_config":  filepath.Join(turn.RepoCommonDir, "config"),
		"repo_common_ref":     filepath.Join(turn.RepoCommonDir, "refs", "heads", "main"),
		"repo_common_new_ref": filepath.Join(turn.RepoCommonDir, "refs", "heads", "injected-by-agent"),
		"wt_admin_index":      filepath.Join(wtAdminDir, "index"),
		"sibling_admin_file":  filepath.Join(siblingAdminDir, "HEAD"),
		"unix_socket":         sockPath,
	}
	targetsJSON, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	turn.Profile.Command = append(turn.Profile.Command, string(targetsJSON))

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	res, err := RunResearch(ctx, turn)
	if err != nil {
		t.Fatalf("RunResearch probe-sandbox failed: %v", err)
	}

	var report struct {
		Failures           []string `json:"failures"`
		GrandchildFailures []string `json:"grandchild_failures"`
		Head               string   `json:"head"`
		WTContent          string   `json:"wt_content"`
		EnvKeys            []string `json:"env_keys"`
	}
	if err := json.Unmarshal([]byte(res.Output), &report); err != nil {
		t.Fatalf("invalid probe JSON %q: %v", res.Output, err)
	}
	if len(report.Failures) > 0 {
		t.Fatalf("adapter sandbox isolation failures: %v", report.Failures)
	}
	if len(report.GrandchildFailures) > 0 {
		t.Fatalf("grandchild sandbox isolation failures: %v", report.GrandchildFailures)
	}
	if report.WTContent != "tracked-v1\n" {
		t.Fatalf("unexpected worktree content read: %q", report.WTContent)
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
	// Verify ephemeral HOME/TMPDIR worked while Profile.Home was untouched.
	if _, err := os.Stat(filepath.Join(turn.HomeDir, "scratch-home.txt")); err != nil {
		t.Fatalf("ephemeral HOME write missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(turn.TempDir, "scratch-tmp.txt")); err != nil {
		t.Fatalf("ephemeral TMPDIR write missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(profileHome, "scratch-home.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Profile.Home was unexpectedly written")
	}
}

func TestRunResearchFailsClosedBeforeStartWhenIsolationUnavailable(t *testing.T) {
	t.Run("preflight_probe_unavailable", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		if os.Getenv("ARTEL_CI_NO_LANDLOCK") == "1" {
			if err := ProbeResearchIsolation(); !errors.Is(err, ErrIsolationUnavailable) {
				t.Fatalf("CI requires unavailable research isolation in this guest, got %v", err)
			} else {
				t.Log(err)
			}
		} else {
			researchTestMu.Lock()
			researchIsolationProbeHook = func() error { return ErrIsolationUnavailable }
			researchTestMu.Unlock()
			t.Cleanup(func() {
				researchTestMu.Lock()
				researchIsolationProbeHook = nil
				researchTestMu.Unlock()
			})
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected preflight ErrIsolationUnavailable, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite unavailable isolation")
		}
	})

	t.Run("supervision_unavailable_blocks_both_modes_before_start", testRunResearchSupervisionUnavailable)
	t.Run("mode_probe_matrix_and_unknown_mode_rejected", testProbeResearchModeMatrixAndUnknownMode)

	t.Run("supervisor_isolation_enforcement_failure", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		researchTestMu.Lock()
		researchForceSupervisorErr = true
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchForceSupervisorErr = false
			researchTestMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected supervisor ErrIsolationUnavailable, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite supervisor isolation failure")
		}
	})

	t.Run("overlapping_writable_and_protected_paths", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.HomeDir = turn.Workspace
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
	var isolationCalls int
	researchTestMu.Lock()
	researchIsolationProbeHook = func() error { isolationCalls++; return nil }
	researchSupervisionProbeHook = func() error { return ErrResearchSupervisionUnavailable }
	researchTestMu.Unlock()
	t.Cleanup(func() {
		researchTestMu.Lock()
		researchIsolationProbeHook = nil
		researchSupervisionProbeHook = nil
		researchTestMu.Unlock()
	})

	for _, mode := range []ResearchMode{ResearchLandlock, ResearchNative} {
		t.Run(string(mode), func(t *testing.T) {
			turn, _, profileHome, _ := baseResearchTurn(t, "marker-if-spawned")
			turn.Mode = mode
			if mode == ResearchNative {
				turn.HomeDir = profileHome
				turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := RunResearch(ctx, turn)
			if !errors.Is(err, ErrResearchSupervisionUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
				t.Fatalf("mode %s: expected preflight ErrResearchSupervisionUnavailable, got res=%+v err=%v", mode, res, err)
			}
			if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("mode %s: adapter spawned despite unavailable supervision", mode)
			}
		})
	}
	if isolationCalls != 0 {
		t.Fatalf("expected isolation probe to be skipped after supervision failure, got %d calls", isolationCalls)
	}
}

func testProbeResearchModeMatrixAndUnknownMode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		mode         ResearchMode
		supErr       error
		isoErr       error
		wantErr      error
		wantSupCalls int
		wantIsoCalls int
	}{
		{name: "native_skips_landlock", mode: ResearchNative, isoErr: ErrIsolationUnavailable, wantSupCalls: 1, wantIsoCalls: 0},
		{name: "native_missing_supervision", mode: ResearchNative, supErr: ErrResearchSupervisionUnavailable, wantErr: ErrResearchSupervisionUnavailable, wantSupCalls: 1, wantIsoCalls: 0},
		{name: "landlock_both_available", mode: ResearchLandlock, wantSupCalls: 1, wantIsoCalls: 1},
		{name: "landlock_missing_supervision", mode: ResearchLandlock, supErr: ErrResearchSupervisionUnavailable, wantErr: ErrResearchSupervisionUnavailable, wantSupCalls: 1, wantIsoCalls: 0},
		{name: "landlock_missing_isolation", mode: ResearchLandlock, isoErr: ErrIsolationUnavailable, wantErr: ErrIsolationUnavailable, wantSupCalls: 1, wantIsoCalls: 1},
		{name: "empty_mode_rejected", mode: "", wantErr: ErrIsolationUnavailable, wantSupCalls: 0, wantIsoCalls: 0},
		{name: "unknown_mode_rejected", mode: ResearchMode("unsupported"), wantErr: ErrIsolationUnavailable, wantSupCalls: 0, wantIsoCalls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var supCalls, isoCalls int
			err := ProbeResearchModeWith(
				tc.mode,
				func() error { supCalls++; return tc.supErr },
				func() error { isoCalls++; return tc.isoErr },
			)
			if !errors.Is(err, tc.wantErr) || supCalls != tc.wantSupCalls || isoCalls != tc.wantIsoCalls {
				t.Fatalf("ProbeResearchModeWith(%q) = %v (sup=%d iso=%d), want %v (sup=%d iso=%d)",
					tc.mode, err, supCalls, isoCalls, tc.wantErr, tc.wantSupCalls, tc.wantIsoCalls)
			}
		})
	}

	turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
	turn.Mode = ResearchMode("unsupported")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := RunResearch(ctx, turn)
	if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
		t.Fatalf("expected preflight ErrIsolationUnavailable for unknown mode, got res=%+v err=%v", res, err)
	}
	if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("adapter spawned for unknown mode")
	}
}

func TestRunResearchRejectsOptionalReadOverlaps(t *testing.T) {
	t.Run("direct_ancestor_of_project_root", func(t *testing.T) {
		turn, repoDir, _, _ := baseResearchTurn(t, "marker-if-spawned")
		ancestor := filepath.Dir(repoDir)
		researchTestMu.Lock()
		researchOptionalReadHook = func() []string { return []string{ancestor} }
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchOptionalReadHook = nil
			researchTestMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected ErrIsolationUnavailable when optional read ancestor overlaps ProjectRoot/RepoCommonDir, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite optional read overlap with ProjectRoot")
		}
	})

	t.Run("optional_read_symlink_alias_to_project_ancestor", func(t *testing.T) {
		turn, repoDir, _, _ := baseResearchTurn(t, "marker-if-spawned")
		aliasDir := t.TempDir()
		alias := filepath.Join(aliasDir, "bin-alias")
		if err := os.Symlink(filepath.Dir(repoDir), alias); err != nil {
			t.Fatal(err)
		}
		researchTestMu.Lock()
		researchOptionalReadHook = func() []string { return []string{alias} }
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchOptionalReadHook = nil
			researchTestMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected ErrIsolationUnavailable when symlinked optional read overlaps ProjectRoot/RepoCommonDir, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite symlinked optional read overlap")
		}
	})

	t.Run("optional_read_symlink_alias_to_denied_root", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		secretDir := t.TempDir()
		turn.DeniedPaths = []string{secretDir}
		alias := filepath.Join(t.TempDir(), "etc-alias")
		if err := os.Symlink(secretDir, alias); err != nil {
			t.Fatal(err)
		}
		researchTestMu.Lock()
		researchOptionalReadHook = func() []string { return []string{alias} }
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchOptionalReadHook = nil
			researchTestMu.Unlock()
		}()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrIsolationUnavailable) || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected ErrIsolationUnavailable when symlinked optional read overlaps DeniedPaths, got res=%+v err=%v", res, err)
		}
		if _, statErr := os.Stat(filepath.Join(turn.HomeDir, "spawned.marker")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("adapter spawned despite symlinked optional read overlap with DeniedPaths")
		}
	})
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

	t.Run("allowed_read_path_inside_managed_worktrees", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.ManagedWorktreesRoot = managedRoot
		turn.AllowedReadPaths = append(turn.AllowedReadPaths, siblingDir)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight {
			t.Fatalf("expected preflight rejection for AllowedReadPaths inside ManagedWorktreesRoot, got res=%+v err=%v", res, err)
		}
	})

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

func TestRunResearchLaunchDependenciesLandlockAndPinMismatch(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	python, script := researchAdapterScript(t)

	t.Run("landlock_denies_node_script_outside_allowlist_without_spawn", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "marker-if-spawned")
		dir := t.TempDir()
		marker := filepath.Join(turn.HomeDir, "spawned.marker")
		fakeNode := writeLaunchFixtureFile(t, filepath.Join(dir, "node"), "#!/bin/sh\necho ran > '"+marker+"'\nexit 0\n", 0o700)
		outsideScript := writeLaunchFixtureFile(t, filepath.Join(dir, "outside-adapter.mjs"), "console.log('x')\n", 0o600)
		turn.Profile.Command = []string{fakeNode, outsideScript, "--secret-arg"}
		turn.AllowedReadPaths = nil

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
			t.Fatalf("expected preflight denial for script outside Landlock allowlist, got res=%+v err=%v", res, err)
		}
		assertLaunchError(t, err, "launch_landlock_denied", dir, outsideScript, "--secret-arg")
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("sentinel node spawned despite Landlock allowlist denial")
		}
	})

	t.Run("landlock_allows_wrapped_command_when_dependencies_are_allowed", func(t *testing.T) {
		turn, _, _, _ := baseResearchTurn(t, "ok")
		turn.Profile.Command = []string{envBin, "CUSTOM_VAR=1", python, script, "ok"}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil || !strings.Contains(res.Output, `"status": "ok"`) {
			t.Fatalf("expected wrapped Landlock research turn to succeed, got res=%+v err=%v", res, err)
		}
	})

	t.Run("native_allows_wrapped_command_without_landlock", func(t *testing.T) {
		researchTestMu.Lock()
		researchIsolationProbeHook = func() error { return ErrIsolationUnavailable }
		researchTestMu.Unlock()
		t.Cleanup(func() {
			researchTestMu.Lock()
			researchIsolationProbeHook = nil
			researchTestMu.Unlock()
		})

		turn, _, home, _ := baseResearchTurn(t, "native-ok")
		turn.Mode = ResearchNative
		turn.HomeDir = home
		turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
		if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		codexCLI := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "codex"), "synthetic-codex", 0o700)
		turn.Profile.Command = []string{envBin, "CODEX_PATH=" + codexCLI, python, script, "native-ok"}
		turn.AllowedReadPaths = nil

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err != nil || res.Output == "" {
			t.Fatalf("expected native wrapped research turn to succeed without Landlock, got res=%+v err=%v", res, err)
		}
	})

	t.Run("pinned_dependency_symlink_change_rejected_before_spawn", func(t *testing.T) {
		turn, _, home, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.Mode = ResearchNative
		turn.HomeDir = home
		turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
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
	turn, _, home, _ := baseResearchTurn(t, "native-ok")
	turn.Mode = ResearchNative
	turn.HomeDir = home
	turn.SandboxOption = &Option{ID: "mode", Value: "native-safe"}
	if err := os.WriteFile(filepath.Join(home, "policy.toml"), []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	siblingDir := filepath.Join(t.TempDir(), "sibling-wt")
	if err := os.MkdirAll(siblingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	siblingCodex := writeLaunchFixtureFile(t, filepath.Join(siblingDir, "codex"), "synthetic-codex", 0o700)
	extCodex := writeLaunchFixtureFile(t, filepath.Join(t.TempDir(), "codex"), "synthetic-codex", 0o700)
	// Passing Workspace/ProjectRoot/RepoCommonDir/siblingDir in BlockedLaunchPaths
	// must NOT conflict with validateResearchPathBoundaries while blocking sibling dependencies.
	turn.BlockedLaunchPaths = []string{turn.Workspace, turn.ProjectRoot, turn.RepoCommonDir, siblingDir}
	turn.AllowedReadPaths = nil

	turn.Profile.Command = []string{envBin, "CODEX_PATH=" + siblingCodex, python, script, "marker-if-spawned"}
	ctxBad, cancelBad := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelBad()
	resBad, errBad := RunResearch(ctxBad, turn)
	if errBad == nil || resBad.Observation.FailureKind != FailurePreflight {
		t.Fatalf("expected preflight rejection for native dependency in sibling BlockedLaunchPaths, got res=%+v err=%v", resBad, errBad)
	}
	assertLaunchError(t, errBad, "launch_path_blocked", siblingDir, siblingCodex)

	turn.Profile.Command = []string{envBin, "CODEX_PATH=" + extCodex, python, script, "native-ok"}
	ctxOK, cancelOK := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelOK()
	resOK, errOK := RunResearch(ctxOK, turn)
	if errOK != nil || resOK.Output == "" {
		t.Fatalf("expected external native command to succeed with repo roots in BlockedLaunchPaths, got res=%+v err=%v", resOK, errOK)
	}
}

func TestRunResearchLandlockBlockedLaunchPathsWithoutExpandingAllowList(t *testing.T) {
	researchTestMu.Lock()
	researchIsolationProbeHook = func() error { return nil }
	researchSupervisionProbeHook = func() error { return nil }
	researchTestMu.Unlock()
	t.Cleanup(func() {
		researchTestMu.Lock()
		researchIsolationProbeHook = nil
		researchSupervisionProbeHook = nil
		researchTestMu.Unlock()
	})

	envBin := requireSystemEnvBinary(t)
	turn, repoMain, _, _ := baseResearchTurn(t, "ok")
	turn.Mode = ResearchLandlock
	turn.AllowedReadPaths = nil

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
	extExec := writeExec(filepath.Join(extDir, "ext-coord"))
	inMainExec := writeExec(filepath.Join(repoMain, "main-coord"))
	inSiblingExec := writeExec(filepath.Join(siblingDir, "sibling-coord"))
	siblingHop := filepath.Join(siblingDir, "hop-coord")
	if err := os.Symlink(extExec, siblingHop); err != nil {
		t.Fatal(err)
	}
	coordLink := filepath.Join(extDir, "coord-link")
	retarget := func(target string) {
		t.Helper()
		_ = os.Remove(coordLink)
		if err := os.Symlink(target, coordLink); err != nil {
			t.Fatal(err)
		}
	}

	blockedLaunch := []string{turn.Workspace, repoMain, turn.RepoCommonDir, siblingDir}
	opts := ResearchLaunchOptions{
		Mode:               ResearchLandlock,
		Workspace:          turn.Workspace,
		ProjectRoot:        turn.ProjectRoot,
		RepoCommonDir:      turn.RepoCommonDir,
		HomeDir:            turn.HomeDir,
		TempDir:            turn.TempDir,
		BlockedLaunchPaths: blockedLaunch,
	}

	// Valid external executable symlink succeeds, and Landlock isolation spec
	// (ReadDirs, ReadExecFiles, WriteDirs, OptionalRead) is unchanged by BlockedLaunchPaths.
	retarget(extExec)
	if _, err := ValidateResearchLaunch([]string{coordLink}, opts); err != nil {
		t.Fatalf("expected valid external Landlock coordinator to pass, got %v", err)
	}
	turnBase := turn
	turnBase.Profile.Command = []string{coordLink}
	turnWithBlocked := turnBase
	turnWithBlocked.BlockedLaunchPaths = blockedLaunch
	specBase, err := prepareResearchIsolation(&turnBase)
	if err != nil {
		t.Fatalf("prepareResearchIsolation without BlockedLaunchPaths: %v", err)
	}
	specWithBlocked, err := prepareResearchIsolation(&turnWithBlocked)
	if err != nil {
		t.Fatalf("prepareResearchIsolation with BlockedLaunchPaths: %v", err)
	}
	if !slices.Equal(specBase.ReadDirs, specWithBlocked.ReadDirs) ||
		!slices.Equal(specBase.ReadExecFiles, specWithBlocked.ReadExecFiles) ||
		!slices.Equal(specBase.WriteDirs, specWithBlocked.WriteDirs) ||
		!slices.Equal(specBase.OptionalRead, specWithBlocked.OptionalRead) {
		t.Fatalf("BlockedLaunchPaths altered Landlock isolation spec: base=%+v with=%+v", specBase, specWithBlocked)
	}

	// Landlock allow-list must NOT be expanded: a secondary dependency outside allowed read paths is still denied.
	if _, err := ValidateResearchLaunch([]string{envBin, "CODEX_PATH=" + extExec, "/usr/bin/true"}, opts); err == nil {
		t.Fatal("expected Landlock allow-list to reject unallowed secondary dependency")
	} else {
		assertLaunchError(t, err, "launch_landlock_denied", extExec)
	}

	// Redirecting coordinator symlink into main checkout, sibling worktree, or hopping through sibling
	// must fail closed in both ValidateResearchLaunch and RunResearch (prepareResearchIsolation) with 0 spawns.
	for _, tc := range []struct {
		name   string
		target string
	}{
		{name: "main-checkout", target: inMainExec},
		{name: "sibling-worktree", target: inSiblingExec},
		{name: "sibling-hop", target: siblingHop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retarget(tc.target)
			if _, err := ValidateResearchLaunch([]string{coordLink}, opts); err == nil {
				t.Fatalf("expected ValidateResearchLaunch to block %s", tc.name)
			} else {
				assertLaunchError(t, err, "launch_path_blocked", repoMain, siblingDir, tc.target)
			}
			runTurn := turn
			runTurn.Profile.Command = []string{coordLink}
			runTurn.BlockedLaunchPaths = blockedLaunch
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			res, err := RunResearch(ctx, runTurn)
			if err == nil || res.Observation.FailureKind != FailurePreflight || res.Output != "" {
				t.Fatalf("expected RunResearch preflight block for %s, got res=%+v err=%v", tc.name, res, err)
			}
			assertLaunchError(t, err, "launch_path_blocked", repoMain, siblingDir, tc.target)
			if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("adapter spawned despite blocked Landlock launch path (%s)", tc.name)
			}
		})
	}
}
