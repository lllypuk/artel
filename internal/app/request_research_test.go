package app_test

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
	"github.com/lllypuk/artel/internal/store"
)

func TestACPWorkersPlanApprovalMissingResearchProfileFailsClosed(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, _, _, _, w := setupACPWorker(t, "ok", cli)
	// Intentionally leave proj.Research == nil.

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:           p.ID,
		Goal:                "Plan approval without research profile must fail closed",
		ProtocolVersion:     domain.RequestProtocolReviewFlow,
		RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	acpEventually(t, func() bool {
		list, err := f.s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
		return err == nil && list.PlanApproval != nil && list.PlanApproval.Status == domain.PlanApprovalResearchBlocked
	})

	list, err := f.s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
	if err != nil {
		t.Fatal(err)
	}
	if list.PlanApproval.BlockReasonCode != "research_profile_missing" || len(list.Proposals) != 0 {
		t.Fatalf("expected research_profile_missing with 0 proposals, got %+v", list)
	}
	// Coordinator must NEVER have been executed without an approved proposal.
	met, err := f.s.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if met.Reliability.TotalTurns != 0 {
		t.Fatalf("expected 0 ACP turns when research profile is missing, got %d", met.Reliability.TotalTurns)
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func writeCoordPromptCaptureFixture(t *testing.T) (scriptPath, promptFile string) {
	t.Helper()
	promptFile = filepath.Join(t.TempDir(), "coord-prompt.txt")
	scriptPath = filepath.Join(t.TempDir(), "coord_prompt_capture.py")
	coordPy := `#!/usr/bin/python3
import json, os, sys
from pathlib import Path

prompt_out = Path(sys.argv[1])
model_value = "other"
level_value = "low"
session_id = "sess-coord-plan"

def send(data):
    print(json.dumps({"jsonrpc": "2.0", **data}), flush=True)

def opts():
    return [
        {"id": "model", "type": "select", "currentValue": model_value, "options": [{"value": "gpt-6.2-astra"}, {"value": "other"}]},
        {"id": "reasoning_effort", "type": "select", "currentValue": level_value, "options": [{"value": "low"}, {"value": "high"}]},
    ]

for raw in sys.stdin:
    raw = raw.strip()
    if not raw:
        continue
    call = json.loads(raw)
    m = call.get("method")
    if m == "initialize":
        send({"id": call["id"], "result": {"protocolVersion": 1, "agentInfo": {"name": "coord-capture", "version": "1.0"}}})
    elif m == "session/new":
        send({"id": call["id"], "result": {"sessionId": session_id, "configOptions": opts()}})
    elif m == "session/set_config_option":
        cid = call["params"]["configId"]
        val = call["params"]["value"]
        if cid == "model":
            model_value = val
        elif cid == "reasoning_effort":
            level_value = val
        send({"id": call["id"], "result": {"configOptions": opts()}})
    elif m == "session/prompt":
        parts = [p.get("text", "") for p in call["params"].get("prompt", []) if isinstance(p, dict)]
        tmp = prompt_out.with_suffix(".tmp")
        tmp.write_text("\n".join(parts), encoding="utf-8")
        os.replace(tmp, prompt_out)
        send({"id": call["id"], "result": {"stopReason": "end_turn"}})
`
	if err := os.WriteFile(scriptPath, []byte(coordPy), 0o600); err != nil {
		t.Fatal(err)
	}
	return scriptPath, promptFile
}

func waitForProposalVersion(t *testing.T, s *store.Store, reqID string, wantVersion int64) domain.RequestProposalList {
	t.Helper()
	acpEventually(t, func() bool {
		list, err := s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
		if err == nil && list.PlanApproval != nil && list.PlanApproval.Status == domain.PlanApprovalResearchBlocked {
			t.Fatalf("research unexpectedly blocked: %+v", list.PlanApproval)
		}
		return err == nil && list.PlanApproval != nil &&
			list.PlanApproval.Status == domain.PlanApprovalAwaitingApproval &&
			list.PlanApproval.CurrentProposalVersion == wantVersion
	})
	list, err := s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestACPWorkersPlanApprovalEndToEndWithNativeResearch(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, coord, dev, _, w := setupACPWorker(t, "ok", cli)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	researchScript, err := filepath.Abs("../acp/testdata/research_agent.py")
	if err != nil {
		t.Fatal(err)
	}
	coordScript, coordPromptFile := writeCoordPromptCaptureFixture(t)
	coord.Command = []string{python, coordScript, coordPromptFile}
	resHome := filepath.Join(t.TempDir(), "research-home")
	if err := os.Mkdir(resHome, 0o700); err != nil {
		t.Fatal(err)
	}
	resPolicy := filepath.Join(resHome, "policy.toml")
	if err := os.WriteFile(resPolicy, []byte("# fixture policy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.Config.Projects[p.ID] = acp.Project{
		Coordinator: coord,
		Developer:   dev,
		Research: &acp.ResearchConfig{
			Mode:           acp.ResearchNative,
			TrustedAdapter: true,
			Profile: &acp.Profile{
				Command: []string{python, researchScript, "ok"},
				Home:    resHome,
				Model:   "gpt-6.2-astra",
				Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
			},
			SandboxOption: &acp.Option{ID: "mode", Value: "native-safe"},
			PolicyFile:    resPolicy,
		},
	}

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:           p.ID,
		Goal:                "Build feature behind approved plan",
		ProtocolVersion:     domain.RequestProtocolReviewFlow,
		RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	// 1. Wait for v1 proposal; coordinator must not have run yet.
	_ = waitForProposalVersion(t, f.s, reqID, 1)
	if _, err := os.Stat(coordPromptFile); err == nil {
		t.Fatal("coordinator ran before owner approved plan proposal")
	}

	// 2. Owner requests revision -> wait for v2 proposal.
	if _, err := f.s.DecideRequestPlan(t.Context(), reqID, uuid.NewV4().String(), store.PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionRevise, Note: "Clarify edge cases",
	}); err != nil {
		t.Fatalf("revise v1 failed: %v", err)
	}
	listV2 := waitForProposalVersion(t, f.s, reqID, 2)
	assertValidNativeResearchV2(t, listV2, baseSHA)

	// 3. Owner approves v2 -> coordinator wakes with approved v2 proposal in prompt.
	if _, err := f.s.DecideRequestPlan(t.Context(), reqID, uuid.NewV4().String(), store.PlanDecisionInput{
		ExpectedVersion: 2, Decision: domain.PlanDecisionApprove, Note: "Approved for execution",
	}); err != nil {
		t.Fatalf("approve v2 failed: %v", err)
	}
	acpEventually(t, func() bool {
		_, statErr := os.Stat(coordPromptFile)
		return statErr == nil
	})
	// #nosec G304 -- coordPromptFile is created inside t.TempDir() by this test.
	promptBytes, err := os.ReadFile(coordPromptFile)
	if err != nil {
		t.Fatal(err)
	}
	promptText := string(promptBytes)
	if !strings.Contains(promptText, "Owner-approved plan proposal (version 2, researched at base "+baseSHA+")") ||
		!strings.Contains(promptText, listV2.Proposals[1].ProposalText) {
		t.Fatalf("coordinator prompt missing approved v2 proposal:\n%s", promptText)
	}
	assertCleanResearchResidue(t, w.Paths.DataDir, p.RootPath, baseSHA)
}

func assertValidNativeResearchV2(t *testing.T, listV2 domain.RequestProposalList, baseSHA string) {
	t.Helper()
	if len(listV2.Proposals) != 2 || listV2.Proposals[1].BaseRevision != baseSHA {
		t.Fatalf("unexpected v2 proposals: %+v", listV2)
	}
	var payload struct {
		Status            string `json:"status"`
		PromptHasReadonly bool   `json:"prompt_has_readonly"`
	}
	if err := json.Unmarshal([]byte(listV2.Proposals[1].ProposalText), &payload); err != nil || payload.Status != "ok" || !payload.PromptHasReadonly {
		t.Fatalf("unexpected v2 research output: %q err=%v", listV2.Proposals[1].ProposalText, err)
	}
}

func assertCleanResearchResidue(t *testing.T, dataDir, repoDir, baseSHA string) {
	t.Helper()
	researchWTDir := filepath.Join(dataDir+".worktrees", ".research")
	if entries, err := os.ReadDir(researchWTDir); err == nil && len(entries) != 0 {
		t.Fatalf("leftover research worktrees after run: %d", len(entries))
	}
	assertMainRepoUntouched(t, repoDir, baseSHA)
}

func TestACPWorkersPlanApprovalMissingPolicyFileBlocksBeforeLaunch(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, coord, dev, _, w := setupACPWorker(t, "ok", cli)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	// Marker script that would create a file if launched despite deleted policy file.
	launchMarker := filepath.Join(t.TempDir(), "should-not-launch")
	resScript := filepath.Join(t.TempDir(), "res_marker.py")
	if err := os.WriteFile(resScript, []byte("from pathlib import Path\nimport sys\nPath(sys.argv[1]).write_text('launched')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resHome := filepath.Join(t.TempDir(), "research-home")
	if err := os.Mkdir(resHome, 0o700); err != nil {
		t.Fatal(err)
	}
	// Policy file is declared inside private resHome, but missing on disk at dispatch time.
	resPolicy := filepath.Join(resHome, "deleted-policy.toml")
	w.Config.Projects[p.ID] = acp.Project{
		Coordinator: coord,
		Developer:   dev,
		Research: &acp.ResearchConfig{
			Mode:           acp.ResearchNative,
			TrustedAdapter: true,
			Profile: &acp.Profile{
				Command: []string{python, resScript, launchMarker},
				Home:    resHome,
				Model:   "gpt-6.2-astra",
			},
			SandboxOption: &acp.Option{ID: "mode", Value: "native-safe"},
			PolicyFile:    resPolicy,
		},
	}

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: p.ID, Goal: "Missing policy file must fail preflight", ProtocolVersion: domain.RequestProtocolReviewFlow, RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	acpEventually(t, func() bool {
		list, err := f.s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
		return err == nil && list.PlanApproval != nil && list.PlanApproval.Status == domain.PlanApprovalResearchBlocked
	})
	list, err := f.s.ListRequestProposals(t.Context(), store.RequestTarget{RequestID: reqID, Actor: domain.RequestOwner})
	if err != nil || list.PlanApproval.BlockReasonCode != "research_policy_invalid" || len(list.Proposals) != 0 {
		t.Fatalf("expected research_policy_invalid with 0 proposals, got %+v err=%v", list, err)
	}
	if _, err := os.Stat(launchMarker); err == nil {
		t.Fatal("research adapter launched despite missing policy file")
	}
	assertMainRepoUntouched(t, p.RootPath, baseSHA)
}

func TestACPWorkersPlanApprovalMCPTransportReceivesApprovedProposal(t *testing.T) {
	cli := buildFixtureCLI(t)
	f, p, baseSHA, coord, dev, _, w := setupACPWorker(t, "ok", cli)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	coordScript, coordPromptFile := writeCoordPromptCaptureFixture(t)
	coord.Command = []string{python, coordScript, coordPromptFile}
	coord.ArtelTransport = acp.ArtelTransportMCP
	w.Config.Projects[p.ID] = acp.Project{Coordinator: coord, Developer: dev}

	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: p.ID, Goal: "MCP coordinator receives approved proposal", ProtocolVersion: domain.RequestProtocolReviewFlow, RequirePlanApproval: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqID := decode[domain.Request](t, created).ID
	work, err := f.s.ClaimProjectWork(t.Context(), p.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || work == nil || work.RequestResearch == nil {
		t.Fatalf("expected research claim, got %+v err=%v", work, err)
	}
	if err := f.s.StartRequestResearchPrompt(t.Context(), work.RequestResearch.OperationID, work.RequestResearch.Claim, baseSHA, p.RootPath+"/.git", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CompleteRequestResearch(t.Context(), work.RequestResearch.OperationID, work.RequestResearch.Claim, baseSHA, p.RootPath+"/.git", "MCP-PROPOSAL-BODY-V1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.DecideRequestPlan(t.Context(), reqID, uuid.NewV4().String(), store.PlanDecisionInput{
		ExpectedVersion: 1, Decision: domain.PlanDecisionApprove,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	acpEventually(t, func() bool {
		_, statErr := os.Stat(coordPromptFile)
		return statErr == nil
	})
	// #nosec G304 -- coordPromptFile is created inside t.TempDir() by this test.
	promptBytes, err := os.ReadFile(coordPromptFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(promptBytes), "MCP-PROPOSAL-BODY-V1") || !strings.Contains(string(promptBytes), "artel_") {
		t.Fatalf("MCP coordinator prompt missing approved proposal or MCP instructions:\n%s", string(promptBytes))
	}
}

func TestResearchExecutorBeforeLaunchAdmissionLossPreventsLaunchAndCleansWorktree(t *testing.T) {
	f := newResearchFixture(t)
	launchMarker := filepath.Join(t.TempDir(), "should-not-launch")
	resScript := filepath.Join(t.TempDir(), "launch_marker.py")
	if err := os.WriteFile(resScript, []byte("from pathlib import Path\nimport sys\nPath(sys.argv[1]).write_text('launched')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	req := f.request("ok")
	req.Profile.Command = []string{f.pythonBin, resScript, launchMarker}
	wantErr := context.Canceled
	req.BeforeLaunch = func() error { return wantErr }
	if _, err := f.executor.Run(t.Context(), req); err == nil {
		t.Fatal("expected BeforeLaunch admission error")
	}
	if _, err := os.Stat(launchMarker); err == nil {
		t.Fatal("adapter launched despite BeforeLaunch admission rejection")
	}
	f.assertCleanResidualAndPreservedState()
}
