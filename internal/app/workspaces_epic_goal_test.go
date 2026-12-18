package app_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

type epicGoalAppEnv struct {
	store      *store.Store
	workspaces *app.RequestWorkspaces
	repoDir    string
	projectID  string
	requestID  string
	cardID     string
	goalID     string
	rev        string
}

func runEpicAppGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitHome := t.TempDir()
	// #nosec G204 -- Test helper runs git with fixed arguments in temporary test repositories.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + gitHome,
		"XDG_CONFIG_HOME=" + filepath.Join(gitHome, "config"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel-test@example.invalid",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel-test@example.invalid",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func setupEpicGoalAppMoveEnv(t *testing.T, linked bool) *epicGoalAppEnv {
	t.Helper()
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	repoDir := filepath.Join(baseTmp, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runEpicAppGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runEpicAppGit(t, repoDir, "add", "README.md")
	runEpicAppGit(t, repoDir, "commit", "-m", "initial commit")

	svc := app.New(s)
	projName := "EpicApprovalApp"
	projRes, err := svc.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &projName,
		RootPath: &repoDir,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	ws := app.NewRequestWorkspaces(s, dataDir)
	reqRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID,
		Goal:      "Implement part A",
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}

	var goalID string
	if linked {
		goalID = createAndApproveEpicGoalV1(t, s, proj.ID, req.ID)
	}

	startRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start request: %v", err)
	}
	var started domain.Request
	if err := json.Unmarshal(startRes.Body, &started); err != nil {
		t.Fatal(err)
	}
	if started.Workspace == nil || started.Workspace.Path == "" {
		t.Fatalf("expected ready workspace, got %+v", started)
	}

	cardRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "Implement v1"})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("move to development: %v", err)
	}

	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "work.txt"), []byte("v1 work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runEpicAppGit(t, started.Workspace.Path, "add", "work.txt")
	runEpicAppGit(t, started.Workspace.Path, "commit", "-m", "v1 work")
	rev := runEpicAppGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	return &epicGoalAppEnv{
		store:      s,
		workspaces: ws,
		repoDir:    repoDir,
		projectID:  proj.ID,
		requestID:  req.ID,
		cardID:     card.ID,
		goalID:     goalID,
		rev:        rev,
	}
}

func createAndApproveEpicGoalV1(t *testing.T, s *store.Store, projectID, requestID string) string {
	t.Helper()
	goalRes, err := s.CreateEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.CreateEpicGoalInput{
		ProjectID: projectID,
		EpicKey:   "epic-app-lock",
		Goal:      "Ship epic v1",
		Criteria: []domain.EpicGoalCriterion{
			{ID: "c1", Description: "Must pass v1 checks", Required: true},
		},
		Boundaries: []string{"Local branch only"},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "part-a", Title: "Part A", Summary: "Part A"},
		},
		Requests: []store.EpicGoalRequestBinding{
			{RequestID: requestID, DeliveryItemKey: "part-a"},
		},
	})
	if err != nil {
		t.Fatalf("create epic goal: %v", err)
	}
	var view domain.EpicGoalView
	if err := json.Unmarshal(goalRes.Body, &view); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideEpicGoal(t.Context(), domain.RequestOwner, view.Goal.ID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID:       projectID,
		ExpectedVersion: 1,
		Decision:        domain.EpicGoalDecisionApproved,
		Comment:         "approve v1",
	}); err != nil {
		t.Fatalf("approve v1: %v", err)
	}
	return view.Goal.ID
}

func reviseEpicGoalToV2(t *testing.T, s *store.Store, projectID, goalID string, approve bool) {
	t.Helper()
	if _, err := s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, goalID, uuid.NewV4().String(), store.ReviseEpicGoalVersionInput{
		ProjectID:       projectID,
		ExpectedVersion: 1,
		Goal:            "Ship epic v2",
		Criteria: []domain.EpicGoalCriterion{
			{ID: "c1", Description: "Must pass v1 checks", Required: true},
			{ID: "c2", Description: "Must also pass v2 checks", Required: true},
		},
		Boundaries: []string{"Local branch only"},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "part-a", Title: "Part A", Summary: "Part A revised"},
		},
	}); err != nil {
		t.Fatalf("revise goal to v2: %v", err)
	}
	if !approve {
		return
	}
	if _, err := s.DecideEpicGoal(t.Context(), domain.RequestOwner, goalID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID:       projectID,
		ExpectedVersion: 2,
		Decision:        domain.EpicGoalDecisionApproved,
		Comment:         "approve v2",
	}); err != nil {
		t.Fatalf("approve v2: %v", err)
	}
}

func readAppTestCard(t *testing.T, s *store.Store, requestID, cardID string) domain.RequestCard {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), store.RequestTarget{
		Action:    "card",
		Actor:     domain.Coordinator,
		RequestID: requestID,
		CardID:    cardID,
	}, store.RequestQuery{})
	if err != nil {
		t.Fatalf("read card: %v", err)
	}
	card, ok := raw.(domain.RequestCard)
	if !ok {
		t.Fatalf("expected domain.RequestCard, got %T", raw)
	}
	return card
}

func runMoveReviewPausedBeforeLock(
	t *testing.T,
	env *epicGoalAppEnv,
	key string,
	whileLocked func(ctx context.Context),
) (store.Result, error) {
	t.Helper()
	unlock, err := env.workspaces.LockProjectRootForTest(t.Context(), env.repoDir)
	if err != nil {
		t.Fatalf("lock project root: %v", err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			unlock()
		}
	}()

	beforeLock := make(chan struct{})
	env.workspaces.SetBeforeMutateLockHookForTest(func(target store.RequestTarget) {
		if target.Action == "move" {
			close(beforeLock)
		}
	})
	defer env.workspaces.SetBeforeMutateLockHookForTest(nil)

	type outcome struct {
		res store.Result
		err error
	}
	done := make(chan outcome, 1)
	moveTarget := store.RequestTarget{
		Action:    "move",
		Actor:     env.cardID,
		RequestID: env.requestID,
		CardID:    env.cardID,
	}
	moveIn := store.RequestInput{
		State:           "review",
		ExpectedVersion: 2,
		Revision:        env.rev,
	}
	go func() {
		res, moveErr := env.workspaces.MutateRequest(t.Context(), moveTarget, key, moveIn)
		done <- outcome{res: res, err: moveErr}
	}()

	select {
	case <-beforeLock:
	case got := <-done:
		t.Fatalf("MutateRequest exited before reaching lock hook: res=%+v err=%v", got.res, got.err)
	}
	if whileLocked != nil {
		whileLocked(t.Context())
	}
	unlock()
	unlocked = true

	got := <-done
	return got.res, got.err
}

func assertAppCardUnchangedInDevelopment(t *testing.T, env *epicGoalAppEnv) {
	t.Helper()
	card := readAppTestCard(t, env.store, env.requestID, env.cardID)
	if card.State != "development" || card.Version != 2 || card.Revision != "" {
		t.Fatalf("expected card untouched in development v2, got %+v", card)
	}
}

func assertAppCardReviewedV3(t *testing.T, env *epicGoalAppEnv, card domain.RequestCard) {
	t.Helper()
	if card.State != "review" || card.Version != 3 || card.Revision != env.rev {
		t.Fatalf("expected review card at v3 with rev %s, got %+v", env.rev, card)
	}
}

func assertAppConflictErr(t *testing.T, err error, wantMessage string) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("expected conflict error, got %v", err)
	}
	if wantMessage != "" && domErr.Message != wantMessage {
		t.Fatalf("expected conflict message %q, got %q", wantMessage, domErr.Message)
	}
}

func testReplayTakesPrecedenceOverBindingDrift(t *testing.T) {
	env := setupEpicGoalAppMoveEnv(t, true)
	key := uuid.NewV4().String()
	res, err := runMoveReviewPausedBeforeLock(t, env, key, func(ctx context.Context) {
		// A duplicate call with the same idempotency key completes under v1
		// before v2 is approved and the lock is released.
		if _, commitErr := env.store.MutateRequestVerified(ctx, store.RequestTarget{
			Action:    "move",
			Actor:     env.cardID,
			RequestID: env.requestID,
			CardID:    env.cardID,
		}, key, store.RequestInput{
			State:           "review",
			ExpectedVersion: 2,
			Revision:        env.rev,
		}, &store.RequestCommitGuard{
			ExpectedEpicGoalBinding: &store.EpicGoalBindingSnapshot{
				Linked:          true,
				GoalID:          env.goalID,
				ApprovedVersion: 1,
			},
		}); commitErr != nil {
			t.Errorf("commit duplicate receipt at v1: %v", commitErr)
		}
		reviseEpicGoalToV2(t, env.store, env.projectID, env.goalID, true)
	})
	if err != nil {
		t.Fatalf("expected idempotent replay to succeed despite v1->v2 drift, got %v", err)
	}
	if res.Status != 200 {
		t.Fatalf("expected status 200 replay, got %d", res.Status)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		t.Fatal(err)
	}
	assertAppCardReviewedV3(t, env, card)
}

// TestRequestWorkspacesMutateRequestEpicGoalBindingAcrossLock covers the
// two-phase prepare-around-lockPath flow in RequestWorkspaces.MutateRequest:
// if a claimless move (development -> review) prepares under v1 and the owner
// approves v2 (or links and approves a previously unlinked request) while
// lockPath waits without touching the card or workspace, the second prepare
// must not overwrite the initial EpicGoalBinding and accept the stale v1
// submission under v2.
func TestRequestWorkspacesMutateRequestEpicGoalBindingAcrossLock(t *testing.T) {
	t.Run("linked_v1_to_v2_rejected_with_conflict", func(t *testing.T) {
		env := setupEpicGoalAppMoveEnv(t, true)
		_, err := runMoveReviewPausedBeforeLock(t, env, uuid.NewV4().String(), func(context.Context) {
			reviseEpicGoalToV2(t, env.store, env.projectID, env.goalID, true)
		})
		assertAppConflictErr(t, err, "")
		assertAppCardUnchangedInDevelopment(t, env)
	})

	t.Run("unlinked_to_linked_approved_rejected_with_conflict", func(t *testing.T) {
		env := setupEpicGoalAppMoveEnv(t, false)
		_, err := runMoveReviewPausedBeforeLock(t, env, uuid.NewV4().String(), func(context.Context) {
			createAndApproveEpicGoalV1(t, env.store, env.projectID, env.requestID)
		})
		assertAppConflictErr(t, err, "")
		assertAppCardUnchangedInDevelopment(t, env)
	})

	t.Run("replay_takes_precedence_over_binding_drift", testReplayTakesPrecedenceOverBindingDrift)

	t.Run("second_prepare_error_takes_precedence", func(t *testing.T) {
		env := setupEpicGoalAppMoveEnv(t, true)
		_, err := runMoveReviewPausedBeforeLock(t, env, uuid.NewV4().String(), func(context.Context) {
			reviseEpicGoalToV2(t, env.store, env.projectID, env.goalID, false)
		})
		assertAppConflictErr(t, err, "owner approval of current epic goal version required")
		assertAppCardUnchangedInDevelopment(t, env)
	})

	t.Run("ordinary_v3_succeeds_across_lock", func(t *testing.T) {
		env := setupEpicGoalAppMoveEnv(t, false)
		res, err := runMoveReviewPausedBeforeLock(t, env, uuid.NewV4().String(), nil)
		if err != nil {
			t.Fatalf("expected ordinary v3 move to succeed across lock, got %v", err)
		}
		if res.Status != 200 {
			t.Fatalf("expected status 200, got %d", res.Status)
		}
		assertAppCardReviewedV3(t, env, readAppTestCard(t, env.store, env.requestID, env.cardID))
	})
}
