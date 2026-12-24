package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type projectCLITestEnv struct {
	home      string
	dataDir   string
	tokenPath string
	token     string
	store     *store.Store
	server    *httptest.Server
	endpoint  string
}

func newProjectCLITestEnv(t *testing.T, acpLoaded bool, buildCfg func(dataDir string) acp.Config) *projectCLITestEnv {
	t.Helper()
	home := canonicalProjectTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	token, err := local.InitToken(paths.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(paths.DataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var cfg acp.Config
	if buildCfg != nil {
		cfg = buildCfg(paths.DataDir)
	}
	readiness := app.NewProjectReadiness(st, paths, instance, acpLoaded, cfg)
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithProjectReadiness(readiness)))
	return &projectCLITestEnv{
		home:      home,
		dataDir:   paths.DataDir,
		tokenPath: paths.TokenFile,
		token:     token,
		store:     st,
		server:    server,
		endpoint:  server.URL,
	}
}

func (e *projectCLITestEnv) run(t *testing.T, wantCode int, args ...string) (string, string) {
	t.Helper()
	full := append([]string{"projects"}, args...)
	full = append(full, "--endpoint", e.endpoint, "--token-file", e.tokenPath)
	var out, errOut bytes.Buffer
	got := run(full, &out, &errOut)
	if got != wantCode {
		t.Fatalf("projects %v: got exit %d want %d\nstdout=%s\nstderr=%s", args, got, wantCode, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}

func (e *projectCLITestEnv) registerProject(t *testing.T, args ...string) domain.Project {
	t.Helper()
	out, errText := e.run(t, 0, append([]string{"register"}, args...)...)
	if errText != "" {
		t.Fatalf("unexpected register stderr: %s", errText)
	}
	var proj domain.Project
	if err := json.Unmarshal([]byte(out), &proj); err != nil {
		t.Fatalf("decode register output: %v\n%s", err, out)
	}
	return proj
}

func (e *projectCLITestEnv) listProjects(t *testing.T, args ...string) []app.ProjectSummary {
	t.Helper()
	out, errText := e.run(t, 0, append([]string{"list"}, args...)...)
	if errText != "" {
		t.Fatalf("unexpected list stderr: %s", errText)
	}
	var resp projectListResponse
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("decode list output: %v\n%s", err, out)
	}
	return resp.Items
}

func (e *projectCLITestEnv) checkReadiness(t *testing.T, projectID string, wantCode int) (app.ProjectReadinessReport, string) {
	t.Helper()
	out, errText := e.run(t, wantCode, "readiness", "--project", projectID)
	if errText != "" {
		t.Fatalf("expected empty stderr on readiness exit %d, got %q", wantCode, errText)
	}
	var report app.ProjectReadinessReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("decode readiness JSON: %v\n%s", err, out)
	}
	return report, out
}

func canonicalProjectTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	resolved, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func newTempGitRepo(t *testing.T, parent, name string) (string, string) {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, initCLIGitRepo(t, dir)
}

func writeProjectSentinel(t *testing.T, dir, name, marker string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\necho executed >> '" + marker + "'\nexit 0\n"
	// #nosec G306 -- Test-owned executable sentinel fixture.
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProjectsCLIRegisterIdempotencyAndConflicts(t *testing.T) {
	env := newProjectCLITestEnv(t, false, nil)
	repoA, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "repo-a")

	reqKey := uuid.NewV4().String()
	projA := env.registerProject(t, "--name", "Alpha", "--root", repoA, "--description", "Pilot repo", "--review-mode", "revmux", "--request-id", reqKey)
	if !validCanonicalID(projA.ID) || projA.Name != "Alpha" || projA.RootPath != repoA || projA.ReviewMode != domain.ReviewModeRevmux || projA.Description != "Pilot repo" {
		t.Fatalf("unexpected registered project: %+v", projA)
	}

	projAReplay := env.registerProject(t, "--name", "Alpha", "--root", repoA, "--description", "Pilot repo", "--review-mode", "revmux", "--request-id", reqKey)
	if projAReplay.ID != projA.ID {
		t.Fatalf("idempotency replay mismatch: got ID %s want %s", projAReplay.ID, projA.ID)
	}

	outConflict, errConflict := env.run(t, 1, "register", "--name", "Alpha Changed", "--root", repoA, "--review-mode", "revmux", "--request-id", reqKey)
	if outConflict != "" || !strings.Contains(errConflict, "conflict") {
		t.Fatalf("expected conflict diagnostic, out=%q err=%q", outConflict, errConflict)
	}

	outDup, errDup := env.run(t, 1, "register", "--name", "Alpha Dup", "--root", repoA)
	if outDup != "" || !strings.Contains(errDup, "active project root already exists") || strings.Contains(errDup, repoA) {
		t.Fatalf("unexpected duplicate root result: out=%q err=%q", outDup, errDup)
	}
}

func TestProjectsCLISymlinkBeforeParent(t *testing.T) {
	env := newProjectCLITestEnv(t, false, nil)
	base := canonicalProjectTempDir(t)
	t.Chdir(base)
	decoy, _ := newTempGitRepo(t, base, "app")
	target, _ := newTempGitRepo(t, filepath.Join(base, "repos"), "app")
	if err := os.Symlink(target, "current"); err != nil {
		t.Fatal(err)
	}

	// Joining these components with filepath.Join would erase the symlink.
	relative := "current/../app"
	absolute := base + "/" + relative
	project := env.registerProject(t, "--name", "Target", "--root", absolute)
	if project.RootPath != target {
		t.Fatalf("registered %q, want %q", project.RootPath, target)
	}
	env.registerProject(t, "--name", "Decoy", "--root", decoy)
	checkLookup := func() {
		t.Helper()
		for _, path := range []string{absolute, relative} {
			got := env.listProjects(t, "--root", path)
			if len(got) != 1 || got[0].ID != project.ID {
				t.Fatalf("lookup %q: got %+v, want only %s", path, got, project.ID)
			}
		}
	}
	checkLookup()
	if err := os.RemoveAll(target); err != nil {
		t.Fatal(err)
	}
	checkLookup()
}

func TestProjectsCLIListFiltersAndDisappearedRoot(t *testing.T) {
	env := newProjectCLITestEnv(t, false, nil)
	repoA, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "repo-a")
	parentReal := filepath.Join(canonicalProjectTempDir(t), "real-parent")
	repoB, _ := newTempGitRepo(t, parentReal, "repo-b")
	parentLink := filepath.Join(canonicalProjectTempDir(t), "link-parent")
	if err := os.Symlink(parentReal, parentLink); err != nil {
		t.Fatal(err)
	}
	repoBViaLink := filepath.Join(parentLink, "repo-b")

	projA := env.registerProject(t, "--name", "Alpha", "--root", repoA, "--review-mode", "revmux")
	projB := env.registerProject(t, "--name", "Beta", "--root", repoBViaLink)
	if projB.RootPath != repoB || projB.ReviewMode != domain.ReviewModeCoordinator {
		t.Fatalf("expected canonical root and coordinator default, got %+v", projB)
	}

	archived := true
	if _, err := app.New(env.store).Execute(t.Context(), uuid.NewV4().String(), http.MethodPatch, "/v1/projects/"+projA.ID, app.Command{
		Action:          app.EditProject,
		ProjectID:       projA.ID,
		Archived:        &archived,
		ExpectedVersion: projA.Version,
	}); err != nil {
		t.Fatal(err)
	}

	activeItems := env.listProjects(t)
	if len(activeItems) != 1 || activeItems[0].ID != projB.ID {
		t.Fatalf("expected only active projB, got %+v", activeItems)
	}
	if allItems := env.listProjects(t, "--include-archived"); len(allItems) != 2 {
		t.Fatalf("expected 2 projects with --include-archived, got %+v", allItems)
	}
	if byName := env.listProjects(t, "--name", "Beta"); len(byName) != 1 || byName[0].ID != projB.ID {
		t.Fatalf("expected projB by name, got %+v", byName)
	}

	if err := os.RemoveAll(repoB); err != nil {
		t.Fatal(err)
	}
	assertDisappearedRootSymlinkLookup(t, env, projB.ID, parentReal, repoB, repoBViaLink)

	goneReport, goneOut := env.checkReadiness(t, projB.ID, 3)
	if goneReport.Ready || !hasReadinessIssue(goneReport.Checks.Workspace.Issues, "root_not_found") || !hasReadinessIssue(goneReport.Checks.ACP.Issues, "acp_config_not_loaded") {
		t.Fatalf("expected ready=false with root_not_found and acp_config_not_loaded, got %s", goneOut)
	}
}

func assertDisappearedRootSymlinkLookup(t *testing.T, env *projectCLITestEnv, projectID, parentReal, repoB, repoBViaLink string) {
	t.Helper()
	linkBase := filepath.Dir(parentReal)
	directAbsLink := filepath.Join(linkBase, "current-abs")
	if err := os.Symlink(repoB, directAbsLink); err != nil {
		t.Fatal(err)
	}
	relDir := filepath.Join(linkBase, "nested")
	if err := os.MkdirAll(relDir, 0o700); err != nil {
		t.Fatal(err)
	}
	directRelLink := filepath.Join(relDir, "current-rel")
	if err := os.Symlink(filepath.Join("..", "real-parent", "repo-b"), directRelLink); err != nil {
		t.Fatal(err)
	}
	chainedLink := filepath.Join(relDir, "current-chain")
	if err := os.Symlink("current-rel", chainedLink); err != nil {
		t.Fatal(err)
	}
	directViaParent := filepath.Join(linkBase, "current-via-parent")
	if err := os.Symlink(repoBViaLink, directViaParent); err != nil {
		t.Fatal(err)
	}

	for _, rootQuery := range []string{repoB, repoB + "/", repoBViaLink, directAbsLink, directAbsLink + "/", directRelLink, chainedLink, directViaParent} {
		found := env.listProjects(t, "--root", rootQuery)
		if len(found) != 1 || found[0].ID != projectID {
			t.Fatalf("list --root %s after directory removal: got %+v", rootQuery, found)
		}
	}

	loopA := filepath.Join(linkBase, "loop-a")
	loopB := filepath.Join(linkBase, "loop-b")
	if err := os.Symlink("loop-b", loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop-a", loopB); err != nil {
		t.Fatal(err)
	}
	growLoop := filepath.Join(linkBase, "grow-loop")
	if err := os.Symlink("grow-loop/sub", growLoop); err != nil {
		t.Fatal(err)
	}
	for _, cycleQuery := range []string{loopA, growLoop} {
		if found := env.listProjects(t, "--root", cycleQuery); len(found) != 0 {
			t.Fatalf("list --root %s on symlink cycle: expected empty, got %+v", cycleQuery, found)
		}
	}
}

type readinessSentinelFixture struct {
	toolRoot     string
	marker       string
	artelctlBin  string
	coordBin     string
	devBin       string
	revmuxBin    string
	coordHome    string
	devHome      string
	revmuxHome   string
	revmuxConfig string
}

func newReadinessSentinelFixture(t *testing.T) readinessSentinelFixture {
	t.Helper()
	toolRoot := canonicalProjectTempDir(t)
	marker := filepath.Join(toolRoot, "sentinel-executed.log")
	f := readinessSentinelFixture{
		toolRoot:     toolRoot,
		marker:       marker,
		artelctlBin:  writeProjectSentinel(t, filepath.Join(toolRoot, "bin"), "artelctl", marker),
		coordBin:     writeProjectSentinel(t, filepath.Join(toolRoot, "adapter-bin-canary"), "coord-adapter", marker),
		devBin:       writeProjectSentinel(t, filepath.Join(toolRoot, "adapter-bin-canary"), "dev-adapter", marker),
		revmuxBin:    writeProjectSentinel(t, filepath.Join(toolRoot, "revmux-bin-canary"), "revmux", marker),
		coordHome:    filepath.Join(toolRoot, "coord-home-canary"),
		devHome:      filepath.Join(toolRoot, "dev-home-canary"),
		revmuxHome:   filepath.Join(toolRoot, "revmux-home-canary"),
		revmuxConfig: filepath.Join(toolRoot, "revmux-config-canary"),
	}
	for _, dir := range []string{f.coordHome, f.devHome, f.revmuxHome, f.revmuxConfig} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestProjectsCLIReadinessExitCodesAndSanitization(t *testing.T) {
	fx := newReadinessSentinelFixture(t)
	readyRepo, headSHA := newTempGitRepo(t, canonicalProjectTempDir(t), "ready-repo")
	brokenProfileRepo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "broken-profile-repo")
	nonGitDir := filepath.Join(canonicalProjectTempDir(t), "not-git-dir")
	if err := os.MkdirAll(nonGitDir, 0o700); err != nil {
		t.Fatal(err)
	}

	const (
		argCanary   = "ARG_CANARY_VALUE_98765"
		modelCanary = "MODEL_CANARY_VALUE_54321"
	)

	env := newProjectCLITestEnv(t, true, func(_ string) acp.Config {
		return acp.Config{Artelctl: fx.artelctlBin, TurnTimeoutSeconds: 120, Projects: map[string]acp.Project{}}
	})
	readyProj := env.registerProject(t, "--name", "Ready Revmux", "--root", readyRepo, "--review-mode", "revmux")
	brokenProj := env.registerProject(t, "--name", "Broken Dev Profile", "--root", brokenProfileRepo, "--review-mode", "coordinator")
	nonGitProj := env.registerProject(t, "--name", "Plain Dir", "--root", nonGitDir, "--review-mode", "coordinator")

	mountProjectReadinessConfig(t, env, acp.Config{
		Artelctl:           fx.artelctlBin,
		TurnTimeoutSeconds: 120,
		Projects: map[string]acp.Project{
			readyProj.ID: {
				Coordinator: acp.Profile{Command: []string{fx.coordBin, argCanary}, Home: fx.coordHome, Model: modelCanary},
				Developer:   acp.Profile{Command: []string{fx.devBin, argCanary}, Home: fx.devHome, Model: modelCanary},
				Review: &acp.ReviewConfig{
					Binary:         fx.revmuxBin,
					ConfigDir:      fx.revmuxConfig,
					Home:           fx.revmuxHome,
					InitialProfile: "initial-profile-canary",
					ConfirmProfile: "confirm-profile-canary",
					MaxRounds:      3,
					TimeoutSeconds: 300,
					CodexSandbox:   "read-only",
				},
			},
			brokenProj.ID: {
				Coordinator: acp.Profile{Command: []string{fx.coordBin, argCanary}, Home: fx.coordHome, Model: modelCanary},
				Developer:   acp.Profile{Command: []string{filepath.Join(fx.toolRoot, "missing-dev-adapter"), argCanary}, Home: fx.devHome, Model: modelCanary},
			},
		},
	})

	okReport, okJSON := env.checkReadiness(t, readyProj.ID, 0)
	if !okReport.Ready || okReport.Checks.Workspace.HeadRevision == nil || *okReport.Checks.Workspace.HeadRevision != headSHA {
		t.Fatalf("expected ready=true with HEAD %s, got %s", headSHA, okJSON)
	}
	if okReport.DeliveryBoundary.Scope != "local_verified_git_revision" || len(okReport.Unverified) == 0 {
		t.Fatalf("expected delivery boundary and unverified items, got %s", okJSON)
	}

	brokenReport, brokenJSON := env.checkReadiness(t, brokenProj.ID, 3)
	if brokenReport.Ready || brokenReport.Checks.ACP.Developer.ExecutableOK == nil || *brokenReport.Checks.ACP.Developer.ExecutableOK || !hasReadinessIssue(brokenReport.Checks.ACP.Developer.Issues, "executable_not_found") {
		t.Fatalf("expected executable_not_found for developer, got %s", brokenJSON)
	}

	nonGitReport, nonGitJSON := env.checkReadiness(t, nonGitProj.ID, 3)
	if nonGitReport.Ready || !hasReadinessIssue(nonGitReport.Checks.Workspace.Issues, "not_git_repository") || !hasReadinessIssue(nonGitReport.Checks.ACP.Issues, "acp_project_not_configured") {
		t.Fatalf("expected not_git_repository and acp_project_not_configured, got %s", nonGitJSON)
	}

	assertNoCanaryLeaked(t, okJSON+brokenJSON+nonGitJSON, []string{
		env.token, argCanary, modelCanary,
		"adapter-bin-canary", "revmux-bin-canary", "coord-home-canary",
		"dev-home-canary", "revmux-home-canary", "revmux-config-canary",
		"initial-profile-canary", "confirm-profile-canary", "missing-dev-adapter",
	})
	if _, err := os.Stat(fx.marker); !os.IsNotExist(err) {
		t.Fatalf("readiness executed a configured binary: marker %s exists", fx.marker)
	}
}

func mountProjectReadinessConfig(t *testing.T, env *projectCLITestEnv, cfg acp.Config) {
	t.Helper()
	instance, err := env.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths, err := local.Resolve(env.dataDir, env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadiness(env.store, paths, instance, true, cfg)
	env.server.Config.Handler = api.Protect(env.token, env.server.Listener.Addr().String(), api.New(t.Context(), env.store, api.WithProjectReadiness(readiness)))
}

func assertNoCanaryLeaked(t *testing.T, text string, canaries []string) {
	t.Helper()
	for _, canary := range canaries {
		if strings.Contains(text, canary) {
			t.Fatalf("canary %q leaked into CLI output", canary)
		}
	}
}

func TestProjectsCLIAuthAndAgentGrantRejection(t *testing.T) {
	env := newProjectCLITestEnv(t, false, nil)
	repo, _ := newTempGitRepo(t, canonicalProjectTempDir(t), "auth-repo")
	proj := env.registerProject(t, "--name", "Auth Project", "--root", repo)

	grantPath, rawGrantTokenPath, grantToken := issueTestAgentGrant(t, env, proj.ID)

	var out, errOut bytes.Buffer
	if code := run([]string{"projects", "list", "--endpoint", env.endpoint, "--agent-file", grantPath}, &out, &errOut); code != 2 {
		t.Fatalf("--agent-file must exit 2, got %d out=%q err=%q", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := run([]string{"projects", "list", "--endpoint", env.endpoint, "--token-file", grantPath}, &out, &errOut); code != 1 {
		t.Fatalf("grant JSON as --token-file must exit 1, got %d", code)
	}
	if out.Len() != 0 || strings.Contains(errOut.String(), grantToken) {
		t.Fatalf("unexpected output or token leak: out=%q err=%q", out.String(), errOut.String())
	}

	for _, subArgs := range [][]string{
		{"list"},
		{"readiness", "--project", proj.ID},
		{"register", "--name", "Blocked", "--root", repo},
	} {
		out.Reset()
		errOut.Reset()
		full := append([]string{"projects"}, subArgs...)
		full = append(full, "--endpoint", env.endpoint, "--token-file", rawGrantTokenPath)
		if code := run(full, &out, &errOut); code != 1 {
			t.Fatalf("agent token for %v: got exit %d want 1", subArgs, code)
		}
		if out.Len() != 0 || !strings.Contains(errOut.String(), "owner credential rejected (HTTP 401)") || strings.Contains(errOut.String(), grantToken) {
			t.Fatalf("unexpected auth error for %v: out=%q err=%q", subArgs, out.String(), errOut.String())
		}
	}

	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", grantPath)
	out.Reset()
	errOut.Reset()
	missingToken := filepath.Join(env.home, "missing.token")
	if code := run([]string{"projects", "list", "--endpoint", env.endpoint, "--token-file", missingToken}, &out, &errOut); code != 1 {
		t.Fatalf("expected missing owner token to fail even with ARTEL_REQUEST_CREDENTIAL_FILE set, got %d", code)
	}
}

func issueTestAgentGrant(t *testing.T, env *projectCLITestEnv, projectID string) (grantPath, rawTokenPath, token string) {
	t.Helper()
	reqOut, reqErr := callProjectsHelper(t, "requests", "create", "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--project", projectID, "--goal", "Grant test")
	if reqErr != "" {
		t.Fatalf("create request stderr: %s", reqErr)
	}
	var req domain.Request
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}
	grantPath = filepath.Join(env.home, "private", "coordinator.grant")
	if _, errText := callProjectsHelper(t, "requests", "credential", "--endpoint", env.endpoint, "--token-file", env.tokenPath, "--request", req.ID, "--participant", "coordinator", "--output", grantPath); errText != "" {
		t.Fatalf("credential stderr: %s", errText)
	}
	grantBytes, err := local.ReadPrivateFile(grantPath)
	if err != nil {
		t.Fatal(err)
	}
	var grant app.RequestCredential
	if err := json.Unmarshal(grantBytes, &grant); err != nil {
		t.Fatal(err)
	}
	rawTokenPath = filepath.Join(env.home, "private", "raw-grant.token")
	if err := os.WriteFile(rawTokenPath, []byte(grant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return grantPath, rawTokenPath, grant.Token
}

func TestProjectsCLIInvalidPathsAndUsageErrors(t *testing.T) {
	env := newProjectCLITestEnv(t, false, nil)

	missingDir := filepath.Join(canonicalProjectTempDir(t), "missing-dir-canary")
	out, errText := env.run(t, 1, "register", "--name", "Missing", "--root", missingDir)
	if out != "" || !strings.Contains(errText, "root directory unavailable") || strings.Contains(errText, "missing-dir-canary") {
		t.Fatalf("unexpected missing dir error: out=%q err=%q", out, errText)
	}

	filePath := filepath.Join(canonicalProjectTempDir(t), "file-path-canary.txt")
	if err := os.WriteFile(filePath, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errText = env.run(t, 1, "register", "--name", "File", "--root", filePath)
	if out != "" || !strings.Contains(errText, "root directory unavailable") || strings.Contains(errText, "file-path-canary") {
		t.Fatalf("unexpected file path error: out=%q err=%q", out, errText)
	}

	out, errText = env.run(t, 1, "readiness", "--project", uuid.NewV4().String())
	if out != "" || !strings.Contains(errText, "project not found (HTTP 404)") {
		t.Fatalf("unexpected 404 error: out=%q err=%q", out, errText)
	}

	badCases := [][]string{
		{"projects"},
		{"projects", "unknown"},
		{"projects", "register", "--name", "NoRoot"},
		{"projects", "register", "--root", "/tmp"},
		{"projects", "register", "--name", "Rel", "--root", "relative/path"},
		{"projects", "register", "--name", "BadMode", "--root", "/tmp", "--review-mode", "invalid"},
		{"projects", "register", "--name", "BadKey", "--root", "/tmp", "--request-id", "not-a-uuid"},
		{"projects", "register", "--name", "", "--root", "/tmp"},
		{"projects", "list", "--root", ""},
		{"projects", "list", "extra-arg"},
		{"projects", "readiness"},
		{"projects", "readiness", "--project", "not-a-uuid"},
		{"projects", "readiness", "--project", uuid.Nil().String()},
		{"projects", "readiness", "--project", uuid.NewV4().String(), "--endpoint", "https://example.com"},
	}
	for _, args := range badCases {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 || stderr.Len() == 0 {
			t.Fatalf("case %v: got code=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestProjectsCLIHelpDocumentsExitCodes(t *testing.T) {
	for _, tc := range []struct {
		args        []string
		wantExitDoc bool
	}{
		{[]string{"--help"}, false},
		{[]string{"projects", "--help"}, true},
		{[]string{"projects", "register", "--help"}, false},
		{[]string{"projects", "list", "--help"}, false},
		{[]string{"projects", "readiness", "--help"}, true},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(tc.args, &stdout, &stderr); code != 0 || stderr.Len() != 0 || stdout.Len() == 0 {
			t.Fatalf("help %v: got code=%d stdout=%q stderr=%q", tc.args, code, stdout.String(), stderr.String())
		}
		if tc.wantExitDoc && (!strings.Contains(stdout.String(), "3") || !strings.Contains(stdout.String(), "ready=false")) {
			t.Fatalf("help %v must document exit code 3 for ready=false:\n%s", tc.args, stdout.String())
		}
	}
}

func TestProjectsCLIUnknownOutcomeAndUnsafeErrorSuppression(t *testing.T) {
	home := canonicalProjectTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	paths, err := local.Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := local.InitToken(paths.TokenFile); err != nil {
		t.Fatal(err)
	}

	reqKey := uuid.NewV4().String()
	committedID := uuid.NewV4().String()
	mode := "500"
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch mode {
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"code":"internal_error","message":"boom"}`))
		case "unsafe400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"invalid_request","message":"failed at /private/internal/path"}`))
		case "created":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(domain.Project{
				ID:           committedID,
				Name:         "Committed",
				RootPath:     "/tmp/committed",
				ReviewMode:   domain.ReviewModeCoordinator,
				Version:      1,
				QueueVersion: 1,
			})
		}
	}))
	t.Cleanup(srv.Close)

	var out, errOut bytes.Buffer
	code := run([]string{"projects", "register", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--name", "RetryMe", "--root", home, "--request-id", reqKey}, &out, &errOut)
	if code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "outcome unknown; retry with --request-id "+reqKey) {
		t.Fatalf("expected retry guidance on 500, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	mode = "unsafe400"
	out.Reset()
	errOut.Reset()
	code = run([]string{"projects", "register", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--name", "Unsafe", "--root", home}, &out, &errOut)
	if code != 1 || strings.Contains(errOut.String(), "/private/internal/path") || !strings.Contains(errOut.String(), "API rejected operation (HTTP 400)") {
		t.Fatalf("expected unsafe path message to be suppressed, code=%d err=%q", code, errOut.String())
	}

	mode = "created"
	errOut.Reset()
	code = run([]string{"projects", "register", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--name", "Committed", "--root", home, "--request-id", reqKey}, brokenWriter{}, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), committedID) || !strings.Contains(errOut.String(), "--request-id "+reqKey) {
		t.Fatalf("expected committed ID and retry key on stdout error, code=%d err=%q", code, errOut.String())
	}

	srv.Close()
	out.Reset()
	errOut.Reset()
	code = run([]string{"projects", "register", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--name", "Down", "--root", home}, &out, &errOut)
	if code != 1 || out.Len() != 0 {
		t.Fatalf("expected exit 1 on closed server, code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	_, retryKey, found := strings.Cut(strings.TrimSpace(errOut.String()), "retry with --request-id ")
	if !found || !validCanonicalID(retryKey) {
		t.Fatalf("expected valid generated retry --request-id in stderr, got %q", errOut.String())
	}
}

func hasReadinessIssue(issues []app.ReadinessIssue, code string) bool {
	for _, issue := range issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}

func callProjectsHelper(t *testing.T, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != 0 {
		t.Fatalf("helper %v exit %d: out=%s err=%s", args, code, out.String(), errOut.String())
	}
	return out.String(), errOut.String()
}
