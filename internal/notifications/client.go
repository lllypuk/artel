// Package notifications implements the owner-only external notify-only client
// adapters (starting with agterm), opaque notification signaling, owner detail
// inspection, recovery guidance, and long-lived SSE + reconcile receiver for
// Artel autonomous request notifications.
package notifications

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
	Status                 int    `json:"-"`
	Code                   string `json:"code"`
	Message                string `json:"message"`
	CurrentVersion         int64  `json:"current_version,omitempty"`
	BlockingNotificationID string `json:"blocking_notification_id,omitempty"`
}

// Error formats the HTTP status and sanitized error message.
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

// SessionBlockingNotificationID returns the structured blocking notification UUID
// reported when arteld rejects a claim with HTTP 409 code="conflict" due to an active
// or unresolved daemon_restart reservation on the target session.
func SessionBlockingNotificationID(err error) (string, bool) {
	apiErr, ok := IsAPIError(err)
	if !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "conflict" {
		return "", false
	}
	if !isCanonicalUUID(apiErr.BlockingNotificationID) {
		return "", false
	}
	return apiErr.BlockingNotificationID, true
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

// Client talks to arteld's owner-only /acp/v1 notification and request detail endpoints.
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
		return validationError{err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// #nosec G704 -- Numeric loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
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
		return errors.New("invalid API response")
	}
	if len(data) > maxResponseBytes {
		return ErrResponseTooLarge
	}
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	return decodeStrictJSON(data, out)
}

func decodeAPIError(status int, data []byte) error {
	apiErr := &APIError{Status: status}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(apiErr); err != nil || dec.Decode(new(any)) != io.EOF || (apiErr.Code == "" && apiErr.Message == "") {
		return &APIError{Status: status, Message: http.StatusText(status)}
	}
	return apiErr
}

func decodeStrictJSON(data []byte, out any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid API JSON response")
	}
	return nil
}

// PutBinding creates or updates an explicit notify-only binding on a request.
func (c *Client) PutBinding(ctx context.Context, requestID, key string, in store.PutNotificationBindingInput) (domain.NotificationBinding, error) {
	var out domain.NotificationBinding
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical request and idempotency UUIDs required"}
	}
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(in.SessionID)
	if !domain.ValidNotificationClient(in.Client) || !ok {
		return out, validationError{"supported notification client and canonical session UUID required"}
	}
	in.SessionID = canonicalSessionID
	if in.ExpectedVersion != nil && *in.ExpectedVersion < 0 {
		return out, validationError{"non-negative expected_version required"}
	}
	err := c.doJSON(ctx, http.MethodPut, "/acp/v1/requests/"+requestID+"/notification-binding", key, in, &out)
	return out, err
}

// GetBinding retrieves the latest explicit notification binding for a request.
func (c *Client) GetBinding(ctx context.Context, requestID string) (domain.NotificationBinding, error) {
	var out domain.NotificationBinding
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/notification-binding", "", nil, &out)
	return out, err
}

// DeleteBinding revokes the active notification binding for a request.
func (c *Client) DeleteBinding(ctx context.Context, requestID, key string, expectedVersion *int64) (domain.NotificationBinding, error) {
	var out domain.NotificationBinding
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical request and idempotency UUIDs required"}
	}
	path := "/acp/v1/requests/" + requestID + "/notification-binding"
	if expectedVersion != nil {
		if *expectedVersion < 1 {
			return out, validationError{"positive expected_version required"}
		}
		path += "?expected_version=" + strconv.FormatInt(*expectedVersion, 10)
	}
	err := c.doJSON(ctx, http.MethodDelete, path, key, nil, &out)
	return out, err
}

func validateNotificationListQuery(q store.NotificationQuery) error {
	if q.After < 0 {
		return validationError{"non-negative after cursor required"}
	}
	if q.Limit < 0 || q.Limit > maxListPageSize {
		return validationError{"limit must be between 1 and 500"}
	}
	for _, id := range []string{q.RequestID, q.ProjectID, q.BindingID} {
		if id != "" && !isCanonicalUUID(id) {
			return validationError{"canonical UUID filter required"}
		}
	}
	if q.State != "" && !domain.ValidNotificationState(q.State) {
		return validationError{"invalid notification state"}
	}
	if q.Kind != "" && !domain.ValidNotificationKind(q.Kind) {
		return validationError{"invalid notification kind"}
	}
	return nil
}

func buildNotificationListPath(q store.NotificationQuery) (string, error) {
	if err := validateNotificationListQuery(q); err != nil {
		return "", err
	}
	v := url.Values{}
	for name, val := range map[string]string{
		"request_id": q.RequestID,
		"project_id": q.ProjectID,
		"binding_id": q.BindingID,
		"state":      q.State,
		"kind":       q.Kind,
	} {
		if val != "" {
			v.Set(name, val)
		}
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
	if encoded := v.Encode(); encoded != "" {
		return "/acp/v1/notifications?" + encoded, nil
	}
	return "/acp/v1/notifications", nil
}

// ListNotifications fetches one bounded chronological page of notifications.
func (c *Client) ListNotifications(ctx context.Context, q store.NotificationQuery) (store.NotificationPage, error) {
	var page store.NotificationPage
	path, err := buildNotificationListPath(q)
	if err != nil {
		return page, err
	}
	err = c.doJSON(ctx, http.MethodGet, path, "", nil, &page)
	return page, err
}

// ListAllNotifications paginates through every matching notification page after q.After.
func (c *Client) ListAllNotifications(ctx context.Context, q store.NotificationQuery) ([]domain.RequestNotification, string, error) {
	if q.Limit == 0 {
		q.Limit = maxListPageSize
	}
	var all []domain.RequestNotification
	var instanceID string
	for {
		page, err := c.ListNotifications(ctx, q)
		if err != nil {
			return nil, "", err
		}
		if instanceID == "" {
			instanceID = page.InstanceID
		} else if page.InstanceID != instanceID {
			return nil, "", &APIError{Status: http.StatusConflict, Code: "reset_required", Message: "daemon instance changed during pagination"}
		}
		all = append(all, page.Notifications...)
		if !page.HasMore {
			return all, instanceID, nil
		}
		if page.NextAfter <= q.After {
			return nil, "", errors.New("non-advancing notification pagination cursor")
		}
		q.After = page.NextAfter
	}
}

// GetNotification fetches one notification together with its first bounded page of attempt history.
func (c *Client) GetNotification(ctx context.Context, notificationID string) (domain.RequestNotificationDetail, error) {
	return c.GetNotificationPage(ctx, notificationID, store.NotificationDetailQuery{})
}

// GetNotificationState fetches one notification record without its attempt list (attempts_limit=0).
func (c *Client) GetNotificationState(ctx context.Context, notificationID string) (domain.RequestNotification, error) {
	detail, err := c.GetNotificationPage(ctx, notificationID, store.NotificationDetailQuery{
		AttemptsLimit:    0,
		HasAttemptsLimit: true,
	})
	if err != nil {
		return domain.RequestNotification{}, err
	}
	return detail.Notification, nil
}

// GetNotificationPage fetches one notification together with a bounded chronological page of attempts.
func (c *Client) GetNotificationPage(ctx context.Context, notificationID string, q store.NotificationDetailQuery) (domain.RequestNotificationDetail, error) {
	var detail domain.RequestNotificationDetail
	if !isCanonicalUUID(notificationID) {
		return detail, validationError{"canonical notification UUID required"}
	}
	if q.AttemptsAfter < 0 {
		return detail, validationError{"non-negative attempts_after cursor required"}
	}
	if q.AttemptsLimit < 0 || q.AttemptsLimit > maxListPageSize {
		return detail, validationError{"attempts_limit must be between 0 and 500"}
	}
	v := url.Values{}
	if q.AttemptsAfter > 0 {
		v.Set("attempts_after", strconv.Itoa(q.AttemptsAfter))
	}
	if q.HasAttemptsLimit || q.AttemptsLimit > 0 {
		v.Set("attempts_limit", strconv.Itoa(q.AttemptsLimit))
	}
	path := "/acp/v1/notifications/" + notificationID
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.doJSON(ctx, http.MethodGet, path, "", nil, &detail)
	return detail, err
}

// ClaimNotification atomically claims a pending notification for delivery.
func (c *Client) ClaimNotification(ctx context.Context, notificationID, key string, in store.ClaimNotificationInput) (domain.NotificationClaimResult, error) {
	var res domain.NotificationClaimResult
	if !isCanonicalUUID(notificationID) || !isCanonicalUUID(key) {
		return res, validationError{"canonical notification and idempotency UUIDs required"}
	}
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(in.SessionID)
	if in.ExpectedVersion < 1 || !isCanonicalUUID(in.BindingID) || !ok || !domain.ValidReceiverID(in.ReceiverID) {
		return res, validationError{"invalid claim parameters"}
	}
	in.SessionID = canonicalSessionID
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/notifications/"+notificationID+"/claim", key, in, &res)
	return res, err
}

// RecordAttempt submits the outcome of an active delivering attempt using key.
func (c *Client) RecordAttempt(ctx context.Context, notificationID, attemptID, key string, in store.RecordNotificationAttemptInput) (domain.NotificationClaimResult, error) {
	var res domain.NotificationClaimResult
	if !isCanonicalUUID(notificationID) || !isCanonicalUUID(attemptID) || !isCanonicalUUID(key) {
		return res, validationError{"canonical notification, attempt, and idempotency UUIDs required"}
	}
	if !domain.ValidNotificationAttemptOutcome(in.Outcome) {
		return res, validationError{"invalid attempt outcome"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/notifications/"+notificationID+"/attempts/"+attemptID, key, in, &res)
	return res, err
}

// ConfirmNotification explicitly records owner/display confirmation for a queued notification.
func (c *Client) ConfirmNotification(ctx context.Context, notificationID, key string, expectedVersion int64) (domain.RequestNotification, error) {
	var out domain.RequestNotification
	if !isCanonicalUUID(notificationID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical notification and idempotency UUIDs required"}
	}
	if expectedVersion < 1 {
		return out, validationError{"positive expected_version required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/notifications/"+notificationID+"/confirm", key, store.ConfirmNotificationInput{
		ExpectedVersion: expectedVersion,
	}, &out)
	return out, err
}

// ResolveNotification performs explicit owner recovery for delivering or unknown notifications.
func (c *Client) ResolveNotification(ctx context.Context, notificationID, key string, in store.ResolveNotificationInput) (domain.RequestNotification, error) {
	var out domain.RequestNotification
	if !isCanonicalUUID(notificationID) || !isCanonicalUUID(key) {
		return out, validationError{"canonical notification and idempotency UUIDs required"}
	}
	if !domain.ValidNotificationResolveAction(in.Action) || in.ExpectedVersion < 1 {
		return out, validationError{"valid action and positive expected_version required"}
	}
	err := c.doJSON(ctx, http.MethodPost, "/acp/v1/notifications/"+notificationID+"/resolve", key, in, &out)
	return out, err
}

// FindDecision locates one decision on requestID by paginating owner-readable decisions.
func (c *Client) FindDecision(ctx context.Context, requestID, decisionID string) (domain.RequestDecision, bool, error) {
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(decisionID) {
		return domain.RequestDecision{}, false, validationError{"canonical request and decision UUIDs required"}
	}
	var after int64
	for {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(decisionPageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.RequestDecision `json:"items"`
			NextAfter int64                    `json:"next_after"`
		}
		if err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/decisions?"+v.Encode(), "", nil, &page); err != nil {
			return domain.RequestDecision{}, false, err
		}
		for _, item := range page.Items {
			if item.ID == decisionID {
				return item, true, nil
			}
		}
		if page.NextAfter <= 0 {
			return domain.RequestDecision{}, false, nil
		}
		if page.NextAfter <= after {
			return domain.RequestDecision{}, false, errors.New("non-advancing decision pagination cursor")
		}
		after = page.NextAfter
	}
}

// GetRequest reads the autonomous work request record and outcome/workspace metadata.
func (c *Client) GetRequest(ctx context.Context, requestID string) (domain.Request, error) {
	var out domain.Request
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID, "", nil, &out)
	return out, err
}

// GetRequestOutcome reads the saved result and workspace metadata for requestID.
func (c *Client) GetRequestOutcome(ctx context.Context, requestID string) (domain.RequestOutcome, error) {
	var out domain.RequestOutcome
	if !isCanonicalUUID(requestID) {
		return out, validationError{"canonical request UUID required"}
	}
	err := c.doJSON(ctx, http.MethodGet, "/acp/v1/requests/"+requestID+"/result", "", nil, &out)
	return out, err
}

// GetRequestReview reads one revmux review record by request and review UUID.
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
