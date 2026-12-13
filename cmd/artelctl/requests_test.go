package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runCLIGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test repository.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initCLIGitRepo(t *testing.T, dir string) string {
	t.Helper()
	runCLIGit(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, dir, "add", "base.txt")
	runCLIGit(t, dir, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "base")
	return runCLIGit(t, dir, "rev-parse", "HEAD")
}

func assertCLICloseAndOutcome(t *testing.T, h *cliResultHarness, baseSHA string, started domain.Request, card domain.RequestCard, runAgent func(...string) string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, "change.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLIGit(t, started.Workspace.Path, "add", "change.txt")
	runCLIGit(t, started.Workspace.Path, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "implement")
	commitSHA := runCLIGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	devPath := filepath.Join(h.home, "private", card.ID+".json")
	prevAgentFile := os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h.call(t, 0, "requests", "credential", "--request", started.ID, "--participant", card.ID, "--output", devPath)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", prevAgentFile)
	runDev := func(args ...string) string {
		t.Helper()
		var devOut, devErr bytes.Buffer
		full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--agent-file", devPath)...)
		if code := run(full, &devOut, &devErr); code != 0 {
			t.Fatalf("developer %v exit %d: %s", args, code, devErr.String())
		}
		return devOut.String()
	}
	runDev("move", "--card", card.ID, "--state", "development", "--expected-version", "1")
	runDev("move", "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", commitSHA)
	var badOut, badErr bytes.Buffer
	if code := run([]string{"requests", "move", "--endpoint", h.endpoint, "--agent-file", devPath, "--card", card.ID, "--state", "done", "--expected-version", "3", "--reason", "self accept"}, &badOut, &badErr); code != 1 {
		t.Fatalf("expected developer self-accept to fail, got code=%d out=%s err=%s", code, badOut.String(), badErr.String())
	}
	runAgent("move", "--card", card.ID, "--state", "done", "--expected-version", "3", "--reason", "verified commit")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"requests", "close", "--endpoint", h.endpoint, "--revision", baseSHA, "--verification", "base only"}, &stdout, &stderr); code != 1 {
		t.Fatalf("expected close on baseSHA to fail, got code=%d out=%s err=%s", code, stdout.String(), stderr.String())
	}
	closedJSON := runAgent("close", "--revision", commitSHA, "--verification", "verified via CLI")
	var closed domain.Request
	if err := json.Unmarshal([]byte(closedJSON), &closed); err != nil || closed.Workspace == nil || closed.Result == nil || closed.Result.Revision != commitSHA {
		t.Fatalf("unexpected closed request: %s (%v)", closedJSON, err)
	}
	outcomeJSON := runAgent("result")
	var outcome domain.RequestOutcome
	if err := json.Unmarshal([]byte(outcomeJSON), &outcome); err != nil || outcome.Workspace == nil || *outcome.Workspace != *started.Workspace || outcome.Result == nil || outcome.Result.Revision != commitSHA {
		t.Fatalf("unexpected outcome after close: %s (%v)", outcomeJSON, err)
	}
	if head := runCLIGit(t, h.project.RootPath, "rev-parse", "HEAD"); head != baseSHA {
		t.Fatalf("project root HEAD changed: got %s want %s", head, baseSHA)
	}
	if status := runCLIGit(t, h.project.RootPath, "status", "--porcelain"); status != "" {
		t.Fatalf("project root dirtied: %q", status)
	}
}

func TestRequestsCLIThroughDaemon(t *testing.T) {
	h := newCLIResultHarness(t)
	baseSHA := initCLIGitRepo(t, h.project.RootPath)

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--goal", "Local change")
	var r domain.Request
	if err := json.Unmarshal([]byte(created), &r); err != nil || r.Goal != "Local change" || r.Workspace != nil {
		t.Fatal(created)
	}
	path := filepath.Join(h.home, "private", "coordinator.json")
	out, diag := h.call(t, 0, "requests", "credential", "--request", r.ID, "--participant", "coordinator", "--output", path)
	if strings.Contains(out+diag, "token") {
		t.Fatal("credential printed")
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", path)
	var stdout, stderr bytes.Buffer
	runAgent := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		args = append(args, "--endpoint", h.endpoint)
		if code := run(append([]string{"requests"}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		return stdout.String()
	}
	if beforeShow := runAgent("show"); !strings.Contains(beforeShow, `"workspace":null`) {
		t.Fatalf("expected null workspace before start: %s", beforeShow)
	}
	startedJSON := runAgent("start")
	var started domain.Request
	if err := json.Unmarshal([]byte(startedJSON), &started); err != nil || started.Workspace == nil {
		t.Fatalf("expected workspace on start: %s (%v)", startedJSON, err)
	}
	if started.Workspace.BaseRevision != baseSHA || started.Workspace.Branch != store.RequestWorkspaceBranchPrefix+r.ID || started.Workspace.State != store.RequestWorkspaceReady {
		t.Fatalf("unexpected workspace metadata: %+v", started.Workspace)
	}
	cardJSON := runAgent("add-card", "--title", "Implement")
	var card domain.RequestCard
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil || !strings.Contains(cardJSON, "Implement") {
		t.Fatal(cardJSON)
	}
	key := uuid.NewV4().String()
	args := []string{"message", "--recipient", "owner", "--text", "Review now", "--request-id", key}
	if first := runAgent(args...); first != runAgent(args...) {
		t.Fatal("CLI replay differs")
	}
	for _, pair := range [][2]string{
		{"show", started.Workspace.Path},
		{"channel", "Review now"},
		{"result", started.Workspace.Branch},
		{"cards", "Implement"},
	} {
		if got := runAgent(pair[0]); !strings.Contains(got, pair[1]) {
			t.Fatalf("%s: %s", pair[0], got)
		}
	}
	assertCLICloseAndOutcome(t, h, baseSHA, started, card, runAgent)
}
