package callbacks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultRetryInterval         = 5 * time.Second
	defaultBackoffMin            = 500 * time.Millisecond
	defaultBackoffMax            = 15 * time.Second
	recordShutdownTimeout        = 3 * time.Second
	persistentConvBlockThreshold = 2
	eventPersistRetryDelay       = 250 * time.Millisecond
	defaultIdleTimeout           = 45 * time.Second
)

// ReceiverOptions configures SSE subscription, cursor persistence, client
// support checking, and reconciliation for one explicitly bound request.
type ReceiverOptions struct {
	Client        string
	Clients       *domain.CallbackClientRegistry
	RequestID     string
	CursorFile    string
	ReceiverID    string
	RetryInterval time.Duration
	BackoffMin    time.Duration
	BackoffMax    time.Duration
	IdleTimeout   time.Duration
	OnConnect     func(instanceID string)
	OnEvent       func(ReceiverEvent) error
}

// ReceiverEvent is a privacy-safe NDJSON status/diagnostic record emitted by Receiver.
type ReceiverEvent struct {
	Timestamp          string         `json:"timestamp"`
	Type               string         `json:"type"`
	InstanceID         string         `json:"instance_id,omitempty"`
	CallbackID         string         `json:"callback_id,omitempty"`
	BlockingCallbackID string         `json:"blocking_callback_id,omitempty"`
	AttemptID          string         `json:"attempt_id,omitempty"`
	AttemptNumber      int            `json:"attempt_number,omitempty"`
	RequestID          string         `json:"request_id,omitempty"`
	ProjectID          string         `json:"project_id,omitempty"`
	BindingID          string         `json:"binding_id,omitempty"`
	Client             string         `json:"client,omitempty"`
	ConversationID     string         `json:"conversation_id,omitempty"`
	Kind               string         `json:"kind,omitempty"`
	State              string         `json:"state,omitempty"`
	ClientRef          string         `json:"client_ref,omitempty"`
	Supported          *bool          `json:"supported,omitempty"`
	TargetState        string         `json:"target_state,omitempty"`
	FailureReason      string         `json:"failure_reason,omitempty"`
	UnknownReason      string         `json:"unknown_reason,omitempty"`
	Recovery           *RecoveryGuide `json:"recovery,omitempty"`
	Message            string         `json:"message,omitempty"`
}

type backoffState struct {
	failures    int
	nextAttempt time.Time
	epoch       uint64
}

type pendingClaim struct {
	cb      domain.RequestCallback
	key     string
	payload string
}

type pendingAttemptReport struct {
	Callback  domain.RequestCallback
	AttemptID string
	RecordKey string
	Result    DispatchResult
}

type surfacedRecoveryEntry struct {
	sig   string
	epoch uint64
}

type convBlockState struct {
	blockingID string
	hits       int
	reported   bool
	epoch      uint64
}

// Receiver subscribes to /acp/v1/stream for one explicitly bound request,
// checks client support on connect, verifies event persistence before advancing
// the private cursor file, and dispatches single post-turn callbacks safely
// without blind retries on unknown outcomes.
type Receiver struct {
	client      *Client
	eventClient *requestevents.Client
	adapter     Adapter
	clients     *domain.CallbackClientRegistry
	clientName  string
	opts        ReceiverOptions

	emitMu              sync.Mutex
	mu                  sync.Mutex
	inFlightCallback    map[string]struct{}
	inFlightAttempt     map[string]struct{}
	inFlightConv        map[string]struct{}
	backoff             map[string]backoffState
	pendingClaims       map[string]pendingClaim
	pendingReports      map[string]pendingAttemptReport
	surfacedRecovery    map[string]surfacedRecoveryEntry
	surfacedUnsupported map[string]struct{}
	convBlocks          map[string]convBlockState
	boundInstanceID     string
	backoffEpoch        uint64
	recoveryEpoch       uint64
	convBlockEpoch      uint64

	reconcileCh  chan struct{}
	timerResetCh chan struct{}
	wg           sync.WaitGroup
}

// NewReceiver constructs a Receiver after validating adapter, explicit request
// binding, cursor path, and callback options.
func NewReceiver(client *Client, eventClient *requestevents.Client, adapter Adapter, opts ReceiverOptions) (*Receiver, error) {
	if client == nil || eventClient == nil || adapter == nil {
		return nil, validationError{"client, event client, and adapter required"}
	}
	clients := opts.Clients
	if clients == nil {
		clients = domain.DefaultCallbackClientRegistry()
	}
	adapterClient := adapter.Client()
	if !clients.Supports(adapterClient) {
		return nil, validationError{"unsupported callback adapter client"}
	}
	if opts.Client != "" && opts.Client != adapterClient {
		return nil, validationError{"receiver client does not match adapter"}
	}
	opts.Client = adapterClient
	opts.Clients = clients
	if !isCanonicalUUID(opts.RequestID) {
		return nil, validationError{"canonical request UUID required"}
	}
	if opts.CursorFile == "" {
		return nil, validationError{"cursor file required"}
	}
	if opts.OnEvent == nil {
		return nil, validationError{"OnEvent callback required"}
	}
	if !domain.ValidReceiverID(opts.ReceiverID) {
		return nil, validationError{"invalid receiver_id"}
	}
	applyReceiverDefaults(&opts)
	return &Receiver{
		client:              client,
		eventClient:         eventClient,
		adapter:             adapter,
		clients:             clients,
		clientName:          adapterClient,
		opts:                opts,
		inFlightCallback:    make(map[string]struct{}),
		inFlightAttempt:     make(map[string]struct{}),
		inFlightConv:        make(map[string]struct{}),
		backoff:             make(map[string]backoffState),
		pendingClaims:       make(map[string]pendingClaim),
		pendingReports:      make(map[string]pendingAttemptReport),
		surfacedRecovery:    make(map[string]surfacedRecoveryEntry),
		surfacedUnsupported: make(map[string]struct{}),
		convBlocks:          make(map[string]convBlockState),
		reconcileCh:         make(chan struct{}, 1),
		timerResetCh:        make(chan struct{}, 1),
	}, nil
}

func applyReceiverDefaults(opts *ReceiverOptions) {
	if opts.RetryInterval <= 0 {
		opts.RetryInterval = defaultRetryInterval
	}
	if opts.BackoffMin <= 0 {
		opts.BackoffMin = defaultBackoffMin
	}
	if opts.BackoffMax <= 0 {
		opts.BackoffMax = defaultBackoffMax
	}
	if opts.BackoffMax < opts.BackoffMin {
		opts.BackoffMax = opts.BackoffMin
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = defaultIdleTimeout
	}
}

func (r *Receiver) triggerReconcile() {
	select {
	case r.reconcileCh <- struct{}{}:
	default:
	}
}

func (r *Receiver) notifyTimerReset() {
	select {
	case r.timerResetCh <- struct{}{}:
	default:
	}
}

func wrapResetRequired(err error) error {
	if IsResetRequired(err) && !errors.Is(err, requestevents.ErrResetRequired) {
		return fmt.Errorf("%w: %w", requestevents.ErrResetRequired, err)
	}
	return err
}

func (r *Receiver) bindOrVerifyInstanceID(instanceID string) bool {
	if !isCanonicalUUID(instanceID) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.boundInstanceID == "" {
		r.boundInstanceID = instanceID
		return true
	}
	return r.boundInstanceID == instanceID
}

func (r *Receiver) verifyInstanceID(instanceID string) error {
	if !isCanonicalUUID(instanceID) {
		return requestevents.ErrResetRequired
	}
	r.mu.Lock()
	bound := r.boundInstanceID
	r.mu.Unlock()
	if bound == "" || instanceID != bound {
		return requestevents.ErrResetRequired
	}
	return nil
}

func (r *Receiver) emit(ev ReceiverEvent) error {
	ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	r.emitMu.Lock()
	defer r.emitMu.Unlock()
	return r.opts.OnEvent(ev)
}

func (r *Receiver) emitOrRecordFatal(cancel context.CancelFunc, errMu *sync.Mutex, fatalErr *error, ev ReceiverEvent) {
	if err := r.emit(ev); err != nil {
		recordFatalErr(cancel, errMu, fatalErr, err)
	}
}

func recordFatalErr(cancel context.CancelFunc, errMu *sync.Mutex, fatalErr *error, err error) {
	if err == nil {
		return
	}
	errMu.Lock()
	if *fatalErr == nil {
		*fatalErr = err
	}
	errMu.Unlock()
	cancel()
}

// Run checks the active binding and client support on connect, subscribes to
// the request's SSE stream, persists/verifies events before cursor updates,
// and dispatches pending callbacks until ctx is canceled or a fatal error occurs.
func (r *Receiver) Run(ctx context.Context) error {
	if err := r.verifyStartupBindingAndClient(ctx); err != nil {
		return err
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var fatalMu sync.Mutex
	var fatalErr error
	setFatal := func(err error) { recordFatalErr(cancel, &fatalMu, &fatalErr, err) }

	connectedOnce := make(chan struct{})
	var connectOnce sync.Once

	watchDone := make(chan error, 1)
	go func() {
		err := r.eventClient.Watch(runCtx, requestevents.WatchOptions{
			RequestID:   r.opts.RequestID,
			CursorFile:  r.opts.CursorFile,
			IdleTimeout: r.opts.IdleTimeout,
			OnConnect: func(instanceID string) {
				if !r.bindOrVerifyInstanceID(instanceID) {
					setFatal(requestevents.ErrResetRequired)
					return
				}
				r.emitOrRecordFatal(cancel, &fatalMu, &fatalErr, ReceiverEvent{
					Type:       "stream_connected",
					InstanceID: instanceID,
					RequestID:  r.opts.RequestID,
					Client:     r.clientName,
				})
				if r.opts.OnConnect != nil {
					r.opts.OnConnect(instanceID)
				}
				firstConnect := false
				connectOnce.Do(func() {
					firstConnect = true
					close(connectedOnce)
				})
				if !firstConnect {
					r.triggerReconcile()
				}
			},
			OnEvent: func(ev domain.RequestEvent) error {
				return r.handleStreamEvent(runCtx, ev)
			},
		})
		if err != nil {
			setFatal(err)
		} else {
			cancel()
		}
		watchDone <- err
	}()

	loopErr := r.reconcileLoop(runCtx, connectedOnce, cancel, &fatalMu, &fatalErr)
	setFatal(loopErr)
	if watchErr := <-watchDone; watchErr != nil && !errors.Is(watchErr, context.Canceled) {
		setFatal(watchErr)
	}
	r.wg.Wait()

	fatalMu.Lock()
	err := fatalErr
	fatalMu.Unlock()
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

func (r *Receiver) verifyStartupBindingAndClient(ctx context.Context) error {
	b, err := r.client.GetBinding(ctx, r.opts.RequestID)
	if err != nil {
		return wrapResetRequired(err)
	}
	if b.Status != domain.CallbackBindingActive {
		return validationError{"callback binding for request is not active"}
	}
	if b.Client != r.clientName {
		return fmt.Errorf("%w: binding targets %q, receiver configured for %q", ErrUnsupportedClient, b.Client, r.clientName)
	}
	if !r.clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return validationError{"callback binding conversation_id is invalid for client"}
	}
	report := r.adapter.Check(ctx, b.ConversationID)
	supported := report.Supported
	if err := r.emit(ReceiverEvent{
		Type:           "client_check",
		RequestID:      b.RequestID,
		ProjectID:      b.ProjectID,
		BindingID:      b.ID,
		Client:         b.Client,
		ConversationID: b.ConversationID,
		Supported:      &supported,
		TargetState:    report.TargetState,
		FailureReason:  report.Reason,
		Message:        report.Diagnostic,
	}); err != nil {
		return err
	}
	if !report.Supported && report.Reason == domain.CallbackFailureUnsupportedClient {
		_ = r.emit(ReceiverEvent{
			Type:           "client_unsupported",
			RequestID:      b.RequestID,
			ProjectID:      b.ProjectID,
			BindingID:      b.ID,
			Client:         b.Client,
			ConversationID: b.ConversationID,
			FailureReason:  report.Reason,
			Message:        report.Diagnostic,
		})
		return fmt.Errorf("%w: %s", ErrUnsupportedClient, report.Diagnostic)
	}
	return nil
}

// handleStreamEvent ensures attention events are durably persisted in arteld
// before returning nil so requestevents.Watch never advances the cursor file
// ahead of durable callback storage.
func (r *Receiver) handleStreamEvent(ctx context.Context, ev domain.RequestEvent) error {
	if !requestevents.IsAttentionEventKind(ev.Kind) {
		if ev.Kind == domain.RequestEventDecisionAnswered {
			r.triggerReconcile()
		}
		return nil
	}
	if err := r.ensureEventPersisted(ctx, ev); err != nil {
		return err
	}
	r.triggerReconcile()
	return nil
}

func (r *Receiver) ensureEventPersisted(ctx context.Context, ev domain.RequestEvent) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// arteld materializes request_callbacks in the same SQLite transaction as
		// request_events whenever an active binding exists. Querying ListAllCallbacks
		// (across all states, including superseded) verifies durable server visibility
		// and instance_id before Watch advances the cursor; if no row exists, the
		// event predated or occurred without an active binding and is safe to advance.
		_, instID, err := r.client.ListAllCallbacks(ctx, store.CallbackQuery{
			RequestID: ev.RequestID,
			Kind:      ev.Kind,
		})
		if err == nil {
			return r.verifyInstanceID(instID)
		}
		if IsUnauthorized(err) || IsResetRequired(err) {
			return wrapResetRequired(err)
		}
		timer := time.NewTimer(eventPersistRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *Receiver) nextReconcileWait(listFailed bool) time.Duration {
	wait := r.opts.RetryInterval
	if listFailed {
		if wait < 10*time.Millisecond {
			return 10 * time.Millisecond
		}
		return wait
	}
	now := time.Now()
	r.mu.Lock()
	for id, st := range r.backoff {
		if _, busy := r.inFlightCallback[id]; busy {
			continue
		}
		if _, pending := r.pendingReports[id]; pending {
			continue
		}
		rem := st.nextAttempt.Sub(now)
		if rem <= 0 {
			wait = 10 * time.Millisecond
			break
		}
		if rem < wait {
			wait = rem
		}
	}
	r.mu.Unlock()
	if wait < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	return wait
}

func (r *Receiver) reconcileLoop(ctx context.Context, connectedOnce <-chan struct{}, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) error {
	select {
	case <-ctx.Done():
		return nil
	case <-connectedOnce:
	}
	if ctx.Err() != nil {
		return nil
	}
	listFailed, err := r.reconcile(ctx, cancel, fatalMu, fatalErr)
	if err != nil {
		return err
	}
	for {
		timer := time.NewTimer(r.nextReconcileWait(listFailed))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-r.timerResetCh:
			timer.Stop()
			continue
		case <-r.reconcileCh:
			timer.Stop()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		listFailed, err = r.reconcile(ctx, cancel, fatalMu, fatalErr)
		if err != nil {
			return err
		}
	}
}

func (r *Receiver) reconcile(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) (bool, error) {
	if err := r.retryPendingReports(ctx, cancel, fatalMu, fatalErr); err != nil {
		return false, err
	}
	listFailed, err := r.dispatchPendingCallbacks(ctx, cancel, fatalMu, fatalErr)
	if err != nil {
		return listFailed, err
	}
	if err := r.surfaceRecoveryCallbacks(ctx, cancel, fatalMu, fatalErr); err != nil {
		return listFailed, err
	}
	return listFailed, nil
}

func (r *Receiver) retryPendingReports(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) error {
	r.mu.Lock()
	reports := make([]pendingAttemptReport, 0, len(r.pendingReports))
	for _, rep := range r.pendingReports {
		reports = append(reports, rep)
	}
	r.mu.Unlock()

	for _, rep := range reports {
		if ctx.Err() != nil {
			return nil
		}
		recorded, err := r.client.RecordAttempt(ctx, rep.Callback.ID, rep.AttemptID, rep.RecordKey, rep.Result.AttemptInput())
		if err != nil {
			if IsUnauthorized(err) || IsResetRequired(err) {
				return wrapResetRequired(err)
			}
			if IsConflict(err) || IsNotFound(err) {
				r.mu.Lock()
				delete(r.pendingReports, rep.Callback.ID)
				r.mu.Unlock()
			}
			continue
		}
		r.mu.Lock()
		delete(r.pendingReports, rep.Callback.ID)
		r.mu.Unlock()
		r.handleRecordedOutcome(cancel, fatalMu, fatalErr, recorded, rep.Result)
	}
	return nil
}

func (r *Receiver) pruneStaleBackoff(pendingIDs map[string]struct{}, pruneEpoch, pruneBlockEpoch uint64) {
	r.mu.Lock()
	for id, st := range r.backoff {
		if st.epoch > pruneEpoch {
			continue
		}
		if _, ok := pendingIDs[id]; ok {
			continue
		}
		if _, busy := r.inFlightCallback[id]; busy {
			continue
		}
		if _, reporting := r.pendingReports[id]; reporting {
			continue
		}
		delete(r.backoff, id)
	}
	for id, st := range r.convBlocks {
		if st.epoch > pruneBlockEpoch {
			continue
		}
		if _, ok := pendingIDs[id]; ok {
			continue
		}
		if _, busy := r.inFlightCallback[id]; busy {
			continue
		}
		if _, reporting := r.pendingReports[id]; reporting {
			continue
		}
		delete(r.convBlocks, id)
	}
	r.mu.Unlock()
}

func (r *Receiver) dispatchPendingCallbacks(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) (bool, error) {
	r.mu.Lock()
	pruneEpoch := r.backoffEpoch
	pruneBlockEpoch := r.convBlockEpoch
	r.mu.Unlock()

	items, instanceID, err := r.client.ListAllCallbacks(ctx, store.CallbackQuery{
		RequestID:  r.opts.RequestID,
		State:      domain.CallbackStatePending,
		ActiveOnly: true,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapResetRequired(err)
		}
		if ctx.Err() == nil {
			r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
				Type:      "reconcile_error",
				RequestID: r.opts.RequestID,
				Message:   "pending callback listing failed; will retry",
			})
		}
		return true, nil
	}
	if err := r.verifyInstanceID(instanceID); err != nil {
		return false, err
	}

	pendingIDs := make(map[string]struct{}, len(items))
	for _, cb := range items {
		if cb.Client == r.clientName {
			pendingIDs[cb.ID] = struct{}{}
		}
	}
	r.mu.Lock()
	for id, claim := range r.pendingClaims {
		if _, listed := pendingIDs[id]; !listed {
			items = append(items, claim.cb)
			pendingIDs[id] = struct{}{}
		}
	}
	r.mu.Unlock()
	r.pruneStaleBackoff(pendingIDs, pruneEpoch, pruneBlockEpoch)

	now := time.Now()
	for _, cb := range items {
		if ctx.Err() != nil {
			return false, nil
		}
		if _, eligible := pendingIDs[cb.ID]; !eligible {
			continue
		}
		if !r.tryReserveCallback(cb, now) {
			continue
		}
		r.wg.Add(1)
		go r.runWorker(ctx, cancel, fatalMu, fatalErr, cb)
	}
	return false, nil
}

func callbackConvKey(client, convID string) string {
	return client + "\x00" + convID
}

func (r *Receiver) tryReserveCallback(cb domain.RequestCallback, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, busy := r.inFlightCallback[cb.ID]; busy {
		return false
	}
	if _, pending := r.pendingReports[cb.ID]; pending {
		return false
	}
	if st, ok := r.backoff[cb.ID]; ok && now.Before(st.nextAttempt) {
		return false
	}
	convKey := callbackConvKey(cb.Client, cb.ConversationID)
	if _, convBusy := r.inFlightConv[convKey]; convBusy {
		return false
	}
	r.inFlightCallback[cb.ID] = struct{}{}
	r.inFlightConv[convKey] = struct{}{}
	return true
}

func (r *Receiver) releaseCallback(cbID, client, convID, attemptID string) {
	r.mu.Lock()
	delete(r.inFlightCallback, cbID)
	delete(r.inFlightConv, callbackConvKey(client, convID))
	if attemptID != "" {
		delete(r.inFlightAttempt, attemptID)
	}
	r.mu.Unlock()
	r.notifyTimerReset()
}

func (r *Receiver) runWorker(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, cb domain.RequestCallback) {
	attemptID := ""
	defer func() {
		r.releaseCallback(cb.ID, cb.Client, cb.ConversationID, attemptID)
		r.wg.Done()
	}()
	r.deliverOne(ctx, cancel, fatalMu, fatalErr, cb, &attemptID)
}

func (r *Receiver) deliverOne(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, cb domain.RequestCallback, attemptID *string) {
	claim, ok, err := r.prepareClaim(ctx, cb)
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if ctx.Err() == nil {
			r.bumpBackoff(cb.ID)
		}
		return
	}
	if !ok || ctx.Err() != nil {
		if !ok && ctx.Err() == nil {
			r.bumpBackoff(cb.ID)
		}
		return
	}

	claimed, err := r.client.ClaimCallback(ctx, cb.ID, claim.key, store.ClaimCallbackInput{
		ExpectedVersion: claim.cb.Version,
		BindingID:       claim.cb.BindingID,
		ConversationID:  claim.cb.ConversationID,
		ReceiverID:      r.opts.ReceiverID,
	})
	r.mu.Lock()
	if IsTransient(err) {
		r.pendingClaims[cb.ID] = claim
	} else {
		delete(r.pendingClaims, cb.ID)
	}
	r.mu.Unlock()
	if err != nil {
		r.handleClaimError(ctx, cancel, fatalMu, fatalErr, cb, err)
		return
	}
	r.clearConvBlock(cb.ID)

	r.mu.Lock()
	*attemptID = claimed.Attempt.ID
	r.inFlightAttempt[claimed.Attempt.ID] = struct{}{}
	r.mu.Unlock()

	fresh, stale, err := r.verifyPreExecFreshness(ctx, claimed)
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if stale {
			r.closeStaleClaimedAttempt(ctx, cancel, fatalMu, fatalErr, claimed)
			return
		}
		r.closeTransientUnstartedAttempt(ctx, cancel, fatalMu, fatalErr, claimed)
		return
	}
	if !fresh {
		return
	}

	r.dispatchClaimedWithGuard(ctx, cancel, fatalMu, fatalErr, claimed, claim.payload)
}

var errDispatchPreSendAborted = errors.New("callback attempt is no longer active before send")

func (r *Receiver) dispatchClaimedWithGuard(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.CallbackClaimResult, payload string) {
	var (
		preSendCalled bool
		preSendFresh  bool
		preSendStale  bool
		preSendErr    error
	)
	beforeSend := func(guardCtx context.Context) error {
		preSendCalled = true
		if ctx.Err() != nil {
			preSendErr = ctx.Err()
			return preSendErr
		}
		preSendFresh, preSendStale, preSendErr = r.verifyPreExecFreshness(guardCtx, claimed)
		if preSendErr != nil {
			return preSendErr
		}
		if !preSendFresh {
			return errDispatchPreSendAborted
		}
		return nil
	}

	dispatchRes := r.adapter.Dispatch(ctx, claimed.Callback.ConversationID, payload, beforeSend)
	if preSendCalled && !preSendFresh {
		r.handlePreSendAbort(ctx, cancel, fatalMu, fatalErr, claimed, preSendStale, preSendErr)
		return
	}
	r.recordAttemptOutcome(ctx, cancel, fatalMu, fatalErr, claimed, dispatchRes)
}

func (r *Receiver) handlePreSendAbort(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.CallbackClaimResult, stale bool, err error) {
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if stale {
			r.closeStaleClaimedAttempt(ctx, cancel, fatalMu, fatalErr, claimed)
			return
		}
		r.closeTransientUnstartedAttempt(ctx, cancel, fatalMu, fatalErr, claimed)
		return
	}
	// Attempt is no longer dispatching or no longer owned by claimed.Attempt.ID
	// (e.g., daemon restarted into unknown/daemon_restart or owner fenced it).
	// External send was aborted before launch; do not overwrite daemon state or retry.
	r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
		Type:           "dispatch_aborted",
		CallbackID:     claimed.Callback.ID,
		AttemptID:      claimed.Attempt.ID,
		AttemptNumber:  claimed.Attempt.AttemptNumber,
		RequestID:      claimed.Callback.RequestID,
		ProjectID:      claimed.Callback.ProjectID,
		BindingID:      claimed.Callback.BindingID,
		Client:         claimed.Callback.Client,
		ConversationID: claimed.Callback.ConversationID,
		Kind:           claimed.Callback.Kind,
		State:          claimed.Callback.State,
		Message:        "aborted callback launch before send because attempt is no longer active",
	})
}

func (r *Receiver) prepareClaim(ctx context.Context, cb domain.RequestCallback) (pendingClaim, bool, error) {
	r.mu.Lock()
	claim, retry := r.pendingClaims[cb.ID]
	r.mu.Unlock()
	if retry {
		return claim, true, nil
	}
	payload, ok, err := r.prepareCallbackPayload(ctx, cb)
	return pendingClaim{cb: cb, key: uuid.NewV4().String(), payload: payload}, ok, err
}

func (r *Receiver) prepareCallbackPayload(ctx context.Context, cb domain.RequestCallback) (string, bool, error) {
	if cb.Client != r.clientName || !r.clients.IsCanonicalConversationID(cb.Client, cb.ConversationID) {
		return "", false, nil
	}
	b, err := r.client.GetBinding(ctx, cb.RequestID)
	if err != nil {
		if IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if b.Status != domain.CallbackBindingActive || b.ID != cb.BindingID || b.Client != r.clientName || b.ConversationID != cb.ConversationID || !r.clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return "", false, nil
	}
	if cb.Kind == domain.CallbackKindDecisionRequested {
		dec, found, err := r.client.FindDecision(ctx, cb.RequestID, cb.DecisionID)
		if err != nil {
			return "", false, err
		}
		if !found || dec.Choice != "" {
			return "", false, nil
		}
	}
	payload, err := FormatCallbackPayload(cb)
	return payload, err == nil, err
}

func (r *Receiver) verifyPreExecFreshness(ctx context.Context, claimed domain.CallbackClaimResult) (fresh bool, stale bool, err error) {
	cur, _, err := r.client.GetCallbackState(ctx, claimed.Callback.ID)
	if err != nil {
		return false, false, err
	}
	if cur.State != domain.CallbackStateDispatching || cur.ActiveAttemptID != claimed.Attempt.ID {
		return false, false, nil
	}
	if cur.SupersededAt != nil || cur.Client != r.clientName || !r.clients.IsCanonicalConversationID(cur.Client, cur.ConversationID) {
		return false, true, errors.New("callback superseded or unsupported before dispatch")
	}
	b, err := r.client.GetBinding(ctx, cur.RequestID)
	if err != nil {
		if IsNotFound(err) {
			return false, true, err
		}
		return false, false, err
	}
	if b.Status != domain.CallbackBindingActive || b.ID != cur.BindingID || b.Client != cur.Client || b.ConversationID != cur.ConversationID || !r.clients.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return false, true, errors.New("binding changed before dispatch")
	}
	if cur.Kind == domain.CallbackKindDecisionRequested {
		dec, found, err := r.client.FindDecision(ctx, cur.RequestID, cur.DecisionID)
		if err != nil {
			return false, false, err
		}
		if !found || dec.Choice != "" {
			return false, true, errors.New("decision answered before dispatch")
		}
	}
	return true, false, nil
}

func (r *Receiver) closeStaleClaimedAttempt(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.CallbackClaimResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	key := uuid.NewV4().String()
	res := DispatchResult{
		Outcome:       domain.CallbackAttemptRetryableFailure,
		FailureReason: domain.CallbackFailureTemporaryError,
	}
	recorded, err := r.client.RecordAttempt(reportCtx, claimed.Callback.ID, claimed.Attempt.ID, key, res.AttemptInput())
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if !IsConflict(err) && !IsNotFound(err) {
			r.savePendingReport(claimed.Callback, claimed.Attempt.ID, key, res)
		}
		return
	}
	r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
		Type:           "superseded_stale",
		CallbackID:     recorded.Callback.ID,
		AttemptID:      recorded.Attempt.ID,
		AttemptNumber:  recorded.Attempt.AttemptNumber,
		RequestID:      recorded.Callback.RequestID,
		ProjectID:      recorded.Callback.ProjectID,
		BindingID:      recorded.Callback.BindingID,
		Client:         recorded.Callback.Client,
		ConversationID: recorded.Callback.ConversationID,
		Kind:           recorded.Callback.Kind,
		State:          recorded.Callback.State,
		Message:        "skipped callback dispatch because source or binding changed before launch",
	})
}

func (r *Receiver) closeTransientUnstartedAttempt(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.CallbackClaimResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	key := uuid.NewV4().String()
	res := DispatchResult{
		Outcome:       domain.CallbackAttemptRetryableFailure,
		FailureReason: domain.CallbackFailureTemporaryError,
	}
	if _, err := r.client.RecordAttempt(reportCtx, claimed.Callback.ID, claimed.Attempt.ID, key, res.AttemptInput()); err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if !IsConflict(err) && !IsNotFound(err) {
			r.savePendingReport(claimed.Callback, claimed.Attempt.ID, key, res)
		}
	}
	r.bumpBackoff(claimed.Callback.ID)
}

func (r *Receiver) recordAttemptOutcome(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.CallbackClaimResult, res DispatchResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	recordKey := uuid.NewV4().String()
	recorded, err := r.client.RecordAttempt(reportCtx, claimed.Callback.ID, claimed.Attempt.ID, recordKey, res.AttemptInput())
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if IsConflict(err) || IsNotFound(err) {
			return
		}
		r.savePendingReport(claimed.Callback, claimed.Attempt.ID, recordKey, res)
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "record_retry",
			CallbackID:     claimed.Callback.ID,
			AttemptID:      claimed.Attempt.ID,
			AttemptNumber:  claimed.Attempt.AttemptNumber,
			RequestID:      claimed.Callback.RequestID,
			ProjectID:      claimed.Callback.ProjectID,
			BindingID:      claimed.Callback.BindingID,
			Client:         claimed.Callback.Client,
			ConversationID: claimed.Callback.ConversationID,
			Kind:           claimed.Callback.Kind,
			State:          claimed.Callback.State,
			FailureReason:  res.FailureReason,
			UnknownReason:  res.UnknownReason,
			Recovery:       BuildRecoveryGuideWithRegistry(r.clients, claimed.Callback),
			Message:        "callback dispatch finished but recording attempt outcome failed transiently; retrying only attempt report with same idempotency key",
		})
		return
	}
	r.handleRecordedOutcome(cancel, fatalMu, fatalErr, recorded, res)
}

func (r *Receiver) savePendingReport(cb domain.RequestCallback, attemptID, key string, res DispatchResult) {
	r.mu.Lock()
	r.pendingReports[cb.ID] = pendingAttemptReport{
		Callback:  cb,
		AttemptID: attemptID,
		RecordKey: key,
		Result:    res,
	}
	r.mu.Unlock()
}

func (r *Receiver) handleRecordedOutcome(cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, recorded domain.CallbackClaimResult, res DispatchResult) {
	cb := recorded.Callback
	switch res.Outcome {
	case domain.CallbackAttemptAccepted:
		r.clearBackoff(cb.ID)
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "accepted",
			CallbackID:     cb.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      cb.RequestID,
			ProjectID:      cb.ProjectID,
			BindingID:      cb.BindingID,
			Client:         cb.Client,
			ConversationID: cb.ConversationID,
			Kind:           cb.Kind,
			State:          cb.State,
			ClientRef:      cb.ClientRef,
			Message:        "callback accepted by client (accepted does not prove initiator processing or reply; explicit ack and confirm-reply required)",
		})
	case domain.CallbackAttemptUnsupportedClient:
		r.bumpBackoff(cb.ID)
		r.emitUnsupportedOnce(cancel, fatalMu, fatalErr, cb, recorded.Attempt, res.Diagnostic)
	case domain.CallbackAttemptRetryableFailure:
		if cb.State == domain.CallbackStatePending {
			r.bumpBackoff(cb.ID)
		} else {
			r.clearBackoff(cb.ID)
		}
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "retryable_failure",
			CallbackID:     cb.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      cb.RequestID,
			ProjectID:      cb.ProjectID,
			BindingID:      cb.BindingID,
			Client:         cb.Client,
			ConversationID: cb.ConversationID,
			Kind:           cb.Kind,
			State:          cb.State,
			FailureReason:  res.FailureReason,
			Message:        "callback dispatch deferred before turn start; scheduled retry with backoff",
		})
	case domain.CallbackAttemptUnknown:
		r.clearBackoff(cb.ID)
		r.mu.Lock()
		r.recoveryEpoch++
		r.surfacedRecovery[cb.ID] = surfacedRecoveryEntry{
			sig:   callbackRecoverySignature(cb),
			epoch: r.recoveryEpoch,
		}
		r.mu.Unlock()
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "unknown",
			CallbackID:     cb.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      cb.RequestID,
			ProjectID:      cb.ProjectID,
			BindingID:      cb.BindingID,
			Client:         cb.Client,
			ConversationID: cb.ConversationID,
			Kind:           cb.Kind,
			State:          cb.State,
			UnknownReason:  cb.UnknownReason,
			Recovery:       BuildRecoveryGuideWithRegistry(r.clients, cb),
			Message:        "callback dispatch outcome unknown; automatic retry halted to prevent duplicate replies",
		})
	}
}

func (r *Receiver) emitUnsupportedOnce(cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, cb domain.RequestCallback, attempt domain.CallbackAttempt, diag string) {
	r.mu.Lock()
	_, seen := r.surfacedUnsupported[cb.ID]
	r.surfacedUnsupported[cb.ID] = struct{}{}
	r.mu.Unlock()
	if seen {
		return
	}
	if diag == "" {
		diag = "client endpoint does not support required callback RPC method"
	}
	r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
		Type:           "client_unsupported",
		CallbackID:     cb.ID,
		AttemptID:      attempt.ID,
		AttemptNumber:  attempt.AttemptNumber,
		RequestID:      cb.RequestID,
		ProjectID:      cb.ProjectID,
		BindingID:      cb.BindingID,
		Client:         cb.Client,
		ConversationID: cb.ConversationID,
		Kind:           cb.Kind,
		State:          cb.State,
		FailureReason:  domain.CallbackFailureUnsupportedClient,
		Message:        diag,
	})
}

func (r *Receiver) handleClaimError(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, cb domain.RequestCallback, err error) {
	if IsUnauthorized(err) || IsResetRequired(err) {
		recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
		return
	}
	if ctx.Err() != nil {
		return
	}
	r.bumpBackoff(cb.ID)
	if blockingID, blocked := ConversationBlockingCallbackID(err); blocked {
		if r.recordConvBlock(cb.ID, blockingID) {
			r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
				Type:               "conversation_blocked",
				CallbackID:         cb.ID,
				BlockingCallbackID: blockingID,
				RequestID:          cb.RequestID,
				ProjectID:          cb.ProjectID,
				BindingID:          cb.BindingID,
				Client:             cb.Client,
				ConversationID:     cb.ConversationID,
				Kind:               cb.Kind,
				State:              cb.State,
				Recovery:           BuildConversationBlockedRecoveryWithRegistry(r.clients, cb, blockingID),
				Message:            fmt.Sprintf("target conversation reservation is held by callback %s; inspect with artelctl callbacks show --callback %s", blockingID, blockingID),
			})
		}
		return
	}
	if IsConflict(err) {
		r.clearConvBlock(cb.ID)
		return
	}
	if IsTransient(err) {
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "claim_error",
			CallbackID:     cb.ID,
			RequestID:      cb.RequestID,
			Client:         cb.Client,
			ConversationID: cb.ConversationID,
			Message:        "claim outcome unknown or API unavailable; waiting for reconcile without invoking client adapter",
		})
	}
}

func (r *Receiver) recordConvBlock(cbID, blockingID string) bool {
	if blockingID == "" || blockingID == cbID {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.convBlockEpoch++
	st := r.convBlocks[cbID]
	if st.blockingID != blockingID {
		r.convBlocks[cbID] = convBlockState{blockingID: blockingID, hits: 1, epoch: r.convBlockEpoch}
		return false
	}
	st.hits++
	st.epoch = r.convBlockEpoch
	shouldEmit := !st.reported && st.hits >= persistentConvBlockThreshold
	if shouldEmit {
		st.reported = true
	}
	r.convBlocks[cbID] = st
	return shouldEmit
}

func (r *Receiver) clearConvBlock(cbID string) {
	r.mu.Lock()
	delete(r.convBlocks, cbID)
	r.mu.Unlock()
}

func (r *Receiver) surfaceRecoveryCallbacks(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) error {
	r.mu.Lock()
	pruneEpoch := r.recoveryEpoch
	r.mu.Unlock()

	unknownItems, unkInst, err := r.client.ListAllCallbacks(ctx, store.CallbackQuery{
		RequestID: r.opts.RequestID,
		State:     domain.CallbackStateUnknown,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return wrapResetRequired(err)
		}
		return nil
	}
	if err := r.verifyInstanceID(unkInst); err != nil {
		return err
	}
	dispItems, dispInst, err := r.client.ListAllCallbacks(ctx, store.CallbackQuery{
		RequestID: r.opts.RequestID,
		State:     domain.CallbackStateDispatching,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return wrapResetRequired(err)
		}
		return nil
	}
	if err := r.verifyInstanceID(dispInst); err != nil {
		return err
	}

	all := make([]domain.RequestCallback, 0, len(unknownItems)+len(dispItems))
	all = append(all, unknownItems...)
	all = append(all, dispItems...)
	seenActive := make(map[string]struct{})
	for _, cb := range all {
		if cb.State == domain.CallbackStateDispatching && r.isOwnLiveAttempt(cb) {
			continue
		}
		seenActive[cb.ID] = struct{}{}
		if !r.shouldSurfaceRecovery(cb, pruneEpoch) {
			continue
		}
		msg := "callback outcome is unknown; automatic retry halted — inspect conversation before resolving"
		if cb.State == domain.CallbackStateDispatching {
			msg = "callback has an active dispatching attempt owned by another process or previous run; confirm prior receiver stopped before fencing"
		}
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "recovery_required",
			CallbackID:     cb.ID,
			AttemptID:      cb.ActiveAttemptID,
			AttemptNumber:  cb.AttemptCount,
			RequestID:      cb.RequestID,
			ProjectID:      cb.ProjectID,
			BindingID:      cb.BindingID,
			Client:         cb.Client,
			ConversationID: cb.ConversationID,
			Kind:           cb.Kind,
			State:          cb.State,
			UnknownReason:  cb.UnknownReason,
			Recovery:       BuildRecoveryGuideWithRegistry(r.clients, cb),
			Message:        msg,
		})
	}
	r.mu.Lock()
	for id, entry := range r.surfacedRecovery {
		if entry.epoch > pruneEpoch {
			continue
		}
		if _, ok := seenActive[id]; !ok {
			delete(r.surfacedRecovery, id)
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *Receiver) shouldSurfaceRecovery(cb domain.RequestCallback, pruneEpoch uint64) bool {
	sig := callbackRecoverySignature(cb)
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, ok := r.surfacedRecovery[cb.ID]; ok && (prev.epoch > pruneEpoch || prev.sig == sig) {
		return false
	}
	r.recoveryEpoch++
	r.surfacedRecovery[cb.ID] = surfacedRecoveryEntry{sig: sig, epoch: r.recoveryEpoch}
	return true
}

func (r *Receiver) isOwnLiveAttempt(cb domain.RequestCallback) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.inFlightCallback[cb.ID]; ok {
		return true
	}
	if _, ok := r.pendingClaims[cb.ID]; ok {
		return true
	}
	if cb.ActiveAttemptID != "" {
		if _, ok := r.inFlightAttempt[cb.ActiveAttemptID]; ok {
			return true
		}
	}
	_, ok := r.pendingReports[cb.ID]
	return ok
}

func callbackRecoverySignature(cb domain.RequestCallback) string {
	return fmt.Sprintf("%s:%d:%s:%t", cb.State, cb.Version, cb.UnknownReason, cb.SupersededAt != nil)
}

func (r *Receiver) bumpBackoff(cbID string) {
	r.mu.Lock()
	r.backoffEpoch++
	st := r.backoff[cbID]
	st.failures++
	delay := r.opts.BackoffMin
	for i := 1; i < st.failures && delay < r.opts.BackoffMax; i++ {
		delay *= 2
	}
	if delay > r.opts.BackoffMax {
		delay = r.opts.BackoffMax
	}
	st.nextAttempt = time.Now().Add(delay)
	st.epoch = r.backoffEpoch
	r.backoff[cbID] = st
	r.mu.Unlock()
	r.notifyTimerReset()
}

func (r *Receiver) clearBackoff(cbID string) {
	r.mu.Lock()
	delete(r.backoff, cbID)
	r.mu.Unlock()
}
