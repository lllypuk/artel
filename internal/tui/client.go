package tui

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
	"sync"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const (
	maxResponseBytes      = 4 * 1024 * 1024
	httpRequestTimeout    = 8 * time.Second
	pageSize              = 50
	maxRequestPages       = 8
	maxCardPages          = 8
	maxDecisionPages      = 8
	maxChannelPages       = 5
	maxReviewPages        = 2
	maxLiveRequestMetrics = 32
	maxEventCatchupPages  = 4
	eventCatchupPageSize  = 500
	projectFetchWorkers   = 4
)

var (
	// ErrUnauthorized indicates the owner bearer token was rejected (HTTP 401).
	ErrUnauthorized = errors.New("owner credential rejected")
	// ErrNotFound indicates the requested resource was not found (HTTP 404).
	ErrNotFound = errors.New("resource not found")
	// ErrUnavailable indicates a transport, timeout, or server-side failure.
	ErrUnavailable = errors.New("local API unavailable")
)

// Client is a strictly read-only HTTP observer for arteld.
// It only issues GET requests and never mutates daemon state.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
	events   *requestevents.Client

	mu            sync.Mutex
	cardTitles    map[string]string
	decisionCache map[string]domain.RequestDecision
}

// NewClient constructs a validated read-only HTTP client for a loopback arteld.
func NewClient(endpoint, token string) (*Client, error) {
	if err := local.Endpoint(endpoint); err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("owner credential required")
	}
	evClient, err := requestevents.NewClient(endpoint, token)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{Proxy: nil}
	return &Client{
		endpoint: endpoint,
		token:    token,
		http: &http.Client{
			Transport: transport,
			Timeout:   httpRequestTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		events:        evClient,
		cardTitles:    make(map[string]string),
		decisionCache: make(map[string]domain.RequestDecision),
	}, nil
}

// Endpoint returns the validated loopback endpoint URL (never contains credentials).
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.endpoint
}

// Close releases idle HTTP connections held by the client.
func (c *Client) Close() {
	if c == nil {
		return
	}
	if c.http != nil {
		if tr, ok := c.http.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}
	}
	if c.events != nil {
		c.events.Close()
	}
}

func isCanonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u != uuid.Nil() && u.String() == s
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+path, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- Numeric IPv4 loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}
		return ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes {
		return fmt.Errorf("%w: invalid response size", ErrUnavailable)
	}
	if resp.StatusCode != http.StatusOK {
		return classifyHTTPStatus(resp.StatusCode)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("%w: malformed JSON", ErrUnavailable)
	}
	return nil
}

func classifyHTTPStatus(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusNotFound:
		return ErrNotFound
	default:
		return fmt.Errorf("%w (HTTP %d)", ErrUnavailable, status)
	}
}

// ListProjects fetches all registered projects via GET /v1/projects.
func (c *Client) ListProjects(ctx context.Context) ([]app.ProjectSummary, error) {
	var resp struct {
		Items []app.ProjectSummary `json:"items"`
	}
	if err := c.getJSON(ctx, "/v1/projects", &resp); err != nil {
		return nil, err
	}
	if resp.Items == nil {
		return []app.ProjectSummary{}, nil
	}
	return resp.Items, nil
}

// ProjectMetrics fetches live and summary metrics for one project.
func (c *Client) ProjectMetrics(ctx context.Context, projectID string) (store.ProjectMetricsReport, error) {
	var rep store.ProjectMetricsReport
	if !isCanonicalUUID(projectID) {
		return rep, fmt.Errorf("%w: invalid project id", ErrUnavailable)
	}
	err := c.getJSON(ctx, "/v1/stats/projects/"+projectID, &rep)
	return rep, err
}

// RequestMetrics fetches live and summary metrics for one request.
func (c *Client) RequestMetrics(ctx context.Context, requestID string) (store.RequestMetricsReport, error) {
	var rep store.RequestMetricsReport
	if !isCanonicalUUID(requestID) {
		return rep, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	err := c.getJSON(ctx, "/v1/stats/requests/"+requestID, &rep)
	return rep, err
}

// GetRequest fetches one work request record by ID.
func (c *Client) GetRequest(ctx context.Context, requestID string) (domain.Request, error) {
	var req domain.Request
	if !isCanonicalUUID(requestID) {
		return req, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	err := c.getJSON(ctx, "/acp/v1/requests/"+requestID, &req)
	return req, err
}

// GetCard fetches one card record by ID and updates the title cache.
func (c *Client) GetCard(ctx context.Context, requestID, cardID string) (domain.RequestCard, error) {
	var card domain.RequestCard
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(cardID) {
		return card, fmt.Errorf("%w: invalid card id", ErrUnavailable)
	}
	err := c.getJSON(ctx, "/acp/v1/requests/"+requestID+"/cards/"+cardID, &card)
	if err == nil && card.Title != "" {
		c.setCardTitle(requestID, cardID, card.Title)
	}
	return card, err
}

func (c *Client) cachedCardTitle(requestID, cardID string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.cardTitles[requestID+"\x00"+cardID]
	return t, ok
}

func (c *Client) setCardTitle(requestID, cardID, title string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cardTitles) > 2048 {
		c.cardTitles = make(map[string]string)
	}
	c.cardTitles[requestID+"\x00"+cardID] = title
}

func (c *Client) cachedDecision(requestID, decisionID string) (domain.RequestDecision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d, ok := c.decisionCache[requestID+"\x00"+decisionID]
	return d, ok
}

func (c *Client) cacheDecision(d domain.RequestDecision) {
	if d.RequestID == "" || d.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.decisionCache) > 1024 {
		c.decisionCache = make(map[string]domain.RequestDecision)
	}
	c.decisionCache[d.RequestID+"\x00"+d.ID] = d
}

// ListRequestsBounded fetches up to maxRequestPages pages of requests for a project.
func (c *Client) ListRequestsBounded(ctx context.Context, projectID string) ([]domain.Request, bool, error) {
	if !isCanonicalUUID(projectID) {
		return nil, false, fmt.Errorf("%w: invalid project id", ErrUnavailable)
	}
	var all []domain.Request
	var after int64
	for pageNum := 0; pageNum < maxRequestPages; pageNum++ {
		v := url.Values{}
		v.Set("project_id", projectID)
		v.Set("limit", strconv.Itoa(pageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.Request `json:"items"`
			NextAfter int64            `json:"next_after"`
		}
		if err := c.getJSON(ctx, "/acp/v1/requests?"+v.Encode(), &page); err != nil {
			return nil, false, err
		}
		all = append(all, page.Items...)
		if page.NextAfter <= 0 {
			return all, false, nil
		}
		if page.NextAfter <= after {
			return all, true, nil
		}
		after = page.NextAfter
	}
	return all, true, nil
}

// ListCardsBounded fetches up to maxCardPages pages of cards for a request.
func (c *Client) ListCardsBounded(ctx context.Context, requestID string) ([]domain.RequestCard, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.RequestCard
	var after int64
	for pageNum := 0; pageNum < maxCardPages; pageNum++ {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(pageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.RequestCard `json:"items"`
			NextAfter int64                `json:"next_after"`
		}
		if err := c.getJSON(ctx, "/acp/v1/requests/"+requestID+"/cards?"+v.Encode(), &page); err != nil {
			return nil, false, err
		}
		for _, card := range page.Items {
			if card.Title != "" {
				c.setCardTitle(requestID, card.ID, card.Title)
			}
		}
		all = append(all, page.Items...)
		if page.NextAfter <= 0 {
			return all, false, nil
		}
		if page.NextAfter <= after {
			return all, true, nil
		}
		after = page.NextAfter
	}
	return all, true, nil
}

// ListDecisionsBounded fetches up to maxDecisionPages pages of decisions for a request.
func (c *Client) ListDecisionsBounded(ctx context.Context, requestID string) ([]domain.RequestDecision, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.RequestDecision
	var after int64
	for pageNum := 0; pageNum < maxDecisionPages; pageNum++ {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(pageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.RequestDecision `json:"items"`
			NextAfter int64                    `json:"next_after"`
		}
		if err := c.getJSON(ctx, "/acp/v1/requests/"+requestID+"/decisions?"+v.Encode(), &page); err != nil {
			return nil, false, err
		}
		for _, d := range page.Items {
			c.cacheDecision(d)
		}
		all = append(all, page.Items...)
		if page.NextAfter <= 0 {
			return all, false, nil
		}
		if page.NextAfter <= after {
			return all, true, nil
		}
		after = page.NextAfter
	}
	return all, true, nil
}

// ListChannelBounded fetches up to maxChannelPages pages of channel messages for a request.
func (c *Client) ListChannelBounded(ctx context.Context, requestID string) ([]domain.ChannelMessage, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.ChannelMessage
	var after int64
	for pageNum := 0; pageNum < maxChannelPages; pageNum++ {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(pageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.ChannelMessage `json:"items"`
			NextAfter int64                   `json:"next_after"`
		}
		if err := c.getJSON(ctx, "/acp/v1/requests/"+requestID+"/channel?"+v.Encode(), &page); err != nil {
			return nil, false, err
		}
		all = append(all, page.Items...)
		if page.NextAfter <= 0 {
			return all, false, nil
		}
		if page.NextAfter <= after {
			return all, true, nil
		}
		after = page.NextAfter
	}
	return all, true, nil
}

// ListReviewsBounded fetches up to maxReviewPages pages of revmux reviews for a request.
func (c *Client) ListReviewsBounded(ctx context.Context, requestID string) ([]domain.RequestReview, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.RequestReview
	var after int64
	for pageNum := 0; pageNum < maxReviewPages; pageNum++ {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(pageSize))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		var page struct {
			Items     []domain.RequestReview `json:"items"`
			NextAfter int64                  `json:"next_after"`
		}
		if err := c.getJSON(ctx, "/acp/v1/requests/"+requestID+"/reviews?"+v.Encode(), &page); err != nil {
			return nil, false, err
		}
		all = append(all, page.Items...)
		if page.NextAfter <= 0 {
			return all, false, nil
		}
		if page.NextAfter <= after {
			return all, true, nil
		}
		after = page.NextAfter
	}
	return all, true, nil
}

// WatchEvents subscribes to live /acp/v1/stream events after a bounded tail
// catch-up, calling onWakeup on each new event and handling daemon restarts
// cleanly. If the historical event log exceeds the catch-up bound, it returns
// without unbounded history replay and leaves periodic polling in charge.
func (c *Client) WatchEvents(ctx context.Context, onWakeup func(), onAuthErr func()) {
	if c == nil || c.events == nil {
		return
	}
	backoff := 300 * time.Millisecond
	for ctx.Err() == nil {
		inst, tailSeq, ok, err := c.boundedEventTail(ctx)
		if err != nil {
			if errors.Is(err, requestevents.ErrUnauthorized) {
				if onAuthErr != nil {
					onAuthErr()
				}
				return
			}
			if !sleepContext(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, 3*time.Second)
			continue
		}
		if !ok {
			// History exceeds bounded catch-up; rely on periodic refresh.
			return
		}
		backoff = 300 * time.Millisecond
		err = c.events.Watch(ctx, requestevents.WatchOptions{
			InstanceID: inst,
			After:      tailSeq,
			HasAfter:   true,
			OnConnect: func(string) {
				if onWakeup != nil {
					onWakeup()
				}
			},
			OnEvent: func(domain.RequestEvent) error {
				if onWakeup != nil {
					onWakeup()
				}
				return nil
			},
		})
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, requestevents.ErrUnauthorized) {
			if onAuthErr != nil {
				onAuthErr()
			}
			return
		}
		if !sleepContext(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, 3*time.Second)
	}
}

func (c *Client) boundedEventTail(ctx context.Context) (instanceID string, tailSeq int64, caughtUp bool, err error) {
	var after int64
	for pageNum := 0; pageNum < maxEventCatchupPages; pageNum++ {
		page, fetchErr := c.events.FetchPage(ctx, store.RequestEventQuery{
			InstanceID: instanceID,
			After:      after,
			Limit:      eventCatchupPageSize,
		})
		if fetchErr != nil {
			return "", 0, false, fetchErr
		}
		instanceID = page.InstanceID
		if !page.HasMore {
			return instanceID, page.NextAfter, true, nil
		}
		if page.NextAfter <= after {
			return instanceID, page.NextAfter, false, nil
		}
		after = page.NextAfter
	}
	return instanceID, after, false, nil
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
