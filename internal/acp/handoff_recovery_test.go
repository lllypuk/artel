package acp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const handoffRecoveryConfigOptions = `[{"id":"model","type":"select","currentValue":"m","options":[{"value":"m"}]}]`

func handoffRecoveryFeed(t *testing.T, o *handoffRecoveryObserver, method, raw string) {
	t.Helper()
	b := []byte(raw)
	f, err := decodeRPCFrame(b)
	if err != nil {
		t.Fatalf("decode fixture frame: %v", err)
	}
	o.observeFrame(method, f, b)
}

func handoffRecoveryPromptUpdate(t *testing.T, o *handoffRecoveryObserver, sessionID, update string) {
	t.Helper()
	raw := fmt.Sprintf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":%q,"update":%s}}`, sessionID, update)
	handoffRecoveryFeed(t, o, "session/prompt", raw)
}

func handoffRecoveryPromptResult(t *testing.T, o *handoffRecoveryObserver, result string) {
	t.Helper()
	handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":4,"result":`+result+`}`)
}

func handoffRecoveryPrime(t *testing.T, complete bool, sessionID string) *handoffRecoveryObserver {
	t.Helper()
	o := newHandoffRecoveryObserver(complete)
	o.observeRequest("initialize", object{})
	handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"name":"codex-acp","version":"2.13.0"}}}`)
	o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
	handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":%q,"configOptions":%s}}`, sessionID, handoffRecoveryConfigOptions))
	o.observeRequest("session/set_config_option", object{"sessionId": sessionID, "configId": "model", "value": "m"})
	handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":3,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
	o.observeRequest("session/prompt", object{"sessionId": sessionID, "prompt": []object{{"type": "text", "text": "local fixture"}}})
	return o
}

func TestHandoffRecoveryObserverClearSequenceAndCompleteness(t *testing.T) {
	t.Run("complete clean sequence is clear", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceClear {
			t.Fatalf("clearance=%v want clear", got)
		}
	})

	t.Run("zero calls are clear only with complete contract", func(t *testing.T) {
		trusted := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptResult(t, trusted, `{"stopReason":"end_turn"}`)
		if got := trusted.clearance(); got != HandoffClearanceClear {
			t.Fatalf("trusted zero-call clearance=%v want clear", got)
		}
		untrusted := handoffRecoveryPrime(t, false, "s1")
		handoffRecoveryPromptResult(t, untrusted, `{"stopReason":"end_turn"}`)
		if got := untrusted.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("untrusted zero-call clearance=%v want unknown", got)
		}
	})

	t.Run("completed calls without trusted contract stay unknown", func(t *testing.T) {
		o := handoffRecoveryPrime(t, false, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("untrusted clearance=%v want unknown", got)
		}
	})

	t.Run("benign updates preserve clear", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"x"}}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"usage_update","cost":{"amount":0.01,"currency":"USD"}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceClear {
			t.Fatalf("clearance=%v want clear", got)
		}
	})
}

func TestHandoffRecoveryObserverDenialMatrix(t *testing.T) {
	t.Run("cancelled permission request is denied and sticky", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("explicit approved false is denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","approved":false}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("permission request without approved field is still denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("approved false in prompt result is denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn","approved":false}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("foreign session permission request is not clear", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"other","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})
}

func TestHandoffRecoveryObserverAmbiguityMatrix(t *testing.T) {
	cases := []struct {
		name   string
		update string
	}{
		{"incomplete call", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`},
		{"failed call", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}`},
		{"unknown update", `{"sessionUpdate":"future_handoff_operation","toolCallId":"c1","status":"completed"}`},
		{"foreign session", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`},
		{"duplicate call id", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`},
		{"update without call", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`},
		{"bad status", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"queued"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := handoffRecoveryPrime(t, true, "s1")
			if tc.name == "foreign session" {
				handoffRecoveryPromptUpdate(t, o, "other", tc.update)
			} else {
				handoffRecoveryPromptUpdate(t, o, "s1", tc.update)
				if tc.name == "duplicate call id" {
					handoffRecoveryPromptUpdate(t, o, "s1", tc.update)
				}
			}
			// A later clean completed frame must not erase the ambiguity.
			handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c2","kind":"execute","status":"in_progress"}`)
			handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c2","status":"completed"}`)
			handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
			if got := o.clearance(); got != HandoffClearanceUnknown {
				t.Fatalf("clearance=%v want unknown", got)
			}
		})
	}

	t.Run("duplicate tracked JSON key", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","status":"failed"}}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("noncanonical tracked JSON key", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","Status":"in_progress"}}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("tool status regression", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"pending"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("non-end-turn stop reasons are unknown", func(t *testing.T) {
		for _, stop := range []string{"refusal", "max_tokens"} {
			o := handoffRecoveryPrime(t, true, "s1")
			handoffRecoveryPromptResult(t, o, fmt.Sprintf(`{"stopReason":%q}`, stop))
			if got := o.clearance(); got != HandoffClearanceUnknown {
				t.Fatalf("%s clearance=%v want unknown", stop, got)
			}
		}
	})
}

func TestHandoffRecoveryObserverLoadHistoryAndFallback(t *testing.T) {
	t.Run("load history is not counted as new calls", func(t *testing.T) {
		o := newHandoffRecoveryObserver(true)
		o.observeRequest("initialize", object{})
		handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"name":"codex-acp","version":"2.13.0"}}}`)
		o.observeRequest("session/load", object{"cwd": "/workspace", "sessionId": "s-load"})
		handoffRecoveryFeed(t, o, "session/load", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s-load","update":{"sessionUpdate":"tool_call","toolCallId":"history-open","kind":"edit","status":"in_progress"}}}`)
		handoffRecoveryFeed(t, o, "session/load", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s-load","update":{"sessionUpdate":"tool_call_update","toolCallId":"history-failed","kind":"edit","status":"failed"}}}`)
		handoffRecoveryFeed(t, o, "session/load", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"configOptions":%s}}`, handoffRecoveryConfigOptions))
		o.observeRequest("session/set_config_option", object{"sessionId": "s-load", "configId": "model", "value": "m"})
		handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":3,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
		o.observeRequest("session/prompt", object{"sessionId": "s-load", "prompt": []object{{"type": "text", "text": "local fixture"}}})
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceClear {
			t.Fatalf("clearance=%v want clear", got)
		}
	})

	t.Run("load fallback negotiation is unknown even when prompt is clean", func(t *testing.T) {
		o := newHandoffRecoveryObserver(true)
		o.observeRequest("initialize", object{})
		handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"name":"codex-acp","version":"2.13.0"}}}`)
		o.observeRequest("session/load", object{"cwd": "/workspace", "sessionId": "s-load"})
		handoffRecoveryFeed(t, o, "session/load", `{"jsonrpc":"2.0","id":2,"error":{"code":-32001,"message":"synthetic unavailable session"}}`)
		o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
		handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"result":{"sessionId":"s-new","configOptions":%s}}`, handoffRecoveryConfigOptions))
		o.observeRequest("session/set_config_option", object{"sessionId": "s-new", "configId": "model", "value": "m"})
		handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":4,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
		o.observeRequest("session/prompt", object{"sessionId": "s-new", "prompt": []object{{"type": "text", "text": "local fixture"}}})
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("fallback does not erase earlier denial", func(t *testing.T) {
		o := newHandoffRecoveryObserver(true)
		o.observeRequest("initialize", object{})
		handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true},"agentInfo":{"name":"codex-acp","version":"2.13.0"}}}`)
		o.observeRequest("session/load", object{"cwd": "/workspace", "sessionId": "s-load"})
		handoffRecoveryFeed(t, o, "session/load", `{"jsonrpc":"2.0","id":2,"error":{"code":-32001,"message":"synthetic unavailable session"}}`)
		o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
		handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"result":{"sessionId":"s-new","configOptions":%s}}`, handoffRecoveryConfigOptions))
		o.observeRequest("session/set_config_option", object{"sessionId": "s-new", "configId": "model", "value": "m"})
		handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":4,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
		o.observeRequest("session/prompt", object{"sessionId": "s-new", "prompt": []object{{"type": "text", "text": "local fixture"}}})
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s-new","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})
}

func TestHandoffRecoveryDefaultsAndBounds(t *testing.T) {
	t.Run("zero observation defaults to unknown", func(t *testing.T) {
		var obs TurnObservation
		if obs.HandoffClearance != HandoffClearanceUnknown || obs.HandoffClearance.String() != "unknown" {
			t.Fatalf("unexpected default clearance %v", obs.HandoffClearance)
		}
		if (&handoffRecoveryObserver{}).clearance() != HandoffClearanceUnknown {
			t.Fatal("zero observer must be unknown")
		}
	})

	t.Run("restart does not inherit an earlier clearance", func(t *testing.T) {
		previous := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, previous, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		if previous.clearance() != HandoffClearanceDenied {
			t.Fatalf("previous clearance=%v want denied", previous.clearance())
		}
		// Task 1 keeps no durable observation, so a new run after a
		// restart starts with the default unknown result.
		if restarted := newHandoffRecoveryObserver(true); restarted.clearance() != HandoffClearanceUnknown {
			t.Fatalf("restarted clearance=%v want unknown", restarted.clearance())
		}
	})

	t.Run("call limit overflow is unknown", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		for i := range maxHandoffRecoveryCalls {
			o.calls[fmt.Sprintf("filled-%d", i)] = handoffCallState{status: "completed", terminal: true}
		}
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"overflow","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("oversized call id is unknown", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		id := strings.Repeat("x", maxHandoffRecoveryCallIDBytes+1)
		handoffRecoveryPromptUpdate(t, o, "s1", fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":%q,"kind":"execute","status":"in_progress"}`, id))
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("tool kind conflict is unknown", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"edit","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","kind":"execute","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})
}

func TestHandoffRecoveryClientFixtureOutcomes(t *testing.T) {
	t.Run("fallback denial survives session fallback", func(t *testing.T) {
		turn := fixtureTurn(t, "handoff-fallback-denied", "developer")
		turn.PreviousSession = "developer-prev"
		turn.HandoffSignalComplete = true
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil || !obs.PromptFinished || obs.StopReason == nil || *obs.StopReason != "end_turn" {
			t.Fatalf("fallback prompt failed: obs=%+v err=%v", obs, err)
		}
		if obs.HandoffClearance != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", obs.HandoffClearance)
		}
	})

	t.Run("fallback clean turn is not clear", func(t *testing.T) {
		turn := fixtureTurn(t, "handoff-fallback-clean", "developer")
		turn.PreviousSession = "developer-prev"
		turn.HandoffSignalComplete = true
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil || !obs.PromptFinished || obs.HandoffClearance != HandoffClearanceUnknown {
			t.Fatalf("fallback clean turn: obs=%+v err=%v", obs, err)
		}
	})

	t.Run("approved false fixture is denied without changing RPC success", func(t *testing.T) {
		turn := fixtureTurn(t, "handoff-approved-false", "developer")
		turn.HandoffSignalComplete = true
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil || !obs.PromptFinished || obs.StopReason == nil || *obs.StopReason != "end_turn" || obs.HandoffClearance != HandoffClearanceDenied {
			t.Fatalf("approved false turn: obs=%+v err=%v", obs, err)
		}
	})

	t.Run("load history fixture stays clear when prompt has no new calls", func(t *testing.T) {
		turn := fixtureTurn(t, "handoff-load-history", "developer")
		turn.PreviousSession = "developer-prev"
		turn.HandoffSignalComplete = true
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		obs, err := Run(ctx, turn)
		if err != nil || !obs.SessionReused || obs.HandoffClearance != HandoffClearanceClear {
			t.Fatalf("load history turn: obs=%+v err=%v", obs, err)
		}
	})
}

func TestHandoffRecoveryClientFailureOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		wantFailure string
		timeout     time.Duration
	}{
		{"refusal", "handoff-refusal", FailureNonEndTurn, 5 * time.Second},
		{"max_tokens", "handoff-max-tokens", FailureNonEndTurn, 5 * time.Second},
		{"rpc error", "handoff-rpc-error", FailureRPCError, 5 * time.Second},
		{"wire error", "handoff-wire-error", FailureWireError, 5 * time.Second},
		{"timeout", "handoff-hang", FailureTimeout, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := fixtureTurn(t, tc.mode, "developer")
			turn.HandoffSignalComplete = true
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			obs, err := Run(ctx, turn)
			if err == nil {
				t.Fatalf("expected failure for %s, got nil", tc.name)
			}
			if obs.FailureKind != tc.wantFailure {
				t.Fatalf("FailureKind=%q want %q (err=%v)", obs.FailureKind, tc.wantFailure, err)
			}
			if obs.HandoffClearance == HandoffClearanceClear {
				t.Fatalf("failed %s must not be clear: %+v", tc.name, obs)
			}
		})
	}
}
