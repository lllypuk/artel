package callbacks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	defaultCodexTimeout     = 15 * time.Second
	codexClientName         = "artel-callback-receiver"
	codexClientVersion      = "0.1.0"
	jsonRPCOverloaded       = -32001
	jsonRPCMethodNotFound   = -32601
	jsonRPCInvalidRequest   = -32600
	jsonRPCInvalidParams    = -32602
	maxCodexSkipNotifyCount = 256
)

// CodexAppServerAdapter communicates with a local managed Codex App Server over
// an explicit Unix WebSocket using JSON-RPC 2.0 (initialize, thread/read with
// includeTurns:false, thread/resume with excludeTurns:true, and turn/start)
// without overriding permissions, approvals, sandbox, or model configuration.
type CodexAppServerAdapter struct {
	Socket  string
	Timeout time.Duration
}

// Client reports the adapter client identifier ("codex").
func (CodexAppServerAdapter) Client() string {
	return domain.CallbackClientCodex
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type codexThreadResponse struct {
	Thread *struct {
		ID     string          `json:"id"`
		Status json.RawMessage `json:"status"`
	} `json:"thread"`
}

type codexTurnStartResult struct {
	TurnID   string `json:"turnId"`
	ThreadID string `json:"threadId"`
	Status   string `json:"status"`
	Turn     *struct {
		ID       string `json:"id"`
		ThreadID string `json:"threadId"`
		Status   string `json:"status"`
	} `json:"turn"`
}

func (a CodexAppServerAdapter) effectiveTimeout() time.Duration {
	if a.Timeout <= 0 {
		return defaultCodexTimeout
	}
	return a.Timeout
}

func (a CodexAppServerAdapter) dialAndInit(ctx context.Context) (*unixWSConn, error) {
	ws, err := dialUnixWebSocket(ctx, a.Socket)
	if err != nil {
		return nil, err
	}
	if _, rpcErr, err := wsCall(ctx, ws, 1, "initialize", map[string]any{
		"clientInfo": map[string]string{
			"name":    codexClientName,
			"version": codexClientVersion,
		},
	}); err != nil {
		_ = ws.Close()
		return nil, err
	} else if rpcErr != nil {
		_ = ws.Close()
		return nil, &codexRPCError{method: "initialize", err: *rpcErr}
	}
	if err := wsNotify(ws, "initialized", map[string]any{}); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return ws, nil
}

type codexRPCError struct {
	method string
	err    jsonRPCError
}

func (e *codexRPCError) Error() string {
	return fmt.Sprintf("codex RPC %s error %d", e.method, e.err.Code)
}

func wsNotify(ws *unixWSConn, method string, params any) error {
	raw, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	return ws.WriteText(raw)
}

func wsCall(ctx context.Context, ws *unixWSConn, id int64, method string, params any) (json.RawMessage, *jsonRPCError, error) {
	reqID := id
	raw, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      &reqID,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := ws.WriteText(raw); err != nil {
		return nil, nil, err
	}
	return wsReadResponse(ctx, ws, id)
}

func wsReadResponse(ctx context.Context, ws *unixWSConn, wantID int64) (json.RawMessage, *jsonRPCError, error) {
	for range maxCodexSkipNotifyCount {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		data, err := ws.ReadText()
		if err != nil {
			return nil, nil, err
		}
		var resp jsonRPCResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, nil, fmt.Errorf("%w: malformed JSON-RPC frame", errWSProtocol)
		}
		if resp.Method != "" || len(resp.ID) == 0 || string(resp.ID) == "null" {
			// Server-initiated notification or server-initiated request; never confuse with our response.
			continue
		}
		var gotID int64
		if err := json.Unmarshal(resp.ID, &gotID); err != nil || gotID != wantID {
			continue
		}
		hasResult := len(bytes.TrimSpace(resp.Result)) > 0
		if resp.Error != nil && hasResult {
			return nil, nil, fmt.Errorf("%w: JSON-RPC response contains both result and error", errWSProtocol)
		}
		if resp.Error != nil {
			return nil, resp.Error, nil
		}
		if !hasResult {
			return nil, nil, fmt.Errorf("%w: empty JSON-RPC result", errWSProtocol)
		}
		return resp.Result, nil, nil
	}
	return nil, nil, fmt.Errorf("%w: exceeded notification skip limit", errWSProtocol)
}

const (
	threadCatReady  = "ready"
	threadCatBusy   = "busy"
	threadCatClosed = "closed"
)

func parseKnownThreadStatus(raw json.RawMessage) (status string, category string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil && asStr != "" {
		status = strings.ToLower(strings.TrimSpace(asStr))
	} else {
		var asObj struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &asObj) == nil && asObj.Type != "" {
			status = strings.ToLower(strings.TrimSpace(asObj.Type))
		}
	}
	switch status {
	case "idle", "notloaded", "not_loaded":
		return status, threadCatReady
	case "active", "running", "busy", "in_progress", "inprogress":
		return status, threadCatBusy
	case "closed", "ended", "systemerror", "system_error":
		return status, threadCatClosed
	default:
		return status, ""
	}
}

func validateCodexThreadResponse(raw json.RawMessage, canonicalConv, method string) (status, category, reason, diag string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", "", domain.CallbackFailureUnsupportedClient, fmt.Sprintf("codex %s returned empty or null result", method)
	}
	var parsed codexThreadResponse
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Thread == nil {
		return "", "", domain.CallbackFailureUnsupportedClient, fmt.Sprintf("codex %s result did not contain a valid thread object", method)
	}
	gotID, ok := domain.NormalizeCodexConversationID(parsed.Thread.ID)
	if !ok || gotID != canonicalConv {
		return "", "", domain.CallbackFailureSessionUnavailable, fmt.Sprintf("codex %s returned a different or invalid thread identifier", method)
	}
	status, category = parseKnownThreadStatus(parsed.Thread.Status)
	if category == "" {
		return status, "", domain.CallbackFailureUnsupportedClient, fmt.Sprintf("codex %s did not report a recognized thread status; cannot reliably verify active-turn safety", method)
	}
	return status, category, "", ""
}

// Codex also uses InvalidRequest for a missing conversation. Keep unrelated
// protocol and configuration errors terminal, even if they mention "not found".
func missingCodexThread(method, msg string) bool {
	if method != "thread/read" && method != "thread/resume" {
		return false
	}
	msg = strings.TrimPrefix(msg, method+" failed: ")
	return strings.HasPrefix(msg, "thread not loaded") ||
		strings.HasPrefix(msg, "thread not found") ||
		strings.HasPrefix(msg, "no rollout found for thread")
}

// classifyPreStartRPCError applies only before turn/start has been written.
func classifyPreStartRPCError(method string, rpcErr jsonRPCError) (outcome, reason string) {
	msg := strings.ToLower(strings.TrimSpace(rpcErr.Message))
	switch rpcErr.Code {
	case jsonRPCOverloaded:
		return domain.CallbackAttemptRetryableFailure, domain.CallbackFailureClientUnavailable
	case jsonRPCInvalidRequest:
		if missingCodexThread(method, msg) {
			return domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionUnavailable
		}
		return domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient
	case jsonRPCMethodNotFound, jsonRPCInvalidParams:
		return domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient
	}
	switch {
	case strings.Contains(msg, "not found") || strings.Contains(msg, "no such thread") || strings.Contains(msg, "unknown thread"):
		return domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionUnavailable
	case strings.Contains(msg, "busy") || strings.Contains(msg, "in progress") || strings.Contains(msg, "already active") || strings.Contains(msg, "turn already"):
		return domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionBusy
	case strings.Contains(msg, "closed") || strings.Contains(msg, "archived") || strings.Contains(msg, "ended"):
		return domain.CallbackAttemptRetryableFailure, domain.CallbackFailureSessionClosed
	case strings.Contains(msg, "unsupported") || strings.Contains(msg, "not implemented"):
		return domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient
	default:
		return "", ""
	}
}

// Check connects to the explicit Codex App Server Unix WebSocket, runs
// initialize + thread/read(includeTurns:false) for conversationID, validates
// that the thread ID matches and carries a recognized status so active-turn
// safety can be verified reliably, and returns an explicit diagnostic.
func (a CodexAppServerAdapter) Check(ctx context.Context, conversationID string) CapabilityReport {
	report := CapabilityReport{
		Client:         domain.CallbackClientCodex,
		ConversationID: conversationID,
	}
	canonicalConv, ok := domain.NormalizeCodexConversationID(conversationID)
	if !ok {
		report.Reason = domain.CallbackFailureSessionUnavailable
		report.Diagnostic = "canonical conversation_id UUID required"
		return report
	}
	report.ConversationID = canonicalConv
	callCtx, cancel := context.WithTimeout(ctx, a.effectiveTimeout())
	defer cancel()

	ws, err := a.dialAndInit(callCtx)
	if err != nil {
		return classifyCheckInitError(report, err)
	}
	defer func() { _ = ws.Close() }()

	res, rpcErr, err := wsCall(callCtx, ws, 2, "thread/read", map[string]any{
		"threadId":     canonicalConv,
		"includeTurns": false,
	})
	if err != nil {
		if errors.Is(err, errWSProtocol) {
			report.Reason = domain.CallbackFailureUnsupportedClient
			report.Diagnostic = "codex endpoint returned invalid protocol frame on thread/read"
			return report
		}
		report.Reason = domain.CallbackFailureClientUnavailable
		report.Diagnostic = "codex endpoint disconnected during thread/read"
		return report
	}
	if rpcErr != nil {
		return classifyCheckRPCError(report, "thread/read", *rpcErr)
	}
	return evaluateThreadReadCheck(report, canonicalConv, res)
}

func classifyCheckRPCError(report CapabilityReport, method string, rpcErr jsonRPCError) CapabilityReport {
	_, reason := classifyPreStartRPCError(method, rpcErr)
	if reason == "" {
		reason = domain.CallbackFailureUnsupportedClient
	}
	report.Reason = reason
	if rpcErr.Code == jsonRPCOverloaded {
		report.Diagnostic = fmt.Sprintf("codex %s temporarily overloaded (code %d)", method, rpcErr.Code)
	} else {
		report.Diagnostic = fmt.Sprintf("codex %s rejected (code %d)", method, rpcErr.Code)
	}
	return report
}

func classifyCheckInitError(report CapabilityReport, err error) CapabilityReport {
	var rpcErr *codexRPCError
	switch {
	case errors.As(err, &rpcErr):
		return classifyCheckRPCError(report, "initialize", rpcErr.err)
	case errors.Is(err, errWSProtocol):
		report.Reason = domain.CallbackFailureUnsupportedClient
		report.Diagnostic = "endpoint does not support Codex App Server Unix WebSocket protocol"
	default:
		report.Reason = domain.CallbackFailureClientUnavailable
		report.Diagnostic = "codex App Server unix socket is unavailable"
	}
	return report
}

func evaluateThreadReadCheck(report CapabilityReport, canonicalConv string, raw json.RawMessage) CapabilityReport {
	status, category, reason, diag := validateCodexThreadResponse(raw, canonicalConv, "thread/read")
	if reason != "" {
		report.Reason = reason
		// Never leak arbitrary/unrecognized server status strings into TargetState.
		if category != "" {
			report.TargetState = status
		}
		report.Diagnostic = diag
		return report
	}
	if category == threadCatClosed {
		report.Reason = domain.CallbackFailureSessionClosed
		report.TargetState = status
		report.Diagnostic = "codex bound conversation is closed or in error state"
		return report
	}
	report.Supported = true
	report.TargetState = status
	report.Diagnostic = "codex App Server supports thread/read and reports recognized thread status for bound conversation"
	return report
}

// Dispatch executes thread/read(includeTurns:false) -> thread/resume(excludeTurns:true)
// -> mandatory beforeSend freshness guard -> turn/start with the fixed service payload
// and zero permission overrides. Both thread/read and thread/resume must confirm the
// exact bound thread and a ready (non-active) status, and beforeSend must confirm the
// claimed attempt, binding, and source are still active right before turn/start is
// written. Once turn/start is written, only a positive turn launch receipt yields
// accepted and only -32601 yields unsupported_client; any other error, empty/null
// result, or transport failure resolves to unknown without retry.
func (a CodexAppServerAdapter) Dispatch(ctx context.Context, conversationID, payload string, beforeSend PreSendGuard) DispatchResult {
	canonicalConv, ok := domain.NormalizeCodexConversationID(conversationID)
	if !ok || !IsFixedCallbackPayload(payload) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionUnavailable,
			Diagnostic:    "invalid canonical conversation_id or callback payload",
		}
	}
	if beforeSend == nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
			Diagnostic:    "pre-send freshness guard is required",
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, a.effectiveTimeout())
	defer cancel()

	ws, err := a.dialAndInit(callCtx)
	if err != nil {
		return classifyPreStartError(err)
	}
	defer func() { _ = ws.Close() }()

	if res, failed := codexCheckThreadStage(callCtx, ws, 2, "thread/read", map[string]any{
		"threadId":     canonicalConv,
		"includeTurns": false,
	}, canonicalConv); failed {
		return res
	}
	if res, failed := codexCheckThreadStage(callCtx, ws, 3, "thread/resume", map[string]any{
		"threadId":     canonicalConv,
		"excludeTurns": true,
	}, canonicalConv); failed {
		return res
	}
	return codexStartTurn(ctx, callCtx, ws, canonicalConv, payload, beforeSend)
}

func classifyPreStartError(err error) DispatchResult {
	var rpcErr *codexRPCError
	switch {
	case errors.As(err, &rpcErr):
		outcome, reason := classifyPreStartRPCError("initialize", rpcErr.err)
		if outcome == domain.CallbackAttemptUnsupportedClient {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptUnsupportedClient,
				FailureReason: domain.CallbackFailureUnsupportedClient,
				Diagnostic:    "codex App Server does not support required RPC method",
			}
		}
		if reason == "" {
			reason = domain.CallbackFailureTemporaryError
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: reason,
		}
	case errors.Is(err, errWSProtocol):
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnsupportedClient,
			FailureReason: domain.CallbackFailureUnsupportedClient,
			Diagnostic:    "endpoint does not support Codex App Server Unix WebSocket protocol",
		}
	default:
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureClientUnavailable,
		}
	}
}

func codexCheckThreadStage(ctx context.Context, ws *unixWSConn, rpcID int64, method string, params map[string]any, canonicalConv string) (DispatchResult, bool) {
	raw, rpcErr, err := wsCall(ctx, ws, rpcID, method, params)
	if err != nil {
		if errors.Is(err, errWSProtocol) {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptUnsupportedClient,
				FailureReason: domain.CallbackFailureUnsupportedClient,
				Diagnostic:    fmt.Sprintf("codex %s returned invalid protocol frame", method),
			}, true
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}, true
	}
	if rpcErr != nil {
		// A separate Codex process can own a thread that read reports as notLoaded.
		// Only the bound thread's pre-start resume conflict is safe to retry as busy.
		if method == "thread/resume" && rpcErr.Code == jsonRPCInvalidRequest &&
			rpcErr.Message == "thread "+canonicalConv+" already has an active writer" {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptRetryableFailure,
				FailureReason: domain.CallbackFailureSessionBusy,
			}, true
		}
		outcome, reason := classifyPreStartRPCError(method, *rpcErr)
		if outcome == "" {
			outcome = domain.CallbackAttemptRetryableFailure
			reason = domain.CallbackFailureTemporaryError
		}
		return DispatchResult{Outcome: outcome, FailureReason: reason}, true
	}
	_, category, reason, diag := validateCodexThreadResponse(raw, canonicalConv, method)
	if reason != "" {
		outcome := domain.CallbackAttemptRetryableFailure
		if reason == domain.CallbackFailureUnsupportedClient {
			outcome = domain.CallbackAttemptUnsupportedClient
		}
		return DispatchResult{Outcome: outcome, FailureReason: reason, Diagnostic: diag}, true
	}
	switch category {
	case threadCatReady:
		return DispatchResult{}, false
	case threadCatBusy:
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionBusy,
		}, true
	case threadCatClosed:
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionClosed,
		}, true
	default:
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnsupportedClient,
			FailureReason: domain.CallbackFailureUnsupportedClient,
			Diagnostic:    fmt.Sprintf("codex %s reported unsupported thread state", method),
		}, true
	}
}

func codexStartTurn(parentCtx, callCtx context.Context, ws *unixWSConn, canonicalConv, payload string, beforeSend PreSendGuard) DispatchResult {
	reqID := int64(4)
	raw, err := json.Marshal(jsonRPCRequest{
		JSONRPC: "2.0",
		ID:      &reqID,
		Method:  "turn/start",
		Params: map[string]any{
			"threadId": canonicalConv,
			"input": []map[string]string{
				{
					"type": "text",
					"text": payload,
				},
			},
		},
	})
	if err != nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	// Re-verify attempt/binding/source freshness AND cancellation immediately after
	// thread/resume and right before writing turn/start: nothing has been sent yet,
	// so refusing here avoids launching a turn after daemon restart, fencing, or cancel.
	if parentCtx.Err() != nil || callCtx.Err() != nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	if err := beforeSend(callCtx); err != nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
			Diagnostic:    "pre-send freshness guard aborted turn/start",
		}
	}
	if parentCtx.Err() != nil || callCtx.Err() != nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}
	}
	if err := ws.WriteText(raw); err != nil {
		return classifyPostStartError(parentCtx, callCtx, err)
	}
	resRaw, rpcErr, err := wsReadResponse(callCtx, ws, reqID)
	if err != nil {
		return classifyPostStartError(parentCtx, callCtx, err)
	}
	if rpcErr != nil {
		// Once turn/start has been sent, never infer retryability from error text.
		// Only JSON-RPC -32601 (Method not found) proves the method does not exist.
		if rpcErr.Code == jsonRPCMethodNotFound {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptUnsupportedClient,
				FailureReason: domain.CallbackFailureUnsupportedClient,
				Diagnostic:    "codex endpoint does not implement turn/start",
			}
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownAmbiguousResponse,
			Diagnostic:    fmt.Sprintf("ambiguous RPC error after turn/start (code %d); auto-retry halted", rpcErr.Code),
		}
	}
	ref, ok := extractValidatedTurnReceipt(resRaw, canonicalConv)
	if !ok {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownAmbiguousResponse,
			Diagnostic:    "turn/start result lacked a valid turn launch receipt; auto-retry halted",
		}
	}
	return DispatchResult{
		Outcome:   domain.CallbackAttemptAccepted,
		ClientRef: ref,
	}
}

func classifyPostStartError(parentCtx, callCtx context.Context, err error) DispatchResult {
	if errors.Is(parentCtx.Err(), context.Canceled) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownInterrupted,
		}
	}
	var netErr net.Error
	if errors.Is(callCtx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownTimeout,
		}
	}
	if errors.Is(err, errWSProtocol) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownAmbiguousResponse,
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownTransportDisconnected,
		}
	}
	return DispatchResult{
		Outcome:       domain.CallbackAttemptUnknown,
		UnknownReason: domain.CallbackUnknownTransportDisconnected,
	}
}

func validTurnLaunchStatus(raw string) bool {
	if raw == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "queued", "pending", "started", "running", "active", "in_progress", "inprogress", "completed":
		return true
	default:
		return false
	}
}

func mergeConsistentReceiptField(a, b string) (string, bool) {
	if a != "" && b != "" && a != b {
		return "", false
	}
	if a != "" {
		return a, true
	}
	return b, true
}

func validateReceiptThreads(canonicalConv string, tids ...string) bool {
	for _, tid := range tids {
		if tid == "" {
			continue
		}
		gotThread, ok := domain.NormalizeCodexConversationID(tid)
		if !ok || gotThread != canonicalConv {
			return false
		}
	}
	return true
}

// extractValidatedTurnReceipt requires a positive, non-contradictory turn launch
// receipt (matching flat/nested turn IDs, thread IDs, and allowed statuses) so
// null, {}, or conflicting/ambiguous objects never produce a false accepted state.
func extractValidatedTurnReceipt(raw json.RawMessage, canonicalConv string) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || !strings.HasPrefix(trimmed, "{") {
		return "", false
	}
	var parsed codexTurnStartResult
	if json.Unmarshal(raw, &parsed) != nil {
		return "", false
	}
	flatID := strings.TrimSpace(parsed.TurnID)
	flatThread := strings.TrimSpace(parsed.ThreadID)
	flatStatus := strings.ToLower(strings.TrimSpace(parsed.Status))
	nestedID, nestedThread, nestedStatus := "", "", ""
	if parsed.Turn != nil {
		nestedID = strings.TrimSpace(parsed.Turn.ID)
		nestedThread = strings.TrimSpace(parsed.Turn.ThreadID)
		nestedStatus = strings.ToLower(strings.TrimSpace(parsed.Turn.Status))
	}
	ref, ok := mergeConsistentReceiptField(flatID, nestedID)
	if !ok || ref == "" || !domain.ValidCallbackClientRef(ref) {
		return "", false
	}
	if !validateReceiptThreads(canonicalConv, flatThread, nestedThread) {
		return "", false
	}
	status, ok := mergeConsistentReceiptField(flatStatus, nestedStatus)
	if !ok || !validTurnLaunchStatus(status) {
		return "", false
	}
	return ref, true
}
