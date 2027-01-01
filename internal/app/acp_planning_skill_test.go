package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type planningSkillHarness struct {
	t          *testing.T
	store      *store.Store
	project    domain.Project
	baseSHA    string
	paths      local.Paths
	ownerToken string
	coordHome  string
	devHome    string
	artelctl   string
	adapter    string
	skillDir   string
}

func newPlanningSkillHarness(t *testing.T) *planningSkillHarness {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	binDir := filepath.Join(base, "bin")
	skillDir := filepath.Join(base, "private-skills")
	tokenDir := filepath.Join(base, "private-token")
	for _, dir := range []string{dataDir, repoDir, coordHome, devHome, binDir, skillDir, tokenDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctl := filepath.Join(binDir, "artelctl")
	adapter := filepath.Join(binDir, "adapter")
	for _, exe := range []string{artelctl, adapter} {
		// #nosec G306 -- Synthetic executable placeholder in private test temp dir.
		if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(tokenDir, "owner.token")
	ownerToken, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}

	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	runGitSkill(t, repoDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitSkill(t, repoDir, "add", "base.txt")
	runGitSkill(t, repoDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")
	baseSHA := runGitSkill(t, repoDir, "rev-parse", "HEAD")

	service := New(s)
	res, err := service.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action:   CreateProject,
		Name:     ptrStr("SkillPilot"),
		RootPath: ptrStr(repoDir),
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(res.Body, &proj); err != nil {
		t.Fatal(err)
	}

	return &planningSkillHarness{
		t:          t,
		store:      s,
		project:    proj,
		baseSHA:    baseSHA,
		paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		ownerToken: ownerToken,
		coordHome:  coordHome,
		devHome:    devHome,
		artelctl:   artelctl,
		adapter:    adapter,
		skillDir:   skillDir,
	}
}

func ptrStr(s string) *string { return &s }

func runGitSkill(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (h *planningSkillHarness) makeWorkers(coordSkill, devSkill *acp.PlanningSkill) ACPWorkers {
	h.t.Helper()
	cfg := acp.Config{
		Artelctl:           h.artelctl,
		TurnTimeoutSeconds: 30,
		Projects: map[string]acp.Project{
			h.project.ID: {
				Coordinator: acp.Profile{
					Command:       []string{h.adapter, "acp"},
					Home:          h.coordHome,
					Model:         "exact-coord-model",
					PlanningSkill: coordSkill,
				},
				Developer: acp.Profile{
					Command:       []string{h.adapter, "acp"},
					Home:          h.devHome,
					Model:         "exact-dev-model",
					PlanningSkill: devSkill,
				},
			},
		},
	}
	instance, err := h.store.RequestInstance(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	ws := NewRequestWorkspaces(h.store, h.paths.DataDir, WorkspaceForbiddenRoots(h.paths, instance, cfg)...)
	return ACPWorkers{
		Config:     cfg,
		Database:   h.store,
		Paths:      h.paths,
		OwnerToken: h.ownerToken,
		Endpoint:   "http://127.0.0.1:1",
		Workspaces: ws,
	}
}

func (h *planningSkillHarness) registerExtraProject(name string) domain.Project {
	h.t.Helper()
	repoDir := filepath.Join(h.t.TempDir(), "extra-repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	runGitSkill(h.t, repoDir, "init", "-q")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		h.t.Fatal(err)
	}
	runGitSkill(h.t, repoDir, "add", "base.txt")
	runGitSkill(h.t, repoDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "base")

	service := New(h.store)
	res, err := service.Execute(h.t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action:   CreateProject,
		Name:     ptrStr(name),
		RootPath: ptrStr(repoDir),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(res.Body, &proj); err != nil {
		h.t.Fatal(err)
	}
	return proj
}

func (h *planningSkillHarness) createRequestForProject(projectID, goal string) string {
	h.t.Helper()
	res, err := h.store.MutateRequest(h.t.Context(), store.RequestTarget{
		Actor:  domain.RequestOwner,
		Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       projectID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		h.t.Fatal(err)
	}
	return req.ID
}

func (h *planningSkillHarness) createRequest(goal string) string {
	return h.createRequestForProject(h.project.ID, goal)
}

func (h *planningSkillHarness) startWorkers(w *ACPWorkers) {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan error, 1)
	go func() {
		done <- w.Run(ctx)
		close(done)
	}()
	h.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			h.t.Error(err)
		}
	})
}

func waitSkillCondition(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !fn() {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal("timed out waiting for planning skill scenario condition")
		}
	}
}

func (h *planningSkillHarness) waitRequestDone(reqID string) domain.Request {
	h.t.Helper()
	var req domain.Request
	waitSkillCondition(h.t, func() bool {
		raw, err := h.store.ReadRequest(h.t.Context(), store.RequestTarget{
			Actor:     domain.RequestOwner,
			Action:    "show",
			RequestID: reqID,
		}, store.RequestQuery{})
		if err != nil {
			h.t.Fatal(err)
		}
		req = raw.(domain.Request)
		return req.State == "done" && req.Result != nil
	})
	return req
}

func (h *planningSkillHarness) waitArteldNotice(reqID, substr string) {
	h.t.Helper()
	waitSkillCondition(h.t, func() bool {
		for _, m := range h.readChannel(reqID) {
			if m.Author == "arteld" && strings.Contains(m.Text, substr) {
				return true
			}
		}
		return false
	})
}

func (h *planningSkillHarness) readChannel(reqID string) []domain.ChannelMessage {
	h.t.Helper()
	raw, err := h.store.ReadRequest(h.t.Context(), store.RequestTarget{
		Actor:     domain.RequestOwner,
		Action:    "channel",
		RequestID: reqID,
	}, store.RequestQuery{Limit: 50})
	if err != nil {
		h.t.Fatal(err)
	}
	page := raw.(store.RequestPage)
	out := make([]domain.ChannelMessage, 0, len(page.Items))
	for _, item := range page.Items {
		var m domain.ChannelMessage
		if err := json.Unmarshal(item, &m); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func (h *planningSkillHarness) readCards(reqID string) []domain.RequestCard {
	h.t.Helper()
	raw, err := h.store.ReadRequest(h.t.Context(), store.RequestTarget{
		Actor:     domain.RequestOwner,
		Action:    "cards",
		RequestID: reqID,
	}, store.RequestQuery{Limit: 50})
	if err != nil {
		h.t.Fatal(err)
	}
	page := raw.(store.RequestPage)
	out := make([]domain.RequestCard, 0, len(page.Items))
	for _, item := range page.Items {
		var c domain.RequestCard
		if err := json.Unmarshal(item, &c); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func (h *planningSkillHarness) assertProjectReadinessClean(projectID string, cfg acp.Config, forbiddenTokens ...string) {
	h.t.Helper()
	instance, err := h.store.RequestInstance(h.t.Context())
	if err != nil {
		h.t.Fatal(err)
	}
	report, err := NewProjectReadiness(h.store, h.paths, instance, true, cfg).Check(h.t.Context(), projectID)
	if err != nil {
		h.t.Fatal(err)
	}
	if !report.Ready {
		h.t.Fatalf("expected project %s readiness ready=true, got %+v", projectID, report)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		h.t.Fatal(err)
	}
	assertContainsNone(h.t, "readiness", string(raw), forbiddenTokens...)
}

func (h *planningSkillHarness) assertReadinessClean(cfg acp.Config, forbiddenTokens ...string) {
	h.assertProjectReadinessClean(h.project.ID, cfg, forbiddenTokens...)
}

func (h *planningSkillHarness) commitInWorktree(wtDir, name, content, msg string) string {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(wtDir, name), []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
	runGitSkill(h.t, wtDir, "add", name)
	runGitSkill(h.t, wtDir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", msg)
	return runGitSkill(h.t, wtDir, "rev-parse", "HEAD")
}

func assertContainsNone(t *testing.T, label, haystack string, forbidden ...string) {
	t.Helper()
	for _, tok := range forbidden {
		if tok != "" && strings.Contains(haystack, tok) {
			t.Fatalf("%s leaked %q", label, tok)
		}
	}
}

type observedTurn struct {
	Participant     string
	PreviousSession string
	AssignedSession string
	Prompt          string
}

func completeStubTurn(turn acp.Turn, sessionID string) (acp.TurnObservation, error) {
	reused := turn.PreviousSession != "" && turn.PreviousSession == sessionID
	endTurn := "end_turn"
	if turn.BeforePrompt != nil {
		if err := turn.BeforePrompt(sessionID, acp.SessionInfo{SessionReused: reused}); err != nil {
			return acp.TurnObservation{}, err
		}
	}
	return acp.TurnObservation{
		SessionInfo:    acp.SessionInfo{SessionReused: reused},
		StopReason:     &endTurn,
		PromptStarted:  true,
		PromptFinished: true,
	}, nil
}

type stubFlow struct {
	h               *planningSkillHarness
	w               *ACPWorkers
	useConsult      bool
	addReadySibling bool
	triggerRework   bool

	mu           sync.Mutex
	nextSess     int
	returnedOnce bool
	turns        []observedTurn
}

func (f *stubFlow) record(turn acp.Turn) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	sid := turn.PreviousSession
	if sid == "" {
		f.nextSess++
		sid = fmt.Sprintf("sess-%d", f.nextSess)
	}
	f.turns = append(f.turns, observedTurn{
		Participant:     turn.Participant,
		PreviousSession: turn.PreviousSession,
		AssignedSession: sid,
		Prompt:          turn.Prompt,
	})
	return sid
}

func (f *stubFlow) snapshot() []observedTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]observedTurn, len(f.turns))
	copy(out, f.turns)
	return out
}

func (f *stubFlow) run(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
	sid := f.record(turn)
	obs, err := completeStubTurn(turn, sid)
	if err != nil {
		return obs, err
	}
	if turn.Participant == domain.Coordinator {
		return obs, f.stepCoordinator(ctx, turn.RequestID)
	}
	return obs, f.stepDeveloper(ctx, turn.RequestID, turn.Participant, turn.Workspace)
}

func (f *stubFlow) stepCoordinator(ctx context.Context, reqID string) error {
	cards := f.h.readCards(reqID)
	if len(cards) == 0 {
		return f.startAndCreateCard(ctx, reqID)
	}
	for _, card := range cards {
		if card.InConsultation() {
			_, err := f.h.store.MutateRequest(ctx, store.RequestTarget{
				Actor: domain.Coordinator, Action: "approve-card", RequestID: reqID, CardID: card.ID,
			}, uuid.NewV4().String(), store.RequestInput{
				ExpectedVersion: card.Version,
				Reason:          "Updated plan from developer proposal",
			})
			return err
		}
	}
	for _, card := range cards {
		if card.State != "review" || (card.ReviewStatus != domain.CardReviewStatusPendingReview && card.ReviewStatus != domain.CardReviewStatusReverifyRequired) {
			continue
		}
		if f.triggerRework && !f.returnedOnce {
			f.returnedOnce = true
			_, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
				Actor: domain.Coordinator, Action: "move", RequestID: reqID, CardID: card.ID,
			}, uuid.NewV4().String(), store.RequestInput{
				State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "Need small refinement",
			})
			return err
		}
		if _, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
			Actor: domain.Coordinator, Action: "move", RequestID: reqID, CardID: card.ID,
		}, uuid.NewV4().String(), store.RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "Accepted",
		}); err != nil {
			return err
		}
		return f.closeIfAllDone(ctx, reqID)
	}
	return f.closeIfAllDone(ctx, reqID)
}

func (f *stubFlow) closeIfAllDone(ctx context.Context, reqID string) error {
	cards := f.h.readCards(reqID)
	var latestRev string
	cardVersions := make([]string, 0, len(cards))
	for _, card := range cards {
		if !card.HasValidAcceptance() {
			return nil
		}
		latestRev = card.Revision
		cardVersions = append(cardVersions, fmt.Sprintf("%s@%d", card.ID, card.Version))
	}
	input := store.RequestInput{
		Revision:     latestRev,
		Verification: "verified",
		Summary:      "Completed request",
	}
	if len(cards) > 1 {
		input.CardVersions = cardVersions
	}
	_, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
		Actor: domain.Coordinator, Action: "close", RequestID: reqID,
	}, uuid.NewV4().String(), input)
	return err
}

func (f *stubFlow) startAndCreateCard(ctx context.Context, reqID string) error {
	if _, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
		Actor: domain.Coordinator, Action: "start", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		return err
	}
	if f.addReadySibling {
		if _, err := f.h.store.MutateRequest(ctx, store.RequestTarget{
			Actor: domain.Coordinator, Action: "add-card", RequestID: reqID,
		}, uuid.NewV4().String(), store.RequestInput{
			Title: "Ready sibling card",
		}); err != nil {
			return err
		}
	}
	res, err := f.h.store.MutateRequest(ctx, store.RequestTarget{
		Actor: domain.Coordinator, Action: "add-card", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title:        "Planned card",
		Consultation: f.useConsult,
	})
	if err != nil || !f.useConsult {
		return err
	}
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		return err
	}
	_, err = f.h.store.MutateRequest(ctx, store.RequestTarget{
		Actor: domain.Coordinator, Action: "message", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Recipient: card.ID,
		Text:      "Please check risks before coding.",
	})
	return err
}

func (f *stubFlow) stepDeveloper(ctx context.Context, reqID, cardID, wtDir string) error {
	var card domain.RequestCard
	for _, c := range f.h.readCards(reqID) {
		if c.ID == cardID {
			card = c
			break
		}
	}
	if card.InConsultation() {
		_, err := f.h.store.MutateRequest(ctx, store.RequestTarget{
			Actor: card.ID, Action: "message", RequestID: reqID,
		}, uuid.NewV4().String(), store.RequestInput{
			Recipient: domain.Coordinator,
			Text:      "Grounded risks and stages proposal.",
		})
		return err
	}
	ver := card.Version
	if card.State == "planned" {
		if _, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
			Actor: card.ID, Action: "move", RequestID: reqID, CardID: card.ID,
		}, uuid.NewV4().String(), store.RequestInput{
			State: "development", ExpectedVersion: ver,
		}); err != nil {
			return err
		}
		ver++
	}
	rev := f.h.commitInWorktree(wtDir, fmt.Sprintf("work-%s-v%d.txt", card.ID[:8], ver), "ok\n", "work commit")
	moveIn := store.RequestInput{State: "review", ExpectedVersion: ver, Revision: rev}
	if card.State == "review" && card.ReviewStatus == domain.CardReviewStatusReworkRequested {
		moveIn.ReviewAction = domain.CardReviewActionResubmit
	}
	_, err := f.w.Workspaces.MutateRequest(ctx, store.RequestTarget{
		Actor: card.ID, Action: "move", RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), moveIn)
	return err
}

// TestPlanningSkillSimpleRequestUnaffectedEvenWithMissingBlockFile verifies that
// a simple request without pending consultation—and sibling projects without
// planning_skill—are unaffected even when a profile configures a missing
// planning_skill.file under the shared worktrees root with on_missing="block".
func TestPlanningSkillSimpleRequestUnaffectedEvenWithMissingBlockFile(t *testing.T) {
	h := newPlanningSkillHarness(t)
	plainProj := h.registerExtraProject("PlainNoSkillProject")
	worktreesRoot := filepath.Clean(h.paths.DataDir) + ".worktrees"
	missingUnderWorktrees := filepath.Join(worktreesRoot, "missing-coord-sentinel.md")
	missingDev := filepath.Join(h.skillDir, "missing-dev-sentinel.md")
	w := h.makeWorkers(
		&acp.PlanningSkill{Name: "coord-plan", File: missingUnderWorktrees, OnMissing: acp.PlanningSkillMissingBlock},
		&acp.PlanningSkill{Name: "dev-plan", File: missingDev, OnMissing: acp.PlanningSkillMissingBlock},
	)
	w.Config.Projects[plainProj.ID] = acp.Project{
		Coordinator: acp.Profile{Command: []string{h.adapter, "acp"}, Home: h.coordHome, Model: "exact-coord-model"},
		Developer:   acp.Profile{Command: []string{h.adapter, "acp"}, Home: h.devHome, Model: "exact-dev-model"},
	}
	instance, err := h.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w.Workspaces = NewRequestWorkspaces(h.store, h.paths.DataDir, WorkspaceForbiddenRoots(h.paths, instance, w.Config)...)
	h.assertProjectReadinessClean(h.project.ID, w.Config, missingUnderWorktrees, missingDev, "coord-plan", "dev-plan")
	h.assertProjectReadinessClean(plainProj.ID, w.Config, missingUnderWorktrees, missingDev, "coord-plan", "dev-plan")

	flow := &stubFlow{h: h, w: &w}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqSimple := h.createRequest("simple task without consultation")
	h.waitRequestDone(reqSimple)
	reqPlain := h.createRequestForProject(plainProj.ID, "sibling project without planning skill")
	h.waitRequestDone(reqPlain)

	recorded := flow.snapshot()
	if len(recorded) != 6 {
		t.Fatalf("expected 6 turns across two simple requests, got %d", len(recorded))
	}
	for i, tr := range recorded {
		if strings.Contains(tr.Prompt, "Pre-implementation planning consultation skill") {
			t.Fatalf("turn %d unexpectedly included planning skill prompt", i)
		}
	}
	if recorded[2].PreviousSession != recorded[0].AssignedSession || recorded[5].PreviousSession != recorded[3].AssignedSession {
		t.Fatalf("expected coordinator review/close turns to preserve session/load reuse")
	}
}

// TestPlanningSkillUnconfiguredProfilesKeepSessionReuseDuringConsultation
// verifies that profiles without planning_skill keep unchanged prompts and
// session reuse even when a request uses pre-implementation consultation.
func TestPlanningSkillUnconfiguredProfilesKeepSessionReuseDuringConsultation(t *testing.T) {
	h := newPlanningSkillHarness(t)
	w := h.makeWorkers(nil, nil)
	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("consulted task without configured planning skill")
	h.waitRequestDone(reqID)

	recorded := flow.snapshot()
	if len(recorded) != 5 {
		t.Fatalf("expected 5 turns, got %d", len(recorded))
	}
	for i, tr := range recorded {
		if strings.Contains(tr.Prompt, "Pre-implementation planning consultation skill") {
			t.Fatalf("turn %d unexpectedly included planning skill prompt", i)
		}
	}
	if recorded[2].PreviousSession != recorded[0].AssignedSession {
		t.Fatalf("coordinator without planning skill lost session reuse: got %q want %q", recorded[2].PreviousSession, recorded[0].AssignedSession)
	}
	if recorded[3].PreviousSession != recorded[1].AssignedSession {
		t.Fatalf("developer without planning skill lost session reuse: got %q want %q", recorded[3].PreviousSession, recorded[1].AssignedSession)
	}
}

func assertNoSkillPrompt(t *testing.T, label string, tr observedTurn, wantPrevSession string, forbidden ...string) {
	t.Helper()
	if tr.PreviousSession != wantPrevSession {
		t.Fatalf("%s: PreviousSession=%q want %q", label, tr.PreviousSession, wantPrevSession)
	}
	assertContainsNone(t, label+" prompt", tr.Prompt, append([]string{"Pre-implementation planning consultation skill"}, forbidden...)...)
}

func assertConsultationSessionIsolation(t *testing.T, recorded []observedTurn, coordText, devText string, forbiddenPaths ...string) {
	t.Helper()
	if len(recorded) != 7 {
		t.Fatalf("expected 7 turns, got %d", len(recorded))
	}
	for i, tr := range recorded {
		assertContainsNone(t, fmt.Sprintf("turn %d prompt", i), tr.Prompt, forbiddenPaths...)
	}
	assertNoSkillPrompt(t, "coordinator turn 0 before pending", recorded[0], "", coordText, devText)
	if recorded[1].PreviousSession != "" || !strings.Contains(recorded[1].Prompt, devText) || strings.Contains(recorded[1].Prompt, coordText) {
		t.Fatalf("developer consultation turn 1 mismatch: prev=%q", recorded[1].PreviousSession)
	}
	if recorded[2].PreviousSession != "" || !strings.Contains(recorded[2].Prompt, coordText) || strings.Contains(recorded[2].Prompt, devText) {
		t.Fatalf("coordinator consultation turn 2 mismatch: prev=%q", recorded[2].PreviousSession)
	}
	assertNoSkillPrompt(t, "developer implementation turn 3", recorded[3], "", devText, coordText)
	assertNoSkillPrompt(t, "coordinator review turn 4", recorded[4], "", coordText, devText)
	assertNoSkillPrompt(t, "developer rework turn 5", recorded[5], recorded[3].AssignedSession, devText, coordText)
	assertNoSkillPrompt(t, "coordinator final turn 6", recorded[6], recorded[4].AssignedSession, coordText, devText)
}

func (h *planningSkillHarness) assertTurnsAndChannelClean(reqID string, cfg acp.Config, secrets ...string) {
	h.t.Helper()
	turns, err := h.store.ListACPTurns(h.t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil {
		h.t.Fatal(err)
	}
	rawTurns, err := json.Marshal(turns)
	if err != nil {
		h.t.Fatal(err)
	}
	rawChannel, err := json.Marshal(h.readChannel(reqID))
	if err != nil {
		h.t.Fatal(err)
	}
	assertContainsNone(h.t, "acp_turns", string(rawTurns), secrets...)
	assertContainsNone(h.t, "channel", string(rawChannel), secrets...)

	coordKey := cfg.Projects[h.project.ID].Coordinator.Key(h.project.RootPath)
	devKey := cfg.Projects[h.project.ID].Developer.Key(h.project.RootPath)
	for _, tr := range turns {
		wantKey := devKey
		if tr.Role == domain.Coordinator {
			wantKey = coordKey
		}
		if tr.ProfileKey == nil || *tr.ProfileKey != wantKey {
			h.t.Fatalf("profile_key split on role %s: got %v want %q", tr.Role, tr.ProfileKey, wantKey)
		}
	}
}

// TestPlanningSkillPendingConsultationSessionIsolationBothRolesAndReworkResume
// verifies two-way session isolation across consultation turns for both roles,
// trusted file inlining without path disclosure, resumed session/load outside
// consultation, and zero leakage in turns, channel, and readiness.
func TestPlanningSkillPendingConsultationSessionIsolationBothRolesAndReworkResume(t *testing.T) {
	h := newPlanningSkillHarness(t)
	coordPath := filepath.Join(h.skillDir, "coord-secret-path-name.md")
	devPath := filepath.Join(h.skillDir, "dev-secret-path-name.md")
	coordText := "COORD_SKILL_BODY_SENTINEL: evaluate risks and record why cards changed."
	devText := "DEV_SKILL_BODY_SENTINEL: propose stages, risks, options, acceptance."
	if err := os.WriteFile(coordPath, []byte(coordText+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(devPath, []byte(devText+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	w := h.makeWorkers(
		&acp.PlanningSkill{Name: "coord-plan", File: coordPath, OnMissing: acp.PlanningSkillMissingBlock},
		&acp.PlanningSkill{Name: "dev-plan", File: devPath, OnMissing: acp.PlanningSkillMissingBlock},
	)
	h.assertReadinessClean(w.Config, coordPath, devPath, coordText, devText, "coord-plan", "dev-plan")

	flow := &stubFlow{h: h, w: &w, useConsult: true, triggerRework: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("complex consulted task with rework")
	h.waitRequestDone(reqID)

	assertConsultationSessionIsolation(t, flow.snapshot(), coordText, devText, coordPath, devPath, h.skillDir)
	h.assertTurnsAndChannelClean(reqID, w.Config, coordPath, devPath, coordText, devText, h.skillDir)
}

// TestPlanningSkillCoordinatorPaginationDetectsPendingBeyondFirstPage verifies
// that coordinator consultation detection paginates past the 50-item page cap.
func TestPlanningSkillCoordinatorPaginationDetectsPendingBeyondFirstPage(t *testing.T) {
	h := newPlanningSkillHarness(t)
	w := h.makeWorkers(nil, nil)
	reqID := h.createRequest("many cards pagination")
	if _, err := w.Workspaces.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	for i := range 51 {
		if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.Coordinator, Action: "add-card", RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Title: fmt.Sprintf("Card %d", i+1)}); err != nil {
			t.Fatal(err)
		}
	}
	coordAssign := &store.ACPAssignment{RequestID: reqID, Participant: domain.Coordinator}
	inConsult, err := isPendingConsultationTurn(t.Context(), h.store, coordAssign)
	if err != nil || inConsult {
		t.Fatalf("expected false with 51 non-consultation cards, got (%v, %v)", inConsult, err)
	}

	res, err := h.store.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.Coordinator, Action: "add-card", RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Title: "Card 52 pending", Consultation: true})
	if err != nil {
		t.Fatal(err)
	}
	var card52 domain.RequestCard
	if err := json.Unmarshal(res.Body, &card52); err != nil {
		t.Fatal(err)
	}
	if ok, err := isPendingConsultationTurn(t.Context(), h.store, coordAssign); err != nil || !ok {
		t.Fatalf("expected true when card #52 is pending consultation, got (%v, %v)", ok, err)
	}
	if ok, err := isPendingConsultationTurn(t.Context(), h.store, &store.ACPAssignment{RequestID: reqID, Participant: card52.ID}); err != nil || !ok {
		t.Fatalf("expected true for card #52 developer, got (%v, %v)", ok, err)
	}
}

func testDeveloperMissingFileBlock(t *testing.T) {
	h := newPlanningSkillHarness(t)
	missingDev := filepath.Join(h.skillDir, "missing-dev-secret-path.md")
	w := h.makeWorkers(nil, &acp.PlanningSkill{Name: "dev-plan", File: missingDev, OnMissing: acp.PlanningSkillMissingBlock})

	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("dev block on missing file")
	h.waitArteldNotice(reqID, planningSkillUnavailableReason)

	if got := flow.snapshot(); len(got) != 1 || got[0].Participant != domain.Coordinator {
		t.Fatalf("expected only coordinator turn 1 before developer preflight block, got %d turns", len(got))
	}
	for _, m := range h.readChannel(reqID) {
		assertContainsNone(t, "channel", m.Text, missingDev, h.skillDir, "missing-dev-secret-path")
	}
	turns, err := h.store.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	var foundBlocked bool
	for _, tr := range turns {
		if tr.Role == "developer" && tr.Blocked && tr.FailureKind != nil && *tr.FailureKind == acp.FailurePreflight {
			foundBlocked = true
		}
	}
	if !foundBlocked {
		t.Fatalf("expected developer blocked preflight turn, got %+v", turns)
	}
}

func testCoordinatorMissingFileBlock(t *testing.T) {
	h := newPlanningSkillHarness(t)
	missingCoord := filepath.Join(h.skillDir, "missing-coord-secret-path.md")
	w := h.makeWorkers(&acp.PlanningSkill{Name: "coord-plan", File: missingCoord, OnMissing: acp.PlanningSkillMissingBlock}, nil)

	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("coord block on missing file during pending consultation")
	h.waitArteldNotice(reqID, planningSkillUnavailableReason)

	recorded := flow.snapshot()
	if len(recorded) != 2 || recorded[0].Participant != domain.Coordinator || recorded[1].Participant == domain.Coordinator {
		t.Fatalf("expected coordinator turn 1 + developer reply before coordinator preflight block, got %d turns", len(recorded))
	}
	for _, m := range h.readChannel(reqID) {
		assertContainsNone(t, "channel", m.Text, missingCoord, h.skillDir)
	}
}

func testBothRolesMissingFileFallback(t *testing.T) {
	h := newPlanningSkillHarness(t)
	missingCoord := filepath.Join(h.skillDir, "missing-coord-fb.md")
	missingDev := filepath.Join(h.skillDir, "missing-dev-fb.md")
	w := h.makeWorkers(
		&acp.PlanningSkill{Name: "coord-fb", File: missingCoord, OnMissing: acp.PlanningSkillMissingFallback},
		&acp.PlanningSkill{Name: "dev-fb", File: missingDev, OnMissing: acp.PlanningSkillMissingFallback},
	)

	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("fallback on missing skill file")
	h.waitRequestDone(reqID)

	recorded := flow.snapshot()
	if len(recorded) != 5 {
		t.Fatalf("expected 5 turns, got %d", len(recorded))
	}
	for label, idx := range map[string]int{"developer": 1, "coordinator": 2} {
		if recorded[idx].PreviousSession != "" || !strings.Contains(recorded[idx].Prompt, "fallback repository consultation was used") {
			t.Fatalf("%s consultation turn missing explicit fallback guidance or session reset", label)
		}
		assertContainsNone(t, label+" prompt", recorded[idx].Prompt, missingCoord, missingDev, h.skillDir)
	}
}

// TestPlanningSkillMissingFileBlockAndFallbackBothRoles verifies deterministic
// preflight blocking on missing file with on_missing="block" and explicit
// fallback prompt + session isolation with on_missing="fallback" across roles.
func TestPlanningSkillMissingFileBlockAndFallbackBothRoles(t *testing.T) {
	t.Run("developer-missing-file-block", testDeveloperMissingFileBlock)
	t.Run("coordinator-missing-file-block", testCoordinatorMissingFileBlock)
	t.Run("both-roles-missing-file-fallback", testBothRolesMissingFileFallback)
}

func buildUnsafeSkillFixtures(t *testing.T, h *planningSkillHarness, wtDir string) map[string]string {
	t.Helper()
	writeFile := func(path string, data []byte) {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	validSkill := filepath.Join(h.skillDir, "valid.md")
	writeFile(validSkill, []byte("valid skill\n"))

	symlinkToValid := filepath.Join(h.skillDir, "symlink.md")
	if err := os.Symlink(validSkill, symlinkToValid); err != nil {
		t.Fatal(err)
	}
	danglingSymlink := filepath.Join(h.skillDir, "dangling.md")
	if err := os.Symlink(filepath.Join(h.skillDir, "does-not-exist.md"), danglingSymlink); err != nil {
		t.Fatal(err)
	}
	symlinkDir := filepath.Join(filepath.Dir(h.skillDir), "linked-skills")
	if err := os.Symlink(h.skillDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	hardlinkToken := filepath.Join(h.skillDir, "hardlink-token.md")
	if err := os.Link(h.paths.TokenFile, hardlinkToken); err != nil {
		t.Fatal(err)
	}
	oversized := filepath.Join(h.skillDir, "oversized.md")
	writeFile(oversized, bytes.Repeat([]byte("a"), acp.MaxPlanningSkillFileBytes+1))
	invalidUTF8 := filepath.Join(h.skillDir, "bad-utf8.md")
	writeFile(invalidUTF8, []byte{0xff, 0xfe, 0xfd})
	withNul := filepath.Join(h.skillDir, "nul.md")
	writeFile(withNul, []byte("hello\x00world"))
	emptyFile := filepath.Join(h.skillDir, "empty.md")
	writeFile(emptyFile, []byte("   \n\t "))

	worldWritable := filepath.Join(h.skillDir, "world-writable.md")
	writeFile(worldWritable, []byte("writable\n"))
	// #nosec G302 -- Deliberately weak permissions to verify fail-closed rejection.
	if err := os.Chmod(worldWritable, 0o666); err != nil {
		t.Fatal(err)
	}
	writableDir := filepath.Join(filepath.Dir(h.skillDir), "writable-dir")
	if err := os.Mkdir(writableDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Deliberately weak directory permissions to verify fail-closed rejection.
	if err := os.Chmod(writableDir, 0o777); err != nil {
		t.Fatal(err)
	}
	inWritableDir := filepath.Join(writableDir, "skill.md")
	writeFile(inWritableDir, []byte("ok\n"))

	fifoPath := filepath.Join(h.skillDir, "skill.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	inRepo := filepath.Join(h.project.RootPath, "evil-skill.md")
	writeFile(inRepo, []byte("untrusted repo skill\n"))
	inDataDir := filepath.Join(h.paths.DataDir, "secret.md")
	writeFile(inDataDir, []byte("daemon private\n"))

	return map[string]string{
		"symlink-to-valid":  symlinkToValid,
		"dangling-symlink":  danglingSymlink,
		"symlink-parent":    filepath.Join(symlinkDir, "valid.md"),
		"token-file":        h.paths.TokenFile,
		"hardlink-to-token": hardlinkToken,
		"in-project-repo":   inRepo,
		"in-worktree":       filepath.Join(wtDir, "skill.md"),
		"in-data-dir":       inDataDir,
		"oversized":         oversized,
		"invalid-utf8":      invalidUTF8,
		"nul-byte":          withNul,
		"empty-whitespace":  emptyFile,
		"world-writable":    worldWritable,
		"writable-parent":   inWritableDir,
		"directory":         h.skillDir,
		"fifo":              fifoPath,
		"world-tmp-missing": filepath.Join("/tmp", "artel-skill-never-exists-"+uuid.NewV4().String()+".md"),
	}
}

// TestPlanningSkillUnsafeFileAlwaysBlocksEvenWithFallback verifies that every
// trust-boundary violation on skill.File fails closed without leaking paths.
func TestPlanningSkillUnsafeFileAlwaysBlocksEvenWithFallback(t *testing.T) {
	h := newPlanningSkillHarness(t)
	wtDir := filepath.Join(filepath.Clean(h.paths.DataDir)+".worktrees", "req-1")
	cases := buildUnsafeSkillFixtures(t, h, wtDir)
	disallowed := []string{
		h.paths.DataDir,
		h.paths.TokenFile,
		filepath.Clean(h.paths.DataDir) + ".worktrees",
		h.project.RootPath,
		wtDir,
	}
	secretFiles := []string{h.paths.TokenFile, filepath.Join(h.paths.DataDir, "artel.sqlite")}

	for name, badPath := range cases {
		t.Run(name, func(t *testing.T) {
			content, status := loadTrustedPlanningSkillFile(badPath, disallowed, secretFiles)
			if status != skillFileUnsafe || content != "" {
				t.Fatalf("case %s: expected skillFileUnsafe with empty content, got status=%v content=%q", name, status, content)
			}
		})
	}

	symlinkToValid := cases["symlink-to-valid"]
	w := h.makeWorkers(nil, &acp.PlanningSkill{Name: "dev-plan", File: symlinkToValid, OnMissing: acp.PlanningSkillMissingFallback})
	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("unsafe symlink file must block despite fallback")
	h.waitArteldNotice(reqID, planningSkillUnsafeReason)

	if got := flow.snapshot(); len(got) != 1 || got[0].Participant != domain.Coordinator {
		t.Fatalf("expected only coordinator turn 1 before unsafe skill block, got %d turns", len(got))
	}
	for _, m := range h.readChannel(reqID) {
		assertContainsNone(t, "channel", m.Text, symlinkToValid, "valid skill")
	}
}

// TestPlanningSkillNameOnlyModeBothRoles verifies name-only session discovery
// wiring (no file) for both roles without hardcoded skill names.
func TestPlanningSkillNameOnlyModeBothRoles(t *testing.T) {
	h := newPlanningSkillHarness(t)
	w := h.makeWorkers(
		&acp.PlanningSkill{Name: "team-coord-plan", OnMissing: acp.PlanningSkillMissingBlock},
		&acp.PlanningSkill{Name: "team-dev-plan", OnMissing: acp.PlanningSkillMissingFallback},
	)

	flow := &stubFlow{h: h, w: &w, useConsult: true}
	t.Cleanup(SetRunACPForTest(flow.run))
	h.startWorkers(&w)
	reqID := h.createRequest("name-only consultation both roles")
	h.waitRequestDone(reqID)

	recorded := flow.snapshot()
	if len(recorded) != 5 {
		t.Fatalf("expected 5 turns, got %d", len(recorded))
	}
	if recorded[1].PreviousSession != "" || !strings.Contains(recorded[1].Prompt, `"team-dev-plan"`) || !strings.Contains(recorded[1].Prompt, "follow project policy fallback") || strings.Contains(recorded[1].Prompt, "planning-make") {
		t.Fatalf("unexpected dev name-only consultation turn: prev=%q", recorded[1].PreviousSession)
	}
	if recorded[2].PreviousSession != "" || !strings.Contains(recorded[2].Prompt, `"team-coord-plan"`) || !strings.Contains(recorded[2].Prompt, "follow project policy block") || strings.Contains(recorded[2].Prompt, "planning-make") {
		t.Fatalf("unexpected coord name-only consultation turn: prev=%q", recorded[2].PreviousSession)
	}
	if recorded[3].PreviousSession != "" || strings.Contains(recorded[3].Prompt, "team-dev-plan") {
		t.Fatalf("dev implementation leaked consultation state: prev=%q", recorded[3].PreviousSession)
	}
	if recorded[4].PreviousSession != "" || strings.Contains(recorded[4].Prompt, "team-coord-plan") {
		t.Fatalf("coord review/close leaked consultation state: prev=%q", recorded[4].PreviousSession)
	}
}

func (h *planningSkillHarness) assertBlockedRoleTurn(reqID, role string) {
	h.t.Helper()
	turns, err := h.store.ListACPTurns(h.t.Context(), store.ACPTurnFilter{RequestID: reqID})
	if err != nil {
		h.t.Fatal(err)
	}
	for _, tr := range turns {
		if tr.Role == role && tr.Blocked {
			return
		}
	}
	h.t.Fatalf("expected blocked %s turn, got %+v", role, turns)
}

func findPendingCard(t *testing.T, cards []domain.RequestCard) domain.RequestCard {
	t.Helper()
	for _, c := range cards {
		if c.InConsultation() {
			return c
		}
	}
	t.Fatalf("expected a pending consultation card in %+v", cards)
	return domain.RequestCard{}
}

// TestPlanningSkillNameOnlyDeveloperBlockWithoutCoordinatorSkillStopsFailClosedAndResumes
// verifies that with another ready card in the same request and an unconfigured
// coordinator, stopping BEFORE any mutation/message under on_missing="block"
// triggers work_blocked, keeps the consulted card pending, rejects premature
// approve-card, prevents loops or sibling runs while blocked, and resumes
// cleanly on owner unblock.
func TestPlanningSkillNameOnlyDeveloperBlockWithoutCoordinatorSkillStopsFailClosedAndResumes(t *testing.T) {
	h := newPlanningSkillHarness(t)
	w := h.makeWorkers(nil, &acp.PlanningSkill{Name: "dev-only-plan", OnMissing: acp.PlanningSkillMissingBlock})
	flow := &stubFlow{h: h, w: &w, useConsult: true, addReadySibling: true}

	var mu sync.Mutex
	devBlockedOnce := false
	t.Cleanup(SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.Participant != domain.Coordinator {
			var card domain.RequestCard
			for _, c := range h.readCards(turn.RequestID) {
				if c.ID == turn.Participant {
					card = c
					break
				}
			}
			mu.Lock()
			firstBlock := card.InConsultation() && !devBlockedOnce
			if firstBlock {
				devBlockedOnce = true
			}
			mu.Unlock()
			if firstBlock {
				// Stop before any mutation or message (including owner) as required by on_missing=block.
				sid := flow.record(turn)
				return completeStubTurn(turn, sid)
			}
		}
		return flow.run(ctx, turn)
	}))

	h.startWorkers(&w)
	reqID := h.createRequest("dev-only name block with ready sibling card")
	h.waitArteldNotice(reqID, "turn ended without a recorded handoff")

	cards := h.readCards(reqID)
	if len(cards) != 2 {
		t.Fatalf("expected 2 cards (ready sibling + pending consulted), got %+v", cards)
	}
	pending := findPendingCard(t, cards)
	if pending.State != "planned" {
		t.Fatalf("expected consulted card planned+pending, got %+v", pending)
	}
	h.assertBlockedRoleTurn(reqID, "developer")
	if got := flow.snapshot(); len(got) != 2 || got[0].Participant != domain.Coordinator || got[1].Participant != pending.ID {
		t.Fatalf("expected exactly 1 coordinator + 1 blocked developer turn (no sibling run or loop), got %d turns", len(got))
	}
	if !strings.Contains(flow.snapshot()[1].Prompt, "do not send any message including owner or coordinator") {
		t.Fatal("developer name-only block prompt missing zero-mutation override")
	}

	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.Coordinator, Action: "approve-card", RequestID: reqID, CardID: pending.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		ExpectedVersion: pending.Version,
		Reason:          "Should be rejected before consultation reply",
	}); err == nil {
		t.Fatal("expected premature approve-card to fail before consultation reply")
	}

	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "message", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Recipient: pending.ID,
		Text:      "Profile fixed; resume consultation.",
	}); err != nil {
		t.Fatal(err)
	}
	h.waitRequestDone(reqID)

	for _, tr := range flow.snapshot() {
		if tr.Participant == domain.Coordinator && strings.Contains(tr.Prompt, "dev-only-plan") {
			t.Fatal("unconfigured coordinator unexpectedly received developer planning skill guidance")
		}
	}
}

// TestPlanningSkillNameOnlyCoordinatorBlockStopsFailClosedAndResumes verifies
// that with another ready card in the same request, stopping BEFORE any
// mutation/message under coordinator on_missing="block" triggers work_blocked,
// keeps the consulted card pending without waking the ready sibling or looping,
// and resumes cleanly on owner unblock.
func TestPlanningSkillNameOnlyCoordinatorBlockStopsFailClosedAndResumes(t *testing.T) {
	h := newPlanningSkillHarness(t)
	w := h.makeWorkers(&acp.PlanningSkill{Name: "coord-only-plan", OnMissing: acp.PlanningSkillMissingBlock}, nil)
	flow := &stubFlow{h: h, w: &w, useConsult: true, addReadySibling: true}

	var mu sync.Mutex
	coordBlockedOnce := false
	t.Cleanup(SetRunACPForTest(func(ctx context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.Participant == domain.Coordinator {
			hasPending := false
			for _, c := range h.readCards(turn.RequestID) {
				if c.InConsultation() {
					hasPending = true
					break
				}
			}
			mu.Lock()
			firstBlock := hasPending && !coordBlockedOnce
			if firstBlock {
				coordBlockedOnce = true
			}
			mu.Unlock()
			if firstBlock {
				// Stop before any mutation or message (including owner) as required by on_missing=block.
				sid := flow.record(turn)
				return completeStubTurn(turn, sid)
			}
		}
		return flow.run(ctx, turn)
	}))

	h.startWorkers(&w)
	reqID := h.createRequest("coord-only name block with ready sibling card")
	h.waitArteldNotice(reqID, "turn ended without a recorded handoff")

	cards := h.readCards(reqID)
	if len(cards) != 2 {
		t.Fatalf("expected 2 cards (ready sibling + pending consulted), got %+v", cards)
	}
	pending := findPendingCard(t, cards)
	if pending.State != "planned" {
		t.Fatalf("expected consulted card planned+pending, got %+v", pending)
	}
	h.assertBlockedRoleTurn(reqID, domain.Coordinator)
	if got := flow.snapshot(); len(got) != 3 {
		t.Fatalf("expected 3 turns (coord1, dev-consult, coord-block) with no sibling run or loop, got %d", len(got))
	}

	if _, err := h.store.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "message", RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Recipient: domain.Coordinator,
		Text:      "Coordinator skill fixed; resume evaluation.",
	}); err != nil {
		t.Fatal(err)
	}
	h.waitRequestDone(reqID)

	recorded := flow.snapshot()
	if recorded[2].PreviousSession != "" || recorded[3].PreviousSession != "" {
		t.Fatalf("expected clean session isolation around coordinator consultation turns: block=%q resumed=%q",
			recorded[2].PreviousSession, recorded[3].PreviousSession)
	}
}
