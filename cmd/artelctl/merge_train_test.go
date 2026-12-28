package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func runCLIMTGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	// #nosec G204 -- Test helper runs git inside t.TempDir().
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=artel@example.test",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=artel@example.test",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
}

func mustRunCLIMT(t *testing.T, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != 0 {
		t.Fatalf("artelctl %v failed code=%d err=%s", args, code, errOut.String())
	}
	return out.String()
}

func TestMergeTrainCLIEndToEndAndAgentRejection(t *testing.T) {
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runCLIMTGit(t, repo, "init", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIMTGit(t, repo, "add", "a.txt")
	runCLIMTGit(t, repo, "commit", "-m", "init")

	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dataDir, "owner.token")
	token, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ws := app.NewRequestWorkspaces(st, dataDir)
	mt := app.NewMergeTrainService(st, ws)

	srv := localtest.NewServer(t, nil)
	addr := strings.TrimPrefix(srv.URL, "https://")
	srv.Config.Handler = api.Protect(token, addr, api.New(t.Context(), st, api.WithRequestWorkspaces(ws), api.WithMergeTrain(mt)))
	endpoint := srv.URL

	projJSON := mustRunCLIMT(t, "projects", "register", "--endpoint", endpoint, "--token-file", tokenFile, "--name", "mt", "--root", repo)
	var proj domain.Project
	if err := json.Unmarshal([]byte(projJSON), &proj); err != nil {
		t.Fatal(err)
	}
	reqJSON := mustRunCLIMT(t, "requests", "create", "--endpoint", endpoint, "--token-file", tokenFile, "--project", proj.ID, "--goal", "cli mt task")
	var req domain.Request
	if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
		t.Fatal(err)
	}

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/fake-grant")
	var out, errOut bytes.Buffer
	if code := run([]string{"merge-train", "list", "--endpoint", endpoint, "--token-file", tokenFile, "--project", proj.ID}, &out, &errOut); code == 0 {
		t.Fatalf("expected agent credential env rejection, got code=0 out=%s", out.String())
	} else if !strings.Contains(strings.ToLower(errOut.String()), "owner") && !strings.Contains(strings.ToLower(errOut.String()), "credential") {
		t.Fatalf("expected agent credential rejection error, got stderr=%q", errOut.String())
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")

	enqJSON := mustRunCLIMT(t, "merge-train", "enqueue", "--endpoint", endpoint, "--token-file", tokenFile, "--project", proj.ID, "--request", req.ID, "--request-id", uuid.NewV4().String())
	var det domain.MergeTrainItemDetail
	if err := json.Unmarshal([]byte(enqJSON), &det); err != nil {
		t.Fatal(err)
	}
	listText := mustRunCLIMT(t, "merge-train", "list", "--endpoint", endpoint, "--token-file", tokenFile, "--project", proj.ID, "--format", "text")
	if !strings.Contains(listText, det.Item.ID) || !strings.Contains(listText, "timings(") {
		t.Fatalf("unexpected list text output: %s", listText)
	}
	showText := mustRunCLIMT(t, "merge-train", "show", "--endpoint", endpoint, "--token-file", tokenFile, "--item", det.Item.ID, "--format", "text")
	if !strings.Contains(showText, "Timings (ms):") {
		t.Fatalf("unexpected show text output: %s", showText)
	}
	cancelJSON := mustRunCLIMT(t, "merge-train", "cancel", "--endpoint", endpoint, "--token-file", tokenFile, "--item", det.Item.ID, "--expected-version", "1", "--reason", "cli test")
	var cancelled domain.MergeTrainItemDetail
	if err := json.Unmarshal([]byte(cancelJSON), &cancelled); err != nil || cancelled.Item.State != domain.MergeTrainStateCancelled {
		t.Fatalf("expected cancelled item, got %+v err=%v", cancelled.Item, err)
	}
	_ = http.StatusOK
}

func TestCLIMergeTrainEnqueueRejectsNonPositiveApprovalVersion(t *testing.T) {
	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	groupID := uuid.NewV4().String()
	itemID := uuid.NewV4().String()
	intentID := uuid.NewV4().String()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"request_negative", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--approval-version=-1"}},
		{"request_zero", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--approval-version=0"}},
		{"group_negative", []string{"merge-train", "enqueue", "--project", projID, "--group", groupID, "--approval-version=-2"}},
		{"group_zero", []string{"merge-train", "enqueue", "--project", projID, "--group", groupID, "--approval-version=0"}},
		{"request_empty_target_branch", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--target-branch="}},
		{"group_empty_target_branch", []string{"merge-train", "enqueue", "--project", projID, "--group", groupID, "--target-branch="}},
		{"request_empty_final_profile", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--final-check-profile="}},
		{"enqueue_request_and_empty_group", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--group="}},
		{"enqueue_group_and_empty_request", []string{"merge-train", "enqueue", "--project", projID, "--group", groupID, "--request="}},
		{"enqueue_empty_request_id", []string{"merge-train", "enqueue", "--project", projID, "--request", reqID, "--request-id="}},
		{"list_empty_project", []string{"merge-train", "list", "--project="}},
		{"list_empty_target_branch", []string{"merge-train", "list", "--target-branch="}},
		{"list_empty_token_file", []string{"merge-train", "list", "--token-file="}},
		{"approval_empty_reason", []string{"merge-train", "approval", "--item", itemID, "--expected-version", "1", "--approval-version", "2", "--reason="}},
		{"resolve_empty_mr_id", []string{"merge-train", "resolve", "--item", itemID, "--intent", intentID, "--expected-version", "1", "--resolution", "confirm_succeeded", "--reason", "ok", "--mr-id="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := run(tc.args, &out, &errOut); code != 2 {
				t.Fatalf("expected usage exit code 2 for %s, got %d (out=%q err=%q)", tc.name, code, out.String(), errOut.String())
			}
			if strings.TrimSpace(errOut.String()) == "" {
				t.Fatalf("expected validation error on stderr for %s", tc.name)
			}
		})
	}
}
