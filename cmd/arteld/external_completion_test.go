package main

import (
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
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type externalRestartFixture struct {
	base        string
	arteldBin   string
	artelctlBin string
	priv        string
	data        string
	tokenPath   string
	daemonEnv   []string
	daemonArgs  []string
	projectID   string
	requestID   string
}

func runTestCLI(t *testing.T, binary string, env []string, args ...string) (string, string, int) {
	t.Helper()
	// #nosec G204 -- Test-owned artelctl binary and temporary paths.
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Env = env
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return outBuf.String(), errBuf.String(), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode()
	}
	t.Fatalf("exec %s %v: %v", binary, args, err)
	return "", "", -1
}

func setupExternalRestartFixture(t *testing.T) externalRestartFixture {
	t.Helper()
	base := t.TempDir()
	arteldBin := filepath.Join(base, "arteld")
	artelctlBin := filepath.Join(base, "artelctl")
	// #nosec G204 -- Builds test binaries into a temporary directory without a shell.
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", arteldBin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build arteld: %v\n%s", err, out)
	}
	// #nosec G204 -- Builds test binaries into a temporary directory without a shell.
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", artelctlBin, "../artelctl").CombinedOutput(); err != nil {
		t.Fatalf("build artelctl: %v\n%s", err, out)
	}

	home := filepath.Join(base, "home")
	priv := filepath.Join(base, "private")
	data := filepath.Join(base, "data")
	repo := filepath.Join(base, "repo")
	for _, dir := range []string{home, priv, data, repo} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenPath := filepath.Join(priv, "owner.token")
	daemonEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"TMPDIR=" + os.TempDir(),
	}

	projID, reqID := seedBlockedRestartRequest(t, data, repo)
	return externalRestartFixture{
		base:        base,
		arteldBin:   arteldBin,
		artelctlBin: artelctlBin,
		priv:        priv,
		data:        data,
		tokenPath:   tokenPath,
		daemonEnv:   daemonEnv,
		daemonArgs:  []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath},
		projectID:   projID,
		requestID:   reqID,
	}
}

func seedBlockedRestartRequest(t *testing.T, data, repo string) (projectID, requestID string) {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(data, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	projName := "External Completion Pilot"
	projRes, err := app.New(db).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &projName,
		RootPath: &repo,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := db.MutateRequest(t.Context(), store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "Finish blocked request outside Artel",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	claim, err := db.ClaimACP(t.Context(), proj.ID)
	if err != nil || claim == nil {
		t.Fatalf("claim coordinator: %+v %v", claim, err)
	}
	if err := db.StartACPPrompt(t.Context(), claim, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishACP(t.Context(), claim, "revmux limit exhausted"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return proj.ID, req.ID
}

func mustExportCoordinatorTokenFile(t *testing.T, f externalRestartFixture, endpoint string) string {
	t.Helper()
	coordGrantPath := filepath.Join(f.priv, "coord.grant")
	_, grantErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"requests", "credential", "--endpoint", endpoint, "--token-file", f.tokenPath,
		"--request", f.requestID, "--participant", domain.Coordinator, "--output", coordGrantPath)
	if code != 0 || grantErr != "" {
		t.Fatalf("credential export failed: code=%d err=%s", code, grantErr)
	}
	grantBytes, err := local.ReadPrivateFile(coordGrantPath)
	if err != nil {
		t.Fatal(err)
	}
	var grant app.RequestCredential
	if err := json.Unmarshal(grantBytes, &grant); err != nil {
		t.Fatal(err)
	}
	coordTokenPath := filepath.Join(f.priv, "coord.token")
	if err := os.WriteFile(coordTokenPath, []byte(grant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return coordTokenPath
}

func assertDaemonStatsBeforeExternalRecord(t *testing.T, f externalRestartFixture, endpoint string) {
	t.Helper()
	beforeJSON, beforeErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"stats", "request", "--endpoint", endpoint, "--token-file", f.tokenPath, "--request", f.requestID)
	if code != 0 || beforeErr != "" {
		t.Fatalf("stats request before: code=%d err=%s", code, beforeErr)
	}
	var beforeRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(beforeJSON), &beforeRep); err != nil {
		t.Fatal(err)
	}
	if beforeRep.ExternalCompletion != nil || beforeRep.Live.Counts.BlockedAssignments != 1 || beforeRep.Flow.State != "in_progress" {
		t.Fatalf("unexpected pre-record report: ext=%+v live=%+v flow=%+v", beforeRep.ExternalCompletion, beforeRep.Live.Counts, beforeRep.Flow)
	}
	beforeText, beforeTextErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"stats", "request", "--endpoint", endpoint, "--token-file", f.tokenPath, "--request", f.requestID, "--format", "text")
	if code != 0 || beforeTextErr != "" || !strings.Contains(beforeText, "Recorded: none") || !strings.Contains(beforeText, "Blocked assignments:") {
		t.Fatalf("unexpected pre-record text: code=%d err=%s out=%s", code, beforeTextErr, beforeText)
	}
}

func recordRepeatAndConflictExternalCompletion(t *testing.T, f externalRestartFixture, endpoint, sha string) domain.ExternalCompletion {
	t.Helper()
	coordTokenPath := mustExportCoordinatorTokenFile(t, f, endpoint)
	_, deniedErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"requests", "external-completion", "--endpoint", endpoint, "--token-file", coordTokenPath,
		"--request", f.requestID, "--revision", sha, "--assistance-source", "initiator_agent")
	if code != 1 || !strings.Contains(deniedErr, "HTTP 401") {
		t.Fatalf("expected participant 401, got code=%d err=%s", code, deniedErr)
	}

	recOut, recErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"requests", "external-completion", "--endpoint", endpoint, "--token-file", f.tokenPath,
		"--request", f.requestID, "--revision", sha, "--assistance-source", "initiator_agent")
	if code != 0 || recErr != "" {
		t.Fatalf("record external completion failed: code=%d err=%s", code, recErr)
	}
	var recorded domain.ExternalCompletion
	if err := json.Unmarshal([]byte(recOut), &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Claimed.Revision != sha || recorded.Claimed.AssistanceSource != domain.ExternalAssistanceInitiatorAgent ||
		recorded.Observed.RecordedByCredential != domain.RequestOwner || recorded.Observed.RecordedAt == "" {
		t.Fatalf("unexpected recorded payload: %+v", recorded)
	}

	repOut, repErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"requests", "external-completion", "--endpoint", endpoint, "--token-file", f.tokenPath,
		"--request", f.requestID, "--revision", sha, "--assistance-source", "initiator_agent")
	if code != 0 || repErr != "" {
		t.Fatalf("identical repeat failed: code=%d err=%s", code, repErr)
	}
	var repeated domain.ExternalCompletion
	if err := json.Unmarshal([]byte(repOut), &repeated); err != nil {
		t.Fatal(err)
	}
	if repeated != recorded {
		t.Fatalf("identical repeat altered record: got %+v want %+v", repeated, recorded)
	}

	_, confErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"requests", "external-completion", "--endpoint", endpoint, "--token-file", f.tokenPath,
		"--request", f.requestID, "--revision", strings.Repeat("8", 40), "--assistance-source", "human")
	if code != 1 || !strings.Contains(confErr, "HTTP 409") {
		t.Fatalf("expected conflict 409, got code=%d err=%s", code, confErr)
	}
	return recorded
}

func assertDaemonProjectMetricsUnchangedAfterExternal(t *testing.T, f externalRestartFixture, endpoint string) {
	t.Helper()
	projJSON, projErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"stats", "project", "--endpoint", endpoint, "--token-file", f.tokenPath, "--project", f.projectID)
	if code != 0 || projErr != "" {
		t.Fatalf("stats project after restart: code=%d err=%s", code, projErr)
	}
	var projRep store.ProjectMetricsReport
	if err := json.Unmarshal([]byte(projJSON), &projRep); err != nil {
		t.Fatal(err)
	}
	if projRep.Flow.RequestsCompleted != 0 || projRep.Autonomy.CompletedRequests != 0 ||
		projRep.Autonomy.CompletedWithoutRecordedOwnerHelp != 0 || projRep.Live.Counts.BlockedRequests != 1 {
		t.Fatalf("project metrics counted external completion as autonomous/completed: flow=%+v autonomy=%+v live=%+v",
			projRep.Flow, projRep.Autonomy, projRep.Live.Counts)
	}
}

func assertDaemonStatsAfterExternalRestart(t *testing.T, f externalRestartFixture, endpoint, sha string, recorded domain.ExternalCompletion) {
	t.Helper()
	afterJSON, afterErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"stats", "request", "--endpoint", endpoint, "--token-file", f.tokenPath, "--request", f.requestID)
	if code != 0 || afterErr != "" {
		t.Fatalf("stats request after restart: code=%d err=%s", code, afterErr)
	}
	var afterRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(afterJSON), &afterRep); err != nil {
		t.Fatal(err)
	}
	if afterRep.ExternalCompletion == nil || *afterRep.ExternalCompletion != recorded {
		t.Fatalf("after restart external_completion=%+v want %+v", afterRep.ExternalCompletion, recorded)
	}
	if afterRep.Flow.State != "in_progress" || afterRep.Flow.CompletedAt != nil ||
		afterRep.Live.Counts.BlockedAssignments != 1 || len(afterRep.Live.Blocked) != 1 ||
		afterRep.Autonomy.OwnerMessages != 0 || afterRep.Autonomy.ConfirmedOperationalRecoveries != 0 ||
		afterRep.Autonomy.CompletedWithoutRecordedOwnerHelp != nil {
		t.Fatalf("after restart metrics altered: flow=%+v live=%+v autonomy=%+v", afterRep.Flow, afterRep.Live.Counts, afterRep.Autonomy)
	}

	afterText, afterTextErr, code := runTestCLI(t, f.artelctlBin, f.daemonEnv,
		"stats", "request", "--endpoint", endpoint, "--token-file", f.tokenPath, "--request", f.requestID, "--format", "text")
	if code != 0 || afterTextErr != "" {
		t.Fatalf("stats request text after restart: code=%d err=%s", code, afterTextErr)
	}
	for _, want := range []string{
		"state=in_progress",
		"blocked=1",
		"Blocked assignments:",
		"Claimed revision: " + sha,
		"Claimed assistance source: initiator_agent",
		"Observed recorded_at: " + recorded.Observed.RecordedAt,
		"Observed credential: owner (does not prove human participation)",
	} {
		if !strings.Contains(afterText, want) {
			t.Fatalf("after restart text missing %q:\n%s", want, afterText)
		}
	}
	assertDaemonProjectMetricsUnchangedAfterExternal(t, f, endpoint)
}

func TestExternalCompletionPreservesBlockAndMetricsAcrossRestart(t *testing.T) {
	f := setupExternalRestartFixture(t)
	d1 := startTestDaemon(t, f.arteldBin, f.daemonArgs, f.daemonEnv)
	endpoint1 := "http://" + d1.address
	token, err := local.ReadToken(f.tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	sha := strings.Repeat("7", 40)
	assertDaemonStatsBeforeExternalRecord(t, f, endpoint1)
	recorded := recordRepeatAndConflictExternalCompletion(t, f, endpoint1, sha)

	stopTestDaemon(t, d1, token, f.base)
	d2 := startTestDaemon(t, f.arteldBin, f.daemonArgs, f.daemonEnv)
	defer stopTestDaemon(t, d2, token, f.base)
	assertDaemonStatsAfterExternalRestart(t, f, "http://"+d2.address, sha, recorded)
}
