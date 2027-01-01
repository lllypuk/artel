package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/blockreactions"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func seedSigpipeBlockedRequest(t *testing.T, s *store.Store, endpoint, ownerTokenPath string) string {
	t.Helper()
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "SIGPIPE Fixture"
	mode := domain.ReviewModeRevmux
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	reqOut, _ := callRequestsCLI(t, 0, "create", "--endpoint", endpoint, "--token-file", ownerTokenPath, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "SIGPIPE block test")
	var req domain.Request
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Dir(ownerTokenPath)
	coord := filepath.Join(priv, "coord.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", endpoint, "--token-file", ownerTokenPath, "--request", req.ID, "--participant", "coordinator", "--output", coord)
	startOut, _ := callRequestsCLI(t, 0, "start", "--endpoint", endpoint, "--agent-file", coord)
	var started domain.Request
	if err := json.Unmarshal([]byte(startOut), &started); err != nil {
		t.Fatal(err)
	}
	cardOut, _ := callRequestsCLI(t, 0, "add-card", "--endpoint", endpoint, "--agent-file", coord, "--title", "Card 1")
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(cardOut), &card); err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(priv, "dev.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", endpoint, "--token-file", ownerTokenPath, "--request", req.ID, "--participant", card.ID, "--output", dev)
	callRequestsCLI(t, 0, "move", "--endpoint", endpoint, "--agent-file", dev, "--card", card.ID, "--state", "development", "--expected-version", "1")

	wt := started.Workspace.Path
	if err := os.WriteFile(filepath.Join(wt, "work.txt"), []byte("sigpipe\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runSigpipeGit(t, wt, "add", "work.txt")
	runSigpipeGit(t, wt, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", "work")
	headSHA := strings.TrimSpace(runSigpipeGit(t, wt, "rev-parse", "HEAD"))

	callRequestsCLI(t, 0, "move", "--endpoint", endpoint, "--agent-file", dev, "--card", card.ID, "--state", "review", "--revision", headSHA, "--expected-version", "2")
	callRequestsCLI(t, 0, "move", "--endpoint", endpoint, "--agent-file", coord, "--card", card.ID, "--state", "review", "--review-action", "accept", "--reason", "ok", "--expected-version", "3")

	policy := &store.ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 1}
	if _, err := s.MutateRequestVerified(t.Context(), store.RequestTarget{
		Actor: domain.Coordinator, Action: "request-review", RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headSHA, Verification: "checked",
	}, &store.RequestCommitGuard{ReviewPolicy: policy}); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimReview(t.Context(), proj.ID, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := s.FinishReview(t.Context(), claimed, store.ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID: "F1", File: "work.txt", Severity: "major", Title: "Blocking",
		}},
	}, 1); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func runSigpipeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed git binary in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func newStartBarrierServer(t *testing.T, s *store.Store, ownerToken string) (srv *httptest.Server, startCommitted, pipeReady chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())

	startCommitted = make(chan struct{})
	pipeReady = make(chan struct{})
	var barrierUsed atomic.Bool
	var baseHandler http.Handler

	srv = localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/acp/v1/block-reaction-bindings/") &&
			strings.HasSuffix(r.URL.Path, "/start") && barrierUsed.CompareAndSwap(false, true) {
			rec := httptest.NewRecorder()
			baseHandler.ServeHTTP(rec, r)
			close(startCommitted)
			select {
			case <-pipeReady:
			case <-time.After(10 * time.Second):
			}
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		baseHandler.ServeHTTP(w, r)
	}))
	// Register srv.Close before cancel so LIFO cleanup cancels SSE streams first.
	t.Cleanup(srv.Close)
	t.Cleanup(cancel)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	baseHandler = api.Protect(ownerToken, u.Host, api.New(ctx, s))
	return srv, startCommitted, pipeReady
}

func verifyHealthyAgentProcessCompletes(t *testing.T, binary, endpoint, bindingID, bindingTokenPath string, ownerClient *blockreactions.OwnerClient, rxID string) {
	t.Helper()
	// #nosec G204 -- Executes the test-built artelctl binary in t.TempDir() without a shell.
	cmd2 := exec.CommandContext(t.Context(), binary, "block-reactions", "agent",
		"--endpoint", endpoint,
		"--binding", bindingID,
		"--binding-token-file", bindingTokenPath,
		"--handler-id", "healthy-agent-2",
		"--retry-interval", "100ms")
	cmd2.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}
	var out2, err2 bytes.Buffer
	cmd2.Stdout = &out2
	cmd2.Stderr = &err2
	if err := cmd2.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		d, err := ownerClient.GetReactionPage(t.Context(), rxID, store.BlockReactionDetailQuery{})
		if err == nil && d.Reaction.State == domain.BlockReactionStateRecommended && d.Reaction.AttemptCount == 2 {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd2.Process.Kill()
			t.Fatalf("second agent did not complete recommendation: out=%s err=%s", out2.String(), err2.String())
		}
		time.Sleep(30 * time.Millisecond)
	}
	if err := cmd2.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd2.Wait(); err != nil {
		t.Fatalf("second agent did not exit cleanly on SIGTERM: %v stderr=%s", err, err2.String())
	}
}

func setupSigpipePreAckedReaction(t *testing.T, endpoint, ownerTokenPath, reqID, bindingTokenPath string) (domain.BlockReactionBinding, domain.BlockReaction) {
	t.Helper()
	bindOut, _ := callBlockReactionsCLI(t, 0, "bind",
		"--endpoint", endpoint, "--token-file", ownerTokenPath,
		"--request", reqID, "--recipient", "sigpipe-triage",
		"--binding-token-file", bindingTokenPath)
	var binding domain.BlockReactionBinding
	if err := json.Unmarshal([]byte(bindOut), &binding); err != nil {
		t.Fatal(err)
	}
	bindingToken, err := local.ReadBlockReactionToken(bindingTokenPath)
	if err != nil {
		t.Fatal(err)
	}
	scopedClient, err := blockreactions.NewScopedClient(localtest.Daemon(t, endpoint), binding.ID, bindingToken)
	if err != nil {
		t.Fatal(err)
	}
	defer scopedClient.Close()

	rPage, err := scopedClient.ListReactions(t.Context(), store.BlockReactionQuery{ActiveOnly: true})
	if err != nil || len(rPage.Reactions) != 1 {
		t.Fatalf("list reactions: %+v err=%v", rPage, err)
	}
	rx := rPage.Reactions[0]
	if _, err := scopedClient.Ack(t.Context(), rx.ID, uuid.NewV4().String(), store.AckBlockReactionInput{
		ExpectedVersion: rx.Version, HandlerID: "pre-ack",
	}); err != nil {
		t.Fatal(err)
	}
	return binding, rx
}

func assertPipeRelease(t *testing.T, waitErr error, stderrText, wantError string, ownerClient *blockreactions.OwnerClient, rxID string) {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("expected nonzero exit error on broken stdout pipe, got %v stderr=%s", waitErr, stderrText)
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); !ok || ws.Signaled() {
		t.Fatalf("process must exit cleanly (not killed by SIGPIPE signal): waitStatus=%+v stderr=%s", ws, stderrText)
	}
	if exitErr.ExitCode() != 1 || !strings.Contains(strings.ToLower(stderrText), wantError) {
		t.Fatalf("expected exit code 1 with %q on stderr, got code=%d stderr=%s", wantError, exitErr.ExitCode(), stderrText)
	}
	detail, err := ownerClient.GetReactionPage(t.Context(), rxID, store.BlockReactionDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if detail.Reaction.State != domain.BlockReactionStateReceived || detail.Reaction.ActiveAttemptID != "" ||
		detail.Reaction.AttemptCount != 1 || detail.Reaction.LastFailureReason != domain.BlockReactionFailureHandlerUnavailable {
		t.Fatalf("expected reaction released to received/handler_unavailable after failed stdout write, got %+v", detail.Reaction)
	}
	if len(detail.Attempts) != 1 || detail.Attempts[0].State != domain.BlockReactionAttemptRetryableFailure ||
		detail.Attempts[0].FailureReason != domain.BlockReactionFailureHandlerUnavailable {
		t.Fatalf("expected attempt 1 retryable_failure/handler_unavailable, got %+v", detail.Attempts)
	}
}

func TestBlockReactionsCLIAgentStdoutPipeReleasesAttempt(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	binary := filepath.Join(t.TempDir(), "artelctl")
	if !reuseCachedTestBinary("artelctl", binary, filepath.Dir(binary)) {
		// #nosec G204 -- Builds only this package into a test-owned temporary path, without a shell.
		if out, err := exec.CommandContext(t.Context(), "go", "build", "-ldflags", "-X github.com/lllypuk/artel/internal/local.ownerLockBase="+filepath.Dir(binary), "-o", binary, ".").CombinedOutput(); err != nil {
			t.Fatalf("build artelctl: %v: %s", err, out)
		}
	}

	t.Run("broken", func(t *testing.T) { checkStdoutPipeRelease(t, binary, false) })
	t.Run("full", func(t *testing.T) { checkStdoutPipeRelease(t, binary, true) })
}

// Fill the pipe while the server holds back the Start response. Restore the
// blocking mode inherited by the CLI before it writes analysis_started.
func fillAgentPipe(t *testing.T, pipe *os.File) {
	t.Helper()
	fd := int(pipe.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{4096, 1} {
		buf := make([]byte, size)
		for {
			_, err := syscall.Write(fd, buf)
			if errors.Is(err, syscall.EAGAIN) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
}

func checkStdoutPipeRelease(t *testing.T, binary string, full bool) {
	t.Helper()
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ownerTokenPath := filepath.Join(privDir, "owner.token")
	ownerToken, err := local.InitToken(ownerTokenPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(privDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	srv, startCommitted, pipeReady := newStartBarrierServer(t, s, ownerToken)
	localtest.Publish(t, srv, local.OwnerDirectory(filepath.Dir(binary)))
	reqID := seedSigpipeBlockedRequest(t, s, srv.URL, ownerTokenPath)
	bindingTokenPath := filepath.Join(privDir, "sigpipe.token")
	binding, rx := setupSigpipePreAckedReaction(t, srv.URL, ownerTokenPath, reqID, bindingTokenPath)

	ownerClient, err := blockreactions.NewOwnerClient(localtest.Daemon(t, srv.URL), ownerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer ownerClient.Close()

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rPipe.Close() }()
	defer func() { _ = wPipe.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// #nosec G204 -- Executes the test-built artelctl binary in t.TempDir() without a shell.
	cmd := exec.CommandContext(ctx, binary, "block-reactions", "agent",
		"--endpoint", srv.URL,
		"--binding", binding.ID,
		"--binding-token-file", bindingTokenPath,
		"--handler-id", "sigpipe-agent-1",
		"--retry-interval", "100ms")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}
	cmd.Stdout = wPipe
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		_ = rPipe.Close()
		_ = wPipe.Close()
		t.Fatal(err)
	}

	// Stall or close the reader only after the server commits the attempt.
	if err := rPipe.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	scanner := bufio.NewScanner(rPipe)
	if !scanner.Scan() || !strings.Contains(scanner.Text(), `"stream_connected"`) {
		_ = rPipe.Close()
		close(pipeReady)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("expected stream_connected line, got %q err=%v stderr=%s", scanner.Text(), scanner.Err(), stderrBuf.String())
	}
	select {
	case <-startCommitted:
	case <-time.After(10 * time.Second):
		_ = rPipe.Close()
		close(pipeReady)
		_ = cmd.Process.Kill()
		t.Fatal("timed out waiting for Start commit")
	}
	wantError := "broken pipe"
	if full {
		fillAgentPipe(t, wPipe)
		wantError = "timeout"
	} else {
		_ = rPipe.Close()
	}
	_ = wPipe.Close()
	close(pipeReady)

	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		t.Fatalf("agent stuck writing analysis_started: %v", ctx.Err())
	}
	assertPipeRelease(t, waitErr, stderrBuf.String(), wantError, ownerClient, rx.ID)
	verifyHealthyAgentProcessCompletes(t, binary, srv.URL, binding.ID, bindingTokenPath, ownerClient, rx.ID)
}
