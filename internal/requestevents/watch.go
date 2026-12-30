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
	"net/http"
	"net/url"
	"slices"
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
	Kinds        []string
	Consumer     string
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
func NewClient(connection local.DaemonConnection, token string) (*Client, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("owner credential required")
	}
	return &Client{
		endpoint:     connection.Endpoint(),
		token:        token,
		pageClient:   connection.HTTPClient(5 * time.Second),
		streamClient: connection.HTTPClient(0),
	}, nil
}

// Close releases any idle loopback HTTP connections held by the client.
func (c *Client) Close() {
	if c == nil {
		return
	}
	for _, client := range []*http.Client{c.pageClient, c.streamClient} {
		if client != nil {
			client.CloseIdleConnections()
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
	data, err := c.doBoundedPageRequest(req)
	if err != nil {
		return page, err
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

func buildEventDeliveryURL(endpoint string, q store.RequestEventDeliveryQuery) (string, error) {
	if !domain.ValidEventConsumer(q.Consumer) {
		return "", errors.New("canonical consumer identifier required")
	}
	if q.State != "" && !domain.ValidEventDeliveryState(q.State) {
		return "", errors.New("invalid delivery state filter")
	}
	if err := validateEventFilters(q.InstanceID, q.RequestID, q.ProjectID, q.After); err != nil {
		return "", err
	}
	if q.Limit < 0 || q.Limit > 500 {
		return "", errors.New("limit must be between 1 and 500")
	}
	v := url.Values{}
	v.Set("consumer", q.Consumer)
	if q.InstanceID != "" {
		v.Set("instance_id", q.InstanceID)
	}
	if q.RequestID != "" {
		v.Set("request_id", q.RequestID)
	}
	if q.ProjectID != "" {
		v.Set("project_id", q.ProjectID)
	}
	if len(q.Kinds) > 0 {
		for _, k := range q.Kinds {
			if !domain.ValidRequestEventKind(k) {
				return "", errors.New("invalid request event kind filter")
			}
		}
		v.Set("kind", strings.Join(q.Kinds, ","))
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	v.Set("after", strconv.FormatInt(q.After, 10))
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	return endpoint + "/acp/v1/events/deliveries?" + v.Encode(), nil
}

func (c *Client) doBoundedPageRequest(req *http.Request) ([]byte, error) {
	// #nosec G704 -- Numeric loopback endpoint validated via local.Endpoint; proxies and redirects disabled.
	resp, err := c.pageClient.Do(req)
	if errors.Is(err, local.ErrDaemonDatabaseChanged) {
		return nil, ErrResetRequired
	}
	if err != nil {
		return nil, fmt.Errorf("local API unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPageBytes+1))
	if err != nil || len(data) > maxPageBytes {
		return nil, errors.New("invalid API response")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, unwrapTerminal(mapAPIError(resp.StatusCode, data))
	}
	return data, nil
}

// FetchDeliveries fetches one bounded page from GET /acp/v1/events/deliveries
// combining durable request events with consumer's confirmation state.
func (c *Client) FetchDeliveries(ctx context.Context, q store.RequestEventDeliveryQuery) (store.RequestEventDeliveryPage, error) {
	var page store.RequestEventDeliveryPage
	target, err := buildEventDeliveryURL(c.endpoint, q)
	if err != nil {
		return page, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return page, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	data, err := c.doBoundedPageRequest(req)
	if err != nil {
		return page, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&page); err != nil || dec.Decode(new(any)) != io.EOF {
		return page, errors.New("invalid event delivery page response")
	}
	if err := validateFetchedDeliveryPage(page, q); err != nil {
		return page, err
	}
	return page, nil
}

func validateFetchedDeliveryPage(page store.RequestEventDeliveryPage, q store.RequestEventDeliveryQuery) error {
	if !isCanonicalUUID(page.InstanceID) || page.Deliveries == nil || page.NextAfter < q.After || page.Consumer != q.Consumer {
		return errors.New("invalid event delivery page metadata")
	}
	if q.InstanceID != "" && page.InstanceID != q.InstanceID {
		return ErrResetRequired
	}
	var kindSet map[string]struct{}
	if len(q.Kinds) > 0 {
		kindSet = make(map[string]struct{}, len(q.Kinds))
		for _, k := range q.Kinds {
			kindSet[k] = struct{}{}
		}
	}
	prevSeq := q.After
	for _, del := range page.Deliveries {
		if err := validateDeliveryItem(del, page.InstanceID, q, kindSet, prevSeq); err != nil {
			return err
		}
		prevSeq = del.Seq
	}
	return nil
}

func validateDeliveryItem(del domain.RequestEventDelivery, instanceID string, q store.RequestEventDeliveryQuery, kindSet map[string]struct{}, prevSeq int64) error {
	if err := del.Validate(); err != nil {
		return err
	}
	if del.InstanceID != instanceID || del.Seq <= prevSeq {
		return errors.New("invalid event sequence in delivery page")
	}
	if del.Consumer != q.Consumer || del.DeliveryKey != domain.RequestEventDeliveryKey(del.InstanceID, del.EventID) {
		return errors.New("invalid delivery identity in page")
	}
	if !domain.ValidEventDeliveryState(del.DeliveryState) || del.DeliveryState == domain.EventDeliveryStateAll {
		return errors.New("invalid delivery state in page")
	}
	if (q.RequestID != "" && del.RequestID != q.RequestID) || (q.ProjectID != "" && del.ProjectID != q.ProjectID) {
		return errors.New("delivery filter mismatch in page")
	}
	if len(kindSet) > 0 {
		if _, ok := kindSet[del.Kind]; !ok {
			return errors.New("delivery kind filter mismatch in page")
		}
	}
	if q.State != "" && q.State != domain.EventDeliveryStateAll && del.DeliveryState != q.State {
		return errors.New("delivery state filter mismatch in page")
	}
	return nil
}

func validateConfirmDeliveryArgs(eventID, idempotencyKey string, in store.ConfirmEventDeliveryInput) error {
	if !isCanonicalUUID(eventID) {
		return errors.New("canonical event_id UUID required")
	}
	if !isCanonicalUUID(idempotencyKey) {
		return errors.New("canonical idempotency UUID required")
	}
	if !domain.ValidEventConsumer(in.Consumer) {
		return errors.New("canonical consumer identifier required")
	}
	if in.InstanceID != "" && !isCanonicalUUID(in.InstanceID) {
		return errors.New("canonical instance_id UUID required")
	}
	if !domain.ValidCallbackClientRef(in.DeliveryRef) {
		return errors.New("invalid delivery_ref")
	}
	return nil
}

func decodeAndValidateDeliveryConfirmation(data []byte, eventID string, in store.ConfirmEventDeliveryInput) (domain.EventDeliveryConfirmation, error) {
	var conf domain.EventDeliveryConfirmation
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&conf); err != nil || dec.Decode(new(any)) != io.EOF {
		return conf, errors.New("invalid event delivery confirmation response")
	}
	if err := conf.Delivery.Validate(); err != nil {
		return conf, errors.New("invalid event delivery confirmation response")
	}
	if conf.Delivery.EventID != eventID || conf.Delivery.Consumer != in.Consumer ||
		conf.Delivery.DeliveryState != domain.EventDeliveryStateConfirmed ||
		conf.Delivery.DeliveryKey != domain.RequestEventDeliveryKey(conf.Delivery.InstanceID, conf.Delivery.EventID) {
		return conf, errors.New("event delivery confirmation identity mismatch")
	}
	if in.InstanceID != "" && conf.Delivery.InstanceID != in.InstanceID {
		return conf, ErrResetRequired
	}
	return conf, nil
}

// ConfirmDelivery records an initiator's explicit external delivery confirmation
// for one durable event identified by (instance_id, event_id).
func (c *Client) ConfirmDelivery(ctx context.Context, eventID, idempotencyKey string, in store.ConfirmEventDeliveryInput) (domain.EventDeliveryConfirmation, error) {
	if err := validateConfirmDeliveryArgs(eventID, idempotencyKey, in); err != nil {
		return domain.EventDeliveryConfirmation{}, err
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return domain.EventDeliveryConfirmation{}, err
	}
	target := c.endpoint + "/acp/v1/events/" + eventID + "/confirm-delivery"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(payload))
	if err != nil {
		return domain.EventDeliveryConfirmation{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Idempotency-Key", idempotencyKey)
	data, err := c.doBoundedPageRequest(req)
	if err != nil {
		return domain.EventDeliveryConfirmation{}, err
	}
	return decodeAndValidateDeliveryConfirmation(data, eventID, in)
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
	instanceID          string
	lastSeq             int64
	lastEventID         string
	cursorInitialized   bool
	normKinds           []string
	kindSet             map[string]struct{}
	dedup               *eventDedup
	confirmedKeys       map[string]int64
	confirmedWindowHigh int64
}

func hasAnyAttentionKind(kinds []string) bool {
	for _, k := range kinds {
		if IsAttentionEventKind(k) {
			return true
		}
	}
	return false
}

func validateWatchOptions(opts WatchOptions) error {
	if err := validateEventFilters(opts.InstanceID, opts.RequestID, opts.ProjectID, opts.After); err != nil {
		return err
	}
	if opts.Consumer != "" && !domain.ValidEventConsumer(opts.Consumer) {
		return errors.New("canonical consumer identifier required")
	}
	if len(opts.Kinds) > 16 {
		return errors.New("too many event kind filters")
	}
	seenKinds := make(map[string]struct{}, len(opts.Kinds))
	for _, k := range opts.Kinds {
		if !domain.ValidRequestEventKind(k) {
			return errors.New("invalid request event kind filter")
		}
		if _, dup := seenKinds[k]; dup {
			return errors.New("duplicate request event kind filter")
		}
		seenKinds[k] = struct{}{}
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
		if len(opts.Kinds) > 0 && !hasAnyAttentionKind(opts.Kinds) {
			return errors.New("until attention requires at least one attention event kind")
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
		instanceID:    opts.InstanceID,
		lastSeq:       opts.After,
		confirmedKeys: make(map[string]int64),
	}
	if len(opts.Kinds) > 0 {
		st.normKinds = slices.Clone(opts.Kinds)
		slices.Sort(st.normKinds)
		st.kindSet = make(map[string]struct{}, len(st.normKinds))
		for _, k := range st.normKinds {
			st.kindSet[k] = struct{}{}
		}
	}
	if opts.CursorFile != "" {
		saved, exists, err := LoadCursor(opts.CursorFile)
		if err != nil {
			return watchState{}, err
		}
		if exists {
			if saved.RequestID != opts.RequestID || saved.ProjectID != opts.ProjectID ||
				saved.Consumer != opts.Consumer || !slices.Equal(saved.Kinds, st.normKinds) {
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
	seedKey := ""
	if st.instanceID != "" && st.lastEventID != "" {
		seedKey = domain.RequestEventDeliveryKey(st.instanceID, st.lastEventID)
	}
	st.dedup = newEventDedup(seedKey)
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
	if errors.Is(err, local.ErrDaemonDatabaseChanged) {
		return false, terminalError{ErrResetRequired}
	}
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
	if opts.Consumer != "" {
		st.confirmedWindowHigh = st.lastSeq
		clear(st.confirmedKeys)
	}
	if opts.OnConnect != nil {
		opts.OnConnect(st.instanceID)
	}
	return true, c.readSSEStream(ctx, attemptCtx, resp.Body, idleTimer, opts, st)
}

func (c *Client) isConfirmedDeliveryKey(ctx context.Context, opts WatchOptions, st *watchState, ev domain.RequestEvent, dedupKey string) (bool, error) {
	if opts.Consumer == "" {
		return false, nil
	}
	if ev.Seq > st.confirmedWindowHigh {
		if err := c.advanceConfirmedWindow(ctx, opts, st, ev.Seq); err != nil {
			return false, err
		}
	}
	_, confirmed := st.confirmedKeys[dedupKey]
	return confirmed, nil
}

func (c *Client) advanceConfirmedWindow(ctx context.Context, opts WatchOptions, st *watchState, targetSeq int64) error {
	if st.confirmedKeys == nil {
		st.confirmedKeys = make(map[string]int64)
	}
	for k, seq := range st.confirmedKeys {
		if seq < targetSeq {
			delete(st.confirmedKeys, k)
		}
	}
	for st.confirmedWindowHigh < targetSeq {
		page, err := c.FetchDeliveries(ctx, store.RequestEventDeliveryQuery{
			Consumer:   opts.Consumer,
			InstanceID: st.instanceID,
			RequestID:  opts.RequestID,
			ProjectID:  opts.ProjectID,
			Kinds:      st.normKinds,
			State:      domain.EventDeliveryStateConfirmed,
			After:      st.confirmedWindowHigh,
			Limit:      250,
		})
		if err != nil {
			if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrResetRequired) || errors.Is(err, ErrRejected) {
				return terminalError{err}
			}
			return err
		}
		for _, del := range page.Deliveries {
			if del.Seq >= targetSeq {
				st.confirmedKeys[domain.RequestEventDeliveryKey(del.InstanceID, del.EventID)] = del.Seq
			}
		}
		if page.HasMore && page.NextAfter <= st.confirmedWindowHigh {
			return terminalError{errors.New("event delivery page cursor did not advance")}
		}
		if page.NextAfter > st.confirmedWindowHigh {
			st.confirmedWindowHigh = page.NextAfter
		}
		if !page.HasMore {
			if st.confirmedWindowHigh < targetSeq {
				st.confirmedWindowHigh = targetSeq
			}
			return nil
		}
	}
	return nil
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
		Consumer:    opts.Consumer,
		Kinds:       st.normKinds,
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

func (c *Client) readSSEStream(outerCtx, attemptCtx context.Context, body io.Reader, idleTimer *time.Timer, opts WatchOptions, st *watchState) error {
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
				if err := c.dispatchSSEFrame(attemptCtx, frame, opts, st); err != nil {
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

func (c *Client) dispatchSSEFrame(attemptCtx context.Context, frame sseFrame, opts WatchOptions, st *watchState) error {
	ev, err := decodeAndValidateSSEEvent(frame, opts, st)
	if err != nil {
		return err
	}
	dedupKey := domain.RequestEventDeliveryKey(ev.InstanceID, ev.EventID)
	if ev.Seq <= st.lastSeq || (st.lastEventID != "" && ev.EventID == st.lastEventID) {
		return nil
	}
	emit := !st.dedup.has(dedupKey)
	if emit && len(st.kindSet) > 0 {
		_, emit = st.kindSet[ev.Kind]
	}
	if emit && opts.Until == WatchUntilAttention {
		emit = IsAttentionEventKind(ev.Kind)
	}
	if emit && opts.Consumer != "" {
		confirmed, err := c.isConfirmedDeliveryKey(attemptCtx, opts, st, ev, dedupKey)
		if err != nil {
			return err
		}
		if confirmed {
			emit = false
		}
	}
	if emit {
		if err := opts.OnEvent(ev); err != nil {
			return terminalError{err}
		}
	}
	st.lastSeq = ev.Seq
	st.lastEventID = ev.EventID
	st.dedup.add(dedupKey)
	delete(st.confirmedKeys, dedupKey)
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
