package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type cliTestGroupRecipient struct {
	mu      sync.Mutex
	calls   []app.DeliveryUnitTargetRequest
	failOn  map[string]error
	inspect map[string]app.DeliveryUnitLookupResult
}

func newCLITestGroupRecipient() *cliTestGroupRecipient {
	return &cliTestGroupRecipient{
		failOn:  map[string]error{},
		inspect: map[string]app.DeliveryUnitLookupResult{},
	}
}

func (r *cliTestGroupRecipient) DeliverUnit(_ context.Context, req app.DeliveryUnitTargetRequest) (app.DeliveryTargetReceipt, error) {
	r.mu.Lock()
	r.calls = append(r.calls, req)
	key := req.UnitKey + ":" + string(req.Action)
	fail := r.failOn[key]
	delete(r.failOn, key)
	ref := "https://test.invalid/pr/" + req.UnitKey + "/" + req.AssembledRevision[:12]
	if fail != nil {
		if errors.Is(fail, context.DeadlineExceeded) {
			r.inspect[key] = app.DeliveryUnitLookupResult{
				Status:      app.DeliveryUnitLookupConfirmedApplied,
				ExternalRef: ref,
				Reason:      "confirmed on cli test recipient",
			}
		}
		r.mu.Unlock()
		return app.DeliveryTargetReceipt{}, fail
	}
	r.inspect[key] = app.DeliveryUnitLookupResult{
		Status:      app.DeliveryUnitLookupConfirmedApplied,
		ExternalRef: ref,
		Reason:      "confirmed on cli test recipient",
	}
	r.mu.Unlock()
	return app.DeliveryTargetReceipt{ExternalRef: ref, Summary: "created on cli test recipient"}, nil
}

func (r *cliTestGroupRecipient) InspectUnitDelivery(_ context.Context, req app.DeliveryUnitLookupRequest) (app.DeliveryUnitLookupResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := req.UnitKey + ":" + string(req.Action)
	if res, ok := r.inspect[key]; ok {
		return res, nil
	}
	return app.DeliveryUnitLookupResult{Status: app.DeliveryUnitLookupConfirmedNotApplied, Reason: "not applied"}, nil
}

func (r *cliTestGroupRecipient) countForUnit(unitKey string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c.UnitKey == unitKey {
			n++
		}
	}
	return n
}

type cliTestUnitVerifier struct{}

func (cliTestUnitVerifier) RunChecks(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitCheckOutcome, error) {
	return app.DeliveryUnitCheckOutcome{Passed: true, Summary: "cli checks passed " + req.AssembledRevision[:12]}, nil
}

func (cliTestUnitVerifier) RunReview(_ context.Context, req app.DeliveryUnitVerifyRequest) (app.DeliveryUnitReviewOutcome, error) {
	return app.DeliveryUnitReviewOutcome{Passed: true, ReviewRef: "revmux:" + req.AssembledRevision[:12], Summary: "cli revmux passed"}, nil
}

type deliveryGroupsCLIFixture struct {
	t          *testing.T
	store      *store.Store
	ws         *app.RequestWorkspaces
	privateDir string
	tokenFile  string
	endpoint   string
	repo       string
	projectID  string
	recipient  *cliTestGroupRecipient
}

func setupDeliveryGroupsCLIFixture(t *testing.T, withTestTarget, withVerifier bool) *deliveryGroupsCLIFixture {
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
	runDeliveryPolicyGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, repo, "add", "README.md")
	runDeliveryPolicyGit(t, repo, "commit", "-m", "init")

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
	ws := app.NewRequestWorkspaces(s, dataDir)
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, false, acp.Config{})

	var recipient *cliTestGroupRecipient
	opts := []api.Option{api.WithRequestWorkspaces(ws), api.WithProjectReadiness(readiness)}
	if withTestTarget || withVerifier {
		var svcOpts []app.DeliveryGroupServiceOption
		if withTestTarget {
			recipient = newCLITestGroupRecipient()
			svcOpts = append(svcOpts, app.WithDeliveryUnitTarget(recipient))
		}
		if withVerifier {
			v := cliTestUnitVerifier{}
			svcOpts = append(svcOpts, app.WithDeliveryUnitCheckRunner(v), app.WithDeliveryUnitReviewRunner(v))
		}
		opts = append(opts, api.WithDeliveryGroups(app.NewDeliveryGroupService(s, ws, svcOpts...)))
	}
	srv := httptest.NewServer(nil)
	host := strings.TrimPrefix(srv.URL, "http://")
	srv.Config.Handler = api.Protect(token, host, api.New(t.Context(), s, opts...))
	t.Cleanup(srv.Close)

	proj := mustCLIJSON[domain.Project](t, 0,
		"projects", "register", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--name", "CLI8a", "--root", repo, "--review-mode", "coordinator",
	)
	return &deliveryGroupsCLIFixture{
		t:          t,
		store:      s,
		ws:         ws,
		privateDir: privateDir,
		tokenFile:  tokenFile,
		endpoint:   srv.URL,
		repo:       repo,
		projectID:  proj.ID,
		recipient:  recipient,
	}
}

func (f *deliveryGroupsCLIFixture) createAcceptedRequestWithGoalID(goal, goalID, fileName, content string) (reqID, rev string) {
	f.t.Helper()
	createArgs := []string{
		"requests", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--goal", goal,
	}
	if goalID != "" {
		createArgs = append(createArgs, "--delivery-goal-id", goalID)
	}
	req := mustCLIJSON[domain.Request](f.t, 0, createArgs...)
	coordFile := filepath.Join(f.privateDir, "coord-"+req.ID+".grant")
	code, _, stderr := runCLI("requests", "credential", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--request", req.ID, "--participant", "coordinator", "--output", coordFile)
	if code != 0 {
		f.t.Fatalf("issue coord credential: %d %s", code, stderr)
	}
	started := mustCLIJSON[domain.Request](f.t, 0,
		"requests", "start", "--endpoint", f.endpoint, "--agent-file", coordFile, "--request", req.ID,
	)
	card := mustCLIJSON[domain.RequestCard](f.t, 0,
		"requests", "add-card", "--endpoint", f.endpoint, "--agent-file", coordFile, "--request", req.ID, "--title", "Add "+fileName,
	)
	devFile := filepath.Join(f.privateDir, "dev-"+card.ID+".grant")
	code, _, stderr = runCLI("requests", "credential", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--request", req.ID, "--participant", card.ID, "--output", devFile)
	if code != 0 {
		f.t.Fatalf("issue dev credential: %d %s", code, stderr)
	}
	mustCLIJSON[domain.RequestCard](f.t, 0,
		"requests", "move", "--endpoint", f.endpoint, "--agent-file", devFile, "--card", card.ID, "--state", "development", "--expected-version", "1",
	)
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, fileName), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	runDeliveryPolicyGit(f.t, started.Workspace.Path, "add", fileName)
	runDeliveryPolicyGit(f.t, started.Workspace.Path, "commit", "-m", "add "+fileName)
	rev = runDeliveryPolicyGit(f.t, started.Workspace.Path, "rev-parse", "HEAD")
	mustCLIJSON[domain.RequestCard](f.t, 0,
		"requests", "move", "--endpoint", f.endpoint, "--agent-file", devFile, "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", rev,
	)
	mustCLIJSON[domain.RequestCard](f.t, 0,
		"requests", "move", "--endpoint", f.endpoint, "--agent-file", coordFile, "--card", card.ID, "--state", "done", "--expected-version", "3", "--reason", "accepted",
	)
	mustCLIJSON[domain.Request](f.t, 0,
		"requests", "close", "--endpoint", f.endpoint, "--agent-file", coordFile, "--request", req.ID,
		"--revision", rev, "--verification", "local tests passed", "--summary", "Done "+fileName,
	)
	return req.ID, rev
}

func (f *deliveryGroupsCLIFixture) createAcceptedRequest(goal, fileName, content string) (reqID, rev string) {
	return f.createAcceptedRequestWithGoalID(goal, "", fileName, content)
}

func runCLIIsolatedTestAgent(t *testing.T, packetPath, responsePath string) {
	t.Helper()
	// #nosec G304 -- Test helper reads and writes test-owned temp paths.
	raw, err := os.ReadFile(packetPath)
	if err != nil {
		t.Fatal(err)
	}
	var packet domain.DeliveryGroupDecisionPacket
	if err := json.Unmarshal(raw, &packet); err != nil {
		t.Fatal(err)
	}
	resp := domain.DeliveryGroupDecisionResponse{
		SchemaVersion:         domain.DeliveryGroupDecisionResponseSchema,
		GroupID:               packet.GroupID,
		GroupVersion:          packet.GroupVersion,
		GroupingPolicyVersion: packet.GroupingPolicy.Version,
		PacketDigest:          packet.PacketDigest,
		AgentLabel:            "cli-isolated-agent",
		Strategy:              domain.DeliveryGroupingStrategySeparatePRs,
		Explanation:           "Disjoint files allow separate PRs with independent rollback",
	}
	out, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(responsePath, out, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: CLI accepts --agent-file on owner-only grouping commands,
// shows stale readiness in JSON or --format text after base drift, fails to
// sanitize ANSI sequences in --format text, or pretends external delivery
// succeeded in local-only production mode.
func TestDeliveryGroupsCLILocalOnlyLiveGitDriftAndAuth(t *testing.T) {
	f := setupDeliveryGroupsCLIFixture(t, false, false)
	baseMain := runDeliveryPolicyGit(t, f.repo, "rev-parse", "refs/heads/main")
	reqA, _ := f.createAcceptedRequestWithGoalID("Feature A", "cli-goal-ab", "a.txt", "alpha\n")
	reqB, _ := f.createAcceptedRequestWithGoalID("Feature B", "cli-goal-ab", "b.txt", "beta\n")

	assertDeliveryGroupsCLIAuthAndPolicy(t, f)
	assertCLIEnvAgentRejectsXDGOwnerFallback(t, f)
	groupID, unitAID := prepareCLIGoalAndIsolatedAgentGroup(t, f, reqA, reqB)
	assertCLILocalOnlyFailClosedAndDrift(t, f, groupID, unitAID, baseMain)
}

// Observable failure: In an agent environment with ARTEL_REQUEST_CREDENTIAL_FILE
// set, omitting --token-file falls back to the XDG owner token in HOME instead
// of refusing owner-only delivery group commands.
func assertCLIEnvAgentRejectsXDGOwnerFallback(t *testing.T, f *deliveryGroupsCLIFixture) {
	t.Helper()
	isoHome := t.TempDir()
	xdgConfig := filepath.Join(isoHome, ".config")
	artelCfg := filepath.Join(xdgConfig, "artel")
	if err := os.MkdirAll(artelCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Test copies test-owned token file into isolated temp HOME.
	ownerBytes, err := os.ReadFile(f.tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G703 -- Test writes into a test-owned temporary directory created by t.TempDir.
	if err := os.WriteFile(filepath.Join(artelCfg, "local-owner.token"), ownerBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", isoHome)
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("ARTEL_TOKEN_FILE", "")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", filepath.Join(f.privateDir, "agent.grant"))

	if code, _, stderr := runCLI("projects", "delivery-grouping-policy", "show", "--endpoint", f.endpoint, "--project", f.projectID); code != 2 || !strings.Contains(stderr, "ARTEL_REQUEST_CREDENTIAL_FILE") {
		t.Fatalf("expected exit 2 refusing ARTEL_REQUEST_CREDENTIAL_FILE on grouping policy, got code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := runCLI("delivery-groups", "list", "--endpoint", f.endpoint, "--project", f.projectID); code != 2 || !strings.Contains(stderr, "ARTEL_REQUEST_CREDENTIAL_FILE") {
		t.Fatalf("expected exit 2 refusing ARTEL_REQUEST_CREDENTIAL_FILE on delivery-groups, got code=%d stderr=%q", code, stderr)
	}

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	pol := mustCLIJSON[domain.ProjectDeliveryGroupingPolicy](t, 0,
		"projects", "delivery-grouping-policy", "show", "--endpoint", f.endpoint, "--project", f.projectID,
	)
	if pol.ProjectID != f.projectID {
		t.Fatalf("expected owner XDG lookup to succeed without agent env, got %+v", pol)
	}
}

func assertDeliveryGroupsCLIAuthAndPolicy(t *testing.T, f *deliveryGroupsCLIFixture) {
	t.Helper()
	if code, out, _ := runCLI("delivery-groups", "--help"); code != 0 || !strings.Contains(out, "prepare") {
		t.Fatalf("expected help exit 0, got %d %q", code, out)
	}
	if code, _, _ := runCLI("projects", "delivery-grouping-policy", "show", "--project", f.projectID, "--agent-file", "/tmp/x"); code != 2 {
		t.Fatalf("expected exit 2 for --agent-file on projects delivery-grouping-policy, got %d", code)
	}
	if code, _, _ := runCLI("delivery-groups", "list", "--project", f.projectID, "--agent-file", "/tmp/x"); code != 2 {
		t.Fatalf("expected exit 2 for --agent-file on delivery-groups, got %d", code)
	}
	pol := mustCLIJSON[domain.ProjectDeliveryGroupingPolicy](t, 0,
		"projects", "delivery-grouping-policy", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--project", f.projectID,
	)
	if pol.DefaultMode != domain.DeliveryGroupingModeAuto || pol.RuntimeExternalDeliveryEnabled {
		t.Fatalf("unexpected default policy: %+v", pol)
	}
	pol = mustCLIJSON[domain.ProjectDeliveryGroupingPolicy](t, 0,
		"projects", "delivery-grouping-policy", "set", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--expected-version", "0", "--default-mode", "auto",
		"--allowed-mode", "auto", "--allowed-mode", "separate_prs",
	)
	if pol.Version != 1 || len(pol.AllowedModes) != 2 {
		t.Fatalf("unexpected updated grouping policy: %+v", pol)
	}
}

func prepareCLIGoalAndIsolatedAgentGroup(t *testing.T, f *deliveryGroupsCLIFixture, reqA, reqB string) (groupID, unitAID string) {
	t.Helper()
	// Create group purely by shared --goal-id WITHOUT passing any --request UUIDs.
	group := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--selection", "goal", "--goal-id", "cli-goal-ab",
		"--goal", "Ship \x1b[31mA+B\x1b[0m",
	)
	if group.Status != domain.DeliveryGroupStatusAwaitingDecision || len(group.Members) != 2 ||
		group.Members[0].RequestID != reqA || group.Members[1].RequestID != reqB {
		t.Fatalf("expected awaiting_decision with goal_id members [%s,%s], got status=%s members=%+v",
			reqA, reqB, group.Status, group.Members)
	}
	if code, _, _ := runCLI("delivery-groups", "decide", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", group.Group.ID, "--expected-version", "1", "--decided-by", "agent",
		"--strategy", "separate_prs", "--explanation", "forged"); code != 2 {
		t.Fatalf("expected exit 2 for forged --decided-by agent on decide, got %d", code)
	}

	packetPath := filepath.Join(f.privateDir, "decision-packet.json")
	responsePath := filepath.Join(f.privateDir, "decision-response.json")
	assertDecisionPacketPrivateOutputGuards(t, f, group.Group.ID)

	packet := mustCLIJSON[domain.DeliveryGroupDecisionPacket](t, 0,
		"delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", group.Group.ID, "--output", packetPath,
	)
	if info, err := os.Lstat(packetPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected private 0600 packet file, got err=%v mode=%v", err, info.Mode())
	}
	if len(packet.Members) != 2 || len(packet.PacketDigest) != 64 {
		t.Fatalf("unexpected exported decision packet: %+v", packet)
	}
	runCLIIsolatedTestAgent(t, packetPath, responsePath)

	group = mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "decide-import", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", group.Group.ID, "--file", responsePath,
	)
	if group.Group.DecisionState != domain.DeliveryGroupDecisionDecided ||
		group.Group.DecisionSource != domain.DeliveryDecisionSourceAgent ||
		group.Group.DecisionAgentLabel != "cli-isolated-agent" || len(group.Units) != 2 {
		t.Fatalf("unexpected decided group after import: %+v", group)
	}
	prep := mustCLIJSON[app.PrepareDeliveryGroupReport](t, 0,
		"delivery-groups", "prepare", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", group.Group.ID,
	)
	if prep.Group.Status != domain.DeliveryGroupStatusReady {
		t.Fatalf("expected ready after direct preparation, got %s", prep.Group.Status)
	}
	return group.Group.ID, prep.Group.Units[0].Unit.ID
}

// Observable failure (adversarial-9): decision-packet --output overwrites an
// existing file or follows a symlink instead of publishing a new private 0600 file.
func assertDecisionPacketPrivateOutputGuards(t *testing.T, f *deliveryGroupsCLIFixture, groupID string) {
	t.Helper()
	existingFile := filepath.Join(f.privateDir, "existing-file.txt")
	if err := os.WriteFile(existingFile, []byte("preserve-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI("delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--output", existingFile); code != 1 {
		t.Fatalf("expected exit 1 refusing to overwrite existing file, got %d", code)
	}
	symlinkPath := filepath.Join(f.privateDir, "packet-link.json")
	if err := os.Symlink(existingFile, symlinkPath); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI("delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--output", symlinkPath); code != 2 {
		t.Fatalf("expected exit 2 refusing symlink destination, got %d", code)
	}
	// #nosec G304 -- Reads test-owned temp file to confirm it was not overwritten.
	if preserved, err := os.ReadFile(existingFile); err != nil || string(preserved) != "preserve-me\n" {
		t.Fatalf("existing file was modified: %q %v", string(preserved), err)
	}
}

func assertCLILocalOnlyFailClosedAndDrift(t *testing.T, f *deliveryGroupsCLIFixture, groupID, unitAID, baseMain string) {
	t.Helper()
	if code, _, _ := runCLI("delivery-groups", "verify", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", unitAID, "--expected-version", "2"); code != 1 {
		t.Fatalf("expected exit 1 for verify without runner, got %d", code)
	}
	mustCLIJSON[domain.ProjectDeliveryPolicy](t, 0,
		"projects", "delivery-policy", "set", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--expected-version", "0", "--publish-branch=true", "--create-pull-request=true",
	)
	if code, _, _ := runCLI("delivery-groups", "deliver", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--action", "create_pull_request"); code != 1 {
		t.Fatalf("expected exit 1 for deliver in local-only mode, got %d", code)
	}

	if err := os.WriteFile(filepath.Join(f.repo, "main-advance.txt"), []byte("new base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, f.repo, "add", "main-advance.txt")
	runDeliveryPolicyGit(t, f.repo, "commit", "-m", "advance main")
	newMain := runDeliveryPolicyGit(t, f.repo, "rev-parse", "refs/heads/main")
	if newMain == baseMain {
		t.Fatal("expected main to advance")
	}

	drifted := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID,
	)
	if drifted.Status == domain.DeliveryGroupStatusReady || drifted.Units[0].ReadinessState != domain.DeliveryUnitReadinessBaseDrifted ||
		drifted.Units[0].Verification.State != domain.DeliveryUnitVerificationStale {
		t.Fatalf("CLI show must reflect live base drift, got status=%s unit0=%+v", drifted.Status, drifted.Units[0])
	}
	code, textOut, stderr := runCLI("delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--format", "text")
	if code != 0 || stderr != "" || strings.Contains(textOut, "\x1b") ||
		!strings.Contains(textOut, "base_drifted=true") || !strings.Contains(textOut, "verification=stale") || !strings.Contains(textOut, "links: (none)") {
		t.Fatalf("unexpected show --format text output: code=%d stderr=%q out=%q", code, stderr, textOut)
	}
	gitInsp := mustCLIJSON[app.DeliveryGroupGitInspection](t, 0,
		"delivery-groups", "git", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID,
	)
	if gitInsp.LiveTargetHead != newMain || !gitInsp.Units[0].BaseDrifted {
		t.Fatalf("unexpected CLI git output: %+v", gitInsp)
	}
}

// Observable failure: CLI lost-response recovery after daemon restart duplicates
// PR #1 or fails to surface confirmed links for both PRs.
func TestDeliveryGroupsCLILostResponseRestartReconcileAndResume(t *testing.T) {
	f := setupDeliveryGroupsCLIFixture(t, true, true)
	baseMain := runDeliveryPolicyGit(t, f.repo, "rev-parse", "refs/heads/main")
	reqA, _ := f.createAcceptedRequest("Feature A", "a.txt", "alpha\n")
	reqB, _ := f.createAcceptedRequest("Feature B", "b.txt", "beta\n")

	mustCLIJSON[domain.ProjectDeliveryPolicy](t, 0,
		"projects", "delivery-policy", "set", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--expected-version", "0", "--publish-branch=true", "--create-pull-request=true",
	)
	group := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--selection", "request_list", "--mode", "separate_prs",
		"--request", reqA, "--request", reqB,
	)
	mustCLIJSON[app.PrepareDeliveryGroupReport](t, 0,
		"delivery-groups", "prepare", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", group.Group.ID,
	)

	resumed := runCLILostResponseReconcileAndResume(t, f, group.Group.ID)
	assertCLIConfirmedLinksAndManualResolve(t, f, group.Group.ID, resumed, baseMain)
}

func runCLILostResponseReconcileAndResume(t *testing.T, f *deliveryGroupsCLIFixture, groupID string) app.DeliverDeliveryGroupReport {
	t.Helper()
	f.recipient.mu.Lock()
	f.recipient.failOn["pr-1:create_pull_request"] = context.DeadlineExceeded
	f.recipient.mu.Unlock()

	first := mustCLIJSON[app.DeliverDeliveryGroupReport](t, 0,
		"delivery-groups", "deliver", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--action", "create_pull_request",
	)
	if first.Group.Status != domain.DeliveryGroupStatusUnknown || len(first.Units) != 1 || first.Units[0].Outcome != "unknown" {
		t.Fatalf("expected unknown outcome on pr-1 response loss, got %+v", first)
	}
	if err := f.store.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	delDetail := mustCLIJSON[store.DeliveryUnitDeliveryDetail](t, 0,
		"delivery-groups", "delivery", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", first.Units[0].UnitID, "--delivery", first.Units[0].Delivery.ID,
	)
	if delDetail.Delivery.State != domain.RevisionDeliveryStateUnknown || delDetail.Recovery == nil {
		t.Fatalf("expected unknown delivery + recovery guide, got %+v", delDetail)
	}
	if code, _, _ := runCLI("delivery-groups", "deliver", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--action", "create_pull_request"); code != 1 {
		t.Fatalf("expected exit 1 on blind retry while unknown, got %d", code)
	}
	if f.recipient.countForUnit("pr-1") != 1 {
		t.Fatalf("blind retry duplicated pr-1: calls=%d", f.recipient.countForUnit("pr-1"))
	}
	rec := mustCLIJSON[app.ReconcileDeliveryGroupReport](t, 0,
		"delivery-groups", "reconcile", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID,
	)
	if len(rec.Reconciled) != 1 || rec.Reconciled[0].Status != domain.RevisionDeliveryStateSucceeded {
		t.Fatalf("expected pr-1 reconciled succeeded, got %+v", rec)
	}
	resumed := mustCLIJSON[app.DeliverDeliveryGroupReport](t, 0,
		"delivery-groups", "deliver", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--action", "create_pull_request",
	)
	if resumed.Group.Status != domain.DeliveryGroupStatusCompleted ||
		resumed.Units[0].Outcome != "already_succeeded" || resumed.Units[1].Outcome != "succeeded" {
		t.Fatalf("expected resumed completion without duplicate, got %+v", resumed.Units)
	}
	if f.recipient.countForUnit("pr-1") != 1 || f.recipient.countForUnit("pr-2") != 1 {
		t.Fatalf("expected exactly 1 call each for pr-1 and pr-2, got %d and %d",
			f.recipient.countForUnit("pr-1"), f.recipient.countForUnit("pr-2"))
	}
	return resumed
}

func assertCLIConfirmedLinksAndManualResolve(t *testing.T, f *deliveryGroupsCLIFixture, groupID string, resumed app.DeliverDeliveryGroupReport, baseMain string) {
	t.Helper()
	code, textOut, stderr := runCLI("delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--format", "text")
	if code != 0 || stderr != "" ||
		!strings.Contains(textOut, "https://test.invalid/pr/pr-1/") || !strings.Contains(textOut, "https://test.invalid/pr/pr-2/") {
		t.Fatalf("expected both confirmed PR links in CLI text output: code=%d stderr=%q out=%q", code, stderr, textOut)
	}
	if runDeliveryPolicyGit(t, f.repo, "rev-parse", "refs/heads/main") != baseMain {
		t.Fatal("target branch main was modified")
	}
	page := mustCLIJSON[store.DeliveryGroupPage](t, 0,
		"delivery-groups", "list", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--project", f.projectID,
	)
	if len(page.Groups) != 1 || page.Groups[0].ID != groupID {
		t.Fatalf("unexpected delivery-groups list page: %+v", page)
	}

	f.recipient.mu.Lock()
	f.recipient.failOn["pr-1:publish_branch"] = context.DeadlineExceeded
	f.recipient.mu.Unlock()
	u1 := resumed.Group.Units[0].Unit
	pubDel := mustCLIJSON[domain.DeliveryUnitDelivery](t, 0,
		"delivery-groups", "deliver", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", u1.ID, "--action", "publish_branch",
		"--base-revision", u1.BaseRevision, "--assembled-revision", u1.AssembledRevision,
	)
	if pubDel.State != domain.RevisionDeliveryStateUnknown {
		t.Fatalf("expected unknown publish_branch delivery, got %+v", pubDel)
	}
	resolved := mustCLIJSON[domain.DeliveryUnitDelivery](t, 0,
		"delivery-groups", "resolve", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", u1.ID, "--delivery", pubDel.ID,
		"--expected-version", "2", "--resolution", "confirm_succeeded",
		"--external-ref", "branch:"+u1.DeliveryBranch, "--reason", "owner verified branch ref on target",
	)
	if resolved.State != domain.RevisionDeliveryStateSucceeded || resolved.ExternalRef != "branch:"+u1.DeliveryBranch {
		t.Fatalf("unexpected manual resolve result: %+v", resolved)
	}
}

// Observable failure & coverage gap (adversarial-1, CLI boundary):
// Previously, no CLI test exercised changing projects.root_path X->Y,
// rejecting mixed X+Y delivery group creation, or replacing directory X on disk
// with an impostor repo at the exact same path across show/unit/git/prepare/
// decision-packet/decide-import while verifying path-free errors and grant isolation.
func TestDeliveryGroupsCLIPinnedSourceRepoRootChangeAndSubstitution(t *testing.T) {
	f := setupDeliveryGroupsCLIFixture(t, false, false)
	repoX := f.repo
	mainX := runDeliveryPolicyGit(t, repoX, "rev-parse", "refs/heads/main")
	reqA, _ := f.createAcceptedRequest("CLI Task A", "a.txt", "alpha\n")
	reqB, _ := f.createAcceptedRequest("CLI Task B", "b.txt", "beta\n")

	group := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--selection", "request_list", "--mode", "auto",
		"--request", reqA, "--request", reqB,
	)

	// Switch project root_path from X to a separate temporary repository Y.
	repoY := initCLITempGitRepo(t, "y-only.txt", "from Y\n")
	mainY := runDeliveryPolicyGit(t, repoY, "rev-parse", "refs/heads/main")
	if _, err := app.New(f.store).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+f.projectID, app.Command{
		Action:          app.EditProject,
		ProjectID:       f.projectID,
		ExpectedVersion: 1,
		RootPath:        &repoY,
	}); err != nil {
		t.Fatalf("update project root_path X->Y: %v", err)
	}

	// Mixing a request from X with a newly created request on Y MUST exit 1 without leaking paths.
	reqY := mustCLIJSON[domain.Request](t, 0,
		"requests", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--goal", "CLI Task Y",
	)
	code, out, stderr := runCLI("delivery-groups", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--selection", "request_list", "--mode", "separate_prs",
		"--request", reqA, "--request", reqY.ID)
	if code != 1 {
		t.Fatalf("expected exit 1 rejecting mixed X+Y group, got code=%d out=%q stderr=%q", code, out, stderr)
	}
	assertCLINoPathLeak(t, out+stderr, repoX, repoY)

	// Pinned group on X must work end-to-end via CLI after X->Y root change, leaving Y untouched.
	unitAID := verifyCLIPinnedGroupOnXAfterRootChange(t, f, group.Group.ID, mainX, mainY, repoX, repoY)

	// Create a second undecided auto group pinned to X with a valid exported packet+response for substitution checks.
	autoGroup := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "create", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--project", f.projectID, "--selection", "request_list", "--mode", "auto",
		"--request", reqA, "--request", reqB,
	)
	autoPktPath := filepath.Join(f.privateDir, "auto-pinned-packet.json")
	autoRespPath := filepath.Join(f.privateDir, "auto-pinned-response.json")
	mustCLIJSON[domain.DeliveryGroupDecisionPacket](t, 0,
		"delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", autoGroup.Group.ID, "--output", autoPktPath,
	)
	runCLIIsolatedTestAgent(t, autoPktPath, autoRespPath)

	// Grant isolation: --agent-file must still fail with exit 2.
	if code, _, _ := runCLI("delivery-groups", "show", "--endpoint", f.endpoint, "--agent-file", "/tmp/x", "--group", group.Group.ID); code != 2 {
		t.Fatalf("expected exit 2 refusing --agent-file on delivery-groups show, got %d", code)
	}

	verifyCLIImpostorRepoSubstitution(t, f, group.Group.ID, unitAID, autoGroup.Group.ID, autoRespPath, mainX, repoX, repoY)
}

func initCLITempGitRepo(t *testing.T, fileName, content string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, fileName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runDeliveryPolicyGit(t, repo, "add", fileName)
	runDeliveryPolicyGit(t, repo, "commit", "-m", "init "+fileName)
	return repo
}

func verifyCLIPinnedGroupOnXAfterRootChange(
	t *testing.T,
	f *deliveryGroupsCLIFixture,
	groupID, mainX, mainY, repoX, repoY string,
) string {
	t.Helper()
	pktPath := filepath.Join(f.privateDir, "x-packet.json")
	respPath := filepath.Join(f.privateDir, "x-response.json")
	pkt := mustCLIJSON[domain.DeliveryGroupDecisionPacket](t, 0,
		"delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--output", pktPath,
	)
	if pkt.LiveTargetHead != mainX {
		t.Fatalf("CLI decision-packet expected mainX=%s, got %s", mainX, pkt.LiveTargetHead)
	}
	runCLIIsolatedTestAgent(t, pktPath, respPath)
	decided := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "decide-import", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--file", respPath,
	)
	if decided.Git == nil || !decided.Git.Healthy || decided.Git.LiveTargetHead != mainX {
		t.Fatalf("CLI decide-import expected healthy mainX=%s, got %+v", mainX, decided.Git)
	}
	prep := mustCLIJSON[app.PrepareDeliveryGroupReport](t, 0,
		"delivery-groups", "prepare", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID,
	)
	if prep.Group.Status != domain.DeliveryGroupStatusReady || prep.Group.Git == nil || prep.Group.Git.LiveTargetHead != mainX {
		t.Fatalf("CLI prepare expected ready on mainX=%s, got status=%s git=%+v", mainX, prep.Group.Status, prep.Group.Git)
	}
	unitAID := prep.Group.Units[0].Unit.ID
	unitDetail := mustCLIJSON[domain.DeliveryUnitDetail](t, 0,
		"delivery-groups", "unit", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", unitAID,
	)
	if unitDetail.ReadinessState != domain.DeliveryUnitReadinessReady || unitDetail.Git == nil || unitDetail.Git.LiveTargetHead != mainX {
		t.Fatalf("CLI unit expected ready on mainX=%s, got %+v", mainX, unitDetail)
	}
	if gotMainY := runDeliveryPolicyGit(t, repoY, "rev-parse", "refs/heads/main"); gotMainY != mainY {
		t.Fatalf("repoY main changed: %s -> %s", mainY, gotMainY)
	}
	if refsY := runDeliveryPolicyGit(t, repoY, "for-each-ref", "refs/heads/artel/delivery"); refsY != "" {
		t.Fatalf("repoY must stay untouched, got refs %q", refsY)
	}
	return unitAID
}

func verifyCLIImpostorRepoSubstitution(
	t *testing.T,
	f *deliveryGroupsCLIFixture,
	groupID, unitAID, autoGroupID, autoRespPath, mainX, repoX, repoY string,
) {
	t.Helper()
	impostor, backupX, restore := swapCLIRepoWithImpostor(t, repoX)
	defer restore()

	secretPaths := []string{repoX, repoY, backupX, impostor}
	assertCLIShowAndUnitDegradedOnImpostor(t, f, groupID, unitAID, secretPaths...)
	assertCLIMutationsFailOnImpostor(t, f, groupID, autoGroupID, autoRespPath, secretPaths...)

	restore()

	recovered := mustCLIJSON[domain.DeliveryGroupDetail](t, 0,
		"delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID,
	)
	if recovered.Status != domain.DeliveryGroupStatusReady || recovered.Git == nil || !recovered.Git.Healthy || recovered.Git.LiveTargetHead != mainX {
		t.Fatalf("CLI show must recover to ready once repo X is restored, got status=%s git=%+v", recovered.Status, recovered.Git)
	}
}

func swapCLIRepoWithImpostor(t *testing.T, repoX string) (impostor, backupX string, restore func()) {
	t.Helper()
	impostor = initCLITempGitRepo(t, "impostor.txt", "spoofed\n")
	backupX = filepath.Join(filepath.Dir(repoX), "backup-cli-x")
	if err := os.Rename(repoX, backupX); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(impostor, repoX); err != nil {
		_ = os.Rename(backupX, repoX)
		t.Fatal(err)
	}
	restored := false
	restore = func() {
		if restored {
			return
		}
		restored = true
		if err := os.Rename(repoX, impostor); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(backupX, repoX); err != nil {
			t.Fatal(err)
		}
	}
	return impostor, backupX, restore
}

func assertCLIShowAndUnitDegradedOnImpostor(t *testing.T, f *deliveryGroupsCLIFixture, groupID, unitAID string, secretPaths ...string) {
	t.Helper()
	code, showOut, showErr := runCLI("delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID)
	if code != 0 || showErr != "" {
		t.Fatalf("CLI show on substituted repo: code=%d stderr=%q", code, showErr)
	}
	assertCLINoPathLeak(t, showOut+showErr, secretPaths...)
	var show domain.DeliveryGroupDetail
	if err := json.Unmarshal([]byte(showOut), &show); err != nil {
		t.Fatal(err)
	}
	if show.Status != domain.DeliveryGroupStatusBlocked || show.Git == nil || show.Git.Healthy ||
		show.Git.LiveTargetHead != "" || !strings.Contains(show.Git.Error, "project repository identity changed") ||
		show.Units[0].ReadinessState != domain.DeliveryUnitReadinessGitDrift {
		t.Fatalf("CLI show must degrade safely on substituted repo X, got status=%s git=%+v unit0=%+v", show.Status, show.Git, show.Units[0])
	}

	code, textOut, textErr := runCLI("delivery-groups", "show", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID, "--format", "text")
	if code != 0 || textErr != "" || !strings.Contains(textOut, "project repository identity changed") {
		t.Fatalf("CLI show --format text expected path-free identity error, got code=%d stderr=%q out=%q", code, textErr, textOut)
	}
	assertCLINoPathLeak(t, textOut+textErr, secretPaths...)

	unitDetail := mustCLIJSON[domain.DeliveryUnitDetail](t, 0,
		"delivery-groups", "unit", "--endpoint", f.endpoint, "--token-file", f.tokenFile,
		"--group", groupID, "--unit", unitAID,
	)
	if unitDetail.ReadinessState != domain.DeliveryUnitReadinessGitDrift || unitDetail.Git == nil ||
		!strings.Contains(unitDetail.Git.Error, "project repository identity changed") {
		t.Fatalf("CLI unit must degrade safely on substituted repo X, got %+v", unitDetail)
	}
}

func assertCLIMutationsFailOnImpostor(t *testing.T, f *deliveryGroupsCLIFixture, groupID, autoGroupID, autoRespPath string, secretPaths ...string) {
	t.Helper()
	for _, args := range [][]string{
		{"delivery-groups", "git", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID},
		{"delivery-groups", "decision-packet", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", autoGroupID},
		{"delivery-groups", "decide-import", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", autoGroupID, "--file", autoRespPath},
		{"delivery-groups", "prepare", "--endpoint", f.endpoint, "--token-file", f.tokenFile, "--group", groupID},
	} {
		code, out, errText := runCLI(args...)
		if code != 1 || !strings.Contains(errText, "project repository identity changed") {
			t.Fatalf("CLI %v expected exit 1 with repository identity error, got code=%d out=%q err=%q", args[:2], code, out, errText)
		}
		assertCLINoPathLeak(t, out+errText, secretPaths...)
	}
}

func assertCLINoPathLeak(t *testing.T, text string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if p != "" && strings.Contains(text, p) {
			t.Fatalf("CLI output leaked internal path %q: %s", p, text)
		}
	}
	if strings.Contains(text, "/.git") {
		t.Fatalf("CLI output leaked internal .git path: %s", text)
	}
}
