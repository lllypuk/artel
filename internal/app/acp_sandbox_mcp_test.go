package app

import (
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
			wantSubstr: "after a permission or tool approval was denied during the turn",
		},
		{
			name: "sandboxed_with_mcp_attached_unreachable",
			obs: store.ACPTurnFinish{
				ProfileSandboxed: true,
				MCPAttached:      true,
				ChannelState:     store.ACPChannelUnreachable,
			},
			wantSubstr: "sandboxed adapter had the Artel stdio MCP bridge attached",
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
	if _, err := local.InitToken(tokenFile); err != nil {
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
		cmd.Env = append(os.Environ(),
			"HOME="+t.TempDir(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
		)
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
		instance: instance, projectID: proj.ID,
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
		len(tAgy.MCPServer.Args) != 5 || tAgy.MCPServer.Args[0] != "mcp" || !strings.Contains(tAgy.MCPPrompt, "artel_move") {
		t.Fatalf("unexpected sandboxed Agy MCP configuration: %+v", tAgy)
	}
	nonAgySandbox := acp.Profile{Command: []string{fx.codexBin, "--sandbox"}, Home: fx.agentHome, Model: "m1"}
	var tNonAgy acp.Turn
	if !configureTurnMCPBridge(&tNonAgy, nonAgySandbox, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil) {
		t.Fatal("expected ProfileUsesSandbox=true for non-Agy --sandbox profile")
	}
	if tNonAgy.MCPRequireAdapter != "agy" {
		t.Fatalf("generic --sandbox profile must require negotiated adapter \"agy\", got %+v", tNonAgy)
	}
	// Verify coordinator MCP prompt uses artel_save_plan/card_ids/idempotency_key rather than CLI flags.
	coordAssign := &store.ACPAssignment{RequestID: uuid.NewV4().String(), Participant: domain.Coordinator, ProtocolVersion: domain.RequestProtocolReviewFlow}
	var tCoordAgy acp.Turn
	configureTurnMCPBridge(&tCoordAgy, agyDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", coordAssign, nil)
	if !strings.Contains(tCoordAgy.MCPPrompt, "artel_save_plan") || !strings.Contains(tCoordAgy.MCPPrompt, "card_ids") ||
		!strings.Contains(tCoordAgy.MCPPrompt, "idempotency_key") || strings.Contains(tCoordAgy.MCPPrompt, "save-plan --expected-version") {
		t.Fatalf("coordinator MCP prompt must use MCP save-plan guidance without CLI flags: %s", tCoordAgy.MCPPrompt)
	}
	var tPlain acp.Turn
	if configureTurnMCPBridge(&tPlain, plainDev, fx.artelctlBin, "https://127.0.0.1:7331", "/tmp/c.grant", a, nil) || tPlain.MCPServer != nil {
		t.Fatalf("non-sandboxed profile must not attach MCP bridge: %+v", tPlain)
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
