package acp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	SupervisorEntrypoint()
	os.Exit(m.Run())
}

func fixtureTurn(t *testing.T, mode, participant string) Turn {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("testdata/agent.py")
	if err != nil {
		t.Fatal(err)
	}
	profile := Profile{Command: []string{python, script, mode}, Home: t.TempDir(), Model: "gemini-pro-orchestrator-neon"}
	if participant == "coordinator" {
		profile.Model = "gpt-6.2-astra"
		profile.Level = &Level{ID: "reasoning_effort", Value: "high"}
	}
	return Turn{Profile: profile, Workspace: t.TempDir(), Participant: participant, Prompt: "local fixture", Artelctl: "/usr/bin/artelctl"}
}

func TestProfileSelectionBeforeTurn(t *testing.T) {
	for _, tc := range []struct{ mode, role, change, want string }{
		{"ok", "coordinator", "", ""},
		{"ok", "developer", "", ""},
		{"category", "coordinator", "", ""},
		{"category", "developer", "", ""},
		{"substitute", "coordinator", "", "did not confirm"},
		{"reset-model", "coordinator", "", "did not confirm"},
		{"ok", "developer", "level", "thought_level value is unavailable"},
		{"ok", "developer", "model", "model value is unavailable"},
	} {
		t.Run(tc.mode+"-"+tc.role+"-"+tc.change, func(t *testing.T) {
			t.Setenv("ARTEL_OWNER_TOKEN", "private-fixture")
			turn := fixtureTurn(t, tc.mode, tc.role)
			switch tc.change {
			case "model":
				turn.Profile.Model = "unadvertised"
			case "level":
				turn.Profile.Level = &Level{ID: "thought_level", Value: "high"}
			}
			received := ""
			turn.BeforePrompt = func(s string, _ SessionInfo) error { received = s; return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			_, err := Run(ctx, turn)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || received != "" {
					t.Fatal("unexpected negotiation", err, received)
				}
				if _, e := os.Stat(filepath.Join(turn.Workspace, "fixture-turns")); !os.IsNotExist(e) {
					t.Fatal("unexpected prompt")
				}
				return
			}
			if err != nil || received == "" {
				t.Fatal(err, received)
			}
			turn.PreviousSession = received
			received = ""
			if _, err = Run(ctx, turn); err != nil || turn.PreviousSession != received {
				t.Fatal("lost assignment session", err)
			}
		})
	}
}

func TestUnresponsiveProcessStopsOnCancellation(t *testing.T) {
	turn := fixtureTurn(t, "hang", "developer")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	prompted := make(chan struct{})
	turn.BeforePrompt = func(string, SessionInfo) error { close(prompted); return nil }
	done := make(chan error, 1)
	go func() { _, e := Run(ctx, turn); done <- e }()
	select {
	case <-prompted:
	case <-ctx.Done():
		t.Fatal("no prompt")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("unexpected completion")
		}
		pidBytes, err := os.ReadFile(filepath.Join(turn.Workspace, "fixture-adapter-pid")) // #nosec G304 -- Fixture's private directory.
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(string(pidBytes))
		if err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			t.Fatal("adapter still exists", pid, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("process not reaped")
	}
}

func TestAdapterGroupExitReapsDetachedChild(t *testing.T) {
	turn := fixtureTurn(t, "group-exit", "developer")
	turn.BeforePrompt = func(string, SessionInfo) error { return nil }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := Run(ctx, turn); !errors.Is(err, errWire) {
		t.Fatal("expected interrupted prompt with completed cleanup", err)
	}
	data, err := os.ReadFile(filepath.Join(turn.Workspace, "fixture-child-pids")) // #nosec G304 -- Temp fixture.
	if err != nil {
		t.Fatal(err)
	}
	pids := strings.Fields(string(data))
	if len(pids) != 2 {
		t.Fatalf("expected adapter and detached child, got %q", data)
	}
	for _, field := range pids {
		pid, err := strconv.Atoi(field)
		if err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			t.Fatalf("fixture process %q survived cleanup", field)
		}
	}
}

func TestSetupRetryClassificationAndDescendantReaping(t *testing.T) {
	cases := []struct {
		name           string
		mode           string
		prevSession    string
		badCommand     bool
		wantRetryable  bool
		wantFailure    string
		wantPrompted   bool
		wantErrSubstr  string
		checkReapedPID bool
	}{
		{name: "tempfail-during-init", mode: "setup-tempfail-init", wantRetryable: true, wantFailure: FailureInit, checkReapedPID: true},
		{name: "tempfail-during-session-new", mode: "setup-tempfail-session", wantRetryable: true, wantFailure: FailureSession},
		{name: "tempfail-during-session-load", mode: "setup-tempfail-session", prevSession: "developer-prev", wantRetryable: true, wantFailure: FailureSession},
		{name: "tempfail-during-config", mode: "setup-tempfail-config", wantRetryable: true, wantFailure: FailureConfig},
		{name: "permanent-exit1-no-reply", mode: "setup-exit1-init", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "exited with code 1"},
		{name: "permanent-exit2-args", mode: "setup-exit2-init", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "exited with code 2"},
		{name: "permanent-exit78-config", mode: "setup-exit78-init", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "exited with code 78"},
		{name: "permanent-exit0-silent", mode: "setup-exit0-init", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "exited before completing setup"},
		{name: "permanent-bad-command", mode: "ok", badCommand: true, wantRetryable: false, wantFailure: FailureSpawn, wantErrSubstr: "command unavailable"},
		{name: "permanent-bad-version", mode: "setup-bad-version", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "ACP v1"},
		{name: "permanent-malformed-json", mode: "setup-malformed", wantRetryable: false, wantFailure: FailureInit},
		{name: "permanent-rpc-error", mode: "setup-rpc-error", wantRetryable: false, wantFailure: FailureInit, wantErrSubstr: "ACP code -32000"},
		{name: "permanent-model-substitute", mode: "substitute", wantRetryable: false, wantFailure: FailureConfig, wantErrSubstr: "did not confirm"},
		{name: "post-prompt-tempfail-never-retries", mode: "setup-tempfail-post-prompt", wantRetryable: false, wantFailure: FailureWireError, wantPrompted: true},
		{name: "post-prompt-crash-never-retries", mode: "group-exit", wantRetryable: false, wantFailure: FailureWireError, wantPrompted: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := fixtureTurn(t, tc.mode, "developer")
			turn.PreviousSession = tc.prevSession
			if tc.badCommand {
				turn.Profile.Command = []string{filepath.Join(t.TempDir(), "missing-adapter")}
			}
			var beforePromptCalled bool
			turn.BeforePrompt = func(string, SessionInfo) error {
				beforePromptCalled = true
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			obs, err := Run(ctx, turn)
			if err == nil {
				t.Fatalf("expected failure for %s, got nil", tc.name)
			}
			if obs.SetupRetryable != tc.wantRetryable {
				t.Fatalf("SetupRetryable=%v want %v (obs=%+v err=%v)", obs.SetupRetryable, tc.wantRetryable, obs, err)
			}
			if obs.FailureKind != tc.wantFailure {
				t.Fatalf("FailureKind=%q want %q (err=%v)", obs.FailureKind, tc.wantFailure, err)
			}
			if obs.PromptStarted != tc.wantPrompted || beforePromptCalled != tc.wantPrompted {
				t.Fatalf("prompted mismatch: obs.PromptStarted=%v beforePromptCalled=%v want %v", obs.PromptStarted, beforePromptCalled, tc.wantPrompted)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err=%q want substring %q", err.Error(), tc.wantErrSubstr)
			}
			if tc.checkReapedPID {
				data, readErr := os.ReadFile(filepath.Join(turn.Workspace, "fixture-child-pids")) // #nosec G304 -- Temp fixture.
				if readErr != nil {
					t.Fatal(readErr)
				}
				for _, field := range strings.Fields(string(data)) {
					pid, convErr := strconv.Atoi(field)
					if convErr != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
						t.Fatalf("setup child process %q survived cleanup", field)
					}
				}
			}
		})
	}
}
