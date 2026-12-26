package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestStalledACPDiagnosticsDistinguishPermissionDenialAndUnreachableChannel(t *testing.T) {
	cases := []struct {
		name       string
		obs        store.ACPTurnFinish
		wantSubstr string
	}{
		{
			name: "permission_denied_with_unreachable_channel",
			obs: store.ACPTurnFinish{
				HandoffClearance:  store.HandoffClearanceDenied,
				PermissionDenials: 1,
				ChannelState:      store.ACPChannelUnreachable,
			},
			wantSubstr: "cancelled interactive permission request(s) and no authenticated Artel API call was observed by arteld",
		},
		{
			name: "approved_false_without_interactive_permission_request",
			obs: store.ACPTurnFinish{
				HandoffClearance:  store.HandoffClearanceDenied,
				PermissionDenials: 0,
				ChannelState:      store.ACPChannelReached,
			},
			wantSubstr: "after an adapter permission or tool approval denial was observed",
		},
		{
			name: "sandboxed_with_mcp_configured_unreachable",
			obs: store.ACPTurnFinish{
				ProfileSandboxed: true,
				MCPAttached:      true,
				ChannelState:     store.ACPChannelUnreachable,
			},
			wantSubstr: "sandboxed adapter had the Artel stdio MCP bridge configured",
		},
		{
			name: "sandboxed_without_mcp_unreachable",
			obs: store.ACPTurnFinish{
				ProfileSandboxed: true,
				MCPAttached:      false,
				ChannelState:     store.ACPChannelUnreachable,
			},
			wantSubstr: "ran with --sandbox without an Artel MCP bridge",
		},
		{
			name: "non_sandboxed_cli_or_channel_unreachable",
			obs: store.ACPTurnFinish{
				ChannelState: store.ACPChannelUnreachable,
			},
			wantSubstr: "artelctl CLI or loopback channel may be unavailable",
		},
		{
			name: "channel_reached_ordinary_no_handoff",
			obs: store.ACPTurnFinish{
				ChannelState: store.ACPChannelReached,
			},
			wantSubstr: "turn ended without a recorded handoff; inspect the card and channel before resuming",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runStalledDiagnosticCase(t, tc.obs, tc.wantSubstr)
		})
	}
}

func runStalledDiagnosticCase(t *testing.T, obs store.ACPTurnFinish, wantSubstr string) {
	t.Helper()
	base := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(base, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	projName := "diag"
	projRes, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := s.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Diagnostic test",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimACP(t.Context(), proj.ID)
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %+v err=%v", claim, err)
	}
	if err := s.StartACPPrompt(t.Context(), claim, "sess", "prof"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACPWithObservation(t.Context(), claim, "", obs); err != nil {
		t.Fatal(err)
	}
	chRaw, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: req.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(chRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), wantSubstr) {
		t.Fatalf("work_blocked channel diagnostic = %s, want substring %q", b, wantSubstr)
	}
}

type sandboxReadinessFixture struct {
	store       *store.Store
	paths       local.Paths
	ownerToken  string
	instance    string
	projectID   string
	artelctlBin string
	agyBin      string
	codexBin    string
	agentHome   string
}

func setupSandboxReadinessFixture(t *testing.T) sandboxReadinessFixture {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	binDir := filepath.Join(base, "bin")
	agentHome := filepath.Join(base, "agent-home")
	privateDir := filepath.Join(base, "private")
	repo := filepath.Join(base, "repo")
	for _, dir := range []string{dataDir, binDir, agentHome, privateDir, repo} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(privateDir, "owner.token")
	ownerTok, err := local.InitToken(tokenFile)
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
	runGit := func(args ...string) {
		fullArgs := append([]string{"-C", repo, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
		// #nosec G204 -- test git command on temporary directory with isolated config
		cmd := exec.CommandContext(t.Context(), "git", fullArgs...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + t.TempDir(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "f.txt")
	runGit("commit", "-m", "init")

	projName := "sandbox-ready"
	projRes, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	fakeBin := func(name string) string {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// #nosec G302 -- test fixture executable
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return sandboxReadinessFixture{
		store: s, paths: local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		ownerToken: ownerTok, instance: instance, projectID: proj.ID,
		artelctlBin: fakeBin("artelctl"), agyBin: fakeBin("agy"), codexBin: fakeBin("codex-acp"), agentHome: agentHome,
	}
}

func TestProjectReadinessDistinguishesHostChecksFromSandboxAccess(t *testing.T) {
	fx := setupSandboxReadinessFixture(t)
	cfgSandbox := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {
				Coordinator: acp.Profile{Command: []string{fx.codexBin}, Home: fx.agentHome, Model: "m1"},
				Developer:   acp.Profile{Command: acp.SandboxedAgyCommand(fx.agyBin), Home: fx.agentHome, Model: "gemini-4-neon", Options: acp.AgyAutoOptions()},
			},
		},
	}
	repSandbox, err := NewProjectReadiness(fx.store, fx.paths, fx.instance, true, cfgSandbox).Check(t.Context(), fx.projectID)
	if err != nil || !repSandbox.Ready {
		t.Fatalf("expected sandbox project ready on host, got %+v err=%v", repSandbox, err)
	}
	if !hasUnverified(repSandbox.Unverified, "sandbox_artel_access_not_checked") {
		t.Fatalf("expected sandbox_artel_access_not_checked in Unverified, got %+v", repSandbox.Unverified)
	}
	cfgPlain := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {
				Coordinator: acp.Profile{Command: []string{fx.codexBin}, Home: fx.agentHome, Model: "m1"},
				Developer:   acp.Profile{Command: []string{fx.codexBin}, Home: fx.agentHome, Model: "m1"},
			},
		},
	}
	repPlain, err := NewProjectReadiness(fx.store, fx.paths, fx.instance, true, cfgPlain).Check(t.Context(), fx.projectID)
	if err != nil || !repPlain.Ready {
		t.Fatalf("expected plain project ready on host, got %+v err=%v", repPlain, err)
	}
	if hasUnverified(repPlain.Unverified, "sandbox_artel_access_not_checked") {
		t.Fatalf("did not expect sandbox_artel_access_not_checked for non-sandboxed profiles, got %+v", repPlain.Unverified)
	}
	assertConfigureTurnMCPBridge(t, fx, cfgSandbox.Projects[fx.projectID].Developer, cfgPlain.Projects[fx.projectID].Developer)
}

func assertConfigureTurnMCPBridge(t *testing.T, fx sandboxReadinessFixture, agyDev, plainDev acp.Profile) {
	t.Helper()
	a := &store.ACPAssignment{RequestID: uuid.NewV4().String(), Participant: uuid.NewV4().String()}
	var tAgy acp.Turn
	if !configureTurnMCPBridge(&tAgy, agyDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil) {
		t.Fatal("expected ProfileUsesSandbox=true for sandboxed agy profile")
	}
	if tAgy.MCPServer == nil || tAgy.MCPServer.Name != "artel" || tAgy.MCPServer.Command != fx.artelctlBin ||
		len(tAgy.MCPServer.Args) != 5 || tAgy.MCPServer.Args[0] != "mcp" ||
		tAgy.MCPTargetAdapter != "agy" || !tAgy.MCPAllowUnknownAdapter {
		t.Fatalf("unexpected sandboxed Agy MCP configuration: %+v", tAgy)
	}
	nonAgySandbox := acp.Profile{Command: []string{fx.codexBin, "--sandbox"}, Home: fx.agentHome, Model: "m1"}
	var tNonAgy acp.Turn
	if !configureTurnMCPBridge(&tNonAgy, nonAgySandbox, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil) {
		t.Fatal("expected ProfileUsesSandbox=true for non-Agy --sandbox profile")
	}
	if tNonAgy.MCPTargetAdapter != "agy" || tNonAgy.MCPAllowUnknownAdapter {
		t.Fatalf("generic --sandbox profile must target adapter \"agy\" without unknown fallback, got %+v", tNonAgy)
	}
	assertMCPPromptsUseMCPToolSchemaWithoutCLIFlags(t, fx, agyDev)
	var tPlain acp.Turn
	if configureTurnMCPBridge(&tPlain, plainDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil) || tPlain.MCPServer != nil {
		t.Fatalf("non-sandboxed profile must not attach MCP bridge: %+v", tPlain)
	}
}

func assertMCPPromptsUseMCPToolSchemaWithoutCLIFlags(t *testing.T, fx sandboxReadinessFixture, agyProfile acp.Profile) {
	t.Helper()
	forbiddenCLIFlags := []string{
		"--card-version", "--expected-version", "--review-action", "--request-id",
		"--card ", "--state ", "--revision ", "--reason ", "--recipient ", "--summary",
	}
	reqID := uuid.NewV4().String()
	cardID := uuid.NewV4().String()
	cases := []struct {
		name     string
		assign   *store.ACPAssignment
		required []string
	}{
		{
			name:   "coordinator_review_flow",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: domain.Coordinator, ProtocolVersion: domain.RequestProtocolReviewFlow},
			required: []string{
				"artel_save_plan", "card_ids", "idempotency_key", "artel_move", "review_action",
				"artel_request_review", "artel_close", "card_versions",
				"wait for developer turn before close", "reverify_required",
				"already-failed unchanged revision", "retry_of", "round limits",
			},
		},
		{
			name:   "developer_review_flow",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: cardID, ProtocolVersion: domain.RequestProtocolReviewFlow},
			required: []string{
				"artel_card", "artel_move", "expected_version", "review_action",
				"artel_message", "idempotency_key", "reply via artel_message without redoing it",
			},
		},
		{
			name:   "coordinator_legacy",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: domain.Coordinator},
			required: []string{
				"artel_save_plan", "artel_move", "artel_request_review", "artel_close", "card_versions",
				"wait for developer turn before close", "already-failed unchanged revision", "retry_of", "round limits",
			},
		},
		{
			name:   "developer_legacy",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: cardID},
			required: []string{
				"artel_card", "artel_move", "expected_version", "artel_message",
				"reply via artel_message without redoing it",
			},
		},
	}
	for _, tc := range cases {
		var turn acp.Turn
		configureTurnMCPBridge(&turn, agyProfile, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", tc.assign, nil)
		for _, want := range tc.required {
			if !strings.Contains(turn.MCPPrompt, want) {
				t.Fatalf("%s MCP prompt missing %q:\n%s", tc.name, want, turn.MCPPrompt)
			}
		}
		for _, bad := range forbiddenCLIFlags {
			if strings.Contains(turn.MCPPrompt, bad) {
				t.Fatalf("%s MCP prompt leaked CLI flag %q:\n%s", tc.name, bad, turn.MCPPrompt)
			}
		}
	}
	assertMCPPlanningSkillPromptsUseMCPWithoutCLIFlags(t, fx, agyProfile, reqID, cardID)
}

func assertMCPPlanningSkillPromptsUseMCPWithoutCLIFlags(t *testing.T, fx sandboxReadinessFixture, agyProfile acp.Profile, reqID, cardID string) {
	t.Helper()
	forbidden := []string{"approve-card", "message --recipient", "--reason", "--recipient"}
	skillCases := []struct {
		name   string
		assign *store.ACPAssignment
		skill  *planningSkillTurn
		wants  []string
	}{
		{
			name:   "coord_trusted_file",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: domain.Coordinator, ProtocolVersion: domain.RequestProtocolReviewFlow},
			skill:  &planningSkillTurn{Name: "plan-check", Source: planningSkillSourceTrustedFile, OnMissing: acp.PlanningSkillMissingBlock, Content: "TRUSTED_SKILL_BODY"},
			wants:  []string{"artel_ask", "artel_approve_card reason", "artel_move", "TRUSTED_SKILL_BODY"},
		},
		{
			name:   "dev_session_block",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: cardID, ProtocolVersion: domain.RequestProtocolReviewFlow},
			skill:  &planningSkillTurn{Name: "plan-check", Source: planningSkillSourceSessionName, OnMissing: acp.PlanningSkillMissingBlock},
			wants:  []string{`artel_message (recipient="coordinator", text)`, "artel_ask, artel_approve_card, artel_move"},
		},
		{
			name:   "coord_missing_fallback",
			assign: &store.ACPAssignment{RequestID: reqID, Participant: domain.Coordinator},
			skill:  &planningSkillTurn{Name: "plan-check", Source: planningSkillSourceFileMissingFallback, OnMissing: acp.PlanningSkillMissingFallback},
			wants:  []string{"artel_approve_card reason"},
		},
	}
	for _, tc := range skillCases {
		var turn acp.Turn
		configureTurnMCPBridge(&turn, agyProfile, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", tc.assign, tc.skill)
		for _, want := range tc.wants {
			if !strings.Contains(turn.MCPPrompt, want) {
				t.Fatalf("MCP planning-skill %s missing %q:\n%s", tc.name, want, turn.MCPPrompt)
			}
		}
		for _, bad := range forbidden {
			if strings.Contains(turn.MCPPrompt, bad) {
				t.Fatalf("MCP planning-skill %s leaked CLI syntax %q:\n%s", tc.name, bad, turn.MCPPrompt)
			}
		}
	}
}

func TestACPWorkersTurnRecordsSandboxedMCPUnreachableChannelDiagnostic(t *testing.T) {
	fx := setupSandboxReadinessFixture(t)
	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Worker-side MCP stall diagnostic test",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %+v err=%v", claim, err)
	}
	agyProfile := acp.Profile{Command: acp.SandboxedAgyCommand(fx.agyBin), Home: fx.agentHome, Model: "gemini-4-neon", Options: acp.AgyAutoOptions()}
	cfg := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {Coordinator: agyProfile, Developer: agyProfile},
		},
	}
	tracker := NewACPClaimActivityTracker()
	ws := NewRequestWorkspaces(fx.store, fx.paths.DataDir)
	workers := &ACPWorkers{
		Config:        cfg,
		Database:      fx.store,
		Paths:         fx.paths,
		OwnerToken:    fx.ownerToken,
		Endpoint:      "https://127.0.0.1:7331",
		Workspaces:    ws,
		ClaimActivity: tracker,
	}
	if err := prepareGrantDirectory(workers.grantDirectory(fx.instance)); err != nil {
		t.Fatal(err)
	}
	inspectRepo, _ := currentRepoInspector()
	repoInfo, err := inspectRepo(t.Context(), claim.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	snap := &ACPRuntimeSnapshot{Resolved: acp.ResolvedConfig{Config: cfg}}

	origRunACP := runACP
	t.Cleanup(func() { runACP = origRunACP })
	runACP = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.MCPServer == nil || turn.MCPTargetAdapter != "agy" || !turn.MCPAllowUnknownAdapter {
			t.Errorf("expected worker to configure sandboxed Agy MCP server, got %+v", turn)
		}
		adapter, version, stop := "agy", "1.6.4", "end_turn"
		if err := turn.BeforePrompt("sess-mcp-stall", acp.SessionInfo{Adapter: &adapter, AdapterVersion: &version}); err != nil {
			return acp.TurnObservation{}, err
		}
		// Simulate adapter completing the turn without issuing any authenticated Artel HTTP/MCP call.
		return acp.TurnObservation{
			Adapter:        &adapter,
			AdapterVersion: &version,
			PromptStarted:  true,
			PromptFinished: true,
			StopReason:     &stop,
			MCPAttached:    true,
		}, nil
	}

	reason, obs, _, _, turnErr := workers.turn(t.Context(), fx.instance, snap, claim, agyProfile, repoInfo.CommonDir, nil, ws)
	if turnErr != nil || reason != "" {
		t.Fatalf("workers.turn unexpected error: reason=%q err=%v", reason, turnErr)
	}
	if !obs.ProfileSandboxed || !obs.MCPAttached || obs.ChannelState != store.ACPChannelUnreachable {
		t.Fatalf("expected ProfileSandboxed=true MCPAttached=true ChannelState=unreachable, got %+v", obs)
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim, "", obs); err != nil {
		t.Fatal(err)
	}
	chRaw, err := fx.store.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: req.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(chRaw)
	if err != nil {
		t.Fatal(err)
	}
	const want = "sandboxed adapter had the Artel stdio MCP bridge configured"
	if !strings.Contains(string(b), want) {
		t.Fatalf("expected worker-side work_blocked notice %q, got %s", want, b)
	}
}

func hasUnverified(items []UnverifiedItem, code string) bool {
	for _, it := range items {
		if it.Code == code {
			return true
		}
	}
	return false
}
