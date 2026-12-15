package callbacks

import (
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
	jsonRPCMethodNotFound   = -32601
	jsonRPCInvalidRequest   = -32600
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

type codexThreadReadResult struct {
	Thread *struct {
		ID     string          `json:"id"`
		Status json.RawMessage `json:"status"`
	} `json:"thread"`
}

type codexTurnStartResult struct {
	TurnID string `json:"turnId"`
	Turn   *struct {
		ID string `json:"id"`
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
	if deadline, ok := ctx.Deadline(); ok {
		ws.SetDeadline(deadline)
	}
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
		if len(resp.ID) == 0 || string(resp.ID) == "null" {
			// Server-initiated notification; ignore while waiting for our RPC response.
			continue
		}
		var gotID int64
		if err := json.Unmarshal(resp.ID, &gotID); err != nil || gotID != wantID {
			continue
		}
		if resp.Error != nil {
			return nil, resp.Error, nil
		}
		if len(resp.Result) == 0 {
			return nil, nil, fmt.Errorf("%w: empty JSON-RPC result", errWSProtocol)
		}
		return resp.Result, nil, nil
	}
	return nil, nil, fmt.Errorf("%w: exceeded notification skip limit", errWSProtocol)
}

func parseThreadStatus(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil && asStr != "" {
		return strings.ToLower(strings.TrimSpace(asStr))
	}
	var asObj struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &asObj) == nil && asObj.Type != "" {
		return strings.ToLower(strings.TrimSpace(asObj.Type))
	}
	return ""
}

func classifyThreadStatus(status string) (busy bool, closed bool) {
	switch status {
	case "active", "running", "busy", "in_progress", "inprogress":
		return true, false
	case "closed", "ended", "systemerror", "system_error":
		return false, true
	default:
		return false, false
	}
}

func classifyCodexRPCError(rpcErr jsonRPCError) (outcome, reason string) {
	if rpcErr.Code == jsonRPCMethodNotFound || rpcErr.Code == jsonRPCInvalidRequest {
		return domain.CallbackAttemptUnsupportedClient, domain.CallbackFailureUnsupportedClient
	}
	msg := strings.ToLower(strings.TrimSpace(rpcErr.Message))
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
// initialize + thread/read(includeTurns:false) for conversationID, and returns
// an explicit support/availability diagnostic without starting any turn.
func (a CodexAppServerAdapter) Check(ctx context.Context, conversationID string) CapabilityReport {
	report := CapabilityReport{
		Client:         domain.CallbackClientCodex,
		ConversationID: conversationID,
	}
	canonicalConv, ok := domain.NormalizeCallbackConversationID(conversationID)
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
		_, reason := classifyCodexRPCError(*rpcErr)
		if reason == "" {
			reason = domain.CallbackFailureUnsupportedClient
		}
		report.Reason = reason
		report.Diagnostic = fmt.Sprintf("codex thread/read rejected (code %d)", rpcErr.Code)
		return report
	}
	return evaluateThreadReadCheck(report, canonicalConv, res)
}

func classifyCheckInitError(report CapabilityReport, err error) CapabilityReport {
	var rpcErr *codexRPCError
	switch {
	case errors.As(err, &rpcErr):
		report.Reason = domain.CallbackFailureUnsupportedClient
		report.Diagnostic = fmt.Sprintf("codex initialize rejected (code %d)", rpcErr.err.Code)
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
	var parsed codexThreadReadResult
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Thread == nil {
		report.Reason = domain.CallbackFailureUnsupportedClient
		report.Diagnostic = "codex thread/read result did not contain a thread object"
		return report
	}
	gotID, ok := domain.NormalizeCallbackConversationID(parsed.Thread.ID)
	if !ok || gotID != canonicalConv {
		report.Reason = domain.CallbackFailureSessionUnavailable
		report.Diagnostic = "codex thread/read returned a different thread identifier"
		return report
	}
	report.Supported = true
	report.TargetState = parseThreadStatus(parsed.Thread.Status)
	report.Diagnostic = "codex App Server supports thread/read for bound conversation"
	return report
}

// Dispatch executes thread/read(includeTurns:false) -> thread/resume(excludeTurns:true)
// -> turn/start with the fixed service payload and zero permission overrides.
// Any ambiguous failure after turn/start is written returns unknown without blind retry.
func (a CodexAppServerAdapter) Dispatch(ctx context.Context, conversationID, payload string) DispatchResult {
	canonicalConv, ok := domain.NormalizeCallbackConversationID(conversationID)
	if !ok || !IsFixedCallbackPayload(payload) {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionUnavailable,
			Diagnostic:    "invalid canonical conversation_id or callback payload",
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, a.effectiveTimeout())
	defer cancel()

	ws, err := a.dialAndInit(callCtx)
	if err != nil {
		return classifyPreStartError(err)
	}
	defer func() { _ = ws.Close() }()

	if res, failed := codexVerifyThreadReady(callCtx, ws, canonicalConv); failed {
		return res
	}
	if res, failed := codexResumeThread(callCtx, ws, canonicalConv); failed {
		return res
	}
	return codexStartTurn(ctx, callCtx, ws, canonicalConv, payload)
}

func classifyPreStartError(err error) DispatchResult {
	var rpcErr *codexRPCError
	switch {
	case errors.As(err, &rpcErr):
		outcome, reason := classifyCodexRPCError(rpcErr.err)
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

func codexVerifyThreadReady(ctx context.Context, ws *unixWSConn, canonicalConv string) (DispatchResult, bool) {
	raw, rpcErr, err := wsCall(ctx, ws, 2, "thread/read", map[string]any{
		"threadId":     canonicalConv,
		"includeTurns": false,
	})
	if err != nil {
		if errors.Is(err, errWSProtocol) {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptUnsupportedClient,
				FailureReason: domain.CallbackFailureUnsupportedClient,
			}, true
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}, true
	}
	if rpcErr != nil {
		outcome, reason := classifyCodexRPCError(*rpcErr)
		if outcome == "" {
			outcome = domain.CallbackAttemptRetryableFailure
			reason = domain.CallbackFailureTemporaryError
		}
		return DispatchResult{Outcome: outcome, FailureReason: reason}, true
	}
	var parsed codexThreadReadResult
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Thread == nil {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnsupportedClient,
			FailureReason: domain.CallbackFailureUnsupportedClient,
		}, true
	}
	gotID, ok := domain.NormalizeCallbackConversationID(parsed.Thread.ID)
	if !ok || gotID != canonicalConv {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionUnavailable,
		}, true
	}
	busy, closed := classifyThreadStatus(parseThreadStatus(parsed.Thread.Status))
	if busy {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionBusy,
		}, true
	}
	if closed {
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureSessionClosed,
		}, true
	}
	return DispatchResult{}, false
}

func codexResumeThread(ctx context.Context, ws *unixWSConn, canonicalConv string) (DispatchResult, bool) {
	_, rpcErr, err := wsCall(ctx, ws, 3, "thread/resume", map[string]any{
		"threadId":     canonicalConv,
		"excludeTurns": true,
	})
	if err != nil {
		if errors.Is(err, errWSProtocol) {
			return DispatchResult{
				Outcome:       domain.CallbackAttemptUnsupportedClient,
				FailureReason: domain.CallbackFailureUnsupportedClient,
			}, true
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptRetryableFailure,
			FailureReason: domain.CallbackFailureTemporaryError,
		}, true
	}
	if rpcErr != nil {
		outcome, reason := classifyCodexRPCError(*rpcErr)
		if outcome == "" {
			outcome = domain.CallbackAttemptRetryableFailure
			reason = domain.CallbackFailureTemporaryError
		}
		return DispatchResult{Outcome: outcome, FailureReason: reason}, true
	}
	return DispatchResult{}, false
}

func codexStartTurn(parentCtx, callCtx context.Context, ws *unixWSConn, canonicalConv, payload string) DispatchResult {
	if deadline, ok := callCtx.Deadline(); ok {
		ws.SetDeadline(deadline)
	}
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
	if err := ws.WriteText(raw); err != nil {
		// Write itself may have partially delivered to kernel socket buffer; classify as unknown to avoid duplicate turn.
		return classifyPostStartError(parentCtx, callCtx, err)
	}
	resRaw, rpcErr, err := wsReadResponse(callCtx, ws, reqID)
	if err != nil {
		return classifyPostStartError(parentCtx, callCtx, err)
	}
	if rpcErr != nil {
		outcome, reason := classifyCodexRPCError(*rpcErr)
		if outcome != "" {
			return DispatchResult{Outcome: outcome, FailureReason: reason}
		}
		return DispatchResult{
			Outcome:       domain.CallbackAttemptUnknown,
			UnknownReason: domain.CallbackUnknownAmbiguousResponse,
		}
	}
	return DispatchResult{
		Outcome:   domain.CallbackAttemptAccepted,
		ClientRef: extractTurnClientRef(resRaw),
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

func extractTurnClientRef(raw json.RawMessage) string {
	var parsed codexTurnStartResult
	if json.Unmarshal(raw, &parsed) != nil {
		return ""
	}
	ref := strings.TrimSpace(parsed.TurnID)
	if ref == "" && parsed.Turn != nil {
		ref = strings.TrimSpace(parsed.Turn.ID)
	}
	if !domain.ValidCallbackClientRef(ref) {
		return ""
	}
	return ref
}
