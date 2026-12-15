package requestevents

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultReconnectMin = 100 * time.Millisecond
	defaultReconnectMax = 2 * time.Second
	defaultIdleTimeout  = 45 * time.Second
	maxPageBytes        = 4 * 1024 * 1024
	maxSSELineBytes     = 256 * 1024
	dedupCapacity       = 4096

	// WatchUntilAttention stops Watch after writing and persisting the cursor
	// for the first attention-requiring event (decision_requested, work_blocked,
	// or request_completed).
	WatchUntilAttention = "attention"
)

// IsAttentionEventKind reports whether kind requires initiator attention or
// signals terminal request completion.
func IsAttentionEventKind(kind string) bool {
	switch kind {
	case domain.RequestEventDecisionRequested,
		domain.RequestEventWorkBlocked,
		domain.RequestEventRequestCompleted:
		return true
	default:
		return false
	}
}

var (
	// ErrResetRequired indicates an instance mismatch or cursor ahead of the server log.
	ErrResetRequired = errors.New("event stream reset required")
	// ErrUnauthorized indicates the owner credential was rejected.
	ErrUnauthorized = errors.New("owner credential rejected")
	// ErrRejected indicates a client/request error that will not succeed on retry.
	ErrRejected = errors.New("event request rejected")
	// ErrCursorMismatch indicates saved cursor filters/instance conflict with watch options.
	ErrCursorMismatch = errors.New("cursor file does not match watch options")

	errWatchSatisfied = errors.New("watch condition satisfied")
)

// Client queries and subscribes to the owner-only /acp/v1/events and /acp/v1/stream APIs.
type Client struct {
	endpoint     string
	token        string
	pageClient   *http.Client
	streamClient *http.Client
}

// WatchOptions configures SSE subscription, optional filters, durable cursor
// persistence, and callback handling.
type WatchOptions struct {
	InstanceID   string
	RequestID    string
	ProjectID    string
	After        int64
	HasAfter     bool
	CursorFile   string
	Until        string
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	IdleTimeout  time.Duration
	OnConnect    func(instanceID string)
	OnEvent      func(domain.RequestEvent) error
}

type terminalError struct{ err error }

func (e terminalError) Error() string { return e.err.Error() }
func (e terminalError) Unwrap() error { return e.err }

type eventDedup struct {
	seen  map[string]struct{}
	order []string
}

func newEventDedup(seed string) *eventDedup {
	d := &eventDedup{seen: make(map[string]struct{})}
	if seed != "" {
		d.add(seed)
	}
	return d
}

func (d *eventDedup) has(id string) bool {
	_, ok := d.seen[id]
	return ok
}

func (d *eventDedup) add(id string) {
	if id == "" || d.has(id) {
		return
	}
	if len(d.order) >= dedupCapacity {
		evict := d.order[0]
		copy(d.order, d.order[1:])
		d.order = d.order[:len(d.order)-1]
		delete(d.seen, evict)
	}
	d.seen[id] = struct{}{}
	d.order = append(d.order, id)
}

// NewClient constructs a client bound to a validated numeric loopback endpoint
// and owner bearer token.
func NewClient(endpoint, token string) (*Client, error) {
	if err := local.Endpoint(endpoint); err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("owner credential required")
	}
	noRedirect := func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	pageTransport := &http.Transport{Proxy: nil}
	streamTransport := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &Client{
		endpoint: endpoint,
		token:    token,
		pageClient: &http.Client{
			Transport:     pageTransport,
			Timeout:       5 * time.Second,
			CheckRedirect: noRedirect,
		},
		streamClient: &http.Client{
			Transport:     streamTransport,
			Timeout:       0,
			CheckRedirect: noRedirect,
		},
	}, nil
}

// Close releases any idle loopback HTTP connections held by the client.
func (c *Client) Close() {
	if c == nil {
		return
	}
	for _, client := range []*http.Client{c.pageClient, c.streamClient} {
		if client != nil {
			if tr, ok := client.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		}
	}
}

func buildEventURL(endpoint, path, instanceID, requestID, projectID string, after int64, limit int, includeAfter bool) string {
	v := url.Values{}
	if instanceID != "" {
		v.Set("instance_id", instanceID)
	}
	if requestID != "" {
		v.Set("request_id", requestID)
	}
	if projectID != "" {
		v.Set("project_id", projectID)
	}
	if includeAfter || after > 0 {
		v.Set("after", strconv.FormatInt(after, 10))
	}
	if limit > 0 {
		v.Set("limit", strconv.Itoa(limit))
	}
	encoded := v.Encode()
	if encoded == "" {
		return endpoint + path
	}
	return endpoint + path + "?" + encoded
}

func validateEventFilters(instanceID, requestID, projectID string, after int64) error {
	if instanceID != "" && !isCanonicalUUID(instanceID) {
		return errors.New("canonical instance_id UUID required")
	}
	if requestID != "" && !isCanonicalUUID(requestID) {
		return errors.New("canonical request_id UUID required")
	}
	if projectID != "" && !isCanonicalUUID(projectID) {
		return errors.New("canonical project_id UUID required")
	}
	if after < 0 {
		return errors.New("non-negative after cursor required")
	}
	return nil
}

func mapAPIError(status int, body []byte) error {
	if status == http.StatusUnauthorized {
		return terminalError{ErrUnauthorized}
	}
	var apiErr domain.Error
	if json.Unmarshal(body, &apiErr) == nil && apiErr.Code == "reset_required" {
		return terminalError{ErrResetRequired}
	}
	if status >= 400 && status < 500 {
		return terminalError{fmt.Errorf("%w (HTTP %d)", ErrRejected, status)}
	}
	return fmt.Errorf("API returned HTTP %d", status)
}

func unwrapTerminal(err error) error {
	var term terminalError
	if errors.As(err, &term) {
		return term.err
	}
	return err
}

// FetchPage fetches one bounded replay page from GET /acp/v1/events.
func (c *Client) FetchPage(ctx context.Context, q store.RequestEventQuery) (store.RequestEventPage, error) {
	var page store.RequestEventPage
	if err := validateEventFilters(q.InstanceID, q.RequestID, q.ProjectID, q.After); err != nil {
		return page, err
	}
	if q.Limit < 0 || q.Limit > 500 {
		return page, errors.New("limit must be between 1 and 500")
	}
	target := buildEventURL(c.endpoint, "/acp/v1/events", q.InstanceID, q.RequestID, q.ProjectID, q.After, q.Limit, true)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return page, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	// #nosec G704 -- Numeric loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.pageClient.Do(req)
	if err != nil {
		return page, fmt.Errorf("local API unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil || len(data) > maxPageBytes {
		return page, errors.New("invalid API response")
	}
	if resp.StatusCode != http.StatusOK {
		return page, unwrapTerminal(mapAPIError(resp.StatusCode, data))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&page); err != nil || dec.Decode(new(any)) != io.EOF {
		return page, errors.New("invalid event page response")
	}
	if err := validateFetchedPage(page, q); err != nil {
		return page, err
	}
	return page, nil
}

func validateFetchedPage(page store.RequestEventPage, q store.RequestEventQuery) error {
	if !isCanonicalUUID(page.InstanceID) || page.Events == nil || page.NextAfter < q.After {
		return errors.New("invalid event page metadata")
	}
	if q.InstanceID != "" && page.InstanceID != q.InstanceID {
		return ErrResetRequired
	}
	var prevSeq = q.After
	for _, ev := range page.Events {
		if err := ev.Validate(); err != nil {
			return err
		}
		if ev.InstanceID != page.InstanceID || ev.Seq <= prevSeq {
			return errors.New("invalid event sequence in page")
		}
		if (q.RequestID != "" && ev.RequestID != q.RequestID) || (q.ProjectID != "" && ev.ProjectID != q.ProjectID) {
			return errors.New("event filter mismatch in page")
		}
		prevSeq = ev.Seq
	}
	return nil
}

type watchState struct {
	instanceID        string
	lastSeq           int64
	lastEventID       string
	cursorInitialized bool
	dedup             *eventDedup
}

func validateWatchOptions(opts WatchOptions) error {
	if err := validateEventFilters(opts.InstanceID, opts.RequestID, opts.ProjectID, opts.After); err != nil {
		return err
	}
	if opts.OnEvent == nil {
		return errors.New("OnEvent callback required")
	}
	switch opts.Until {
	case "":
		return nil
	case WatchUntilAttention:
		if opts.RequestID == "" {
			return errors.New("until attention requires request_id")
		}
		if opts.CursorFile == "" {
			return errors.New("until attention requires cursor file")
		}
		return nil
	default:
		return errors.New("unsupported watch until mode")
	}
}

func watchCanceledError(ctx context.Context, opts WatchOptions) error {
	if opts.Until == "" {
		return nil
	}
	return ctx.Err()
}

func initWatchState(opts *WatchOptions) (watchState, error) {
	if opts.ReconnectMin <= 0 {
		opts.ReconnectMin = defaultReconnectMin
	}
	if opts.ReconnectMax <= 0 {
		opts.ReconnectMax = defaultReconnectMax
	}
	if opts.ReconnectMax < opts.ReconnectMin {
		opts.ReconnectMax = opts.ReconnectMin
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
	st := watchState{
		instanceID: opts.InstanceID,
		lastSeq:    opts.After,
	}
	if opts.CursorFile != "" {
		saved, exists, err := LoadCursor(opts.CursorFile)
		if err != nil {
			return watchState{}, err
		}
		if exists {
			if saved.RequestID != opts.RequestID || saved.ProjectID != opts.ProjectID {
				return watchState{}, ErrCursorMismatch
			}
			if opts.InstanceID != "" && opts.InstanceID != saved.InstanceID {
				return watchState{}, ErrCursorMismatch
			}
			if opts.HasAfter && opts.After != saved.LastSeq {
				return watchState{}, ErrCursorMismatch
			}
			st.instanceID = saved.InstanceID
			st.lastSeq = saved.LastSeq
			st.lastEventID = saved.LastEventID
			st.cursorInitialized = true
		}
	}
	st.dedup = newEventDedup(st.lastEventID)
	return st, nil
}

// Watch subscribes to GET /acp/v1/stream with automatic reconnect, optional
// durable cursor persistence, and sequence/ID deduplication until ctx is done,
// opts.Until is satisfied, or a terminal error occurs. Cancellation returns nil
// for continuous subscriptions and ctx.Err() before an attention match.
// If saving the cursor fails after OnEvent succeeds, the event may replay.
// Only one Watch may own a given cursor path at a time.
func (c *Client) Watch(ctx context.Context, opts WatchOptions) error {
	if err := validateWatchOptions(opts); err != nil {
		return err
	}
	if opts.CursorFile != "" {
		lock, err := local.AcquireFileLock(opts.CursorFile)
		if err != nil {
			return fmt.Errorf("cursor file busy or unsafe: %w", err)
		}
		defer func() { _ = lock.Close() }()
	}
	st, err := initWatchState(&opts)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return watchCanceledError(ctx, opts)
	}
	backoff := opts.ReconnectMin
	for {
		connected, err := c.watchAttempt(ctx, opts, &st)
		if errors.Is(err, errWatchSatisfied) {
			return nil
		}
		if err == nil {
			if opts.Until != "" {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		var term terminalError
		if errors.As(err, &term) {
			return term.err
		}
		if ctx.Err() != nil {
			return watchCanceledError(ctx, opts)
		}
		if connected {
			backoff = opts.ReconnectMin
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return watchCanceledError(ctx, opts)
		case <-timer.C:
		}
		backoff = min(backoff*2, opts.ReconnectMax)
	}
}

func (c *Client) watchAttempt(ctx context.Context, opts WatchOptions, st *watchState) (bool, error) {
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	idleTimer := time.AfterFunc(opts.IdleTimeout, cancelAttempt)
	defer idleTimer.Stop()

	target := buildEventURL(c.endpoint, "/acp/v1/stream", st.instanceID, opts.RequestID, opts.ProjectID, st.lastSeq, 0, true)
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, target, nil)
	if err != nil {
		return false, terminalError{err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "text/event-stream")
	if st.lastSeq > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(st.lastSeq, 10))
	}
	// #nosec G704 -- Numeric loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.streamClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return false, mapAPIError(resp.StatusCode, body)
	}
	if err := bindStreamHeaders(resp, opts, st); err != nil {
		return false, err
	}
	if opts.OnConnect != nil {
		opts.OnConnect(st.instanceID)
	}
	return true, readSSEStream(ctx, attemptCtx, resp.Body, idleTimer, opts, st)
}

func bindStreamHeaders(resp *http.Response, opts WatchOptions, st *watchState) error {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		return terminalError{fmt.Errorf("%w: unexpected stream content type", ErrRejected)}
	}
	inst := resp.Header.Get("X-Artel-Instance-ID")
	if !isCanonicalUUID(inst) {
		return terminalError{fmt.Errorf("%w: missing stream instance identity", ErrRejected)}
	}
	if st.instanceID != "" && st.instanceID != inst {
		return terminalError{ErrResetRequired}
	}
	st.instanceID = inst
	if opts.CursorFile != "" && !st.cursorInitialized {
		if err := saveWatchCursor(opts, st); err != nil {
			return terminalError{err}
		}
		st.cursorInitialized = true
	}
	return nil
}

func saveWatchCursor(opts WatchOptions, st *watchState) error {
	return SaveCursor(opts.CursorFile, CursorState{
		Version:     cursorVersion,
		InstanceID:  st.instanceID,
		RequestID:   opts.RequestID,
		ProjectID:   opts.ProjectID,
		LastSeq:     st.lastSeq,
		LastEventID: st.lastEventID,
		UpdatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	})
}

type sseFrame struct {
	id       string
	hasID    bool
	event    string
	hasEvent bool
	data     []string
}

func readSSEStream(outerCtx, attemptCtx context.Context, body io.Reader, idleTimer *time.Timer, opts WatchOptions, st *watchState) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), maxSSELineBytes)
	var frame sseFrame
	for scanner.Scan() {
		idleTimer.Reset(opts.IdleTimeout)
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if len(frame.data) > 0 {
				if outerCtx.Err() != nil {
					break
				}
				if err := dispatchSSEFrame(frame, opts, st); err != nil {
					return err
				}
			}
			frame = sseFrame{}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		parseSSEField(line, &frame)
	}
	if outerCtx.Err() != nil {
		return watchCanceledError(outerCtx, opts)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if attemptCtx.Err() != nil {
		return attemptCtx.Err()
	}
	return io.EOF
}

func parseSSEField(line string, frame *sseFrame) {
	field, value, found := strings.Cut(line, ":")
	if !found {
		field = line
		value = ""
	} else {
		value = strings.TrimPrefix(value, " ")
	}
	switch field {
	case "id":
		frame.id = value
		frame.hasID = true
	case "event":
		frame.event = value
		frame.hasEvent = true
	case "data":
		frame.data = append(frame.data, value)
	}
}

func decodeAndValidateSSEEvent(frame sseFrame, opts WatchOptions, st *watchState) (domain.RequestEvent, error) {
	payload := strings.Join(frame.data, "\n")
	var ev domain.RequestEvent
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil || dec.Decode(new(any)) != io.EOF {
		return ev, terminalError{fmt.Errorf("%w: malformed SSE event payload", ErrRejected)}
	}
	if err := ev.Validate(); err != nil {
		return ev, terminalError{fmt.Errorf("%w: %w", ErrRejected, err)}
	}
	if ev.InstanceID != st.instanceID {
		return ev, terminalError{ErrResetRequired}
	}
	if (frame.hasID && frame.id != strconv.FormatInt(ev.Seq, 10)) || (frame.hasEvent && frame.event != ev.Kind) {
		return ev, terminalError{fmt.Errorf("%w: SSE frame metadata mismatch", ErrRejected)}
	}
	if (opts.RequestID != "" && ev.RequestID != opts.RequestID) || (opts.ProjectID != "" && ev.ProjectID != opts.ProjectID) {
		return ev, terminalError{fmt.Errorf("%w: unexpected event outside filter", ErrRejected)}
	}
	return ev, nil
}

func dispatchSSEFrame(frame sseFrame, opts WatchOptions, st *watchState) error {
	ev, err := decodeAndValidateSSEEvent(frame, opts, st)
	if err != nil {
		return err
	}
	if ev.Seq <= st.lastSeq || (st.lastEventID != "" && ev.EventID == st.lastEventID) || st.dedup.has(ev.EventID) {
		return nil
	}
	emit := opts.Until == "" || IsAttentionEventKind(ev.Kind)
	if emit {
		if err := opts.OnEvent(ev); err != nil {
			return terminalError{err}
		}
	}
	st.lastSeq = ev.Seq
	st.lastEventID = ev.EventID
	st.dedup.add(ev.EventID)
	if opts.CursorFile != "" {
		if err := saveWatchCursor(opts, st); err != nil {
			return terminalError{err}
		}
	}
	if emit && opts.Until == WatchUntilAttention {
		return errWatchSatisfied
	}
	return nil
}
