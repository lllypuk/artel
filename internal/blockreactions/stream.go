package blockreactions

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const (
	defaultReconnectMin = 100 * time.Millisecond
	defaultReconnectMax = 2 * time.Second
	defaultIdleTimeout  = 45 * time.Second
	maxSSELineBytes     = 256 * 1024
	dedupCapacity       = 4096
)

// WatchOptions configures scoped SSE subscription, durable cursor persistence,
// and deduplicated callback delivery for work_blocked events.
type WatchOptions struct {
	InstanceID   string
	After        int64
	HasAfter     bool
	CursorFile   string
	ReconnectMin time.Duration
	ReconnectMax time.Duration
	IdleTimeout  time.Duration
	OnConnect    func(instanceID string)
	OnEvent      func(domain.RequestEvent) error
}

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

type watchState struct {
	instanceID        string
	lastSeq           int64
	lastEventID       string
	cursorInitialized bool
	dedup             *eventDedup
}

func (c *ScopedClient) initWatchState(opts *WatchOptions) (watchState, error) {
	if opts.InstanceID != "" && !isCanonicalUUID(opts.InstanceID) {
		return watchState{}, validationError{"canonical instance_id UUID required"}
	}
	if opts.After < 0 {
		return watchState{}, validationError{"non-negative after cursor required"}
	}
	if opts.OnEvent == nil {
		return watchState{}, validationError{"OnEvent callback required"}
	}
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
			if saved.BindingID != c.bindingID {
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

// WatchEvents subscribes to GET /acp/v1/block-reaction-bindings/{binding}/stream
// with automatic reconnect, durable cursor persistence, and seq/event_id
// deduplication until ctx is cancelled or a terminal error occurs.
func (c *ScopedClient) WatchEvents(ctx context.Context, opts WatchOptions) error {
	st, err := c.initWatchState(&opts)
	if err != nil {
		return err
	}
	backoff := opts.ReconnectMin
	for {
		connected, err := c.watchAttempt(ctx, opts, &st)
		if err == nil {
			return nil
		}
		var term terminalError
		if errors.As(err, &term) {
			return term.err
		}
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = opts.ReconnectMin
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, opts.ReconnectMax)
	}
}

func mapStreamAPIError(status int, body []byte) error {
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

func (c *ScopedClient) watchAttempt(ctx context.Context, opts WatchOptions, st *watchState) (bool, error) {
	attemptCtx, cancelAttempt := context.WithCancel(ctx)
	defer cancelAttempt()
	idleTimer := time.AfterFunc(opts.IdleTimeout, cancelAttempt)
	defer idleTimer.Stop()

	v := url.Values{}
	if st.instanceID != "" {
		v.Set("instance_id", st.instanceID)
	}
	v.Set("after", strconv.FormatInt(st.lastSeq, 10))
	target := c.endpoint + c.basePath() + "/stream?" + v.Encode()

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
	if errors.Is(err, local.ErrDaemonDatabaseChanged) {
		return false, terminalError{ErrResetRequired}
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return false, mapStreamAPIError(resp.StatusCode, body)
	}
	if err := c.bindStreamHeaders(resp, opts, st); err != nil {
		return false, err
	}
	if opts.OnConnect != nil {
		opts.OnConnect(st.instanceID)
	}
	return true, c.readSSEStream(ctx, attemptCtx, resp.Body, idleTimer, opts, st)
}

func (c *ScopedClient) bindStreamHeaders(resp *http.Response, opts WatchOptions, st *watchState) error {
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
		if err := c.saveWatchCursor(opts, st); err != nil {
			return terminalError{err}
		}
		st.cursorInitialized = true
	}
	return nil
}

func (c *ScopedClient) saveWatchCursor(opts WatchOptions, st *watchState) error {
	return SaveCursor(opts.CursorFile, CursorState{
		Version:     cursorVersion,
		InstanceID:  st.instanceID,
		BindingID:   c.bindingID,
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

func (c *ScopedClient) readSSEStream(outerCtx, attemptCtx context.Context, body io.Reader, idleTimer *time.Timer, opts WatchOptions, st *watchState) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), maxSSELineBytes)
	var frame sseFrame
	for scanner.Scan() {
		idleTimer.Reset(opts.IdleTimeout)
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if len(frame.data) > 0 {
				if err := c.dispatchSSEFrame(frame, opts, st); err != nil {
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
		return nil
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

func (c *ScopedClient) dispatchSSEFrame(frame sseFrame, opts WatchOptions, st *watchState) error {
	payload := strings.Join(frame.data, "\n")
	var ev domain.RequestEvent
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil || dec.Decode(new(any)) != io.EOF {
		return terminalError{fmt.Errorf("%w: malformed SSE event payload", ErrRejected)}
	}
	if err := ev.Validate(); err != nil {
		return terminalError{fmt.Errorf("%w: %w", ErrRejected, err)}
	}
	if ev.InstanceID != st.instanceID {
		return terminalError{ErrResetRequired}
	}
	if (frame.hasID && frame.id != strconv.FormatInt(ev.Seq, 10)) || (frame.hasEvent && frame.event != ev.Kind) {
		return terminalError{fmt.Errorf("%w: SSE frame metadata mismatch", ErrRejected)}
	}
	if ev.Kind != domain.RequestEventWorkBlocked {
		return terminalError{fmt.Errorf("%w: unexpected event kind on scoped block stream", ErrRejected)}
	}
	if ev.Seq <= st.lastSeq || (st.lastEventID != "" && ev.EventID == st.lastEventID) || st.dedup.has(ev.EventID) {
		return nil
	}
	if err := opts.OnEvent(ev); err != nil {
		return terminalError{err}
	}
	st.lastSeq = ev.Seq
	st.lastEventID = ev.EventID
	st.dedup.add(ev.EventID)
	if opts.CursorFile != "" {
		if err := c.saveWatchCursor(opts, st); err != nil {
			return terminalError{err}
		}
	}
	return nil
}
