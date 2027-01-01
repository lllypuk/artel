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
				ProfileSandboxed:  true,
				MCPAttached:       true,
				MCPStatusObserved: true,
				MCPStarted:        true,
				MCPInitialized:    true,
				ChannelState:      store.ACPChannelUnreachable,
			},
			wantSubstr: "adapter had the Artel stdio MCP bridge configured",
		},
		{
			name: "missing_mcp_status_does_not_mask_prompt_permission_denial",
			obs: store.ACPTurnFinish{
				ArtelTransport:           acp.ArtelTransportMCP,
				ProfileSandboxed:         true,
				MCPAttached:              true,
				MCPStatusObserved:        false,
				PermissionDenials:        1,
				PermissionPromptDenials:  1,
				PermissionDeniedNonArtel: 1,
				ChannelState:             store.ACPChannelUnreachable,
			},
			wantSubstr: "category=permission_denied_tool, stage=prompt, scope=unknown_or_non_artel_tool",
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
			name: "permission_denied_connect",
			obs: store.ACPTurnFinish{
				ArtelTransport:           acp.ArtelTransportMCP,
				PermissionDenials:        1,
				PermissionConnectDenials: 1,
				ChannelState:             store.ACPChannelUnreachable,
			},
			wantSubstr: "category=permission_denied_connect, stage=connect",
		},
		{
			name: "mcp_not_connected",
			obs: store.ACPTurnFinish{
				ArtelTransport:    acp.ArtelTransportMCP,
				ProfileSandboxed:  true,
				MCPAttached:       true,
				MCPStatusObserved: true,
				MCPStarted:        false,
				ChannelState:      store.ACPChannelUnreachable,
			},
			wantSubstr: "category=mcp_not_connected, stage=connect",
		},
		{
			name: "api_error_refused",
			obs: store.ACPTurnFinish{
				ArtelTransport: acp.ArtelTransportMCP,
				ChannelState:   store.ACPChannelReached,
				APICalls:       2,
				APIErrors:      1,
			},
			wantSubstr: "category=api_error, stage=prompt",
		},
		{
			name: "non_artel_permission_denial_after_successful_artel_card_is_not_mcp_unavailable",
			obs: store.ACPTurnFinish{
				ArtelTransport:           acp.ArtelTransportMCP,
				ChannelState:             store.ACPChannelReached,
				MCPAttached:              true,
				MCPStatusObserved:        true,
				MCPStarted:               true,
				MCPInitialized:           true,
				MCPToolCalls:             1,
				PermissionApprovals:      1,
				PermissionDenials:        1,
				PermissionDeniedNonArtel: 1,
				APICalls:                 1,
				APIErrors:                0,
			},
			wantSubstr: "category=permission_denied_tool, stage=prompt, scope=unknown_or_non_artel_tool, transport=mcp, approvals=1 denials=1 mcp_calls=1 api_calls=1 api_errors=0",
		},
		{
			name: "guardian_permission_wait_timeout_not_human_refusal",
			obs: store.ACPTurnFinish{
				ArtelTransport:            acp.ArtelTransportCLI,
				AdapterPermissionDenials:  1,
				AdapterPermissionTimeouts: 1,
				ChannelState:              store.ACPChannelUnreachable,
			},
			wantSubstr: "category=permission_denied_tool, stage=prompt, reason=permission_wait_timeout",
		},
		{
			name: "failed_tool_call_distinguished_as_channel_error",
			obs: store.ACPTurnFinish{
				ArtelTransport:    acp.ArtelTransportCLI,
				ToolCallsObserved: 1,
				FailedToolCalls:   1,
				ChannelState:      store.ACPChannelUnreachable,
			},
			wantSubstr: "category=channel_error, stage=prompt",
		},
		{
			name: "mcp_tool_call_without_api_call_distinguished_as_channel_error",
			obs: store.ACPTurnFinish{
				ArtelTransport:    acp.ArtelTransportMCP,
				MCPAttached:       true,
				MCPStatusObserved: true,
				MCPStarted:        true,
				MCPInitialized:    true,
				MCPToolCalls:      1,
				ChannelState:      store.ACPChannelUnreachable,
			},
			wantSubstr: "category=channel_error, stage=prompt",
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
			got := runStalledDiagnosticCase(t, tc.obs, tc.wantSubstr)
			if tc.name == "guardian_permission_wait_timeout_not_human_refusal" {
				if !strings.Contains(got, "not a human refusal") || !strings.Contains(got, "exact rejected command/tool unconfirmed") || strings.Contains(got, "category=no_api_call") {
					t.Fatalf("guardian permission timeout diagnostic must not attribute to human or no_api_call: %s", got)
				}
			}
			if tc.name == "failed_tool_call_distinguished_as_channel_error" || tc.name == "mcp_tool_call_without_api_call_distinguished_as_channel_error" {
				if strings.Contains(got, "category=no_api_call") || strings.Contains(got, "category=permission_denied_tool") {
					t.Fatalf("channel_error case must stay distinct from no_api_call/permission_denied_tool: %s", got)
				}
			}
			if tc.name == "non_artel_permission_denial_after_successful_artel_card_is_not_mcp_unavailable" {
				for _, bad := range []string{"mcp_not_connected", "no_api_call", "no authenticated Artel API call"} {
					if strings.Contains(got, bad) {
						t.Fatalf("counterexample must not misclassify as %q: %s", bad, got)
					}
				}
			}
		})
	}
}

func runStalledDiagnosticCase(t *testing.T, obs store.ACPTurnFinish, wantSubstr string) string {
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
		ProjectID: proj.ID, Goal: "Diagnostic test", ProtocolVersion: domain.RequestProtocolReviewFlow,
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
	return string(b)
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
	cfgAgy := configureTurnMCPBridge(&tAgy, agyDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil)
	if !cfgAgy.sandboxed || cfgAgy.transport != acp.ArtelTransportMCP {
		t.Fatalf("expected sandboxed MCP transport for sandboxed agy profile, got %+v", cfgAgy)
	}
	if tAgy.MCPServer == nil || tAgy.MCPServer.Name != "artel" || tAgy.MCPServer.Command != fx.artelctlBin ||
		len(tAgy.MCPServer.Args) != 7 || tAgy.MCPServer.Args[0] != "mcp" ||
		tAgy.MCPTargetAdapter != "agy" || !tAgy.MCPAllowUnknownAdapter || len(tAgy.MCPAllowedTools) == 0 {
		t.Fatalf("unexpected sandboxed Agy MCP configuration: %+v", tAgy)
	}
	assertConfigureTurnMCPDecouplingAndReadiness(t, fx, agyDev, plainDev, a)
	assertMCPPromptsUseMCPToolSchemaWithoutCLIFlags(t, fx, agyDev)
	var tPlain acp.Turn
	cfgPlain := configureTurnMCPBridge(&tPlain, plainDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil)
	if cfgPlain.sandboxed || cfgPlain.transport != acp.ArtelTransportCLI || tPlain.MCPServer != nil {
		t.Fatalf("non-sandboxed default profile must use CLI without MCP bridge: cfg=%+v turn=%+v", cfgPlain, tPlain)
	}
	assertVersionedSandboxedLauncherDeferredMCP(t, fx, agyDev, plainDev, a)
}

func assertVersionedSandboxedLauncherDeferredMCP(t *testing.T, fx sandboxReadinessFixture, agyDev, plainDev acp.Profile, a *store.ACPAssignment) {
	t.Helper()
	// Versioned/wrapped sandboxed launcher (e.g. /opt/agy-1.6.4 acp --sandbox) with omitted
	// artel_transport must resolve to default MCP (with MCPAllowUnknownAdapter=false so
	// initialize identifies agy dynamically) and pass readiness without changing profile version.
	versionedBin := filepath.Join(filepath.Dir(fx.agyBin), "agy-1.6.4")
	if err := os.WriteFile(versionedBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(versionedBin, 0o700); err != nil {
		t.Fatal(err)
	}
	versionedDev := agyDev
	versionedDev.Command = []string{versionedBin, "acp", "--sandbox"}
	versionedDev.ArtelTransport = ""
	var tVer acp.Turn
	cfgVer := configureTurnMCPBridge(&tVer, versionedDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil)
	if !cfgVer.sandboxed || cfgVer.transport != acp.ArtelTransportMCP || tVer.MCPServer == nil ||
		tVer.MCPTargetAdapter != "agy" || tVer.MCPAllowUnknownAdapter || tVer.MCPRequired {
		t.Fatalf("versioned sandboxed launcher must defer MCP decision to initialize without fail-closed preflight rejection: cfg=%+v turn=%+v", cfgVer, tVer)
	}
	cfgVerRead := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {Coordinator: plainDev, Developer: versionedDev},
		},
	}
	repVer, err := NewProjectReadiness(fx.store, fx.paths, fx.instance, true, cfgVerRead).Check(t.Context(), fx.projectID)
	if err != nil || !repVer.Ready || repVer.Checks.ACP.Developer.ArtelTransport != acp.ArtelTransportMCP || repVer.Checks.ACP.Developer.ArtelTransportCheck != "not_checked" {
		t.Fatalf("versioned sandboxed launcher should pass readiness with auto MCP not_checked, got %+v err=%v", repVer.Checks.ACP.Developer, err)
	}
}

func assertConfigureTurnMCPDecouplingAndReadiness(t *testing.T, fx sandboxReadinessFixture, agyDev, plainDev acp.Profile, a *store.ACPAssignment) {
	t.Helper()
	// Explicit artel_transport="mcp" works even WITHOUT --sandbox (decoupled from sandbox!).
	plainMCP := plainDev
	plainMCP.ArtelTransport = acp.ArtelTransportMCP
	var tExplicitMCP acp.Turn
	cfgExplicitMCP := configureTurnMCPBridge(&tExplicitMCP, plainMCP, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil)
	if cfgExplicitMCP.sandboxed || cfgExplicitMCP.transport != acp.ArtelTransportMCP ||
		tExplicitMCP.MCPServer == nil || tExplicitMCP.MCPTargetAdapter != "" || !tExplicitMCP.MCPAllowUnknownAdapter {
		t.Fatalf("explicit artel_transport=mcp without sandbox must attach MCP: cfg=%+v turn=%+v", cfgExplicitMCP, tExplicitMCP)
	}
	// Explicit artel_transport="cli" WITH --sandbox MUST NOT silently attach MCP AND must fail readiness!
	sandboxCLI := agyDev
	sandboxCLI.ArtelTransport = acp.ArtelTransportCLI
	var tSandboxCLI acp.Turn
	cfgSandboxCLI := configureTurnMCPBridge(&tSandboxCLI, sandboxCLI, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil)
	if !cfgSandboxCLI.sandboxed || cfgSandboxCLI.transport != acp.ArtelTransportCLI || tSandboxCLI.MCPServer != nil {
		t.Fatalf("explicit artel_transport=cli with sandbox must not attach MCP: cfg=%+v turn=%+v", cfgSandboxCLI, tSandboxCLI)
	}
	cfgBad := acp.Config{
		Artelctl: fx.artelctlBin,
		Projects: map[string]acp.Project{
			fx.projectID: {Coordinator: plainDev, Developer: sandboxCLI},
		},
	}
	repBad, err := NewProjectReadiness(fx.store, fx.paths, fx.instance, true, cfgBad).Check(t.Context(), fx.projectID)
	if err != nil || repBad.Ready || repBad.Checks.ACP.Developer.ArtelTransportCheck != "unavailable" {
		t.Fatalf("expected sandboxed CLI readiness failure with artel_transport_check=unavailable, got %+v err=%v", repBad.Checks.ACP.Developer, err)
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
		ProjectID: fx.projectID, Goal: "Worker-side MCP stall diagnostic test", ProtocolVersion: domain.RequestProtocolReviewFlow,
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
	simulateInitialized := false
	runACP = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		return fakeSandboxedMCPNoCallTurn(t, turn, simulateInitialized)
	}

	// Sub-case 1: adapter never launched artelctl mcp (no status file written, 0 API calls) -> mcp_not_connected.
	reason, obs, _, _, turnErr := workers.turn(t.Context(), fx.instance, snap, claim, agyProfile, repoInfo.CommonDir, nil, ws)
	if turnErr != nil || reason != "" {
		t.Fatalf("workers.turn unexpected error: reason=%q err=%v", reason, turnErr)
	}
	if !obs.ProfileSandboxed || !obs.MCPAttached || obs.MCPStatusObserved || obs.MCPStarted || obs.ChannelState != store.ACPChannelUnreachable {
		t.Fatalf("expected ProfileSandboxed=true MCPAttached=true MCPStatusObserved=false MCPStarted=false ChannelState=unreachable, got %+v", obs)
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim, "", obs); err != nil {
		t.Fatal(err)
	}
	assertChannelContains(t, fx.store, req.ID, "category=mcp_not_connected, stage=connect, transport=mcp, adapter=agy@1.6.4")

	// Sub-case 2: owner resumes, adapter starts & initializes MCP bridge but model makes 0 API calls -> no_api_call.
	simulateInitialized = true
	assertSandboxedMCPInitializedButNoAPICall(t, fx, workers, snap, agyProfile, repoInfo.CommonDir, ws, req.ID)
	assertInlineSandboxedCLIFailsWorkerPreflightBeforeRunACP(t, fx, workers, snap, agyProfile, repoInfo.CommonDir, ws)
}

func fakeSandboxedMCPNoCallTurn(t *testing.T, turn acp.Turn, writeStatus bool) (acp.TurnObservation, error) {
	t.Helper()
	if turn.MCPServer == nil || turn.MCPTargetAdapter != "agy" || !turn.MCPAllowUnknownAdapter {
		t.Errorf("expected worker to configure sandboxed Agy MCP server, got %+v", turn)
	}
	adapter, version, stop := "agy", "1.6.4", "end_turn"
	if err := turn.BeforePrompt("sess-mcp-stall", acp.SessionInfo{Adapter: &adapter, AdapterVersion: &version}); err != nil {
		return acp.TurnObservation{}, err
	}
	if writeStatus && turn.MCPServer != nil {
		for i := 0; i+1 < len(turn.MCPServer.Args); i++ {
			if turn.MCPServer.Args[i] == "--status-file" {
				if wErr := local.WritePrivateFile(turn.MCPServer.Args[i+1], []byte(`{"started":true,"initialized":true,"tools_listed":true,"tool_calls":0}`), true); wErr != nil {
					return acp.TurnObservation{}, wErr
				}
			}
		}
	}
	return acp.TurnObservation{
		Adapter:        &adapter,
		AdapterVersion: &version,
		PromptStarted:  true,
		PromptFinished: true,
		StopReason:     &stop,
		MCPAttached:    true,
	}, nil
}

func assertSandboxedMCPInitializedButNoAPICall(t *testing.T, fx sandboxReadinessFixture, workers *ACPWorkers, snap *ACPRuntimeSnapshot, agyProfile acp.Profile, commonDir string, ws *RequestWorkspaces, reqID string) {
	t.Helper()
	if _, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Recipient: domain.Coordinator, Text: "retry after fixing MCP bridge",
	}); err != nil {
		t.Fatal(err)
	}
	claim2, err := fx.store.ClaimACP(t.Context(), fx.projectID)
	if err != nil || claim2 == nil {
		t.Fatalf("claim2 coordinator: %+v err=%v", claim2, err)
	}
	reason2, obs2, _, _, turnErr2 := workers.turn(t.Context(), fx.instance, snap, claim2, agyProfile, commonDir, nil, ws)
	if turnErr2 != nil || reason2 != "" {
		t.Fatalf("workers.turn sub-case 2 unexpected error: reason=%q err=%v", reason2, turnErr2)
	}
	if !obs2.MCPStarted || !obs2.MCPInitialized || !obs2.MCPToolsListed || obs2.ChannelState != store.ACPChannelUnreachable {
		t.Fatalf("expected MCPStarted=true MCPInitialized=true MCPToolsListed=true ChannelState=unreachable, got %+v", obs2)
	}
	if err := fx.store.FinishACPWithObservation(t.Context(), claim2, "", obs2); err != nil {
		t.Fatal(err)
	}
	assertChannelContains(t, fx.store, reqID, "category=no_api_call, stage=prompt, transport=mcp, adapter=agy@1.6.4")
	assertChannelContains(t, fx.store, reqID, "adapter had the Artel stdio MCP bridge configured")
}

func assertInlineSandboxedCLIFailsWorkerPreflightBeforeRunACP(t *testing.T, fx sandboxReadinessFixture, workers *ACPWorkers, snap *ACPRuntimeSnapshot, agyProfile acp.Profile, commonDir string, ws *RequestWorkspaces) {
	t.Helper()
	sandboxCLI := agyProfile
	sandboxCLI.ArtelTransport = acp.ArtelTransportCLI
	called := false
	prev := runACP
	runACP = func(_ context.Context, _ acp.Turn) (acp.TurnObservation, error) {
		called = true
		return acp.TurnObservation{}, nil
	}
	defer func() { runACP = prev }()

	reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projectID, Goal: "Inline sandbox+cli preflight block test", ProtocolVersion: domain.RequestProtocolReviewFlow,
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
		t.Fatalf("claim inline sandbox+cli: %+v err=%v", claim, err)
	}
	reason, obs, _, _, turnErr := workers.turn(t.Context(), fx.instance, snap, claim, sandboxCLI, commonDir, nil, ws)
	if turnErr != nil || !strings.Contains(reason, "terminal sandbox (--sandbox) blocks host artelctl CLI") || obs.FailureKind != acp.FailurePreflight {
		t.Fatalf("expected inline sandbox+cli worker preflight block, got reason=%q obs=%+v err=%v", reason, obs, turnErr)
	}
	if called {
		t.Fatal("runACP must NEVER be invoked for sandboxed CLI profile")
	}
}

func assertChannelContains(t *testing.T, s *store.Store, reqID, want string) {
	t.Helper()
	chRaw, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "channel", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(chRaw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), want) {
		t.Fatalf("expected channel notice %q, got %s", want, b)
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
