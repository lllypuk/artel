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
	"sync"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const (
	maxResponseBytes     = 4 * 1024 * 1024
	httpRequestTimeout   = 8 * time.Second
	pageSize             = 50
	maxCardPages         = 8
	maxTransitionPages   = 8
	maxDecisionPages     = 8
	maxChannelPages      = 5
	maxReviewPages       = 5
	maxEventCatchupPages = 4
	eventCatchupPageSize = 500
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

// Client is a loopback HTTP client for arteld. It is strictly read-only by
// default (refusing all POST mutations) and permits owner write mutations only
// when explicitly constructed with write mode enabled (--write).
type Client struct {
	endpoint     string
	token        string
	writeEnabled bool
	http         *http.Client
	events       *requestevents.Client

	mu                    sync.Mutex
	decisionPageAfter     map[string]int64
	decisionScanAfter     map[string]int64
	channelTails          map[string]*channelTailState
	doneRequestCache      map[string]RequestDetail
	doneReportCache       map[string]RequestReportDetail
	doneCardCompareCache  map[string]CardCompareDetail
	doneCardHistoryCache  map[string]CardHistoryDetail
	doneAgentCompareCache map[string]AgentCompareDetail
	doneAcceptanceCache   map[string]RequestAcceptanceDetail
}

// NewClient constructs a validated read-only HTTP client for a loopback arteld.
func NewClient(connection local.DaemonConnection, token string) (*Client, error) {
	evClient, err := requestevents.NewClient(connection, token)
	if err != nil {
		return nil, err
	}
	return &Client{
		endpoint:              connection.Endpoint(),
		token:                 token,
		http:                  connection.HTTPClient(httpRequestTimeout),
		events:                evClient,
		decisionPageAfter:     make(map[string]int64),
		decisionScanAfter:     make(map[string]int64),
		channelTails:          make(map[string]*channelTailState),
		doneRequestCache:      make(map[string]RequestDetail),
		doneReportCache:       make(map[string]RequestReportDetail),
		doneCardCompareCache:  make(map[string]CardCompareDetail),
		doneCardHistoryCache:  make(map[string]CardHistoryDetail),
		doneAgentCompareCache: make(map[string]AgentCompareDetail),
		doneAcceptanceCache:   make(map[string]RequestAcceptanceDetail),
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
		c.http.CloseIdleConnections()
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
	Closed        string
}

// GetOverview fetches one bounded page of the current-state overview via GET /v1/overview
// without scanning closed request history.
func (c *Client) GetOverview(ctx context.Context, p OverviewFetchParams) (store.OverviewReport, error) {
	var page overviewPage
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
	if p.Closed != "" {
		v.Set("closed", p.Closed)
	}
	path := "/v1/overview"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	if err := c.getJSON(ctx, path, &page); err != nil {
		return store.OverviewReport{}, err
	}
	return page.report()
}

// Pointers distinguish required false and zero values from omitted or null
// fields. Missing collections must never look like a clear attention list.
type overviewPage struct {
	store.OverviewReport
	TotalOpenQuestions *int  `json:"total_open_questions"`
	OpenTruncated      *bool `json:"open_truncated"`
	AttentionTruncated *bool `json:"attention_truncated"`
	ActiveTruncated    *bool `json:"active_truncated"`
	QuestionsTruncated *bool `json:"questions_truncated"`
	QueuedTruncated    *bool `json:"queued_truncated"`
	DoneTruncated      *bool `json:"done_truncated"`
}

func (p overviewPage) report() (store.OverviewReport, error) {
	r := p.OverviewReport
	if _, err := time.Parse(time.RFC3339Nano, r.AsOf); err != nil {
		return store.OverviewReport{}, fmt.Errorf("%w: invalid overview timestamp", ErrUnavailable)
	}
	if r.Projects == nil || r.OpenRequests == nil || r.QueuedRequests == nil ||
		r.DoneRequests == nil || r.OpenQuestions == nil || r.Blockers == nil ||
		p.TotalOpenQuestions == nil || *p.TotalOpenQuestions < 0 ||
		p.OpenTruncated == nil || p.AttentionTruncated == nil || p.ActiveTruncated == nil ||
		p.QuestionsTruncated == nil || p.QueuedTruncated == nil || p.DoneTruncated == nil {
		return store.OverviewReport{}, fmt.Errorf("%w: incomplete overview", ErrUnavailable)
	}
	r.TotalOpenQuestions = *p.TotalOpenQuestions
	r.OpenTruncated = *p.OpenTruncated
	r.AttentionTruncated = *p.AttentionTruncated
	r.ActiveTruncated = *p.ActiveTruncated
	r.QuestionsTruncated = *p.QuestionsTruncated
	r.QueuedTruncated = *p.QueuedTruncated
	r.DoneTruncated = *p.DoneTruncated
	return r, nil
}

// RequestMetrics fetches live and summary metrics for one request.
func (c *Client) RequestMetrics(ctx context.Context, requestID string) (store.RequestMetricsReport, error) {
	var rep store.RequestMetricsReport
	if !isCanonicalUUID(requestID) {
		return rep, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	payload := struct {
		*store.RequestMetricsReport
		Live *store.LiveMetrics `json:"live"`
	}{RequestMetricsReport: &rep}
	if err := c.getJSON(ctx, "/v1/stats/requests/"+requestID, &payload); err != nil {
		return rep, err
	}
	if payload.Live == nil {
		return rep, fmt.Errorf("%w: missing live request metrics", ErrUnavailable)
	}
	rep.Live = *payload.Live
	return rep, nil
}

type requestMetricsFetchResult struct {
	rep           store.RequestMetricsReport
	cardsErr      error
	acceptanceErr error
	agentsErr     error
}

// RequestMetricsForReport fetches GET /v1/stats/requests/{id} and validates
// that required envelope and numeric sections are present and non-null so
// partial or empty responses never synthesize false zeros in the report view.
func (c *Client) RequestMetricsForReport(ctx context.Context, requestID string) (store.RequestMetricsReport, error) {
	res, err := c.requestMetricsForReportInternal(ctx, requestID)
	return res.rep, err
}

func (c *Client) requestMetricsForReportInternal(ctx context.Context, requestID string) (requestMetricsFetchResult, error) {
	var res requestMetricsFetchResult
	if !isCanonicalUUID(requestID) {
		return res, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var raw json.RawMessage
	if err := c.getJSON(ctx, "/v1/stats/requests/"+requestID, &raw); err != nil {
		return res, err
	}
	if err := validateRequestMetricsRaw(raw); err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, &res.rep); err != nil {
		return requestMetricsFetchResult{}, fmt.Errorf("%w: malformed metrics JSON", ErrUnavailable)
	}
	if err := validateRequestMetricsForReport(requestID, res.rep); err != nil {
		return requestMetricsFetchResult{}, err
	}
	res.cardsErr = validateRequestMetricsCardsRaw(raw)
	res.acceptanceErr = validateRequestMetricsAcceptanceRaw(raw, requestID)
	res.agentsErr = validateRequestMetricsAgentsRaw(raw)
	return res, nil
}

// CardMetrics fetches GET /v1/stats/tasks/{card}?request_id={request} for one
// opened card and validates required envelope and numeric sections so empty or
// truncated payloads never synthesize false zeros.
func (c *Client) CardMetrics(ctx context.Context, requestID, cardID string) (store.CardMetricsReport, error) {
	var rep store.CardMetricsReport
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(cardID) {
		return rep, fmt.Errorf("%w: invalid card metrics id", ErrUnavailable)
	}
	path := "/v1/stats/tasks/" + cardID + "?request_id=" + requestID
	var raw json.RawMessage
	if err := c.getJSON(ctx, path, &raw); err != nil {
		return rep, err
	}
	if err := validateCardMetricsRaw(raw); err != nil {
		return rep, err
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		return store.CardMetricsReport{}, fmt.Errorf("%w: malformed card metrics JSON", ErrUnavailable)
	}
	if err := validateCardMetricsReport(requestID, cardID, rep); err != nil {
		return store.CardMetricsReport{}, err
	}
	return rep, nil
}

// RequestReviewsMetrics fetches per-round revmux telemetry and non-overlapping
// ACP intervals for one request via GET /v1/stats/requests/{id}/reviews,
// rejecting missing or null required sections to prevent false zeros.
func (c *Client) RequestReviewsMetrics(ctx context.Context, requestID string) (store.RequestReviewsMetricsReport, error) {
	var rep store.RequestReviewsMetricsReport
	if !isCanonicalUUID(requestID) {
		return rep, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var raw json.RawMessage
	if err := c.getJSON(ctx, "/v1/stats/requests/"+requestID+"/reviews", &raw); err != nil {
		return store.RequestReviewsMetricsReport{}, err
	}
	if err := validateRequestReviewsRaw(raw); err != nil {
		return store.RequestReviewsMetricsReport{}, err
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		return store.RequestReviewsMetricsReport{}, fmt.Errorf("%w: malformed reviews JSON", ErrUnavailable)
	}
	if _, err := time.Parse(time.RFC3339Nano, rep.Window.AsOf); err != nil {
		return store.RequestReviewsMetricsReport{}, fmt.Errorf("%w: invalid reviews timestamp", ErrUnavailable)
	}
	if rep.Rounds == nil || rep.ACP.Intervals == nil {
		return store.RequestReviewsMetricsReport{}, fmt.Errorf("%w: incomplete reviews report", ErrUnavailable)
	}
	if rep.RequestID != requestID || !isCanonicalUUID(rep.ProjectID) {
		return store.RequestReviewsMetricsReport{}, fmt.Errorf("%w: incomplete reviews identity", ErrUnavailable)
	}
	switch rep.RequestState {
	case "todo", "in_progress", "done", domain.RequestClosedExternal, domain.RequestPlanRejected:
	default:
		return store.RequestReviewsMetricsReport{}, fmt.Errorf("%w: invalid reviews request state", ErrUnavailable)
	}
	sec := c.secret()
	for i := range rep.Rounds {
		rep.Rounds[i].Profile = RedactSecret(rep.Rounds[i].Profile, sec)
		rep.Rounds[i].RevmuxTask = RedactSecret(rep.Rounds[i].RevmuxTask, sec)
		rep.Rounds[i].RevmuxRun = RedactSecret(rep.Rounds[i].RevmuxRun, sec)
	}
	return rep, nil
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

func (c *Client) cacheDecision(d domain.RequestDecision, pageAfter int64) {
	if d.RequestID == "" || d.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.decisionPageAfter) > 1024 {
		c.decisionPageAfter = make(map[string]int64)
		c.decisionScanAfter = make(map[string]int64)
	}
	key := d.RequestID + "\x00" + d.ID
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

// ListCardTransitionsBounded fetches up to maxTransitionPages pages of
// transitions for one opened card via GET /acp/v1/requests/{id}/cards/{card}/transitions,
// rejecting missing/null items and reporting clipped=true when history exceeds the window.
func (c *Client) ListCardTransitionsBounded(ctx context.Context, requestID, cardID string) ([]domain.CardTransition, bool, error) {
	if !isCanonicalUUID(requestID) || !isCanonicalUUID(cardID) {
		return nil, false, fmt.Errorf("%w: invalid card transition id", ErrUnavailable)
	}
	var all []domain.CardTransition
	var after int64
	for pageNum := 0; pageNum < maxTransitionPages; pageNum++ {
		var raw json.RawMessage
		err := c.getPagedWithBackoff(ctx, func(limit int) string {
			v := url.Values{}
			v.Set("limit", strconv.Itoa(limit))
			if after > 0 {
				v.Set("after", strconv.FormatInt(after, 10))
			}
			return "/acp/v1/requests/" + requestID + "/cards/" + cardID + "/transitions?" + v.Encode()
		}, &raw)
		if err != nil {
			return nil, false, err
		}
		items, nextAfter, err := decodeCardTransitionPage(raw, requestID, cardID)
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

// KanbanTasksFetchParams controls bounded pagination and project filtering for GET /v1/kanban/tasks.
type KanbanTasksFetchParams struct {
	ProjectID string
	Limit     int
	After     string
	Closed    string
}

// RequestSharedFilesPeer mirrors one sibling active request's overlapping paths.
type RequestSharedFilesPeer struct {
	RequestID   string   `json:"request_id"`
	ProjectID   string   `json:"project_id"`
	ProjectName string   `json:"project_name"`
	RequestGoal string   `json:"request_goal"`
	ObservedAt  string   `json:"observed_at"`
	Files       []string `json:"files"`
	Incomplete  bool     `json:"incomplete,omitempty"`
}

// RequestFilesSnapshot mirrors the read-only GET /v1/kanban/requests/{id}/files payload.
type RequestFilesSnapshot struct {
	ObservedAt            string                   `json:"observed_at"`
	ProjectID             string                   `json:"project_id"`
	RequestID             string                   `json:"request_id"`
	BaseRevision          string                   `json:"base_revision,omitempty"`
	HeadRevision          string                   `json:"head_revision,omitempty"`
	Available             bool                     `json:"available"`
	UnavailableReason     string                   `json:"unavailable_reason,omitempty"`
	Incomplete            bool                     `json:"incomplete"`
	Truncated             bool                     `json:"truncated"`
	Hidden                bool                     `json:"hidden"`
	Files                 []string                 `json:"files"`
	SharedFiles           []RequestSharedFilesPeer `json:"shared_files,omitempty"`
	SharedFilesIncomplete bool                     `json:"shared_files_incomplete,omitempty"`
}

type kanbanTasksPage struct {
	store.KanbanTasksReport
	Truncated *bool `json:"truncated"`
}

func (p kanbanTasksPage) report() (store.KanbanTasksReport, error) {
	r := p.KanbanTasksReport
	if _, err := time.Parse(time.RFC3339Nano, r.AsOf); err != nil {
		return store.KanbanTasksReport{}, fmt.Errorf("%w: invalid kanban tasks timestamp", ErrUnavailable)
	}
	if r.Projects == nil || r.Tasks == nil || p.Truncated == nil {
		return store.KanbanTasksReport{}, fmt.Errorf("%w: incomplete kanban tasks", ErrUnavailable)
	}
	r.Truncated = *p.Truncated
	return r, nil
}

type requestFilesPage struct {
	RequestFilesSnapshot
	Available  *bool `json:"available"`
	Incomplete *bool `json:"incomplete"`
	Truncated  *bool `json:"truncated"`
	Hidden     *bool `json:"hidden"`
}

func (p requestFilesPage) snapshot(expectedReqID string) (RequestFilesSnapshot, error) {
	s := p.RequestFilesSnapshot
	if _, err := time.Parse(time.RFC3339Nano, s.ObservedAt); err != nil {
		return RequestFilesSnapshot{}, fmt.Errorf("%w: invalid files snapshot timestamp", ErrUnavailable)
	}
	if s.RequestID != expectedReqID || s.Files == nil ||
		p.Available == nil || p.Incomplete == nil || p.Truncated == nil || p.Hidden == nil {
		return RequestFilesSnapshot{}, fmt.Errorf("%w: incomplete files snapshot", ErrUnavailable)
	}
	s.Available = *p.Available
	s.Incomplete = *p.Incomplete
	s.Truncated = *p.Truncated
	s.Hidden = *p.Hidden
	for _, peer := range s.SharedFiles {
		if !isCanonicalUUID(peer.RequestID) || !isCanonicalUUID(peer.ProjectID) || len(peer.Files) == 0 {
			return RequestFilesSnapshot{}, fmt.Errorf("%w: incomplete shared files peer", ErrUnavailable)
		}
		if _, err := time.Parse(time.RFC3339Nano, peer.ObservedAt); err != nil {
			return RequestFilesSnapshot{}, fmt.Errorf("%w: invalid shared files timestamp", ErrUnavailable)
		}
	}
	return s, nil
}

// GetKanbanTasks fetches one bounded page of Kanban tasks via GET /v1/kanban/tasks.
func (c *Client) GetKanbanTasks(ctx context.Context, p KanbanTasksFetchParams) (store.KanbanTasksReport, error) {
	v := url.Values{}
	if p.ProjectID != "" {
		if !isCanonicalUUID(p.ProjectID) {
			return store.KanbanTasksReport{}, fmt.Errorf("%w: invalid project id", ErrUnavailable)
		}
		v.Set("project_id", p.ProjectID)
	}
	if p.Limit > 0 {
		v.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		if !store.ValidKanbanTaskCursor(p.After) {
			return store.KanbanTasksReport{}, fmt.Errorf("%w: invalid kanban tasks cursor", ErrUnavailable)
		}
		v.Set("after", p.After)
	}
	if p.Closed != "" {
		v.Set("closed", p.Closed)
	}
	path := "/v1/kanban/tasks"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var page kanbanTasksPage
	if err := c.getJSON(ctx, path, &page); err != nil {
		return store.KanbanTasksReport{}, err
	}
	return page.report()
}

// GetRequestFiles fetches one bounded read-only snapshot of changed worktree paths
// for an active request via GET /v1/kanban/requests/{id}/files.
func (c *Client) GetRequestFiles(ctx context.Context, requestID string) (RequestFilesSnapshot, error) {
	if !isCanonicalUUID(requestID) {
		return RequestFilesSnapshot{}, fmt.Errorf("%w: invalid request id", ErrUnavailable)
	}
	var page requestFilesPage
	if err := c.getJSON(ctx, "/v1/kanban/requests/"+requestID+"/files", &page); err != nil {
		return RequestFilesSnapshot{}, err
	}
	return page.snapshot(requestID)
}

// ErrFlowStaleSnapshot reports HTTP 409 stale_snapshot when paginated flow data changed.
var ErrFlowStaleSnapshot = errors.New("flow snapshot stale")

// FlowFetchParams configures GET /v1/stats/projects/{project}/flow.
type FlowFetchParams struct {
	ProjectID  string
	From       string
	To         string
	Bucket     string
	List       string
	UnitID     string
	SnapshotID string
	After      string
	Limit      int
}

func buildProjectFlowPath(p FlowFetchParams) (string, error) {
	if !isCanonicalUUID(p.ProjectID) {
		return "", fmt.Errorf("%w: invalid project id", ErrUnavailable)
	}
	if p.UnitID != "" && !isCanonicalUUID(p.UnitID) {
		return "", fmt.Errorf("%w: invalid unit id", ErrUnavailable)
	}
	v := url.Values{}
	for k, val := range map[string]string{
		"from":     p.From,
		"to":       p.To,
		"bucket":   p.Bucket,
		"list":     p.List,
		"unit":     p.UnitID,
		"snapshot": p.SnapshotID,
		"after":    p.After,
	} {
		if val != "" {
			v.Set(k, val)
		}
	}
	if p.Limit > 0 {
		v.Set("limit", strconv.Itoa(p.Limit))
	}
	path := "/v1/stats/projects/" + p.ProjectID + "/flow"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	return path, nil
}

// GetProjectFlow fetches one single-snapshot flow report (summary, optional list
// page, or optional unit history) within the 4 MiB response cap.
func (c *Client) GetProjectFlow(ctx context.Context, p FlowFetchParams) (store.ProjectFlowMetricsReport, error) {
	path, err := buildProjectFlowPath(p)
	if err != nil {
		return store.ProjectFlowMetricsReport{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint+path, nil)
	if err != nil {
		return store.ProjectFlowMetricsReport{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- Numeric IPv4 loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.http.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return store.ProjectFlowMetricsReport{}, context.Canceled
		}
		return store.ProjectFlowMetricsReport{}, ErrUnavailable
	}
	defer func() { _ = resp.Body.Close() }()
	const flowMaxBytes = 4 * 1024 * 1024
	data, err := io.ReadAll(io.LimitReader(resp.Body, flowMaxBytes+1))
	if err != nil {
		return store.ProjectFlowMetricsReport{}, fmt.Errorf("%w: read failed", ErrUnavailable)
	}
	if len(data) > flowMaxBytes {
		return store.ProjectFlowMetricsReport{}, ErrResponseTooLarge
	}
	return decodeProjectFlowResponse(resp.StatusCode, data, p.ProjectID)
}

func decodeProjectFlowResponse(status int, data []byte, expectedProjectID string) (store.ProjectFlowMetricsReport, error) {
	if status == http.StatusConflict {
		var apiErr struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(data, &apiErr) == nil && apiErr.Code == "stale_snapshot" {
			return store.ProjectFlowMetricsReport{}, ErrFlowStaleSnapshot
		}
	}
	if status != http.StatusOK {
		return store.ProjectFlowMetricsReport{}, classifyHTTPStatus(status)
	}
	var rep store.ProjectFlowMetricsReport
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil || dec.Decode(new(any)) != io.EOF {
		return store.ProjectFlowMetricsReport{}, fmt.Errorf("%w: malformed flow JSON", ErrUnavailable)
	}
	if rep.ProjectID != expectedProjectID || rep.SnapshotID == "" || rep.Series == nil {
		return store.ProjectFlowMetricsReport{}, fmt.Errorf("%w: incomplete flow report", ErrUnavailable)
	}
	return rep, nil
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
