package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type mcpTestEnv struct {
	t          *testing.T
	store      *store.Store
	workspaces *app.RequestWorkspaces
	tracker    *app.ACPClaimActivityTracker
	record     local.DaemonRecord
	ownerToken string
	instance   string
	endpoint   string
	grantDir   string
	repo       string
	projectID  string
	requestID  string
}

func newMCPTestEnv(t *testing.T) *mcpTestEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	grantDir := filepath.Join(base, "grants")
	privateDir := filepath.Join(base, "private")
	for _, dir := range []string{dataDir, grantDir, privateDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ownerToken, err := local.InitToken(filepath.Join(privateDir, "owner.token"))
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
	tracker := app.NewACPClaimActivityTracker()
	record := startPinnedMCPServer(t, instance, ownerToken, api.New(t.Context(), s, api.WithRequestWorkspaces(ws), api.WithClaimActivity(tracker)))

	repo := filepath.Join(base, "repo")
	initMCPGitRepo(t, repo)
	projID, reqID := seedMCPProjectAndRequest(t, s, repo)
	return &mcpTestEnv{
		t: t, store: s, workspaces: ws, tracker: tracker, record: record,
		ownerToken: ownerToken, instance: instance, endpoint: record.Endpoint,
		grantDir: grantDir, repo: repo, projectID: projID, requestID: reqID,
	}
}

func startPinnedMCPServer(t *testing.T, instance, ownerToken string, next http.Handler) local.DaemonRecord {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	record, tlsCfg, err := local.NewDaemonTLS(ln.Addr().String(), instance)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler:           api.Protect(ownerToken, ln.Addr().String(), next, record),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(tls.NewListener(ln, tlsCfg)) }()
	t.Cleanup(func() { _ = srv.Close() })
	return record
}

func seedMCPProjectAndRequest(t *testing.T, s *store.Store, repo string) (string, string) {
	t.Helper()
	projName := "mcp-proj"
	projRes, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "MCP sandbox test request", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	return proj.ID, req.ID
}

func runMCPGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	// #nosec G204 -- test git command on temporary directory with isolated config
	cmd := exec.CommandContext(t.Context(), "git", fullArgs...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initMCPGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	runMCPGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMCPGit(t, dir, "add", "README.md")
	runMCPGit(t, dir, "commit", "-m", "initial")
}

func (e *mcpTestEnv) writeGrant(name string, cred app.RequestCredential) string {
	e.t.Helper()
	path := filepath.Join(e.grantDir, name)
	data, err := json.Marshal(cred)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := local.WritePrivateFile(path, data, false); err != nil {
		e.t.Fatal(err)
	}
	return path
}

func (e *mcpTestEnv) runMCPFrames(grantFile string, frames []string) ([]mcpRPCResponse, int, string) {
	e.t.Helper()
	var in bytes.Buffer
	for _, f := range frames {
		in.WriteString(f)
		in.WriteByte('\n')
	}
	var out, errOut bytes.Buffer
	code := mcpCmd([]string{"--endpoint", e.endpoint, "--agent-file", grantFile}, &in, &out, &errOut)
	var responses []mcpRPCResponse
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r mcpRPCResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			e.t.Fatalf("invalid JSON-RPC response %q: %v", line, err)
		}
		responses = append(responses, r)
	}
	return responses, code, errOut.String()
}

func TestArtelctlMCPRejectsOwnerClaimlessAndUnpinnedCredentials(t *testing.T) {
	env := newMCPTestEnv(t)
	claimless := app.NewRequestCredential(env.ownerToken, env.instance, env.requestID, domain.Coordinator)
	claimless.Daemon = &env.record
	claimlessFile := env.writeGrant("claimless.grant", claimless)
	if _, code, errStr := env.runMCPFrames(claimlessFile, nil); code != 1 || !strings.Contains(errStr, "invalid assignment claim credential") {
		t.Fatalf("expected claimless grant rejection, got code=%d err=%q", code, errStr)
	}
	fakeOwner := app.RequestCredential{
		RequestID: env.requestID, Participant: domain.Coordinator,
		Claim: uuid.NewV4().String(), Token: env.ownerToken, Daemon: &env.record,
	}
	fakeOwnerFile := env.writeGrant("owner-fake.grant", fakeOwner)
	resps, code, _ := env.runMCPFrames(fakeOwnerFile, []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
	})
	if code != 0 || len(resps) != 1 {
		t.Fatalf("expected JSON-RPC tool error for owner token, code=%d resps=%+v", code, resps)
	}
	assertMCPToolError(t, resps[0].Result, "unauthorized", env.ownerToken)
	unpinned := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, domain.Coordinator, uuid.NewV4().String())
	unpinnedFile := env.writeGrant("unpinned.grant", unpinned)
	if _, code, errStr := env.runMCPFrames(unpinnedFile, nil); code != 1 || !strings.Contains(errStr, "verified daemon identity") {
		t.Fatalf("expected unpinned grant rejection, got code=%d err=%q", code, errStr)
	}
}

func TestArtelctlMCPDeveloperJourneyIsolationAndStaleClaimRejection(t *testing.T) {
	env := newMCPTestEnv(t)
	card1, card2 := runCoordMCPSetup(t, env)
	devClaim, devCred, devGrant, headSHA := startDevMCPTurnWithCommit(t, env, card1.ID)
	assertDevMCPJourneyAndIsolation(t, env, devGrant, card1.ID, card2.ID, headSHA)
	assertMCPIntegerPagination(t, env, devGrant, card1.ID, headSHA)
	assertOpenMCPPipeRejectedAfterClaimRotation(t, env, devClaim, devCred, devGrant)
	assertMCPCommittedOutcome(t, env, card1.ID, headSHA)
}

func runCoordMCPSetup(t *testing.T, env *mcpTestEnv) (domain.RequestCard, domain.RequestCard) {
	t.Helper()
	coordClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || coordClaim == nil || coordClaim.Participant != domain.Coordinator {
		t.Fatalf("claim coordinator: %+v err=%v", coordClaim, err)
	}
	if _, err := env.workspaces.Prepare(t.Context(), env.requestID, env.repo); err != nil {
		t.Fatal(err)
	}
	if err := env.store.StartACPPrompt(t.Context(), coordClaim, "coord-sess", "coord-key"); err != nil {
		t.Fatal(err)
	}
	cred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, domain.Coordinator, coordClaim.Claim)
	cred.Daemon = &env.record
	grant := env.writeGrant("coord.grant", cred)

	resps, code, errOut := env.runMCPFrames(grant, []string{
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"_meta":{"progressToken":"p1"},"name":"artel_start","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_add_card","arguments":{"title":"card-one"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artel_add_card","arguments":{"title":"card-two"}}}`,
	})
	if code != 0 || errOut != "" || len(resps) != 6 {
		t.Fatalf("coord MCP failed: code=%d err=%q resps=%+v", code, errOut, resps)
	}
	if resps[0].Error == nil || resps[0].Error.Code != -32601 {
		t.Fatalf("server/discover should return -32601, got %+v", resps[0])
	}
	if !strings.Contains(mustJSON(t, resps[1].Result), `"protocolVersion":"2025-03-26"`) {
		t.Fatalf("initialize must echo supported protocolVersion 2025-03-26: %s", mustJSON(t, resps[1].Result))
	}
	if !strings.Contains(mustJSON(t, resps[2].Result), `"artel_close"`) ||
		!strings.Contains(mustJSON(t, resps[2].Result), `"artel_checks"`) ||
		!strings.Contains(mustJSON(t, resps[2].Result), `"artel_run_checks"`) ||
		strings.Contains(mustJSON(t, resps[2].Result), `"artel_waive`) {
		t.Fatalf("coordinator tools/list must include artel_close/artel_checks/artel_run_checks and never artel_waive*: %s", mustJSON(t, resps[2].Result))
	}
	c1 := extractMCPToolCard(t, resps[4].Result)
	c2 := extractMCPToolCard(t, resps[5].Result)
	assertStaleSavePlanConflictAndErrorStats(t, env, coordClaim.Claim, grant, c1.ID)
	if err := env.store.FinishACP(t.Context(), coordClaim, ""); err != nil {
		t.Fatal(err)
	}
	return c1, c2
}

func assertStaleSavePlanConflictAndErrorStats(t *testing.T, env *mcpTestEnv, claim, grant, cardID string) {
	t.Helper()
	env.tracker.Begin(claim)
	okResps, okCode, _ := env.runMCPFrames(grant, []string{
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
	})
	if okCode != 0 || len(okResps) != 1 || strings.Contains(mustJSON(t, okResps[0].Result), `"isError":true`) {
		t.Fatalf("artel_show call failed: code=%d resps=%+v", okCode, okResps)
	}
	conflictResps, code, _ := env.runMCPFrames(grant, []string{
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"artel_save_plan","arguments":{"expected_version":1,"text":"stale v1 before v0","card_ids":["` + cardID + `"]}}}`,
	})
	if code != 0 || len(conflictResps) != 1 {
		t.Fatalf("stale save_plan call failed: code=%d resps=%+v", code, conflictResps)
	}
	assertMCPPlanZeroConflict(t, conflictResps[0].Result)
	if stats, tracked := env.tracker.ConsumeStats(claim); !tracked || stats.Calls != 2 || stats.Errors != 1 {
		t.Fatalf("expected 1 OK + 1 409 save_plan to record Calls=2 Errors=1, got stats=%+v tracked=%v", stats, tracked)
	}
}

func assertMCPPlanZeroConflict(t *testing.T, res any) {
	t.Helper()
	var wrapped mcpToolCallResult
	if err := json.Unmarshal([]byte(mustJSON(t, res)), &wrapped); err != nil || !wrapped.IsError || len(wrapped.Content) != 1 {
		t.Fatalf("expected MCP 409 error for stale save_plan, got %+v", res)
	}
	if !strings.Contains(wrapped.Content[0].Text, `"current_version":0`) || !strings.Contains(wrapped.Content[0].Text, `"code":"conflict"`) {
		t.Fatalf("MCP 409 must preserve explicit current_version:0, got %q", wrapped.Content[0].Text)
	}
}

func startDevMCPTurnWithCommit(t *testing.T, env *mcpTestEnv, cardID string) (*store.ACPAssignment, app.RequestCredential, string, string) {
	t.Helper()
	devClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || devClaim == nil || devClaim.Participant != cardID {
		t.Fatalf("claim developer: %+v err=%v", devClaim, err)
	}
	verified, err := env.workspaces.Prepare(t.Context(), env.requestID, env.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.StartACPPrompt(t.Context(), devClaim, "dev-sess", "dev-key"); err != nil {
		t.Fatal(err)
	}
	env.tracker.Begin(devClaim.Claim)
	devCred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, devClaim.Participant, devClaim.Claim)
	devCred.Daemon = &env.record
	devGrant := env.writeGrant("dev.grant", devCred)

	if err := os.WriteFile(filepath.Join(verified.Binding.WorktreePath, "feature.txt"), []byte("done via mcp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runMCPGit(t, verified.Binding.WorktreePath, "add", "feature.txt")
	runMCPGit(t, verified.Binding.WorktreePath, "commit", "-m", "implement card one")
	return devClaim, devCred, devGrant, runMCPGit(t, verified.Binding.WorktreePath, "rev-parse", "HEAD")
}

func assertDevMCPJourneyAndIsolation(t *testing.T, env *mcpTestEnv, devGrant, card1ID, card2ID, headSHA string) {
	t.Helper()
	resps, code, errOut := env.runMCPFrames(devGrant, []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_cards","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artel_move","arguments":{"card":"` + card1ID + `","state":"development","expected_version":1}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"coordinator","text":"implemented and verified"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artel_move","arguments":{"card":"` + card1ID + `","state":"review","expected_version":2,"revision":"` + headSHA + `"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"artel_card","arguments":{"card":"` + card2ID + `"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"artel_move","arguments":{"card":"` + card2ID + `","state":"development","expected_version":1}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"artel_close","arguments":{"revision":"` + headSHA + `","verification":"ok","summary":"nope"}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"artel_show","arguments":{"bogus":1}}}`,
	})
	if code != 0 || errOut != "" || len(resps) != 10 {
		t.Fatalf("dev MCP failed: code=%d err=%q len=%d", code, errOut, len(resps))
	}
	if strings.Contains(mustJSON(t, resps[0].Result), `"artel_close"`) ||
		strings.Contains(mustJSON(t, resps[0].Result), `"artel_run_checks"`) ||
		!strings.Contains(mustJSON(t, resps[0].Result), `"artel_checks"`) {
		t.Fatalf("developer tools/list must expose artel_checks and hide coordinator tools: %s", mustJSON(t, resps[0].Result))
	}
	for _, idx := range []int{1, 2, 3, 4, 5} {
		if strings.Contains(mustJSON(t, resps[idx].Result), `"isError":true`) {
			t.Fatalf("expected developer call #%d to succeed, got %s", idx+1, mustJSON(t, resps[idx].Result))
		}
	}
	for _, idx := range []int{6, 7, 8} {
		assertMCPToolError(t, resps[idx].Result, "forbidden", "")
	}
	assertMCPToolError(t, resps[9].Result, "invalid_request", "")
}

func assertMCPIntegerPagination(t *testing.T, env *mcpTestEnv, devGrant, card1ID, headSHA string) {
	t.Helper()
	p1Resps, code, errOut := env.runMCPFrames(devGrant, []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_transitions","arguments":{"card":"` + card1ID + `","limit":1}}}`,
	})
	if code != 0 || errOut != "" || len(p1Resps) != 1 {
		t.Fatalf("page 1 transitions failed: code=%d err=%q", code, errOut)
	}
	var wrap mcpToolCallResult
	if err := json.Unmarshal([]byte(mustJSON(t, p1Resps[0].Result)), &wrap); err != nil || wrap.IsError {
		t.Fatalf("page 1 error: %+v", p1Resps[0])
	}
	var page1 struct {
		Items     []json.RawMessage `json:"items"`
		NextAfter int64             `json:"next_after"`
	}
	if err := json.Unmarshal([]byte(wrap.Content[0].Text), &page1); err != nil || len(page1.Items) != 1 || page1.NextAfter <= 0 {
		t.Fatalf("unexpected page 1 body: %q err=%v", wrap.Content[0].Text, err)
	}
	p2Resps, code, _ := env.runMCPFrames(devGrant, []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_transitions","arguments":{"card":"` + card1ID + `","limit":1,"after":` + mustJSON(t, page1.NextAfter) + `}}}`,
	})
	if code != 0 || len(p2Resps) != 1 || strings.Contains(mustJSON(t, p2Resps[0].Result), `"isError":true`) || !strings.Contains(mustJSON(t, p2Resps[0].Result), headSHA) {
		t.Fatalf("page 2 with integer next_after cursor failed: %+v", p2Resps)
	}
}

func assertOpenMCPPipeRejectedAfterClaimRotation(t *testing.T, env *mcpTestEnv, devClaim *store.ACPAssignment, devCred app.RequestCredential, devGrant string) {
	t.Helper()
	if reached, tracked := env.tracker.Consume(devClaim.Claim); !tracked || !reached {
		t.Fatalf("expected claim activity tracker reached=true, got reached=%v tracked=%v", reached, tracked)
	}
	replayedKey := uuid.NewV4().String()
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inR.Close(); _ = inW.Close(); _ = outR.Close(); _ = outW.Close() })
	client, grant, err := newMCPClaimClient(env.endpoint, devGrant)
	if err != nil {
		t.Fatal(err)
	}
	defer closeResultClient(client)
	done := make(chan error, 1)
	go func() { done <- serveMCPStdio(inR, outW, client, grant) }()

	sendOne := func(frame string) string {
		if _, wErr := inW.WriteString(frame + "\n"); wErr != nil {
			t.Fatal(wErr)
		}
		return readPipeLineJSON(t, outR)
	}
	if raw := sendOne(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"coordinator","text":"live pipe msg","idempotency_key":"` + replayedKey + `"}}}`); strings.Contains(raw, `"isError":true`) {
		t.Fatalf("expected active claim1 write to succeed: %s", raw)
	}
	if err := env.store.FinishACP(t.Context(), devClaim, ""); err != nil {
		t.Fatal(err)
	}
	nextClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || nextClaim == nil {
		t.Fatalf("expected coordinator claim after developer handoff: %+v err=%v", nextClaim, err)
	}
	if err := env.store.StartACPPrompt(t.Context(), nextClaim, "coord-sess-2", "coord-key"); err != nil {
		t.Fatal(err)
	}
	for _, frame := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"coordinator","text":"stale write"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"coordinator","text":"live pipe msg","idempotency_key":"` + replayedKey + `"}}}`,
	} {
		var r mcpRPCResponse
		if err := json.Unmarshal([]byte(sendOne(frame)), &r); err != nil {
			t.Fatal(err)
		}
		assertMCPToolError(t, r.Result, "unauthorized", devCred.Token)
	}
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatalf("serveMCPStdio clean EOF exit error: %v", err)
	}
}

func readPipeLineJSON(t *testing.T, r *os.File) string {
	t.Helper()
	var buf []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if err != nil {
			t.Fatalf("read stdio MCP pipe: %v", err)
		}
		if n == 1 && b[0] == '\n' {
			return string(buf)
		}
		buf = append(buf, b[:n]...)
	}
}

func assertMCPCommittedOutcome(t *testing.T, env *mcpTestEnv, card1ID, headSHA string) {
	t.Helper()
	transRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "transitions", Actor: domain.RequestOwner, RequestID: env.requestID, CardID: card1ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	transJSON := mustJSON(t, transRaw)
	if !strings.Contains(transJSON, `"to":"development"`) || !strings.Contains(transJSON, `"to":"review"`) || !strings.Contains(transJSON, headSHA) {
		t.Fatalf("transitions missing expected stages/SHA: %s", transJSON)
	}
	chanRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: env.requestID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mustJSON(t, chanRaw), "implemented and verified") {
		t.Fatalf("channel missing coordinator message: %s", mustJSON(t, chanRaw))
	}
}

func TestArtelctlMCPAmbiguousPostReturnsIdempotencyKeyAndPreventsDuplicate(t *testing.T) {
	env := newMCPTestEnv(t)
	coordClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || coordClaim == nil {
		t.Fatalf("claim coordinator: %+v err=%v", coordClaim, err)
	}
	if _, err := env.workspaces.Prepare(t.Context(), env.requestID, env.repo); err != nil {
		t.Fatal(err)
	}
	if err := env.store.StartACPPrompt(t.Context(), coordClaim, "c-sess", "c-key"); err != nil {
		t.Fatal(err)
	}
	proxyRec := startTruncatingPostProxy(t, env)
	cred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, domain.Coordinator, coordClaim.Claim)
	cred.Daemon = &proxyRec
	grantFile := env.writeGrant("proxy-coord.grant", cred)

	errKey := runTruncatedMCPMessage(t, proxyRec.Endpoint, grantFile)
	// Prove the first POST actually committed durably BEFORE retrying.
	beforeRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: env.requestID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var beforeCh struct {
		Items []domain.ChannelMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(mustJSON(t, beforeRaw)), &beforeCh); err != nil || len(beforeCh.Items) != 1 || beforeCh.Items[0].Text != "dedup check" {
		t.Fatalf("expected first truncated POST to be durably committed before retry, got %s", mustJSON(t, beforeRaw))
	}
	committedID := beforeCh.Items[0].ID

	var in2, out2, err2 bytes.Buffer
	in2.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"dedup check","idempotency_key":"` + errKey + `"}}}` + "\n")
	if code := mcpCmd([]string{"--endpoint", proxyRec.Endpoint, "--agent-file", grantFile}, &in2, &out2, &err2); code != 0 || strings.Contains(out2.String(), `"isError":true`) || !strings.Contains(out2.String(), committedID) {
		t.Fatalf("idempotent retry must return original committed message ID %s: code=%d out=%s err=%s", committedID, code, out2.String(), err2.String())
	}
	chRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: env.requestID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(mustJSON(t, chRaw), "dedup check") != 1 {
		t.Fatalf("expected exactly 1 committed message after idempotent retry, got %s", mustJSON(t, chRaw))
	}
	assertMCPStrictArgumentsHelpAndReceiptValidation(t, env, grantFile, proxyRec.Endpoint)
}

func assertMCPStrictArgumentsHelpAndReceiptValidation(t *testing.T, env *mcpTestEnv, grantFile, endpoint string) {
	t.Helper()
	// --help must write usage to stdout and NOTHING to stderr.
	var hOut, hErr bytes.Buffer
	if code := mcpCmd([]string{"--help"}, strings.NewReader(""), &hOut, &hErr); code != 0 || !strings.Contains(hOut.String(), "Usage: artelctl mcp") || hErr.Len() != 0 {
		t.Fatalf("--help unexpected: code=%d out=%q err=%q", code, hOut.String(), hErr.String())
	}
	assertMCPRejectsMalformedFramesAndArgs(t, env, grantFile, endpoint)
	assertMCPBatchFrames(t, env, grantFile, endpoint)
	assertMCPReceiptValidation(t, env.requestID)
}

func assertMCPRejectsMalformedFramesAndArgs(t *testing.T, env *mcpTestEnv, grantFile, endpoint string) {
	t.Helper()
	// Explicit null/empty args, lone surrogates, and duplicate keys must be rejected BEFORE any HTTP POST.
	badToolFrames := []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write","idempotency_key":null}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write","idempotency_key":""}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","recipient":"coordinator","text":"must-not-write"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artel_add_card","arguments":{"title":"must-not-write","consultation":null}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_move","arguments":{"card":"` + uuid.NewV4().String() + `","state":"development","expected_version":1,"reason":null}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artel_transitions","arguments":{"card":"` + uuid.NewV4().String() + `","after":null}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write \ud800"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"artel_ask","arguments":{"question":"q","scope":"s","options":["ok","bad \ud800"],"recommendation":"ok"}}}`,
	}
	var in, out, errOut bytes.Buffer
	for _, f := range badToolFrames {
		in.WriteString(f + "\n")
	}
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &in, &out, &errOut); code != 0 {
		t.Fatalf("badToolFrames exit=%d err=%q", code, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(badToolFrames) {
		t.Fatalf("expected %d responses, got %d: %s", len(badToolFrames), len(lines), out.String())
	}
	for _, line := range lines {
		var r mcpRPCResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		assertMCPToolError(t, r.Result, "invalid_request", "")
	}

	// Malformed envelopes, duplicate/case-folded params/keys, invalid IDs, and invalid UTF-8 must return JSON-RPC errors without HTTP dispatch.
	var protoIn, protoOut, protoErr bytes.Buffer
	protoCases := []struct {
		raw      []byte
		wantCode int
	}{
		{[]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write"},"ARGUMENTS":{"recipient":"owner","text":"must-not-write"}}}`), -32602},
		{[]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","METHOD":"ping","params":{}}`), -32600},
		{[]byte(`{"jsonrpc":"2.0","id":null,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write"}}}`), -32600},
		{[]byte(`{"jsonrpc":"2.0","id":true,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write"}}}`), -32600},
		{[]byte(`{"jsonrpc":"2.0","id":[1],"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"must-not-write"}}}`), -32600},
		{[]byte("{\"jsonrpc\":\"2.0\",\"id\":6,\"method\":\"ping\",\"x\":\"\xff\"}"), -32700},
		{[]byte(`null`), -32600},
		{[]byte(`42`), -32600},
		{[]byte(`{bad`), -32700},
	}
	for _, pc := range protoCases {
		protoIn.Write(pc.raw)
		protoIn.WriteByte('\n')
	}
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &protoIn, &protoOut, &protoErr); code != 0 {
		t.Fatalf("protoCases exit=%d err=%q", code, protoErr.String())
	}
	protoLines := strings.Split(strings.TrimSpace(protoOut.String()), "\n")
	if len(protoLines) != len(protoCases) {
		t.Fatalf("expected %d proto responses, got %d: %s", len(protoCases), len(protoLines), protoOut.String())
	}
	for i, line := range protoLines {
		var r mcpRPCResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error == nil || r.Error.Code != protoCases[i].wantCode {
			t.Fatalf("proto case #%d expected JSON-RPC error %d, got %+v", i, protoCases[i].wantCode, r)
		}
	}

	chRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: env.requestID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mustJSON(t, chRaw), "must-not-write") {
		t.Fatalf("invalid arguments or malformed JSON-RPC frames must not create a message: %s", mustJSON(t, chRaw))
	}
}

func assertMCPBatchFrames(t *testing.T, env *mcpTestEnv, grantFile, endpoint string) {
	t.Helper()
	var in, out, errOut bytes.Buffer
	in.WriteString(`[{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"ping","params":{}}]` + "\n")
	in.WriteString(`[]` + "\n")
	in.WriteString(`[42,{"jsonrpc":"2.0","id":3,"method":"ping","params":{}}]` + "\n")
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &in, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("batch MCP failed: code=%d err=%q", code, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 batch output lines, got %d: %s", len(lines), out.String())
	}
	var batchResp []mcpRPCResponse
	if err := json.Unmarshal([]byte(lines[0]), &batchResp); err != nil || len(batchResp) != 2 || batchResp[0].Error != nil || batchResp[1].Error != nil {
		t.Fatalf("expected 2-item successful batch response array, got %q err=%v", lines[0], err)
	}
	var emptyResp mcpRPCResponse
	if err := json.Unmarshal([]byte(lines[1]), &emptyResp); err != nil || emptyResp.Error == nil || emptyResp.Error.Code != -32600 {
		t.Fatalf("expected -32600 for empty batch [], got %q err=%v", lines[1], err)
	}
	var mixedResp []mcpRPCResponse
	if err := json.Unmarshal([]byte(lines[2]), &mixedResp); err != nil || len(mixedResp) != 2 {
		t.Fatalf("expected 2-item mixed batch response, got %q err=%v", lines[2], err)
	}
	if mixedResp[0].Error == nil || mixedResp[0].Error.Code != -32600 || string(bytes.TrimSpace(mixedResp[0].ID)) != "null" || mixedResp[1].Error != nil {
		t.Fatalf("mixed batch scalar must return null-ID -32600 while valid ping succeeds: %+v", mixedResp)
	}
	assertMCPBatchLimits(t, env, grantFile, endpoint)
}

func assertMCPBatchLimits(t *testing.T, env *mcpTestEnv, grantFile, endpoint string) {
	t.Helper()
	origItems, origBytes := mcpMaxBatchItems, mcpMaxBatchResponseBytes
	t.Cleanup(func() {
		mcpMaxBatchItems = origItems
		mcpMaxBatchResponseBytes = origBytes
	})

	// Cardinality limit rejects the entire batch before dispatching any mutation.
	mcpMaxBatchItems = 2
	var capIn, capOut, capErr bytes.Buffer
	capIn.WriteString(`[{"jsonrpc":"2.0","id":1,"method":"ping","params":{}},{"jsonrpc":"2.0","id":2,"method":"ping","params":{}},{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"batch-cap-must-not-write"}}}]` + "\n")
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &capIn, &capOut, &capErr); code != 0 {
		t.Fatalf("batch cardinality check failed: code=%d err=%q", code, capErr.String())
	}
	var capResp mcpRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(capOut.Bytes()), &capResp); err != nil || capResp.Error == nil || capResp.Error.Code != -32600 {
		t.Fatalf("expected -32600 for batch exceeding cardinality cap, got %q", capOut.String())
	}

	// Aggregate response budget preserves earlier mutation receipts, drops oversized reads,
	// and refuses to execute mutations after the budget is exhausted.
	mcpMaxBatchItems = 10
	mcpMaxBatchResponseBytes = 600
	var budIn, budOut, budErr bytes.Buffer
	budIn.WriteString(`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"batch-before-budget"}}},{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}},{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"batch-after-budget-must-not-write"}}}]` + "\n")
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &budIn, &budOut, &budErr); code != 0 {
		t.Fatalf("batch budget check failed: code=%d err=%q", code, budErr.String())
	}
	var budResp []mcpRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(budOut.Bytes()), &budResp); err != nil || len(budResp) != 3 {
		t.Fatalf("expected 3-item budget batch response, got %q err=%v", budOut.String(), err)
	}
	if budResp[0].Error != nil || !strings.Contains(mustJSON(t, budResp[0].Result), "batch-before-budget") {
		t.Fatalf("earlier mutation receipt must be preserved verbatim: %+v", budResp[0])
	}
	if budResp[1].Error == nil || budResp[1].Error.Code != -32000 || budResp[2].Error == nil || budResp[2].Error.Code != -32000 {
		t.Fatalf("oversized read and subsequent mutation must return -32000: %+v", budResp)
	}
	chRaw, err := env.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: env.requestID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	chJSON := mustJSON(t, chRaw)
	if strings.Contains(chJSON, "batch-cap-must-not-write") || strings.Contains(chJSON, "batch-after-budget-must-not-write") {
		t.Fatalf("disallowed post-limit batch mutations must not commit: %s", chJSON)
	}
	if !strings.Contains(chJSON, "batch-before-budget") {
		t.Fatalf("pre-budget mutation should have committed: %s", chJSON)
	}
}

func assertMCPReceiptValidation(t *testing.T, expectedRequestID string) {
	t.Helper()
	foreignID := uuid.NewV4().String()
	itemID := uuid.NewV4().String()
	msgSpec, _ := lookupMCPTool("artel_message", domain.Coordinator)
	planSpec, _ := lookupMCPTool("artel_save_plan", domain.Coordinator)
	startSpec, _ := lookupMCPTool("artel_start", domain.Coordinator)
	closeSpec, _ := lookupMCPTool("artel_close", domain.Coordinator)

	if validMCPSuccessReceipt(msgSpec, expectedRequestID, []byte(`{"id":"not-a-uuid","request_id":"`+expectedRequestID+`"}`)) {
		t.Fatal("non-canonical mutation receipt ID must be rejected")
	}
	if validMCPSuccessReceipt(msgSpec, expectedRequestID, []byte(`{"id":"`+itemID+`","request_id":"`+foreignID+`"}`)) {
		t.Fatal("artel_message receipt with mismatched request_id must be rejected")
	}
	if !validMCPSuccessReceipt(msgSpec, expectedRequestID, []byte(`{"id":"`+itemID+`","request_id":"`+expectedRequestID+`"}`)) {
		t.Fatal("valid artel_message receipt should pass")
	}
	if validMCPSuccessReceipt(startSpec, expectedRequestID, []byte(`{"id":"`+foreignID+`"}`)) {
		t.Fatal("artel_start receipt with mismatched id must be rejected")
	}
	if validMCPSuccessReceipt(closeSpec, expectedRequestID, []byte(`{"id":"`+foreignID+`"}`)) {
		t.Fatal("artel_close receipt with mismatched id must be rejected")
	}
	if !validMCPSuccessReceipt(startSpec, expectedRequestID, []byte(`{"id":"`+expectedRequestID+`"}`)) ||
		!validMCPSuccessReceipt(closeSpec, expectedRequestID, []byte(`{"id":"`+expectedRequestID+`"}`)) {
		t.Fatal("valid artel_start/artel_close receipts should pass")
	}
	if validMCPSuccessReceipt(planSpec, expectedRequestID, []byte(`{"request_id":"`+foreignID+`","version":1}`)) {
		t.Fatal("save_plan receipt with foreign request_id must be rejected")
	}
	if !validMCPSuccessReceipt(planSpec, expectedRequestID, []byte(`{"request_id":"`+expectedRequestID+`","version":1}`)) {
		t.Fatal("valid save_plan receipt for expected request_id should pass")
	}
}

func startTruncatingPostProxy(t *testing.T, env *mcpTestEnv) local.DaemonRecord {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyRec, proxyTLS, err := local.NewDaemonTLS(ln.Addr().String(), env.instance)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	backend := api.Protect(env.ownerToken, ln.Addr().String(), api.New(t.Context(), env.store, api.WithRequestWorkspaces(env.workspaces)), proxyRec)
	firstPost := true
	proxySrv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/channel") && firstPost {
				firstPost = false
				backend.ServeHTTP(&discardingResponseWriter{header: make(http.Header)}, r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"id":`))
				return
			}
			backend.ServeHTTP(w, r)
		}),
	}
	go func() { _ = proxySrv.Serve(tls.NewListener(ln, proxyTLS)) }()
	t.Cleanup(func() { _ = proxySrv.Close() })
	return proxyRec
}

func runTruncatedMCPMessage(t *testing.T, endpoint, grantFile string) string {
	t.Helper()
	var in1, out1, err1 bytes.Buffer
	in1.WriteString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"artel_message","arguments":{"recipient":"owner","text":"dedup check"}}}` + "\n")
	if code := mcpCmd([]string{"--endpoint", endpoint, "--agent-file", grantFile}, &in1, &out1, &err1); code != 0 {
		t.Fatalf("first call exit=%d err=%q", code, err1.String())
	}
	var resp mcpRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out1.Bytes()), &resp); err != nil {
		t.Fatal(err)
	}
	var wrap mcpToolCallResult
	if err := json.Unmarshal([]byte(mustJSON(t, resp.Result)), &wrap); err != nil || !wrap.IsError {
		t.Fatalf("expected isError outcome_unknown on truncated POST response, got %+v", resp)
	}
	var errPayload struct {
		Code           string `json:"code"`
		Message        string `json:"message"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if err := json.Unmarshal([]byte(wrap.Content[0].Text), &errPayload); err != nil || errPayload.Code != "outcome_unknown" || !validCanonicalID(errPayload.IdempotencyKey) {
		t.Fatalf("expected outcome_unknown with canonical idempotency_key, got %q", wrap.Content[0].Text)
	}
	if strings.Contains(errPayload.Message, "--request-id") {
		t.Fatalf("MCP diagnostic must refer to idempotency_key, not --request-id: %q", errPayload.Message)
	}
	return errPayload.IdempotencyKey
}

type discardingResponseWriter struct {
	header http.Header
	status int
}

func (d *discardingResponseWriter) Header() http.Header         { return d.header }
func (d *discardingResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardingResponseWriter) WriteHeader(code int)        { d.status = code }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertMCPToolError(t *testing.T, res any, wantCode, forbidSecret string) {
	t.Helper()
	var wrapped mcpToolCallResult
	if err := json.Unmarshal([]byte(mustJSON(t, res)), &wrapped); err != nil || !wrapped.IsError || len(wrapped.Content) != 1 {
		t.Fatalf("expected MCP tool error (%s), got %+v err=%v", wantCode, res, err)
	}
	if forbidSecret != "" && strings.Contains(wrapped.Content[0].Text, forbidSecret) {
		t.Fatalf("MCP tool error leaked secret: %q", wrapped.Content[0].Text)
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(wrapped.Content[0].Text), &payload); err != nil || payload.Code != wantCode {
		t.Fatalf("expected error code %q, got %q (err=%v)", wantCode, wrapped.Content[0].Text, err)
	}
}

func extractMCPToolCard(t *testing.T, res any) domain.RequestCard {
	t.Helper()
	var wrapped mcpToolCallResult
	if err := json.Unmarshal([]byte(mustJSON(t, res)), &wrapped); err != nil || wrapped.IsError || len(wrapped.Content) != 1 {
		t.Fatalf("unexpected tool result: %+v err=%v", res, err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(wrapped.Content[0].Text), &card); err != nil || card.ID == "" {
		t.Fatalf("failed to decode card from %q: %v", wrapped.Content[0].Text, err)
	}
	return card
}

func TestArtelctlMCPStatusFileRecordsSafeCounters(t *testing.T) {
	env := newMCPTestEnv(t)
	coordClaim, err := env.store.ClaimACP(t.Context(), env.projectID)
	if err != nil || coordClaim == nil {
		t.Fatalf("claim coordinator: %+v err=%v", coordClaim, err)
	}
	if _, err := env.workspaces.Prepare(t.Context(), env.requestID, env.repo); err != nil {
		t.Fatal(err)
	}
	if err := env.store.StartACPPrompt(t.Context(), coordClaim, "status-sess", "status-key"); err != nil {
		t.Fatal(err)
	}
	cred := app.NewClaimCredential(env.ownerToken, env.instance, env.requestID, domain.Coordinator, coordClaim.Claim)
	cred.Daemon = &env.record
	grant := env.writeGrant("status-coord.grant", cred)

	assertMCPStatusFileSafetyGuards(t, env, grant)

	statusFile := filepath.Join(env.grantDir, "mcp-status.json")
	frames := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
	}
	var in, out, errOut bytes.Buffer
	for _, f := range frames {
		in.WriteString(f + "\n")
	}
	if code := mcpCmd([]string{"--endpoint", env.endpoint, "--agent-file", grant, "--status-file", statusFile}, &in, &out, &errOut); code != 0 || errOut.Len() != 0 {
		t.Fatalf("mcpCmd with --status-file failed: code=%d err=%q", code, errOut.String())
	}
	info, err := os.Stat(statusFile)
	if err != nil {
		t.Fatalf("stat status file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on status file, got %o", info.Mode().Perm())
	}
	raw, err := local.ReadPrivateFile(statusFile)
	if err != nil {
		t.Fatalf("read status file: %v", err)
	}
	text := string(raw)
	for _, forbidden := range []string{env.ownerToken, cred.Token, env.requestID, "MCP sandbox test request"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("status file must not leak sensitive data %q: %s", forbidden, text)
		}
	}
	var st mcpBridgeStatus
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("decode status file: %v (%s)", err, text)
	}
	if !st.Started || !st.Initialized || !st.ToolsListed || st.ToolCalls != 1 {
		t.Fatalf("unexpected MCP bridge status counters: %+v", st)
	}
	assertReplacementBridgeUpdatesStatusFile(t, env, grant, statusFile)
}

func assertReplacementBridgeUpdatesStatusFile(t *testing.T, env *mcpTestEnv, grant, statusFile string) {
	t.Helper()
	// A replacement MCP bridge within the same turn (e.g. session/load -> session/new fallback)
	// must be able to update the existing artel_mcp_status_v1 status file.
	var in2, out2, errOut2 bytes.Buffer
	in2.WriteString(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}` + "\n")
	in2.WriteString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}` + "\n")
	in2.WriteString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}` + "\n")
	if code := mcpCmd([]string{"--endpoint", env.endpoint, "--agent-file", grant, "--status-file", statusFile}, &in2, &out2, &errOut2); code != 0 {
		t.Fatalf("replacement bridge mcpCmd failed: code=%d err=%q", code, errOut2.String())
	}
	raw2, err := local.ReadPrivateFile(statusFile)
	if err != nil {
		t.Fatalf("read replaced status file: %v", err)
	}
	var st2 mcpBridgeStatus
	if err := json.Unmarshal(raw2, &st2); err != nil || !st2.Started || !st2.Initialized || st2.ToolCalls != 2 {
		t.Fatalf("expected replacement bridge status ToolCalls=2, got %+v err=%v", st2, err)
	}
}

func assertMCPStatusFileSafetyGuards(t *testing.T, env *mcpTestEnv, grant string) {
	t.Helper()
	var relOut, relErr bytes.Buffer
	if code := mcpCmd([]string{"--endpoint", env.endpoint, "--agent-file", grant, "--status-file", "relative.json"}, strings.NewReader(""), &relOut, &relErr); code != 2 {
		t.Fatalf("expected exit 2 for relative --status-file, got code=%d err=%q", code, relErr.String())
	}
	var sameOut, sameErr bytes.Buffer
	if code := mcpCmd([]string{"--endpoint", env.endpoint, "--agent-file", grant, "--status-file", grant}, strings.NewReader(""), &sameOut, &sameErr); code != 2 {
		t.Fatalf("expected exit 2 when --status-file == --agent-file, got code=%d err=%q", code, sameErr.String())
	}
	existingPath := filepath.Join(env.grantDir, "existing-sentinel.json")
	if err := local.WritePrivateFile(existingPath, []byte("DO_NOT_CLOBBER"), false); err != nil {
		t.Fatal(err)
	}
	var exOut, exErr bytes.Buffer
	if code := mcpCmd([]string{"--endpoint", env.endpoint, "--agent-file", grant, "--status-file", existingPath}, strings.NewReader(""), &exOut, &exErr); code != 0 {
		t.Fatalf("mcpCmd with pre-existing status file exited %d err=%q", code, exErr.String())
	}
	if keepRaw, err := local.ReadPrivateFile(existingPath); err != nil || string(keepRaw) != "DO_NOT_CLOBBER" {
		t.Fatalf("pre-existing private file at --status-file was modified: %q err=%v", string(keepRaw), err)
	}
}
