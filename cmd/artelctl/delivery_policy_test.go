package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type cliTestDeliveryRecipient struct {
	mu    sync.Mutex
	calls int
	fail  error
}

func (r *cliTestDeliveryRecipient) Deliver(_ context.Context, req app.DeliveryTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls++
	fail := r.fail
	r.mu.Unlock()
	if fail != nil {
		return app.DeliveryTargetReceipt{}, fail
	}
	return app.DeliveryTargetReceipt{
		ExternalRef: string(req.Action) + ":" + req.VerifiedRevision[:12],
		Summary:     "applied on cli test recipient",
	}, nil
}

func runDeliveryPolicyGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitHome := t.TempDir()
	// #nosec G204 -- Test helper invokes git with fixed subcommands against a temporary repository.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + gitHome,
		"XDG_CONFIG_HOME=" + filepath.Join(gitHome, "config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel-test@example.invalid",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel-test@example.invalid",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func runCLI(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, strings.TrimSpace(out.String()), strings.TrimSpace(errOut.String())
}

func mustCLIJSON[T any](t *testing.T, wantCode int, args ...string) T {
	t.Helper()
	code, stdout, stderr := runCLI(args...)
	if code != wantCode {
		t.Fatalf("artelctl %v: exit=%d want=%d stdout=%s stderr=%s", args, code, wantCode, stdout, stderr)
	}
	var out T
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("artelctl %v: invalid JSON: %v\n%s", args, err, stdout)
	}
	return out
}

type deliveryPolicyCLIFixture struct {
	privateDir  string
	tokenFile   string
	endpoint    string
	repo        string
	ws          *app.RequestWorkspaces
	recipient   *cliTestDeliveryRecipient
	deliverySvc *app.RevisionDeliveryService
}

func setupDeliveryPolicyCLIFixture(t *testing.T) *deliveryPolicyCLIFixture {
	t.Helper()
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	privateDir := filepath.Join(base, "private")
	repo := filepath.Join(base, "repo")
	for _, dir := range []string{dataDir, privateDir, repo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(privateDir, "owner.token")
	token, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, dataDir)
	readiness := app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, false, acp.Config{})
	recipient := &cliTestDeliveryRecipient{}
	deliverySvc := app.NewRevisionDeliveryService(s, ws, recipient)

	srv := localtest.NewServer(t, nil)
	srv.Config.Handler = api.Protect(token, srv.Listener.Addr().String(), api.New(t.Context(), s,
		api.WithRequestWorkspaces(ws),
		api.WithProjectReadiness(readiness),
		api.WithRevisionDelivery(deliverySvc),
	))
	t.Cleanup(srv.Close)

	runDeliveryPolicyGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, repo, "add", "README.md")
	runDeliveryPolicyGit(t, repo, "commit", "-m", "init")

	return &deliveryPolicyCLIFixture{
		privateDir:  privateDir,
		tokenFile:   tokenFile,
		endpoint:    srv.URL,
		repo:        repo,
		ws:          ws,
		recipient:   recipient,
		deliverySvc: deliverySvc,
	}
}

func closeCLIRequestWithVerifiedCommit(t *testing.T, ws *app.RequestWorkspaces, requestID string) string {
	t.Helper()
	startRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: requestID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		t.Fatal(err)
	}
	cardRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: requestID}, uuid.NewV4().String(), store.RequestInput{Title: "CLI delivery card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: requestID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "cli.txt"), []byte("verified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, started.Workspace.Path, "add", "cli.txt")
	runDeliveryPolicyGit(t, started.Workspace.Path, "commit", "-m", "verified cli commit")
	verifiedRev := runDeliveryPolicyGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: requestID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: verifiedRev}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: requestID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: requestID}, uuid.NewV4().String(), store.RequestInput{Revision: verifiedRev, Verification: "ok", Summary: "Verified."}); err != nil {
		t.Fatal(err)
	}
	return verifiedRev
}

func assertCLIAgentRejected(t *testing.T, f *deliveryPolicyCLIFixture, projectID, requestID string) {
	t.Helper()
	coordFile := filepath.Join(f.privateDir, "coord.grant")
	if code, _, stderr := runCLI("requests", "credential", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--request", requestID, "--participant", "coordinator", "--output", coordFile); code != 0 {
		t.Fatalf("issue coord credential failed (%d): %s", code, stderr)
	}
	if code, _, _ := runCLI("requests", "delivery-policy", "set", "--endpoint", f.endpoint, "--agent-file", coordFile, "--request", requestID, "--expected-version", "0", "--release=true"); code != 2 {
		t.Fatalf("expected exit 2 rejecting --agent-file, got %d", code)
	}
	// #nosec G304 -- Test reads its own temporary grant file inside t.TempDir().
	rawGrant, err := os.ReadFile(coordFile)
	if err != nil {
		t.Fatal(err)
	}
	var coordGrant app.RequestCredential
	if err := json.Unmarshal(rawGrant, &coordGrant); err != nil {
		t.Fatal(err)
	}
	fakeOwnerTokenFile := filepath.Join(f.privateDir, "coord-raw.token")
	if err := os.WriteFile(fakeOwnerTokenFile, []byte(coordGrant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI("projects", "delivery-policy", "set", "--endpoint", f.endpoint, "--token-file", fakeOwnerTokenFile, "--project", projectID, "--expected-version", "1", "--release=true"); code != 1 {
		t.Fatalf("expected exit 1 rejecting agent token on project policy set, got %d", code)
	}
}

func TestDeliveryPolicyCLISetupDiagnosticsAndReconciliation(t *testing.T) {
	f := setupDeliveryPolicyCLIFixture(t)

	proj := mustCLIJSON[domain.Project](t, 0, "projects", "register", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--name", "PolicyCLI", "--root", f.repo)

	projPol := mustCLIJSON[domain.ProjectDeliveryPolicy](t, 0, "projects", "delivery-policy", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--project", proj.ID)
	if !projPol.Permissions.IsLocalOnly() || projPol.Version != 0 || projPol.RuntimeExternalDeliveryEnabled {
		t.Fatalf("expected local-only default policy, got %+v", projPol)
	}

	projPol = mustCLIJSON[domain.ProjectDeliveryPolicy](t, 0, "projects", "delivery-policy", "set",
		"--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", proj.ID, "--expected-version", "0",
		"--publish-branch=true", "--create-pull-request=true")
	if !projPol.Permissions.PublishBranch || !projPol.Permissions.CreatePullRequest || projPol.Permissions.MergeTargetBranch || projPol.Permissions.Release || projPol.Version != 1 {
		t.Fatalf("unexpected updated project policy: %+v", projPol)
	}

	readinessRep := mustCLIJSON[app.ProjectReadinessReport](t, projectNotReadyExitCode, "projects", "readiness", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--project", proj.ID)
	if readinessRep.DeliveryBoundary.Scope != domain.RuntimeDeliveryScopeLocal || !slices.Contains(readinessRep.DeliveryBoundary.Disallowed, "git_push") {
		t.Fatalf("readiness must stay truthful about local-only delivery: %+v", readinessRep.DeliveryBoundary)
	}

	req := mustCLIJSON[domain.Request](t, 0, "requests", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Push and release via goal text")
	assertCLIAgentRejected(t, f, proj.ID, req.ID)

	if code, _, _ := runCLI("requests", "delivery-policy", "set", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--request", req.ID, "--expected-version", "0", "--release=true"); code != 1 {
		t.Fatalf("expected exit 1 rejecting request policy widening, got %d", code)
	}
	reqPol := mustCLIJSON[domain.RequestDeliveryPolicy](t, 0, "requests", "delivery-policy", "set",
		"--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--request", req.ID, "--expected-version", "0",
		"--publish-branch=true", "--create-pull-request=false")
	if !reqPol.Effective.PublishBranch || reqPol.Effective.CreatePullRequest {
		t.Fatalf("unexpected effective request policy: %+v", reqPol)
	}

	verifiedRev := closeCLIRequestWithVerifiedCommit(t, f.ws, req.ID)
	verifyCLIUnknownReconciliationAndRevocation(t, f, proj.ID, req.ID, verifiedRev)
}

func verifyCLIUnknownReconciliationAndRevocation(t *testing.T, f *deliveryPolicyCLIFixture, projectID, requestID, verifiedRev string) {
	t.Helper()
	f.recipient.fail = app.ErrDeliveryResponseLost
	unknownDel, _ := f.deliverySvc.Deliver(t.Context(), app.DeliverRevisionInput{
		Actor: domain.RequestOwner, RequestID: requestID, IdempotencyKey: uuid.NewV4().String(), Action: domain.DeliveryActionPublishBranch, Revision: verifiedRev,
	})
	if unknownDel.State != domain.RevisionDeliveryStateUnknown {
		t.Fatalf("expected unknown delivery, got %+v", unknownDel)
	}

	page := mustCLIJSON[store.RevisionDeliveryPage](t, 0, "requests", "deliveries", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--request", requestID)
	detail := mustCLIJSON[domain.RevisionDeliveryDetail](t, 0, "requests", "delivery", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--request", requestID, "--delivery", unknownDel.ID)
	if len(page.Deliveries) != 1 || detail.Recovery == nil || detail.Recovery.VerifyRevision != verifiedRev {
		t.Fatalf("unexpected CLI deliveries output: page=%+v detail=%+v", page, detail)
	}

	resolved := mustCLIJSON[domain.RevisionDelivery](t, 0, "requests", "delivery-resolve",
		"--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--request", requestID, "--delivery", unknownDel.ID,
		"--expected-version", "2",
		"--resolution", "confirm_succeeded",
		"--external-ref", "refs/heads/artel/request/"+requestID,
		"--reason", "Verified branch matches verified SHA on test recipient")
	if resolved.State != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("expected reconciled succeeded delivery, got %+v", resolved)
	}

	mustCLIJSON[domain.ProjectDeliveryPolicy](t, 0, "projects", "delivery-policy", "set",
		"--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", projectID, "--expected-version", "1",
		"--publish-branch=false")
	reqPol := mustCLIJSON[domain.RequestDeliveryPolicy](t, 0, "requests", "delivery-policy", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--request", requestID)
	if !reqPol.Effective.IsLocalOnly() || !slices.Equal(reqPol.ClampedByProject, []domain.DeliveryAction{domain.DeliveryActionPublishBranch}) {
		t.Fatalf("expected publish_branch clamped after revocation, got %+v", reqPol)
	}
}
