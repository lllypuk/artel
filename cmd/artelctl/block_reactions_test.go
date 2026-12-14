package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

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
	if !strings.Contains(agentErr, "rejected or revoked") {
		t.Fatalf("expected owner credential rejection on agent, got %q", agentErr)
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
	rendered := formatBlockReactionText(blockReactionShowOutput{
		Reaction: domain.BlockReaction{
			ID:          uuid.NewV4().String(),
			RequestID:   uuid.NewV4().String(),
			RecipientID: "triage-a",
			BlockSource: domain.RequestBlockSourceReview,
			State:       domain.BlockReactionStateRecommended,
			Version:     3,
			Recommendation: &domain.BlockRecommendation{
				AdvisoryOnly:      true,
				Classification:    domain.BlockCauseReviewRoundLimitFailed,
				CauseSummary:      "round 5\x1b[31m failed\x1b[0m",
				RecommendedAction: domain.BlockActionIncreaseReviewLimitOrFixManually,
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
	if !strings.Contains(rendered, "Advisory only: true") || !strings.Contains(rendered, "review_round_limit_failed") {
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
	bindingToken, err := local.ReadToken(bindingTokenPath)
	if err != nil {
		t.Fatalf("expected valid 0600 binding token file: %v", err)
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

	assertBlockReactionCLIReadsAndRevoke(t, h, req.ID, binding)
}
