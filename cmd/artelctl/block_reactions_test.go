package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/blockreactions"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func callBlockReactionsCLI(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"block-reactions"}, args...), &out, &errOut); code != want {
		t.Fatalf("block-reactions %v exit=%d want=%d stdout=%s stderr=%s", args, code, want, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func TestBlockReactionsCLIFlagsAndHelp(t *testing.T) {
	var helpOut, helpErr bytes.Buffer
	if code := run([]string{"--help"}, &helpOut, &helpErr); code != 0 || !strings.Contains(helpOut.String(), "block-reactions --help") {
		t.Fatalf("top-level --help code=%d out=%q err=%q", code, helpOut.String(), helpErr.String())
	}
	callBlockReactionsCLI(t, 0, "--help")
	callBlockReactionsCLI(t, 2)
	callBlockReactionsCLI(t, 2, "unknown-subcommand")
	for _, sub := range []string{"bind", "bindings", "binding", "revoke", "list", "show", "resolve", "agent"} {
		out, _ := callBlockReactionsCLI(t, 0, sub, "--help")
		if !strings.Contains(out, "Usage: artelctl block-reactions "+sub) {
			t.Fatalf("unexpected help for %s: %q", sub, out)
		}
		if sub == "agent" && (!strings.Contains(out, "required: --binding, --binding-token-file") || !strings.Contains(out, "--cursor-file")) {
			t.Fatalf("agent --help must document required flags and optional --cursor-file: %q", out)
		}
	}
	// Agent subcommand MUST NOT accept --token-file (owner token flag).
	callBlockReactionsCLI(t, 2, "agent", "--binding", uuid.NewV4().String(), "--token-file", "/tmp/owner.token")
	callBlockReactionsCLI(t, 2, "agent", "--binding", uuid.NewV4().String(), "--binding-token-file", "/tmp/b.token", "--retry-interval", "10ms")
	callBlockReactionsCLI(t, 2, "show", "--reaction", uuid.NewV4().String(), "--format", "xml")
	callBlockReactionsCLI(t, 2, "resolve", "--reaction", uuid.NewV4().String(), "--action", "bogus", "--expected-version", "1")
}

func assertBlockReactionCLIReadsAndRevoke(t *testing.T, h *restartableEventHarness, reqID string, binding domain.BlockReactionBinding) {
	t.Helper()
	// Owner bindings / binding / list read cleanly.
	bindingsOut, _ := callBlockReactionsCLI(t, 0, "bindings", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID)
	var bPage store.BlockReactionBindingPage
	if err := json.Unmarshal([]byte(bindingsOut), &bPage); err != nil || len(bPage.Bindings) != 1 || bPage.Bindings[0].ID != binding.ID {
		t.Fatalf("unexpected bindings page: %s", bindingsOut)
	}
	singleOut, _ := callBlockReactionsCLI(t, 0, "binding", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--binding", binding.ID)
	var single domain.BlockReactionBinding
	if err := json.Unmarshal([]byte(singleOut), &single); err != nil || single.ID != binding.ID {
		t.Fatalf("unexpected binding get: %s", singleOut)
	}

	// Agent subcommand rejects owner token with exit 1.
	_, agentErr := callBlockReactionsCLI(t, 1, "agent",
		"--endpoint", h.srv.URL, "--binding", binding.ID, "--binding-token-file", h.tokenPath)
	if !strings.Contains(agentErr, "invalid format") {
		t.Fatalf("expected owner credential format rejection on agent, got %q", agentErr)
	}

	// Revoke binding succeeds cleanly.
	revokeOut, _ := callBlockReactionsCLI(t, 0, "revoke",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--binding", binding.ID, "--expected-version", "1")
	var revoked domain.BlockReactionBinding
	if err := json.Unmarshal([]byte(revokeOut), &revoked); err != nil || revoked.Status != domain.BlockReactionBindingRevoked {
		t.Fatalf("unexpected revoke output: %s", revokeOut)
	}
}

func TestBlockReactionsCLITextSanitization(t *testing.T) {
	now := "2026-12-14T15:00:00Z"
	repID := uuid.NewV4().String()
	rendered := formatBlockReactionText(blockReactionShowOutput{
		Reaction: domain.BlockReaction{
			ID:                    uuid.NewV4().String(),
			RequestID:             uuid.NewV4().String(),
			RecipientID:           "triage-a",
			BlockSource:           domain.RequestBlockSourceReview,
			State:                 domain.BlockReactionStateRecommended,
			Version:               3,
			SupersededAt:          &now,
			SupersededReason:      domain.BlockReactionSupersededBlockCleared,
			ReplacementReactionID: repID,
			Recommendation: &domain.BlockRecommendation{
				AdvisoryOnly:      true,
				Classification:    domain.BlockCauseReviewRoundLimitFailed,
				CauseSummary:      "round 5\x1b[31m failed\x1b[0m",
				RecommendedAction: domain.BlockActionInspectReviewFindings,
				ActionSummary:     "inspect\x1b]0;title\x07 findings",
				Options:           []domain.BlockRecommendationOption{{Label: "Inspect", Summary: "Read review"}},
				EvidenceRefs:      []string{"review:1"},
			},
		},
		Recovery: &blockreactions.RecoveryGuide{Warning: "warn", Steps: []string{"step 1"}},
	})
	if strings.Contains(rendered, "\x1b") {
		t.Fatalf("ANSI escape leaked in text view: %q", rendered)
	}
	if !strings.Contains(rendered, "Advisory only: true") || !strings.Contains(rendered, "review_round_limit_failed") ||
		!strings.Contains(rendered, repID) || !strings.Contains(rendered, "excluded from --active-only") {
		t.Fatalf("missing expected fields in text view: %q", rendered)
	}
}

func TestBlockReactionsCLIBindCredentialSafetyAndOwnerFlow(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "CLI Block Reactions"
	mode := domain.ReviewModeRevmux
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	reqOut, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "Block reactions CLI test")
	var req domain.Request
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}

	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bindingTokenPath := filepath.Join(privDir, "triage.token")

	// 1. Refuse reusing owner token path as binding token file.
	callBlockReactionsCLI(t, 1, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-a", "--binding-token-file", h.tokenPath)

	// 2. Fresh bind creates private 0600 binding token file, never prints token or verifier.
	bindKey := uuid.NewV4().String()
	bindOut, bindErr := callBlockReactionsCLI(t, 0, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-a",
		"--binding-token-file", bindingTokenPath, "--request-id", bindKey)
	bindingToken, err := local.ReadBlockReactionToken(bindingTokenPath)
	if err != nil || !local.ValidBlockReactionToken(bindingToken) {
		t.Fatalf("expected valid 0600 prefixed binding token file: %v", err)
	}
	if _, err := local.ReadToken(bindingTokenPath); err == nil {
		t.Fatal("bare ReadToken unexpectedly accepted prefixed binding token file")
	}
	if strings.Contains(bindOut, bindingToken) || strings.Contains(bindErr, bindingToken) ||
		strings.Contains(bindOut, local.TokenVerifier(bindingToken)) {
		t.Fatalf("binding token or verifier leaked in bind output")
	}
	var binding domain.BlockReactionBinding
	if err := json.Unmarshal([]byte(bindOut), &binding); err != nil {
		t.Fatal(err)
	}

	// 3. Without --request-id, bind refuses to overwrite an existing --binding-token-file.
	callBlockReactionsCLI(t, 1, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-b", "--binding-token-file", bindingTokenPath)

	// 4. With the original --request-id, bind idempotently replays the exact committed binding.
	replayOut, _ := callBlockReactionsCLI(t, 0, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-a",
		"--binding-token-file", bindingTokenPath, "--request-id", bindKey)
	var replayed domain.BlockReactionBinding
	if err := json.Unmarshal([]byte(replayOut), &replayed); err != nil || replayed.ID != binding.ID {
		t.Fatalf("expected exact idempotent replay %s, got %s", binding.ID, replayOut)
	}

	// 5. Confirmed 4xx rejection (duplicate active recipient) removes the newly created orphan token file.
	orphanPath := filepath.Join(privDir, "orphan.token")
	callBlockReactionsCLI(t, 1, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-a", "--binding-token-file", orphanPath)
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("expected orphan binding token file to be cleaned up on 4xx rejection, stat err=%v", err)
	}

	// 6. Bare 64-hex token files (e.g. observer/owner/ACP secrets) are rejected on both bind --request-id retry and agent.
	bareTokenPath := filepath.Join(privDir, "bare.token")
	bareSecret, err := local.CreateTokenExclusive(bareTokenPath)
	if err != nil {
		t.Fatal(err)
	}
	callBlockReactionsCLI(t, 1, "bind",
		"--endpoint", h.srv.URL, "--token-file", h.tokenPath,
		"--request", req.ID, "--recipient", "triage-bare",
		"--binding-token-file", bareTokenPath, "--request-id", uuid.NewV4().String())
	if stillBare, err := local.ReadToken(bareTokenPath); err != nil || stillBare != bareSecret {
		t.Fatalf("expected bare token file left untouched after rejected retry: %v", err)
	}
	callBlockReactionsCLI(t, 1, "agent",
		"--endpoint", h.srv.URL, "--binding", binding.ID,
		"--binding-token-file", bareTokenPath)

	assertBlockReactionCLIReadsAndRevoke(t, h, req.ID, binding)
}

func runConcurrentBindRace(t *testing.T, h *restartableEventHarness, reqID, tokenPath string, withDistinctKeys bool) {
	t.Helper()
	const workers = 8
	start := make(chan struct{})
	type result struct {
		code int
		out  string
		err  string
	}
	results := make([]result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			args := []string{
				"block-reactions", "bind",
				"--endpoint", h.srv.URL,
				"--token-file", h.tokenPath,
				"--request", reqID,
				"--recipient", fmt.Sprintf("racer-%t-%d", withDistinctKeys, idx),
				"--binding-token-file", tokenPath,
			}
			if withDistinctKeys {
				args = append(args, "--request-id", uuid.NewV4().String())
			}
			var out, errOut bytes.Buffer
			code := run(args, &out, &errOut)
			results[idx] = result{code: code, out: out.String(), err: errOut.String()}
		}(i)
	}
	close(start)
	wg.Wait()

	var winner domain.BlockReactionBinding
	successes := 0
	for _, r := range results {
		if r.code == 0 {
			successes++
			if err := json.Unmarshal([]byte(r.out), &winner); err != nil {
				t.Fatalf("decode winning binding: %v: %s", err, r.out)
			}
		}
	}
	if successes != 1 {
		t.Fatalf("withDistinctKeys=%t: expected exactly 1 winning bind, got %d (results=%+v)", withDistinctKeys, successes, results)
	}
	// Winner's token file MUST still exist with mode 0600 and authenticate scoped API calls.
	tok, err := local.ReadBlockReactionToken(tokenPath)
	if err != nil {
		t.Fatalf("withDistinctKeys=%t: winning binding token file damaged or deleted: %v", withDistinctKeys, err)
	}
	sc, err := blockreactions.NewScopedClient(localtest.Daemon(t, h.srv.URL), winner.ID, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if _, err := sc.ListReactions(t.Context(), store.BlockReactionQuery{}); err != nil {
		t.Fatalf("withDistinctKeys=%t: winning binding scoped access failed after concurrent race: %v", withDistinctKeys, err)
	}
}

func TestBlockReactionsCLIConcurrentBindPreservesWinnerSecret(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "Concurrent Bind Race"
	mode := domain.ReviewModeRevmux
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqOut, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--goal", "Concurrent bind race test")
	var req domain.Request
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}

	runConcurrentBindRace(t, h, req.ID, filepath.Join(privDir, "race-fresh.token"), false)
	runConcurrentBindRace(t, h, req.ID, filepath.Join(privDir, "race-retry.token"), true)
}
