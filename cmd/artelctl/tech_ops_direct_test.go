package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
)

func assertMCPToolNamesForbidden(t *testing.T, participant, mode string, defs []mcpToolDef, forbidden []string) {
	t.Helper()
	var names []string
	for _, def := range defs {
		names = append(names, def.Name)
	}
	for _, name := range forbidden {
		if slices.Contains(names, name) {
			t.Fatalf("participant=%s mode=%s must not see %s", participant, mode, name)
		}
		if _, ok := lookupMCPToolWithMode(name, participant, mode); ok {
			t.Fatalf("participant=%s mode=%s must not invoke %s", participant, mode, name)
		}
	}
}

func TestMCPDirectDeveloperAskOwnerAllowlistBoundaries(t *testing.T) {
	cardID := "c1111111-1111-4111-8111-111111111111"

	// 1. Coordinator-mode developer sees neither artel_ask, artel_ask_owner, nor tech-op tools.
	coordDevTools := mcpToolDefsForGrant(app.RequestCredential{
		Participant:   cardID,
		ExecutionMode: domain.ExecutionModeCoordinator,
	})
	assertMCPToolNamesForbidden(t, cardID, domain.ExecutionModeCoordinator, coordDevTools, []string{
		"artel_ask", "artel_ask_owner", "artel_close", "artel_start", "artel_add_card",
		"artel_tech_ops", "artel_run_tech_op", "artel_retry_tech_op",
	})

	// 2. Direct-mode developer sees artel_ask_owner, NEVER coordinator privileges or tech-op triggers.
	directDevTools := mcpToolDefsForGrant(app.RequestCredential{
		Participant:   cardID,
		ExecutionMode: domain.ExecutionModeDirect,
	})
	assertMCPToolNamesForbidden(t, cardID, domain.ExecutionModeDirect, directDevTools, []string{
		"artel_ask", "artel_close", "artel_start", "artel_add_card", "artel_approve_card",
		"artel_request_review", "artel_run_checks", "artel_tech_ops", "artel_run_tech_op", "artel_retry_tech_op",
	})
	var names []string
	for _, def := range directDevTools {
		names = append(names, def.Name)
	}
	expectedAllowlist := acp.ArtelMCPToolsForParticipantWithMode(cardID, domain.ExecutionModeDirect)
	if !slices.Contains(names, "artel_ask_owner") || len(names) != len(expectedAllowlist) {
		t.Fatalf("direct-mode MCP catalog mismatch:\ncatalog=%v\nallowlist=%v", names, expectedAllowlist)
	}
	for _, want := range expectedAllowlist {
		if !slices.Contains(names, want) {
			t.Fatalf("missing expected direct-mode MCP tool %s in %v", want, names)
		}
	}

	// 3. Coordinator sees artel_ask and 2A tech-op tools, NOT artel_ask_owner.
	coordDefs := mcpToolDefsForGrant(app.RequestCredential{
		Participant:   domain.Coordinator,
		ExecutionMode: domain.ExecutionModeCoordinator,
	})
	assertMCPToolNamesForbidden(t, domain.Coordinator, domain.ExecutionModeCoordinator, coordDefs, []string{"artel_ask_owner"})
	var coordNames []string
	for _, def := range coordDefs {
		coordNames = append(coordNames, def.Name)
	}
	for _, want := range acp.ArtelMCPToolsForParticipantWithMode(domain.Coordinator, domain.ExecutionModeCoordinator) {
		if !slices.Contains(coordNames, want) {
			t.Fatalf("coordinator missing expected MCP tool %s in %v", want, coordNames)
		}
	}
}

func TestInitDirectOnlyOfflineApplyAndFlagConflict(t *testing.T) {
	// Reject conflicting --direct-only + --coordinator.
	var out, errOut bytes.Buffer
	rc := initCmd([]string{"--direct-only", "--coordinator", "pi", "--developer", "pi"}, &out, &errOut)
	if rc != 2 || !strings.Contains(errOut.String(), "--direct-only") {
		t.Fatalf("expected exit 2 conflict for --direct-only + --coordinator, got rc=%d stderr=%q", rc, errOut.String())
	}

	fx := newInitOfflineFixture(t, []string{"pi", "openma-pi-acp"})
	repo, _ := newTempGitRepo(t, t.TempDir(), "repo")
	out.Reset()
	errOut.Reset()
	rc = initCmd([]string{
		"--json", "--apply", "--direct-only",
		"--root", repo,
		"--data-dir", fx.dataDir,
		"--acp-config", fx.acpCfgPath,
		"--profiles-dir", fx.profiles,
		"--artelctl", fx.artelctl,
		"--arteld", fx.arteld,
		"--pi-bin", filepath.Join(fx.binDir, "pi"),
		"--pi-acp-bin", filepath.Join(fx.binDir, "openma-pi-acp"),
		"--developer", "pi",
		"--developer-model", "test-model",
	}, &out, &errOut)
	if rc != 0 {
		t.Fatalf("init --direct-only --apply failed rc=%d stdout=%s stderr=%s", rc, out.String(), errOut.String())
	}
	var report initReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode init report: %v\n%s", err, out.String())
	}
	if report.Status != "prepared" || report.Team.Mode != "direct_only" || report.Team.Coordinator.ProfileName != "" || report.Team.Developer.ProfileName == "" {
		t.Fatalf("unexpected direct-only init report: status=%q team=%+v", report.Status, report.Team)
	}
	loaded, err := acp.ReadConfig(fx.acpCfgPath)
	if err != nil {
		t.Fatalf("prepared direct-only ACP config must load cleanly: %v", err)
	}
	if len(loaded.Profiles) != 1 {
		t.Fatalf("expected single developer profile in direct-only ACP config, got %d (%v)", len(loaded.Profiles), loaded.Profiles)
	}

	// Verify --direct-only conflicts with an already-configured static inline coordinator (ref=nil, Configured=true).
	var blockers []initIssue
	checkLiveRepeatConflicts(initCLIOptions{directOnly: true}, &initEnvironment{}, &initCurrentProjectInfo{
		Configured: &app.ProjectConfiguredSummary{
			CoordinatorProfileConfigured: true,
			CoordinatorProfile:           nil,
		},
	}, &blockers)
	if len(blockers) == 0 || blockers[0].Code != "existing_binding_immutable" {
		t.Fatalf("expected existing_binding_immutable conflict for --direct-only on inline coordinator project, got %+v", blockers)
	}
}
