package blockreactions

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type testBlockEnv struct {
	t           *testing.T
	store       *store.Store
	srv         *httptest.Server
	ownerToken  string
	ownerClient *OwnerClient
	projectID   string
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed git binary in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newTestBlockEnv(t *testing.T) *testBlockEnv {
	t.Helper()
	dir := t.TempDir()
	dbDir := filepath.Join(dir, "db")
	if err := os.Mkdir(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dbDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	ownerToken := strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	var handler http.Handler
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler = api.Protect(ownerToken, u.Host, api.New(ctx, s))

	ownerClient, err := NewOwnerClient(localtest.Daemon(t, srv.URL), ownerToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ownerClient.Close)

	rootDir := filepath.Join(dir, "repo")
	if err := os.Mkdir(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, rootDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(rootDir, "README.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, rootDir, "add", "README.txt")
	runTestGit(t, rootDir, "-c", "user.name=Owner", "-c", "user.email=owner@example.invalid", "commit", "-qm", "base")

	name := "Block Reaction Fixture"
	mode := domain.ReviewModeRevmux
	res, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &name, RootPath: &rootDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(res.Body, &proj); err != nil {
		t.Fatal(err)
	}
	return &testBlockEnv{
		t:           t,
		store:       s,
		srv:         srv,
		ownerToken:  ownerToken,
		ownerClient: ownerClient,
		projectID:   proj.ID,
	}
}

func (e *testBlockEnv) callJSON(token, participant, method, path, key string, body, out any) {
	e.t.Helper()
	var reader *strings.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = strings.NewReader(string(b))
	} else {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.srv.URL+path, reader)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if participant != "" {
		req.Header.Set("X-Artel-Participant", participant)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := e.ownerClient.http.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("%s %s returned %d", method, path, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *testBlockEnv) createReviewBlockedRequest(goal string) (reqID, reviewID string) {
	e.t.Helper()
	ctx := e.t.Context()
	var req domain.Request
	e.callJSON(e.ownerToken, "", http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": e.projectID, "goal": goal, "protocol_version": domain.RequestProtocolReviewFlow,
	}, &req)
	path := "/acp/v1/requests/" + req.ID

	var coord app.RequestCredential
	e.callJSON(e.ownerToken, "", http.MethodGet, path+"/credentials/coordinator", "", nil, &coord)
	var started domain.Request
	e.callJSON(coord.Token, coord.Participant, http.MethodPost, path+"/start", uuid.NewV4().String(), map[string]any{}, &started)
	var card domain.RequestCard
	e.callJSON(coord.Token, coord.Participant, http.MethodPost, path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Card 1"}, &card)
	var dev app.RequestCredential
	e.callJSON(e.ownerToken, "", http.MethodGet, path+"/credentials/"+card.ID, "", nil, &dev)

	e.callJSON(dev.Token, dev.Participant, http.MethodPost, path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, nil)
	wtPath := started.Workspace.Path
	if err := os.WriteFile(filepath.Join(wtPath, "work.txt"), []byte("change\n"), 0o600); err != nil {
		e.t.Fatal(err)
	}
	runTestGit(e.t, wtPath, "add", "work.txt")
	runTestGit(e.t, wtPath, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", "dev change")
	headSHA := runTestGit(e.t, wtPath, "rev-parse", "HEAD")

	e.callJSON(dev.Token, dev.Participant, http.MethodPost, path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": headSHA,
	}, nil)
	e.callJSON(coord.Token, coord.Participant, http.MethodPost, path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 3, "reason": "verified",
	}, nil)
	policy := &store.ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 1}
	rvRes, err := e.store.MutateRequestVerified(ctx, store.RequestTarget{
		Actor: domain.Coordinator, Action: "request-review", RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headSHA, Verification: "checked locally",
	}, &store.RequestCommitGuard{ReviewPolicy: policy})
	if err != nil {
		e.t.Fatal(err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(rvRes.Body, &rv); err != nil {
		e.t.Fatal(err)
	}
	claimed, err := e.store.ClaimReview(ctx, e.projectID, 1)
	if err != nil || claimed == nil {
		e.t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := e.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID: "f-1", Severity: "major", Title: "Sensitive finding prose", File: "a.go", Line: 10,
		}},
	}, 1); err != nil {
		e.t.Fatal(err)
	}
	return req.ID, rv.ID
}

func (e *testBlockEnv) bind(reqID, recipient string) (domain.BlockReactionBinding, *ScopedClient, string) {
	e.t.Helper()
	token := local.BlockReactionTokenPrefix + strings.ReplaceAll(uuid.NewV4().String()+uuid.NewV4().String(), "-", "")
	b, err := e.ownerClient.CreateBinding(e.t.Context(), reqID, uuid.NewV4().String(), store.CreateBlockReactionBindingInput{
		RecipientID:   recipient,
		TokenVerifier: local.TokenVerifier(token),
	})
	if err != nil {
		e.t.Fatal(err)
	}
	sc, err := NewScopedClient(localtest.Daemon(e.t, e.srv.URL), b.ID, token)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(sc.Close)
	return b, sc, token
}

func TestDeterministicAnalyzerClassifiesReviewAndACPCauses(t *testing.T) {
	analyzer := DeterministicAnalyzer{}
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	rxID := uuid.NewV4().String()
	rvID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	evID := uuid.NewV4().String()
	baseReaction := domain.BlockReaction{ID: rxID, RequestID: reqID, ProjectID: projID}

	reviewCases := []struct {
		cause      string
		wantAction string
	}{
		{domain.BlockCauseReviewRoundLimitFailed, domain.BlockActionInspectReviewFindings},
		{domain.BlockCauseReviewRoundLimitDegraded, domain.BlockActionManualOwnerDecision},
		{domain.BlockCauseReviewDegraded, domain.BlockActionRetryDegradedReview},
		{domain.BlockCauseReviewError, domain.BlockActionInspectReviewError},
		{domain.BlockCauseReviewInterrupted, domain.BlockActionInspectReviewError},
	}
	for _, tc := range reviewCases {
		res := analyzer.Analyze(t.Context(), baseReaction, domain.BlockReactionContext{
			ReactionID:  rxID,
			RequestID:   reqID,
			ProjectID:   projID,
			BlockActive: true,
			BlockSource: domain.RequestBlockSourceReview,
			CauseCode:   tc.cause,
			EventID:     evID,
			Review: &domain.BlockReactionReviewContext{
				ReviewID:              rvID,
				Round:                 5,
				Cycle:                 2,
				TotalRounds:           5,
				State:                 "failed",
				RoundLimitReached:     strings.Contains(tc.cause, "limit"),
				HeadRevision:          strings.Repeat("a", 40),
				GatePassed:            false,
				GatingCount:           1,
				SourcesExpected:       2,
				SourcesReported:       2,
				FindingsCount:         2,
				FindingSeverityCounts: map[string]int{"major": 1, "minor": 1},
			},
		})
		if res.Outcome != domain.BlockReactionAttemptRecommended || res.Recommendation == nil {
			t.Fatalf("%s: expected recommended, got %+v", tc.cause, res)
		}
		if res.Recommendation.Classification != tc.cause || res.Recommendation.RecommendedAction != tc.wantAction || !res.Recommendation.AdvisoryOnly {
			t.Fatalf("%s: unexpected recommendation %+v", tc.cause, res.Recommendation)
		}
		if strings.Contains(tc.cause, "limit") {
			if !strings.Contains(res.Recommendation.ActionSummary, rvID) {
				t.Fatalf("%s: expected action_summary to cite exact review %s, got %q", tc.cause, rvID, res.Recommendation.ActionSummary)
			}
			combined := strings.ToLower(res.Recommendation.ActionSummary)
			for _, opt := range res.Recommendation.Options {
				combined += " " + strings.ToLower(opt.Label+" "+opt.Summary)
			}
			for _, forbidden := range []string{"raise", "increase", "adjust the configured round limit", "adjust the round limit"} {
				if strings.Contains(combined, forbidden) {
					t.Fatalf("%s at 5/5 must not suggest raising the hard round ceiling (%q in %q)", tc.cause, forbidden, combined)
				}
			}
		}
		if err := domain.NormalizeAndValidateBlockRecommendation(res.Recommendation); err != nil {
			t.Fatalf("%s: invalid recommendation: %v", tc.cause, err)
		}
	}

	acpCases := []struct {
		cause      string
		wantAction string
	}{
		{domain.BlockCauseACPSetupFailed, domain.BlockActionInspectACPBlock},
		{domain.BlockCauseACPTurnStalled, domain.BlockActionInspectACPBlock},
		{domain.BlockCauseACPTurnTimeout, domain.BlockActionInspectWorkspaceAndGit},
		{domain.BlockCauseACPTurnInterrupted, domain.BlockActionInspectWorkspaceAndGit},
		{domain.BlockCauseACPBlockedUnknown, domain.BlockActionManualOwnerDecision},
	}
	for _, tc := range acpCases {
		promptTS := time.Now().UTC().Format(time.RFC3339Nano)
		res := analyzer.Analyze(t.Context(), baseReaction, domain.BlockReactionContext{
			ReactionID:  rxID,
			RequestID:   reqID,
			ProjectID:   projID,
			BlockActive: true,
			BlockSource: domain.RequestBlockSourceACP,
			CauseCode:   tc.cause,
			Participant: cardID,
			EventID:     evID,
			ACP: &domain.BlockReactionACPContext{
				Participant:     cardID,
				Role:            "developer",
				CardID:          cardID,
				CardState:       "development",
				AssignmentPhase: "blocked",
				TurnPhase:       "prompt",
				TurnOutcome:     "stalled",
				FailureKind:     "no_handoff",
				PromptStartedAt: &promptTS,
			},
		})
		if res.Outcome != domain.BlockReactionAttemptRecommended || res.Recommendation == nil {
			t.Fatalf("%s: expected recommended, got %+v", tc.cause, res)
		}
		if res.Recommendation.Classification != tc.cause || res.Recommendation.RecommendedAction != tc.wantAction || !res.Recommendation.AdvisoryOnly {
			t.Fatalf("%s: unexpected recommendation %+v", tc.cause, res.Recommendation)
		}
		if err := domain.NormalizeAndValidateBlockRecommendation(res.Recommendation); err != nil {
			t.Fatalf("%s: invalid recommendation: %v", tc.cause, err)
		}
	}
}

type funcAnalyzer struct {
	calls atomic.Int32
	fn    func(ctx context.Context, call int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult
}

func (f *funcAnalyzer) Analyze(ctx context.Context, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
	n := f.calls.Add(1)
	return f.fn(ctx, n, r, blockCtx)
}

type dropAfterCommitAttemptRoundTripper struct {
	base    http.RoundTripper
	mu      sync.Mutex
	keys    []string
	dropped atomic.Bool
}

func (d *dropAfterCommitAttemptRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/attempts/") {
		d.mu.Lock()
		d.keys = append(d.keys, req.Header.Get("Idempotency-Key"))
		count := len(d.keys)
		d.mu.Unlock()
		// Let attempt 1 (retryable_failure) pass; on attempt 2 (recommended), actually commit
		// on the server and then drop the HTTP 200 response!
		if count == 2 && d.dropped.CompareAndSwap(false, true) {
			return nil, dropAfterCommit(req, d.base, http.StatusOK)
		}
	}
	return d.base.RoundTrip(req)
}

func waitCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestAgentRetryableFailureLostReportRecoveryAndRevocation(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Goal must not leak")
	b, sc, _ := env.bind(reqID, "triage-worker-1")

	// Drop the committed HTTP 200 response on the recommended RecordAttempt so Agent must
	// replay ONLY RecordAttempt with the exact same Idempotency-Key and NEVER re-invoke Analyzer.
	dropper := &dropAfterCommitAttemptRoundTripper{
		base: sc.pageClient.Transport,
	}
	sc.pageClient.Transport = dropper

	// Call 1 returns retryable_failure -> backoff -> Call 2 returns recommended (whose HTTP report drops once, then succeeds on retry!).
	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, call int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			if call == 1 {
				return AnalyzeResult{
					Outcome:       domain.BlockReactionAttemptRetryableFailure,
					FailureReason: domain.BlockReactionFailureAnalyzerUnavailable,
				}
			}
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}

	var mu sync.Mutex
	var events []AgentEvent
	cursorFile := filepath.Join(t.TempDir(), "priv", "cursor.json")
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		CursorFile:     cursorFile,
		HandlerID:      "unit-handler",
		RetryInterval:  50 * time.Millisecond,
		BackoffMin:     25 * time.Millisecond,
		BackoffMax:     100 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent: func(ev AgentEvent) error {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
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

	waitCondition(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range events {
			if ev.Type == "analysis_recorded" && ev.State == domain.BlockReactionStateRecommended {
				return true
			}
		}
		return false
	}, "agent did not complete idempotent replay and emit analysis_recorded(recommended)")

	if got := analyzer.calls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 analyzer calls (1 retryable_failure + 1 recommended without re-run on lost report), got %d", got)
	}
	if !dropper.dropped.Load() {
		t.Fatal("expected simulated post-commit response drop on recommended RecordAttempt")
	}
	dropper.mu.Lock()
	keysCopy := append([]string(nil), dropper.keys...)
	dropper.mu.Unlock()
	if len(keysCopy) != 3 || keysCopy[1] == "" || keysCopy[1] != keysCopy[2] {
		t.Fatalf("expected 3 RecordAttempt calls (retryable_failure + committed drop + same-key replay), got keys=%v", keysCopy)
	}

	// Revoking the binding must immediately terminate the live Agent with ErrUnauthorized.
	if _, err := env.ownerClient.RevokeBinding(t.Context(), b.ID, uuid.NewV4().String(), &b.Version); err != nil {
		t.Fatal(err)
	}
	select {
	case runErr := <-done:
		if !errors.Is(runErr, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized on revoke, got %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not exit promptly after binding revocation")
	}
}

func TestAgentDoesNotBlindRetryUnknownAndRespectsExplicitResolve(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Unknown outcome test")
	_, sc, _ := env.bind(reqID, "triage-worker-2")

	// Call 1 returns unknown (timeout); Agent must stop and emit recovery_required without calling Call 2 until owner resolves!
	analyzer := &funcAnalyzer{
		fn: func(ctx context.Context, call int32, r domain.BlockReaction, blockCtx domain.BlockReactionContext) AnalyzeResult {
			if call == 1 {
				return AnalyzeResult{
					Outcome:       domain.BlockReactionAttemptUnknown,
					UnknownReason: domain.BlockReactionUnknownTimeout,
				}
			}
			return DeterministicAnalyzer{}.Analyze(ctx, r, blockCtx)
		},
	}

	var mu sync.Mutex
	var sawRecovery atomic.Bool
	agent, err := NewAgent(sc, analyzer, AgentOptions{
		HandlerID:      "unknown-handler",
		RetryInterval:  40 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     80 * time.Millisecond,
		AnalyzeTimeout: 2 * time.Second,
		OnEvent: func(ev AgentEvent) error {
			mu.Lock()
			if ev.Type == "recovery_required" && ev.Recovery != nil {
				sawRecovery.Store(true)
			}
			mu.Unlock()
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

	waitCondition(t, 5*time.Second, sawRecovery.Load, "agent did not emit recovery_required on unknown reaction")

	time.Sleep(200 * time.Millisecond)
	if got := analyzer.calls.Load(); got != 1 {
		t.Fatalf("unknown reaction must never auto-retry; got %d analyzer calls", got)
	}

	page, err := env.ownerClient.ListReactions(t.Context(), store.BlockReactionQuery{RequestID: reqID})
	if err != nil || len(page.Reactions) != 1 || page.Reactions[0].State != domain.BlockReactionStateUnknown {
		t.Fatalf("unexpected reaction state: %+v err=%v", page, err)
	}
	rx := page.Reactions[0]
	if _, err := env.ownerClient.ResolveReaction(t.Context(), rx.ID, uuid.NewV4().String(), store.ResolveBlockReactionInput{
		Action:          domain.BlockReactionResolveReceived,
		ExpectedVersion: rx.Version,
	}); err != nil {
		t.Fatal(err)
	}

	waitCondition(t, 5*time.Second, func() bool {
		d, err := env.ownerClient.GetReactionPage(t.Context(), rx.ID, store.BlockReactionDetailQuery{})
		return err == nil && d.Reaction.State == domain.BlockReactionStateRecommended && d.Reaction.AttemptCount == 2
	}, "agent did not complete analysis after explicit owner resolve to received")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("unexpected clean cancel error: %v", err)
	}
}

func TestScopedCursorPersistenceAndBindingMismatch(t *testing.T) {
	env := newTestBlockEnv(t)
	reqID, _ := env.createReviewBlockedRequest("Cursor test")
	b1, sc1, _ := env.bind(reqID, "cursor-one")
	_, sc2, _ := env.bind(reqID, "cursor-two")

	cursorPath := filepath.Join(t.TempDir(), "priv", "scoped.cursor.json")
	watchCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- sc1.WatchEvents(watchCtx, WatchOptions{
			CursorFile: cursorPath,
			OnEvent: func(ev domain.RequestEvent) error {
				cancel()
				return nil
			},
		})
	}()
	select {
	case err := <-watchDone:
		if err != nil {
			t.Fatalf("sc1.WatchEvents failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sc1 did not receive work_blocked SSE event")
	}

	saved, exists, err := LoadCursor(cursorPath)
	if err != nil || !exists || saved.BindingID != b1.ID || saved.LastSeq < 1 {
		t.Fatalf("unexpected saved cursor: exists=%v err=%v state=%+v", exists, err, saved)
	}

	// Reusing binding 1's cursor file on binding 2 must fail with ErrCursorMismatch.
	err = sc2.WatchEvents(t.Context(), WatchOptions{
		CursorFile: cursorPath,
		OnEvent:    func(domain.RequestEvent) error { return nil },
	})
	if !errors.Is(err, ErrCursorMismatch) {
		t.Fatalf("expected ErrCursorMismatch for foreign binding cursor, got %v", err)
	}
}

func TestScopedClientRejectsNonPrefixedTokens(t *testing.T) {
	bindingID := uuid.NewV4().String()
	for _, bad := range []string{
		"",
		"   ",
		strings.Repeat("a", 64),
		local.BlockReactionTokenPrefix + strings.Repeat("A", 64),
		"artel_br2_" + strings.Repeat("a", 64),
	} {
		if _, err := NewScopedClient(local.DaemonConnection{}, bindingID, bad); err == nil {
			t.Fatalf("NewScopedClient unexpectedly accepted invalid token %q", bad)
		}
	}
	sc, err := NewScopedClient(local.DaemonConnection{}, bindingID, local.BlockReactionTokenPrefix+strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("NewScopedClient rejected valid prefixed token: %v", err)
	}
	sc.Close()
}

func startBlockReactionTLSFixture(t *testing.T, ownerDir, database string, handler http.HandlerFunc) *http.Server {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	record, cfg, err := local.NewDaemonTLS(listener.Addr().String(), database)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := local.AcquireOwner(ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.PublishDaemonRecord(ownerDir, lock, record); err != nil {
		_ = lock.Close()
		t.Fatal(err)
	}
	_ = lock.Close()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(tls.NewListener(listener, cfg)) }()
	t.Cleanup(func() {
		_ = srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("stop block-reaction TLS fixture: %v", err)
		}
	})
	return srv
}

func startResetCheckRunner(t *testing.T, ctx context.Context, mode string, sc *ScopedClient, cursorFile string, connected chan<- struct{}) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	signal := func() {
		select {
		case connected <- struct{}{}:
		default:
		}
	}
	if mode == "scoped-watch" {
		go func() {
			done <- sc.WatchEvents(ctx, WatchOptions{
				CursorFile:   cursorFile,
				ReconnectMin: 20 * time.Millisecond,
				ReconnectMax: 50 * time.Millisecond,
				OnEvent: func(domain.RequestEvent) error {
					signal()
					return nil
				},
			})
		}()
		return done
	}
	agent, err := NewAgent(sc, DeterministicAnalyzer{}, AgentOptions{
		CursorFile:     cursorFile,
		HandlerID:      "reset-check",
		RetryInterval:  25 * time.Millisecond,
		BackoffMin:     20 * time.Millisecond,
		BackoffMax:     50 * time.Millisecond,
		AnalyzeTimeout: time.Second,
		OnConnect:      func(string) { signal() },
		OnEvent:        func(AgentEvent) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { done <- agent.Run(ctx) }()
	return done
}

func TestScopedWatchAndAgentExitResetRequiredOnDatabaseAndPortChange(t *testing.T) {
	for _, mode := range []string{"scoped-watch", "agent-run"} {
		t.Run(mode, func(t *testing.T) {
			ownerDir := filepath.Join(t.TempDir(), "owner")
			db1 := uuid.NewV4().String()
			db2 := uuid.NewV4().String()
			bindingID := uuid.NewV4().String()
			reqID := uuid.NewV4().String()
			token := local.BlockReactionTokenPrefix + strings.Repeat("b", 64)
			ev1 := domain.RequestEvent{
				InstanceID:  db1,
				EventID:     uuid.NewV4().String(),
				Seq:         1,
				Kind:        domain.RequestEventWorkBlocked,
				RequestID:   reqID,
				ProjectID:   uuid.NewV4().String(),
				BlockSource: domain.RequestBlockSourceReview,
				ReviewID:    uuid.NewV4().String(),
				ReviewState: string(domain.RequestReviewFailed),
				OccurredAt:  time.Now().UTC().Format(time.RFC3339Nano),
			}
			evBytes, err := json.Marshal(ev1)
			if err != nil {
				t.Fatal(err)
			}

			srv1 := startBlockReactionTLSFixture(t, ownerDir, db1, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/stream") {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Artel-Instance-ID", db1)
					_, _ = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev1.Seq, ev1.Kind, evBytes)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"reactions":[],"next_after":0}`))
			})

			conn, err := local.DiscoverDaemonIn("", ownerDir)
			if err != nil {
				t.Fatal(err)
			}
			sc, err := NewScopedClient(conn, bindingID, token)
			if err != nil {
				t.Fatal(err)
			}
			defer sc.Close()

			cursorFile := filepath.Join(t.TempDir(), "priv", "cursor.json")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			connected := make(chan struct{}, 1)
			done := startResetCheckRunner(t, ctx, mode, sc, cursorFile, connected)

			select {
			case <-connected:
			case <-ctx.Done():
				t.Fatalf("%s did not connect to initial daemon", mode)
			}
			if err := srv1.Close(); err != nil {
				t.Fatal(err)
			}

			// Replacement daemon starts on a new port with a different database UUID.
			var foreignRequests atomic.Int64
			startBlockReactionTLSFixture(t, ownerDir, db2, func(w http.ResponseWriter, _ *http.Request) {
				foreignRequests.Add(1)
				w.WriteHeader(http.StatusForbidden)
			})

			select {
			case err := <-done:
				if !errors.Is(err, ErrResetRequired) {
					t.Fatalf("%s: expected ErrResetRequired on DB+port change, got %v", mode, err)
				}
			case <-ctx.Done():
				t.Fatalf("%s did not exit on simultaneous database and port change", mode)
			}
			if foreignRequests.Load() != 0 {
				t.Fatalf("%s sent %d requests to foreign database listener", mode, foreignRequests.Load())
			}
			cursorLock, err := local.AcquireFileLock(cursorFile)
			if err != nil {
				t.Fatalf("%s retained cursor lock after exit: %v", mode, err)
			}
			if err := cursorLock.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDeterministicAnalyzerClassifiesAcceptanceCheckBlock(t *testing.T) {
	analyzer := DeterministicAnalyzer{}
	acRes := analyzer.Analyze(t.Context(), domain.BlockReaction{
		ID:          "33333333-3333-4333-8333-333333333333",
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
	}, domain.BlockReactionContext{
		RequestID:   "11111111-1111-4111-8111-111111111111",
		BlockSource: domain.RequestBlockSourceAcceptanceCheck,
		CauseCode:   domain.BlockCauseAcceptanceCheckUnavailable,
		EventID:     "22222222-2222-4222-8222-222222222222",
		AcceptanceCheck: &domain.BlockReactionAcceptanceCheckContext{
			CheckRunID: "44444444-4444-4444-8444-444444444444",
			CheckID:    "browser_form",
			CheckKind:  "browser",
			CheckState: "unavailable",
			Profile:    "br_form",
			Revision:   strings.Repeat("a", 40),
		},
	})
	if acRes.Outcome != domain.BlockReactionAttemptRecommended || acRes.Recommendation == nil ||
		acRes.Recommendation.Classification != domain.BlockCauseAcceptanceCheckUnavailable ||
		acRes.Recommendation.RecommendedAction != domain.BlockActionInspectAcceptanceChecks {
		t.Fatalf("expected typed acceptance_check recommendation, got %+v", acRes)
	}
}
