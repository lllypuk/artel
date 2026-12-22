package notifications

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
	defaultRetryInterval            = 5 * time.Second
	defaultBackoffMin               = 1 * time.Second
	defaultBackoffMax               = 30 * time.Second
	defaultMaxConcurrent            = 4
	recordShutdownTimeout           = 3 * time.Second
	persistentSessionBlockThreshold = 2
)

// ReceiverOptions configures SSE subscription, reconciliation, concurrency (up to
// MaxConcurrent, default 4, workers across distinct sessions per process), and
// callback reporting for a long-lived notification receiver.
type ReceiverOptions struct {
	Client        string
	RequestID     string
	ProjectID     string
	CursorFile    string
	ReceiverID    string
	RetryInterval time.Duration
	BackoffMin    time.Duration
	BackoffMax    time.Duration
	MaxConcurrent int
	IdleTimeout   time.Duration
	OnConnect     func(instanceID string)
	OnEvent       func(ReceiverEvent) error
}

// ReceiverEvent is a privacy-safe NDJSON status/recovery record emitted by Receiver.
type ReceiverEvent struct {
	Timestamp              string         `json:"timestamp"`
	Type                   string         `json:"type"`
	InstanceID             string         `json:"instance_id,omitempty"`
	NotificationID         string         `json:"notification_id,omitempty"`
	BlockingNotificationID string         `json:"blocking_notification_id,omitempty"`
	AttemptID              string         `json:"attempt_id,omitempty"`
	AttemptNumber          int            `json:"attempt_number,omitempty"`
	RequestID              string         `json:"request_id,omitempty"`
	ProjectID              string         `json:"project_id,omitempty"`
	BindingID              string         `json:"binding_id,omitempty"`
	Client                 string         `json:"client,omitempty"`
	SessionID              string         `json:"session_id,omitempty"`
	Kind                   string         `json:"kind,omitempty"`
	State                  string         `json:"state,omitempty"`
	FailureReason          string         `json:"failure_reason,omitempty"`
	UnknownReason          string         `json:"unknown_reason,omitempty"`
	Recovery               *RecoveryGuide `json:"recovery,omitempty"`
	Message                string         `json:"message,omitempty"`
}

type backoffState struct {
	failures    int
	nextAttempt time.Time
	epoch       uint64
	sessionID   string
}

type pendingClaim struct {
	notif  domain.RequestNotification
	key    string
	signal string
}

type pendingAttemptReport struct {
	Notif     domain.RequestNotification
	AttemptID string
	RecordKey string
	Result    SendResult
}

type surfacedRecoveryEntry struct {
	sig   string
	epoch uint64
}

type sessionBlockState struct {
	blockingID string
	hits       int
	reported   bool
	epoch      uint64
}

// Receiver listens to /acp/v1/stream and reconciles durable /acp/v1/notifications
// without polling request status, never blocking healthy sessions behind unavailable
// ones. Per-session serialization is enforced both in-process and globally in arteld
// on claim (HTTP 409 returns without mutating pending state and backs off cleanly,
// including reservations held by delivering and unresolved unknown/daemon_restart).
type Receiver struct {
	client      *Client
	eventClient *requestevents.Client
	sender      Sender
	clientName  string
	opts        ReceiverOptions

	emitMu              sync.Mutex
	mu                  sync.Mutex
	inFlightNotif       map[string]struct{}
	inFlightAttempt     map[string]struct{}
	inFlightSession     map[string]struct{}
	backoff             map[string]backoffState
	pendingClaims       map[string]pendingClaim
	pendingReports      map[string]pendingAttemptReport
	surfacedRecovery    map[string]surfacedRecoveryEntry
	surfacedUnsupported map[string]uint64
	sessionBlocks       map[string]sessionBlockState
	boundInstanceID     string
	backoffEpoch        uint64
	recoveryEpoch       uint64
	unsupportedEpoch    uint64
	sessionBlockEpoch   uint64
	deferredCapacity    bool
	deferredSessions    map[string]bool
	activeSlots         int

	reconcileCh  chan struct{}
	timerResetCh chan struct{}
	wg           sync.WaitGroup
}

// NewReceiver constructs a Receiver after validating client adapter, filter, and callback options.
func NewReceiver(client *Client, eventClient *requestevents.Client, sender Sender, opts ReceiverOptions) (*Receiver, error) {
	if client == nil || eventClient == nil || sender == nil {
		return nil, validationError{"client, event client, and sender required"}
	}
	senderClient := sender.Client()
	if !domain.ValidNotificationClient(senderClient) {
		return nil, validationError{"unsupported notification sender client"}
	}
	if opts.Client != "" && opts.Client != senderClient {
		return nil, validationError{"receiver client does not match sender adapter"}
	}
	opts.Client = senderClient
	if opts.OnEvent == nil {
		return nil, validationError{"OnEvent callback required"}
	}
	if opts.RequestID != "" && !isCanonicalUUID(opts.RequestID) {
		return nil, validationError{"canonical request UUID required"}
	}
	if opts.ProjectID != "" && !isCanonicalUUID(opts.ProjectID) {
		return nil, validationError{"canonical project UUID required"}
	}
	if !domain.ValidReceiverID(opts.ReceiverID) {
		return nil, validationError{"invalid receiver_id"}
	}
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
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = defaultMaxConcurrent
	}
	return &Receiver{
		client:              client,
		eventClient:         eventClient,
		sender:              sender,
		clientName:          senderClient,
		opts:                opts,
		inFlightNotif:       make(map[string]struct{}),
		inFlightAttempt:     make(map[string]struct{}),
		inFlightSession:     make(map[string]struct{}),
		backoff:             make(map[string]backoffState),
		pendingClaims:       make(map[string]pendingClaim),
		pendingReports:      make(map[string]pendingAttemptReport),
		surfacedRecovery:    make(map[string]surfacedRecoveryEntry),
		surfacedUnsupported: make(map[string]uint64),
		sessionBlocks:       make(map[string]sessionBlockState),
		deferredSessions:    make(map[string]bool),
		reconcileCh:         make(chan struct{}, 1),
		timerResetCh:        make(chan struct{}, 1),
	}, nil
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
		errMu.Lock()
		if *fatalErr == nil {
			*fatalErr = err
		}
		errMu.Unlock()
		cancel()
	}
}

// Run subscribes to SSE lifecycle events and reconciles pending and recovery-needed
// notifications until ctx is cancelled or a fatal API/output error occurs.
func (r *Receiver) Run(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var fatalMu sync.Mutex
	var fatalErr error
	setFatal := func(err error) {
		if err == nil {
			return
		}
		fatalMu.Lock()
		if fatalErr == nil {
			fatalErr = err
		}
		fatalMu.Unlock()
		cancel()
	}

	connectedOnce := make(chan struct{})
	var connectOnce sync.Once

	watchDone := make(chan error, 1)
	go func() {
		err := r.eventClient.Watch(runCtx, requestevents.WatchOptions{
			RequestID:   r.opts.RequestID,
			ProjectID:   r.opts.ProjectID,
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
				switch ev.Kind {
				case domain.RequestEventDecisionRequested,
					domain.RequestEventDecisionAnswered,
					domain.RequestEventWorkBlocked,
					domain.RequestEventRequestCompleted:
					r.triggerReconcile()
				}
				return nil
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
	if r.activeSlots < r.opts.MaxConcurrent {
		for id, st := range r.backoff {
			if r.backoffEntryBlockedLocked(id, st) {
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
	}
	r.mu.Unlock()
	if wait < 10*time.Millisecond {
		return 10 * time.Millisecond
	}
	return wait
}

func (r *Receiver) backoffEntryBlockedLocked(id string, st backoffState) bool {
	if _, busy := r.inFlightNotif[id]; busy {
		return true
	}
	if _, pending := r.pendingReports[id]; pending {
		return true
	}
	if st.sessionID != "" {
		if _, sessBusy := r.inFlightSession[st.sessionID]; sessBusy {
			return true
		}
	}
	return false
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
	listFailed, err := r.dispatchPendingNotifications(ctx, cancel, fatalMu, fatalErr)
	if err != nil {
		return listFailed, err
	}
	if err := r.surfaceRecoveryNotifications(ctx, cancel, fatalMu, fatalErr); err != nil {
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
		recorded, err := r.client.RecordAttempt(ctx, rep.Notif.ID, rep.AttemptID, rep.RecordKey, rep.Result.AttemptInput())
		if err != nil {
			if IsUnauthorized(err) || IsResetRequired(err) {
				return wrapResetRequired(err)
			}
			if IsConflict(err) || IsNotFound(err) {
				r.mu.Lock()
				delete(r.pendingReports, rep.Notif.ID)
				r.mu.Unlock()
			}
			continue
		}
		r.mu.Lock()
		delete(r.pendingReports, rep.Notif.ID)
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
		if _, stillPending := pendingIDs[id]; stillPending {
			continue
		}
		if _, busy := r.inFlightNotif[id]; busy {
			continue
		}
		if _, reporting := r.pendingReports[id]; reporting {
			continue
		}
		delete(r.backoff, id)
	}
	for id, st := range r.sessionBlocks {
		if st.epoch > pruneBlockEpoch {
			continue
		}
		if _, stillPending := pendingIDs[id]; stillPending {
			continue
		}
		if _, busy := r.inFlightNotif[id]; busy {
			continue
		}
		if _, reporting := r.pendingReports[id]; reporting {
			continue
		}
		delete(r.sessionBlocks, id)
	}
	r.deferredCapacity = false
	clear(r.deferredSessions)
	r.mu.Unlock()
}

func (r *Receiver) dispatchPendingNotifications(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) (bool, error) {
	r.mu.Lock()
	pruneEpoch := r.backoffEpoch
	pruneBlockEpoch := r.sessionBlockEpoch
	pruneUnsupportedEpoch := r.unsupportedEpoch
	r.mu.Unlock()

	items, instanceID, err := r.client.ListAllNotifications(ctx, store.NotificationQuery{
		RequestID:  r.opts.RequestID,
		ProjectID:  r.opts.ProjectID,
		State:      domain.NotificationStatePending,
		ActiveOnly: true,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapResetRequired(err)
		}
		if ctx.Err() == nil {
			r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
				Type:    "reconcile_error",
				Message: "pending notification listing failed; will retry",
			})
		}
		return true, nil
	}
	if err := r.verifyInstanceID(instanceID); err != nil {
		return false, err
	}

	pendingIDs := make(map[string]struct{}, len(items))
	unsupported := make([]domain.RequestNotification, 0)
	unsupportedIDs := make(map[string]struct{})
	for _, n := range items {
		if n.DeliveryMode != domain.NotificationModeNotifyOnly {
			continue
		}
		if n.Client == r.clientName {
			pendingIDs[n.ID] = struct{}{}
		} else if !domain.ValidNotificationClient(n.Client) {
			unsupported = append(unsupported, n)
			unsupportedIDs[n.ID] = struct{}{}
		}
	}
	// A committed claim is no longer listed as pending. Schedule receipt
	// recovery through the same backoff, capacity and session checks.
	r.mu.Lock()
	for id, claim := range r.pendingClaims {
		if _, listed := pendingIDs[id]; !listed {
			items = append(items, claim.notif)
			pendingIDs[id] = struct{}{}
		}
	}
	r.mu.Unlock()
	r.pruneStaleBackoff(pendingIDs, pruneEpoch, pruneBlockEpoch)
	r.surfaceUnsupportedClients(cancel, fatalMu, fatalErr, unsupported, unsupportedIDs, pruneUnsupportedEpoch)

	now := time.Now()
	for _, n := range items {
		if ctx.Err() != nil {
			return false, nil
		}
		if _, eligible := pendingIDs[n.ID]; !eligible {
			continue
		}
		if !r.tryReserveNotification(n, now) {
			continue
		}
		r.wg.Add(1)
		go r.runWorker(ctx, cancel, fatalMu, fatalErr, n)
	}
	return false, nil
}

func (r *Receiver) surfaceUnsupportedClients(cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, items []domain.RequestNotification, seen map[string]struct{}, pruneEpoch uint64) {
	for _, n := range items {
		r.mu.Lock()
		_, alreadySurfaced := r.surfacedUnsupported[n.ID]
		if !alreadySurfaced {
			r.unsupportedEpoch++
			r.surfacedUnsupported[n.ID] = r.unsupportedEpoch
		}
		r.mu.Unlock()
		if alreadySurfaced {
			continue
		}
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "unsupported_client",
			NotificationID: n.ID,
			RequestID:      n.RequestID,
			ProjectID:      n.ProjectID,
			BindingID:      n.BindingID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Kind:           n.Kind,
			State:          n.State,
			Recovery:       BuildRecoveryGuide(n),
			Message:        "notification targets an unsupported legacy client and was skipped; rebind with artelctl notifications bind --client agterm or unbind",
		})
	}
	r.mu.Lock()
	for id, epoch := range r.surfacedUnsupported {
		if epoch > pruneEpoch {
			continue
		}
		if _, ok := seen[id]; !ok {
			delete(r.surfacedUnsupported, id)
		}
	}
	r.mu.Unlock()
}

func (r *Receiver) tryReserveNotification(n domain.RequestNotification, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, busy := r.inFlightNotif[n.ID]; busy {
		return false
	}
	if _, pending := r.pendingReports[n.ID]; pending {
		return false
	}
	if st, ok := r.backoff[n.ID]; ok && now.Before(st.nextAttempt) {
		return false
	}
	if r.activeSlots >= r.opts.MaxConcurrent {
		r.deferredCapacity = true
		return false
	}
	if _, sessBusy := r.inFlightSession[n.SessionID]; sessBusy {
		r.deferredSessions[n.SessionID] = true
		return false
	}
	r.inFlightNotif[n.ID] = struct{}{}
	r.inFlightSession[n.SessionID] = struct{}{}
	r.activeSlots++
	return true
}

func (r *Receiver) hasDueUnblockedBackoffLocked(releasedSessionID string, wasFull bool) bool {
	if r.activeSlots >= r.opts.MaxConcurrent {
		return false
	}
	now := time.Now()
	for id, st := range r.backoff {
		if r.backoffEntryBlockedLocked(id, st) || now.Before(st.nextAttempt) {
			continue
		}
		if wasFull || st.sessionID == releasedSessionID {
			return true
		}
	}
	return false
}

func (r *Receiver) hasFutureUnblockedBackoffLocked(releasedSessionID string, wasFull bool) bool {
	if r.activeSlots >= r.opts.MaxConcurrent {
		return false
	}
	for id, st := range r.backoff {
		if r.backoffEntryBlockedLocked(id, st) {
			continue
		}
		if wasFull || st.sessionID == "" || st.sessionID == releasedSessionID {
			return true
		}
	}
	return false
}

func (r *Receiver) releaseNotification(notifID, sessionID, attemptID string) {
	r.mu.Lock()
	wasFull := r.activeSlots >= r.opts.MaxConcurrent
	delete(r.inFlightNotif, notifID)
	delete(r.inFlightSession, sessionID)
	if attemptID != "" {
		delete(r.inFlightAttempt, attemptID)
	}
	if r.activeSlots > 0 {
		r.activeSlots--
	}
	shouldTrigger := r.deferredCapacity || r.deferredSessions[sessionID] || r.hasDueUnblockedBackoffLocked(sessionID, wasFull)
	shouldResetTimer := !shouldTrigger && r.hasFutureUnblockedBackoffLocked(sessionID, wasFull)
	r.deferredCapacity = false
	delete(r.deferredSessions, sessionID)
	r.mu.Unlock()
	if shouldTrigger {
		r.triggerReconcile()
	} else if shouldResetTimer {
		r.notifyTimerReset()
	}
}

func (r *Receiver) runWorker(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, n domain.RequestNotification) {
	attemptID := ""
	defer func() {
		r.releaseNotification(n.ID, n.SessionID, attemptID)
		r.wg.Done()
	}()
	r.deliverOne(ctx, cancel, fatalMu, fatalErr, n, &attemptID)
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

func (r *Receiver) deliverOne(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, n domain.RequestNotification, attemptID *string) {
	claim, ok, err := r.prepareClaim(ctx, n)
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if ctx.Err() == nil {
			r.bumpBackoff(n.ID, n.SessionID)
			if !IsTransient(err) {
				r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
					Type:           "prepare_error",
					NotificationID: n.ID,
					RequestID:      n.RequestID,
					ProjectID:      n.ProjectID,
					BindingID:      n.BindingID,
					Client:         n.Client,
					SessionID:      n.SessionID,
					Kind:           n.Kind,
					Message:        "unable to prepare notification signal; backed off without claiming or invoking client adapter",
				})
			}
		}
		return
	}
	if !ok {
		if ctx.Err() == nil {
			r.bumpBackoff(n.ID, n.SessionID)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}

	claimed, err := r.client.ClaimNotification(ctx, n.ID, claim.key, store.ClaimNotificationInput{
		ExpectedVersion: claim.notif.Version,
		BindingID:       claim.notif.BindingID,
		SessionID:       claim.notif.SessionID,
		ReceiverID:      r.opts.ReceiverID,
	})
	// Only the claim is replayable here. Forget its key before invoking the
	// sender, even if recording the subsequent delivery result fails.
	r.mu.Lock()
	if IsTransient(err) {
		r.pendingClaims[n.ID] = claim
	} else {
		delete(r.pendingClaims, n.ID)
	}
	r.mu.Unlock()
	if err != nil {
		r.handleClaimError(ctx, cancel, fatalMu, fatalErr, n, err)
		return
	}
	r.clearSessionBlock(n.ID)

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

	sendRes := r.sender.Send(ctx, claimed.Notification.SessionID, claim.signal)
	r.recordAttemptOutcome(ctx, cancel, fatalMu, fatalErr, claimed, sendRes)
}

func (r *Receiver) recordSessionBlock(notifID, blockingID string) bool {
	if blockingID == "" || blockingID == notifID {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionBlockEpoch++
	st := r.sessionBlocks[notifID]
	if st.blockingID != blockingID {
		r.sessionBlocks[notifID] = sessionBlockState{
			blockingID: blockingID,
			hits:       1,
			reported:   false,
			epoch:      r.sessionBlockEpoch,
		}
		return false
	}
	st.hits++
	st.epoch = r.sessionBlockEpoch
	shouldEmit := !st.reported && st.hits >= persistentSessionBlockThreshold
	if shouldEmit {
		st.reported = true
	}
	r.sessionBlocks[notifID] = st
	return shouldEmit
}

func (r *Receiver) clearSessionBlock(notifID string) {
	r.mu.Lock()
	delete(r.sessionBlocks, notifID)
	r.mu.Unlock()
}

func (r *Receiver) handleClaimError(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, n domain.RequestNotification, err error) {
	if IsUnauthorized(err) || IsResetRequired(err) {
		recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
		return
	}
	if ctx.Err() != nil {
		return
	}
	r.bumpBackoff(n.ID, n.SessionID)
	if blockingID, blocked := SessionBlockingNotificationID(err); blocked {
		if r.recordSessionBlock(n.ID, blockingID) {
			r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
				Type:                   "session_blocked",
				NotificationID:         n.ID,
				BlockingNotificationID: blockingID,
				RequestID:              n.RequestID,
				ProjectID:              n.ProjectID,
				BindingID:              n.BindingID,
				Client:                 n.Client,
				SessionID:              n.SessionID,
				Kind:                   n.Kind,
				State:                  n.State,
				Recovery:               BuildSessionBlockedRecovery(n, blockingID),
				Message:                fmt.Sprintf("target session reservation is held by notification %s; inspect with artelctl notifications show --notification %s (confirm original receiver and notification client child exited before manual recovery)", blockingID, blockingID),
			})
		}
		return
	}
	if IsConflict(err) {
		r.clearSessionBlock(n.ID)
		return
	}
	if IsTransient(err) {
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "claim_error",
			NotificationID: n.ID,
			RequestID:      n.RequestID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Message:        "claim outcome unknown or API unavailable; waiting for reconcile without invoking client adapter",
		})
	}
}

func (r *Receiver) prepareClaim(ctx context.Context, n domain.RequestNotification) (pendingClaim, bool, error) {
	r.mu.Lock()
	claim, retry := r.pendingClaims[n.ID]
	r.mu.Unlock()
	if retry {
		// Recover the receipt even for a superseded question. The freshness
		// check after claim will retire the attempt without sending.
		return claim, true, nil
	}
	signal, ok, err := r.prepareNotificationSignal(ctx, n)
	return pendingClaim{notif: n, key: uuid.NewV4().String(), signal: signal}, ok, err
}

func (r *Receiver) prepareNotificationSignal(ctx context.Context, n domain.RequestNotification) (string, bool, error) {
	if !domain.ValidNotificationClient(n.Client) || n.Client != r.clientName || n.DeliveryMode != domain.NotificationModeNotifyOnly {
		return "", false, nil
	}
	b, err := r.client.GetBinding(ctx, n.RequestID)
	if err != nil {
		if IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}
	if b.Status != domain.NotificationBindingActive || b.ID != n.BindingID || b.Client != r.clientName || b.SessionID != n.SessionID {
		return "", false, nil
	}
	if n.Kind == domain.NotificationKindDecisionRequested {
		dec, found, err := r.client.FindDecision(ctx, n.RequestID, n.DecisionID)
		if err != nil {
			return "", false, err
		}
		if !found || dec.Choice != "" {
			return "", false, nil
		}
	}
	sig, err := FormatNotificationSignal(n)
	return sig, err == nil, err
}

func (r *Receiver) verifyPreExecFreshness(ctx context.Context, claimed domain.NotificationClaimResult) (fresh bool, stale bool, err error) {
	cur, err := r.client.GetNotificationState(ctx, claimed.Notification.ID)
	if err != nil {
		return false, false, err
	}
	if cur.State != domain.NotificationStateDelivering || cur.ActiveAttemptID != claimed.Attempt.ID {
		// Already fenced or reconciled externally; do not call sender or close.
		return false, false, nil
	}
	if !domain.ValidNotificationClient(cur.Client) || cur.Client != r.clientName {
		return false, true, errors.New("unsupported notification client")
	}
	if cur.SupersededAt != nil {
		return false, true, errors.New("notification superseded before execution")
	}
	b, err := r.client.GetBinding(ctx, cur.RequestID)
	if err != nil {
		if IsNotFound(err) {
			return false, true, err
		}
		return false, false, err
	}
	if b.Status != domain.NotificationBindingActive || b.ID != cur.BindingID || b.Client != cur.Client || b.SessionID != cur.SessionID {
		return false, true, errors.New("binding changed before execution")
	}
	if cur.Kind == domain.NotificationKindDecisionRequested {
		dec, found, err := r.client.FindDecision(ctx, cur.RequestID, cur.DecisionID)
		if err != nil {
			return false, false, err
		}
		if !found || dec.Choice != "" {
			return false, true, errors.New("decision answered before execution")
		}
	}
	return true, false, nil
}

func (r *Receiver) closeStaleClaimedAttempt(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.NotificationClaimResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	key := uuid.NewV4().String()
	res := SendResult{
		Outcome:       domain.NotificationAttemptRetryableFailure,
		FailureReason: domain.NotificationFailureTemporaryError,
	}
	recorded, err := r.client.RecordAttempt(reportCtx, claimed.Notification.ID, claimed.Attempt.ID, key, res.AttemptInput())
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if !IsConflict(err) && !IsNotFound(err) {
			r.savePendingReport(claimed.Notification, claimed.Attempt.ID, key, res)
		}
		return
	}
	r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
		Type:           "superseded_stale",
		NotificationID: recorded.Notification.ID,
		AttemptID:      recorded.Attempt.ID,
		AttemptNumber:  recorded.Attempt.AttemptNumber,
		RequestID:      recorded.Notification.RequestID,
		ProjectID:      recorded.Notification.ProjectID,
		BindingID:      recorded.Notification.BindingID,
		Client:         recorded.Notification.Client,
		SessionID:      recorded.Notification.SessionID,
		Kind:           recorded.Notification.Kind,
		State:          recorded.Notification.State,
		Message:        "skipped client notification because notification source or binding changed before launch",
	})
}

func (r *Receiver) closeTransientUnstartedAttempt(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.NotificationClaimResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	key := uuid.NewV4().String()
	res := SendResult{
		Outcome:       domain.NotificationAttemptRetryableFailure,
		FailureReason: domain.NotificationFailureTemporaryError,
	}
	if _, err := r.client.RecordAttempt(reportCtx, claimed.Notification.ID, claimed.Attempt.ID, key, res.AttemptInput()); err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if !IsConflict(err) && !IsNotFound(err) {
			r.savePendingReport(claimed.Notification, claimed.Attempt.ID, key, res)
		}
	}
	r.bumpBackoff(claimed.Notification.ID, claimed.Notification.SessionID)
}

func (r *Receiver) recordAttemptOutcome(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, claimed domain.NotificationClaimResult, sendRes SendResult) {
	reportCtx, reportCancel := context.WithTimeout(context.WithoutCancel(ctx), recordShutdownTimeout)
	defer reportCancel()
	recordKey := uuid.NewV4().String()
	recorded, err := r.client.RecordAttempt(reportCtx, claimed.Notification.ID, claimed.Attempt.ID, recordKey, sendRes.AttemptInput())
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			recordFatalErr(cancel, fatalMu, fatalErr, wrapResetRequired(err))
			return
		}
		if IsConflict(err) || IsNotFound(err) {
			return
		}
		r.savePendingReport(claimed.Notification, claimed.Attempt.ID, recordKey, sendRes)
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "record_retry",
			NotificationID: claimed.Notification.ID,
			AttemptID:      claimed.Attempt.ID,
			AttemptNumber:  claimed.Attempt.AttemptNumber,
			RequestID:      claimed.Notification.RequestID,
			ProjectID:      claimed.Notification.ProjectID,
			BindingID:      claimed.Notification.BindingID,
			Client:         claimed.Notification.Client,
			SessionID:      claimed.Notification.SessionID,
			Kind:           claimed.Notification.Kind,
			State:          claimed.Notification.State,
			FailureReason:  sendRes.FailureReason,
			UnknownReason:  sendRes.UnknownReason,
			Recovery:       BuildRecoveryGuide(claimed.Notification),
			Message:        "client notification finished but recording attempt outcome failed transiently; retrying only attempt report with same idempotency key",
		})
		return
	}
	r.handleRecordedOutcome(cancel, fatalMu, fatalErr, recorded, sendRes)
}

func (r *Receiver) savePendingReport(n domain.RequestNotification, attemptID, key string, res SendResult) {
	r.mu.Lock()
	r.pendingReports[n.ID] = pendingAttemptReport{
		Notif:     n,
		AttemptID: attemptID,
		RecordKey: key,
		Result:    res,
	}
	r.mu.Unlock()
}

func (r *Receiver) handleRecordedOutcome(cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error, recorded domain.NotificationClaimResult, sendRes SendResult) {
	n := recorded.Notification
	switch sendRes.Outcome {
	case domain.NotificationAttemptQueued:
		r.clearBackoff(n.ID)
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "queued",
			NotificationID: n.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      n.RequestID,
			ProjectID:      n.ProjectID,
			BindingID:      n.BindingID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Kind:           n.Kind,
			State:          n.State,
			Message:        "notification accepted by client (queued does not confirm owner seen/display)",
		})
	case domain.NotificationAttemptRetryableFailure:
		if n.State == domain.NotificationStatePending {
			r.bumpBackoff(n.ID, n.SessionID)
		} else {
			r.clearBackoff(n.ID)
		}
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "retryable_failure",
			NotificationID: n.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      n.RequestID,
			ProjectID:      n.ProjectID,
			BindingID:      n.BindingID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Kind:           n.Kind,
			State:          n.State,
			FailureReason:  sendRes.FailureReason,
			Message:        "delivery failed before client acceptance; scheduled retry with backoff",
		})
	case domain.NotificationAttemptUnknown:
		r.clearBackoff(n.ID)
		r.mu.Lock()
		r.recoveryEpoch++
		r.surfacedRecovery[n.ID] = surfacedRecoveryEntry{
			sig:   recoverySignature(n),
			epoch: r.recoveryEpoch,
		}
		r.mu.Unlock()
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "unknown",
			NotificationID: n.ID,
			AttemptID:      recorded.Attempt.ID,
			AttemptNumber:  recorded.Attempt.AttemptNumber,
			RequestID:      n.RequestID,
			ProjectID:      n.ProjectID,
			BindingID:      n.BindingID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Kind:           n.Kind,
			State:          n.State,
			UnknownReason:  n.UnknownReason,
			Recovery:       BuildRecoveryGuide(n),
			Message:        "delivery outcome unknown; automatic retry halted — confirm original receiver and notification client child have exited before manual recovery",
		})
	}
}

func (r *Receiver) listRecoveryNotifications(ctx context.Context) ([]domain.RequestNotification, bool, error) {
	unknownItems, unkInst, err := r.client.ListAllNotifications(ctx, store.NotificationQuery{
		RequestID: r.opts.RequestID,
		ProjectID: r.opts.ProjectID,
		State:     domain.NotificationStateUnknown,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return nil, false, wrapResetRequired(err)
		}
		return nil, true, nil
	}
	if err := r.verifyInstanceID(unkInst); err != nil {
		return nil, false, err
	}
	deliveringItems, delInst, err := r.client.ListAllNotifications(ctx, store.NotificationQuery{
		RequestID: r.opts.RequestID,
		ProjectID: r.opts.ProjectID,
		State:     domain.NotificationStateDelivering,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return nil, false, wrapResetRequired(err)
		}
		return nil, true, nil
	}
	if err := r.verifyInstanceID(delInst); err != nil {
		return nil, false, err
	}
	all := make([]domain.RequestNotification, 0, len(unknownItems)+len(deliveringItems))
	all = append(all, unknownItems...)
	all = append(all, deliveringItems...)
	return all, false, nil
}

func (r *Receiver) shouldSurfaceRecovery(n domain.RequestNotification, pruneEpoch uint64) bool {
	sig := recoverySignature(n)
	r.mu.Lock()
	defer r.mu.Unlock()
	if prev, ok := r.surfacedRecovery[n.ID]; ok && (prev.epoch > pruneEpoch || prev.sig == sig) {
		return false
	}
	r.recoveryEpoch++
	r.surfacedRecovery[n.ID] = surfacedRecoveryEntry{
		sig:   sig,
		epoch: r.recoveryEpoch,
	}
	return true
}

func (r *Receiver) surfaceRecoveryNotifications(ctx context.Context, cancel context.CancelFunc, fatalMu *sync.Mutex, fatalErr *error) error {
	r.mu.Lock()
	pruneEpoch := r.recoveryEpoch
	r.mu.Unlock()

	all, failed, err := r.listRecoveryNotifications(ctx)
	if err != nil {
		return err
	}
	if failed {
		return nil
	}

	seenActiveRecovery := make(map[string]struct{})
	for _, n := range all {
		if n.State == domain.NotificationStateDelivering && r.isOwnLiveAttempt(n) {
			continue
		}
		seenActiveRecovery[n.ID] = struct{}{}
		if !r.shouldSurfaceRecovery(n, pruneEpoch) {
			continue
		}
		msg := "notification is in unknown state (original receiver or notification client child may still be running after restart or interruption); confirm the original process exited before manual recovery"
		if n.State == domain.NotificationStateDelivering {
			msg = "notification has an active delivering attempt owned by another process or previous run; confirm the original receiver and notification client child have stopped before fencing to unknown"
		}
		r.emitOrRecordFatal(cancel, fatalMu, fatalErr, ReceiverEvent{
			Type:           "recovery_required",
			NotificationID: n.ID,
			AttemptID:      n.ActiveAttemptID,
			AttemptNumber:  n.AttemptCount,
			RequestID:      n.RequestID,
			ProjectID:      n.ProjectID,
			BindingID:      n.BindingID,
			Client:         n.Client,
			SessionID:      n.SessionID,
			Kind:           n.Kind,
			State:          n.State,
			UnknownReason:  n.UnknownReason,
			Recovery:       BuildRecoveryGuide(n),
			Message:        msg,
		})
	}

	r.mu.Lock()
	for id, entry := range r.surfacedRecovery {
		if entry.epoch > pruneEpoch {
			continue
		}
		if _, ok := seenActiveRecovery[id]; !ok {
			delete(r.surfacedRecovery, id)
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *Receiver) isOwnLiveAttempt(n domain.RequestNotification) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.inFlightNotif[n.ID]; ok {
		return true
	}
	if _, ok := r.pendingClaims[n.ID]; ok {
		return true
	}
	if n.ActiveAttemptID != "" {
		if _, ok := r.inFlightAttempt[n.ActiveAttemptID]; ok {
			return true
		}
	}
	if _, ok := r.pendingReports[n.ID]; ok {
		return true
	}
	return false
}

func recoverySignature(n domain.RequestNotification) string {
	return fmt.Sprintf("%s:%d:%s:%t", n.State, n.Version, n.UnknownReason, n.SupersededAt != nil)
}

func (r *Receiver) bumpBackoff(notifID, sessionID string) {
	r.mu.Lock()
	r.backoffEpoch++
	st := r.backoff[notifID]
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
	st.sessionID = sessionID
	r.backoff[notifID] = st
	r.mu.Unlock()
	r.notifyTimerReset()
}

func (r *Receiver) clearBackoff(notifID string) {
	r.mu.Lock()
	delete(r.backoff, notifID)
	r.mu.Unlock()
}
