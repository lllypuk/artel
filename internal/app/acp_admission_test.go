package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/revmuxrun"
	"github.com/lllypuk/artel/internal/store"
)

func TestACPWorkersAdmissionLossBlocksTurnLaunchAndPromptStart(t *testing.T) {
	errLost := errors.New("daemon lifetime lock lost")

	for _, stage := range []string{"before-launch", "before-prompt"} {
		t.Run(stage, func(t *testing.T) {
			f, p, _ := setupGitACPFixture(t)
			trueBin, err := exec.LookPath("true")
			if err != nil {
				t.Fatal(err)
			}
			dataDir := filepath.Dir(f.path)
			tokenFile := filepath.Join(t.TempDir(), "owner.token")
			coordHome := t.TempDir()
			devHome := t.TempDir()
			workspaces := app.NewRequestWorkspaces(f.s, dataDir, tokenFile, trueBin, coordHome, devHome)

			created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
				Actor: domain.RequestOwner, Action: "create",
			}, uuid.NewV4().String(), store.RequestInput{
				ProjectID: p.ID, Goal: "Check ACP admission fence",
			})
			if err != nil {
				t.Fatal(err)
			}
			req := decode[domain.Request](t, created)

			var allow atomic.Bool
			allow.Store(true)
			var checks atomic.Int32
			var runACPCalls atomic.Int32
			t.Cleanup(app.SetRunACPForTest(func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
				runACPCalls.Add(1)
				if stage == "before-prompt" {
					allow.Store(false)
					if err := turn.BeforePrompt("sess-1", acp.SessionInfo{Adapter: ptr("stub")}); err != nil {
						return acp.TurnObservation{}, err
					}
				}
				return acp.TurnObservation{}, nil
			}))

			w := app.ACPWorkers{
				Config: acp.Config{
					Artelctl:           trueBin,
					TurnTimeoutSeconds: 10,
					Projects: map[string]acp.Project{
						p.ID: {
							Coordinator: acp.Profile{Command: []string{trueBin}, Home: coordHome, Model: "coord-m"},
							Developer:   acp.Profile{Command: []string{trueBin}, Home: devHome, Model: "dev-m"},
						},
					},
				},
				Database:   f.s,
				Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
				OwnerToken: "fixture-owner-token",
				Endpoint:   "https://127.0.0.1:1",
				Workspaces: workspaces,
				CheckAdmission: func() error {
					n := checks.Add(1)
					// Call 1: pre-claim, Call 2: post-claim. Fail on call 3 (before grant/launch)
					// in the before-launch test so workspace prep succeeded but launch is blocked.
					if stage == "before-launch" && n >= 3 {
						return errLost
					}
					if !allow.Load() {
						return errLost
					}
					return nil
				},
			}

			runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			runErr := w.Run(runCtx)
			if !errors.Is(runErr, errLost) {
				t.Fatalf("%s: expected errLost from ACPWorkers.Run, got %v", stage, runErr)
			}

			if stage == "before-launch" {
				if runACPCalls.Load() != 0 {
					t.Fatalf("runACP was launched after admission loss: calls=%d", runACPCalls.Load())
				}
			} else {
				if runACPCalls.Load() != 1 {
					t.Fatalf("expected 1 runACP call reaching BeforePrompt, got %d", runACPCalls.Load())
				}
				turns, err := f.s.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: req.ID})
				if err != nil {
					t.Fatal(err)
				}
				for _, turn := range turns {
					if turn.Phase == "prompt" {
						t.Fatalf("StartACPPromptWithMeta committed despite admission loss: %+v", turn)
					}
				}
			}
		})
	}
}

func TestACPWorkersAdmissionLossBlocksReviewBeforeLaunch(t *testing.T) {
	errLost := errors.New("daemon lifetime lock lost")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	repoDir := filepath.Join(base, "repo")
	for _, dir := range []string{dataDir, repoDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	baseSHA := initFixtureGitRepo(t, repoDir)
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	f := &fixture{t: t, s: s, a: app.New(s), path: dbPath}
	mode := domain.ReviewModeRevmux
	p := decode[domain.Project](t, f.run(app.Command{
		Action:     app.CreateProject,
		Name:       ptr("RevAdmission"),
		RootPath:   ptr(repoDir),
		ReviewMode: &mode,
	}))

	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "owner.token")
	coordHome := t.TempDir()
	devHome := t.TempDir()
	revHome := t.TempDir()
	revCfgDir := t.TempDir()
	workspaces := app.NewRequestWorkspaces(f.s, dataDir, tokenFile, trueBin, coordHome, devHome, revHome)

	// Create a request with one accepted card and one pending review.
	created, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: p.ID, Goal: "Check review admission fence",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := decode[domain.Request](t, created)
	started, err := workspaces.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	startedReq := decode[domain.Request](t, started)
	cardRes, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Card 1"})
	if err != nil {
		t.Fatal(err)
	}
	card := decode[domain.RequestCard](t, cardRes)
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: card.ID, CardID: card.ID, Action: "move",
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(startedReq.Workspace.Path, "change.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, startedReq.Workspace.Path, "add", "change.txt")
	gitFixtureCmd(t, startedReq.Workspace.Path, "-c", "user.name=Dev", "-c", "user.email=dev@example.invalid", "commit", "-qm", "change")
	headSHA := gitFixtureCmd(t, startedReq.Workspace.Path, "rev-parse", "HEAD")
	if headSHA == baseSHA {
		t.Fatal("expected new commit SHA")
	}
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: card.ID, CardID: card.ID, Action: "move",
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headSHA}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, CardID: card.ID, Action: "move",
	}, uuid.NewV4().String(), store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	policy := &store.ReviewPolicy{InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 2}
	rvRes, err := f.s.MutateRequestVerified(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{
		Revision: headSHA, Verification: "verified",
	}, &store.RequestCommitGuard{ReviewPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	var rv domain.RequestReview
	if err := json.Unmarshal(rvRes.Body, &rv); err != nil {
		t.Fatal(err)
	}

	var revmuxCalls atomic.Int32
	t.Cleanup(app.SetRunRevmuxForTest(func(context.Context, revmuxrun.Config, revmuxrun.RunInput) revmuxrun.RunResult {
		revmuxCalls.Add(1)
		return revmuxrun.RunResult{Outcome: revmuxrun.OutcomePassed, GatePassed: true}
	}))

	var checks atomic.Int32
	w := app.ACPWorkers{
		Config: acp.Config{
			Artelctl:           trueBin,
			TurnTimeoutSeconds: 10,
			Projects: map[string]acp.Project{
				p.ID: {
					Coordinator: acp.Profile{Command: []string{trueBin}, Home: coordHome, Model: "coord-m"},
					Developer:   acp.Profile{Command: []string{trueBin}, Home: devHome, Model: "dev-m"},
					Review: &acp.ReviewConfig{
						Binary:         trueBin,
						ConfigDir:      revCfgDir,
						Home:           revHome,
						InitialProfile: "hybrid",
						ConfirmProfile: "hybrid-final",
						MaxRounds:      2,
						TimeoutSeconds: 10,
					},
				},
			},
		},
		Database:   f.s,
		Paths:      local.Paths{DataDir: dataDir, TokenFile: tokenFile},
		OwnerToken: "fixture-owner-token",
		Endpoint:   "https://127.0.0.1:1",
		Workspaces: workspaces,
		CheckAdmission: func() error {
			// Call 1: pre-claim, Call 2: post-claim, Call 3: runReview entry.
			// Fail on call 4 (after VerifyReviewTarget, right before runRevmux).
			if checks.Add(1) >= 4 {
				return errLost
			}
			return nil
		},
	}

	runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if runErr := w.Run(runCtx); !errors.Is(runErr, errLost) {
		t.Fatalf("expected errLost from review worker, got %v", runErr)
	}
	if revmuxCalls.Load() != 0 {
		t.Fatalf("runRevmux was launched after admission loss: calls=%d", revmuxCalls.Load())
	}
	val, err := f.s.ReadRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, RequestID: req.ID, ReviewID: rv.ID, Action: "review",
	}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	got := val.(domain.RequestReview)
	if got.State != domain.RequestReviewRunning {
		t.Fatalf("expected review to stay running for startup reconciliation, got %s", got.State)
	}
}

func TestACPWorkersAdmissionLossBlocksEpicResearchBeforeLaunchAndPrompt(t *testing.T) {
	errLost := errors.New("daemon lifetime lock lost")

	for _, stage := range []string{"before-launch", "before-prompt"} {
		t.Run(stage, func(t *testing.T) {
			rq := newResearchQueueFixture(t, 15)
			goal := rq.createBrief("Check epic research admission fence")
			queued := rq.enqueueResearch(goal.ID, 0)

			t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
			t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

			var allow atomic.Bool
			allow.Store(true)
			var checks atomic.Int32
			var launches atomic.Int32
			t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
				launches.Add(1)
				if stage == "before-prompt" {
					allow.Store(false)
					if err := turn.BeforePrompt("res-sess", acp.SessionInfo{Adapter: ptr("stub")}); err != nil {
						return acp.ResearchTurnResult{}, err
					}
				}
				return acp.ResearchTurnResult{}, nil
			}))

			w := app.ACPWorkers{
				Config:     rq.cfg,
				Database:   rq.f.s,
				Paths:      local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile},
				OwnerToken: rq.ownerToken,
				Endpoint:   "https://127.0.0.1:1",
				CheckAdmission: func() error {
					n := checks.Add(1)
					// Call 1: pre-claim, Call 2: post-claim, Call 3: before bg.Run,
					// Call 4: handler Run entry, Call 5: before executeAndPersist,
					// Call 6: executor BeforeLaunch.
					if stage == "before-launch" && n >= 6 {
						return errLost
					}
					if !allow.Load() {
						return errLost
					}
					return nil
				},
			}

			runCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if runErr := w.Run(runCtx); !errors.Is(runErr, errLost) {
				t.Fatalf("%s: expected errLost from epic research worker, got %v", stage, runErr)
			}
			if stage == "before-launch" && launches.Load() != 0 {
				t.Fatalf("research adapter launched after admission loss: launches=%d", launches.Load())
			}
			if stage == "before-prompt" && launches.Load() != 1 {
				t.Fatalf("expected 1 research launch reaching BeforePrompt, got %d", launches.Load())
			}

			view, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
			if err != nil {
				t.Fatal(err)
			}
			if view.Research == nil || view.Research.AttemptID != queued.AttemptID {
				t.Fatalf("unexpected research view: %+v", view.Research)
			}
			if view.Research.State != domain.EpicResearchSetup {
				t.Fatalf("%s: expected attempt to stay in setup (not failed/running) on admission loss, got state=%s reason=%q",
					stage, view.Research.State, view.Research.ReasonCode)
			}
		})
	}
}
