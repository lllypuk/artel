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
	// ErrResponseTooLarge indicates a single HTTP response exceeded maxResponseBytes.
	ErrResponseTooLarge = errors.New("API response exceeded maximum size")
)

type channelTailState struct {
	after    int64
	notices  []domain.ChannelMessage
	caughtUp bool
}

// Client is a strictly read-only HTTP observer for arteld.
// It only issues GET requests and never mutates daemon state.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
	events   *requestevents.Client

	mu                sync.Mutex
	cardTitles        map[string]string
	decisionCache     map[string]domain.RequestDecision
	decisionPageAfter map[string]int64
	decisionScanAfter map[string]int64
	channelTails      map[string]*channelTailState
	reqMetricsCache   map[string]store.RequestMetricsReport
	doneRequestCache  map[string]RequestDetail
	metricsRotation   int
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
		events:            evClient,
		cardTitles:        make(map[string]string),
		decisionCache:     make(map[string]domain.RequestDecision),
		decisionPageAfter: make(map[string]int64),
		decisionScanAfter: make(map[string]int64),
		channelTails:      make(map[string]*channelTailState),
		reqMetricsCache:   make(map[string]store.RequestMetricsReport),
		doneRequestCache:  make(map[string]RequestDetail),
	}, nil
}

// Endpoint returns the validated loopback endpoint URL (never contains credentials).
func (c *Client) Endpoint() string {
	if c == nil {
		return ""
	}
	return c.endpoint
}

func (c *Client) secret() string {
	if c == nil {
		return ""
	}
	return c.token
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
	if err != nil {
		return fmt.Errorf("%w: read failed", ErrUnavailable)
	}
	if len(data) > maxResponseBytes {
		return ErrResponseTooLarge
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
	case http.StatusRequestEntityTooLarge:
		return ErrResponseTooLarge
	default:
		return fmt.Errorf("%w (HTTP %d)", ErrUnavailable, status)
	}
}

// OverviewFetchParams controls bounded pagination for GET /v1/overview.
type OverviewFetchParams struct {
	OpenLimit     int
	QueueLimit    int
	DoneLimit     int
	QuestionLimit int
	OpenAfter     string
	QuestionAfter int64
}

// GetOverview fetches one bounded page of the current-state overview via GET /v1/overview
// without scanning closed request history.
func (c *Client) GetOverview(ctx context.Context, p OverviewFetchParams) (store.OverviewReport, error) {
	var rep store.OverviewReport
	v := url.Values{}
	if p.OpenLimit > 0 {
		v.Set("open_limit", strconv.Itoa(p.OpenLimit))
	}
	if p.QueueLimit >= 0 {
		v.Set("queue_limit", strconv.Itoa(p.QueueLimit))
	}
	if p.DoneLimit >= 0 {
		v.Set("done_limit", strconv.Itoa(p.DoneLimit))
	}
	if p.QuestionLimit >= 0 {
		v.Set("question_limit", strconv.Itoa(p.QuestionLimit))
	}
	if p.OpenAfter != "" {
		v.Set("open_after", p.OpenAfter)
	}
	if p.QuestionAfter > 0 {
		v.Set("question_after", strconv.FormatInt(p.QuestionAfter, 10))
	}
	path := "/v1/overview"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	err := c.getJSON(ctx, path, &rep)
	return rep, err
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

func (c *Client) cacheDecision(d domain.RequestDecision, pageAfter int64) {
	if d.RequestID == "" || d.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.decisionCache) > 1024 {
		c.decisionCache = make(map[string]domain.RequestDecision)
		c.decisionPageAfter = make(map[string]int64)
		c.decisionScanAfter = make(map[string]int64)
	}
	key := d.RequestID + "\x00" + d.ID
	c.decisionCache[key] = d
	if pageAfter >= 0 {
		c.decisionPageAfter[key] = pageAfter
	}
}

func (c *Client) cachedDecisionPageAfter(requestID, decisionID string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	after, ok := c.decisionPageAfter[requestID+"\x00"+decisionID]
	return after, ok
}

func (c *Client) getDecisionScanAfter(requestID string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.decisionScanAfter[requestID]
}

func (c *Client) setDecisionScanAfter(requestID string, after int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.decisionScanAfter) > 512 {
		c.decisionScanAfter = make(map[string]int64)
	}
	c.decisionScanAfter[requestID] = after
}

func (c *Client) cachedRequestMetrics(requestID string) (store.RequestMetricsReport, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rep, ok := c.reqMetricsCache[requestID]
	return rep, ok
}

func (c *Client) setRequestMetricsCache(requestID string, rep store.RequestMetricsReport) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.reqMetricsCache) > 512 {
		c.reqMetricsCache = make(map[string]store.RequestMetricsReport)
	}
	c.reqMetricsCache[requestID] = rep
}

func (c *Client) nextMetricsRotation(total, budget int) int {
	if total <= budget || budget <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	start := c.metricsRotation % total
	c.metricsRotation = (start + budget) % total
	return start
}

func (c *Client) getPagedWithBackoff(ctx context.Context, buildPath func(limit int) string, out any) error {
	limit := pageSize
	for {
		err := c.getJSON(ctx, buildPath(limit), out)
		if !errors.Is(err, ErrResponseTooLarge) || limit <= 1 {
			return err
		}
		limit = max(1, limit/2)
	}
}

// ListRequestsBounded fetches up to maxRequestPages pages of requests for a project.
func (c *Client) ListRequestsBounded(ctx context.Context, projectID string) ([]domain.Request, bool, error) {
	if !isCanonicalUUID(projectID) {
		return nil, false, fmt.Errorf("%w: invalid project id", ErrUnavailable)
	}
	var all []domain.Request
	var after int64
	for pageNum := 0; pageNum < maxRequestPages; pageNum++ {
		var page struct {
			Items     []domain.Request `json:"items"`
			NextAfter int64            `json:"next_after"`
		}
		err := c.getPagedWithBackoff(ctx, func(limit int) string {
			v := url.Values{}
			v.Set("project_id", projectID)
			v.Set("limit", strconv.Itoa(limit))
			if after > 0 {
				v.Set("after", strconv.FormatInt(after, 10))
			}
			return "/acp/v1/requests?" + v.Encode()
		}, &page)
		if err != nil {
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
		var page struct {
			Items     []domain.RequestCard `json:"items"`
			NextAfter int64                `json:"next_after"`
		}
		err := c.getPagedWithBackoff(ctx, func(limit int) string {
			v := url.Values{}
			v.Set("limit", strconv.Itoa(limit))
			if after > 0 {
				v.Set("after", strconv.FormatInt(after, 10))
			}
			return "/acp/v1/requests/" + requestID + "/cards?" + v.Encode()
		}, &page)
		if err != nil {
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

func (c *Client) fetchDecisionPage(ctx context.Context, requestID string, after int64) ([]domain.RequestDecision, int64, error) {
	var page struct {
		Items     []domain.RequestDecision `json:"items"`
		NextAfter int64                    `json:"next_after"`
	}
	err := c.getPagedWithBackoff(ctx, func(limit int) string {
		v := url.Values{}
		v.Set("limit", strconv.Itoa(limit))
		if after > 0 {
			v.Set("after", strconv.FormatInt(after, 10))
		}
		return "/acp/v1/requests/" + requestID + "/decisions?" + v.Encode()
	}, &page)
	if err != nil {
		return nil, 0, err
	}
	for _, d := range page.Items {
		c.cacheDecision(d, after)
	}
	return page.Items, page.NextAfter, nil
}

// ListDecisionsBounded fetches up to maxDecisionPages pages of decisions for a request.
func (c *Client) ListDecisionsBounded(ctx context.Context, requestID string) ([]domain.RequestDecision, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.RequestDecision
	var after int64
	for pageNum := 0; pageNum < maxDecisionPages; pageNum++ {
		items, nextAfter, err := c.fetchDecisionPage(ctx, requestID, after)
		if err != nil {
			return nil, false, err
		}
		all = append(all, items...)
		if nextAfter <= 0 {
			return all, false, nil
		}
		if nextAfter <= after {
			return all, true, nil
		}
		after = nextAfter
	}
	return all, true, nil
}

// FindDecisionBounded locates decisionID within requestID using a bounded number
// of pages per call while advancing a per-request scan cursor across calls so
// open decisions beyond page maxDecisionPages are always reached without
// rescanning earlier history from zero.
func (c *Client) FindDecisionBounded(ctx context.Context, requestID, decisionID string) (*domain.RequestDecision, bool, error) {
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(decisionID) {
		return nil, false, fmt.Errorf("%w: invalid decision id", ErrUnavailable)
	}
	// Fast O(1) refresh if we already know the exact page containing decisionID.
	if pageAfter, ok := c.cachedDecisionPageAfter(requestID, decisionID); ok {
		items, _, err := c.fetchDecisionPage(ctx, requestID, pageAfter)
		if err != nil {
			return nil, false, err
		}
		for i := range items {
			if items[i].ID == decisionID {
				d := items[i]
				return &d, false, nil
			}
		}
	}
	return c.scanDecisionBounded(ctx, requestID, decisionID)
}

func (c *Client) scanDecisionBounded(ctx context.Context, requestID, decisionID string) (*domain.RequestDecision, bool, error) {
	startAfter := c.getDecisionScanAfter(requestID)
	after := startAfter
	for pageNum := 0; pageNum < maxDecisionPages; pageNum++ {
		items, nextAfter, err := c.fetchDecisionPage(ctx, requestID, after)
		if err != nil {
			return nil, false, err
		}
		for i := range items {
			if items[i].ID == decisionID {
				if nextAfter > after {
					c.setDecisionScanAfter(requestID, nextAfter)
				} else {
					c.setDecisionScanAfter(requestID, after)
				}
				d := items[i]
				return &d, false, nil
			}
		}
		if nextAfter <= 0 {
			if startAfter > 0 {
				// Only checked the tail starting at startAfter; wrap to 0 and mark clipped
				// so caller does not falsely declare the decision missing before scanning prefix.
				c.setDecisionScanAfter(requestID, 0)
				return nil, true, nil
			}
			c.setDecisionScanAfter(requestID, after)
			return nil, false, nil
		}
		if nextAfter <= after {
			return nil, true, nil
		}
		after = nextAfter
		c.setDecisionScanAfter(requestID, after)
	}
	return nil, true, nil
}

// FetchChannelNoticesBounded advances a bounded per-request channel cursor
// toward the tail without rescanning from zero. It reports caughtUp=true only
// when the actual tail (next_after == 0) was reached so callers never present
// an older notice from a truncated prefix as the current block cause.
func (c *Client) FetchChannelNoticesBounded(ctx context.Context, requestID string) ([]domain.ChannelMessage, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	c.mu.Lock()
	st, ok := c.channelTails[requestID]
	if !ok {
		if len(c.channelTails) > 256 {
			c.channelTails = make(map[string]*channelTailState)
		}
		st = &channelTailState{}
		c.channelTails[requestID] = st
	}
	after := st.after
	c.mu.Unlock()

	var found []domain.ChannelMessage
	caughtUp := false
	for pageNum := 0; pageNum < maxChannelPages; pageNum++ {
		var page struct {
			Items     []domain.ChannelMessage `json:"items"`
			NextAfter int64                   `json:"next_after"`
		}
		err := c.getPagedWithBackoff(ctx, func(limit int) string {
			v := url.Values{}
			v.Set("limit", strconv.Itoa(limit))
			if after > 0 {
				v.Set("after", strconv.FormatInt(after, 10))
			}
			return "/acp/v1/requests/" + requestID + "/channel?" + v.Encode()
		}, &page)
		if err != nil {
			return nil, false, err
		}
		for _, m := range page.Items {
			if m.Author == "arteld" {
				found = append(found, m)
			}
		}
		if page.NextAfter <= 0 {
			caughtUp = true
			break
		}
		if page.NextAfter <= after {
			break
		}
		after = page.NextAfter
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	st = c.channelTails[requestID]
	if st == nil {
		st = &channelTailState{}
		c.channelTails[requestID] = st
	}
	st.after = after
	st.caughtUp = caughtUp
	st.notices = mergeChannelNotices(st.notices, found)
	out := make([]domain.ChannelMessage, len(st.notices))
	copy(out, st.notices)
	return out, caughtUp, nil
}

func mergeChannelNotices(existing, incoming []domain.ChannelMessage) []domain.ChannelMessage {
	if len(incoming) == 0 {
		return existing
	}
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	merged := make([]domain.ChannelMessage, 0, len(existing)+len(incoming))
	for _, m := range existing {
		if m.ID != "" {
			seen[m.ID] = struct{}{}
		}
		merged = append(merged, m)
	}
	for _, m := range incoming {
		if m.ID != "" {
			if _, dup := seen[m.ID]; dup {
				continue
			}
			seen[m.ID] = struct{}{}
		}
		merged = append(merged, m)
	}
	const maxStoredNotices = 16
	if len(merged) > maxStoredNotices {
		merged = merged[len(merged)-maxStoredNotices:]
	}
	return merged
}

// ListReviewsBounded fetches up to maxReviewPages pages of revmux reviews for a request.
func (c *Client) ListReviewsBounded(ctx context.Context, requestID string) ([]domain.RequestReview, bool, error) {
	if !isCanonicalUUID(requestID) {
		return nil, false, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var all []domain.RequestReview
	var after int64
	for pageNum := 0; pageNum < maxReviewPages; pageNum++ {
		var page struct {
			Items     []domain.RequestReview `json:"items"`
			NextAfter int64                  `json:"next_after"`
		}
		err := c.getPagedWithBackoff(ctx, func(limit int) string {
			v := url.Values{}
			v.Set("limit", strconv.Itoa(limit))
			if after > 0 {
				v.Set("after", strconv.FormatInt(after, 10))
			}
			return "/acp/v1/requests/" + requestID + "/reviews?" + v.Encode()
		}, &page)
		if err != nil {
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
