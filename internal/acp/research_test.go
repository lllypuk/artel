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

func setupResearchGitRepo(t *testing.T) (repoDir, commonDir, wtDir, headSHA string) {
	t.Helper()
	base := t.TempDir()
	repoDir = filepath.Join(base, "repo")
	wtDir = filepath.Join(base, "wt")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) string {
		t.Helper()
		// #nosec G204 -- Fixed local git executable for temporary test fixture.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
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
	return repoDir, commonDir, wtDir, headSHA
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

func baseResearchTurn(t *testing.T, mode string, extraArgs ...string) (ResearchTurn, string, string) {
	t.Helper()
	python, script := researchAdapterScript(t)
	repoDir, commonDir, wtDir, _ := setupResearchGitRepo(t)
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
	return turn, repoDir, profileHome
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

	turn, repoDir, profileHome := baseResearchTurn(t, "probe-sandbox")
	// Add a sibling worktree so its admin entry under RepoCommonDir/worktrees is tested for read denial.
	siblingWT := filepath.Join(t.TempDir(), "sibling-wt")
	// #nosec G204 -- Fixed local git executable for temporary test fixture.
	if out, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "worktree", "add", "--detach", "-q", siblingWT, "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("git worktree add sibling failed: %v\n%s", err, out)
	}
	// #nosec G204 -- Fixed local git executable for temporary test fixture.
	wtAdminOut, err := exec.CommandContext(t.Context(), "git", "-C", turn.Workspace, "rev-parse", "--path-format=absolute", "--git-dir").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse --git-dir failed: %v\n%s", err, wtAdminOut)
	}
	wtAdminDir := strings.TrimSpace(string(wtAdminOut))
	// #nosec G204 -- Fixed local git executable for temporary test fixture.
	siblingAdminOut, err := exec.CommandContext(t.Context(), "git", "-C", siblingWT, "rev-parse", "--path-format=absolute", "--git-dir").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse sibling --git-dir failed: %v\n%s", err, siblingAdminOut)
	}
	siblingAdminDir := strings.TrimSpace(string(siblingAdminOut))

	dirtyFile := filepath.Join(repoDir, "owner-dirty.txt")
	if err := os.WriteFile(dirtyFile, []byte("uncommitted-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profileHomeFile := filepath.Join(profileHome, "creds.json")
	if err := os.WriteFile(profileHomeFile, []byte(`{"token":"private"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	turn.DeniedPaths = []string{secretDir}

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
		turn, _, _ := baseResearchTurn(t, "marker-if-spawned")
		researchTestMu.Lock()
		researchIsolationProbeHook = func() error { return ErrIsolationUnavailable }
		researchTestMu.Unlock()
		defer func() {
			researchTestMu.Lock()
			researchIsolationProbeHook = nil
			researchTestMu.Unlock()
		}()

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

	t.Run("supervisor_isolation_enforcement_failure", func(t *testing.T) {
		turn, _, _ := baseResearchTurn(t, "marker-if-spawned")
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
		turn, _, _ := baseResearchTurn(t, "marker-if-spawned")
		turn.HomeDir = turn.Workspace
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailurePreflight {
			t.Fatalf("expected preflight overlap rejection, got res=%+v err=%v", res, err)
		}
	})
}

func TestRunResearchRejectsOptionalReadOverlaps(t *testing.T) {
	t.Run("direct_ancestor_of_project_root", func(t *testing.T) {
		turn, repoDir, _ := baseResearchTurn(t, "marker-if-spawned")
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
		turn, repoDir, _ := baseResearchTurn(t, "marker-if-spawned")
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
		turn, _, _ := baseResearchTurn(t, "marker-if-spawned")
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
		turn, _, _ := baseResearchTurn(t, "hang-setsid")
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
		turn, _, _ := baseResearchTurn(t, "early-exit-setsid")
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
		turn, _, _ := baseResearchTurn(t, "ok")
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
		if !errors.Is(err, ErrCleanupPending) || res.Output != "" {
			t.Fatalf("expected ErrCleanupPending with withheld output, got res=%+v err=%v", res, err)
		}
	})

	t.Run("oversize_output_rejected", func(t *testing.T) {
		turn, _, _ := baseResearchTurn(t, "oversize")
		turn.MaxOutputBytes = 128
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if !errors.Is(err, ErrOutputTooLarge) || res.Output != "" {
			t.Fatalf("expected ErrOutputTooLarge with withheld output, got res=%+v err=%v", res, err)
		}
	})

	t.Run("non_end_turn_withholds_output", func(t *testing.T) {
		turn, _, _ := baseResearchTurn(t, "non-end-turn")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		res, err := RunResearch(ctx, turn)
		if err == nil || res.Observation.FailureKind != FailureNonEndTurn || res.Output != "" {
			t.Fatalf("expected FailureNonEndTurn with empty output, got res=%+v err=%v", res, err)
		}
	})

	t.Run("ignores_foreign_session_chunks", func(t *testing.T) {
		turn, _, _ := baseResearchTurn(t, "wrong-session-update")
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
}
