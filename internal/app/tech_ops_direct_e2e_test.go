package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

type v44AppHarness struct {
	db        *store.Store
	rt        *ACPRuntime
	readiness *ProjectReadiness
	attachSvc *ProjectAttachmentService
	ws        *RequestWorkspaces
	paths     local.Paths
	dataDir   string
}

func setupV44AppHarness(t *testing.T, checkScript string, withCoord bool) v44AppHarness {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil { // #nosec G302 -- private test dir
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	toolsDir := filepath.Join(t.TempDir(), "tools")
	if err := os.MkdirAll(toolsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeExe := func(name, body string) string {
		p := filepath.Join(toolsDir, name)
		// #nosec G306 -- test executable fixture
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cliBin := writeExe("artelctl", "#!/bin/sh\nexit 0\n")
	devBin := writeExe("fake-dev", "#!/bin/sh\nexit 0\n")
	revBin := writeExe("fake-revmux", "#!/bin/sh\nexit 0\n")
	if checkScript == "" {
		checkScript = "#!/bin/sh\nexit 0\n"
	}
	chkBin := writeExe("fake-check", checkScript)

	devHome := filepath.Join(toolsDir, "dev-home")
	revHome := filepath.Join(toolsDir, "rev-home")
	revCfgDir := filepath.Join(toolsDir, "rev-cfg")
	for _, d := range []string{devHome, revHome, revCfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	profiles := map[string]acp.Profile{
		"dev": {Command: []string{devBin}, Home: devHome, Model: "gemini-test"},
	}
	if withCoord {
		profiles["coord"] = acp.Profile{Command: []string{devBin}, Home: devHome, Model: "gpt-test"}
	}
	baseCfg := acp.Config{
		Artelctl:           cliBin,
		TurnTimeoutSeconds: 30,
		Profiles:           profiles,
		ReviewProfiles: map[string]acp.ReviewConfig{
			"revmux-std": {
				Binary:         revBin,
				ConfigDir:      revCfgDir,
				Home:           revHome,
				TimeoutSeconds: 30,
				MaxRounds:      3,
				InitialProfile: "hybrid",
				ConfirmProfile: "hybrid-final",
				CodexSandbox:   "read-only",
			},
		},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"checks-std": {
				Default:        "unit",
				TimeoutSeconds: 30,
				Checks:         map[string]acp.DeliveryCheck{"unit": {Command: []string{chkBin}}},
			},
		},
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(t.TempDir(), "owner.token")}
	instance, err := db.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewACPRuntime(ctx, db, paths, instance, true, baseCfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := NewProjectReadinessWithRuntime(db, paths, instance, rt)
	return v44AppHarness{
		db:        db,
		rt:        rt,
		readiness: readiness,
		attachSvc: NewProjectAttachmentService(db, rt, readiness, paths, instance, nil),
		ws:        NewRequestWorkspacesWithRuntime(db, dataDir, rt),
		paths:     paths,
		dataDir:   dataDir,
	}
}

func mustAttachV44(t *testing.T, h v44AppHarness, req AttachProjectRequest) domain.ProjectAttachmentReceipt {
	t.Helper()
	res, err := h.attachSvc.Attach(t.Context(), uuid.NewV4().String(), http.MethodPost, "/v1/projects/attach", req)
	if err != nil || res.Status != http.StatusCreated {
		t.Fatalf("Attach(%s) failed: status=%d err=%v", req.Name, res.Status, err)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res.Body, &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func TestDirectOnlyProjectAttachReadinessAndExecution(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	revMode := domain.ReviewModeRevmux
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:           "Direct Only Repo",
		RootPath:       repoDir,
		ReviewMode:     &revMode,
		ExpectedHead:   headSHA,
		Developer:      AttachProfileSelection{Name: "dev"},
		Review:         &AttachProfileSelection{Name: "revmux-std"},
		DeliveryChecks: &AttachProfileSelection{Name: "checks-std"},
	})
	if receipt.Binding.HasCoordinator() {
		t.Fatalf("expected direct-only binding without coordinator, got %+v", receipt.Binding)
	}
	rep, err := h.readiness.Check(ctx, receipt.Project.ID)
	if err != nil || !rep.Ready || rep.Checks.ACP.Status != CheckPass || rep.Checks.ACP.Coordinator.Status != CheckNotRequired || rep.Checks.ACP.Coordinator.Required {
		t.Fatalf("expected direct-only project ready with Coordinator not_required, got %+v err=%v", rep, err)
	}
	if pf, err := h.readiness.Preflight(ctx, receipt.Project.ID, nil); err != nil || !pf.Ready {
		t.Fatalf("expected direct-only preflight ready, got %+v err=%v", pf, err)
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: receipt.Project.ID, Goal: "rejected coord", ExecutionMode: domain.ExecutionModeCoordinator,
	}); err == nil {
		t.Fatal("expected coordinator request on direct-only project to fail closed")
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: receipt.Project.ID, Goal: "accepted direct", ExecutionMode: domain.ExecutionModeDirect,
	}); err != nil {
		t.Fatalf("expected direct request on direct-only project to succeed, got %v", err)
	}
}

func startCoordCardForTechOpTest(t *testing.T, h v44AppHarness, projID, headSHA, goal string) (domain.Request, domain.RequestCard, *store.ClaimedProjectWork) {
	t.Helper()
	ctx := t.Context()
	reqRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{ProjectID: projID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow})
	if err != nil {
		t.Fatal(err)
	}
	req := decodeRequestResult(t, reqRes)
	startRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	started := decodeRequestResult(t, startRes)
	cardRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{Title: "implement solution"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &card)
	devWork := handoffCoordToDevCard(t, h.db, h.ws, projID, req.ID, card.ID, started.Workspace.Branch, headSHA)
	mvRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID, Claim: devWork.Assignment.Claim}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: card.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(mvRes.Body, &card)
	return started, card, devWork
}

func submitAndFinalizeCandidateV44(t *testing.T, h v44AppHarness, reqID, cardID, claim string, ver int64, wtPath, file, content, summary string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wtPath, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	subRes, err := h.db.SubmitCandidateCommitIntent(t.Context(), store.RequestTarget{Action: "submit-candidate", Actor: cardID, RequestID: reqID, CardID: cardID, Claim: claim}, uuid.NewV4().String(), ver, summary)
	if err != nil {
		t.Fatal(err)
	}
	var intent domain.CandidateCommitIntent
	_ = json.Unmarshal(subRes.Body, &intent)
	if _, err := h.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil); err != nil {
		t.Fatalf("FinalizeSubmittedCandidateCommit(%s): %v", summary, err)
	}
}

func mustClaimAndRunTechOpV44(t *testing.T, h v44AppHarness, projID, wantOpID string) {
	t.Helper()
	ctx := t.Context()
	work, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{})
	if err != nil || work == nil || work.TechOp == nil || (wantOpID != "" && work.TechOp.Op.ID != wantOpID) {
		t.Fatalf("expected tech op claim %s, got %+v err=%v", wantOpID, work, err)
	}
	snap := h.rt.Snapshot()
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	if err := workers.runTechOp(ctx, snap, snap.Resolved.Config.Projects[projID], work.TechOp, nil, h.ws); err != nil {
		t.Fatalf("runTechOp: %v", err)
	}
}

func TestCandidateCommit1CTo2AHandoffAndAutoReworkLoop(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "#!/bin/sh\ngrep -q '^OK$' solution.txt\n", true)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:           "TechOp 2A Repo",
		RootPath:       repoDir,
		ExpectedHead:   headSHA,
		Coordinator:    AttachProfileSelection{Name: "coord"},
		Developer:      AttachProfileSelection{Name: "dev"},
		DeliveryChecks: &AttachProfileSelection{Name: "checks-std"},
	})
	projID := receipt.Project.ID
	started, card, devWork := startCoordCardForTechOpTest(t, h, projID, headSHA, "1C to 2A auto rework")

	submitAndFinalizeCandidateV44(t, h, started.ID, card.ID, devWork.Assignment.Claim, card.Version, started.Workspace.Path, "solution.txt", "BROKEN\n", "broken v1")
	ops, err := h.db.ListRequestTechOps(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: started.ID})
	if err != nil || len(ops) != 1 || ops[0].Kind != domain.TechOpKindCandidateCheck || ops[0].CardVersion != card.Version+1 || ops[0].Status != domain.TechOpStatusQueued {
		t.Fatalf("unexpected 1C->2A auto-queued tech op: %+v want post-move version=%d err=%v", ops, card.Version+1, err)
	}

	mustClaimAndRunTechOpV44(t, h, projID, ops[0].ID)

	decisionsRaw, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "decisions", Actor: domain.RequestOwner, RequestID: started.ID}, store.RequestQuery{})
	if page, ok := decisionsRaw.(store.RequestPage); ok && len(page.Items) != 0 {
		t.Fatalf("expected 0 owner questions after candidate_check failure, got %d", len(page.Items))
	}
	devWork2, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{})
	if err != nil || devWork2 == nil || devWork2.Assignment == nil || devWork2.Assignment.Participant != card.ID {
		t.Fatalf("expected developer auto-rework claim, got %+v err=%v", devWork2, err)
	}
	cardRaw, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "card", Actor: card.ID, RequestID: started.ID, CardID: card.ID}, store.RequestQuery{})
	card = cardRaw.(domain.RequestCard)
	if card.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected rework_requested on card, got %+v", card)
	}
	curHead, branch := ops[0].Revision, started.Workspace.Branch
	if err := h.db.StartACPPromptWithMeta(ctx, devWork2.Assignment, "sess-dev-2", "prof-key", store.ACPTurnStart{VerifiedBranch: &branch, VerifiedHead: &curHead}); err != nil {
		t.Fatal(err)
	}
	submitAndFinalizeCandidateV44(t, h, started.ID, card.ID, devWork2.Assignment.Claim, card.Version, started.Workspace.Path, "solution.txt", "OK\n", "fixed v2")

	mustClaimAndRunTechOpV44(t, h, projID, "")
	opsAfter, err := h.db.ListRequestTechOps(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: started.ID})
	if err != nil || len(opsAfter) != 2 || opsAfter[0].Status != domain.TechOpStatusFailed || opsAfter[1].Status != domain.TechOpStatusPassed {
		t.Fatalf("expected [failed, passed] tech ops, got %+v err=%v", opsAfter, err)
	}
}

func makeDirectE2EACPStub(t *testing.T, h v44AppHarness, coordTurns, devTurns *atomic.Int32) func(context.Context, acp.Turn) (acp.TurnObservation, error) {
	return func(turnCtx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.Participant == domain.Coordinator {
			coordTurns.Add(1)
			t.Errorf("FORBIDDEN: direct mode launched coordinator ACP turn")
			return acp.TurnObservation{}, nil
		}
		if turn.BeforePrompt != nil {
			adp, ver := "pi", "1"
			if err := turn.BeforePrompt("dev-sess", acp.SessionInfo{Adapter: &adp, AdapterVersion: &ver}); err != nil {
				return acp.TurnObservation{}, err
			}
		}
		rawGrant, err := os.ReadFile(turn.CredentialFile)
		if err != nil {
			return acp.TurnObservation{}, err
		}
		var grant RequestCredential
		if err := json.Unmarshal(rawGrant, &grant); err != nil {
			return acp.TurnObservation{}, err
		}
		cardRaw, err := h.db.ReadRequest(turnCtx, store.RequestTarget{Action: "card", Actor: grant.Participant, RequestID: grant.RequestID, CardID: grant.Participant, Claim: grant.Claim}, store.RequestQuery{})
		if err != nil {
			return acp.TurnObservation{}, err
		}
		card := cardRaw.(domain.RequestCard)
		if err := runDirectE2EDevTurnStep(turnCtx, h, grant, card, turn.Workspace, devTurns.Add(1)); err != nil {
			return acp.TurnObservation{}, err
		}
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true}, nil
	}
}

func runDirectE2EDevTurnStep(ctx context.Context, h v44AppHarness, grant RequestCredential, card domain.RequestCard, workspace string, n int32) error {
	switch n {
	case 1:
		if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: grant.Participant, RequestID: grant.RequestID, CardID: grant.Participant, Claim: grant.Claim}, uuid.NewV4().String(), store.RequestInput{
			State: "development", ExpectedVersion: card.Version,
		}); err != nil {
			return err
		}
		_, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "ask", Actor: grant.Participant, RequestID: grant.RequestID, Claim: grant.Claim}, uuid.NewV4().String(), store.RequestInput{
			Question: "Include v2 header?", Scope: "feature", Options: []string{"yes", "no"}, Recommendation: "yes",
		})
		return err
	case 2:
		if err := os.WriteFile(filepath.Join(workspace, "app.txt"), []byte("v1\n"), 0o600); err != nil {
			return err
		}
		_, err := h.db.SubmitCandidateCommitIntent(ctx, store.RequestTarget{Action: "submit-candidate", Actor: grant.Participant, RequestID: grant.RequestID, CardID: grant.Participant, Claim: grant.Claim}, uuid.NewV4().String(), card.Version, "initial v1")
		return err
	case 3:
		if err := os.WriteFile(filepath.Join(workspace, "app.txt"), []byte("v2 fixed\n"), 0o600); err != nil {
			return err
		}
		_, err := h.db.SubmitCandidateCommitIntent(ctx, store.RequestTarget{Action: "submit-candidate", Actor: grant.Participant, RequestID: grant.RequestID, CardID: grant.Participant, Claim: grant.Claim}, uuid.NewV4().String(), card.Version, "fixed v2 after revmux")
		return err
	default:
		return nil
	}
}

func runWorkersUntil(t *testing.T, h v44AppHarness, until func() bool) {
	t.Helper()
	runCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workers := &ACPWorkers{
		Runtime:    h.rt,
		Database:   h.db,
		Paths:      h.paths,
		OwnerToken: strings.Repeat("f", 64),
		Endpoint:   "https://127.0.0.1:17331",
		Workspaces: h.ws,
	}
	doneCh := make(chan error, 1)
	go func() { doneCh <- workers.Run(runCtx) }()
	deadline := time.Now().Add(14 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-doneCh:
			t.Fatalf("workers.Run exited early: %v", err)
		default:
		}
		if until() {
			cancel()
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	cancel()
	if err := <-doneCh; err != nil && !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("workers.Run failed: %v", err)
	}
}

func TestDirectModeFullClosedLoopWithMandatoryRevmuxReworkAndRestart(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "#!/bin/sh\ntest -f app.txt\n", false)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	revMode := domain.ReviewModeRevmux
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:           "Direct E2E Repo",
		RootPath:       repoDir,
		ReviewMode:     &revMode,
		ExpectedHead:   headSHA,
		Developer:      AttachProfileSelection{Name: "dev"},
		Review:         &AttachProfileSelection{Name: "revmux-std"},
		DeliveryChecks: &AttachProfileSelection{Name: "checks-std"},
	})
	projID := receipt.Project.ID
	reqRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:     projID,
		Goal:          "build feature in direct mode",
		ExecutionMode: domain.ExecutionModeDirect,
		AcceptanceChecks: []domain.AcceptanceCheckSpec{{
			ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := decodeRequestResult(t, reqRes)

	var coordTurns, devTurns, revmuxCalls atomic.Int32
	prevRunACP, prevRunRevmux := runACP, runRevmux
	t.Cleanup(func() { runACP, runRevmux = prevRunACP, prevRunRevmux })
	runACP = makeDirectE2EACPStub(t, h, &coordTurns, &devTurns)
	runRevmux = func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		if revmuxCalls.Add(1) == 1 {
			return revmuxrun.RunResult{
				Outcome: revmuxrun.OutcomeFailed, ExitCode: 1, GatePassed: false, GatingCount: 1,
				Findings: []domain.RequestReviewFinding{{Severity: "major", File: "app.txt", Line: 1, Title: "Missing v2 fix", Body: "Update app.txt"}},
			}
		}
		return revmuxrun.RunResult{
			Outcome: revmuxrun.OutcomePassed, ExitCode: 0, GatePassed: true, GatingCount: 0,
			Sources:  &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
			Findings: []domain.RequestReviewFinding{},
		}
	}

	var askedDec domain.RequestDecision
	runWorkersUntil(t, h, func() bool {
		raw, err := h.db.ReadRequest(ctx, store.RequestTarget{Action: "decisions", Actor: domain.RequestOwner, RequestID: req.ID}, store.RequestQuery{})
		if err != nil {
			return false
		}
		if page := raw.(store.RequestPage); len(page.Items) == 1 {
			b, _ := json.Marshal(page.Items[0])
			_ = json.Unmarshal(b, &askedDec)
			return askedDec.ID != ""
		}
		return false
	})
	if askedDec.ID == "" {
		t.Fatal("expected developer turn 1 to ask 1 owner question")
	}

	// Simulate daemon restart while waiting for owner answer: question must not duplicate.
	if err := h.ws.RecoverCandidateCommits(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.db.RecoverTechOps(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.db.RecoverACP(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "answer", Actor: domain.RequestOwner, RequestID: req.ID, DecisionID: askedDec.ID}, uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
		t.Fatal(err)
	}

	var finalReq domain.Request
	runWorkersUntil(t, h, func() bool {
		raw, err := h.ws.ReadRequest(ctx, store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, store.RequestQuery{})
		if err != nil {
			return false
		}
		if r := raw.(domain.Request); r.State == "done" {
			finalReq = r
			return true
		}
		return false
	})
	assertDirectClosedLoopResults(t, h, projID, req.ID, finalReq, coordTurns.Load(), devTurns.Load(), revmuxCalls.Load())
}

func assertDirectClosedLoopResults(t *testing.T, h v44AppHarness, projID, reqID string, finalReq domain.Request, coordTurns, devTurns, revmuxCalls int32) {
	t.Helper()
	ctx := t.Context()
	if finalReq.State != "done" || finalReq.Result == nil {
		t.Fatalf("expected direct request done, got state=%q", finalReq.State)
	}
	if coordTurns != 0 || devTurns != 3 || revmuxCalls != 2 {
		t.Fatalf("unexpected turns: coord=%d (want 0) dev=%d (want 3) revmux=%d (want 2)", coordTurns, devTurns, revmuxCalls)
	}
	cardsRaw, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "cards", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	var cards []domain.RequestCard
	bCards, _ := json.Marshal(cardsRaw.(store.RequestPage).Items)
	_ = json.Unmarshal(bCards, &cards)
	if len(cards) != 1 || cards[0].State != "done" {
		t.Fatalf("expected 1 card in done state, got %+v", cards)
	}
	assertDirectCloseResultAndEvent(t, h, reqID, finalReq, cards[0].Revision)
	decFinal, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "decisions", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if len(decFinal.(store.RequestPage).Items) != 1 {
		t.Fatalf("expected exactly 1 total owner question, got %d", len(decFinal.(store.RequestPage).Items))
	}
	kb, err := h.db.KanbanTasks(ctx, store.KanbanTasksQuery{ProjectID: projID})
	if err != nil || len(kb.Tasks) != 1 || kb.Tasks[0].ExecutionMode != domain.ExecutionModeDirect || kb.Tasks[0].ResponsibleRole == domain.Coordinator {
		t.Fatalf("unexpected direct Kanban projection: %+v err=%v", kb.Tasks, err)
	}
}

func assertDirectCloseResultAndEvent(t *testing.T, h v44AppHarness, reqID string, finalReq domain.Request, wantRev string) {
	t.Helper()
	if finalReq.Result.Revision != wantRev {
		t.Fatalf("close result revision %q must match exact final card revision %q", finalReq.Result.Revision, wantRev)
	}
	if !strings.Contains(finalReq.Result.Verification, "candidate_check passed") ||
		!strings.Contains(finalReq.Result.Verification, "revmux review passed") ||
		!strings.Contains(finalReq.Result.Verification, "acceptance_checks passed") {
		t.Fatalf("expected factual verification report with all 3 gates, got %q", finalReq.Result.Verification)
	}
	if strings.Contains(finalReq.Result.Summary, "direct mode verified:") {
		t.Fatalf("close result summary must not contain swapped verification string, got %q", finalReq.Result.Summary)
	}
	evPage, err := h.db.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatalf("RequestEvents: %v", err)
	}
	var completedEvs []domain.RequestEvent
	for _, ev := range evPage.Events {
		if ev.Kind == domain.RequestEventRequestCompleted {
			completedEvs = append(completedEvs, ev)
		}
	}
	if len(completedEvs) != 1 || completedEvs[0].Revision != wantRev {
		t.Fatalf("expected exactly 1 request_completed event on exact final revision %q, got %+v", wantRev, completedEvs)
	}
}

func TestCandidateReviewPreSpawnFailureDoesNotConsumeRound(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "", true)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "PreSpawn Repo",
		RootPath:     repoDir,
		ExpectedHead: headSHA,
		Coordinator:  AttachProfileSelection{Name: "coord"},
		Developer:    AttachProfileSelection{Name: "dev"},
		Review:       &AttachProfileSelection{Name: "revmux-std"},
	})
	projID := receipt.Project.ID
	started, card, devWork := startCoordCardForTechOpTest(t, h, projID, headSHA, "prespawn budget")
	submitAndFinalizeCandidateV44(t, h, started.ID, card.ID, devWork.Assignment.Claim, card.Version, started.Workspace.Path, "x.txt", "ok\n", "commit x")
	cardRaw, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "card", Actor: card.ID, RequestID: started.ID, CardID: card.ID}, store.RequestQuery{})
	card = cardRaw.(domain.RequestCard)

	if _, err := h.db.CreateRequestTechOp(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: started.ID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: card.Version, Revision: card.Revision, Kind: domain.TechOpKindCandidateReview,
	}, store.TechOpPolicy{MaxReviewRounds: 2}); err != nil {
		t.Fatal(err)
	}
	claimed, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{ReviewMaxRounds: 2})
	if err != nil || claimed == nil || claimed.TechOp == nil {
		t.Fatalf("claim candidate_review: %+v err=%v", claimed, err)
	}
	prevRunRevmux := runRevmux
	t.Cleanup(func() { runRevmux = prevRunRevmux })
	runRevmux = func(_ context.Context, _ revmuxrun.Config, _ revmuxrun.RunInput) revmuxrun.RunResult {
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomeError, ExitCode: 1, Reason: "revmux config failed pre-spawn"}
	}

	snap := h.rt.Snapshot()
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	if err := workers.runTechOp(ctx, snap, snap.Resolved.Config.Projects[projID], claimed.TechOp, nil, h.ws); err != nil {
		t.Fatalf("runTechOp pre-spawn failure: %v", err)
	}
	ops, err := h.db.ListRequestTechOps(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: started.ID})
	if err != nil || len(ops) != 1 || ops[0].Status != domain.TechOpStatusUnavailable || ops[0].BudgetConsumed {
		t.Fatalf("pre-spawn revmuxrun failure MUST record unavailable with budget_consumed=false, got %+v err=%v", ops, err)
	}
}

func TestDirectSetupBackoffReleasesConcurrencyAdmission(t *testing.T) {
	states := []store.DirectRequestState{
		{
			Request:              domain.Request{ID: "req-1", State: "in_progress"},
			Cards:                []domain.RequestCard{{ID: "c1", State: "planned"}},
			HasSetupRetryBackoff: true,
		},
		{
			Request: domain.Request{ID: "req-2", State: "todo"},
		},
	}
	if got := countRunnableDirectRequests(states); got != 0 {
		t.Fatalf("expected setup-backoff-only direct request to release admission slot, got runnable=%d", got)
	}
	// Once backoff expires (HasSetupRetryBackoff=false), req-1 counts toward max_concurrent_requests.
	states[0].HasSetupRetryBackoff = false
	if got := countRunnableDirectRequests(states); got != 1 {
		t.Fatalf("expected ready in_progress direct request to count as runnable=1, got %d", got)
	}
}

func TestDirectReviewPauseReleasesConcurrencyAdmissionAndStartsNextTodo(t *testing.T) {
	// 1. Hard pause (mode=paused) and owner-waiting local_rework (card accepted) release
	//    the direct concurrency slot, while active developer rework keeps it occupied.
	reqPaused := store.DirectRequestState{
		Request:     domain.Request{ID: "r-paused", State: "in_progress"},
		Cards:       []domain.RequestCard{{ID: "c1", State: "review", ReviewStatus: domain.CardReviewStatusAccepted}},
		ReviewPause: &domain.RequestReviewPause{PauseID: "p1", Mode: domain.ReviewPauseModePaused},
	}
	if got := countRunnableDirectRequests([]store.DirectRequestState{reqPaused}); got != 0 {
		t.Fatalf("hard-paused direct request must not consume concurrency slot, got %d", got)
	}
	reqLocalIdle := store.DirectRequestState{
		Request:     domain.Request{ID: "r-local-idle", State: "in_progress"},
		Cards:       []domain.RequestCard{{ID: "c2", State: "review", ReviewStatus: domain.CardReviewStatusAccepted}},
		ReviewPause: &domain.RequestReviewPause{PauseID: "p2", Mode: domain.ReviewPauseModeLocalRework},
	}
	if got := countRunnableDirectRequests([]store.DirectRequestState{reqLocalIdle}); got != 0 {
		t.Fatalf("owner-waiting local_rework direct request must not consume concurrency slot, got %d", got)
	}
	reqLocalWorking := store.DirectRequestState{
		Request:     domain.Request{ID: "r-local-work", State: "in_progress"},
		Cards:       []domain.RequestCard{{ID: "c3", State: "review", ReviewStatus: domain.CardReviewStatusReworkRequested}},
		ReviewPause: &domain.RequestReviewPause{PauseID: "p3", Mode: domain.ReviewPauseModeLocalRework},
	}
	if got := countRunnableDirectRequests([]store.DirectRequestState{reqLocalWorking}); got != 1 {
		t.Fatalf("active developer rework under local_rework must count toward concurrency slot, got %d", got)
	}

	// 2. Real stepDirectProjectRequests at max_concurrent_requests=1 starts a queued todo
	//    direct request while request #1 is paused in local_rework (card accepted).
	assertDirectPauseStartsQueuedTodoAtMaxConcurrentOne(t)
}

func assertDirectPauseStartsQueuedTodoAtMaxConcurrentOne(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	modeRevmux := domain.ReviewModeRevmux
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "Direct Pause Admission",
		RootPath:     repoDir,
		ExpectedHead: headSHA,
		ReviewMode:   &modeRevmux,
		Developer:    AttachProfileSelection{Name: "dev"},
		Review:       &AttachProfileSelection{Name: "revmux-std"},
	})
	projID := receipt.Project.ID
	h.ws.SetReviewPolicies(map[string]store.ReviewPolicy{projID: {MaxRounds: 1}})

	createDirect := func(goal string) domain.Request {
		t.Helper()
		raw, err := h.db.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
			ProjectID: projID, Goal: goal, ExecutionMode: domain.ExecutionModeDirect,
		})
		if err != nil {
			t.Fatal(err)
		}
		var req domain.Request
		if err := json.Unmarshal(raw.Body, &req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	req1 := createDirect("Paused direct request 1")
	req2 := createDirect("Queued direct request 2")
	setupPausedDirectExhaustedRequest(t, h, projID, repoDir, req1.ID)

	snap := h.rt.Snapshot()
	projCfg := snap.Resolved.Config.Projects[projID]
	projCfg.MaxConcurrentRequests = 1
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	progressed, err := workers.stepDirectProjectRequests(ctx, snap, projID, projCfg, h.ws, map[string]time.Time{})
	if err != nil || !progressed {
		t.Fatalf("expected stepDirectProjectRequests to advance queued req2 while req1 is paused, progressed=%v err=%v", progressed, err)
	}
	show2, err := h.db.ReadRequest(ctx, store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req2.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if r2 := show2.(domain.Request); r2.State != "in_progress" {
		t.Fatalf("expected req2 to start (in_progress) despite req1 paused at max_concurrent=1, got %+v", r2)
	}
}

func setupPausedDirectExhaustedRequest(t *testing.T, h v44AppHarness, projID, repoDir, reqID string) {
	t.Helper()
	ctx := t.Context()
	ws1, err := h.ws.Prepare(ctx, reqID, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	card1, _, err := h.db.StartDirectRequest(ctx, reqID)
	if err != nil {
		t.Fatal(err)
	}
	card1 = mustSubmitDirectCandidateV44(t, h, projID, reqID, card1, ws1.Binding.WorktreePath, ws1.Binding.Branch, ws1.Binding.BaseRevision)
	if ok, err := h.db.DirectAcceptCard(ctx, reqID, card1.ID, card1.Version, card1.Revision, &ws1.Binding); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	card1.Version++
	policy := store.ReviewPolicy{MaxRounds: 1}
	rv1, ok, err := h.db.DirectStartFinalReview(ctx, reqID, card1.Revision, []domain.VerifiedCard{{CardID: card1.ID, Version: card1.Version, Revision: card1.Revision}}, policy, &ws1.Binding)
	if err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	claimedRev, err := h.db.ClaimReview(ctx, projID, 1)
	if err != nil || claimedRev == nil {
		t.Fatalf("ClaimReview: %+v %v", claimedRev, err)
	}
	exit1 := 1
	if _, err := h.db.FinishReview(ctx, claimedRev, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}
	bVal, err := h.db.ReadRequest(ctx, store.RequestTarget{Action: "review-budget", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{ReviewPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	b0 := bVal.(domain.RequestReviewBudget)
	if _, err := h.db.MutateRequestVerified(ctx, store.RequestTarget{Action: "review-pause", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv1.ID, ExpectedBlockEventID: b0.CurrentReviewBlockEventID, Reason: "waiting on owner",
	}, &store.RequestCommitGuard{ReviewPolicy: &policy}); err != nil {
		t.Fatalf("review-pause req1: %v", err)
	}
}

func TestDirectAcceptedCardRestoresUnresolvedTechOpWithoutClosing(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoDir, headSHA, _ := setupTwoCommitRepoForPinTest(t)
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "Direct Accepted TechOp",
		RootPath:     repoDir,
		ExpectedHead: headSHA,
		Developer:    AttachProfileSelection{Name: "dev"},
	})
	projID := receipt.Project.ID
	reqRaw, err := h.db.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "direct accepted unresolved review", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRaw.Body, &req)
	ws, err := h.ws.Prepare(ctx, req.ID, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	card, _, err := h.db.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	card = mustSubmitDirectCandidateV44(t, h, projID, req.ID, card, ws.Binding.WorktreePath, ws.Binding.Branch, ws.Binding.BaseRevision)
	if ok, err := h.db.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, card.Revision, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", ok, err)
	}
	acceptedVer := card.Version + 1

	// Owner queues candidate_check on the accepted card; it ends unavailable (e.g. profile missing after restart).
	mustRecordUnavailableCandidateCheckV44(t, h, projID, req.ID, card.ID, acceptedVer, card.Revision)
	mustRunOwnerDirectedReplyV44(t, h, projID, req.ID, card.ID)

	preStates, err := h.db.ListDirectRequests(ctx, projID)
	if err != nil || len(preStates) != 1 || preStates[0].HasBlocked || preStates[0].HasDirectedDeveloper {
		t.Fatalf("expected unblocked idle state after reply-only directed turn, got %+v err=%v", preStates, err)
	}

	// Orchestrator step with proj.DeliveryChecks==nil MUST restore the tech-op block and MUST NOT close!
	snap := h.rt.Snapshot()
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	progressed, err := workers.stepDirectProjectRequests(ctx, snap, projID, snap.Resolved.Config.Projects[projID], h.ws, nil)
	if err != nil || !progressed {
		t.Fatalf("expected direct step to restore unresolved tech-op block, progressed=%v err=%v", progressed, err)
	}
	states, err := h.db.ListDirectRequests(ctx, projID)
	if err != nil || len(states) != 1 || states[0].Request.State != "in_progress" || !states[0].HasBlocked {
		t.Fatalf("expected request to remain in_progress and blocked (not closed), got %+v err=%v", states, err)
	}
}

func mustSubmitDirectCandidateV44(t *testing.T, h v44AppHarness, projID, reqID string, card domain.RequestCard, wtPath, branch, headSHA string) domain.RequestCard {
	t.Helper()
	ctx := t.Context()
	claim, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || claim == nil || claim.Assignment == nil {
		t.Fatalf("claim developer: %+v err=%v", claim, err)
	}
	if err := h.db.StartACPPromptWithMeta(ctx, claim.Assignment, "sess-dev-1", "prof-key", store.ACPTurnStart{
		VerifiedBranch: &branch, VerifiedHead: &headSHA,
	}); err != nil {
		t.Fatal(err)
	}
	mvRes, err := h.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID, Claim: claim.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: card.Version})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(mvRes.Body, &card)
	if err := os.WriteFile(filepath.Join(wtPath, "ok.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subRes, err := h.db.SubmitCandidateCommitIntent(ctx, store.RequestTarget{Action: "submit-candidate", Actor: card.ID, RequestID: reqID, CardID: card.ID, Claim: claim.Assignment.Claim}, uuid.NewV4().String(), card.Version, "commit v1")
	if err != nil {
		t.Fatal(err)
	}
	var intent domain.CandidateCommitIntent
	_ = json.Unmarshal(subRes.Body, &intent)
	fin, err := h.ws.FinalizeSubmittedCandidateCommit(ctx, intent, store.ACPTurnFinish{}, nil)
	if err != nil || fin.TargetSHA == "" {
		t.Fatalf("FinalizeSubmittedCandidateCommit: status=%s failure=%q err=%v", fin.Status, fin.FailureReason, err)
	}
	cardRaw, _ := h.db.ReadRequest(ctx, store.RequestTarget{Action: "card", Actor: card.ID, RequestID: reqID, CardID: card.ID}, store.RequestQuery{})
	return cardRaw.(domain.RequestCard)
}

func mustRecordUnavailableCandidateCheckV44(t *testing.T, h v44AppHarness, projID, reqID, cardID string, version int64, revision string) {
	t.Helper()
	ctx := t.Context()
	opRes, err := h.db.CreateRequestTechOp(ctx, store.RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: cardID, ExpectedVersion: version, Revision: revision, Kind: domain.TechOpKindCandidateCheck,
	}, store.TechOpPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	var op domain.RequestTechOp
	_ = json.Unmarshal(opRes.Body, &op)
	claimedOp, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || claimedOp == nil || claimedOp.TechOp == nil {
		t.Fatalf("claim op: %+v err=%v", claimedOp, err)
	}
	if _, err := h.db.FinishTechOp(ctx, op.ID, claimedOp.TechOp.Op.Claim, store.TechOpFinish{
		Status: domain.TechOpStatusUnavailable, Summary: "verifier missing after restart",
	}); err != nil {
		t.Fatal(err)
	}
}

func mustRunOwnerDirectedReplyV44(t *testing.T, h v44AppHarness, projID, reqID, cardID string) {
	t.Helper()
	ctx := t.Context()
	if _, err := h.db.MutateRequest(ctx, store.RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{
		Recipient: cardID, Text: "status?",
	}); err != nil {
		t.Fatal(err)
	}
	replyClaim, err := h.db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || replyClaim == nil || replyClaim.Assignment == nil {
		t.Fatalf("claim directed reply: %+v err=%v", replyClaim, err)
	}
	if err := h.db.StartACPPrompt(ctx, replyClaim.Assignment, "sess-dev-2", "prof-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "message", Actor: cardID, RequestID: reqID, Claim: replyClaim.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: domain.RequestOwner, Text: "waiting for verifier fix"}); err != nil {
		t.Fatal(err)
	}
	if err := h.db.FinishACP(ctx, replyClaim.Assignment, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDirectTodoUsesPinnedQueuedWorkspaceAfterProjectRootMove(t *testing.T) {
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoX, headX, _ := setupTwoCommitRepoForPinTest(t)
	repoY, _, _ := setupTwoCommitRepoForPinTest(t)
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "Direct Root Move",
		RootPath:     repoX,
		ExpectedHead: headX,
		Developer:    AttachProfileSelection{Name: "dev"},
	})
	projID := receipt.Project.ID
	reqRaw, err := h.db.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "direct request pinned to repoX", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRaw.Body, &req)

	// Simulate PATCH moving project root from repoX to repoY while req sits in todo
	// with its acp_request_queue.workspace still pinned to repoX.
	if _, err := New(h.db).Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+projID, Command{
		Action: EditProject, ProjectID: projID, RootPath: &repoY, ExpectedVersion: receipt.Project.Version,
	}); err != nil {
		t.Fatalf("PATCH project root X->Y: %v", err)
	}
	snap := h.rt.Snapshot()
	snapCopy := *snap
	snapCopy.ProjectRoots = map[string]string{projID: repoY}
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	progressed, err := workers.stepDirectProjectRequests(ctx, &snapCopy, projID, snap.Resolved.Config.Projects[projID], h.ws, nil)
	if err != nil || !progressed {
		t.Fatalf("expected direct todo to prepare against pinned repoX after root move to repoY, progressed=%v err=%v", progressed, err)
	}
	ws, ok, err := h.db.RequestWorkspace(ctx, req.ID)
	if err != nil || !ok || ws.ProjectRoot != repoX {
		t.Fatalf("expected request workspace rooted at pinned repoX=%q, got ws=%+v ok=%v err=%v", repoX, ws, ok, err)
	}
}

// TestDirectExhaustedOwnerReworkUnchangedResubmitRemainsRecoverable verifies
// Round-9 revmux finding adversarial-1: in direct mode with max_rounds=1, if
// revision A fails review, owner invokes direct rework, and the developer
// mistakenly resubmits unchanged revision A, stepDirectReviewGate emits a
// review-limit block (acp/review_round_limit_reached) rather than a generic
// plain ACP block so review-budget still advertises owner rework and the owner
// can send the card back to rework again.
func setupDirectExhaustedFailedReviewFixture(t *testing.T) (v44AppHarness, string, domain.Request, domain.RequestCard, string) {
	t.Helper()
	ctx := t.Context()
	h := setupV44AppHarness(t, "", false)
	repoX, headX, _ := setupTwoCommitRepoForPinTest(t)
	revMode := domain.ReviewModeRevmux
	receipt := mustAttachV44(t, h, AttachProjectRequest{
		Name:         "Direct Unchanged Resubmit",
		RootPath:     repoX,
		ExpectedHead: headX,
		Developer:    AttachProfileSelection{Name: "dev"},
		Review:       &AttachProfileSelection{Name: "revmux-std"},
		ReviewMode:   &revMode,
	})
	projID := receipt.Project.ID
	policy1 := store.ReviewPolicy{MaxRounds: 1}
	h.ws = NewRequestWorkspaces(h.db, h.dataDir)
	h.ws.SetReviewPolicies(map[string]store.ReviewPolicy{projID: policy1})

	reqRaw, err := h.db.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projID, Goal: "direct exhausted unchanged resubmit recovery", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(reqRaw.Body, &req)
	reqWS, err := h.ws.Prepare(ctx, req.ID, repoX)
	if err != nil {
		t.Fatal(err)
	}
	card, ok, err := h.db.StartDirectRequest(ctx, req.ID)
	if err != nil || !ok {
		t.Fatalf("StartDirectRequest: ok=%v err=%v", ok, err)
	}
	mustMutateDirectMove := func(actor string, in store.RequestInput) {
		t.Helper()
		if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: actor, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), in); err != nil {
			t.Fatalf("move(%s): %v", actor, err)
		}
	}
	mustMutateDirectMove(card.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	if err := os.WriteFile(filepath.Join(reqWS.Binding.WorktreePath, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, reqWS.Binding.WorktreePath, "add", "a.txt")
	runAcceptanceTestGit(t, reqWS.Binding.WorktreePath, "commit", "-m", "commit A")
	shaA := strings.TrimSpace(runAcceptanceTestGit(t, reqWS.Binding.WorktreePath, "rev-parse", "HEAD"))
	mustMutateDirectMove(card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA})
	if ok, err := h.db.DirectAcceptCard(ctx, req.ID, card.ID, 3, shaA, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 1: ok=%v err=%v", ok, err)
	}
	if _, ok, err := h.db.DirectStartFinalReview(ctx, req.ID, shaA, []domain.VerifiedCard{{CardID: card.ID, Version: 4, Revision: shaA}}, policy1, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	claimed, err := h.db.ClaimReview(ctx, projID, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := h.db.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.db.DirectBlockRequest(ctx, req.ID, card.ID, 4, shaA, domain.RequestBlockSourceReview, "direct review failed at limit 1"); err != nil {
		t.Fatal(err)
	}
	return h, projID, req, card, shaA
}

func TestDirectExhaustedOwnerReworkUnchangedResubmitRemainsRecoverable(t *testing.T) {
	ctx := t.Context()
	h, projID, req, card, shaA := setupDirectExhaustedFailedReviewFixture(t)

	// Owner invokes direct rework -> developer resubmits the UNCHANGED failed shaA.
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix revmux finding",
	}); err != nil {
		t.Fatalf("owner rework 1: %v", err)
	}
	devClaim, err := h.db.ClaimACP(ctx, projID)
	if err != nil || devClaim == nil || devClaim.Participant != card.ID {
		t.Fatalf("ClaimACP dev: %+v %v", devClaim, err)
	}
	if err := h.db.StartACPPrompt(ctx, devClaim, "sess-unchanged", "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: shaA,
	}); err != nil {
		t.Fatalf("resubmit unchanged shaA: %v", err)
	}
	if err := h.db.FinishACP(ctx, devClaim, ""); err != nil {
		t.Fatal(err)
	}

	// Direct orchestrator accepts shaA (v7) and hits handleDirectUnchangedPriorReviewRevision at maxRounds=1.
	snap := h.rt.Snapshot()
	projCfg := snap.Resolved.Config.Projects[projID]
	projCfg.Review = &acp.ReviewConfig{MaxRounds: 1}
	workers := &ACPWorkers{Runtime: h.rt, Database: h.db, Paths: h.paths, Workspaces: h.ws}
	if progressed, err := workers.stepDirectProjectRequests(ctx, snap, projID, projCfg, h.ws, nil); err != nil || !progressed {
		t.Fatalf("step 1 (accept unchanged shaA): progressed=%v err=%v", progressed, err)
	}
	if progressed, err := workers.stepDirectProjectRequests(ctx, snap, projID, projCfg, h.ws, nil); err != nil || !progressed {
		t.Fatalf("step 2 (block unchanged shaA at review limit): progressed=%v err=%v", progressed, err)
	}

	// Resulting block MUST be review_round_limit_reached, review-budget MUST advertise owner rework (not review_continue),
	// and owner MUST be able to invoke rework again cleanly!
	assertDirectUnchangedExhaustedBlockRecoverable(t, h, req.ID, card.ID)
}

func assertDirectUnchangedExhaustedBlockRecoverable(t *testing.T, h v44AppHarness, reqID, cardID string) {
	t.Helper()
	ctx := t.Context()
	evPage, err := h.db.RequestEvents(ctx, store.RequestEventQuery{RequestID: reqID})
	if err != nil || len(evPage.Events) == 0 {
		t.Fatalf("RequestEvents: %+v %v", evPage, err)
	}
	lastEv := evPage.Events[len(evPage.Events)-1]
	if lastEv.Kind != domain.RequestEventWorkBlocked || lastEv.BlockSource != domain.RequestBlockSourceACP || lastEv.ReasonCode != domain.RequestBlockReasonReviewRoundLimit {
		t.Fatalf("expected acp/review_round_limit_reached block on unchanged exhausted resubmit, got %+v", lastEv)
	}
	rawBudget, err := h.ws.ReadRequest(ctx, store.RequestTarget{Action: "review-budget", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	budget := rawBudget.(domain.RequestReviewBudget)
	if !slices.Contains(budget.AvailableActions, "owner_rework_card_before_review_continue") ||
		slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") ||
		budget.CurrentReviewBlockEventID != lastEv.EventID {
		t.Fatalf("unexpected budget after unchanged exhausted resubmit: %+v", budget)
	}
	if _, err := h.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 7, Reason: "commit a new fix SHA",
	}); err != nil {
		t.Fatalf("owner rework 2 after unchanged resubmit must succeed: %v", err)
	}
}
