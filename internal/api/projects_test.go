package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func initTestGitRepo(t *testing.T, withCommit bool) (string, string) {
	t.Helper()
	return initTestGitRepoWithFormat(t, withCommit, "")
}

func initTestGitRepoWithFormat(t *testing.T, withCommit bool, refFormat string) (string, string) {
	t.Helper()
	dir := canonicalTempDir(t)
	runGit := func(args ...string) string {
		t.Helper()
		// #nosec G204 -- Fixed local git binary on test-owned temp directory.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + dir,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Artel Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Artel Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	initArgs := []string{"init"}
	if refFormat != "" {
		initArgs = append(initArgs, "--ref-format="+refFormat)
	}
	runGit(initArgs...)
	if !withCommit {
		return dir, ""
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
	head := runGit("rev-parse", "HEAD")
	return dir, head
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	resolved, err := filepath.EvalSymlinks(d)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func writeSentinelExecutable(t *testing.T, dir, name, marker string) string {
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

func createTestProject(t *testing.T, h http.Handler, name, root string, reviewMode domain.ReviewMode) domain.Project {
	t.Helper()
	payload := map[string]any{"name": name, "root_path": root}
	if reviewMode != "" {
		payload["review_mode"] = reviewMode
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	body := request(t, h, "POST", "/v1/projects", string(data), uuid.NewV4().String(), 201)
	var p domain.Project
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func fetchReadiness(t *testing.T, h http.Handler, projectID string) (app.ProjectReadinessReport, []byte) {
	t.Helper()
	body := request(t, h, "GET", "/v1/projects/"+projectID+"/readiness", "", "", 200)
	var rep app.ProjectReadinessReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatal(err)
	}
	return rep, body
}

func hasIssueCode(issues []app.ReadinessIssue, code string) bool {
	for _, iss := range issues {
		if iss.Code == code {
			return true
		}
	}
	return false
}

func hasUnverifiedCode(items []app.UnverifiedItem, code string) bool {
	for _, it := range items {
		if it.Code == code {
			return true
		}
	}
	return false
}

func openReadinessFixture(t *testing.T) (s *store.Store, dataDir, tokenFile, instance string) {
	t.Helper()
	dataDir = canonicalTempDir(t)
	tokenFile = filepath.Join(canonicalTempDir(t), "canary-owner-token-file")
	var err error
	s, err = store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	instance, err = s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s, dataDir, tokenFile, instance
}

func TestListProjectsOwnerOnlyAndLightweight(t *testing.T) {
	s, _, _, instance := openReadinessFixture(t)
	h := New(t.Context(), s)

	// Empty list returns [] and validates against OpenAPI.
	emptyBody := request(t, h, "GET", "/v1/projects", "", "", 200)
	var list projectListDTO
	if err := json.Unmarshal(emptyBody, &list); err != nil || len(list.Items) != 0 {
		t.Fatalf("expected empty project list, got %s %v", string(emptyBody), err)
	}

	repoA, _ := initTestGitRepo(t, true)
	repoB, _ := initTestGitRepo(t, true)
	pA := createTestProject(t, h, "Alpha", repoA, domain.ReviewModeCoordinator)
	pB := createTestProject(t, h, "Beta", repoB, domain.ReviewModeRevmux)

	// Seed large projects exceeding MaxSnapshot so /v1/snapshot fails with 413,
	// proving GET /v1/projects returns bounded summaries without failing.
	_, err := s.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "fixture", Path: "fixture", Hash: "fixture"}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		desc := strings.Repeat("x", 16384)
		for range 2100 {
			id := uuid.NewV4().String()
			snap.Projects = append(snap.Projects, domain.Project{
				ID: id, Name: "Archived filler", RootPath: "/filler/" + id, Description: desc,
				ReviewMode: domain.ReviewModeCoordinator, Version: 1, QueueVersion: 1, Archived: true, CreatedAt: now, UpdatedAt: now,
			})
		}
		return store.Result{Status: 200, Body: []byte(`{}`)}, &store.Event{Action: "fixture", ProjectID: pA.ID, Source: "owner_manual", Timestamp: now, Changes: []store.Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request(t, h, "GET", "/v1/snapshot", "", "", 413)

	body := request(t, h, "GET", "/v1/projects", "", "", 200)
	if err := json.Unmarshal(body, &list); err != nil || len(list.Items) != 2102 {
		t.Fatalf("expected 2102 projects, got %d %v", len(list.Items), err)
	}
	byID := make(map[string]app.ProjectSummary, len(list.Items))
	for _, item := range list.Items {
		byID[item.ID] = item
	}
	if byID[pA.ID].Name != "Alpha" || byID[pA.ID].ReviewMode != domain.ReviewModeCoordinator || byID[pA.ID].RootPath != repoA {
		t.Fatalf("unexpected project A summary: %+v", byID[pA.ID])
	}
	if byID[pB.ID].Name != "Beta" || byID[pB.ID].ReviewMode != domain.ReviewModeRevmux || byID[pB.ID].RootPath != repoB {
		t.Fatalf("unexpected project B summary: %+v", byID[pB.ID])
	}

	request(t, h, "GET", "/v1/projects?name=Alpha", "", "", 400)
	assertAgentGrantsRejected(t, h, instance, pA.ID)
}

func assertAgentGrantsRejected(t *testing.T, h http.Handler, instance, projectID string) {
	t.Helper()
	const ownerToken = "owner-secret-token"
	const host = "127.0.0.1:12345"
	reqID := uuid.NewV4().String()
	grants := []app.RequestCredential{
		app.NewRequestCredential(ownerToken, instance, reqID, domain.Coordinator),
		app.NewRequestCredential(ownerToken, instance, reqID, uuid.NewV4().String()),
	}
	protected := Protect(ownerToken, host, h)
	for _, grant := range grants {
		for _, path := range []string{"/v1/projects", "/v1/projects/" + projectID + "/readiness"} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Host = host
			r.Header.Set("Authorization", "Bearer "+grant.Token)
			r.Header.Set("X-Artel-Participant", grant.Participant)
			w := httptest.NewRecorder()
			protected.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("agent grant %s on %s: got %d want 401: %s", grant.Participant, path, w.Code, w.Body)
			}
		}
	}
}

func TestProjectReadinessFirstStartNoACPConfig(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	repo, head := initTestGitRepo(t, true)
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, false, acp.Config{})))
	p := createTestProject(t, h, "CoordOnly", repo, domain.ReviewModeCoordinator)

	rep, _ := fetchReadiness(t, h, p.ID)
	if rep.Ready || rep.Configured.ACPConfigLoaded || rep.Configured.ACPProjectConfigured || rep.Configured.TurnTimeoutSeconds != nil || rep.Configured.RevmuxCodexSandbox != nil {
		t.Fatalf("unexpected first-start readiness: %+v", rep)
	}
	if rep.Checks.Workspace.Status != app.CheckPass || rep.Checks.Workspace.HeadRevision == nil || *rep.Checks.Workspace.HeadRevision != head {
		t.Fatalf("expected passing workspace check with HEAD %s, got %+v", head, rep.Checks.Workspace)
	}
	if rep.Checks.ACP.Status != app.CheckFail || !hasIssueCode(rep.Checks.ACP.Issues, "acp_config_not_loaded") {
		t.Fatalf("expected acp_config_not_loaded, got %+v", rep.Checks.ACP)
	}
	if rep.Checks.ACP.Coordinator.Status != app.CheckNotChecked || rep.Checks.ACP.Developer.Status != app.CheckNotChecked {
		t.Fatalf("expected roles not_checked without acp-config, got %+v", rep.Checks.ACP)
	}
	if rep.Checks.Review.Status != app.CheckNotRequired || rep.Checks.Review.Required {
		t.Fatalf("expected review not_required for coordinator mode, got %+v", rep.Checks.Review)
	}
}

func TestProjectReadinessUnconfiguredProjectInLoadedACPConfig(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	repo, _ := initTestGitRepo(t, true)
	marker := filepath.Join(canonicalTempDir(t), "ran.marker")
	artelctlBin := writeSentinelExecutable(t, filepath.Join(canonicalTempDir(t), "bin"), "artelctl", marker)
	cfgOther := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			uuid.NewV4().String(): {
				Coordinator: acp.Profile{Command: []string{artelctlBin}, Home: canonicalTempDir(t), Model: "m"},
				Developer:   acp.Profile{Command: []string{artelctlBin}, Home: canonicalTempDir(t), Model: "m"},
			},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfgOther)))
	p := createTestProject(t, h, "RevmuxMissing", repo, domain.ReviewModeRevmux)

	rep, _ := fetchReadiness(t, h, p.ID)
	if rep.Ready || !rep.Configured.ACPConfigLoaded || rep.Configured.ACPProjectConfigured {
		t.Fatalf("unexpected configured flags: %+v", rep.Configured)
	}
	if rep.Checks.ACP.Artelctl.Status != app.CheckPass || !hasIssueCode(rep.Checks.ACP.Issues, "acp_project_not_configured") {
		t.Fatalf("unexpected ACP check: %+v", rep.Checks.ACP)
	}
	if rep.Checks.Review.Status != app.CheckFail || !rep.Checks.Review.Required || !hasIssueCode(rep.Checks.Review.Issues, "revmux_not_configured") {
		t.Fatalf("expected revmux_not_configured, got %+v", rep.Checks.Review)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("readiness check must never execute configured binaries")
	}
}

func buildReadyCanaryConfig(t *testing.T, coordID, revmuxID, marker string) (acp.Config, string) {
	t.Helper()
	toolsRoot := canonicalTempDir(t)
	artelctlBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "canary-artelctl-dir"), "canary-artelctl-bin", marker)
	coordBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "canary-coord-bin-dir"), "canary-coord-adapter", marker)
	devBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "canary-dev-bin-dir"), "canary-dev-adapter", marker)
	revmuxBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "canary-revmux-bin-dir"), "canary-revmux-bin", marker)
	agyBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "canary-agy-bin-dir"), "canary-agy-bin", marker)
	coordHome := filepath.Join(toolsRoot, "canary-coord-home")
	devHome := filepath.Join(toolsRoot, "canary-dev-home")
	revmuxCfgDir := filepath.Join(toolsRoot, "canary-revmux-config-dir")
	revmuxHome := filepath.Join(toolsRoot, "canary-revmux-home")
	revmuxPathDir := filepath.Join(toolsRoot, "canary-revmux-path-dir")
	for _, dir := range []string{coordHome, devHome, revmuxCfgDir, revmuxHome, revmuxPathDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	coordProf := acp.Profile{Command: []string{coordBin, "--canary-coord-arg"}, Home: coordHome, Model: "CANARY-COORD-MODEL", Level: &acp.Level{ID: "canary_level_id", Value: "canary_level_val"}}
	devProf := acp.Profile{Command: []string{devBin, "--canary-dev-arg"}, Home: devHome, Model: "CANARY-DEV-MODEL"}
	return acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 750,
		Projects: map[string]acp.Project{
			coordID: {Coordinator: coordProf, Developer: devProf},
			revmuxID: {
				Coordinator: coordProf,
				Developer:   devProf,
				Review: &acp.ReviewConfig{
					Binary:         revmuxBin,
					ConfigDir:      revmuxCfgDir,
					Home:           revmuxHome,
					PathDirs:       []string{revmuxPathDir},
					TimeoutSeconds: 420,
					InitialProfile: "canary_initial_profile",
					ConfirmProfile: "canary_confirm_profile",
					MaxRounds:      4,
					AgyBin:         agyBin,
					CodexSandbox:   "read-only",
				},
			},
		},
	}, toolsRoot
}

func assertNoCanaryLeakage(t *testing.T, raw, dataDir, toolsRoot, tokenDir string) {
	t.Helper()
	for _, forbidden := range []string{
		"CANARY-COORD-MODEL", "CANARY-DEV-MODEL",
		"canary_level_id", "canary_level_val",
		"--canary-coord-arg", "--canary-dev-arg",
		"canary_initial_profile", "canary_confirm_profile",
		"canary-artelctl", "canary-coord-", "canary-dev-",
		"canary-revmux-", "canary-agy-", "canary-owner-token-file",
		dataDir, toolsRoot, tokenDir,
	} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("readiness response leaked forbidden token %q:\n%s", forbidden, raw)
		}
	}
}

func assertReadyRevmuxReport(t *testing.T, revRep app.ProjectReadinessReport, headRevmux string) {
	t.Helper()
	if !revRep.Ready || revRep.Checks.Workspace.HeadRevision == nil || *revRep.Checks.Workspace.HeadRevision != headRevmux {
		t.Fatalf("unexpected ready revmux report: %+v", revRep)
	}
	if revRep.Configured.RevmuxMaxRounds == nil || *revRep.Configured.RevmuxMaxRounds != 4 ||
		revRep.Configured.RevmuxTimeoutSeconds == nil || *revRep.Configured.RevmuxTimeoutSeconds != 420 ||
		revRep.Configured.RevmuxCodexSandbox == nil || *revRep.Configured.RevmuxCodexSandbox != "read-only" {
		t.Fatalf("unexpected revmux configured summary: %+v", revRep.Configured)
	}
	if revRep.Checks.Review.Status != app.CheckPass || !revRep.Checks.Review.AgyBinConfigured || revRep.Checks.Review.AgyBinOK == nil || !*revRep.Checks.Review.AgyBinOK {
		t.Fatalf("unexpected revmux review check: %+v", revRep.Checks.Review)
	}
	for _, code := range []string{"adapter_execution_not_run", "adapter_auth_and_model_not_checked", "live_session_not_checked", "worktree_creation_not_executed", "revmux_execution_not_run"} {
		if !hasUnverifiedCode(revRep.Unverified, code) {
			t.Fatalf("missing unverified item %s in %+v", code, revRep.Unverified)
		}
	}
	if revRep.DeliveryBoundary.Scope != "local_verified_git_revision" || revRep.DeliveryBoundary.WorktreeBranchPrefix != "artel/request/" {
		t.Fatalf("unexpected delivery boundary: %+v", revRep.DeliveryBoundary)
	}
}

func TestProjectReadinessReadyModesNonExecutionAndZeroLeakage(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	repoCoord, _ := initTestGitRepo(t, true)
	repoRevmux, headRevmux := initTestGitRepo(t, true)
	baseH := New(t.Context(), s)
	pCoord := createTestProject(t, baseH, "CoordReady", repoCoord, domain.ReviewModeCoordinator)
	pRevmux := createTestProject(t, baseH, "RevmuxReady", repoRevmux, domain.ReviewModeRevmux)

	marker := filepath.Join(canonicalTempDir(t), "never-executed.marker")
	cfg, toolsRoot := buildReadyCanaryConfig(t, pCoord.ID, pRevmux.ID, marker)
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg)))

	coordRep, coordBody := fetchReadiness(t, h, pCoord.ID)
	if !coordRep.Ready || coordRep.Checks.Review.Status != app.CheckNotRequired || coordRep.Configured.RevmuxConfigured || hasUnverifiedCode(coordRep.Unverified, "revmux_execution_not_run") {
		t.Fatalf("unexpected ready coordinator report: %+v", coordRep)
	}

	revRep, revBody := fetchReadiness(t, h, pRevmux.ID)
	assertReadyRevmuxReport(t, revRep, headRevmux)

	for _, absent := range []string{marker, dataDir + ".worktrees", dataDir + ".reviews"} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("readiness check unexpectedly created or executed %s", absent)
		}
	}
	assertNoCanaryLeakage(t, string(coordBody)+"\n"+string(revBody), dataDir, toolsRoot, filepath.Dir(tokenFile))
}

func TestProjectReadinessWorkspaceFailureModes(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "marker")
	artelctlBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "bin"), "artelctl", marker)
	goodBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "adapter", marker)
	goodHome := canonicalTempDir(t)
	validProfile := acp.Profile{Command: []string{goodBin}, Home: goodHome, Model: "m"}

	nonGitDir := canonicalTempDir(t)
	unbornRepo, _ := initTestGitRepo(t, false)
	parentRepo, _ := initTestGitRepo(t, true)
	subDir := filepath.Join(parentRepo, "sub")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bareRepo := canonicalTempDir(t)
	// #nosec G204 -- Fixed local git binary on test-owned temp directory.
	if out, err := exec.CommandContext(t.Context(), "git", "init", "--bare", bareRepo).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v %s", err, out)
	}
	blockedNSRepo, _ := initTestGitRepo(t, true)
	// #nosec G204 -- Fixed local git binary on test-owned temp directory.
	if out, err := exec.CommandContext(t.Context(), "git", "-C", blockedNSRepo, "branch", "artel").CombinedOutput(); err != nil {
		t.Fatalf("git branch artel: %v %s", err, out)
	}
	archivedRepo, _ := initTestGitRepo(t, true)
	overlapRepo, _ := initTestGitRepo(t, true)
	if err := os.WriteFile(filepath.Join(overlapRepo, "nested-token"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseH := New(t.Context(), s)
	projects := map[string]acp.Project{}
	addProj := func(name, root string) domain.Project {
		p := createTestProject(t, baseH, name, root, domain.ReviewModeCoordinator)
		projects[p.ID] = acp.Project{Coordinator: validProfile, Developer: validProfile}
		return p
	}
	cases := []struct {
		project domain.Project
		code    string
	}{
		{addProj("NonGit", nonGitDir), "not_git_repository"},
		{addProj("Unborn", unbornRepo), "head_commit_missing"},
		{addProj("SubDir", subDir), "not_git_toplevel"},
		{addProj("Bare", bareRepo), "bare_repository"},
		{addProj("BlockedNS", blockedNSRepo), "branch_namespace_blocked"},
	}
	pArchived := addProj("Archived", archivedRepo)
	request(t, baseH, "PATCH", "/v1/projects/"+pArchived.ID, `{"archived":true,"expected_version":1}`, uuid.NewV4().String(), 200)
	pOverlap := addProj("OverlapToken", overlapRepo)

	cfg := acp.Config{Artelctl: artelctlBin, TurnTimeoutSeconds: 600, Projects: projects}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg)))

	for _, tc := range cases {
		rep, _ := fetchReadiness(t, h, tc.project.ID)
		if rep.Ready || !hasIssueCode(rep.Checks.Workspace.Issues, tc.code) {
			t.Fatalf("project %s: expected %s, got ready=%v workspace=%+v", tc.project.Name, tc.code, rep.Ready, rep.Checks.Workspace)
		}
		if tc.code == "not_git_repository" && rep.Checks.Workspace.ObjectFormat != nil {
			t.Fatalf("expected null object_format on Git failure, got %+v", rep.Checks.Workspace)
		}
	}
	if rep, _ := fetchReadiness(t, h, pArchived.ID); rep.Ready || !hasIssueCode(rep.Checks.Project.Issues, "project_archived") {
		t.Fatalf("expected project_archived, got %+v", rep.Checks.Project)
	}

	hOverlap := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: filepath.Join(overlapRepo, "nested-token")}, instance, true, cfg)))
	if rep, _ := fetchReadiness(t, hOverlap, pOverlap.ID); rep.Ready || !hasIssueCode(rep.Checks.Workspace.Issues, "workspace_path_overlap") {
		t.Fatalf("expected workspace_path_overlap, got %+v", rep.Checks.Workspace)
	}

	wtRoot := dataDir + ".worktrees"
	if err := os.Mkdir(wtRoot, 0o755); err != nil { // #nosec G301 -- Intentional unsafe mode for test.
		t.Fatal(err)
	}
	if err := os.Chmod(wtRoot, 0o755); err != nil { // #nosec G302 -- Intentional unsafe mode for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(wtRoot) })
	if rep, _ := fetchReadiness(t, h, pOverlap.ID); rep.Ready || !hasIssueCode(rep.Checks.Workspace.Issues, "worktrees_root_unsafe") {
		t.Fatalf("expected worktrees_root_unsafe, got %+v", rep.Checks.Workspace)
	}
	_ = os.RemoveAll(wtRoot)

	assertReadOnlyGitMetadataRejected(t, s, baseH, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, artelctlBin, validProfile)
	assertReadOnlyGitReflogPolicy(t, s, baseH, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, artelctlBin, validProfile)
}

func assertReadOnlyGitMetadataRejected(t *testing.T, s *store.Store, baseH http.Handler, paths local.Paths, instance, artelctlBin string, profile acp.Profile) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("chmod read-only directory checks do not deny root")
	}
	// Case 1: refs/heads is 0500 (HEAD remains readable, refs/heads/artel/request does not exist yet).
	refsRORepo, refsHead := initTestGitRepo(t, true)
	refsHeadsDir := filepath.Join(refsRORepo, ".git", "refs", "heads")
	if err := os.Chmod(refsHeadsDir, 0o500); err != nil { // #nosec G302 -- Read-only traversable directory for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(refsHeadsDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.

	// Case 2: existing .git/worktrees is 0500 (HEAD and .git remain readable).
	wtRORepo, wtHead := initTestGitRepo(t, true)
	gitWorktreesDir := filepath.Join(wtRORepo, ".git", "worktrees")
	if err := os.MkdirAll(gitWorktreesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(gitWorktreesDir, 0o500); err != nil { // #nosec G302 -- Read-only traversable directory for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitWorktreesDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.

	pRefsRO := createTestProject(t, baseH, "RefsReadOnly", refsRORepo, domain.ReviewModeCoordinator)
	pWtRO := createTestProject(t, baseH, "WorktreesReadOnly", wtRORepo, domain.ReviewModeCoordinator)

	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			pRefsRO.ID: {Coordinator: profile, Developer: profile},
			pWtRO.ID:   {Coordinator: profile, Developer: profile},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))

	for _, tc := range []struct {
		name, id, head, hiddenPath string
	}{
		{"refs_heads_readonly", pRefsRO.ID, refsHead, refsHeadsDir},
		{"git_worktrees_readonly", pWtRO.ID, wtHead, gitWorktreesDir},
	} {
		rep, body := fetchReadiness(t, h, tc.id)
		ws := rep.Checks.Workspace
		if rep.Ready || !ws.GitRepository || !ws.HeadCommitPresent || ws.HeadRevision == nil || *ws.HeadRevision != tc.head {
			t.Fatalf("%s: expected readable HEAD with ready=false, got ready=%v ws=%+v", tc.name, rep.Ready, ws)
		}
		if ws.WorktreeConstraintsOK || ws.Status != app.CheckFail || !hasIssueCode(ws.Issues, "git_metadata_not_writable") {
			t.Fatalf("%s: expected git_metadata_not_writable and worktree_constraints_ok=false, got %+v", tc.name, ws)
		}
		if strings.Contains(string(body), tc.hiddenPath) || strings.Contains(string(body), ".git") {
			t.Fatalf("%s: readiness response leaked git metadata path: %s", tc.name, string(body))
		}
	}
}

func setGitConfigValue(t *testing.T, repoDir, key string, value *string) {
	t.Helper()
	var args []string
	if value == nil {
		args = []string{"-C", repoDir, "config", "--unset-all", key}
	} else {
		args = []string{"-C", repoDir, "config", key, *value}
	}
	// #nosec G204 -- Fixed local git binary on test-owned temp directory.
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + repoDir, "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil && value != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func assertReadOnlyGitReflogPolicy(t *testing.T, s *store.Store, baseH http.Handler, paths local.Paths, instance, artelctlBin string, profile acp.Profile) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("chmod read-only directory checks do not deny root")
	}
	repo, head := initTestGitRepo(t, true)
	logsHeadsDir := filepath.Join(repo, ".git", "logs", "refs", "heads")
	if err := os.Chmod(logsHeadsDir, 0o500); err != nil { // #nosec G302 -- Read-only traversable directory for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(logsHeadsDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.

	p := createTestProject(t, baseH, "LogsReadOnly", repo, domain.ReviewModeCoordinator)
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			p.ID: {Coordinator: profile, Developer: profile},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))

	strPtr := func(v string) *string { return &v }
	// Unset (non-bare default), true, and always require writable logs/refs/heads/...;
	// false and explicit empty string disable reflog creation so read-only logs/refs/heads
	// must not cause a false failure.
	for _, tc := range []struct {
		name      string
		value     *string
		wantReady bool
	}{
		{"unset_default", nil, false},
		{"true", strPtr("true"), false},
		{"always", strPtr("always"), false},
		{"false", strPtr("false"), true},
		{"explicit_empty", strPtr(""), true},
	} {
		setGitConfigValue(t, repo, "core.logAllRefUpdates", tc.value)
		rep, body := fetchReadiness(t, h, p.ID)
		ws := rep.Checks.Workspace
		if !ws.GitRepository || !ws.HeadCommitPresent || ws.HeadRevision == nil || *ws.HeadRevision != head {
			t.Fatalf("reflog=%s: expected readable HEAD %s, got %+v", tc.name, head, ws)
		}
		if tc.wantReady {
			if !rep.Ready || !ws.WorktreeConstraintsOK || ws.Status != app.CheckPass {
				t.Fatalf("reflog=%s: expected ready=true without false failure, got ready=%v ws=%+v", tc.name, rep.Ready, ws)
			}
			continue
		}
		if rep.Ready || ws.WorktreeConstraintsOK || ws.Status != app.CheckFail || !hasIssueCode(ws.Issues, "git_metadata_not_writable") {
			t.Fatalf("reflog=%s: expected git_metadata_not_writable and ready=false, got ready=%v ws=%+v", tc.name, rep.Ready, ws)
		}
		if strings.Contains(string(body), logsHeadsDir) || strings.Contains(string(body), ".git") || strings.Contains(string(body), "logAllRefUpdates") {
			t.Fatalf("reflog=%s: readiness response leaked git config or path: %s", tc.name, string(body))
		}
	}
}

func TestProjectReadinessProfileReviewAndErrorCodes(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "marker")
	artelctlBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "bin"), "artelctl", marker)
	goodBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "adapter", marker)
	nonExecFile := filepath.Join(toolsRoot, "adapters", "not-exec")
	if err := os.WriteFile(nonExecFile, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	goodHome := canonicalTempDir(t)
	symlinkHome := filepath.Join(toolsRoot, "home-link")
	if err := os.Symlink(goodHome, symlinkHome); err != nil {
		t.Fatal(err)
	}
	revmuxCfg := canonicalTempDir(t)
	revmuxHome := canonicalTempDir(t)
	symlinkCfg := filepath.Join(toolsRoot, "revcfg-link")
	if err := os.Symlink(revmuxCfg, symlinkCfg); err != nil {
		t.Fatal(err)
	}

	baseH := New(t.Context(), s)
	repo1, _ := initTestGitRepo(t, true)
	repo2, _ := initTestGitRepo(t, true)
	repo3, _ := initTestGitRepo(t, true)
	pBadProfile := createTestProject(t, baseH, "BadProfile", repo1, domain.ReviewModeCoordinator)
	pBadRevmux := createTestProject(t, baseH, "BadRevmux", repo2, domain.ReviewModeRevmux)
	pOptBadRevmux := createTestProject(t, baseH, "OptBadRevmux", repo3, domain.ReviewModeCoordinator)

	validProfile := acp.Profile{Command: []string{goodBin}, Home: goodHome, Model: "m"}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			pBadProfile.ID: {
				Coordinator: acp.Profile{Command: []string{nonExecFile}, Home: symlinkHome, Model: "m"},
				Developer:   acp.Profile{Command: []string{filepath.Join(toolsRoot, "missing-bin")}, Home: dataDir, Model: "m"},
			},
			pBadRevmux.ID: {
				Coordinator: validProfile,
				Developer:   validProfile,
				Review:      &acp.ReviewConfig{Binary: nonExecFile, ConfigDir: symlinkCfg, Home: dataDir},
			},
			pOptBadRevmux.ID: {
				Coordinator: validProfile,
				Developer:   validProfile,
				Review:      &acp.ReviewConfig{Binary: nonExecFile, ConfigDir: revmuxCfg, Home: revmuxHome},
			},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg)))

	repProf, _ := fetchReadiness(t, h, pBadProfile.ID)
	if repProf.Ready || !hasIssueCode(repProf.Checks.ACP.Coordinator.Issues, "executable_not_executable") ||
		!hasIssueCode(repProf.Checks.ACP.Coordinator.Issues, "home_not_canonical") ||
		!hasIssueCode(repProf.Checks.ACP.Developer.Issues, "executable_not_found") ||
		!hasIssueCode(repProf.Checks.ACP.Developer.Issues, "home_overlaps_daemon_state") {
		t.Fatalf("unexpected bad profile report: %+v", repProf.Checks.ACP)
	}

	repRev, _ := fetchReadiness(t, h, pBadRevmux.ID)
	for _, want := range []string{"revmux_binary_not_executable", "revmux_config_dir_not_canonical", "revmux_path_overlap"} {
		if repRev.Ready || !hasIssueCode(repRev.Checks.Review.Issues, want) {
			t.Fatalf("missing revmux issue %s in %+v", want, repRev.Checks.Review)
		}
	}

	// Coordinator mode with broken optional revmux stays ready=true while surfacing required=false fail.
	repOpt, _ := fetchReadiness(t, h, pOptBadRevmux.ID)
	if !repOpt.Ready || repOpt.Checks.Review.Required || repOpt.Checks.Review.Status != app.CheckFail {
		t.Fatalf("expected ready=true with optional revmux fail, got ready=%v review=%+v", repOpt.Ready, repOpt.Checks.Review)
	}

	// Revmux binary placed directly in parent of dataDir overlaps protected daemon state.
	revmuxOverlapCfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			pBadRevmux.ID: {
				Coordinator: validProfile,
				Developer:   validProfile,
				Review: &acp.ReviewConfig{
					Binary:    writeSentinelExecutable(t, filepath.Dir(dataDir), "revmux-overlap", marker),
					ConfigDir: revmuxCfg,
					Home:      revmuxHome,
				},
			},
		},
	}
	hRevOverlap := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, revmuxOverlapCfg)))
	if rep, _ := fetchReadiness(t, hRevOverlap, pBadRevmux.ID); rep.Ready || !hasIssueCode(rep.Checks.Review.Issues, "revmux_path_overlap") {
		t.Fatalf("expected revmux_path_overlap for binary dir containing dataDir, got %+v", rep.Checks.Review)
	}

	assertRevmuxBinaryDirSeparatorRejected(t, s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, pBadRevmux.ID, artelctlBin, validProfile, revmuxCfg, revmuxHome, toolsRoot, marker)
	assertProfileHomeProjectOverlap(t, s, baseH, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, artelctlBin, goodBin)

	request(t, h, "GET", "/v1/projects/"+uuid.NewV4().String()+"/readiness", "", "", 404)
	request(t, h, "GET", "/v1/projects/not-a-uuid/readiness", "", "", 400)
	request(t, h, "GET", "/v1/projects/"+pBadProfile.ID+"/readiness?extra=1", "", "", 400)
}

func assertProfileHomeProjectOverlap(t *testing.T, s *store.Store, baseH http.Handler, paths local.Paths, instance, artelctlBin, goodBin string) {
	t.Helper()
	// Place repo and sibling HOME directories under a shared parent so we can test
	// nested, equal, parent, and sibling HOME placements for both roles.
	parent := canonicalTempDir(t)
	repo := filepath.Join(parent, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	initGitAtDir(t, repo)

	nestedCoordHome := filepath.Join(repo, ".coordinator-home")
	siblingCoordHome := filepath.Join(parent, "sibling-coord-home")
	siblingDevHome := filepath.Join(parent, "sibling-dev-home")
	for _, d := range []string{nestedCoordHome, siblingCoordHome, siblingDevHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Linked worktree checkout whose separate Git common dir lives inside mainRepo/.git.
	mainRepo, _ := initTestGitRepo(t, true)
	linkedDir := filepath.Join(canonicalTempDir(t), "linked-checkout")
	// #nosec G204 -- Fixed local git binary on test-owned temp directories.
	if out, err := exec.CommandContext(t.Context(), "git", "-C", mainRepo, "worktree", "add", "-b", "feature/linked", linkedDir).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v %s", err, out)
	}
	commonDirHome := filepath.Join(mainRepo, ".git", "canary-common-home")
	if err := os.MkdirAll(commonDirHome, 0o700); err != nil {
		t.Fatal(err)
	}

	pMain := createTestProject(t, baseH, "HomeOverlapMain", repo, domain.ReviewModeCoordinator)
	pLinked := createTestProject(t, baseH, "HomeOverlapLinked", linkedDir, domain.ReviewModeCoordinator)

	runCheck := func(projectID, coordHome, devHome string) (app.ProjectReadinessReport, []byte) {
		cfg := acp.Config{
			Artelctl:           artelctlBin,
			TurnTimeoutSeconds: 600,
			Projects: map[string]acp.Project{
				projectID: {
					Coordinator: acp.Profile{Command: []string{goodBin}, Home: coordHome, Model: "m"},
					Developer:   acp.Profile{Command: []string{goodBin}, Home: devHome, Model: "m"},
				},
			},
		}
		h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))
		return fetchReadiness(t, h, projectID)
	}

	for _, tc := range []struct {
		name, projectID, coordHome, devHome, role, hidden string
	}{
		{"coord_nested_in_repo", pMain.ID, nestedCoordHome, siblingDevHome, "coordinator", ".coordinator-home"},
		{"dev_equal_repo", pMain.ID, siblingCoordHome, repo, "developer", ""},
		{"coord_parent_of_repo", pMain.ID, parent, siblingDevHome, "coordinator", ""},
		{"dev_inside_linked_common_dir", pLinked.ID, siblingCoordHome, commonDirHome, "developer", "canary-common-home"},
		{"coord_parent_of_linked_common_dir", pLinked.ID, mainRepo, siblingDevHome, "coordinator", mainRepo},
	} {
		rep, body := runCheck(tc.projectID, tc.coordHome, tc.devHome)
		roleCheck := rep.Checks.ACP.Coordinator
		if tc.role == "developer" {
			roleCheck = rep.Checks.ACP.Developer
		}
		if rep.Ready || rep.Checks.ACP.Status != app.CheckFail || roleCheck.Status != app.CheckFail || roleCheck.HomeOK == nil || *roleCheck.HomeOK {
			t.Fatalf("%s: expected home_ok=false, role/ACP fail, ready=false; got ready=%v acp=%+v", tc.name, rep.Ready, rep.Checks.ACP)
		}
		if !hasIssueCode(roleCheck.Issues, "home_overlaps_project_root") {
			t.Fatalf("%s: expected home_overlaps_project_root, got %+v", tc.name, roleCheck.Issues)
		}
		if tc.hidden != "" && strings.Contains(string(body), tc.hidden) {
			t.Fatalf("%s: readiness leaked HOME token %q: %s", tc.name, tc.hidden, string(body))
		}
	}

	// Sibling HOME directories outside the repo and common dir pass readiness cleanly.
	assertSiblingHomesReady(t, runCheck, []string{pMain.ID, pLinked.ID}, siblingCoordHome, siblingDevHome)
}

func assertSiblingHomesReady(t *testing.T, runCheck func(projectID, coordHome, devHome string) (app.ProjectReadinessReport, []byte), projectIDs []string, coordHome, devHome string) {
	t.Helper()
	for _, projectID := range projectIDs {
		rep, _ := runCheck(projectID, coordHome, devHome)
		if !rep.Ready || rep.Checks.ACP.Status != app.CheckPass ||
			rep.Checks.ACP.Coordinator.HomeOK == nil || !*rep.Checks.ACP.Coordinator.HomeOK ||
			rep.Checks.ACP.Developer.HomeOK == nil || !*rep.Checks.ACP.Developer.HomeOK {
			t.Fatalf("project %s with sibling HOME dirs: expected ready=true, got ready=%v acp=%+v", projectID, rep.Ready, rep.Checks.ACP)
		}
	}
}

func initGitAtDir(t *testing.T, dir string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		// #nosec G204 -- Fixed local git binary on test-owned temp directory.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + dir,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Artel Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Artel Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial")
}

func assertRevmuxBinaryDirSeparatorRejected(t *testing.T, s *store.Store, paths local.Paths, instance, projectID, artelctlBin string, profile acp.Profile, revmuxCfg, revmuxHome, toolsRoot, marker string) {
	t.Helper()
	sepDir := filepath.Join(toolsRoot, "tools:pilot")
	sepBin := writeSentinelExecutable(t, sepDir, "revmux", marker)
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			projectID: {
				Coordinator: profile,
				Developer:   profile,
				Review: &acp.ReviewConfig{
					Binary:    sepBin,
					ConfigDir: revmuxCfg,
					Home:      revmuxHome,
				},
			},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))
	rep, body := fetchReadiness(t, h, projectID)
	if rep.Ready || rep.Checks.Review.Status != app.CheckFail || rep.Checks.Review.BinaryOK == nil || *rep.Checks.Review.BinaryOK {
		t.Fatalf("expected ready=false and binary_ok=false for revmux binary dir with PATH separator, got ready=%v review=%+v", rep.Ready, rep.Checks.Review)
	}
	if !hasIssueCode(rep.Checks.Review.Issues, "revmux_binary_path_invalid") {
		t.Fatalf("expected revmux_binary_path_invalid, got %+v", rep.Checks.Review.Issues)
	}
	if strings.Contains(string(body), "tools:pilot") || strings.Contains(string(body), sepBin) {
		t.Fatalf("readiness response leaked binary path: %s", string(body))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("readiness check executed revmux binary during path separator check")
	}
}

func TestProjectReadinessGitReftableSupport(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	reftableRepo, head := initTestGitRepoWithFormat(t, true, "reftable")
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "marker")
	artelctlBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "bin"), "artelctl", marker)
	adapterBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "adapter", marker)
	goodHome := canonicalTempDir(t)

	baseH := New(t.Context(), s)
	p := createTestProject(t, baseH, "ReftableRepo", reftableRepo, domain.ReviewModeCoordinator)
	validProfile := acp.Profile{Command: []string{adapterBin}, Home: goodHome, Model: "m"}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			p.ID: {Coordinator: validProfile, Developer: validProfile},
		},
	}
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg)))

	// Writable reftable repository passes readiness despite refs/heads being a stub file.
	rep, _ := fetchReadiness(t, h, p.ID)
	ws := rep.Checks.Workspace
	if !rep.Ready || ws.Status != app.CheckPass || !ws.GitRepository || !ws.HeadCommitPresent || ws.HeadRevision == nil || *ws.HeadRevision != head || !ws.WorktreeConstraintsOK {
		t.Fatalf("expected writable reftable repo ready=true, got ready=%v ws=%+v", rep.Ready, ws)
	}

	if os.Geteuid() == 0 {
		t.Skip("chmod read-only directory checks do not deny root")
	}
	// Read-only .git/reftable fails worktree_constraints_ok and ready while HEAD remains readable.
	reftableDir := filepath.Join(reftableRepo, ".git", "reftable")
	if err := os.Chmod(reftableDir, 0o500); err != nil { // #nosec G302 -- Read-only traversable directory for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(reftableDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.

	repRO, bodyRO := fetchReadiness(t, h, p.ID)
	wsRO := repRO.Checks.Workspace
	if repRO.Ready || !wsRO.GitRepository || !wsRO.HeadCommitPresent || wsRO.HeadRevision == nil || *wsRO.HeadRevision != head {
		t.Fatalf("expected readable HEAD with ready=false for read-only reftable, got ready=%v ws=%+v", repRO.Ready, wsRO)
	}
	if wsRO.WorktreeConstraintsOK || wsRO.Status != app.CheckFail || !hasIssueCode(wsRO.Issues, "git_metadata_not_writable") {
		t.Fatalf("expected git_metadata_not_writable for read-only reftable, got %+v", wsRO)
	}
	if strings.Contains(string(bodyRO), reftableDir) || strings.Contains(string(bodyRO), ".git") {
		t.Fatalf("readiness response leaked reftable path: %s", string(bodyRO))
	}
}

func TestProjectReadinessReviewsRootParentNotWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod read-only directory checks do not deny root")
	}
	// Pre-create data and .worktrees inside parentDir, leave .reviews absent,
	// then make parentDir read-only to isolate the .reviews parent check from .worktrees.
	parentDir := filepath.Join(canonicalTempDir(t), "daemon-parent")
	dataDir := filepath.Join(parentDir, "data")
	wtRoot := dataDir + ".worktrees"
	reviewsRoot := dataDir + ".reviews"
	for _, d := range []string{dataDir, wtRoot} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(canonicalTempDir(t), "token")
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	repo, _ := initTestGitRepo(t, true)
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "never-ran.marker")
	artelctlBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "bin"), "artelctl", marker)
	adapterBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "adapter", marker)
	revmuxBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "revbin"), "revmux", marker)
	goodHome := canonicalTempDir(t)
	revCfgDir := canonicalTempDir(t)
	revHome := canonicalTempDir(t)

	baseH := New(t.Context(), s)
	p := createTestProject(t, baseH, "RevmuxParentRO", repo, domain.ReviewModeRevmux)
	validProfile := acp.Profile{Command: []string{adapterBin}, Home: goodHome, Model: "m"}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			p.ID: {
				Coordinator: validProfile,
				Developer:   validProfile,
				Review: &acp.ReviewConfig{
					Binary:    revmuxBin,
					ConfigDir: revCfgDir,
					Home:      revHome,
				},
			},
		},
	}

	if err := os.Chmod(parentDir, 0o500); err != nil { // #nosec G302 -- Read-only traversable parent directory for test.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentDir, 0o700) }) // #nosec G302 -- Restore owner directory mode for TempDir cleanup.

	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg)))
	rep, body := fetchReadiness(t, h, p.ID)

	if rep.Checks.Workspace.Status != app.CheckPass || !rep.Checks.Workspace.WorktreeConstraintsOK {
		t.Fatalf("expected pre-created .worktrees to pass workspace check, got %+v", rep.Checks.Workspace)
	}
	if rep.Checks.ACP.Status != app.CheckPass {
		t.Fatalf("expected ACP check pass, got %+v", rep.Checks.ACP)
	}
	if rep.Ready || rep.Checks.Review.Status != app.CheckFail || rep.Checks.Review.ReviewsRootOK == nil || *rep.Checks.Review.ReviewsRootOK {
		t.Fatalf("expected ready=false and reviews_root_ok=false, got ready=%v review=%+v", rep.Ready, rep.Checks.Review)
	}
	if !hasIssueCode(rep.Checks.Review.Issues, "reviews_root_not_writable") {
		t.Fatalf("expected reviews_root_not_writable, got %+v", rep.Checks.Review.Issues)
	}
	if strings.Contains(string(body), parentDir) || strings.Contains(string(body), reviewsRoot) {
		t.Fatalf("readiness response leaked reviews root path: %s", string(body))
	}
	for _, absent := range []string{reviewsRoot, marker} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("readiness unexpectedly created or executed %s", absent)
		}
	}
}

func assertReadinessDevLaunchFail(t *testing.T, s *store.Store, paths local.Paths, instance, projectID string, cfg acp.Config, wantCode string, secrets ...string) {
	t.Helper()
	h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))
	rep, raw := fetchReadiness(t, h, projectID)
	if rep.Ready || rep.Checks.ACP.Coordinator.Status != app.CheckPass ||
		rep.Checks.ACP.Developer.Status != app.CheckFail ||
		rep.Checks.ACP.Developer.ExecutableOK == nil || *rep.Checks.ACP.Developer.ExecutableOK ||
		!hasIssueCode(rep.Checks.ACP.Developer.Issues, wantCode) {
		t.Fatalf("expected developer %s while coordinator passes, got %+v", wantCode, rep.Checks.ACP)
	}
	for _, secret := range secrets {
		if secret != "" && strings.Contains(string(raw), secret) {
			t.Fatalf("readiness response leaked %q: %s", secret, raw)
		}
	}
}

func TestProjectReadinessVerifiesLaunchDependenciesWithoutExecution(t *testing.T) {
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	repo, _ := initTestGitRepo(t, true)
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "never-ran.marker")

	artelctlDir := filepath.Join(toolsRoot, "ctl-bin")
	artelctlBin := writeSentinelExecutable(t, artelctlDir, "artelctl", marker)
	// Non-shebang synthetic node in dirname(artelctl) for shebang env -S node resolution.
	// #nosec G306 -- Synthetic non-shebang executable fixture in test-owned temp directory.
	if err := os.WriteFile(filepath.Join(artelctlDir, "node"), []byte("synthetic-node-binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	sentinelNodeDir := filepath.Join(toolsRoot, "sentinel-node")
	sentinelNode := writeSentinelExecutable(t, sentinelNodeDir, "node", marker)
	codexCLI := writeSentinelExecutable(t, filepath.Join(toolsRoot, "cli"), "codex", marker)
	codexAdapter := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "codex-acp", marker)
	shebangAdapter := filepath.Join(toolsRoot, "adapters", "shebang-adapter")
	// #nosec G306 -- Synthetic executable fixture in test-owned temp directory.
	if err := os.WriteFile(shebangAdapter, []byte("#!/usr/bin/env -S NAME=value CODEX_PATH="+codexCLI+" node\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	coordHome := canonicalTempDir(t)
	devHome := canonicalTempDir(t)
	baseH := New(t.Context(), s)
	p := createTestProject(t, baseH, "LaunchDeps", repo, domain.ReviewModeCoordinator)

	makeCfg := func(coordCmd, devCmd []string) acp.Config {
		return acp.Config{
			Artelctl:           artelctlBin,
			TurnTimeoutSeconds: 600,
			Projects: map[string]acp.Project{
				p.ID: {
					Coordinator: acp.Profile{Command: coordCmd, Home: coordHome, Model: "m"},
					Developer:   acp.Profile{Command: devCmd, Home: devHome, Model: "m"},
				},
			},
		}
	}

	// 1. Both roles pass with wrapped env/CODEX_PATH and shebang env -S node via dirname(artelctl) PATH.
	readyCfg := makeCfg(
		[]string{envBin, "SECRET_OPT=CANARY_SECRET_1", "CODEX_PATH=" + codexCLI, codexAdapter},
		[]string{shebangAdapter, "--canary-arg"},
	)
	hReady := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, readyCfg)))
	repReady, rawReady := fetchReadiness(t, hReady, p.ID)
	if !repReady.Ready || repReady.Checks.ACP.Coordinator.Status != app.CheckPass || repReady.Checks.ACP.Developer.Status != app.CheckPass {
		t.Fatalf("expected ready=true for wrapped profiles, got %+v", repReady.Checks.ACP)
	}
	if strings.Contains(string(rawReady), "CANARY_SECRET_1") || strings.Contains(string(rawReady), toolsRoot) {
		t.Fatalf("ready response leaked private value or path: %s", rawReady)
	}

	// 2. Broken dependency in one role fails only that role's executable_ok without executing anything or leaking secrets.
	missingScript := filepath.Join(toolsRoot, "dist", "missing-canary-script.mjs")
	assertReadinessDevLaunchFail(t, s, paths, instance, p.ID,
		makeCfg(
			[]string{envBin, "SECRET_OPT=CANARY_SECRET_2", "CODEX_PATH=" + codexCLI, codexAdapter},
			[]string{sentinelNode, missingScript, "--canary-arg"},
		),
		"launch_script_not_found", toolsRoot, missingScript, "CANARY_SECRET_2", "--canary-arg",
	)

	// 3. Nested #! script interpreter on PATH fails readiness cleanly without executing anything.
	assertReadinessDevLaunchFail(t, s, paths, instance, p.ID,
		makeCfg(
			[]string{envBin, "CODEX_PATH=" + codexCLI, codexAdapter},
			[]string{envBin, "PATH=" + sentinelNodeDir, shebangAdapter},
		),
		"launch_shebang_invalid", toolsRoot, sentinelNodeDir,
	)

	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("readiness check unexpectedly executed a sentinel binary")
	}
}

func TestProjectReadinessRejectsColonInArtelctlDirForBothRoles(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	repo, _ := initTestGitRepo(t, true)
	toolsRoot := canonicalTempDir(t)
	marker := filepath.Join(toolsRoot, "never-ran.marker")

	adapterBin := writeSentinelExecutable(t, filepath.Join(toolsRoot, "adapters"), "adapter", marker)
	shebangAdapter := filepath.Join(toolsRoot, "adapters", "shebang-adapter")
	// #nosec G306 -- Synthetic executable fixture in test-owned temp directory.
	if err := os.WriteFile(shebangAdapter, []byte("#!/usr/bin/env node\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	coordHome := canonicalTempDir(t)
	devHome := canonicalTempDir(t)
	p := createTestProject(t, New(t.Context(), s), "ColonArtelctlPATH", repo, domain.ReviewModeCoordinator)

	relArtelctl := writeSentinelExecutable(t, filepath.Join(toolsRoot, "artel:bin"), "artelctl", marker)
	absArtelctl := writeSentinelExecutable(t, filepath.Join(toolsRoot, "artel:", "extra"), "artelctl", marker)

	for _, tc := range []struct {
		name, artelctl string
	}{
		{"relative_segment_after_colon", relArtelctl},
		{"absolute_segment_after_colon", absArtelctl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := acp.Config{
				Artelctl:           tc.artelctl,
				TurnTimeoutSeconds: 600,
				Projects: map[string]acp.Project{
					p.ID: {
						Coordinator: acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "m"},
						Developer:   acp.Profile{Command: []string{shebangAdapter}, Home: devHome, Model: "m"},
					},
				},
			}
			h := New(t.Context(), s, WithProjectReadiness(app.NewProjectReadiness(s, paths, instance, true, cfg)))
			rep, raw := fetchReadiness(t, h, p.ID)
			if rep.Ready || rep.Checks.ACP.Status != app.CheckFail {
				t.Fatalf("expected ready=false and ACP fail, got ready=%v acp=%+v", rep.Ready, rep.Checks.ACP)
			}
			for roleName, role := range map[string]app.RoleReadinessCheck{
				"coordinator": rep.Checks.ACP.Coordinator,
				"developer":   rep.Checks.ACP.Developer,
			} {
				if role.Status != app.CheckFail || role.ExecutableOK == nil || *role.ExecutableOK ||
					!hasIssueCode(role.Issues, "launch_path_invalid") {
					t.Fatalf("%s: expected executable_ok=false with launch_path_invalid, got %+v", roleName, role)
				}
			}
			for _, secret := range []string{toolsRoot, tc.artelctl, "artel:bin", "artel:"} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("readiness response leaked %q: %s", secret, raw)
				}
			}
		})
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("readiness check unexpectedly executed a sentinel binary")
	}
}
