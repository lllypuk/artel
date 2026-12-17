package acp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func assertOptStr(t *testing.T, name string, got *string, want string, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %q", name, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s: want %q, got %v", name, want, got)
	}
}

func assertOptInt64(t *testing.T, name string, got *int64, want int64, wantOK bool) {
	t.Helper()
	if !wantOK {
		if got != nil {
			t.Fatalf("%s: want nil, got %d", name, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s: want %d, got %v", name, want, got)
	}
}

func TestRecognizeAdapterAndSafeIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"codex-acp", AdapterCodex, true},
		{"  @agentclientprotocol/codex-acp ", AdapterCodex, true},
		{"Antigravity ACP Server", AdapterAgy, true},
		{"agy-acp", AdapterAgy, true},
		{"openma-pi-acp", AdapterPi, true},
		{"@openma/pi-acp", AdapterPi, true},
		{"claude-agent-acp", AdapterClaude, true},
		{"  @agentclientprotocol/claude-agent-acp ", AdapterClaude, true},
		{"@zed-industries/claude-agent-acp", AdapterClaude, true},
		{"claude-code-acp", AdapterClaude, true},
		{"@zed-industries/claude-code-acp", AdapterClaude, true},
		{"claude", "", false},
		{"claude-code", "", false},
		{"claude-sonnet-4-5", "", false},
		{"anthropic/claude-sonnet-4-5", "", false},
		{"/usr/bin/claude-agent-acp", "", false},
		{"/usr/bin/codex-acp", "", false},
		{"custom-unknown-agent", "", false},
		{"", "", false},
	} {
		assertOptStr(t, "RecognizeAdapter("+tc.in+")", RecognizeAdapter(tc.in), tc.want, tc.ok)
	}

	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"1.5.28", true},
		{"0.175.0", true},
		{"2.13.0-beta.1+build.4", true},
		{"1", true},
		{"", false},
		{"v1.5.28", false},
		{"1..2", false},
		{"1.2.3.4.5", false},
		{"1.0/bad", false},
		{"1.0 bad", false},
		{"1.0-", false},
		{"1.0+", false},
	} {
		assertOptStr(t, "SafeVersion("+tc.in+")", SafeVersion(tc.in), tc.in, tc.ok)
	}

	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"end_turn", true},
		{"max_tokens", true},
		{"max_turn_requests", true},
		{"refusal", true},
		{"cancelled", true},
		{"unknown_reason", false},
		{"", false},
	} {
		assertOptStr(t, "SafeStopReason("+tc.in+")", SafeStopReason(tc.in), tc.in, tc.ok)
	}

	p1 := Profile{Command: []string{"/opt/bin/pi"}, Home: "/private/home", Model: "anthropic/claude-sonnet-4-5", Level: &Level{ID: "thinking", Value: "high"}}
	meta1 := p1.SafeMeta("/workspace/repo")
	if len(meta1.Key) != 64 {
		t.Fatalf("unexpected profile key %q", meta1.Key)
	}
	assertOptStr(t, "SafeMeta.Model", meta1.Model, "anthropic/claude-sonnet-4-5", true)
	assertOptStr(t, "SafeMeta.LevelID", meta1.LevelID, "thinking", true)
	assertOptStr(t, "SafeMeta.LevelValue", meta1.LevelValue, "high", true)

	pBad := Profile{Command: []string{"/opt/bin/x"}, Home: "/private/home", Model: "/etc/secret/model", Level: &Level{ID: "a/b", Value: "high"}}
	metaBad := pBad.SafeMeta("/workspace/repo")
	assertOptStr(t, "SafeMeta.BadModel", metaBad.Model, "", false)
	assertOptStr(t, "SafeMeta.BadLevelID", metaBad.LevelID, "", false)
	assertOptStr(t, "SafeMeta.BadLevelValue", metaBad.LevelValue, "", false)

	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"default", true},
		{"sonnet[1m]", true},
		{"opus[1m]", true},
		{"claude-opus-4-6[1m]", true},
		{"anthropic/claude-opus-4-6[1m]", true},
		{"claude-sonnet-4-5@20250929", true},
		{"anthropic.claude-sonnet-4-5-20250929-v1:0", true},
		{"/etc/secret/model", false},
		{"a/b/c", false},
		{"sonnet[]", false},
		{"sonnet[1m", false},
		{"sonnet[1m][2m]", false},
		{"[1m]", false},
		{"sonnet[bad/path]", false},
		{"sonnet [1m]", false},
		{"sonnet..1m", false},
	} {
		assertOptStr(t, "SafeModel("+tc.in+")", SafeModel(tc.in), tc.in, tc.ok)
	}
}

func TestUsageParsersDistinguishZeroFromUnknownAndRejectMalformed(t *testing.T) {
	assertOptInt64(t, "zero", parseNonNegInt(json.RawMessage(`0`)), 0, true)
	assertOptInt64(t, "positive", parseNonNegInt(json.RawMessage(`42`)), 42, true)
	for _, raw := range []string{``, `null`, `-1`, `1.5`, `"5"`, `true`} {
		assertOptInt64(t, "bad("+raw+")", parseNonNegInt(json.RawMessage(raw)), 0, false)
	}

	if c := parseCost(json.RawMessage(`{"amount":0,"currency":"USD"}`)); c == nil || c.Amount != 0 || c.Currency != "USD" {
		t.Fatalf("expected valid zero cost, got %+v", c)
	}
	for _, raw := range []string{``, `null`, `{"amount":-0.1,"currency":"USD"}`, `{"amount":"1.2","currency":"USD"}`, `{"amount":1.2,"currency":"usd"}`, `{"amount":1.2}`} {
		if c := parseCost(json.RawMessage(raw)); c != nil {
			t.Fatalf("expected nil cost for %s, got %+v", raw, c)
		}
	}

	u, explicit := parsePromptUsage(json.RawMessage(`{"inputTokens":12,"outputTokens":0,"totalTokens":null}`), json.RawMessage(`{"amount":0.05,"currency":"USD"}`))
	if !explicit || u.Cost == nil || u.Cost.Amount != 0.05 || u.Cost.Currency != "USD" {
		t.Fatalf("expected top-level fallback cost, got %+v explicit=%v", u.Cost, explicit)
	}
	assertOptInt64(t, "inputTokens", u.InputTokens, 12, true)
	assertOptInt64(t, "outputTokens", u.OutputTokens, 0, true)
	assertOptInt64(t, "totalTokens", u.TotalTokens, 0, false)
	assertOptInt64(t, "modelCalls", u.ModelCalls, 0, false)
}

func TestParseUsageUpdateCostRequiresExactSessionID(t *testing.T) {
	if c := parseUsageUpdateCost(json.RawMessage(`{"sessionId":"s1","update":{"sessionUpdate":"usage_update","cost":{"amount":0.25,"currency":"USD"}}}`), "s1"); c == nil || c.Amount != 0.25 || c.Currency != "USD" {
		t.Fatalf("expected valid matching cost, got %+v", c)
	}
	for _, tc := range []struct {
		name, expected, raw string
	}{
		{"missing sessionId", "s1", `{"update":{"sessionUpdate":"usage_update","cost":{"amount":0.25,"currency":"USD"}}}`},
		{"empty sessionId", "s1", `{"sessionId":"","update":{"sessionUpdate":"usage_update","cost":{"amount":0.25,"currency":"USD"}}}`},
		{"mismatched sessionId", "s1", `{"sessionId":"s2","update":{"sessionUpdate":"usage_update","cost":{"amount":0.25,"currency":"USD"}}}`},
		{"empty expected session", "", `{"sessionId":"s1","update":{"sessionUpdate":"usage_update","cost":{"amount":0.25,"currency":"USD"}}}`},
	} {
		if c := parseUsageUpdateCost(json.RawMessage(tc.raw), tc.expected); c != nil {
			t.Fatalf("%s: expected nil cost, got %+v", tc.name, c)
		}
	}
}

func TestRunContextOnlyAndPartialUsage(t *testing.T) {
	t.Run("context-only usage_update yields unknown token usage", func(t *testing.T) {
		turn := fixtureTurn(t, "usage-context-only", "developer")
		turn.BeforePrompt = func(string, SessionInfo) error { return nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Adapter", obs.Adapter, AdapterAgy, true)
		assertOptStr(t, "AdapterVersion", obs.AdapterVersion, "1.5.28", true)
		assertOptStr(t, "StopReason", obs.StopReason, "end_turn", true)
		if !obs.PromptStarted || !obs.PromptFinished || obs.SessionReused || obs.ExplicitTurnCost || obs.SessionCost != nil {
			t.Fatalf("unexpected observation: %+v", obs)
		}
		assertOptInt64(t, "InputTokens", obs.Usage.InputTokens, 0, false)
		assertOptInt64(t, "TotalTokens", obs.Usage.TotalTokens, 0, false)
		assertOptInt64(t, "ModelCalls", obs.Usage.ModelCalls, 0, false)
	})

	t.Run("partial usage distinguishes zero and preserves session/load cost baseline", func(t *testing.T) {
		turn := fixtureTurn(t, "usage-partial", "coordinator")
		var sessionID string
		turn.BeforePrompt = func(s string, _ SessionInfo) error { sessionID = s; return nil }
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		first, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Adapter", first.Adapter, AdapterCodex, true)
		assertOptStr(t, "AdapterVersion", first.AdapterVersion, "2.13.0", true)
		assertOptInt64(t, "InputTokens", first.Usage.InputTokens, 100, true)
		assertOptInt64(t, "OutputTokens", first.Usage.OutputTokens, 0, true)
		assertOptInt64(t, "CachedReadTokens", first.Usage.CachedReadTokens, 0, false)
		assertOptInt64(t, "ModelCalls", first.Usage.ModelCalls, 0, false)
		if first.SessionReused || first.PrePromptSessionCost != nil || first.SessionCost == nil || first.SessionCost.Amount != 0.12 {
			t.Fatalf("unexpected first cost observation: %+v", first)
		}

		turn.PreviousSession = sessionID
		second, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		if !second.SessionReused || second.PrePromptSessionCost == nil || second.PrePromptSessionCost.Amount != 0.12 || second.SessionCost == nil || second.SessionCost.Amount != 0.27 {
			t.Fatalf("unexpected resumed cost observation: %+v", second)
		}
		assertOptInt64(t, "ModelCalls", second.Usage.ModelCalls, 2, true)
		assertOptInt64(t, "ThoughtTokens", second.Usage.ThoughtTokens, 5, true)
	})
}

func TestRunClaudeAdapterMetricsAndNonInference(t *testing.T) {
	t.Run("claude-agent-acp records observed metrics and preserves omitted fields", func(t *testing.T) {
		turn := fixtureTurn(t, "usage-claude", "developer")
		var sessionID string
		turn.BeforePrompt = func(s string, info SessionInfo) error {
			sessionID = s
			assertOptStr(t, "BeforePrompt.Adapter", info.Adapter, AdapterClaude, true)
			assertOptStr(t, "BeforePrompt.AdapterVersion", info.AdapterVersion, "0.21.0", true)
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		first, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Adapter", first.Adapter, AdapterClaude, true)
		assertOptStr(t, "AdapterVersion", first.AdapterVersion, "0.21.0", true)
		assertOptStr(t, "StopReason", first.StopReason, "end_turn", true)
		assertOptInt64(t, "InputTokens", first.Usage.InputTokens, 120, true)
		assertOptInt64(t, "OutputTokens", first.Usage.OutputTokens, 45, true)
		assertOptInt64(t, "CachedReadTokens", first.Usage.CachedReadTokens, 300, true)
		assertOptInt64(t, "CachedWriteTokens", first.Usage.CachedWriteTokens, 50, true)
		assertOptInt64(t, "ModelCalls", first.Usage.ModelCalls, 0, false)
		assertOptInt64(t, "ThoughtTokens", first.Usage.ThoughtTokens, 0, false)
		assertOptInt64(t, "TotalTokens", first.Usage.TotalTokens, 0, false)
		if first.SessionReused || first.ExplicitTurnCost || first.SessionCost == nil || first.SessionCost.Amount != 0.08 || first.SessionCost.Currency != "USD" {
			t.Fatalf("unexpected first claude cost observation: %+v", first)
		}

		turn.PreviousSession = sessionID
		second, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Second.Adapter", second.Adapter, AdapterClaude, true)
		if !second.SessionReused || second.PrePromptSessionCost == nil || second.PrePromptSessionCost.Amount != 0.08 || second.SessionCost != nil || second.ExplicitTurnCost {
			t.Fatalf("unexpected second claude cost observation: %+v", second)
		}
		assertOptInt64(t, "Second.InputTokens", second.Usage.InputTokens, 0, false)
		assertOptInt64(t, "Second.OutputTokens", second.Usage.OutputTokens, 0, false)
		assertOptInt64(t, "Second.TotalTokens", second.Usage.TotalTokens, 0, false)
		assertOptInt64(t, "Second.ModelCalls", second.Usage.ModelCalls, 0, false)
	})

	t.Run("bare claude agentInfo and claude model stay unknown", func(t *testing.T) {
		turn := fixtureTurn(t, "usage-bare-claude", "developer")
		turn.Profile.Model = "claude-sonnet-4-5"
		turn.BeforePrompt = func(string, SessionInfo) error { return nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Adapter", obs.Adapter, "", false)
		assertOptStr(t, "AdapterVersion", obs.AdapterVersion, "", false)
		meta := turn.Profile.SafeMeta(turn.Workspace)
		assertOptStr(t, "SafeMeta.Model", meta.Model, "claude-sonnet-4-5", true)
	})
}

func TestRunMalformedUsageAndNonEndTurn(t *testing.T) {
	t.Run("malformed agentInfo and usage never fail a valid turn", func(t *testing.T) {
		turn := fixtureTurn(t, "usage-malformed", "developer")
		turn.BeforePrompt = func(string, SessionInfo) error { return nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil {
			t.Fatal(err)
		}
		assertOptStr(t, "Adapter", obs.Adapter, "", false)
		assertOptStr(t, "AdapterVersion", obs.AdapterVersion, "", false)
		assertOptInt64(t, "InputTokens", obs.Usage.InputTokens, 0, false)
		assertOptInt64(t, "OutputTokens", obs.Usage.OutputTokens, 0, false)
		assertOptInt64(t, "CachedReadTokens", obs.Usage.CachedReadTokens, 0, true)
		assertOptInt64(t, "TotalTokens", obs.Usage.TotalTokens, 0, false)
		assertOptInt64(t, "ModelCalls", obs.Usage.ModelCalls, 0, false)
		if obs.Usage.Cost != nil || obs.SessionCost != nil {
			t.Fatalf("invalid cost persisted: %+v", obs)
		}
	})

	t.Run("non-end-turn records FailureNonEndTurn and StopReason", func(t *testing.T) {
		turn := fixtureTurn(t, "non-end-turn", "developer")
		turn.BeforePrompt = func(string, SessionInfo) error { return nil }
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err == nil || errors.Is(err, errWire) {
			t.Fatalf("expected non-end-turn error, got %v", err)
		}
		assertOptStr(t, "Adapter", obs.Adapter, AdapterPi, true)
		assertOptStr(t, "StopReason", obs.StopReason, "max_tokens", true)
		if obs.FailureKind != FailureNonEndTurn || !obs.PromptFinished {
			t.Fatalf("unexpected non-end-turn observation: %+v", obs)
		}
		assertOptInt64(t, "InputTokens", obs.Usage.InputTokens, 42, true)
		assertOptInt64(t, "OutputTokens", obs.Usage.OutputTokens, 17, true)
		assertOptInt64(t, "ModelCalls", obs.Usage.ModelCalls, 1, true)
	})
}
