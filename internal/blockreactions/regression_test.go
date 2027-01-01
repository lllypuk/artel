package blockreactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type scriptedRoundTripper struct {
	base http.RoundTripper
	fn   func(req *http.Request, base http.RoundTripper) (*http.Response, error)
}

func (s *scriptedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return s.fn(req, s.base)
}

func dropAfterCommit(req *http.Request, base http.RoundTripper, wantStatus int) error {
	resp, err := base.RoundTrip(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantStatus {
		return fmt.Errorf("expected HTTP %d before simulated response loss, got %d", wantStatus, resp.StatusCode)
	}
	return errors.New("simulated response loss after server commit")
}

func TestAnalyzerDistinguishesACPSetupTimeoutAndPromptTimeout(t *testing.T) {
	analyzer := DeterministicAnalyzer{}
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	rxID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	baseReaction := domain.BlockReaction{ID: rxID, RequestID: reqID, ProjectID: projID}

	// Setup timeout (PromptStartedAt == nil, TurnPhase == "setup") must NOT claim editing started.
	setupRes := analyzer.Analyze(t.Context(), baseReaction, domain.BlockReactionContext{
		ReactionID:  rxID,
		RequestID:   reqID,
		ProjectID:   projID,
		BlockActive: true,
		BlockSource: domain.RequestBlockSourceACP,
		CauseCode:   domain.BlockCauseACPTurnTimeout,
		Participant: cardID,
		ACP: &domain.BlockReactionACPContext{
			Participant:     cardID,
			Role:            "developer",
			CardID:          cardID,
			CardState:       "development",
			AssignmentPhase: "blocked",
			TurnPhase:       "setup",
			TurnOutcome:     "timeout",
			FailureKind:     "timeout",
			PromptStartedAt: nil,
		},
	})
	if setupRes.Outcome != domain.BlockReactionAttemptRecommended || setupRes.Recommendation == nil {
		t.Fatalf("unexpected setup timeout outcome: %+v", setupRes)
	}
	if setupRes.Recommendation.RecommendedAction != domain.BlockActionInspectACPBlock {
		t.Fatalf("expected inspect_acp_block for setup timeout, got %s", setupRes.Recommendation.RecommendedAction)
	}
	lowerSetup := strings.ToLower(setupRes.Recommendation.CauseSummary + " " + setupRes.Recommendation.ActionSummary)
	if !strings.Contains(lowerSetup, "before prompt") || strings.Contains(lowerSetup, "after prompt start") || strings.Contains(lowerSetup, "changes may be partial") {
		t.Fatalf("setup timeout text misleading: %q", lowerSetup)
	}

	// Post-prompt timeout (PromptStartedAt != nil, TurnPhase == "prompt") must advise workspace/git inspection.
	promptTS := time.Now().UTC().Format(time.RFC3339Nano)
	promptRes := analyzer.Analyze(t.Context(), baseReaction, domain.BlockReactionContext{
		ReactionID:  rxID,
		RequestID:   reqID,
		ProjectID:   projID,
		BlockActive: true,
		BlockSource: domain.RequestBlockSourceACP,
		CauseCode:   domain.BlockCauseACPTurnTimeout,
		Participant: cardID,
		ACP: &domain.BlockReactionACPContext{
			Participant:     cardID,
			Role:            "developer",
			CardID:          cardID,
			CardState:       "development",
			AssignmentPhase: "blocked",
			TurnPhase:       "prompt",
			TurnOutcome:     "timeout",
			FailureKind:     "timeout",
			PromptStartedAt: &promptTS,
		},
	})
	if promptRes.Outcome != domain.BlockReactionAttemptRecommended || promptRes.Recommendation == nil {
		t.Fatalf("unexpected prompt timeout outcome: %+v", promptRes)
	}
	if promptRes.Recommendation.RecommendedAction != domain.BlockActionInspectWorkspaceAndGit {
		t.Fatalf("expected inspect_workspace_and_git for post-prompt timeout, got %s", promptRes.Recommendation.RecommendedAction)
	}
	if !strings.Contains(strings.ToLower(promptRes.Recommendation.CauseSummary), "after prompt start") {
		t.Fatalf("expected after prompt start in post-prompt timeout summary: %q", promptRes.Recommendation.CauseSummary)
	}

	// Setup interrupted vs post-prompt interrupted.
	setupInt := analyzer.Analyze(t.Context(), baseReaction, domain.BlockReactionContext{
		ReactionID:  rxID,
		RequestID:   reqID,
		ProjectID:   projID,
		BlockActive: true,
		BlockSource: domain.RequestBlockSourceACP,
		CauseCode:   domain.BlockCauseACPTurnInterrupted,
		Participant: cardID,
		ACP: &domain.BlockReactionACPContext{
			Participant:     cardID,
			Role:            "developer",
			CardID:          cardID,
			CardState:       "development",
			AssignmentPhase: "blocked",
			TurnPhase:       "setup",
			TurnOutcome:     "interrupted",
			FailureKind:     "daemon_restart",
		},
	})
	if setupInt.Recommendation == nil || setupInt.Recommendation.RecommendedAction != domain.BlockActionInspectACPBlock {
		t.Fatalf("expected inspect_acp_block for setup interruption, got %+v", setupInt)
	}
}

func TestAgentPendingStartTransientGetReactionPageRetriesWithSameKey(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Pending start recovery")
	_, sc, _ := env.bind(reqID, "start-retry-1")

	var mu sync.Mutex
	var startKeys []string
	var droppedStart atomic.Bool
	var failedLiveGet atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") {
				mu.Lock()
				startKeys = append(startKeys, req.Header.Get("Idempotency-Key"))
				mu.Unlock()
				if droppedStart.CompareAndSwap(false, true) {
					return nil, dropAfterCommit(req, base, http.StatusOK)
				}
			}
			if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/reactions/") &&
				!strings.HasSuffix(req.URL.Path, "/context") && droppedStart.Load() &&
				failedLiveGet.CompareAndSwap(false, true) {
				return nil, errors.New("simulated transient GetReactionPage error")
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
		HandlerID:      "start-retry-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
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
		page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
		return err == nil && len(page.Reactions) == 1 && page.Reactions[0].State == domain.BlockReactionStateRecommended
	}, "agent did not recover analyzing attempt after transient GetReactionPage error")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("unexpected cancel error: %v", err)
	}
	if got := analyzer.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 analysis call, got %d", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(startKeys) < 3 {
		t.Fatalf("expected initial start + replay before failed GetReactionPage + replay before successful GetReactionPage, got %v", startKeys)
	}
	for _, k := range startKeys[1:] {
		if k != startKeys[0] {
			t.Fatalf("expected identical Idempotency-Key on all Start replays, got %v", startKeys)
		}
	}
}

func TestAgentPendingStartSkipsStaleAttemptAfterRestartRecovery(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Stale pending start")
	_, sc, _ := env.bind(reqID, "start-retry-2")

	var droppedStart atomic.Bool
	var recoveredOnce atomic.Bool
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: sc.pageClient.Transport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") && droppedStart.CompareAndSwap(false, true) {
				return nil, dropAfterCommit(req, base, http.StatusOK)
			}
			if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/reactions/") &&
				!strings.HasSuffix(req.URL.Path, "/context") && droppedStart.Load() &&
				recoveredOnce.CompareAndSwap(false, true) {
				// Simulate daemon restart recovering analyzing -> unknown before live check runs.
				if err := env.store.RecoverBlockReactions(t.Context()); err != nil {
					return nil, err
				}
				return nil, errors.New("simulated transient error across restart")
			}
			return base.RoundTrip(req)
		},
	}

	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	var sawRecovery atomic.Bool
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "stale-start-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent: func(ev AgentEvent) error {
			if ev.Type == "recovery_required" {
				sawRecovery.Store(true)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(runCtx) }()

	waitCondition(t, 5*time.Second, sawRecovery.Load, "agent did not surface recovery_required for recovered stale start")
	time.Sleep(150 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("unexpected cancel error: %v", err)
	}
	if got := analyzer.calls.Load(); got != 0 {
		t.Fatalf("stale analyzing attempt recovered to unknown must run 0 analyses, got %d", got)
	}
}

func TestAgentFatalOnEventErrorsPropagateFromAllFlushPaths(t *testing.T) {
	cases := []struct {
		name        string
		dropPathSub string
		failEvent   string
	}{
		{name: "flushPendingReports", dropPathSub: "/attempts/", failEvent: "analysis_recorded"},
		{name: "flushPendingStarts", dropPathSub: "/start", failEvent: "analysis_started"},
		{name: "flushPendingAcks", dropPathSub: "/ack", failEvent: "reaction_received"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestBlockEnv(t)
			reqID, _ := env.createReviewBlockedRequest("Fatal emit " + tc.name)
			_, sc, _ := env.bind(reqID, "emit-"+strings.ToLower(tc.name))

			var dropped atomic.Bool
			sc.pageClient.Transport = &scriptedRoundTripper{
				base: sc.pageClient.Transport,
				fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
					if req.Method == http.MethodPost && strings.Contains(req.URL.Path, tc.dropPathSub) && dropped.CompareAndSwap(false, true) {
						return nil, dropAfterCommit(req, base, http.StatusOK)
					}
					return base.RoundTrip(req)
				},
			}

			agent, err := NewAgent(sc, DeterministicAnalyzer{}, AgentOptions{
				HandlerID:      "fatal-emit-handler",
				RetryInterval:  40 * time.Millisecond,
				BackoffMin:     20 * time.Millisecond,
				BackoffMax:     60 * time.Millisecond,
				AnalyzeTimeout: 2 * time.Second,
				OnEvent: func(ev AgentEvent) error {
					if ev.Type == tc.failEvent {
						return io.ErrClosedPipe
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}

			runCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			runErr := agent.Run(runCtx)
			if !errors.Is(runErr, io.ErrClosedPipe) {
				t.Fatalf("%s: expected Agent.Run to exit with io.ErrClosedPipe, got %v", tc.name, runErr)
			}
			if !dropped.Load() {
				t.Fatalf("%s: expected post-commit drop to exercise flush path", tc.name)
			}
		})
	}
}

func verifyNextHealthyAgentCompletes(t *testing.T, env *testBlockEnv, bindingID, token, rxID string) {
	t.Helper()
	sc2, err := NewScopedClient(localtest.Daemon(t, env.srv.URL), bindingID, token)
	if err != nil {
		t.Fatal(err)
	}
	defer sc2.Close()
	agent2, err := NewAgent(sc2, DeterministicAnalyzer{}, AgentOptions{
		HandlerID:      "healthy-replacement-agent",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- agent2.Run(runCtx2) }()

	waitCondition(t, 5*time.Second, func() bool {
		d, err := env.ownerClient.GetReactionPage(t.Context(), rxID, store.BlockReactionDetailQuery{})
		return err == nil && d.Reaction.State == domain.BlockReactionStateRecommended && d.Reaction.AttemptCount == 2
	}, "next healthy agent instance did not automatically analyze released reaction")

	cancel2()
	if err := <-done2; err != nil {
		t.Fatalf("unexpected agent2 cancel error: %v", err)
	}
}

func wrapEmitFailureTransport(base http.RoundTripper, dropStartResponse, failReleaseCall bool) (http.RoundTripper, *atomic.Bool, *atomic.Bool) {
	var droppedStart atomic.Bool
	var releaseAttempted atomic.Bool
	tr := &scriptedRoundTripper{
		base: base,
		fn: func(req *http.Request, inner http.RoundTripper) (*http.Response, error) {
			if dropStartResponse && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/start") && droppedStart.CompareAndSwap(false, true) {
				return nil, dropAfterCommit(req, inner, http.StatusOK)
			}
			if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
				releaseAttempted.Store(true)
				if failReleaseCall {
					return nil, errors.New("simulated release RecordAttempt failure")
				}
			}
			return inner.RoundTrip(req)
		},
	}
	return tr, &droppedStart, &releaseAttempted
}

func assertReactionReleasedPreAnalysis(t *testing.T, env *testBlockEnv, rxID string) {
	t.Helper()
	detail, err := env.ownerClient.GetReactionPage(t.Context(), rxID, store.BlockReactionDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Reaction.State != domain.BlockReactionStateReceived || detail.Reaction.ActiveAttemptID != "" ||
		detail.Reaction.LastFailureReason != domain.BlockReactionFailureHandlerUnavailable {
		t.Fatalf("expected reaction released to received/handler_unavailable, got %+v", detail.Reaction)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].State != domain.BlockReactionAttemptRetryableFailure ||
		detail.Attempts[0].FailureReason != domain.BlockReactionFailureHandlerUnavailable {
		t.Fatalf("expected attempt 1 recorded as retryable_failure/handler_unavailable, got %+v", detail.Attempts)
	}
}

func runAnalysisStartedEmitFailureCase(t *testing.T, name string, dropStartResponse, failReleaseCall bool) {
	t.Helper()
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Emit failure release " + name)
	b, sc1, tok := env.bind(reqID, "emit-release-"+strings.ReplaceAll(name, "_", "-"))

	tr, droppedStart, releaseAttempted := wrapEmitFailureTransport(sc1.pageClient.Transport, dropStartResponse, failReleaseCall)
	sc1.pageClient.Transport = tr

	analyzer1 := &funcAnalyzer{
		fn: func(ctx context.Context, _ int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}
	var emitFailed atomic.Bool
	var emitAfterFailure atomic.Bool
	agent1, err := NewAgent(sc1, analyzer1, AgentOptions{
		HandlerID:      "broken-output-agent",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent: func(ev AgentEvent) error {
			if emitFailed.Load() {
				emitAfterFailure.Store(true)
				return io.ErrClosedPipe
			}
			if ev.Type == "analysis_started" {
				emitFailed.Store(true)
				return io.ErrClosedPipe
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx1, cancel1 := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel1()
	if runErr := agent1.Run(runCtx1); !errors.Is(runErr, io.ErrClosedPipe) {
		t.Fatalf("expected original io.ErrClosedPipe, got %v", runErr)
	}
	if dropStartResponse && !droppedStart.Load() {
		t.Fatal("expected post-commit drop on Start to exercise flushPendingStarts")
	}
	if !releaseAttempted.Load() || analyzer1.calls.Load() != 0 || emitAfterFailure.Load() {
		t.Fatalf("releaseAttempted=%v analyzeCalls=%d emitAfterFailure=%v", releaseAttempted.Load(), analyzer1.calls.Load(), emitAfterFailure.Load())
	}

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", page, err)
	}
	rxID := page.Reactions[0].ID
	if failReleaseCall {
		return
	}
	assertReactionReleasedPreAnalysis(t, env, rxID)
	verifyNextHealthyAgentCompletes(t, env, b.ID, tok, rxID)
}

func TestAgentAnalysisStartedEmitFailureReleasesAttemptForNextInstance(t *testing.T) {
	for _, tc := range []struct {
		name              string
		dropStartResponse bool
		failReleaseCall   bool
	}{
		{name: "normal_start_releases_for_next_instance", dropStartResponse: false, failReleaseCall: false},
		{name: "replayed_start_releases_for_next_instance", dropStartResponse: true, failReleaseCall: false},
		{name: "normal_start_preserves_emit_err_when_release_fails", dropStartResponse: false, failReleaseCall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runAnalysisStartedEmitFailureCase(t, tc.name, tc.dropStartResponse, tc.failReleaseCall)
		})
	}
}

func TestClientAndAgentEnforceUTF8ByteLimitsWithoutStuckAnalyzing(t *testing.T) {
	// 1100 Cyrillic runes = 2200 UTF-8 bytes (> domain.MaxBlockSummaryBytes=2048, < 2048 runes).
	oversizedUTF8 := strings.Repeat("б", 1100)
	if len(oversizedUTF8) <= domain.MaxBlockSummaryBytes {
		t.Fatalf("test fixture not oversized: %d bytes", len(oversizedUTF8))
	}

	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("UTF-8 byte limit test")
	_, sc, _ := env.bind(reqID, "utf8-check-worker")

	// 1. Direct ScopedClient.RecordAttempt rejects oversized UTF-8 client-side before any HTTP call.
	var httpCalled atomic.Bool
	origTransport := sc.pageClient.Transport
	sc.pageClient.Transport = &scriptedRoundTripper{
		base: origTransport,
		fn: func(req *http.Request, base http.RoundTripper) (*http.Response, error) {
			httpCalled.Store(true)
			return base.RoundTrip(req)
		},
	}
	_, err := sc.RecordAttempt(t.Context(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), store.RecordBlockReactionAttemptInput{
		Outcome: domain.BlockReactionAttemptRecommended,
		Recommendation: &domain.BlockRecommendation{
			Classification:    domain.BlockCauseReviewRoundLimitFailed,
			CauseSummary:      oversizedUTF8,
			RecommendedAction: domain.BlockActionInspectReviewFindings,
			ActionSummary:     "valid action summary",
		},
	})
	if err == nil || httpCalled.Load() {
		t.Fatalf("expected local UTF-8 byte-limit rejection without HTTP call: err=%v httpCalled=%v", err, httpCalled.Load())
	}
	sc.pageClient.Transport = origTransport

	// 2. Agent converts an invalid recommendation from a custom Analyzer into unknown/ambiguous_outcome cleanly.
	badAnalyzer := &funcAnalyzer{
		fn: func(context.Context, int32, domain.BlockReaction, domain.BlockReactionContext) AnalyzeResult {
			return AnalyzeResult{
				Outcome: domain.BlockReactionAttemptRecommended,
				Recommendation: &domain.BlockRecommendation{
					Classification:    domain.BlockCauseReviewRoundLimitFailed,
					CauseSummary:      oversizedUTF8,
					RecommendedAction: domain.BlockActionInspectReviewFindings,
					ActionSummary:     "valid summary",
				},
			}
		},
	}
	agent, err := NewAgent(sc, badAnalyzer, AgentOptions{
		HandlerID:      "utf8-agent",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     60 * time.Millisecond,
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
		page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
		return err == nil && len(page.Reactions) == 1 && page.Reactions[0].State == domain.BlockReactionStateUnknown &&
			page.Reactions[0].UnknownReason == domain.BlockReactionUnknownAmbiguousOutcome
	}, "agent did not transition invalid oversized UTF-8 recommendation to unknown/ambiguous_outcome")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("unexpected cancel error: %v", err)
	}
}

func TestBuildRecoveryGuideDistinguishesBindingRevokedAndClearedBlock(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	base := domain.BlockReaction{
		ID:            uuid.NewV4().String(),
		RequestID:     uuid.NewV4().String(),
		BindingID:     uuid.NewV4().String(),
		RecipientID:   "triage-revoked",
		State:         domain.BlockReactionStateUnknown,
		Version:       4,
		UnknownReason: domain.BlockReactionUnknownDaemonRestart,
		SupersededAt:  &now,
	}

	revoked := base
	revoked.SupersededReason = domain.BlockReactionSupersededBindingRevoked
	revGuide := BuildRecoveryGuide(revoked)
	if revGuide == nil {
		t.Fatal("expected recovery guide for binding_revoked unknown reaction")
	}
	revText := strings.Join(revGuide.Steps, "\n")
	if !strings.Contains(revText, "block-reactions bind") || !strings.Contains(revText, "--action received") || !strings.Contains(revText, "replacement_reaction_id") {
		t.Fatalf("binding_revoked recovery guide missing rebind/replacement instructions: %+v", revGuide)
	}

	cleared := base
	cleared.SupersededReason = domain.BlockReactionSupersededBlockCleared
	clearGuide := BuildRecoveryGuide(cleared)
	if clearGuide == nil {
		t.Fatal("expected recovery guide for block_cleared unknown reaction")
	}
	clearText := strings.Join(clearGuide.Steps, "\n")
	if strings.Contains(clearText, "--action received") || !strings.Contains(clearText, "--action dismissed") {
		t.Fatalf("block_cleared recovery guide must only advise dismiss: %+v", clearGuide)
	}
}

func TestAgentPrunesBackoffForDisappearedReactions(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Backoff prune test")
	_, sc, _ := env.bind(reqID, "prune-worker")

	agent, err := NewAgent(sc, DeterministicAnalyzer{}, AgentOptions{
		HandlerID:     "prune-handler",
		RetryInterval: 5 * time.Second,
		BackoffMin:    50 * time.Millisecond,
		BackoffMax:    200 * time.Millisecond,
		OnEvent:       func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	vanishedID := uuid.NewV4().String()
	agent.mu.Lock()
	agent.backoff[vanishedID] = backoffState{failures: 2, nextAttempt: time.Now().Add(-1 * time.Second)}
	agent.mu.Unlock()

	if w := agent.nextWait(false); w != 20*time.Millisecond {
		t.Fatalf("expected overdue backoff before prune to clamp wait to 20ms, got %v", w)
	}
	if _, err := agent.reconcileOnce(t.Context()); err != nil {
		t.Fatalf("reconcileOnce failed: %v", err)
	}
	agent.mu.Lock()
	_, stillPresent := agent.backoff[vanishedID]
	agent.mu.Unlock()
	if stillPresent {
		t.Fatal("expected vanished reaction backoff entry to be pruned after full reconcile")
	}
	if w := agent.nextWait(false); w != 5*time.Second {
		t.Fatalf("expected normal RetryInterval (5s) after pruning vanished backoff, got %v", w)
	}
}

func TestScopedClientListAllReactionsShrinksPageOnOversizedResponse(t *testing.T) {
	instID := uuid.NewV4().String()
	bindingID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	all := make([]domain.BlockReaction, 5)
	for i := range all {
		all[i] = domain.BlockReaction{
			Seq:         int64(i + 1),
			ID:          uuid.NewV4().String(),
			RequestID:   reqID,
			ProjectID:   projID,
			BindingID:   bindingID,
			RecipientID: "paging-test",
			SourceID:    fmt.Sprintf("src-%d", i+1),
			BlockSource: domain.RequestBlockSourceReview,
			State:       domain.BlockReactionStatePending,
			Version:     1,
		}
	}

	var observedLimits []int
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		observedLimits = append(observedLimits, limit)
		if limit > 2 {
			// Return oversized body (> maxResponseBytes = 4 MiB) to force limit halving on same cursor.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(strings.Repeat(" ", maxResponseBytes+128)))
			return
		}
		var pageItems []domain.BlockReaction
		for _, item := range all {
			if item.Seq > after {
				pageItems = append(pageItems, item)
			}
		}
		hasMore := len(pageItems) > limit
		if hasMore {
			pageItems = pageItems[:limit]
		}
		nextAfter := after
		if len(pageItems) > 0 {
			nextAfter = pageItems[len(pageItems)-1].Seq
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(store.BlockReactionPage{
			InstanceID: instID,
			Reactions:  pageItems,
			NextAfter:  nextAfter,
			HasMore:    hasMore,
		})
	}))
	defer srv.Close()

	sc, err := NewScopedClient(localtest.Daemon(t, srv.URL), bindingID, local.BlockReactionTokenPrefix+strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	got, gotInst, err := sc.ListAllReactions(t.Context(), store.BlockReactionQuery{Limit: 8})
	if err != nil {
		t.Fatalf("ListAllReactions failed: %v", err)
	}
	if gotInst != instID || len(got) != len(all) {
		t.Fatalf("unexpected reactions: inst=%s len=%d want=%d", gotInst, len(got), len(all))
	}
	if len(observedLimits) < 3 || observedLimits[0] != 8 || observedLimits[1] != 4 || observedLimits[2] != 2 {
		t.Fatalf("expected limit halving 8 -> 4 -> 2, got %v", observedLimits)
	}
}

func TestScopedWatchDeduplicatesInjectedDuplicateFrameOnReconnect(t *testing.T) {
	instID := uuid.NewV4().String()
	bindingID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	ev1 := domain.RequestEvent{
		Seq:         1,
		EventID:     uuid.NewV4().String(),
		InstanceID:  instID,
		RequestID:   reqID,
		ProjectID:   projID,
		Kind:        domain.RequestEventWorkBlocked,
		BlockSource: domain.RequestBlockSourceReview,
		ReviewID:    uuid.NewV4().String(),
		ReviewState: "failed",
		OccurredAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	ev2 := domain.RequestEvent{
		Seq:         2,
		EventID:     uuid.NewV4().String(),
		InstanceID:  instID,
		RequestID:   reqID,
		ProjectID:   projID,
		Kind:        domain.RequestEventWorkBlocked,
		BlockSource: domain.RequestBlockSourceACP,
		Participant: domain.Coordinator,
		OccurredAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}
	raw1, _ := json.Marshal(ev1)
	raw2, _ := json.Marshal(ev2)

	var connNum atomic.Int32
	var reconnectLastID atomic.Value
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Artel-Instance-ID", instID)
		flusher, _ := w.(http.Flusher)
		if n == 1 {
			_, _ = fmt.Fprintf(w, "id: 1\nevent: work_blocked\ndata: %s\n\n", raw1)
			if flusher != nil {
				flusher.Flush()
			}
			// Drop stream cleanly to trigger reconnect.
			return
		}
		reconnectLastID.Store(r.Header.Get("Last-Event-ID"))
		// Inject duplicate ev1 BEFORE ev2 so client MUST read and deduplicate ev1 on the wire.
		_, _ = fmt.Fprintf(w, "id: 1\nevent: work_blocked\ndata: %s\n\n", raw1)
		_, _ = fmt.Fprintf(w, "id: 2\nevent: work_blocked\ndata: %s\n\n", raw2)
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	sc, err := NewScopedClient(localtest.Daemon(t, srv.URL), bindingID, local.BlockReactionTokenPrefix+strings.Repeat("f", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	cursorPath := filepath.Join(t.TempDir(), "priv", "dedup.cursor.json")
	watchCtx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var mu sync.Mutex
	var received []string
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- sc.WatchEvents(watchCtx, WatchOptions{
			CursorFile:   cursorPath,
			ReconnectMin: 10 * time.Millisecond,
			ReconnectMax: 20 * time.Millisecond,
			OnEvent: func(ev domain.RequestEvent) error {
				mu.Lock()
				received = append(received, ev.EventID)
				mu.Unlock()
				if ev.Seq == 2 {
					cancel()
				}
				return nil
			},
		})
	}()

	select {
	case err := <-watchDone:
		if err != nil {
			t.Fatalf("WatchEvents failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ev2 after reconnect")
	}

	if got, _ := reconnectLastID.Load().(string); got != "1" {
		t.Fatalf("expected reconnect Last-Event-ID=1, got %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 || received[0] != ev1.EventID || received[1] != ev2.EventID {
		t.Fatalf("expected exact deduplicated callback sequence [ev1, ev2], got %v", received)
	}
	saved, exists, err := LoadCursor(cursorPath)
	if err != nil || !exists || saved.LastSeq != 2 || saved.LastEventID != ev2.EventID {
		t.Fatalf("unexpected final cursor: exists=%v err=%v state=%+v", exists, err, saved)
	}
}

// Observable failure (Revmux 03-final #6): card review block reaction
// recommendations MUST include --card when BlockReactionReviewContext.CardID is set.
func TestDeterministicAnalyzerCardReviewIncludesCardFlag(t *testing.T) {
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	rvID := uuid.NewV4().String()
	res := DeterministicAnalyzer{}.Analyze(t.Context(), domain.BlockReaction{
		ID: uuid.NewV4().String(), RequestID: reqID, BlockSource: domain.RequestBlockSourceReview, ReviewID: rvID,
	}, domain.BlockReactionContext{
		RequestID: reqID, ProjectID: uuid.NewV4().String(), BlockSource: domain.RequestBlockSourceReview, CauseCode: domain.BlockCauseReviewDegraded,
		Review: &domain.BlockReactionReviewContext{
			ReviewID: rvID, CardID: cardID, Round: 1, Cycle: 1, TotalRounds: 1,
			State: string(domain.RequestReviewDegraded), SourcesExpected: 2, SourcesReported: 1, SourcesDegradedCount: 1,
		},
	})
	wantFlag := "--request " + reqID + " --card " + cardID + " --review " + rvID
	if res.Recommendation == nil || len(res.Recommendation.Options) == 0 || !strings.Contains(res.Recommendation.Options[0].Summary, wantFlag) {
		t.Fatalf("expected --card flag in card review block reaction option, got %+v", res.Recommendation)
	}
}
