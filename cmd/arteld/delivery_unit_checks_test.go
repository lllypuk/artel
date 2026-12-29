package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type realProcessCheckFixture struct {
	t             *testing.T
	base          string
	home          string
	dataDir       string
	tokenFile     string
	arteldBin     string
	artelctlBin   string
	adapterMarker string
	coordHome     string
	devHome       string
	adapterBin    string
}

type seededProject struct {
	id         string
	repoDir    string
	baseRev    string
	dirtyFile  string
	dirtyValue string
	reqA       string
	reqB       string
}

func setupRealProcessCheckFixture(t *testing.T) *realProcessCheckFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	binDir := filepath.Join(base, "bin")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	for _, d := range []string{home, binDir, coordHome, devHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	arteldBin := filepath.Join(binDir, "arteld")
	artelctlBin := filepath.Join(binDir, "artelctl")
	buildTestDaemon(t, arteldBin, base)
	buildGoBinary(t, artelctlBin, "../artelctl", base)

	adapterMarker := filepath.Join(base, "adapter.ran")
	adapterBin := writeProcessScript(t, binDir, "fake-adapter.sh", `printf ran >> "`+adapterMarker+`"`)

	return &realProcessCheckFixture{
		t:             t,
		base:          base,
		home:          home,
		dataDir:       filepath.Join(base, "data"),
		tokenFile:     filepath.Join(base, "private", "owner.token"),
		arteldBin:     arteldBin,
		artelctlBin:   artelctlBin,
		adapterMarker: adapterMarker,
		coordHome:     coordHome,
		devHome:       devHome,
		adapterBin:    adapterBin,
	}
}

func buildGoBinary(t *testing.T, outPath, pkg, scope string) {
	t.Helper()
	if pkg == "../artelctl" && reuseCachedTestBinary("artelctl", outPath, scope) {
		return
	}
	if pkg == "." && reuseCachedTestBinary("arteld", outPath, scope) {
		return
	}
	// #nosec G204 -- Fixed local go build of workspace binaries into temp dir.
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags", "-X github.com/lllypuk/artel/internal/local.ownerLockBase="+scope, "-o", outPath, pkg)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, out)
	}
}

func writeProcessScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	// #nosec G306 -- Test-owned executable fixture script in private temp dir.
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func runProcessGit(t *testing.T, repoDir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git binary on test-owned temp repo.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoDir}, args...)...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + repoDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Artel Test",
		"GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=Artel Test",
		"GIT_COMMITTER_EMAIL=test@example.invalid",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *realProcessCheckFixture) seedTwoCompletedRequestsProject(name string, reviewMode domain.ReviewMode, fileA, fileB string) seededProject {
	f.t.Helper()
	repoDir := filepath.Join(f.base, "repo-"+name)
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	runProcessGit(f.t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("base\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	runProcessGit(f.t, repoDir, "add", "README.md")
	runProcessGit(f.t, repoDir, "commit", "-m", "initial")
	baseRev := runProcessGit(f.t, repoDir, "rev-parse", "HEAD")

	if err := os.MkdirAll(f.dataDir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	s, err := store.Open(f.t.Context(), filepath.Join(f.dataDir, "artel.sqlite"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	projRes, err := app.New(s).Execute(f.t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &name, RootPath: &repoDir, ReviewMode: &reviewMode,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		f.t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, f.dataDir)
	if reviewMode == domain.ReviewModeRevmux {
		ws.SetReviewPolicies(map[string]store.ReviewPolicy{
			proj.ID: {InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3},
		})
	}
	reqA := f.closeSeededRequest(s, ws, proj.ID, reviewMode, "Request A", fileA, "content-a\n")
	reqB := f.closeSeededRequest(s, ws, proj.ID, reviewMode, "Request B", fileB, "content-b\n")

	dirtyFile := filepath.Join(repoDir, "owner-dirty.txt")
	dirtyValue := "owner uncommitted work\n"
	if err := os.WriteFile(dirtyFile, []byte(dirtyValue), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return seededProject{
		id:         proj.ID,
		repoDir:    repoDir,
		baseRev:    baseRev,
		dirtyFile:  dirtyFile,
		dirtyValue: dirtyValue,
		reqA:       reqA,
		reqB:       reqB,
	}
}

func (f *realProcessCheckFixture) closeSeededRequest(s *store.Store, ws *app.RequestWorkspaces, projectID string, mode domain.ReviewMode, goal, relFile, content string) string {
	f.t.Helper()
	ctx := f.t.Context()
	createdRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projectID, Goal: goal,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(createdRes.Body, &req); err != nil {
		f.t.Fatal(err)
	}
	startedRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		f.t.Fatal(err)
	}
	var started domain.Request
	if err := json.Unmarshal(startedRes.Body, &started); err != nil {
		f.t.Fatal(err)
	}
	cardRes, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
		Title: "Implement " + goal,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		f.t.Fatal(err)
	}
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: 1,
	}); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, relFile), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	runProcessGit(f.t, started.Workspace.Path, "add", relFile)
	runProcessGit(f.t, started.Workspace.Path, "commit", "-m", goal)
	rev := runProcessGit(f.t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: 2, Revision: rev,
	}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified",
	}); err != nil {
		f.t.Fatal(err)
	}
	if mode == domain.ReviewModeRevmux {
		if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
			Revision: rev, Verification: "checks passed",
		}); err != nil {
			f.t.Fatal(err)
		}
		claimed, err := s.ClaimReview(ctx, projectID, 3)
		if err != nil || claimed == nil {
			f.t.Fatalf("claim review: %+v err=%v", claimed, err)
		}
		exitCode := 0
		if _, err := s.FinishReview(ctx, claimed, store.ReviewFinish{
			State:      domain.RequestReviewPassed,
			ExitCode:   &exitCode,
			GatePassed: true,
			Sources:    &domain.RequestReviewSources{Expected: 1, Reported: 1, Degraded: []string{}},
			Findings:   []domain.RequestReviewFinding{},
		}, 3); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
		Revision: rev, Verification: "verified locally", Summary: "Completed " + goal,
	}); err != nil {
		f.t.Fatal(err)
	}
	return req.ID
}

func (f *realProcessCheckFixture) writeACPConfig(name string, projects map[string]*acp.DeliveryChecksConfig) string {
	f.t.Helper()
	acpProjects := make(map[string]acp.Project, len(projects))
	for projectID, checks := range projects {
		acpProjects[projectID] = acp.Project{
			Coordinator:    acp.Profile{Command: []string{f.adapterBin}, Home: f.coordHome, Model: "test-coord"},
			Developer:      acp.Profile{Command: []string{f.adapterBin}, Home: f.devHome, Model: "test-dev"},
			DeliveryChecks: checks,
		}
	}
	cfg := acp.Config{
		Artelctl:           f.artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects:           acpProjects,
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		f.t.Fatal(err)
	}
	path := filepath.Join(f.base, "private", name)
	if err := local.WritePrivateFile(path, data, false); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *realProcessCheckFixture) startRealDaemon(acpConfigPath string) (endpoint string, stop func()) {
	f.t.Helper()
	args := []string{
		"--data-dir", f.dataDir,
		"--token-file", f.tokenFile,
		"--listen", "127.0.0.1:0",
	}
	if acpConfigPath != "" {
		args = append(args, "--acp-config", acpConfigPath)
	}
	// #nosec G204 -- Test-built arteld binary with isolated temporary paths.
	cmd := exec.CommandContext(context.Background(), f.arteldBin, args...)
	cmd.Env = []string{
		"HOME=" + f.home,
		"XDG_CONFIG_HOME=" + filepath.Join(f.home, "config"),
		"XDG_DATA_HOME=" + filepath.Join(f.home, "data"),
		"PATH=" + os.Getenv("PATH"),
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	lineCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		if scanner.Scan() {
			lineCh <- strings.TrimSpace(scanner.Text())
		}
		close(lineCh)
	}()
	var listenLine string
	select {
	case listenLine = <-lineCh:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.t.Fatalf("real arteld startup timed out; stderr=%s", stderr.String())
	}
	addr, ok := strings.CutPrefix(listenLine, "arteld: listening ")
	if !ok || addr == "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		f.t.Fatalf("unexpected arteld listening line %q; stderr=%s", listenLine, stderr.String())
	}
	stop = func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		select {
		case waitErr := <-waitCh:
			if waitErr != nil {
				f.t.Fatalf("arteld exited with error: %v stderr=%s", waitErr, stderr.String())
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			waitErr := <-waitCh
			f.t.Fatalf("arteld did not stop cleanly on SIGTERM (kill wait=%v); stderr=%s", waitErr, stderr.String())
		}
	}
	return "https://" + addr, stop
}

func (f *realProcessCheckFixture) runCLI(endpoint string, args ...string) (string, string, int) {
	f.t.Helper()
	fullArgs := append(append([]string{}, args...), "--endpoint", endpoint, "--token-file", f.tokenFile)
	// #nosec G204 -- Test-built artelctl binary targeting isolated loopback daemon.
	cmd := exec.CommandContext(f.t.Context(), f.artelctlBin, fullArgs...)
	cmd.Env = []string{
		"HOME=" + f.home,
		"XDG_CONFIG_HOME=" + filepath.Join(f.home, "config"),
		"XDG_DATA_HOME=" + filepath.Join(f.home, "data"),
		"PATH=" + os.Getenv("PATH"),
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return stdout.String(), stderr.String(), exitErr.ExitCode()
	}
	f.t.Fatalf("artelctl %v failed to start: %v", args, err)
	return "", "", -1
}

func (f *realProcessCheckFixture) createAndPrepareSinglePR(endpoint string, proj seededProject) (string, domain.DeliveryUnitDetail) {
	f.t.Helper()
	out, stderr, code := f.runCLI(endpoint,
		"delivery-groups", "create",
		"--project", proj.id,
		"--selection", "request_list",
		"--mode", "single_pr",
		"--request", proj.reqA,
		"--request", proj.reqB,
	)
	if code != 0 {
		f.t.Fatalf("delivery-groups create failed (code=%d): %s", code, stderr)
	}
	var created domain.DeliveryGroupDetail
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		f.t.Fatalf("decode create group: %v\n%s", err, out)
	}
	prepOut, prepErr, prepCode := f.runCLI(endpoint, "delivery-groups", "prepare", "--group", created.Group.ID)
	if prepCode != 0 {
		f.t.Fatalf("delivery-groups prepare failed (code=%d): %s", prepCode, prepErr)
	}
	var prep app.PrepareDeliveryGroupReport
	if err := json.Unmarshal([]byte(prepOut), &prep); err != nil || len(prep.Group.Units) != 1 {
		f.t.Fatalf("decode prepare report: %v\n%s", err, prepOut)
	}
	return created.Group.ID, prep.Group.Units[0]
}

func assertOwnerRepoUntouched(t *testing.T, proj seededProject) {
	t.Helper()
	if head := runProcessGit(t, proj.repoDir, "rev-parse", "refs/heads/main"); head != proj.baseRev {
		t.Fatalf("owner main moved: got %s want %s", head, proj.baseRev)
	}
	data, err := os.ReadFile(proj.dirtyFile)
	if err != nil || string(data) != proj.dirtyValue {
		t.Fatalf("owner dirty file changed: got %q want %q (err=%v)", string(data), proj.dirtyValue, err)
	}
}

func (f *realProcessCheckFixture) mustVerifyUnit(endpoint, groupID, unitID string, expectedVersion int64, requestID string) (string, domain.DeliveryUnitDetail) {
	f.t.Helper()
	args := []string{
		"delivery-groups", "verify",
		"--group", groupID, "--unit", unitID,
		"--expected-version", strconv.FormatInt(expectedVersion, 10),
	}
	if requestID != "" {
		args = append(args, "--request-id", requestID)
	}
	out, stderr, code := f.runCLI(endpoint, args...)
	if code != 0 {
		f.t.Fatalf("delivery-groups verify failed (code=%d): %s", code, stderr)
	}
	var detail domain.DeliveryUnitDetail
	if err := json.Unmarshal([]byte(out), &detail); err != nil {
		f.t.Fatalf("decode verified unit: %v\n%s", err, out)
	}
	return out, detail
}

func (f *realProcessCheckFixture) assertVerifyConflict(endpoint, groupID, unitID string, expectedVersion int64, label string) {
	f.t.Helper()
	_, stderr, code := f.runCLI(endpoint,
		"delivery-groups", "verify",
		"--group", groupID, "--unit", unitID,
		"--expected-version", strconv.FormatInt(expectedVersion, 10),
	)
	if code != 1 || !strings.Contains(stderr, "409") {
		f.t.Fatalf("%s must fail closed with 409/exit 1, got code=%d stderr=%q", label, code, stderr)
	}
}

func assertUnitVerificationState(t *testing.T, unit domain.DeliveryUnitDetail, wantChecksPassed, wantSatisfied bool, wantBase, wantHead string) {
	t.Helper()
	ev := unit.Verification.MatchedEvidence
	if unit.Verification.Satisfied != wantSatisfied || ev == nil || ev.ChecksPassed != wantChecksPassed {
		t.Fatalf("unexpected verification outcome (want checks=%t satisfied=%t): %+v", wantChecksPassed, wantSatisfied, unit.Verification)
	}
	if ev.BaseRevision != wantBase || ev.HeadRevision != wantHead {
		t.Fatalf("verification bound to wrong SHA pair: got (%s,%s) want (%s,%s)", ev.BaseRevision, ev.HeadRevision, wantBase, wantHead)
	}
}

func TestRealArteldDeliveryUnitChecksEndToEnd(t *testing.T) {
	// Observable failure: unit tests wire WithDeliveryUnitCheckRunner directly,
	// so they would miss broken arteld startup wiring, CLI verify flag regressions,
	// foreign-project check leakage, review_required bypass, or owner checkout drift.
	fx := setupRealProcessCheckFixture(t)
	coordProj := fx.seedTwoCompletedRequestsProject("coord", domain.ReviewModeCoordinator, "a.txt", "b.txt")
	revmuxProj := fx.seedTwoCompletedRequestsProject("revmux", domain.ReviewModeRevmux, "r1.txt", "r2.txt")

	checksDir := filepath.Join(fx.base, "checks")
	if err := os.MkdirAll(checksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	countFile := filepath.Join(checksDir, "pass.count")
	seenHeadFile := filepath.Join(checksDir, "seen.head")
	foreignMarker := filepath.Join(checksDir, "foreign.ran")
	const outputMarker = "DO_NOT_STORE_CHECK_STDOUT_42"

	passScript := writeProcessScript(t, checksDir, "pass-coord.sh", `
set -eu
test -f a.txt
test -f b.txt
git rev-parse HEAD > "`+seenHeadFile+`"
printf '1\n' >> "`+countFile+`"
printf '%s\n' "`+outputMarker+`"
printf '%s\n' "`+outputMarker+`" >&2
`)
	passRevmuxScript := writeProcessScript(t, checksDir, "pass-revmux.sh", `
set -eu
test -f r1.txt
test -f r2.txt
`)
	failScript := writeProcessScript(t, checksDir, "fail-coord.sh", `exit 4`)
	foreignScript := writeProcessScript(t, checksDir, "foreign.sh", `printf ran >> "`+foreignMarker+`"`)

	// 1. Unconfigured arteld (no --acp-config): create/prepare work, verify fails closed (HTTP 409 / exit 1).
	ep1, stop1 := fx.startRealDaemon("")
	coordGroupID, coordUnit := fx.createAndPrepareSinglePR(ep1, coordProj)
	revmuxGroupID, revmuxUnit := fx.createAndPrepareSinglePR(ep1, revmuxProj)
	fx.assertVerifyConflict(ep1, coordGroupID, coordUnit.Unit.ID, coordUnit.Unit.Version, "unconfigured verify")
	stop1()

	// 2. Foreign project configured in --acp-config: target project still fails closed with zero script runs.
	foreignCfg := fx.writeACPConfig("acp-foreign.json", map[string]*acp.DeliveryChecksConfig{
		uuid.NewV4().String(): {
			Default:        "smoke",
			TimeoutSeconds: 15,
			Checks:         map[string]acp.DeliveryCheck{"smoke": {Command: []string{foreignScript}}},
		},
	})
	ep2, stop2 := fx.startRealDaemon(foreignCfg)
	fx.assertVerifyConflict(ep2, coordGroupID, coordUnit.Unit.ID, coordUnit.Unit.Version, "foreign-project verify")
	if _, err := os.Stat(foreignMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign project check script must not execute; stat err=%v", err)
	}
	stop2()

	// 3. Configured passing checks for both projects: verify saves ChecksPassed=true,
	// replays idempotently without re-running, rejects client success flags, keeps
	// external delivery disabled, and keeps review_required unit awaiting_verification.
	passCfg := fx.writeACPConfig("acp-pass.json", map[string]*acp.DeliveryChecksConfig{
		coordProj.id: {
			Default:        "smoke",
			TimeoutSeconds: 15,
			Checks:         map[string]acp.DeliveryCheck{"smoke": {Command: []string{passScript}}},
		},
		revmuxProj.id: {
			Default:        "smoke",
			TimeoutSeconds: 15,
			Checks:         map[string]acp.DeliveryCheck{"smoke": {Command: []string{passRevmuxScript}}},
		},
	})
	ep3, stop3 := fx.startRealDaemon(passCfg)
	_, _, badFlagCode := fx.runCLI(ep3,
		"delivery-groups", "verify",
		"--group", coordGroupID, "--unit", coordUnit.Unit.ID,
		"--expected-version", strconv.FormatInt(coordUnit.Unit.Version, 10),
		"--checks-passed",
	)
	if badFlagCode != 2 {
		t.Fatalf("CLI verify must reject client success flags with exit 2, got %d", badFlagCode)
	}

	verifyKey := uuid.NewV4().String()
	verifyOut, passedUnit := fx.mustVerifyUnit(ep3, coordGroupID, coordUnit.Unit.ID, coordUnit.Unit.Version, verifyKey)
	if strings.Contains(verifyOut, outputMarker) {
		t.Fatalf("raw check output leaked into verify JSON response: %s", verifyOut)
	}
	assertUnitVerificationState(t, passedUnit, true, true, coordProj.baseRev, coordUnit.Unit.AssembledRevision)
	// #nosec G304 -- Test-owned temporary marker file path.
	seenHead, err := os.ReadFile(seenHeadFile)
	if err != nil || strings.TrimSpace(string(seenHead)) != coordUnit.Unit.AssembledRevision {
		t.Fatalf("real arteld check saw HEAD=%q want %q (err=%v)", strings.TrimSpace(string(seenHead)), coordUnit.Unit.AssembledRevision, err)
	}

	// Idempotent replay with same --request-id must not execute check script a second time.
	replayOut, _ := fx.mustVerifyUnit(ep3, coordGroupID, coordUnit.Unit.ID, coordUnit.Unit.Version, verifyKey)
	if strings.TrimSpace(replayOut) != strings.TrimSpace(verifyOut) {
		t.Fatalf("idempotent replay mismatch: got=%s want=%s", replayOut, verifyOut)
	}
	// #nosec G304 -- Test-owned temporary counter file path.
	countBytes, err := os.ReadFile(countFile)
	if err != nil || len(strings.Fields(string(countBytes))) != 1 {
		t.Fatalf("expected exactly 1 check execution across replay, got %q (err=%v)", string(countBytes), err)
	}

	// Even when project delivery policy explicitly allows PR creation, external
	// delivery remains disabled in arteld (HTTP 409 conflict, not 403 policy deny).
	_, polErr, polCode := fx.runCLI(ep3,
		"projects", "delivery-policy", "set",
		"--project", coordProj.id,
		"--expected-version", "0",
		"--publish-branch=true",
		"--create-pull-request=true",
	)
	if polCode != 0 {
		t.Fatalf("projects delivery-policy set failed (code=%d): %s", polCode, polErr)
	}
	if _, delStderr, delCode := fx.runCLI(ep3, "delivery-groups", "deliver", "--group", coordGroupID, "--action", "create_pull_request"); delCode != 1 || !strings.Contains(delStderr, "409") {
		t.Fatalf("external delivery must fail closed with HTTP 409 when target is disabled, got code=%d stderr=%q", delCode, delStderr)
	}

	// Mandatory review project: passing check stores ChecksPassed=true but unit remains awaiting_verification.
	_, revPassed := fx.mustVerifyUnit(ep3, revmuxGroupID, revmuxUnit.Unit.ID, revmuxUnit.Unit.Version, "")
	assertUnitVerificationState(t, revPassed, true, false, revmuxProj.baseRev, revmuxUnit.Unit.AssembledRevision)
	if !revPassed.ReviewRequired || revPassed.Verification.State != domain.DeliveryUnitVerificationAwaiting ||
		revPassed.ReadinessState != domain.DeliveryUnitReadinessAwaitingVerification ||
		revPassed.Verification.MatchedEvidence.ReviewPassed {
		t.Fatalf("mandatory-review unit must stay awaiting_verification after check-only pass: %+v", revPassed)
	}
	stop3()

	// 4. Failing check command records ChecksPassed=false and blocks readiness.
	failCfg := fx.writeACPConfig("acp-fail.json", map[string]*acp.DeliveryChecksConfig{
		coordProj.id: {
			Default:        "smoke",
			TimeoutSeconds: 15,
			Checks:         map[string]acp.DeliveryCheck{"smoke": {Command: []string{failScript}}},
		},
	})
	ep4, stop4 := fx.startRealDaemon(failCfg)
	_, failedUnit := fx.mustVerifyUnit(ep4, coordGroupID, coordUnit.Unit.ID, passedUnit.Unit.Version, "")
	assertUnitVerificationState(t, failedUnit, false, false, coordProj.baseRev, coordUnit.Unit.AssembledRevision)
	if failedUnit.ReadinessState == domain.DeliveryUnitReadinessReady {
		t.Fatalf("failing check must block readiness: %+v", failedUnit)
	}
	stop4()

	// 5. Owner repos, main branches, and dirty working trees are untouched; zero ACP adapters ran.
	assertOwnerRepoUntouched(t, coordProj)
	assertOwnerRepoUntouched(t, revmuxProj)
	if _, err := os.Stat(fx.adapterMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no ACP adapter should have executed for done requests; stat err=%v", err)
	}
}
