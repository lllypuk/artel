package app_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

func runActivityAppGit(t *testing.T, dir string, args ...string) string {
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

func setupActivityAppEnv(t *testing.T) (*store.Store, *app.RequestWorkspaces, string, string, string, string) {
	t.Helper()
	baseTmp := t.TempDir()
	dataDir := filepath.Join(baseTmp, "data")
	repoDir := filepath.Join(baseTmp, "repo")
	for _, dir := range []string{dataDir, repoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	runActivityAppGit(t, repoDir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "seed.txt"), []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runActivityAppGit(t, repoDir, "add", "seed.txt")
	runActivityAppGit(t, repoDir, "commit", "-q", "-m", "initial")

	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, dataDir)
	svc := app.New(s)

	projName := "ActivityProj"
	pRes, err := svc.Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(pRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	rRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "Observe worktree"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(rRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: req.ID},
		uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	binding, found, err := s.RequestWorkspace(t.Context(), req.ID)
	if err != nil || !found {
		t.Fatalf("expected ready workspace, found=%v err=%v", found, err)
	}
	return s, ws, repoDir, proj.ID, req.ID, binding.WorktreePath
}

func observeWhileProjectLocked(t *testing.T, ws *app.RequestWorkspaces, repoDir, reqID string) app.RequestWorkspaceFilesSnapshot {
	t.Helper()
	ctx := t.Context()
	unlock, err := ws.LockProject(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan app.RequestWorkspaceFilesSnapshot, 1)
	errCh := make(chan error, 1)
	go func() {
		snap, oErr := ws.ObserveRequestFiles(ctx, reqID)
		if oErr != nil {
			errCh <- oErr
			return
		}
		done <- snap
	}()
	select {
	case err := <-errCh:
		t.Fatal(err)
	case snap := <-done:
		return snap
	case <-time.After(2 * time.Second):
		t.Fatal("ObserveRequestFiles blocked on held per-project mutation lock")
	}
	return app.RequestWorkspaceFilesSnapshot{}
}

func TestObserveRequestFilesDoesNotBlockOnProjectLockAndDetectsDrift(t *testing.T) {
	s, ws, repoDir, projID, reqID, wtPath := setupActivityAppEnv(t)
	ctx := t.Context()

	if err := os.WriteFile(filepath.Join(wtPath, "live.go"), []byte("package p\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	eventsBefore, err := s.RequestEvents(ctx, store.RequestEventQuery{RequestID: reqID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}

	snap := observeWhileProjectLocked(t, ws, repoDir, reqID)
	if !snap.Available || snap.Incomplete || !slices.Equal(snap.Files, []string{"live.go"}) {
		t.Fatalf("unexpected active snapshot: %+v", snap)
	}
	eventsAfter, err := s.RequestEvents(ctx, store.RequestEventQuery{RequestID: reqID, Limit: 50})
	if err != nil || len(eventsAfter.Events) != len(eventsBefore.Events) {
		t.Fatalf("request history changed during read: before=%d after=%d err=%v", len(eventsBefore.Events), len(eventsAfter.Events), err)
	}

	assertUnavailableActivityCase(t, ws, reqID, worktree.ActivityOptions{MaxBytes: 4}, "output_limit_exceeded")
	assertUnavailableActivityCase(t, ws, reqID, worktree.ActivityOptions{Timeout: time.Nanosecond}, "timeout")

	// Binding drift during read: project root changed while ObserveActivity is mid-flight -> unavailable binding_changed.
	otherRoot := t.TempDir()
	svc := app.New(s)
	assertUnavailableActivityCase(t, ws, reqID, worktree.ActivityOptions{
		AfterReadHook: func() {
			if _, e := svc.Execute(ctx, uuid.NewV4().String(), "PATCH", "/v1/projects/"+projID, app.Command{
				Action: app.EditProject, ProjectID: projID, RootPath: &otherRoot, ExpectedVersion: 1,
			}); e != nil {
				t.Errorf("edit project root during read: %v", e)
			}
		},
	}, "binding_changed")
}

func assertUnavailableActivityCase(t *testing.T, ws *app.RequestWorkspaces, reqID string, opts worktree.ActivityOptions, wantReason string) {
	t.Helper()
	snap, err := ws.ObserveRequestFilesWithOptionsForTest(t.Context(), reqID, opts)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Available || snap.UnavailableReason != wantReason || len(snap.Files) != 0 {
		t.Fatalf("expected unavailable reason %q, got %+v", wantReason, snap)
	}
}
