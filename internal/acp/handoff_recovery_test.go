package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

	t.Run("foreign session permission request is still denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"other","toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("missing session permission request is still denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"toolCall":{"toolCallId":"c1"},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("case-folded rawInput keys do not hide cancelled permission", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"toolCallId":"c1","rawInput":{"PATH":"/bin","Path":"/usr/bin"}},"options":[{"optionId":"allow","kind":"allow_once","name":"Allow"}]}}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("malformed permission envelope is still denied", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":9,"method":"session/request_permission","result":null,"params":{"sessionId":"s1","toolCall":{"toolCallId":"c1"},"options":[]}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("approved false survives strict rejection of unrelated update data", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","approved":false,"rawInput":{"PATH":"/bin","Path":"/usr/bin"}}}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})

	t.Run("approved false survives ambiguous prompt result envelope", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn","stopReason":"refusal","approved":false}}`)
		if got := o.clearance(); got != HandoffClearanceDenied {
			t.Fatalf("clearance=%v want denied", got)
		}
	})
}

func TestHandoffRecoveryObserverAmbiguityMatrix(t *testing.T) {
	cases := []struct {
		name   string
		update string
		want   HandoffClearance
	}{
		{"incomplete call", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`, HandoffClearanceUnknown},
		{"failed call", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}`, HandoffClearanceVeto},
		{"unknown update", `{"sessionUpdate":"future_handoff_operation","toolCallId":"c1","status":"completed"}`, HandoffClearanceUnknown},
		{"foreign session", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`, HandoffClearanceUnknown},
		{"duplicate call id", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`, HandoffClearanceUnknown},
		{"update without call", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`, HandoffClearanceUnknown},
		{"bad status", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"queued"}`, HandoffClearanceUnknown},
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
			if got := o.clearance(); got != tc.want {
				t.Fatalf("clearance=%v want %v", got, tc.want)
			}
		})
	}

	t.Run("failed tool update vetoes even without complete contract", func(t *testing.T) {
		o := handoffRecoveryPrime(t, false, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceVeto {
			t.Fatalf("clearance=%v want veto", got)
		}
	})

	t.Run("ambiguous terminal stopReason vetoes recovery", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":4,"result":{"stopReason":"refusal","stopReason":"end_turn"}}`)
		if got := o.clearance(); got != HandoffClearanceVeto {
			t.Fatalf("clearance=%v want veto", got)
		}
	})

	t.Run("noncanonical terminal stopReason key vetoes recovery", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","id":4,"result":{"StopReason":"end_turn"}}`)
		if got := o.clearance(); got != HandoffClearanceVeto {
			t.Fatalf("clearance=%v want veto", got)
		}
	})

	t.Run("duplicate tracked JSON key with failed status vetoes recovery", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
		handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","status":"failed"}}}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceVeto {
			t.Fatalf("clearance=%v want veto", got)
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

// Observable failure: an explicit failed tool_call or tool_call_update from the
// current turn could be recorded only after strict payload validation and call
// tracking, letting a strict-rejected frame, untracked call, or unconfirmed
// session yield recoverable unknown instead of a veto.
func TestHandoffRecoveryObserverFailedToolLenientVeto(t *testing.T) {
	type failedToolCase struct {
		name  string
		fresh bool
		feed  func(t *testing.T, o *handoffRecoveryObserver)
	}
	cases := []failedToolCase{
		{
			name: "case-folded rawOutput keys fail strict validation but still veto",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed","rawOutput":{"PATH":"/bin","Path":"/usr/bin"}}`)
			},
		},
		{
			name: "duplicate status keys completed and failed veto",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
				handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","status":"failed"}}}`)
			},
		},
		{
			name: "excessively nested rawOutput fails strict validation but still vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				deep := strings.Repeat(`{"x":`, maxStrictJSONDepth+4) + `"y"` + strings.Repeat(`}`, maxStrictJSONDepth+4)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed","rawOutput":`+deep+`}`)
			},
		},
		{
			name: "noncanonical status key with failed value vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","Status":"failed"}`)
			},
		},
		{
			name: "untracked failed tool update vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"missing","status":"failed"}`)
			},
		},
		{
			name: "duplicate call id with failed status vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}`)
			},
		},
		{
			name: "failed update after terminal call vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed"}`)
			},
		},
		{
			name: "failed call at tracking limit vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				for i := range maxHandoffRecoveryCalls {
					o.calls[fmt.Sprintf("filled-%d", i)] = handoffCallState{status: "completed", terminal: true}
				}
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"overflow","kind":"execute","status":"failed"}`)
			},
		},
		{
			name: "failed update with missing toolCallId vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","status":"failed"}`)
			},
		},
		{
			name: "failed call with oversized toolCallId vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				id := strings.Repeat("x", maxHandoffRecoveryCallIDBytes+1)
				handoffRecoveryPromptUpdate(t, o, "s1", fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":%q,"kind":"execute","status":"failed"}`, id))
			},
		},
		{
			name: "failed update with conflicting kind vetoes",
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"edit","status":"in_progress"}`)
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","kind":"execute","status":"failed"}`)
			},
		},
		{
			name:  "failed update with unconfirmed session metadata vetoes",
			fresh: true,
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				o.observeRequest("initialize", object{})
				handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`)
				o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
				// The RPC client accepts this response, but duplicate keys fail
				// strict session confirmation.
				handoffRecoveryFeed(t, o, "session/new", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1","sessionId":"s1","configOptions":`+handoffRecoveryConfigOptions+`}}`)
				o.observeRequest("session/set_config_option", object{"sessionId": "s1", "configId": "model", "value": "m"})
				handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":3,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
				o.observeRequest("session/prompt", object{"sessionId": "s1", "prompt": []object{{"type": "text", "text": "local fixture"}}})
				handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}`)
			},
		},
		{
			name:  "failed tool call during setup vetoes",
			fresh: true,
			feed: func(t *testing.T, o *handoffRecoveryObserver) {
				o.observeRequest("initialize", object{})
				handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`)
				o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
				handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s1","configOptions":%s}}`, handoffRecoveryConfigOptions))
				o.observeRequest("session/set_config_option", object{"sessionId": "s1", "configId": "model", "value": "m"})
				handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}}}`)
				handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":3,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
				o.observeRequest("session/prompt", object{"sessionId": "s1", "prompt": []object{{"type": "text", "text": "local fixture"}}})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := handoffRecoveryPrime(t, false, "s1")
			if tc.fresh {
				o = newHandoffRecoveryObserver(false)
			}
			tc.feed(t, o)
			// A later clean completed frame and end_turn must not erase the veto.
			handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call","toolCallId":"c2","kind":"execute","status":"in_progress"}`)
			handoffRecoveryPromptUpdate(t, o, "s1", `{"sessionUpdate":"tool_call_update","toolCallId":"c2","status":"completed"}`)
			handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
			if got := o.clearance(); got != HandoffClearanceVeto {
				t.Fatalf("clearance=%v want veto", got)
			}
		})
	}

	t.Run("foreign session failed update is not attributed to this turn", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryPromptUpdate(t, o, "other", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"failed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown", got)
		}
	})

	t.Run("session/load history failed status is not veto evidence", func(t *testing.T) {
		o := newHandoffRecoveryObserver(true)
		o.observeRequest("initialize", object{})
		handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`)
		o.observeRequest("session/load", object{"cwd": "/workspace", "sessionId": "s-load"})
		handoffRecoveryFeed(t, o, "session/load", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s-load","update":{"sessionUpdate":"tool_call","toolCallId":"history","kind":"edit","status":"failed","rawOutput":{"PATH":"/bin","Path":"/usr/bin"}}}}`)
		handoffRecoveryFeed(t, o, "session/load", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"configOptions":%s}}`, handoffRecoveryConfigOptions))
		o.observeRequest("session/set_config_option", object{"sessionId": "s-load", "configId": "model", "value": "m"})
		handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":3,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
		o.observeRequest("session/prompt", object{"sessionId": "s-load", "prompt": []object{{"type": "text", "text": "local fixture"}}})
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceUnknown {
			t.Fatalf("clearance=%v want unknown (strict rejection without veto)", got)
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

func handoffRecoveryMalformedLoadFallback(t *testing.T, configOptions string) *handoffRecoveryObserver {
	t.Helper()
	o := newHandoffRecoveryObserver(true)
	o.observeRequest("initialize", object{})
	handoffRecoveryFeed(t, o, "initialize", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`)
	o.observeRequest("session/load", object{"cwd": "/workspace", "sessionId": "s-load"})
	handoffRecoveryFeed(t, o, "session/load", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s-load","configOptions":%s}}`, configOptions))
	if !o.sessionConfirmed || o.sessionID != "s-load" {
		t.Fatalf("load response should initially confirm old session, confirmed=%v id=%q", o.sessionConfirmed, o.sessionID)
	}
	o.observeRequest("session/new", object{"cwd": "/workspace", "mcpServers": []object{}})
	if o.sessionConfirmed || o.sessionID != "" {
		t.Fatalf("fallback did not clear stale session attribution: confirmed=%v id=%q", o.sessionConfirmed, o.sessionID)
	}
	handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"result":{"sessionId":"s-new","configOptions":%s}}`, handoffRecoveryConfigOptions))
	if !o.sessionConfirmed || o.sessionID != "s-new" {
		t.Fatalf("new session not attributed: confirmed=%v id=%q", o.sessionConfirmed, o.sessionID)
	}
	o.observeRequest("session/set_config_option", object{"sessionId": "s-new", "configId": "model", "value": "m"})
	handoffRecoveryFeed(t, o, "session/set_config_option", `{"jsonrpc":"2.0","id":4,"result":{"configOptions":`+handoffRecoveryConfigOptions+`}}`)
	o.observeRequest("session/prompt", object{"sessionId": "s-new", "prompt": []object{{"type": "text", "text": "local fixture"}}})
	return o
}

// Observable failure: a session/load result whose configOptions pass the
// observer's nonempty-array check but fail typed decoding confirmed the old
// session before the client fell back to session/new. Stale attribution then
// treated failed tool updates of the active session as foreign, leaving
// recovery admissible after a failed tool call.
func TestHandoffRecoveryObserverMalformedLoadFallbackAttribution(t *testing.T) {
	malformed := []struct{ name, options string }{
		{"number", `[1]`},
		{"string", `["bad"]`},
		{"object", `[{"id":1}]`},
	}
	failed := []struct {
		name string
		feed func(t *testing.T, o *handoffRecoveryObserver)
	}{
		{"strict failed update", func(t *testing.T, o *handoffRecoveryObserver) {
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed"}`)
		}},
		{"case-folded rawOutput failed update", func(t *testing.T, o *handoffRecoveryObserver) {
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed","rawOutput":{"PATH":"/bin","Path":"/usr/bin"}}`)
		}},
		{"case-folded status failed update", func(t *testing.T, o *handoffRecoveryObserver) {
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
			handoffRecoveryFeed(t, o, "session/prompt", `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s-new","update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","Status":"failed"}}}`)
		}},
	}
	for _, m := range malformed {
		for _, f := range failed {
			t.Run(m.name+"/"+f.name, func(t *testing.T) {
				o := handoffRecoveryMalformedLoadFallback(t, m.options)
				f.feed(t, o)
				handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
				if got := o.clearance(); got != HandoffClearanceVeto {
					t.Fatalf("clearance=%v want veto", got)
				}
			})
		}
		t.Run(m.name+"/clean fallback keeps new session attribution", func(t *testing.T) {
			o := handoffRecoveryMalformedLoadFallback(t, m.options)
			// A failed update from the discarded load session is foreign.
			handoffRecoveryPromptUpdate(t, o, "s-load", `{"sessionUpdate":"tool_call","toolCallId":"old","kind":"execute","status":"failed"}`)
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call","toolCallId":"c1","kind":"execute","status":"in_progress"}`)
			handoffRecoveryPromptUpdate(t, o, "s-new", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed"}`)
			handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
			if got := o.clearance(); got != HandoffClearanceUnknown {
				t.Fatalf("clearance=%v want unknown (fallback negotiation not clear, not veto)", got)
			}
			if !o.sessionConfirmed || o.sessionID != "s-new" {
				t.Fatalf("active session attribution=%q confirmed=%v want s-new", o.sessionID, o.sessionConfirmed)
			}
		})
	}

	t.Run("conflicting new session response clears stale confirmation", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		handoffRecoveryFeed(t, o, "session/new", fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"result":{"sessionId":"s2","configOptions":%s}}`, handoffRecoveryConfigOptions))
		if !o.sessionConfirmed || o.sessionID != "s2" {
			t.Fatalf("conflicting session response kept old attribution: confirmed=%v id=%q", o.sessionConfirmed, o.sessionID)
		}
		handoffRecoveryPromptUpdate(t, o, "s2", `{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"failed"}`)
		handoffRecoveryPromptResult(t, o, `{"stopReason":"end_turn"}`)
		if got := o.clearance(); got != HandoffClearanceVeto {
			t.Fatalf("clearance=%v want veto for active replacement session", got)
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

	t.Run("oversized tool kind is unknown", func(t *testing.T) {
		o := handoffRecoveryPrime(t, true, "s1")
		kind := strings.Repeat("k", maxHandoffRecoveryKindBytes+1)
		handoffRecoveryPromptUpdate(t, o, "s1", fmt.Sprintf(`{"sessionUpdate":"tool_call","toolCallId":"c1","kind":%q,"status":"in_progress"}`, kind))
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

func handoffRecoverySignalProcessState(t *testing.T, sig syscall.Signal) *os.ProcessState {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("import os, resource, signal\nresource.setrlimit(resource.RLIMIT_CORE, (0, 0))\nsignal.signal(signal.SIGPIPE, signal.SIG_DFL)\nos.kill(os.getpid(), %d)\n", int(sig))
	// #nosec G204 -- Fixed local python3 from PATH in an isolated signal fixture.
	err = exec.CommandContext(t.Context(), python, "-c", script).Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("signal %d fixture did not terminate by signal: %v", int(sig), err)
	}
	return exitErr.ProcessState
}

func handoffRecoveryWaitStatus(t *testing.T, sig syscall.Signal) unix.WaitStatus {
	t.Helper()
	st := handoffRecoverySignalProcessState(t, sig)
	ws, ok := st.Sys().(syscall.WaitStatus)
	if !ok {
		t.Fatalf("unexpected WaitStatus type %T", st.Sys())
	}
	return unix.WaitStatus(ws)
}

func handoffRecoveryAssertSpontaneousVeto(t *testing.T, status supervisedStatus) {
	t.Helper()
	if !status.Signaled || status.ExitCode != -1 || status.Teardown {
		t.Fatalf("status=%+v want spontaneous signal without teardown", status)
	}
	obs := TurnObservation{PromptStarted: true}
	var result error
	applySupervisedExitVeto(&obs, &result, status, true)
	if obs.HandoffClearance != HandoffClearanceVeto {
		t.Fatalf("clearance=%v want veto", obs.HandoffClearance)
	}
}

func waitForProcState(t *testing.T, pid int, want byte) {
	t.Helper()
	statPath := fmt.Sprintf("/proc/%d/stat", pid)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		// #nosec G304 -- Reading procfs status for a child spawned by this test.
		data, err := os.ReadFile(statPath)
		if err != nil {
			t.Fatalf("read %s: %v", statPath, err)
		}
		if idx := strings.LastIndexByte(string(data), ')'); idx >= 0 && idx+2 < len(data) && data[idx+2] == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("child %d did not enter state %q before timeout", pid, want)
}

// Observable failure: when an adapter dies from an independent SIGKILL after
// end_turn and remains an unreaped zombie as normal teardown begins, calling
// Kill before checking kernel exit readiness can succeed on Linux and mark the
// crash as Teardown. The supervisor must reap the zombie before signaling and
// keep the recovery veto.
func TestHandoffRecoverySuperviseUnreapedSIGKILLZombie(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	proc, err := os.StartProcess(python, []string{python, "-c", "import os, signal; os.kill(os.getpid(), signal.SIGKILL)"}, &os.ProcAttr{
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		t.Fatal(err)
	}
	pid := proc.Pid
	defer func() { _ = proc.Release() }()
	waitForProcState(t, pid, 'Z')

	killed := false
	status := superviseAdapterProcess(pid, strings.NewReader(supervisorNormalTeardownMark), func(pidfd int) error {
		killed = true
		return signalAdapterPID(pid, pidfd, unix.SIGKILL)
	})
	if killed {
		t.Fatal("supervisor invoked kill on an already-waitable SIGKILL zombie")
	}
	handoffRecoveryAssertSpontaneousVeto(t, status)
}

// Observable failure: on normal completion teardown of a genuinely live
// adapter, the supervisor confirms liveness via SIGSTOP/WUNTRACED and then
// kills it with Teardown=true so recovery is not vetoed. On abort EOF (without
// the normal teardown marker) it terminates immediately with Teardown=false.
// An adapter already externally stopped before teardown stays Teardown=false.
func TestHandoffRecoverySuperviseRealProcessModes(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	startPaused := func(t *testing.T) (int, func()) {
		t.Helper()
		proc, err := os.StartProcess(python, []string{python, "-c", "import signal; signal.pause()"}, &os.ProcAttr{
			Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
		})
		if err != nil {
			t.Fatal(err)
		}
		return proc.Pid, func() { _ = proc.Release() }
	}

	t.Run("normal teardown confirms live adapter via SIGSTOP then kills", func(t *testing.T) {
		pid, release := startPaused(t)
		defer release()
		status := superviseAdapterProcess(pid, strings.NewReader(supervisorNormalTeardownMark), func(pidfd int) error {
			return signalAdapterPID(pid, pidfd, unix.SIGKILL)
		})
		if !status.Signaled || status.ExitCode != -1 || !status.Teardown {
			t.Fatalf("status=%+v want teardown SIGKILL", status)
		}
	})

	t.Run("abort EOF kills immediately without Teardown", func(t *testing.T) {
		pid, release := startPaused(t)
		defer release()
		status := superviseAdapterProcess(pid, strings.NewReader(""), func(pidfd int) error {
			return signalAdapterPID(pid, pidfd, unix.SIGKILL)
		})
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})

	t.Run("externally stopped adapter before normal teardown vetoes", func(t *testing.T) {
		pid, release := startPaused(t)
		defer release()
		if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		waitForProcState(t, pid, 'T')
		status := superviseAdapterProcess(pid, strings.NewReader(supervisorNormalTeardownMark), func(pidfd int) error {
			return signalAdapterPID(pid, pidfd, unix.SIGKILL)
		})
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})

	t.Run("SIGSTOP failure or unconfirmed stop falls back to immediate non-teardown SIGKILL", func(t *testing.T) {
		pid, release := startPaused(t)
		defer release()
		check := confirmAdapterAliveByStopWith(pid, -1, 15*time.Millisecond, func(unix.Signal) error {
			return unix.EPERM
		})
		if check.kind != adapterStopUnconfirmed {
			t.Fatalf("SIGSTOP error kind=%v want adapterStopUnconfirmed", check.kind)
		}
		// Simulate SIGSTOP cleared by SIGCONT before observation (send no stop).
		check = confirmAdapterAliveByStopWith(pid, -1, 15*time.Millisecond, func(unix.Signal) error {
			return nil
		})
		if check.kind != adapterStopUnconfirmed {
			t.Fatalf("timeout kind=%v want adapterStopUnconfirmed", check.kind)
		}
		if err := unix.Kill(pid, unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		status := reapAdapterBlocking(pid, false)
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
}

// Observable failure: when normal teardown arrives alongside an already-waitable
// independent SIGKILL, an exit that completes during SIGSTOP/WUNTRACED
// confirmation, an external stop, or a failed kill, SIGKILL must remain
// non-teardown and veto recovery. Abort teardown must skip SIGSTOP and kill
// immediately without teardown attribution.
func TestHandoffRecoveryStoppedBranchSIGKILLVetoes(t *testing.T) {
	sigkill := handoffRecoveryWaitStatus(t, syscall.SIGKILL)
	t.Run("already waitable exit on normal teardown", func(t *testing.T) {
		checks := 0
		killed := false
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait: func() (supervisedStatus, bool) {
				checks++
				if checks == 1 {
					return supervisedStatus{}, false
				}
				return waitStatusToSupervised(sigkill, false), true
			},
			waitEvent: func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult {
				t.Fatal("confirmAliveStop must not run when tryWait reaped the exit")
				return adapterCheckResult{}
			},
			kill: func() error {
				killed = true
				return nil
			},
			waitBlocking: func(bool, error) supervisedStatus {
				t.Fatal("waitBlocking must not run when tryWait reaped the exit")
				return supervisedStatus{}
			},
		})
		if killed {
			t.Fatal("supervisor killed an adapter that was already waitable on normal teardown")
		}
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("independent SIGKILL completes during SIGSTOP confirmation", func(t *testing.T) {
		killed := false
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:   func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent: func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult {
				return adapterCheckResult{
					kind:   adapterExited,
					status: waitStatusToSupervised(sigkill, false),
				}
			},
			kill: func() error {
				killed = true
				return nil
			},
			waitBlocking: func(bool, error) supervisedStatus {
				t.Fatal("waitBlocking must not run when confirmAliveStop observed exit")
				return supervisedStatus{}
			},
		})
		if killed {
			t.Fatal("supervisor killed an adapter whose independent exit was observed by confirmAliveStop")
		}
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("externally stopped adapter stays non-teardown", func(t *testing.T) {
		killed := false
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:          func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult { return adapterCheckResult{kind: adapterStoppedExternally} },
			kill: func() error {
				killed = true
				return nil
			},
			waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
				return waitStatusToSupervised(sigkill, teardownAllowed && killErr == nil)
			},
		})
		if !killed {
			t.Fatal("supervisor must kill externally stopped adapter")
		}
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("unconfirmed stop kills immediately with Teardown=false", func(t *testing.T) {
		killed := false
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:          func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult { return adapterCheckResult{kind: adapterStopUnconfirmed} },
			kill: func() error {
				killed = true
				return nil
			},
			waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
				return waitStatusToSupervised(sigkill, teardownAllowed && killErr == nil)
			},
		})
		if !killed {
			t.Fatal("supervisor must kill adapter when stop confirmation times out or fails")
		}
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("kill error keeps SIGKILL spontaneous", func(t *testing.T) {
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:          func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult { return adapterCheckResult{kind: adapterStoppedBySupervisor} },
			kill:             func() error { return os.ErrProcessDone },
			waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
				return waitStatusToSupervised(sigkill, teardownAllowed && killErr == nil)
			},
		})
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("abort teardown kills immediately without confirmAliveStop", func(t *testing.T) {
		killed := false
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:   func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent: func() supervisorStopKind { return supervisorStopAbort },
			confirmAliveStop: func() adapterCheckResult {
				t.Fatal("confirmAliveStop must not run on abort teardown")
				return adapterCheckResult{}
			},
			kill: func() error {
				killed = true
				return nil
			},
			waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
				return waitStatusToSupervised(sigkill, teardownAllowed && killErr == nil)
			},
		})
		if !killed {
			t.Fatal("abort teardown must kill the adapter")
		}
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
}

// Observable failure: expected supervisor kill of an adapter confirmed alive
// via SIGSTOP/WUNTRACED on normal completion must stay teardown and must not
// veto recovery.
func TestHandoffRecoveryStoppedBranchSuccessfulKillDoesNotVeto(t *testing.T) {
	sigkill := handoffRecoveryWaitStatus(t, syscall.SIGKILL)
	status := waitSupervisedAdapter(adapterSupervision{
		tryWait:          func() (supervisedStatus, bool) { return supervisedStatus{}, false },
		waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
		confirmAliveStop: func() adapterCheckResult { return adapterCheckResult{kind: adapterStoppedBySupervisor} },
		kill:             func() error { return nil },
		waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
			return waitStatusToSupervised(sigkill, teardownAllowed && killErr == nil)
		},
	})
	if !status.Signaled || status.ExitCode != -1 || !status.Teardown {
		t.Fatalf("status=%+v want teardown SIGKILL", status)
	}
	obs := TurnObservation{PromptStarted: true, HandoffClearance: HandoffClearanceClear}
	var result error
	applySupervisedExitVeto(&obs, &result, status, true)
	if obs.HandoffClearance != HandoffClearanceClear {
		t.Fatalf("clearance=%v want unchanged clear", obs.HandoffClearance)
	}
}

func TestHandoffRecoveryObservedSIGKILLRemainsSpontaneous(t *testing.T) {
	sigkill := handoffRecoveryWaitStatus(t, syscall.SIGKILL)
	status := waitSupervisedAdapter(adapterSupervision{
		tryWait:   func() (supervisedStatus, bool) { return waitStatusToSupervised(sigkill, false), true },
		waitEvent: func() supervisorStopKind { t.Fatal("waitEvent must not run after tryWait"); return supervisorStopNone },
		confirmAliveStop: func() adapterCheckResult {
			t.Fatal("confirmAliveStop must not run after tryWait")
			return adapterCheckResult{}
		},
		kill: func() error {
			t.Fatal("kill must not run after an observed exit")
			return nil
		},
		waitBlocking: func(bool, error) supervisedStatus {
			t.Fatal("waitBlocking must not run after tryWait")
			return supervisedStatus{}
		},
	})
	handoffRecoveryAssertSpontaneousVeto(t, status)
}

// Observable failure: sampling lifetime state at classification misattributed a
// spontaneous SIGPIPE to teardown whenever the parent closed lifetime before
// classify ran. With stdout kept open on normal completion, SIGPIPE is never
// teardown and always vetoes recovery.
func TestHandoffRecoverySpontaneousSIGPIPEAlwaysVetoes(t *testing.T) {
	sigpipe := handoffRecoveryWaitStatus(t, syscall.SIGPIPE)
	t.Run("exited before cleanup", func(t *testing.T) {
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:          func() (supervisedStatus, bool) { return waitStatusToSupervised(sigpipe, false), true },
			waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult { t.Fatal("confirmAliveStop must not run"); return adapterCheckResult{} },
			kill:             func() error { t.Fatal("kill must not run"); return nil },
			waitBlocking:     func(bool, error) supervisedStatus { t.Fatal("waitBlocking must not run"); return supervisedStatus{} },
		})
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
	t.Run("observed after kill attempt", func(t *testing.T) {
		status := waitSupervisedAdapter(adapterSupervision{
			tryWait:          func() (supervisedStatus, bool) { return supervisedStatus{}, false },
			waitEvent:        func() supervisorStopKind { return supervisorStopNormal },
			confirmAliveStop: func() adapterCheckResult { return adapterCheckResult{kind: adapterStoppedBySupervisor} },
			kill:             func() error { return nil },
			waitBlocking: func(teardownAllowed bool, killErr error) supervisedStatus {
				return waitStatusToSupervised(sigpipe, teardownAllowed && killErr == nil)
			},
		})
		handoffRecoveryAssertSpontaneousVeto(t, status)
	})
}

func runHandoffFixtureOutcome(t *testing.T, mode, previous string) (TurnObservation, error) {
	t.Helper()
	turn := fixtureTurn(t, mode, "developer")
	turn.PreviousSession = previous
	turn.HandoffSignalComplete = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return Run(ctx, turn)
}

func TestHandoffRecoveryClientFixtureOutcomes(t *testing.T) {
	cases := []struct {
		name          string
		mode          string
		previous      string
		wantReused    bool
		wantClearance HandoffClearance
	}{
		{"fallback denial survives session fallback", "handoff-fallback-denied", "developer-prev", false, HandoffClearanceDenied},
		{"fallback clean turn is not clear", "handoff-fallback-clean", "developer-prev", false, HandoffClearanceUnknown},
		{"malformed load fallback clean turn is not vetoed", "handoff-fallback-bad-config-clean", "developer-prev", false, HandoffClearanceUnknown},
		{"malformed load number fallback failed tool update vetoes", "handoff-fallback-bad-config-number", "developer-prev", false, HandoffClearanceVeto},
		{"malformed load string fallback casefold rawOutput failed update vetoes", "handoff-fallback-bad-config-string", "developer-prev", false, HandoffClearanceVeto},
		{"malformed load object fallback casefold status failed update vetoes", "handoff-fallback-bad-config-object", "developer-prev", false, HandoffClearanceVeto},
		{"case-folded rawInput permission fixture is denied", "handoff-permission-casefold", "", false, HandoffClearanceDenied},
		{"ambiguous stopReason fixture vetoes recovery without changing RPC success", "handoff-ambiguous-stop", "", false, HandoffClearanceVeto},
		{"approved false fixture is denied without changing RPC success", "handoff-approved-false", "", false, HandoffClearanceDenied},
		{"load history fixture stays clear when prompt has no new calls", "handoff-load-history", "developer-prev", true, HandoffClearanceClear},
		{"spontaneous nonzero adapter exit after end_turn vetoes without changing RPC success", "handoff-exit-nonzero", "", false, HandoffClearanceVeto},
		{"spontaneous SIGABRT after flushed end_turn vetoes without changing RPC success", "handoff-exit-signal", "", false, HandoffClearanceVeto},
		{"independent SIGKILL before newline end_turn EOF vetoes without changing RPC success", "handoff-exit-sigkill", "", false, HandoffClearanceVeto},
		{"spontaneous SIGPIPE before newline end_turn EOF vetoes without changing RPC success", "handoff-exit-sigpipe", "", false, HandoffClearanceVeto},
		{"supervisor teardown of adapter alive after end_turn does not veto", "handoff-stay-alive", "", false, HandoffClearanceClear},
		{"supervisor teardown keeps stdout open for adapter writing after end_turn", "handoff-stay-alive-write", "", false, HandoffClearanceClear},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obs, err := runHandoffFixtureOutcome(t, tc.mode, tc.previous)
			if err != nil || !obs.PromptFinished {
				t.Fatalf("fixture turn failed: obs=%+v err=%v", obs, err)
			}
			if obs.SessionReused != tc.wantReused {
				t.Fatalf("SessionReused=%v want %v", obs.SessionReused, tc.wantReused)
			}
			if tc.wantReused || tc.wantClearance != HandoffClearanceUnknown {
				if obs.StopReason == nil || *obs.StopReason != "end_turn" {
					t.Fatalf("StopReason=%v want end_turn", obs.StopReason)
				}
			}
			if obs.HandoffClearance != tc.wantClearance {
				t.Fatalf("clearance=%v want %v", obs.HandoffClearance, tc.wantClearance)
			}
		})
	}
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
