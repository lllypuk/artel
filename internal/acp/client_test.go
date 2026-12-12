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
