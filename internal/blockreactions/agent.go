package blockreactions

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	defaultRetryInterval  = 5 * time.Second
	defaultBackoffMin     = 1 * time.Second
	defaultBackoffMax     = 30 * time.Second
	defaultAnalyzeTimeout = 15 * time.Second
	recordShutdownTimeout = 3 * time.Second
)

// AgentOptions configures the long-lived terminal-independent external
// block-reaction agent.
type AgentOptions struct {
	CursorFile     string
	HandlerID      string
	RetryInterval  time.Duration
	BackoffMin     time.Duration
	BackoffMax     time.Duration
	AnalyzeTimeout time.Duration
	IdleTimeout    time.Duration
	OnConnect      func(instanceID string)
	OnEvent        func(AgentEvent) error
}

// AgentEvent is a privacy-safe NDJSON status/diagnostic record emitted by Agent.
// It never carries request goals, channel messages, review prose, paths, or secrets.
type AgentEvent struct {
	Timestamp         string         `json:"timestamp"`
	Type              string         `json:"type"`
	InstanceID        string         `json:"instance_id,omitempty"`
	BindingID         string         `json:"binding_id,omitempty"`
	RequestID         string         `json:"request_id,omitempty"`
	ReactionID        string         `json:"reaction_id,omitempty"`
	AttemptID         string         `json:"attempt_id,omitempty"`
	AttemptNumber     int            `json:"attempt_number,omitempty"`
	BlockSource       string         `json:"block_source,omitempty"`
	CauseCode         string         `json:"cause_code,omitempty"`
	State             string         `json:"state,omitempty"`
	Classification    string         `json:"classification,omitempty"`
	RecommendedAction string         `json:"recommended_action,omitempty"`
	FailureReason     string         `json:"failure_reason,omitempty"`
	UnknownReason     string         `json:"unknown_reason,omitempty"`
	SupersededReason  string         `json:"superseded_reason,omitempty"`
	Recovery          *RecoveryGuide `json:"recovery,omitempty"`
	Message           string         `json:"message,omitempty"`
}

type backoffState struct {
	failures    int
	nextAttempt time.Time
}

type pendingAck struct {
	reaction domain.BlockReaction
	key      string
}

type pendingStart struct {
	reaction domain.BlockReaction
	key      string
}

type pendingReport struct {
	reaction     domain.BlockReaction
	attemptID    string
	key          string
	input        store.RecordBlockReactionAttemptInput
	suppressEmit bool
}

// Agent subscribes to one binding's scoped work_blocked SSE stream and
// reconciles active reactions, separating receipt (ack) from analysis (start +
// analyze + record), verifying live block freshness before invoking analysis,
// and never blindly retrying unknown or superseded reactions.
type Agent struct {
	client   *ScopedClient
	analyzer Analyzer
	opts     AgentOptions

	emitMu           sync.Mutex
	mu               sync.Mutex
	boundInstanceID  string
	backoff          map[string]backoffState
	pendingAcks      map[string]pendingAck
	pendingStarts    map[string]pendingStart
	pendingReports   map[string]pendingReport
	surfacedRecovery map[string]string
	surfacedInactive map[string]int64
	shutdownTimeout  time.Duration

	reconcileCh chan struct{}
}

// NewAgent constructs a strictly binding-scoped external block-reaction agent.
func NewAgent(client *ScopedClient, analyzer Analyzer, opts AgentOptions) (*Agent, error) {
	if client == nil || analyzer == nil {
		return nil, validationError{"scoped client and analyzer required"}
	}
	if opts.OnEvent == nil {
		return nil, validationError{"OnEvent callback required"}
	}
	if !domain.ValidBlockHandlerID(opts.HandlerID) {
		return nil, validationError{"invalid handler_id"}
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
	if opts.AnalyzeTimeout <= 0 {
		opts.AnalyzeTimeout = defaultAnalyzeTimeout
	}
	return &Agent{
		client:           client,
		analyzer:         analyzer,
		opts:             opts,
		backoff:          make(map[string]backoffState),
		pendingAcks:      make(map[string]pendingAck),
		pendingStarts:    make(map[string]pendingStart),
		pendingReports:   make(map[string]pendingReport),
		surfacedRecovery: make(map[string]string),
		surfacedInactive: make(map[string]int64),
		reconcileCh:      make(chan struct{}, 1),
	}, nil
}

func (a *Agent) triggerReconcile() {
	select {
	case a.reconcileCh <- struct{}{}:
	default:
	}
}

func (a *Agent) bindOrVerifyInstanceID(instanceID string) bool {
	if !isCanonicalUUID(instanceID) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.boundInstanceID == "" {
		a.boundInstanceID = instanceID
		return true
	}
	return a.boundInstanceID == instanceID
}

func (a *Agent) emit(ev AgentEvent) error {
	ev.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	if ev.BindingID == "" {
		ev.BindingID = a.client.BindingID()
	}
	a.emitMu.Lock()
	defer a.emitMu.Unlock()
	return a.opts.OnEvent(ev)
}

func (a *Agent) recordFailureBackoff(reactionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.backoff[reactionID]
	st.failures++
	delay := a.opts.BackoffMin
	for i := 1; i < st.failures && delay < a.opts.BackoffMax; i++ {
		delay = min(delay*2, a.opts.BackoffMax)
	}
	st.nextAttempt = time.Now().Add(delay)
	a.backoff[reactionID] = st
}

func (a *Agent) clearBackoff(reactionID string) {
	a.mu.Lock()
	delete(a.backoff, reactionID)
	a.mu.Unlock()
}

func (a *Agent) readyForRetry(reactionID string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	st, ok := a.backoff[reactionID]
	return !ok || !now.Before(st.nextAttempt)
}

func (a *Agent) nextWait(hadError bool) time.Duration {
	wait := a.opts.RetryInterval
	now := time.Now()
	a.mu.Lock()
	for _, st := range a.backoff {
		if d := st.nextAttempt.Sub(now); d > 0 && d < wait {
			wait = d
		} else if d <= 0 && wait > 20*time.Millisecond {
			wait = 20 * time.Millisecond
		}
	}
	a.mu.Unlock()
	if hadError && wait > a.opts.BackoffMin {
		wait = a.opts.BackoffMin
	}
	if wait < 10*time.Millisecond {
		wait = 10 * time.Millisecond
	}
	return wait
}

func wrapTerminalError(err error) error {
	if IsUnauthorized(err) {
		return ErrUnauthorized
	}
	if IsResetRequired(err) {
		return ErrResetRequired
	}
	return err
}

// Run runs the scoped SSE watcher and reconcile loop until ctx is cancelled or
// a terminal error (binding revoked/401, instance reset/409, cursor mismatch,
// or output error) occurs.
func (a *Agent) Run(ctx context.Context) error {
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
		err := a.client.WatchEvents(runCtx, WatchOptions{
			CursorFile:  a.opts.CursorFile,
			IdleTimeout: a.opts.IdleTimeout,
			OnConnect: func(instanceID string) {
				if !a.bindOrVerifyInstanceID(instanceID) {
					setFatal(ErrResetRequired)
					return
				}
				if emitErr := a.emit(AgentEvent{
					Type:       "stream_connected",
					InstanceID: instanceID,
				}); emitErr != nil {
					setFatal(emitErr)
					return
				}
				if a.opts.OnConnect != nil {
					a.opts.OnConnect(instanceID)
				}
				first := false
				connectOnce.Do(func() {
					first = true
					close(connectedOnce)
				})
				if !first {
					a.triggerReconcile()
				}
			},
			OnEvent: func(ev domain.RequestEvent) error {
				if ev.Kind == domain.RequestEventWorkBlocked {
					a.triggerReconcile()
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

	select {
	case <-runCtx.Done():
	case <-connectedOnce:
		if err := a.reconcileLoop(runCtx); err != nil {
			setFatal(err)
		}
	}

	if watchErr := <-watchDone; watchErr != nil && !errors.Is(watchErr, context.Canceled) {
		setFatal(watchErr)
	}

	fatalMu.Lock()
	err := fatalErr
	fatalMu.Unlock()
	return a.finalizeRun(ctx, err)
}

func (a *Agent) finalizeRun(ctx context.Context, fatalErr error) error {
	if !IsUnauthorized(fatalErr) && !IsResetRequired(fatalErr) {
		noPriorFatal := fatalErr == nil || errors.Is(fatalErr, context.Canceled)
		if drainErr := a.drainOnShutdown(ctx, noPriorFatal); drainErr != nil && noPriorFatal {
			fatalErr = drainErr
		}
	}
	if fatalErr != nil && !errors.Is(fatalErr, context.Canceled) {
		return fatalErr
	}
	return nil
}

func (a *Agent) getShutdownTimeout() time.Duration {
	if a.shutdownTimeout > 0 {
		return a.shutdownTimeout
	}
	return recordShutdownTimeout
}

func isDefinitiveAPIError(err error) bool {
	if err == nil {
		return false
	}
	var valErr validationError
	if errors.As(err, &valErr) {
		return true
	}
	if _, ok := IsAPIError(err); ok {
		return !IsTransient(err)
	}
	return false
}

func (a *Agent) savePendingStart(item pendingStart) {
	a.mu.Lock()
	a.pendingStarts[item.reaction.ID] = item
	a.mu.Unlock()
}

func (a *Agent) savePendingReport(item pendingReport) {
	a.mu.Lock()
	a.pendingReports[item.reaction.ID] = item
	a.mu.Unlock()
}

func (a *Agent) savePendingRelease(started domain.BlockReactionStartResult) {
	a.savePendingReport(pendingReport{
		reaction:  started.Reaction,
		attemptID: started.Attempt.ID,
		key:       uuid.NewV4().String(),
		input: store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptRetryableFailure,
			FailureReason: domain.BlockReactionFailureHandlerUnavailable,
		},
		suppressEmit: true,
	})
}

func (a *Agent) drainOnShutdown(ctx context.Context, emitAllowed bool) error {
	a.mu.Lock()
	reports := make([]pendingReport, 0, len(a.pendingReports))
	for _, item := range a.pendingReports {
		reports = append(reports, item)
	}
	starts := make([]pendingStart, 0, len(a.pendingStarts))
	for _, item := range a.pendingStarts {
		starts = append(starts, item)
	}
	a.mu.Unlock()

	if len(reports) == 0 && len(starts) == 0 {
		return nil
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.getShutdownTimeout())
	recordedToEmit, continueDrain := a.drainPendingReportsOnShutdown(shutdownCtx, reports, emitAllowed)
	if continueDrain {
		a.drainPendingStartsOnShutdown(shutdownCtx, starts)
	}
	cancel()

	if !emitAllowed {
		return nil
	}
	for _, recorded := range recordedToEmit {
		if emitErr := a.onAttemptRecorded(recorded); emitErr != nil {
			return emitErr
		}
	}
	return nil
}

func (a *Agent) deletePendingStart(reactionID string) {
	a.mu.Lock()
	delete(a.pendingStarts, reactionID)
	a.mu.Unlock()
	a.clearBackoff(reactionID)
}

func (a *Agent) deletePendingReport(reactionID string) {
	a.mu.Lock()
	delete(a.pendingReports, reactionID)
	a.mu.Unlock()
	a.clearBackoff(reactionID)
}

func (a *Agent) drainPendingReportsOnShutdown(shutdownCtx context.Context, reports []pendingReport, collectForEmit bool) ([]domain.BlockReactionStartResult, bool) {
	var recordedToEmit []domain.BlockReactionStartResult
	for _, item := range reports {
		if shutdownCtx.Err() != nil {
			return recordedToEmit, false
		}
		recorded, err := a.client.RecordAttempt(shutdownCtx, item.reaction.ID, item.attemptID, item.key, item.input)
		if err != nil {
			if IsUnauthorized(err) || IsResetRequired(err) {
				return recordedToEmit, false
			}
			if isDefinitiveAPIError(err) {
				a.deletePendingReport(item.reaction.ID)
			}
			continue
		}
		a.deletePendingReport(item.reaction.ID)
		if collectForEmit && !item.suppressEmit {
			recordedToEmit = append(recordedToEmit, recorded)
		}
	}
	return recordedToEmit, shutdownCtx.Err() == nil
}

func (a *Agent) drainPendingStartsOnShutdown(shutdownCtx context.Context, starts []pendingStart) {
	for _, item := range starts {
		if !a.drainOnePendingStartOnShutdown(shutdownCtx, item) {
			return
		}
	}
}

func (a *Agent) drainOnePendingStartOnShutdown(shutdownCtx context.Context, item pendingStart) bool {
	if shutdownCtx.Err() != nil {
		return false
	}
	started, err := a.client.Start(shutdownCtx, item.reaction.ID, item.key, store.StartBlockReactionInput{
		ExpectedVersion: item.reaction.Version,
		HandlerID:       a.opts.HandlerID,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false
		}
		if isDefinitiveAPIError(err) {
			a.deletePendingStart(item.reaction.ID)
		}
		return shutdownCtx.Err() == nil
	}
	if started.Reaction.State != domain.BlockReactionStateAnalyzing || started.Attempt.State != domain.BlockReactionAttemptAnalyzing {
		a.deletePendingStart(item.reaction.ID)
		return true
	}
	if shutdownCtx.Err() != nil {
		return false
	}
	live, err := a.client.GetReactionPage(shutdownCtx, started.Reaction.ID, store.BlockReactionDetailQuery{
		AttemptsLimit:    0,
		HasAttemptsLimit: true,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false
		}
		if isDefinitiveAPIError(err) {
			a.deletePendingStart(item.reaction.ID)
		}
		return shutdownCtx.Err() == nil
	}
	a.deletePendingStart(item.reaction.ID)
	if live.Reaction.State != domain.BlockReactionStateAnalyzing || live.Reaction.ActiveAttemptID != started.Attempt.ID {
		return true
	}
	if shutdownCtx.Err() != nil {
		return false
	}
	if _, err := a.client.RecordAttempt(shutdownCtx, started.Reaction.ID, started.Attempt.ID, uuid.NewV4().String(), store.RecordBlockReactionAttemptInput{
		Outcome:       domain.BlockReactionAttemptRetryableFailure,
		FailureReason: domain.BlockReactionFailureHandlerUnavailable,
	}); IsUnauthorized(err) || IsResetRequired(err) {
		return false
	}
	return shutdownCtx.Err() == nil
}

func (a *Agent) reconcileLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		hadErr, err := a.reconcileOnce(ctx)
		if err != nil {
			return err
		}
		timer := time.NewTimer(a.nextWait(hadErr))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-a.reconcileCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (a *Agent) reconcileOnce(ctx context.Context) (bool, error) {
	hadErr := false
	for _, flush := range []func(context.Context) (bool, error){
		a.flushPendingReports,
		a.flushPendingStarts,
		a.flushPendingAcks,
	} {
		retryLater, err := flush(ctx)
		if err != nil {
			return false, wrapTerminalError(err)
		}
		if retryLater {
			hadErr = true
		}
	}

	reactions, instanceID, err := a.client.ListAllReactions(ctx, store.BlockReactionQuery{
		ActiveOnly: true,
	})
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapTerminalError(err)
		}
		if emitErr := a.emit(AgentEvent{
			Type:    "reconcile_error",
			Message: "unable to list scoped block reactions",
		}); emitErr != nil {
			return false, emitErr
		}
		return true, nil
	}
	if !a.bindOrVerifyInstanceID(instanceID) {
		return false, ErrResetRequired
	}
	a.pruneDisappearedReactions(reactions)

	for _, r := range reactions {
		if ctx.Err() != nil {
			return false, nil
		}
		retryLater, err := a.processReaction(ctx, r)
		if err != nil {
			return false, err
		}
		if retryLater {
			hadErr = true
		}
	}
	return hadErr, nil
}

func (a *Agent) pruneDisappearedReactions(active []domain.BlockReaction) {
	seen := make(map[string]struct{}, len(active))
	for _, r := range active {
		seen[r.ID] = struct{}{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	inPending := func(id string) bool {
		if _, ok := a.pendingReports[id]; ok {
			return true
		}
		if _, ok := a.pendingStarts[id]; ok {
			return true
		}
		_, ok := a.pendingAcks[id]
		return ok
	}
	for id := range a.backoff {
		if _, ok := seen[id]; !ok && !inPending(id) {
			delete(a.backoff, id)
		}
	}
	for id := range a.surfacedRecovery {
		if _, ok := seen[id]; !ok {
			delete(a.surfacedRecovery, id)
		}
	}
	for id := range a.surfacedInactive {
		if _, ok := seen[id]; !ok {
			delete(a.surfacedInactive, id)
		}
	}
}

func (a *Agent) processReaction(ctx context.Context, r domain.BlockReaction) (bool, error) {
	if a.hasPendingWork(r.ID) {
		return false, nil
	}
	switch r.State {
	case domain.BlockReactionStatePending:
		return a.handlePending(ctx, r)
	case domain.BlockReactionStateReceived:
		return a.handleReceived(ctx, r)
	case domain.BlockReactionStateAnalyzing, domain.BlockReactionStateUnknown:
		return false, a.surfaceRecovery(r)
	default:
		a.clearReactionState(r.ID)
		return false, nil
	}
}

func (a *Agent) hasPendingWork(reactionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.pendingReports[reactionID]; ok {
		return true
	}
	if _, ok := a.pendingStarts[reactionID]; ok {
		return true
	}
	_, ok := a.pendingAcks[reactionID]
	return ok
}

func (a *Agent) clearReactionState(reactionID string) {
	a.mu.Lock()
	delete(a.backoff, reactionID)
	delete(a.surfacedRecovery, reactionID)
	delete(a.surfacedInactive, reactionID)
	a.mu.Unlock()
}

func (a *Agent) surfaceRecovery(r domain.BlockReaction) error {
	sig := fmt.Sprintf("%s:%d:%s:%s", r.State, r.Version, r.ActiveAttemptID, r.UnknownReason)
	a.mu.Lock()
	prev := a.surfacedRecovery[r.ID]
	if prev == sig {
		a.mu.Unlock()
		return nil
	}
	a.surfacedRecovery[r.ID] = sig
	a.mu.Unlock()

	return a.emit(AgentEvent{
		Type:          "recovery_required",
		RequestID:     r.RequestID,
		ReactionID:    r.ID,
		AttemptID:     r.ActiveAttemptID,
		BlockSource:   r.BlockSource,
		State:         r.State,
		UnknownReason: r.UnknownReason,
		Recovery:      BuildRecoveryGuide(r),
	})
}

func (a *Agent) surfaceBlockInactive(r domain.BlockReaction, blockCtx domain.BlockReactionContext) error {
	a.mu.Lock()
	if a.surfacedInactive[r.ID] == r.Version {
		a.mu.Unlock()
		return nil
	}
	a.surfacedInactive[r.ID] = r.Version
	a.mu.Unlock()

	return a.emit(AgentEvent{
		Type:        "block_inactive",
		RequestID:   r.RequestID,
		ReactionID:  r.ID,
		BlockSource: r.BlockSource,
		CauseCode:   blockCtx.CauseCode,
		State:       r.State,
	})
}

func (a *Agent) handlePending(ctx context.Context, r domain.BlockReaction) (bool, error) {
	if ctx.Err() != nil || !a.readyForRetry(r.ID, time.Now()) {
		return false, nil
	}
	blockCtx, err := a.client.GetContext(ctx, r.ID)
	if err != nil {
		return a.classifyLookupError(err, r.ID)
	}
	if !blockCtx.BlockActive {
		return false, a.surfaceBlockInactive(r, blockCtx)
	}
	ackKey := uuid.NewV4().String()
	acked, err := a.client.Ack(ctx, r.ID, ackKey, store.AckBlockReactionInput{
		ExpectedVersion: r.Version,
		HandlerID:       a.opts.HandlerID,
	})
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapTerminalError(err)
		}
		if IsTransient(err) {
			a.mu.Lock()
			a.pendingAcks[r.ID] = pendingAck{reaction: r, key: ackKey}
			a.mu.Unlock()
			a.recordFailureBackoff(r.ID)
			return true, nil
		}
		return false, nil
	}
	a.clearBackoff(r.ID)
	if err := a.emit(AgentEvent{
		Type:        "reaction_received",
		RequestID:   acked.RequestID,
		ReactionID:  acked.ID,
		BlockSource: acked.BlockSource,
		CauseCode:   blockCtx.CauseCode,
		State:       acked.State,
	}); err != nil {
		return false, err
	}
	// Separate stage: receipt (ack) is durably committed; now proceed to analysis stage.
	return a.handleReceivedWithContext(ctx, acked)
}

func (a *Agent) handleReceived(ctx context.Context, r domain.BlockReaction) (bool, error) {
	if !a.readyForRetry(r.ID, time.Now()) {
		return false, nil
	}
	return a.handleReceivedWithContext(ctx, r)
}

func (a *Agent) handleReceivedWithContext(ctx context.Context, r domain.BlockReaction) (bool, error) {
	if ctx.Err() != nil {
		return false, nil
	}
	// Always re-verify freshness from server context immediately before starting analysis.
	blockCtx, err := a.client.GetContext(ctx, r.ID)
	if err != nil {
		return a.classifyLookupError(err, r.ID)
	}
	if !blockCtx.BlockActive {
		return false, a.surfaceBlockInactive(r, blockCtx)
	}
	if ctx.Err() != nil {
		return false, nil
	}
	startKey := uuid.NewV4().String()
	started, err := a.client.Start(ctx, r.ID, startKey, store.StartBlockReactionInput{
		ExpectedVersion: r.Version,
		HandlerID:       a.opts.HandlerID,
	})
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapTerminalError(err)
		}
		if ctx.Err() != nil {
			if !isDefinitiveAPIError(err) {
				a.savePendingStart(pendingStart{reaction: r, key: startKey})
			}
			return false, nil
		}
		if IsTransient(err) {
			a.savePendingStart(pendingStart{reaction: r, key: startKey})
			a.recordFailureBackoff(r.ID)
			return true, nil
		}
		return false, nil
	}
	a.clearBackoff(r.ID)
	return a.executeStartedAttempt(ctx, started, &blockCtx)
}

func (a *Agent) executeStartedAttempt(ctx context.Context, started domain.BlockReactionStartResult, cachedCtx *domain.BlockReactionContext) (bool, error) {
	if started.Reaction.State != domain.BlockReactionStateAnalyzing || started.Attempt.State != domain.BlockReactionAttemptAnalyzing {
		return false, nil
	}
	if ctx.Err() != nil {
		a.savePendingRelease(started)
		return false, nil
	}
	var blockCtx domain.BlockReactionContext
	if cachedCtx != nil {
		blockCtx = *cachedCtx
	} else {
		var err error
		blockCtx, err = a.client.GetContext(ctx, started.Reaction.ID)
		if err != nil {
			if IsUnauthorized(err) || IsResetRequired(err) {
				return false, wrapTerminalError(err)
			}
			if ctx.Err() != nil {
				a.savePendingRelease(started)
				return false, nil
			}
			// Attempt is already analyzing on the server; record retryable_failure rather than leaking analyzing state.
			return a.submitAttemptOutcome(ctx, started.Reaction, started.Attempt.ID, store.RecordBlockReactionAttemptInput{
				Outcome:       domain.BlockReactionAttemptRetryableFailure,
				FailureReason: domain.BlockReactionFailureTemporaryError,
			})
		}
	}

	if emitErr := a.emit(AgentEvent{
		Type:          "analysis_started",
		RequestID:     started.Reaction.RequestID,
		ReactionID:    started.Reaction.ID,
		AttemptID:     started.Attempt.ID,
		AttemptNumber: started.Attempt.AttemptNumber,
		BlockSource:   started.Reaction.BlockSource,
		CauseCode:     blockCtx.CauseCode,
		State:         started.Reaction.State,
	}); emitErr != nil {
		// Analyze has not been invoked yet, so release the server-side analyzing
		// attempt with a bounded pre-analysis retryable_failure without calling the
		// broken OnEvent callback again, and always return the original emitErr.
		releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), a.getShutdownTimeout())
		_, _ = a.client.RecordAttempt(releaseCtx, started.Reaction.ID, started.Attempt.ID, uuid.NewV4().String(), store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptRetryableFailure,
			FailureReason: domain.BlockReactionFailureHandlerUnavailable,
		})
		cancelRelease()
		return false, emitErr
	}

	if ctx.Err() != nil {
		a.savePendingRelease(started)
		return false, nil
	}

	if !blockCtx.BlockActive {
		// Block cleared concurrently before analyzer ran: record retryable_failure so server atomically marks superseded without calling analyzer.
		return a.submitAttemptOutcome(ctx, started.Reaction, started.Attempt.ID, store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptRetryableFailure,
			FailureReason: domain.BlockReactionFailureTemporaryError,
		})
	}

	analyzeCtx, cancelAnalyze := context.WithTimeout(ctx, a.opts.AnalyzeTimeout)
	res := a.analyzer.Analyze(analyzeCtx, started.Reaction, blockCtx)
	analyzeErr := analyzeCtx.Err()
	cancelAnalyze()

	input := buildAttemptInput(res, ctx.Err(), analyzeErr)
	return a.submitAttemptOutcome(ctx, started.Reaction, started.Attempt.ID, input)
}

func buildAttemptInput(res AnalyzeResult, runErr, analyzeErr error) store.RecordBlockReactionAttemptInput {
	if runErr != nil {
		return store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: domain.BlockReactionUnknownInterrupted,
		}
	}
	if errors.Is(analyzeErr, context.DeadlineExceeded) {
		return store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: domain.BlockReactionUnknownTimeout,
		}
	}
	switch res.Outcome {
	case domain.BlockReactionAttemptRecommended:
		if res.Recommendation != nil {
			rec := *res.Recommendation
			if domain.NormalizeAndValidateBlockRecommendation(&rec) == nil {
				return store.RecordBlockReactionAttemptInput{
					Outcome:        domain.BlockReactionAttemptRecommended,
					Recommendation: &rec,
				}
			}
		}
		return store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: domain.BlockReactionUnknownAmbiguousOutcome,
		}
	case domain.BlockReactionAttemptRetryableFailure:
		reason := res.FailureReason
		if !domain.ValidBlockReactionFailureReason(reason) {
			reason = domain.BlockReactionFailureTemporaryError
		}
		return store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptRetryableFailure,
			FailureReason: reason,
		}
	default:
		reason := res.UnknownReason
		if !domain.ValidBlockReactionUnknownReason(reason) {
			reason = domain.BlockReactionUnknownAmbiguousOutcome
		}
		return store.RecordBlockReactionAttemptInput{
			Outcome:       domain.BlockReactionAttemptUnknown,
			UnknownReason: reason,
		}
	}
}

func (a *Agent) submitAttemptOutcome(ctx context.Context, reaction domain.BlockReaction, attemptID string, input store.RecordBlockReactionAttemptInput) (bool, error) {
	recordKey := uuid.NewV4().String()
	if ctx.Err() != nil {
		a.savePendingReport(pendingReport{
			reaction:  reaction,
			attemptID: attemptID,
			key:       recordKey,
			input:     input,
		})
		return false, nil
	}
	recorded, err := a.client.RecordAttempt(ctx, reaction.ID, attemptID, recordKey, input)
	if err != nil {
		if IsUnauthorized(err) || IsResetRequired(err) {
			return false, wrapTerminalError(err)
		}
		if ctx.Err() != nil {
			if !isDefinitiveAPIError(err) {
				a.savePendingReport(pendingReport{
					reaction:  reaction,
					attemptID: attemptID,
					key:       recordKey,
					input:     input,
				})
			}
			return false, nil
		}
		if IsTransient(err) {
			a.savePendingReport(pendingReport{
				reaction:  reaction,
				attemptID: attemptID,
				key:       recordKey,
				input:     input,
			})
			a.recordFailureBackoff(reaction.ID)
			return true, nil
		}
		return false, nil
	}
	return false, a.onAttemptRecorded(recorded)
}

func (a *Agent) onAttemptRecorded(recorded domain.BlockReactionStartResult) error {
	r := recorded.Reaction
	if r.State == domain.BlockReactionStateReceived && recorded.Attempt.State == domain.BlockReactionAttemptRetryableFailure {
		a.recordFailureBackoff(r.ID)
	} else {
		a.clearBackoff(r.ID)
	}
	ev := AgentEvent{
		Type:             "analysis_recorded",
		RequestID:        r.RequestID,
		ReactionID:       r.ID,
		AttemptID:        recorded.Attempt.ID,
		AttemptNumber:    recorded.Attempt.AttemptNumber,
		BlockSource:      r.BlockSource,
		State:            r.State,
		FailureReason:    recorded.Attempt.FailureReason,
		UnknownReason:    recorded.Attempt.UnknownReason,
		SupersededReason: r.SupersededReason,
	}
	if r.Recommendation != nil {
		ev.Classification = r.Recommendation.Classification
		ev.RecommendedAction = r.Recommendation.RecommendedAction
	}
	if r.State == domain.BlockReactionStateUnknown {
		ev.Recovery = BuildRecoveryGuide(r)
	}
	return a.emit(ev)
}

func (a *Agent) classifyLookupError(err error, reactionID string) (bool, error) {
	if IsUnauthorized(err) || IsResetRequired(err) {
		return false, wrapTerminalError(err)
	}
	if IsTransient(err) {
		a.recordFailureBackoff(reactionID)
		return true, nil
	}
	return false, nil
}

func (a *Agent) flushPendingAcks(ctx context.Context) (bool, error) {
	a.mu.Lock()
	items := make([]pendingAck, 0, len(a.pendingAcks))
	now := time.Now()
	for id, item := range a.pendingAcks {
		if st, ok := a.backoff[id]; !ok || !now.Before(st.nextAttempt) {
			items = append(items, item)
		}
	}
	a.mu.Unlock()

	retryLater := false
	for _, item := range items {
		acked, err := a.client.Ack(ctx, item.reaction.ID, item.key, store.AckBlockReactionInput{
			ExpectedVersion: item.reaction.Version,
			HandlerID:       a.opts.HandlerID,
		})
		if err != nil {
			if ctx.Err() != nil {
				return false, nil
			}
			if IsUnauthorized(err) || IsResetRequired(err) {
				return false, err
			}
			if IsTransient(err) {
				a.recordFailureBackoff(item.reaction.ID)
				retryLater = true
				continue
			}
			a.mu.Lock()
			delete(a.pendingAcks, item.reaction.ID)
			a.mu.Unlock()
			a.clearBackoff(item.reaction.ID)
			continue
		}
		a.mu.Lock()
		delete(a.pendingAcks, item.reaction.ID)
		a.mu.Unlock()
		a.clearBackoff(item.reaction.ID)
		if err := a.emit(AgentEvent{
			Type:        "reaction_received",
			RequestID:   acked.RequestID,
			ReactionID:  acked.ID,
			BlockSource: acked.BlockSource,
			State:       acked.State,
		}); err != nil {
			return false, err
		}
		subRetry, err := a.handleReceivedWithContext(ctx, acked)
		if err != nil {
			return false, err
		}
		if subRetry {
			retryLater = true
		}
	}
	return retryLater, nil
}

func (a *Agent) classifyPendingStartError(ctx context.Context, reactionID string, err error) (stopLoop, retryLater bool, termErr error) {
	if IsUnauthorized(err) || IsResetRequired(err) {
		return true, false, err
	}
	if ctx.Err() != nil {
		if isDefinitiveAPIError(err) {
			a.deletePendingStart(reactionID)
		}
		return true, false, nil
	}
	if IsTransient(err) {
		a.recordFailureBackoff(reactionID)
		return false, true, nil
	}
	a.deletePendingStart(reactionID)
	return false, false, nil
}

func (a *Agent) flushPendingStarts(ctx context.Context) (bool, error) {
	a.mu.Lock()
	items := make([]pendingStart, 0, len(a.pendingStarts))
	now := time.Now()
	for id, item := range a.pendingStarts {
		if st, ok := a.backoff[id]; !ok || !now.Before(st.nextAttempt) {
			items = append(items, item)
		}
	}
	a.mu.Unlock()

	retryLater := false
	for _, item := range items {
		started, err := a.client.Start(ctx, item.reaction.ID, item.key, store.StartBlockReactionInput{
			ExpectedVersion: item.reaction.Version,
			HandlerID:       a.opts.HandlerID,
		})
		if err != nil {
			stop, retry, termErr := a.classifyPendingStartError(ctx, item.reaction.ID, err)
			if stop {
				return false, termErr
			}
			retryLater = retryLater || retry
			continue
		}
		// Keep pendingStart (and its idempotency key) until live state verification
		// succeeds so a transient GetReactionPage error retries safely with backoff
		// instead of abandoning an active analyzing attempt.
		live, err := a.client.GetReactionPage(ctx, started.Reaction.ID, store.BlockReactionDetailQuery{
			AttemptsLimit:    0,
			HasAttemptsLimit: true,
		})
		if err != nil {
			stop, retry, termErr := a.classifyPendingStartError(ctx, item.reaction.ID, err)
			if stop {
				return false, termErr
			}
			retryLater = retryLater || retry
			continue
		}
		a.deletePendingStart(item.reaction.ID)
		if live.Reaction.State != domain.BlockReactionStateAnalyzing || live.Reaction.ActiveAttemptID != started.Attempt.ID {
			continue
		}
		subRetry, err := a.executeStartedAttempt(ctx, started, nil)
		if err != nil {
			return false, err
		}
		if subRetry {
			retryLater = true
		}
	}
	return retryLater, nil
}

func (a *Agent) flushPendingReports(ctx context.Context) (bool, error) {
	a.mu.Lock()
	items := make([]pendingReport, 0, len(a.pendingReports))
	now := time.Now()
	for id, item := range a.pendingReports {
		if st, ok := a.backoff[id]; !ok || !now.Before(st.nextAttempt) {
			items = append(items, item)
		}
	}
	a.mu.Unlock()

	retryLater := false
	for _, item := range items {
		recorded, err := a.client.RecordAttempt(ctx, item.reaction.ID, item.attemptID, item.key, item.input)
		if err != nil {
			if IsUnauthorized(err) || IsResetRequired(err) {
				return false, err
			}
			if ctx.Err() != nil {
				if isDefinitiveAPIError(err) {
					a.mu.Lock()
					delete(a.pendingReports, item.reaction.ID)
					a.mu.Unlock()
					a.clearBackoff(item.reaction.ID)
				}
				return false, nil
			}
			if IsTransient(err) {
				a.recordFailureBackoff(item.reaction.ID)
				retryLater = true
				continue
			}
			a.mu.Lock()
			delete(a.pendingReports, item.reaction.ID)
			a.mu.Unlock()
			a.clearBackoff(item.reaction.ID)
			continue
		}
		a.mu.Lock()
		delete(a.pendingReports, item.reaction.ID)
		a.mu.Unlock()
		if err := a.onAttemptRecorded(recorded); err != nil {
			return false, err
		}
	}
	return retryLater, nil
}
