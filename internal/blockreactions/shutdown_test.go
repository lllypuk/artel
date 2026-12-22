package blockreactions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type capturedMutation struct {
	key  string
	body string
}

func captureRequestBody(req *http.Request) (string, error) {
	if req.Body == nil {
		return "", nil
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return "", err
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return string(raw), nil
}

func assertIdenticalMutations(t *testing.T, label string, calls []capturedMutation, wantMin int) {
	t.Helper()
	if len(calls) < wantMin {
		t.Fatalf("%s: expected at least %d calls, got %d (%+v)", label, wantMin, len(calls), calls)
	}
	if calls[0].key == "" {
		t.Fatalf("%s: expected non-empty Idempotency-Key", label)
	}
	for i := 1; i < len(calls); i++ {
		if calls[i].key != calls[0].key {
			t.Fatalf("%s: call %d key %q != original key %q", label, i, calls[i].key, calls[0].key)
		}
		if calls[i].body != calls[0].body {
			t.Fatalf("%s: call %d body %q != original body %q", label, i, calls[i].body, calls[0].body)
		}
	}
}

func verifyNextAgentRunsZeroAnalyses(t *testing.T, env *testBlockEnv, bindingID, token string) {
	t.Helper()
	sc2, err := NewScopedClient(localtest.Daemon(t, env.srv.URL), bindingID, token)
	if err != nil {
		t.Fatal(err)
	}
	defer sc2.Close()

	analyzer2 := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	connected := make(chan struct{})
	var connOnce sync.Once
	agent2, err := NewAgent(sc2, analyzer2, AgentOptions{
		HandlerID:      "replacement-no-duplicate-agent",
		RetryInterval:  30 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnConnect: func(string) {
			connOnce.Do(func() { close(connected) })
		},
		OnEvent: func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- agent2.Run(runCtx2) }()

	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("replacement agent did not connect")
	}
	time.Sleep(120 * time.Millisecond)
	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("unexpected replacement agent cancel error: %v", err)
	}
	if got := analyzer2.calls.Load(); got != 0 {
		t.Fatalf("expected replacement agent to run 0 analyses on completed reaction, got %d", got)
	}
}

func TestAgentShutdownCancelAfterStartCommitBeforeResponseReleasesForNextInstance(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown cancel after Start commit")
	b, sc, tok := env.bind(reqID, "shutdown-start-commit")

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	var startCalls []capturedMutation
	var cancelledOnce atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") {
				body, err := captureRequestBody(req)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				startCalls = append(startCalls, capturedMutation{
					key:  req.Header.Get("Idempotency-Key"),
					body: body,
				})
				mu.Unlock()
				if cancelledOnce.CompareAndSwap(false, true) {
					if err := dropAfterCommit(req, base, http.StatusOK); err != nil {
						cancel()
						return nil, context.Canceled
					}
				}
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "shutdown-start-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil shutdown after Start cancel, got %v", runErr)
	}
	if !cancelledOnce.Load() {
		t.Fatal("expected transport hook to cancel after Start commit")
	}
	if got := analyzer.calls.Load(); got != 0 {
		t.Fatalf("Analyze must not run during shutdown, got %d calls", got)
	}
	mu.Lock()
	callsCopy := append([]capturedMutation(nil), startCalls...)
	mu.Unlock()
	assertIdenticalMutations(t, "POST /start", callsCopy, 2)

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", page, err)
	}
	rxID := page.Reactions[0].ID
	assertReactionReleasedPreAnalysis(t, env, rxID)
	verifyNextHealthyAgentCompletes(t, env, b.ID, tok, rxID)
}

func runCancelDuringRecordAttemptCase(t *testing.T, name string, commitBeforeCancel, failEmitOnRecorded bool) {
	t.Helper()
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown cancel during RecordAttempt " + name)
	b, sc, tok := env.bind(reqID, "shutdown-record-"+strings.ReplaceAll(name, "_", "-"))

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	var recordCalls []capturedMutation
	var cancelledOnce atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
				body, err := captureRequestBody(req)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				recordCalls = append(recordCalls, capturedMutation{
					key:  req.Header.Get("Idempotency-Key"),
					body: body,
				})
				mu.Unlock()
				if cancelledOnce.CompareAndSwap(false, true) {
					if commitBeforeCancel {
						_ = dropAfterCommit(req, base, http.StatusOK)
					}
					cancel()
					return nil, context.Canceled
				}
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	var sawRecorded atomic.Bool
	var emitFailed atomic.Bool
	var emitAfterFailure atomic.Bool
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "shutdown-record-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent: func(ev AgentEvent) error {
			if emitFailed.Load() {
				emitAfterFailure.Store(true)
				return io.ErrClosedPipe
			}
			if ev.Type == "analysis_recorded" && ev.State == domain.BlockReactionStateRecommended {
				sawRecorded.Store(true)
				if failEmitOnRecorded {
					emitFailed.Store(true)
					return io.ErrClosedPipe
				}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	runErr := agent.Run(runCtx)
	assertCancelRecordAttemptOutcome(t, runErr, failEmitOnRecorded, &cancelledOnce, &sawRecorded, &emitAfterFailure, analyzer.calls.Load())

	mu.Lock()
	callsCopy := append([]capturedMutation(nil), recordCalls...)
	mu.Unlock()
	if len(callsCopy) != 2 {
		t.Fatalf("expected exactly 2 RecordAttempt calls (cancelled + shutdown replay), got %d", len(callsCopy))
	}
	assertIdenticalMutations(t, "POST /attempts", callsCopy, 2)

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", page, err)
	}
	detail, err := env.ownerClient.GetReactionPage(t.Context(), page.Reactions[0].ID, store.BlockReactionDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Reaction.State != domain.BlockReactionStateRecommended || detail.Reaction.AttemptCount != 1 || detail.Reaction.Recommendation == nil {
		t.Fatalf("expected durable recommended reaction with 1 attempt, got %+v", detail.Reaction)
	}
	verifyNextAgentRunsZeroAnalyses(t, env, b.ID, tok)
}

func assertCancelRecordAttemptOutcome(t *testing.T, runErr error, failEmitOnRecorded bool, cancelledOnce, sawRecorded, emitAfterFailure *atomic.Bool, analyzeCalls int32) {
	t.Helper()
	if failEmitOnRecorded {
		if !errors.Is(runErr, io.ErrClosedPipe) {
			t.Fatalf("expected io.ErrClosedPipe from shutdown analysis_recorded emit failure, got %v", runErr)
		}
		if emitAfterFailure.Load() {
			t.Fatal("OnEvent must not be called again after returning io.ErrClosedPipe during shutdown")
		}
	} else if runErr != nil {
		t.Fatalf("expected clean nil shutdown after RecordAttempt cancel, got %v", runErr)
	}
	if !cancelledOnce.Load() {
		t.Fatal("expected transport hook to cancel during RecordAttempt")
	}
	if analyzeCalls != 1 {
		t.Fatalf("expected exactly 1 Analyze call, got %d", analyzeCalls)
	}
	if !sawRecorded.Load() {
		t.Fatal("expected agent to emit analysis_recorded(recommended) during shutdown drain")
	}
}

func TestAgentShutdownCancelDuringRecordAttemptBeforeAndAfterCommit(t *testing.T) {
	t.Run("before_commit", func(t *testing.T) {
		runCancelDuringRecordAttemptCase(t, "before_commit", false, false)
	})
	t.Run("after_commit", func(t *testing.T) {
		runCancelDuringRecordAttemptCase(t, "after_commit", true, false)
	})
	t.Run("before_commit_emit_closed_pipe", func(t *testing.T) {
		runCancelDuringRecordAttemptCase(t, "before_commit_emit_closed_pipe", false, true)
	})
	t.Run("after_commit_emit_closed_pipe", func(t *testing.T) {
		runCancelDuringRecordAttemptCase(t, "after_commit_emit_closed_pipe", true, true)
	})
}

func TestAgentShutdownDrainsPendingStartInBackoff(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown drain pendingStart in backoff")
	b, sc, tok := env.bind(reqID, "shutdown-start-backoff")

	var mu sync.Mutex
	var startCalls []capturedMutation
	var droppedOnce atomic.Bool
	enteredBackoff := make(chan struct{})
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") {
				body, err := captureRequestBody(req)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				startCalls = append(startCalls, capturedMutation{
					key:  req.Header.Get("Idempotency-Key"),
					body: body,
				})
				mu.Unlock()
				if droppedOnce.CompareAndSwap(false, true) {
					err := dropAfterCommit(req, base, http.StatusOK)
					close(enteredBackoff)
					return nil, err
				}
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "backoff-start-handler",
		RetryInterval:  5 * time.Second,
		BackoffMin:     5 * time.Second,
		BackoffMax:     10 * time.Second,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(runCtx) }()

	select {
	case <-enteredBackoff:
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not hit initial dropped Start")
	}
	waitCondition(t, 5*time.Second, func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return len(agent.pendingStarts) == 1
	}, "agent did not record pendingStart before backoff")

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("expected clean nil shutdown from pendingStart backoff, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent hung during pendingStart backoff shutdown")
	}
	if got := analyzer.calls.Load(); got != 0 {
		t.Fatalf("Analyze must not run on shutdown drain from backoff, got %d", got)
	}
	mu.Lock()
	callsCopy := append([]capturedMutation(nil), startCalls...)
	mu.Unlock()
	assertIdenticalMutations(t, "POST /start backoff drain", callsCopy, 2)

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", page, err)
	}
	assertReactionReleasedPreAnalysis(t, env, page.Reactions[0].ID)
	verifyNextHealthyAgentCompletes(t, env, b.ID, tok, page.Reactions[0].ID)
}

func TestAgentShutdownCancelDuringPendingStartLiveCheck(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown cancel during live check")
	b, sc, tok := env.bind(reqID, "shutdown-live-check")

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	var startCalls []capturedMutation
	var droppedStart atomic.Bool
	var cancelledLiveGet atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") {
				body, err := captureRequestBody(req)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				startCalls = append(startCalls, capturedMutation{
					key:  req.Header.Get("Idempotency-Key"),
					body: body,
				})
				mu.Unlock()
				if droppedStart.CompareAndSwap(false, true) {
					return nil, dropAfterCommit(req, base, http.StatusOK)
				}
			}
			if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/reactions/") &&
				!strings.HasSuffix(req.URL.Path, "/context") && droppedStart.Load() &&
				cancelledLiveGet.CompareAndSwap(false, true) {
				cancel()
				return nil, context.Canceled
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "live-check-cancel-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil shutdown after live check cancel, got %v", runErr)
	}
	if !cancelledLiveGet.Load() {
		t.Fatal("expected cancel during GetReactionPage live check")
	}
	if got := analyzer.calls.Load(); got != 0 {
		t.Fatalf("Analyze must not run on live-check shutdown, got %d", got)
	}
	mu.Lock()
	callsCopy := append([]capturedMutation(nil), startCalls...)
	mu.Unlock()
	assertIdenticalMutations(t, "POST /start live check", callsCopy, 3)

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", page, err)
	}
	assertReactionReleasedPreAnalysis(t, env, page.Reactions[0].ID)
	verifyNextHealthyAgentCompletes(t, env, b.ID, tok, page.Reactions[0].ID)
}

func TestAgentShutdownDrainsPendingReportInBackoff(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown drain pendingReport in backoff")
	b, sc, tok := env.bind(reqID, "shutdown-report-backoff")

	var mu sync.Mutex
	var recordCalls []capturedMutation
	var failedOnce atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
				body, err := captureRequestBody(req)
				if err != nil {
					return nil, err
				}
				mu.Lock()
				recordCalls = append(recordCalls, capturedMutation{
					key:  req.Header.Get("Idempotency-Key"),
					body: body,
				})
				mu.Unlock()
				if failedOnce.CompareAndSwap(false, true) {
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":"unavailable","message":"temporary"}`)),
					}, nil
				}
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "backoff-report-handler",
		RetryInterval:  5 * time.Second,
		BackoffMin:     5 * time.Second,
		BackoffMax:     10 * time.Second,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(runCtx) }()

	waitCondition(t, 5*time.Second, func() bool {
		agent.mu.Lock()
		defer agent.mu.Unlock()
		return len(agent.pendingReports) == 1
	}, "agent did not queue pendingReport into backoff after 503")

	cancel()
	select {
	case runErr := <-done:
		if runErr != nil {
			t.Fatalf("expected clean nil shutdown from pendingReport backoff, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent hung during pendingReport backoff shutdown")
	}
	if got := analyzer.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Analyze call, got %d", got)
	}
	mu.Lock()
	callsCopy := append([]capturedMutation(nil), recordCalls...)
	mu.Unlock()
	if len(callsCopy) != 2 {
		t.Fatalf("expected 2 RecordAttempt calls (503 + shutdown drain), got %d", len(callsCopy))
	}
	assertIdenticalMutations(t, "POST /attempts backoff drain", callsCopy, 2)

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 || page.Reactions[0].State != domain.BlockReactionStateRecommended || page.Reactions[0].AttemptCount != 1 {
		t.Fatalf("expected durable recommended reaction after backoff shutdown drain, got %+v err=%v", page, err)
	}
	verifyNextAgentRunsZeroAnalyses(t, env, b.ID, tok)
}

func TestAgentShutdownDoesNotMutateStaleOrResolvedAttempts(t *testing.T) {
	t.Run("stale_recovered_unknown_start", testShutdownStaleRecoveredStart)
	t.Run("owner_resolved_before_report_drain", testShutdownOwnerResolvedReport)
	t.Run("foreign_attempt_untouched_when_start_uncommitted", testShutdownForeignAttemptStart)
}

func testShutdownStaleRecoveredStart(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown stale start")
	_, sc, _ := env.bind(reqID, "shutdown-stale-start")

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelledOnce atomic.Bool
	var recordCalled atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
				recordCalled.Store(true)
			}
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") && cancelledOnce.CompareAndSwap(false, true) {
				_ = dropAfterCommit(req, base, http.StatusOK)
				// Daemon restart transitions analyzing -> unknown before shutdown drain checks live state.
				if err := env.store.RecoverBlockReactions(t.Context()); err != nil {
					return nil, err
				}
				cancel()
				return nil, context.Canceled
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "stale-shutdown-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil shutdown on stale Start, got %v", runErr)
	}
	if analyzer.calls.Load() != 0 || recordCalled.Load() {
		t.Fatalf("stale recovered start must not run Analyze (%d) or RecordAttempt (%v)", analyzer.calls.Load(), recordCalled.Load())
	}
	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 || page.Reactions[0].State != domain.BlockReactionStateUnknown ||
		page.Reactions[0].UnknownReason != domain.BlockReactionUnknownDaemonRestart {
		t.Fatalf("expected untouched unknown/daemon_restart reaction, got %+v err=%v", page, err)
	}
}

func testShutdownOwnerResolvedReport(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown already resolved report")
	_, sc, _ := env.bind(reqID, "shutdown-resolved-report")

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelledOnce atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") && cancelledOnce.CompareAndSwap(false, true) {
				page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
				if err != nil || len(page.Reactions) != 1 {
					return nil, errors.New("unexpected reaction lookup")
				}
				rx := page.Reactions[0]
				if _, err := env.ownerClient.ResolveReaction(t.Context(), rx.ID, uuid.NewV4().String(), store.ResolveBlockReactionInput{
					Action:          domain.BlockReactionResolveUnknown,
					ExpectedVersion: rx.Version,
				}); err != nil {
					return nil, err
				}
				cancel()
				return nil, context.Canceled
			}
			return base.RoundTrip(req)
		},
	}

	agent, err := NewAgent(sc, DeterministicAnalyzer{}, AgentOptions{
		HandlerID:      "resolved-shutdown-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil shutdown when attempt already resolved, got %v", runErr)
	}
	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 || page.Reactions[0].State != domain.BlockReactionStateUnknown ||
		page.Reactions[0].UnknownReason != domain.BlockReactionUnknownAbandonedAttempt {
		t.Fatalf("expected untouched unknown/abandoned_attempt reaction, got %+v err=%v", page, err)
	}
}

func testShutdownForeignAttemptStart(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown foreign attempt")
	b, sc, tok := env.bind(reqID, "shutdown-foreign-attempt")

	otherClient, err := NewScopedClient(localtest.Daemon(t, env.srv.URL), b.ID, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer otherClient.Close()

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelledOnce atomic.Bool
	var recordCalled atomic.Bool
	var foreignAttemptID atomic.Value
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
				recordCalled.Store(true)
			}
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") && cancelledOnce.CompareAndSwap(false, true) {
				// Simulate Start cancelled before reaching server while another worker claims the reaction.
				page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
				if err != nil || len(page.Reactions) != 1 {
					return nil, errors.New("unexpected reaction lookup")
				}
				rx := page.Reactions[0]
				started, err := otherClient.Start(t.Context(), rx.ID, uuid.NewV4().String(), store.StartBlockReactionInput{
					ExpectedVersion: rx.Version,
					HandlerID:       "other-worker",
				})
				if err != nil {
					return nil, err
				}
				foreignAttemptID.Store(started.Attempt.ID)
				cancel()
				return nil, context.Canceled
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "foreign-guard-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil shutdown with foreign attempt active, got %v", runErr)
	}
	if analyzer.calls.Load() != 0 || recordCalled.Load() {
		t.Fatalf("must not touch foreign attempt: analyze=%d recordCalled=%v", analyzer.calls.Load(), recordCalled.Load())
	}
	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 || page.Reactions[0].State != domain.BlockReactionStateAnalyzing ||
		page.Reactions[0].ActiveAttemptID != foreignAttemptID.Load() {
		t.Fatalf("expected foreign analyzing attempt %v to remain untouched, got %+v err=%v", foreignAttemptID.Load(), page, err)
	}
}

func TestAgentShutdownBoundedExitWhenDaemonUnavailable(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Shutdown bounded exit when daemon hangs")
	_, sc, _ := env.bind(reqID, "shutdown-bounded-hang")

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var cancelledOnce atomic.Bool
	var shutdownStart time.Time
	var mu sync.Mutex
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if cancelledOnce.Load() {
				// Simulate a hung/unreachable daemon that never answers until shutdownCtx expires.
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") && cancelledOnce.CompareAndSwap(false, true) {
				_ = dropAfterCommit(req, base, http.StatusOK)
				mu.Lock()
				shutdownStart = time.Now()
				mu.Unlock()
				cancel()
				return nil, context.Canceled
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "bounded-hang-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	agent.shutdownTimeout = 250 * time.Millisecond

	if runErr := agent.Run(runCtx); runErr != nil {
		t.Fatalf("expected clean nil bounded shutdown on hung daemon, got %v", runErr)
	}
	mu.Lock()
	elapsed := time.Since(shutdownStart)
	mu.Unlock()
	if elapsed > 2*time.Second {
		t.Fatalf("shutdown drain exceeded bounded timeout: elapsed=%v (limit 250ms)", elapsed)
	}
	if got := analyzer.calls.Load(); got != 0 {
		t.Fatalf("expected 0 Analyze calls on hung shutdown, got %d", got)
	}
}
