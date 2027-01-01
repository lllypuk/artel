package callbacks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const (
	maxResponseBytes = 4 * 1024 * 1024
	defaultTimeout   = 10 * time.Second
	maxListPageSize  = 500
	decisionPageSize = 8
)

// ErrResponseTooLarge indicates an HTTP JSON response exceeded maxResponseBytes.
var ErrResponseTooLarge = errors.New("API response exceeded maximum size")

// APIError captures a structured public error returned by arteld.
type APIError struct {
	Status             int    `json:"-"`
	Code               string `json:"code"`
	Message            string `json:"message"`
	CurrentVersion     int64  `json:"current_version,omitempty"`
	BlockingCallbackID string `json:"blocking_callback_id,omitempty"`
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Message, e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (HTTP %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("API rejected request (HTTP %d)", e.Status)
}

type validationError struct{ msg string }

func (e validationError) Error() string { return e.msg }

// IsAPIError extracts a structured APIError if err wraps one.
func IsAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr, true
	}
	return nil, false
}

// IsConflict reports whether err represents an HTTP 409 conflict.
func IsConflict(err error) bool {
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusConflict
}

// ConversationBlockingCallbackID returns the structured blocking callback UUID
// when arteld rejects a claim due to an active conversation reservation.
func ConversationBlockingCallbackID(err error) (string, bool) {
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "conflict" {
		return "", false
	}
	if !isCanonicalUUID(apiErr.BlockingCallbackID) {
		return "", false
	}
	return apiErr.BlockingCallbackID, true
}

// IsNotFound reports whether err represents an HTTP 404 not found error.
func IsNotFound(err error) bool {
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusNotFound
}

// IsUnauthorized reports whether err represents an HTTP 401 unauthorized error.
func IsUnauthorized(err error) bool {
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Status == http.StatusUnauthorized
}

// IsResetRequired reports whether err indicates a cursor/instance reset error.
func IsResetRequired(err error) bool {
	if errors.Is(err, requestevents.ErrResetRequired) || errors.Is(err, local.ErrDaemonDatabaseChanged) {
		return true
	}
	apiErr, ok := IsAPIError(err)
	return ok && apiErr.Code == "reset_required"
}

// IsTransient reports whether err represents a transport, timeout, 429, or 5xx
// failure whose server outcome may be retryable or unknown.
func IsTransient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, ErrResponseTooLarge) || IsResetRequired(err) {
		return false
	}
	var valErr validationError
	if errors.As(err, &valErr) {
		return false
	}
	if apiErr, ok := IsAPIError(err); ok {
		return apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= http.StatusInternalServerError
	}
	return true
}

func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

// Client talks to arteld's owner-only /acp/v1 callback and request detail endpoints.
type Client struct {
	connection local.DaemonConnection
	endpoint   string
	token      string
	http       *http.Client
}

// NewClient constructs an owner-authenticated client validated against a
// numeric IPv4 loopback endpoint.
func NewClient(connection local.DaemonConnection, token string) (*Client, error) {
	if strings.TrimSpace(token) == "" {
		return nil, validationError{"owner credential required"}
	}
	return &Client{
		connection: connection,
		endpoint:   connection.Endpoint(),
		token:      token,
		http:       connection.HTTPClient(defaultTimeout),
	}, nil
}

// Events uses the same verified address and database as the command client.
func (c *Client) Events() (*requestevents.Client, error) {
	return requestevents.NewClient(c.connection, c.token)
}

// Close releases idle HTTP connections held by the client.
func (c *Client) Close() {
	if c == nil || c.http == nil {
		return
	}
	c.http.CloseIdleConnections()
}

func (c *Client) doJSON(ctx context.Context, method, path, key string, body, out any) error {
	var payload []byte
	var err error
	if body != nil {
		payload, err = json.Marshal(body)
		if err != nil {
			return validationError{"unable to encode request payload"}
		}
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+path, reader)
	if err != nil {
		return validationError{"unable to construct HTTP request"}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// #nosec G704 -- Endpoint validated as numeric IPv4 loopback; proxies and redirects disabled.
	resp, err := c.http.Do(req)
	if errors.Is(err, local.ErrDaemonDatabaseChanged) {
		return requestevents.ErrResetRequired
	}
	if err != nil {
		return fmt.Errorf("local API unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("unable to read API response: %w", err)
	}
	if len(data) > maxResponseBytes {
		return ErrResponseTooLarge
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{Status: resp.StatusCode}
		_ = json.Unmarshal(data, apiErr)
		return apiErr
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid API response JSON")
	}
	return nil
}

// PutBinding creates or updates an explicit post-turn callback binding.
func (c *Client) PutBinding(ctx context.Context, requestID, key string, in store.PutCallbackBindingInput) (domain.CallbackBinding, error) {
	var out domain.CallbackBinding
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical request and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPut, "/acp/v1/requests/"+requestID+"/callback-binding", key, in, &out)
	return out, err
}

// GetBinding returns the latest callback binding for requestID.
func (c *Client) GetBinding(ctx context.Context, requestID string) (domain.CallbackBinding, error) {
	var out domain.CallbackBinding
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/callback-binding", "", nil, &out)
	return out, err
}

// DeleteBinding revokes the active callback binding for requestID.
func (c *Client) DeleteBinding(ctx context.Context, requestID, key string, expectedVersion *int64) (domain.CallbackBinding, error) {
	var out domain.CallbackBinding
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical request and idempotency UUIDs required"}
	}
	path := "/acp/v1/requests/" + requestID + "/callback-binding"
	if expectedVersion != nil {
		path += "?expected_version=" + strconv.FormatInt(*expectedVersion, 10)
	}
	err := c.doJSON(ctx, http.MethodDelete, path, key, nil, &out)
	return out, err
}

// ListCallbacks fetches one bounded chronological page of callbacks.
func (c *Client) ListCallbacks(ctx context.Context, q store.CallbackQuery) (store.CallbackPage, error) {
	var out store.CallbackPage
	v := url.Values{}
	if q.RequestID != "" {
		v.Set("request_id", q.RequestID)
	}
	if q.ProjectID != "" {
		v.Set("project_id", q.ProjectID)
	}
	if q.BindingID != "" {
		v.Set("binding_id", q.BindingID)
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	if q.Kind != "" {
		v.Set("kind", q.Kind)
	}
	if q.ActiveOnly {
		v.Set("active_only", "true")
	}
	if q.After > 0 {
		v.Set("after", strconv.FormatInt(q.After, 10))
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	path := "/acp/v1/callbacks"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doJSON(ctx, http.MethodGet, path, "", nil, &out)
	return out, err
}

// ListAllCallbacks pages through all matching callbacks, verifying a consistent instance_id.
func (c *Client) ListAllCallbacks(ctx context.Context, q store.CallbackQuery) ([]domain.RequestCallback, string, error) {
	q.Limit = maxListPageSize
	var all []domain.RequestCallback
	var instID string
	for {
		page, err := c.ListCallbacks(ctx, q)
		if err != nil {
			return nil, "", err
		}
		if instID == "" {
			instID = page.InstanceID
		} else if page.InstanceID != instID {
			return nil, "", &APIError{Status: http.StatusConflict, Code: "reset_required", Message: "instance changed during paging"}
		}
		all = append(all, page.Callbacks...)
		if !page.HasMore || page.NextAfter <= q.After {
			return all, instID, nil
		}
		q.After = page.NextAfter
	}
}

// GetCallbackPage fetches one callback with bounded chronological attempt pagination and timing.
func (c *Client) GetCallbackPage(ctx context.Context, callbackID string, q store.CallbackDetailQuery) (domain.RequestCallbackDetail, error) {
	var out domain.RequestCallbackDetail
	if !isCanonicalUUID(callbackID) {
		return out, validationError{"canonical callback UUID required"}
	}
	v := url.Values{}
	if q.AttemptsAfter > 0 {
		v.Set("attempts_after", strconv.Itoa(q.AttemptsAfter))
	}
	if q.HasAttemptsLimit || q.AttemptsLimit > 0 {
		v.Set("attempts_limit", strconv.Itoa(q.AttemptsLimit))
	}
	path := "/acp/v1/callbacks/" + callbackID
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doJSON(ctx, http.MethodGet, path, "", nil, &out)
	return out, err
}

// GetCallbackState reads only the current callback state and timing (attempts_limit=0).
func (c *Client) GetCallbackState(ctx context.Context, callbackID string) (domain.RequestCallback, domain.CallbackTiming, error) {
	detail, err := c.GetCallbackPage(ctx, callbackID, store.CallbackDetailQuery{
		AttemptsLimit:    0,
		HasAttemptsLimit: true,
	})
	return detail.Callback, detail.Timing, err
}

// ClaimCallback atomically claims one pending callback for dispatch.
func (c *Client) ClaimCallback(ctx context.Context, callbackID, key string, in store.ClaimCallbackInput) (domain.CallbackClaimResult, error) {
	var out domain.CallbackClaimResult
	if !isCanonicalUUID(callbackID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical callback and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/callbacks/"+callbackID+"/claim", key, in, &out)
	return out, err
}

// RecordAttempt records the outcome of an active dispatching attempt.
func (c *Client) RecordAttempt(ctx context.Context, callbackID, attemptID, key string, in store.RecordCallbackAttemptInput) (domain.CallbackClaimResult, error) {
	var out domain.CallbackClaimResult
	if !isCanonicalUUID(callbackID) || !isCanonicalUUID(attemptID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical callback, attempt, and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/callbacks/"+callbackID+"/attempts/"+attemptID, key, in, &out)
	return out, err
}

// AckProcessing explicitly confirms that the initiator started processing an accepted callback.
func (c *Client) AckProcessing(ctx context.Context, callbackID, key string, expectedVersion int64) (domain.RequestCallback, error) {
	var out domain.RequestCallback
	if !isCanonicalUUID(callbackID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical callback and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/callbacks/"+callbackID+"/ack", key, store.AckCallbackInput{
		ExpectedVersion: expectedVersion,
	}, &out)
	return out, err
}

// ConfirmReply explicitly confirms that the initiator delivered one reply in the dialogue.
func (c *Client) ConfirmReply(ctx context.Context, callbackID, key string, expectedVersion int64) (domain.RequestCallback, error) {
	var out domain.RequestCallback
	if !isCanonicalUUID(callbackID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical callback and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/callbacks/"+callbackID+"/confirm-reply", key, store.ConfirmCallbackReplyInput{
		ExpectedVersion: expectedVersion,
	}, &out)
	return out, err
}

// ResolveCallback explicitly recovers a dispatching or unknown callback.
func (c *Client) ResolveCallback(ctx context.Context, callbackID, key string, in store.ResolveCallbackInput) (domain.RequestCallback, error) {
	var out domain.RequestCallback
	if !isCanonicalUUID(callbackID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical callback and idempotency UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/callbacks/"+callbackID+"/resolve", key, in, &out)
	return out, err
}

// GetRequest reads one autonomous request record for owner details.
func (c *Client) GetRequest(ctx context.Context, requestID string) (domain.Request, error) {
	var out domain.Request
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID, "", nil, &out)
	return out, err
}

// FindDecision locates decisionID across the request's decision pages.
func (c *Client) FindDecision(ctx context.Context, requestID, decisionID string) (domain.RequestDecision, bool, error) {
	var zero domain.RequestDecision
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(decisionID) {
		return zero, false, validationError{"canonical request and decision UUIDs required"}
	}
	var after int64
	for {
		path := fmt.Sprintf("/acp/v1/requests/%s/decisions?after=%d&limit=%d", requestID, after, decisionPageSize)
		var page struct {
			Items     []domain.RequestDecision `json:"items"`
			NextAfter int64                    `json:"next_after"`
		}
		if err := c.doJSON(ctx, http.MethodGet, path, "", nil, &page); err != nil {
			return zero, false, err
		}
		for _, dec := range page.Items {
			if dec.ID == decisionID {
				return dec, true, nil
			}
		}
		if page.NextAfter <= after {
			return zero, false, nil
		}
		after = page.NextAfter
	}
}

// GetRequestReview fetches one external review round for work_blocked details.
func (c *Client) GetRequestReview(ctx context.Context, requestID, reviewID string) (domain.RequestReview, error) {
	var out domain.RequestReview
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(reviewID) {
		return out, validationError{"canonical request and review UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/reviews/"+reviewID, "", nil, &out)
	return out, err
}

// GetCardReview fetches one per-card review round for task_result_v1 work_blocked details.
func (c *Client) GetCardReview(ctx context.Context, requestID, cardID, reviewID string) (domain.CardReview, error) {
	var out domain.CardReview
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(cardID) || !isCanonicalUUID(reviewID) {
		return out, validationError{"canonical request, card, and review UUIDs required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/cards/"+cardID+"/reviews/"+reviewID, "", nil, &out)
	return out, err
}

// GetRequestOutcome fetches the persisted request outcome for request_completed details.
func (c *Client) GetRequestOutcome(ctx context.Context, requestID string) (domain.RequestOutcome, error) {
	var out domain.RequestOutcome
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/result", "", nil, &out)
	return out, err
}
