package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestRequestsCLIReviewBudgetAndContinue(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	h := newCLIReviewHarness(t)
	h.s.SetACPClock(nil)

	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI review-continue test")), &req); err != nil {
		t.Fatal(err)
	}
	coordFile := filepath.Join(h.priv, "coord-cont.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	var started domain.Request
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "start")), &started); err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "add-card", "--title", "Card 1")), &card); err != nil {
		t.Fatal(err)
	}
	devFile := filepath.Join(h.priv, card.ID+"-cont.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devFile)

	// Commit 3 rounds to exhaust cliReviewHarness MaxRounds=3.
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	commitRev := func(name, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(started.Workspace.Path, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLIGit(t, started.Workspace.Path, "add", name)
		runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", name)
		return runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")
	}

	sha1 := commitRev("r1.txt", "1\n")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", sha1)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "ok")
	exit1, exit2 := 1, 2
	h.runAgent(t, coordFile, 0, "request-review", "--revision", sha1, "--verification", "r1")
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "synthesis timeout"})
	h.runOwner(t, 0, "message", "--request", req.ID, "--recipient", "coordinator", "--text", "retry after infra error")

	sha2 := commitRev("r2.txt", "2\n")
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "4", "--reason", "r2")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "5", "--revision", sha2)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "6", "--reason", "ok")
	h.runAgent(t, coordFile, 0, "request-review", "--revision", sha2, "--verification", "r2")
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 4, Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}})

	sha3 := commitRev("r3.txt", "3\n")
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "7", "--reason", "r3")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "8", "--revision", sha3)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "9", "--reason", "ok")
	var r3 domain.RequestReview
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "request-review", "--revision", sha3, "--verification", "r3")), &r3); err != nil {
		t.Fatal(err)
	}
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}})

	// Check review-budget via owner & coordinator; developer forbidden (exit 1).
	var budget domain.RequestReviewBudget
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "review-budget", "--request", req.ID)), &budget); err != nil {
		t.Fatal(err)
	}
	if !budget.Exhausted || budget.TechnicalErrorRounds != 1 || budget.VerifiedFailedRounds != 2 || budget.CurrentReviewBlockEventID == "" {
		t.Fatalf("unexpected CLI review-budget: %+v", budget)
	}
	if coordBudget := h.runAgent(t, coordFile, 0, "review-budget"); !strings.Contains(coordBudget, `"exhausted":true`) {
		t.Fatalf("unexpected coord review-budget: %s", coordBudget)
	}
	h.runAgent(t, devFile, 1, "review-budget")

	// Empty flag validation fails with exit 2.
	h.runOwner(t, 2, "review-continue", "--request", req.ID, "--expected-review-id", "")

	// Lift block, fix findings on sha4, then invoke owner review-continue with idempotent replay.
	h.runOwner(t, 0, "message", "--request", req.ID, "--recipient", "coordinator", "--text", "fix last 2 findings")
	sha4 := commitRev("r4.txt", "4\n")
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "10", "--reason", "fix 2")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "11", "--revision", sha4)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "12", "--reason", "fixed")

	// Coordinator cannot call review-continue.
	h.runAgent(t, coordFile, 1, "review-continue", "--revision", sha4, "--verification", "v4", "--reason", "coord forbidden")

	contKey := uuid.NewV4().String()
	contJSON := h.runOwner(t, 0, "review-continue",
		"--request", req.ID,
		"--request-id", contKey,
		"--revision", sha4,
		"--verification", "verified 2 fixes on sha4",
		"--reason", "round 1 was synthesis error; verify new SHA",
		"--expected-review-id", r3.ID,
	)
	if replay := h.runOwner(t, 0, "review-continue",
		"--request", req.ID,
		"--request-id", contKey,
		"--revision", sha4,
		"--verification", "verified 2 fixes on sha4",
		"--reason", "round 1 was synthesis error; verify new SHA",
		"--expected-review-id", r3.ID,
	); replay != contJSON {
		t.Fatalf("CLI review-continue replay mismatch:\n%s\nvs\n%s", contJSON, replay)
	}
	var cont domain.RequestReviewContinueResult
	if err := json.Unmarshal([]byte(contJSON), &cont); err != nil {
		t.Fatal(err)
	}
	if cont.Review.Round != 4 || cont.Grant.GrantNo != 1 || cont.Budget.EffectiveMaxRounds != 4 {
		t.Fatalf("unexpected CLI review-continue result: %+v", cont)
	}
}

func TestReviewPauseResumeAndAtomicDecisionCLI(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	h := newCLIReviewHarness(t)
	h.ws.SetReviewPolicies(map[string]store.ReviewPolicy{h.proj.ID: {MaxRounds: 1}})

	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI review-pause test")), &req); err != nil {
		t.Fatal(err)
	}
	coordFile := filepath.Join(h.priv, "coord-pause.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	var started domain.Request
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "start")), &started); err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "add-card", "--title", "C1")), &card); err != nil {
		t.Fatal(err)
	}
	devFile := filepath.Join(h.priv, "dev-pause.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devFile)
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	commitRev := func(name, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(started.Workspace.Path, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLIGit(t, started.Workspace.Path, "add", name)
		runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", name)
		return runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")
	}
	sha1 := commitRev("p1.txt", "1\n")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", sha1)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "ok")
	var r1 domain.RequestReview
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "request-review", "--revision", sha1, "--verification", "v1")), &r1); err != nil {
		t.Fatal(err)
	}
	claimed, err := h.s.ClaimReview(t.Context(), h.proj.ID, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := h.s.FinishReview(t.Context(), claimed, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}

	var b0 domain.RequestReviewBudget
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "review-budget", "--request", req.ID)), &b0); err != nil {
		t.Fatal(err)
	}
	// Invalid mode rejected with exit 2.
	h.runOwner(t, 2, "review-pause", "--request", req.ID, "--mode", "bogus", "--expected-review-id", r1.ID, "--reason", "bad")

	// Owner pauses in local_rework with idempotent replay.
	pKey := uuid.NewV4().String()
	pJSON := h.runOwner(t, 0, "review-pause",
		"--request", req.ID, "--request-id", pKey,
		"--mode", "local_rework", "--expected-review-id", r1.ID,
		"--expected-block-event-id", b0.CurrentReviewBlockEventID,
		"--reason", "cli local rework",
	)
	if replay := h.runOwner(t, 0, "review-pause",
		"--request", req.ID, "--request-id", pKey,
		"--mode", "local_rework", "--expected-review-id", r1.ID,
		"--expected-block-event-id", b0.CurrentReviewBlockEventID,
		"--reason", "cli local rework",
	); replay != pJSON {
		t.Fatalf("CLI review-pause replay mismatch")
	}
	var paused domain.RequestReviewPauseResult
	if err := json.Unmarshal([]byte(pJSON), &paused); err != nil {
		t.Fatal(err)
	}

	// Owner clears pause via review-resume (DELETE /reviews/pause?expected_pause_id=...) with CAS.
	rKey := uuid.NewV4().String()
	rJSON := h.runOwner(t, 0, "review-resume", "--request", req.ID, "--request-id", rKey, "--expected-pause-id", paused.Pause.PauseID)
	if replay := h.runOwner(t, 0, "review-resume", "--request", req.ID, "--request-id", rKey, "--expected-pause-id", paused.Pause.PauseID); replay != rJSON {
		t.Fatalf("CLI review-resume replay mismatch")
	}
	var resumed domain.RequestReviewPauseClearResult
	if err := json.Unmarshal([]byte(rJSON), &resumed); err != nil {
		t.Fatal(err)
	}
	if !resumed.Cleared || resumed.PauseID != paused.Pause.PauseID || resumed.Budget.Pause != nil {
		t.Fatalf("unexpected CLI review-resume result: %+v", resumed)
	}

	assertCLIAtomicReviewDecisionPause(t, h, req.ID, coordFile, r1.ID)
}

func assertCLIAtomicReviewDecisionPause(t *testing.T, h *cliReviewHarness, reqID, coordFile, reviewID string) {
	t.Helper()
	var dec domain.RequestDecision
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "ask",
		"--question", "Local rework or +1?",
		"--scope", "request",
		"--review-id", reviewID,
		"--option", "Local rework",
		"--option", "Pause",
		"--recommendation", "Local rework",
	)), &dec); err != nil {
		t.Fatal(err)
	}
	if dec.ReviewID != reviewID {
		t.Fatalf("expected CLI ask --review-id %s, got %+v", reviewID, dec)
	}
	var atomicPaused domain.RequestReviewPauseResult
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "review-pause",
		"--request", reqID,
		"--mode", "local_rework",
		"--expected-review-id", reviewID,
		"--decision-id", dec.ID,
		"--choice", "Local rework",
		"--responder-kind", "initiator_agent",
		"--reason", "cli atomic decision pause",
	)), &atomicPaused); err != nil {
		t.Fatal(err)
	}
	if atomicPaused.Decision == nil || atomicPaused.Decision.ID != dec.ID ||
		atomicPaused.Decision.Choice != "Local rework" ||
		atomicPaused.Decision.ResponderKind != domain.ExternalAssistanceInitiatorAgent {
		t.Fatalf("expected CLI atomic decision answer on review-pause, got %+v", atomicPaused)
	}
}

func TestCloseExternalCLIExpectedReviewIDValidationAndEndToEnd(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	t.Setenv("ARTEL_ENDPOINT", "")
	t.Setenv("ARTEL_TOKEN_FILE", "")
	h := newCLIReviewHarness(t)
	h.s.SetACPClock(nil)

	// CLI flag validation: mutually exclusive --block-event-id / --expected-review-id and UUID check.
	validReq := uuid.NewV4().String()
	validSHA := strings.Repeat("a", 40)
	h.runOwner(t, 2, "close-external", "--request", validReq, "--revision", validSHA, "--reason", "x")
	h.runOwner(t, 2, "close-external", "--request", validReq, "--revision", validSHA, "--reason", "x",
		"--block-event-id", uuid.NewV4().String(), "--expected-review-id", uuid.NewV4().String())
	h.runOwner(t, 2, "close-external", "--request", validReq, "--revision", validSHA, "--reason", "x",
		"--expected-review-id", "not-a-uuid")

	// Set up an unblocked idle request at 3/3 review limit (cliReviewHarness MaxRounds=3).
	var req domain.Request
	if err := json.Unmarshal([]byte(h.runOwner(t, 0, "create", "--project", h.proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "CLI Final-88")), &req); err != nil {
		t.Fatal(err)
	}
	coordFile := filepath.Join(h.priv, "coord-f88.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	var started domain.Request
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "start")), &started); err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "add-card", "--title", "C1")), &card); err != nil {
		t.Fatal(err)
	}
	devFile := filepath.Join(h.priv, card.ID+"-f88.grant")
	h.runOwner(t, 0, "credential", "--request", req.ID, "--participant", card.ID, "--output", devFile)
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	commitRev := func(name string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(started.Workspace.Path, name), []byte(name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLIGit(t, started.Workspace.Path, "add", name)
		runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", name)
		return runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")
	}
	exit1, exit2 := 1, 2
	sha1 := commitRev("f1.txt")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", sha1)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "ok")
	h.runAgent(t, coordFile, 0, "request-review", "--revision", sha1, "--verification", "r1")
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "err"})
	h.runOwner(t, 0, "message", "--request", req.ID, "--recipient", "coordinator", "--text", "retry")

	sha2 := commitRev("f2.txt")
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "4", "--reason", "r2")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "5", "--revision", sha2)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "6", "--reason", "ok")
	h.runAgent(t, coordFile, 0, "request-review", "--revision", sha2, "--verification", "r2")
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 4, Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}})

	sha3 := commitRev("f3.txt")
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "rework", "--expected-version", "7", "--reason", "r3")
	h.runAgent(t, devFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "resubmit", "--expected-version", "8", "--revision", sha3)
	h.runAgent(t, coordFile, 0, "move", "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "9", "--reason", "ok")
	var r3 domain.RequestReview
	if err := json.Unmarshal([]byte(h.runAgent(t, coordFile, 0, "request-review", "--revision", sha3, "--verification", "r3")), &r3); err != nil {
		t.Fatal(err)
	}
	h.finishClaimedRound(t, store.ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}})

	// Lift block and settle coordinator turn cleanly so request is unblocked & idle.
	h.runOwner(t, 0, "message", "--request", req.ID, "--recipient", "coordinator", "--text", "pause")
	claim, err := h.s.ClaimACP(t.Context(), h.proj.ID)
	if err != nil || claim == nil {
		t.Fatalf("ClaimACP: %+v %v", claim, err)
	}
	if err := h.s.StartACPPrompt(t.Context(), claim, "sess-cli-f88", "codex"); err != nil {
		t.Fatal(err)
	}
	h.runAgent(t, coordFile, 0, "message", "--recipient", "owner", "--text", "paused")
	if err := h.s.FinishACP(t.Context(), claim, ""); err != nil {
		t.Fatal(err)
	}

	descSHA := "8648a0e000000000000000000000000000000088"
	h.runOwner(t, 0, "external-completion", "--request", req.ID, "--revision", descSHA, "--assistance-source", "initiator_agent")
	key := uuid.NewV4().String()
	out1 := h.runOwner(t, 0, "close-external",
		"--request", req.ID,
		"--request-id", key,
		"--revision", descSHA,
		"--expected-review-id", r3.ID,
		"--reason", "CLI Final-88 closure",
	)
	out2 := h.runOwner(t, 0, "close-external",
		"--request", req.ID,
		"--request-id", key,
		"--revision", descSHA,
		"--expected-review-id", r3.ID,
		"--reason", "CLI Final-88 closure",
	)
	if out1 != out2 {
		t.Fatalf("CLI close-external replay mismatch:\n%s\nvs\n%s", out1, out2)
	}
	var closure domain.ExternalRequestClosure
	if err := json.Unmarshal([]byte(out1), &closure); err != nil {
		t.Fatal(err)
	}
	if closure.ReviewID != r3.ID || closure.BlockEventID != "" || closure.Revision != descSHA {
		t.Fatalf("unexpected CLI Final-88 closure: %+v", closure)
	}
}
