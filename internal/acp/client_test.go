package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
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

func TestHandoffRecoveryClientDistinguishesCleanEndTurnFromPermissionCancellation(t *testing.T) {
	cases := []struct {
		name       string
		mode       string
		complete   bool
		reused     bool
		wantResult HandoffClearance
	}{
		{"handoff clean trusted", "handoff-clean", true, false, HandoffClearanceClear},
		{"handoff clean untrusted", "handoff-clean", false, false, HandoffClearanceUnknown},
		{"handoff permission cancelled", "handoff-permission", true, false, HandoffClearanceDenied},
		{"handoff clean reused session", "handoff-clean", true, true, HandoffClearanceClear},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := fixtureTurn(t, tc.mode, "developer")
			if tc.reused {
				turn.PreviousSession = "developer-fixture-reused"
			}
			turn.HandoffSignalComplete = tc.complete
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			obs, err := Run(ctx, turn)
			if err != nil || !obs.PromptFinished || obs.FailureKind != "" ||
				obs.StopReason == nil || *obs.StopReason != "end_turn" {
				t.Fatalf("ordinary turn classification changed: obs=%+v err=%v", obs, err)
			}
			if tc.reused != obs.SessionReused {
				t.Fatalf("SessionReused=%v want %v", obs.SessionReused, tc.reused)
			}
			if obs.HandoffClearance != tc.wantResult {
				t.Fatalf("HandoffClearance=%v want %v", obs.HandoffClearance, tc.wantResult)
			}
		})
	}
}

func TestPromptActivityFiltersWireUpdatesAndPreservesUsage(t *testing.T) {
	want := []domain.ACPActivity{
		{Kind: "execute", Status: "in_progress"},
		{Kind: "execute", Status: "completed"},
		{Kind: "read", Status: "in_progress"},
		{Kind: "read", Status: "failed"},
	}
	for _, mode := range []string{"activity", "activity-silent"} {
		t.Run(mode, func(t *testing.T) {
			turn := fixtureTurn(t, mode, "developer")
			turn.PreviousSession = "developer-fixture-reused"
			var facts []domain.ACPActivity
			beforePrompt := false
			turn.BeforePrompt = func(sessionID string, _ SessionInfo) error {
				beforePrompt = true
				if sessionID != turn.PreviousSession {
					t.Fatal("fixture did not reuse its session")
				}
				return nil
			}
			turn.OnActivity = func(a domain.ACPActivity) {
				if !beforePrompt {
					t.Fatal("activity was observed before the prompt started")
				}
				facts = append(facts, a)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			obs, err := Run(ctx, turn)
			expected := want
			if mode == "activity-silent" {
				expected = nil
			}
			if err != nil || !obs.PromptFinished || !slices.Equal(facts, expected) {
				t.Fatalf("unexpected observation %+v, facts %+v, error %v", obs, facts, err)
			}
			if obs.SessionCost == nil || obs.SessionCost.Amount != 0.27 ||
				(mode == "activity" && (obs.PrePromptSessionCost == nil || obs.PrePromptSessionCost.Amount != 0.12)) {
				t.Fatalf("lost session cost: %+v", obs)
			}
		})
	}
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

const claudeNegotiationFixtureAgent = `import json, sys, uuid

scenario = sys.argv[1]
session_id = ""
current_model = "default"
current_mode = "default"
current_level = "medium"

def send(obj):
    print(json.dumps({"jsonrpc": "2.0", **obj}), flush=True)

def config_options():
    if scenario == "untrusted-model-id":
        return [{
            "id": "/private/secret-canary-id",
            "category": "model",
            "type": "select",
            "currentValue": "default",
            "options": [{"value": "default", "name": "Default"}],
        }]
    if scenario == "untrusted-alnum-model-id":
        return [{
            "id": "SECRET_CANARY_123",
            "category": "model",
            "type": "select",
            "currentValue": "default",
            "options": [{"value": "default", "name": "Default"}],
        }]
    if scenario == "untrusted-alnum-model-id-unconfirmed":
        return [{
            "id": "SECRET_CANARY_123",
            "category": "model",
            "type": "select",
            "currentValue": "default",
            "options": [{"value": "default", "name": "Default"}, {"value": "sonnet[1m]", "name": "Sonnet 1M"}],
        }]
    if scenario == "explicit-category-empty-id-with-fallback":
        return [
            {"id": "", "category": "model", "type": "select", "currentValue": "default", "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
            {"id": "model", "type": "select", "currentValue": current_model, "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
        ]
    if scenario == "explicit-category-boolean-with-fallback":
        return [
            {"id": "engine", "category": "model", "type": "boolean", "currentValue": True},
            {"id": "model", "type": "select", "currentValue": current_model, "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
        ]
    if scenario == "duplicate-model-category":
        return [
            {"id": "m1", "category": "model", "type": "select", "currentValue": "default", "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
            {"id": "m2", "category": "model", "type": "select", "currentValue": "default", "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
        ]
    if scenario == "duplicate-option-id":
        return [
            {"id": "model", "category": "model", "type": "select", "currentValue": current_model, "options": [{"value": "default"}, {"value": "sonnet[1m]"}]},
            {"id": "model", "type": "select", "currentValue": "default", "options": [{"value": "default"}]},
        ]
    model_id = "engine" if scenario == "option-collides-category-model" else "model"
    opts = [
        {
            "id": "mode",
            "category": "mode",
            "type": "select",
            "currentValue": current_mode,
            "options": [
                {"value": "default", "name": "Default"},
                {"value": "acceptEdits", "name": "Accept Edits"},
                {"value": "dontAsk", "name": "Don't Ask"},
                {"value": "bypassPermissions", "name": "Bypass Permissions"},
            ],
        },
        {
            "id": model_id,
            "category": "model",
            "type": "select",
            "currentValue": current_model,
            "options": [
                {"value": "default", "name": "Default"},
                {"value": "sonnet[1m]", "name": "Sonnet 1M"},
                {"value": "claude-opus-4-6[1m]", "name": "Opus 4.6 1M"},
                {"value": "haiku", "name": "Haiku"},
            ],
        },
    ]
    if current_model != "haiku":
        opts.append({
            "id": "thought_level",
            "category": "thought_level",
            "type": "select",
            "currentValue": current_level,
            "options": [
                {"value": "low", "name": "Low"},
                {"value": "medium", "name": "Medium"},
                {"value": "high", "name": "High"},
            ],
        })
    return opts

if scenario == "plain-claude-cli":
    print("Claude Code CLI (not an ACP server) SECRET_CLI_STDOUT_CANARY", flush=True)
    print("stderr SECRET_CLI_STDERR_CANARY", file=sys.stderr, flush=True)
    sys.exit(1)

for line in sys.stdin:
    req = json.loads(line)
    m = req["method"]
    if m == "initialize":
        send({
            "id": req["id"],
            "result": {
                "protocolVersion": 1,
                "agentCapabilities": {"loadSession": True},
                "agentInfo": {"name": "@agentclientprotocol/claude-agent-acp", "title": "Claude Agent", "version": "0.21.0"},
            },
        })
    elif m in ("session/new", "session/load"):
        session_id = req["params"].get("sessionId") or ("claude-" + str(uuid.uuid4()))
        send({"method": "session/update", "params": {"sessionId": session_id, "update": {"sessionUpdate": "available_commands_update", "availableCommands": []}}})
        res = {"configOptions": config_options()}
        if m == "session/new":
            res["sessionId"] = session_id
        send({"id": req["id"], "result": res})
    elif m == "session/set_config_option":
        cid = req["params"]["configId"]
        val = req["params"]["value"]
        if cid in ("model", "engine", "SECRET_CANARY_123"):
            if scenario not in ("substitute-model", "untrusted-alnum-model-id-unconfirmed"):
                current_model = val
        elif cid == "thought_level":
            current_level = val
        elif cid == "mode":
            if scenario == "mode-resets-model":
                current_mode = val
                current_model = "default"
            elif scenario == "mode-shifts-model-category":
                current_mode = val
                opts = config_options()
                for opt in opts:
                    if opt["id"] == "model":
                        opt.pop("category", None)
                opts.append({
                    "id": "engine",
                    "category": "model",
                    "type": "select",
                    "currentValue": "default",
                    "options": [{"value": "default"}, {"value": "sonnet[1m]"}],
                })
                send({"id": req["id"], "result": {"configOptions": opts}})
                continue
            elif scenario == "mode-adds-duplicate-model-category":
                current_mode = val
                opts = config_options()
                opts.append({
                    "id": "engine",
                    "category": "model",
                    "type": "select",
                    "currentValue": "default",
                    "options": [{"value": "default"}, {"value": "sonnet[1m]"}],
                })
                send({"id": req["id"], "result": {"configOptions": opts}})
                continue
            elif scenario != "unconfirmed-mode":
                current_mode = val
        send({"id": req["id"], "result": {"configOptions": config_options()}})
    elif m == "session/prompt":
        from pathlib import Path
        Path("fixture-prompted").touch()
        send({"id": req["id"], "result": {"stopReason": "end_turn"}})
`

func writeClaudeNegotiationFixture(t *testing.T) (string, string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "claude_acp_fixture.py")
	if err := os.WriteFile(script, []byte(claudeNegotiationFixtureAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	return python, script
}

func TestClaudeCapabilityNegotiationAndDiagnostics(t *testing.T) {
	python, script := writeClaudeNegotiationFixture(t)

	t.Run("negotiates model, thought_level and mode option with session reuse", func(t *testing.T) {
		turn := Turn{
			Profile: Profile{
				Command: []string{python, script, "ok"},
				Home:    t.TempDir(),
				Model:   "claude-opus-4-6[1m]",
				Level:   &Level{ID: "thought_level", Value: "high"},
				Options: []Option{{ID: "mode", Value: "dontAsk"}},
			},
			Workspace:   t.TempDir(),
			Participant: "coordinator",
			Prompt:      "local fixture",
			Artelctl:    "/usr/bin/artelctl",
		}
		var firstSession string
		turn.BeforePrompt = func(s string, info SessionInfo) error {
			firstSession = s
			if info.Adapter == nil || *info.Adapter != AdapterClaude {
				t.Fatalf("expected AdapterClaude in BeforePrompt, got %+v", info.Adapter)
			}
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil {
			t.Fatalf("first turn failed: %v", err)
		}
		if obs.SessionReused || firstSession == "" {
			t.Fatalf("unexpected first turn session: reused=%v id=%q", obs.SessionReused, firstSession)
		}

		turn.PreviousSession = firstSession
		var secondSession string
		turn.BeforePrompt = func(s string, _ SessionInfo) error { secondSession = s; return nil }
		obs2, err := Run(ctx, turn)
		if err != nil {
			t.Fatalf("second turn failed: %v", err)
		}
		if !obs2.SessionReused || secondSession != firstSession {
			t.Fatalf("expected session reuse %q, got reused=%v id=%q", firstSession, obs2.SessionReused, secondSession)
		}
	})

	cases := []struct {
		name          string
		scenario      string
		model         string
		level         *Level
		options       []Option
		wantFailure   string
		wantErrSubstr string
		forbidSubstr  string
	}{
		{
			name:          "unadvertised-model-blocks-before-prompt",
			scenario:      "ok",
			model:         "claude-nonexistent-99",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
		},
		{
			name:          "silent-model-substitution-blocked",
			scenario:      "substitute-model",
			model:         "claude-opus-4-6[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "adapter did not confirm configured model",
		},
		{
			name:          "thought-level-dropped-after-model-selection",
			scenario:      "ok",
			model:         "haiku",
			level:         &Level{ID: "thought_level", Value: "high"},
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured thought_level value is unavailable",
		},
		{
			name:          "unavailable-mode-option-value",
			scenario:      "ok",
			model:         "sonnet[1m]",
			options:       []Option{{ID: "mode", Value: "unsupportedMode"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured mode value is unavailable",
		},
		{
			name:          "unconfirmed-mode-option",
			scenario:      "unconfirmed-mode",
			model:         "sonnet[1m]",
			options:       []Option{{ID: "mode", Value: "dontAsk"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "adapter did not confirm configured mode",
		},
		{
			name:          "mode-option-silently-resets-model",
			scenario:      "mode-resets-model",
			model:         "sonnet[1m]",
			level:         &Level{ID: "thought_level", Value: "high"},
			options:       []Option{{ID: "mode", Value: "dontAsk"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "adapter did not confirm configured model",
		},
		{
			name:          "mode-option-shifts-model-category-to-another-id",
			scenario:      "mode-shifts-model-category",
			model:         "sonnet[1m]",
			level:         &Level{ID: "thought_level", Value: "high"},
			options:       []Option{{ID: "mode", Value: "dontAsk"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "adapter did not confirm configured model",
		},
		{
			name:          "mode-option-adds-duplicate-model-category",
			scenario:      "mode-adds-duplicate-model-category",
			model:         "sonnet[1m]",
			level:         &Level{ID: "thought_level", Value: "high"},
			options:       []Option{{ID: "mode", Value: "dontAsk"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "ambiguous model selection option",
		},
		{
			name:          "explicit-category-empty-id-does-not-fall-back-to-model-id",
			scenario:      "explicit-category-empty-id-with-fallback",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
		},
		{
			name:          "explicit-category-boolean-does-not-fall-back-to-model-id",
			scenario:      "explicit-category-boolean-with-fallback",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
		},
		{
			name:          "option-collides-with-category-model-id",
			scenario:      "option-collides-category-model",
			model:         "sonnet[1m]",
			options:       []Option{{ID: "engine", Value: "haiku"}},
			wantFailure:   FailureConfig,
			wantErrSubstr: "model and configured options must be distinct",
		},
		{
			name:          "untrusted-adapter-model-id-sanitized",
			scenario:      "untrusted-model-id",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
			forbidSubstr:  "secret-canary-id",
		},
		{
			name:          "untrusted-alnum-adapter-model-id-never-leaks-on-unavailable",
			scenario:      "untrusted-alnum-model-id",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
			forbidSubstr:  "SECRET_CANARY_123",
		},
		{
			name:          "untrusted-alnum-adapter-model-id-never-leaks-on-unconfirmed",
			scenario:      "untrusted-alnum-model-id-unconfirmed",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "adapter did not confirm configured model",
			forbidSubstr:  "SECRET_CANARY_123",
		},
		{
			name:          "duplicate-model-category-rejected",
			scenario:      "duplicate-model-category",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "ambiguous model selection option",
		},
		{
			name:          "duplicate-option-id-rejected",
			scenario:      "duplicate-option-id",
			model:         "sonnet[1m]",
			wantFailure:   FailureConfig,
			wantErrSubstr: "configured model value is unavailable",
		},
		{
			name:          "plain-non-acp-claude-cli-fails-closed-without-canary-leak",
			scenario:      "plain-claude-cli",
			model:         "sonnet[1m]",
			wantFailure:   FailureInit,
			wantErrSubstr: "invalid or interrupted ACP exchange",
			forbidSubstr:  "SECRET_CLI_",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := Turn{
				Profile: Profile{
					Command: []string{python, script, tc.scenario},
					Home:    t.TempDir(),
					Model:   tc.model,
					Level:   tc.level,
					Options: tc.options,
				},
				Workspace:   t.TempDir(),
				Participant: "developer",
				Prompt:      "local fixture",
				Artelctl:    "/usr/bin/artelctl",
			}
			beforePromptCalled := false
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
			if beforePromptCalled || obs.PromptStarted {
				t.Fatalf("expected failure strictly before prompt: beforePrompt=%v promptStarted=%v", beforePromptCalled, obs.PromptStarted)
			}
			if _, statErr := os.Stat(filepath.Join(turn.Workspace, "fixture-prompted")); !os.IsNotExist(statErr) {
				t.Fatalf("adapter unexpectedly received session/prompt for %s", tc.name)
			}
			if obs.SetupRetryable || obs.SetupMissingModelOption {
				t.Fatalf("expected non-retryable failure, got obs=%+v", obs)
			}
			if obs.FailureKind != tc.wantFailure {
				t.Fatalf("FailureKind=%q want %q (err=%v)", obs.FailureKind, tc.wantFailure, err)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("err=%q want substring %q", err.Error(), tc.wantErrSubstr)
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Fatalf("err=%q leaked forbidden substring %q", err.Error(), tc.forbidSubstr)
			}
		})
	}
}

type launchArgsRecord struct {
	Argv   []string `json:"argv"`
	Codex  string   `json:"codex"`
	Custom string   `json:"custom"`
}

func readLaunchArgsLog(t *testing.T, path string) launchArgsRecord {
	t.Helper()
	// #nosec G304 -- Test-owned temporary output file.
	rawArgs, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got launchArgsRecord
	if err := json.Unmarshal(rawArgs, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRunLaunchPreflightBlocksLostDependencyAndPreservesArguments(t *testing.T) {
	envBin := requireSystemEnvBinary(t)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	codexCLI := writeLaunchFixtureFile(t, filepath.Join(root, "codex-cli"), "synthetic-codex", 0o700)
	argsLog := filepath.Join(root, "args.json")
	marker := filepath.Join(root, "spawned.marker")

	adapterSrc := "#!" + python + "\n" +
		"import json, os, sys\n" +
		"from pathlib import Path\n" +
		"Path(" + strconv.Quote(marker) + ").write_text('ran', encoding='utf-8')\n" +
		"Path(" + strconv.Quote(argsLog) + ").write_text(json.dumps({'argv': sys.argv, 'codex': os.environ.get('CODEX_PATH', ''), 'custom': os.environ.get('CUSTOM_OPT', '')}), encoding='utf-8')\n" +
		"for raw in sys.stdin:\n" +
		"    req = json.loads(raw)\n" +
		"    m = req['method']\n" +
		"    if m == 'initialize':\n" +
		"        res = {'protocolVersion': 1, 'agentCapabilities': {'loadSession': False}}\n" +
		"    elif m == 'session/new':\n" +
		"        res = {'sessionId': 's1', 'configOptions': [{'id': 'model', 'type': 'select', 'currentValue': 'm', 'options': [{'value': 'm'}]}]}\n" +
		"    elif m == 'session/set_config_option':\n" +
		"        res = {'configOptions': [{'id': 'model', 'type': 'select', 'currentValue': req['params']['value'], 'options': [{'value': 'm'}]}]}\n" +
		"    elif m == 'session/prompt':\n" +
		"        res = {'stopReason': 'end_turn'}\n" +
		"    else:\n" +
		"        res = {}\n" +
		"    print(json.dumps({'jsonrpc': '2.0', 'id': req['id'], 'result': res}), flush=True)\n"
	adapterReal := writeLaunchFixtureFile(t, filepath.Join(root, "real-adapter"), adapterSrc, 0o700)
	adapterAlias := filepath.Join(root, "adapter-alias")
	if err := os.Symlink(adapterReal, adapterAlias); err != nil {
		t.Fatal(err)
	}

	// 1. Direct symlinked script in command[0] preserves the configured alias path (not canonical target).
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	directTurn := Turn{
		Profile:     Profile{Command: []string{adapterAlias, "--direct", "arg"}, Home: t.TempDir(), Model: "m"},
		Workspace:   t.TempDir(),
		Participant: "developer",
		Prompt:      "check direct alias",
		Artelctl:    "/usr/bin/artelctl",
	}
	obsDirect, err := Run(ctx, directTurn)
	if err != nil || !obsDirect.PromptFinished {
		t.Fatalf("direct symlinked adapter launch failed: obs=%+v err=%v", obsDirect, err)
	}
	if gotDirect := readLaunchArgsLog(t, argsLog); !slices.Equal(gotDirect.Argv, []string{adapterAlias, "--direct", "arg"}) {
		t.Fatalf("direct symlink script lost configured alias path: got=%+v want=%v", gotDirect.Argv, []string{adapterAlias, "--direct", "arg"})
	}

	turn := Turn{
		Profile: Profile{
			Command: []string{envBin, "CUSTOM_OPT=SECRET_VALUE_42", "CODEX_PATH=" + codexCLI, adapterAlias, "--first", "second"},
			Home:    t.TempDir(),
			Model:   "m",
		},
		Workspace:   t.TempDir(),
		Participant: "developer",
		Prompt:      "check args",
		Artelctl:    "/usr/bin/artelctl",
	}

	// 2. Valid wrapped command executes and preserves exact arguments and env.
	obs, err := Run(ctx, turn)
	if err != nil || !obs.PromptFinished {
		t.Fatalf("wrapped adapter launch failed: obs=%+v err=%v", obs, err)
	}
	got := readLaunchArgsLog(t, argsLog)
	if !slices.Equal(got.Argv, []string{adapterAlias, "--first", "second"}) || got.Codex != codexCLI || got.Custom != "SECRET_VALUE_42" {
		t.Fatalf("unexpected launched argv/env: %+v", got)
	}

	// 3. Lose CODEX_PATH after passing readiness/launch: Run fails preflight with zero spawn and zero secret leak.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(codexCLI); err != nil {
		t.Fatal(err)
	}
	obs2, err := Run(ctx, turn)
	if err == nil || obs2.FailureKind != FailureSpawn || obs2.PromptStarted || obs2.SetupRetryable {
		t.Fatalf("expected FailureSpawn after losing CODEX_PATH, got obs=%+v err=%v", obs2, err)
	}
	assertLaunchError(t, err, "launch_codex_path_not_found", root, codexCLI, "SECRET_VALUE_42", "--first")
	for _, secret := range []string{root, codexCLI, "SECRET_VALUE_42", "--first"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("launch error leaked %q: %q", secret, err.Error())
		}
	}
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("adapter unexpectedly spawned after dependency loss: %v", statErr)
	}
}

func TestRunRejectsColonInArtelctlDirBeforeSpawn(t *testing.T) {
	requireSystemEnvBinary(t)
	root := t.TempDir()
	workspace := filepath.Join(root, "ws")
	marker := filepath.Join(root, "evil-node.marker")
	// Plant a decoy bin/node inside the workspace that would run if relative "bin" entered PATH.
	writeLaunchFixtureFile(t, filepath.Join(workspace, "bin", "node"), "#!/bin/sh\nprintf ran > '"+marker+"'\nexit 0\n", 0o700)
	adapter := writeLaunchFixtureFile(t, filepath.Join(root, "adapter"), "#!/usr/bin/env node\n", 0o700)
	relArtelctl := writeLaunchFixtureFile(t, filepath.Join(root, "artel:bin", "artelctl"), "synthetic-ctl", 0o700)
	absArtelctl := writeLaunchFixtureFile(t, filepath.Join(root, "artel:", "extra", "artelctl"), "synthetic-ctl", 0o700)

	for _, tc := range []struct {
		name, artelctl string
	}{
		{"relative_segment_after_colon", relArtelctl},
		{"absolute_segment_after_colon", absArtelctl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			obs, err := Run(ctx, Turn{
				Profile:     Profile{Command: []string{adapter}, Home: t.TempDir(), Model: "m"},
				Workspace:   workspace,
				Participant: "developer",
				Prompt:      "must not spawn",
				Artelctl:    tc.artelctl,
			})
			if err == nil || obs.FailureKind != FailureSpawn || obs.PromptStarted || obs.SetupRetryable {
				t.Fatalf("expected FailureSpawn before launch, got obs=%+v err=%v", obs, err)
			}
			assertLaunchError(t, err, "launch_path_invalid", root, tc.artelctl, workspace, "artel:bin", "artel:")
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("workspace decoy bin/node unexpectedly ran: %v", statErr)
			}
		})
	}
}
