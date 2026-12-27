package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

// ErrWriteModeDisabled is returned when a mutation is attempted on a read-only
// TUI Client (started without --write).
var ErrWriteModeDisabled = errors.New("write mode is disabled (start arteltui with --write)")

// WriteHTTPStatusError distinguishes deterministic server rejections (such as
// HTTP 409 conflict or 400 invalid) from uncertain transport/server failures
// where the daemon may have committed the mutation before the response was lost.
type WriteHTTPStatusError struct {
	StatusCode int
	Code       string
	Message    string
	Uncertain  bool
}

func (e *WriteHTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Uncertain {
		return "ответ сервера не получен"
	}
	return fmt.Sprintf("HTTP %d", e.StatusCode)
}

// IsConflict reports whether the server deterministically rejected the write with HTTP 409.
func (e *WriteHTTPStatusError) IsConflict() bool {
	return e != nil && !e.Uncertain && e.StatusCode == http.StatusConflict
}

// IsUncertain reports whether the mutation outcome on the daemon is unknown
// (network drop, timeout, 5xx, or truncated response after sending POST).
func (e *WriteHTTPStatusError) IsUncertain() bool {
	return e != nil && e.Uncertain
}

// NewClientWithOptions constructs a validated loopback HTTP client for arteld.
// Write mutations are physically blocked unless writeEnabled is true.
func NewClientWithOptions(connection local.DaemonConnection, token string, writeEnabled bool) (*Client, error) {
	c, err := NewClient(connection, token)
	if err != nil {
		return nil, err
	}
	c.writeEnabled = writeEnabled
	return c, nil
}

// WriteEnabled reports whether explicit owner write mode (--write) is enabled.
func (c *Client) WriteEnabled() bool {
	return c != nil && c.writeEnabled
}

func (c *Client) postJSONWithKey(ctx context.Context, path, idempotencyKey string, payload, out any) error {
	if !c.WriteEnabled() {
		return ErrWriteModeDisabled
	}
	if !isCanonicalUUID(idempotencyKey) {
		return &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "некорректный ключ идемпотентности"}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "не удалось подготовить запрос"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "некорректный HTTP-запрос"}
	}
	// Disable transparent net/http.Transport retries on reused connections so a
	// dropped response always enters explicit receipt reconciliation first.
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	// #nosec G704 -- Numeric IPv4 loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		return &WriteHTTPStatusError{
			Uncertain: true,
			Message:   "потерян ответ от arteld после отправки (таймаут или обрыв связи)",
		}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return &WriteHTTPStatusError{
			Uncertain: true,
			Message:   "обрыв при чтении ответа от arteld после отправки",
		}
	}
	if len(data) > maxResponseBytes {
		return &WriteHTTPStatusError{
			Uncertain: true,
			Message:   "ответ arteld превысил лимит размера после отправки",
		}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ErrUnauthorized
	}
	if resp.StatusCode >= 500 {
		return &WriteHTTPStatusError{
			StatusCode: resp.StatusCode,
			Uncertain:  true,
			Message:    fmt.Sprintf("ошибка сервера (HTTP %d) — исход требует сверки по квитанции", resp.StatusCode),
		}
	}
	if resp.StatusCode != http.StatusOK {
		code, msg := parseAPIErrorBody(data, c.secret())
		if msg == "" {
			msg = fmt.Sprintf("сервер отклонил операцию (HTTP %d)", resp.StatusCode)
		}
		return &WriteHTTPStatusError{
			StatusCode: resp.StatusCode,
			Code:       code,
			Message:    msg,
		}
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(data))
		if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
			return &WriteHTTPStatusError{
				Uncertain: true,
				Message:   "некорректный JSON в ответе arteld — исход требует сверки по квитанции",
			}
		}
	}
	return nil
}

func parseAPIErrorBody(data []byte, secret string) (string, string) {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return "", ""
	}
	return SanitizeInline(e.Code), SanitizeInline(RedactSecret(strings.TrimSpace(e.Message), secret))
}

// AnswerDecision submits an owner decision answer via POST /acp/v1/requests/{id}/decisions/{decision}/answer.
func (c *Client) AnswerDecision(ctx context.Context, requestID, decisionID, idempotencyKey, choice string) (domain.RequestDecision, error) {
	if !c.WriteEnabled() {
		return domain.RequestDecision{}, ErrWriteModeDisabled
	}
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(decisionID) {
		return domain.RequestDecision{}, &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "некорректный идентификатор запроса или вопроса"}
	}
	var out domain.RequestDecision
	payload := map[string]any{
		"choice":         choice,
		"responder_kind": string(domain.ExternalAssistanceHuman),
	}
	path := "/acp/v1/requests/" + requestID + "/decisions/" + decisionID + "/answer"
	if err := c.postJSONWithKey(ctx, path, idempotencyKey, payload, &out); err != nil {
		return domain.RequestDecision{}, err
	}
	return c.redactDecision(out), nil
}

// DecideRequestPlan submits an owner plan approval decision via POST /acp/v1/requests/{id}/plan-decision.
// expectedStatus fences awaiting_approval vs research_blocked transitions; when rejecting a
// research_blocked request, expectedBlockID also fences the transaction against ABA block changes.
func (c *Client) DecideRequestPlan(ctx context.Context, requestID, idempotencyKey string, expectedVersion int64, decision, note, expectedStatus, expectedBlockID string) (domain.RequestPlanDecisionResult, error) {
	if !c.WriteEnabled() {
		return domain.RequestPlanDecisionResult{}, ErrWriteModeDisabled
	}
	if !isCanonicalUUID(requestID) {
		return domain.RequestPlanDecisionResult{}, &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "некорректный идентификатор запроса"}
	}
	payload := map[string]any{
		"expected_version": expectedVersion,
		"decision":         decision,
	}
	if strings.TrimSpace(note) != "" {
		payload["note"] = strings.TrimSpace(note)
	}
	if expectedStatus != "" {
		payload["expected_status"] = expectedStatus
	}
	if expectedBlockID != "" {
		payload["expected_block_id"] = expectedBlockID
	}
	var out domain.RequestPlanDecisionResult
	path := "/acp/v1/requests/" + requestID + "/plan-decision"
	if err := c.postJSONWithKey(ctx, path, idempotencyKey, payload, &out); err != nil {
		return domain.RequestPlanDecisionResult{}, err
	}
	out.Request = c.redactRequest(out.Request)
	return out, nil
}

// RetryRequestResearch submits an owner research-retry via POST /acp/v1/requests/{id}/research-retry,
// fencing the transaction on expectedVersion and expectedBlockID to prevent ABA retries.
func (c *Client) RetryRequestResearch(ctx context.Context, requestID, idempotencyKey string, expectedVersion int64, expectedBlockID, note string) (domain.Request, error) {
	if !c.WriteEnabled() {
		return domain.Request{}, ErrWriteModeDisabled
	}
	if !isCanonicalUUID(requestID) {
		return domain.Request{}, &WriteHTTPStatusError{StatusCode: http.StatusBadRequest, Code: "invalid", Message: "некорректный идентификатор запроса"}
	}
	payload := map[string]any{
		"expected_version": expectedVersion,
	}
	if expectedBlockID != "" {
		payload["expected_block_id"] = expectedBlockID
	}
	if strings.TrimSpace(note) != "" {
		payload["note"] = strings.TrimSpace(note)
	}
	var out domain.Request
	path := "/acp/v1/requests/" + requestID + "/research-retry"
	if err := c.postJSONWithKey(ctx, path, idempotencyKey, payload, &out); err != nil {
		return domain.Request{}, err
	}
	return c.redactRequest(out), nil
}

// GetRequestProposals fetches the request's plan approval status and latest (or all) proposals.
func (c *Client) GetRequestProposals(ctx context.Context, requestID string, latest bool) (domain.RequestProposalList, error) {
	if !isCanonicalUUID(requestID) {
		return domain.RequestProposalList{}, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	path := "/acp/v1/requests/" + requestID + "/proposals"
	if latest {
		path += "?latest=true"
	}
	var out domain.RequestProposalList
	if err := c.getJSON(ctx, path, &out); err != nil {
		return domain.RequestProposalList{}, err
	}
	sec := c.secret()
	for i := range out.Proposals {
		out.Proposals[i].ProposalText = RedactSecret(out.Proposals[i].ProposalText, sec)
		out.Proposals[i].DecisionNote = RedactSecret(out.Proposals[i].DecisionNote, sec)
	}
	if out.PlanApproval != nil {
		pa := *out.PlanApproval
		pa.LastRevisionNote = RedactSecret(pa.LastRevisionNote, sec)
		pa.RejectedReason = RedactSecret(pa.RejectedReason, sec)
		out.PlanApproval = &pa
	}
	return out, nil
}

// GetMutationReceipt performs a read-only lookup of a durable idempotency receipt
// via GET /acp/v1/receipts/{key} for safe post-network-error reconciliation.
func (c *Client) GetMutationReceipt(ctx context.Context, key string) (store.MutationReceiptStatus, error) {
	if !isCanonicalUUID(key) {
		return store.MutationReceiptStatus{}, fmt.Errorf("%w: invalid receipt key", ErrUnavailable)
	}
	var env struct {
		Key    string `json:"key"`
		Found  *bool  `json:"found"`
		Method string `json:"method,omitempty"`
		Path   string `json:"path,omitempty"`
		Status int    `json:"status,omitempty"`
	}
	if err := c.getJSON(ctx, "/acp/v1/receipts/"+key, &env); err != nil {
		return store.MutationReceiptStatus{}, err
	}
	if env.Found == nil || env.Key != key {
		return store.MutationReceiptStatus{}, fmt.Errorf("%w: incomplete or mismatched receipt response", ErrUnavailable)
	}
	return store.MutationReceiptStatus{
		Key:    env.Key,
		Found:  *env.Found,
		Method: env.Method,
		Path:   env.Path,
		Status: env.Status,
	}, nil
}
