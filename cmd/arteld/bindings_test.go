package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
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
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func writeExecutableScript(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Synthetic test-owned executable stub inside private TempDir.
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonColdStartWithCatalogAndZeroProjects(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "arteld")
	buildTestDaemon(t, binary, base)

	data := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	acpCfgPath := filepath.Join(base, "private", "acp-catalog.json")
	coordHome := filepath.Join(base, "homes", "coord")
	devHome := filepath.Join(base, "homes", "dev")
	for _, dir := range []string{coordHome, devHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	stubBin := filepath.Join(base, "bin", "artelctl")
	writeExecutableScript(t, stubBin, "#!/bin/sh\nexit 0\n")

	catalog := acp.Config{
		Artelctl:           stubBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{stubBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{stubBin}, Home: devHome, Model: "gemini-neon"},
		},
	}
	raw, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(acpCfgPath, raw, false); err != nil {
		t.Fatal(err)
	}

	env := []string{"HOME=" + base, "XDG_DATA_HOME=" + filepath.Join(base, "xdg-data")}
	args := []string{
		"--listen", "127.0.0.1:0",
		"--data-dir", data,
		"--token-file", tokenPath,
		"--acp-config", acpCfgPath,
	}

	d := startTestDaemon(t, binary, args, env)
	token, err := local.ReadToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm daemon stays alive with zero configured projects rather than exiting immediately.
	time.Sleep(250 * time.Millisecond)
	assertDaemonResponse(t, t.Context(), d.address, "/healthz", "", 200)
	snap := fetchDaemonJSON[struct {
		Projects []domain.Project `json:"projects"`
	}](t, t.Context(), d.address, "/v1/snapshot", token)
	if len(snap.Projects) != 0 {
		t.Fatalf("expected 0 projects on cold start, got %d", len(snap.Projects))
	}
	assertACPLockState(t, data, true)

	stopTestDaemon(t, d, token, base)
	assertUnlocked(t, data)
	assertACPLockState(t, data, false)
}

type boundRestartFixture struct {
	base            string
	binary          string
	data            string
	tokenPath       string
	acpCfgPath      string
	adapterLog      string
	projA           domain.Project
	projB           domain.Project
	devB            acp.Profile
	matchingCatalog acp.Config
	env             []string
	args            []string
}

func setupBoundRestartFixture(t *testing.T) boundRestartFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "arteld")
	buildTestDaemon(t, binary, base)

	data := filepath.Join(base, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(base, "private", "owner.token")
	acpCfgPath := filepath.Join(base, "private", "acp-catalog.json")

	repoA := filepath.Join(base, "repo-a")
	repoB := filepath.Join(base, "repo-b")
	coordHome := filepath.Join(base, "homes", "coord")
	devAHome := filepath.Join(base, "homes", "dev-a")
	devBHome := filepath.Join(base, "homes", "dev-b")
	for _, dir := range []string{repoA, repoB, coordHome, devAHome, devBHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initRestartGitRepo(t, base, repoA)
	initRestartGitRepo(t, base, repoB)

	stubBin := filepath.Join(base, "bin", "artelctl")
	adapterLog := filepath.Join(base, "adapter-b.log")
	adapterBin := filepath.Join(base, "bin", "fake-adapter")
	writeExecutableScript(t, stubBin, "#!/bin/sh\nexit 0\n")
	writeExecutableScript(t, adapterBin, "#!/bin/sh\nprintf 'invoked\\n' >> '"+adapterLog+"'\nexit 1\n")

	coord := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	devA := acp.Profile{Command: []string{adapterBin}, Home: devAHome, Model: "gemini-neon"}
	devB := acp.Profile{Command: []string{adapterBin}, Home: devBHome, Model: "claude-opus"}

	db, err := store.Open(t.Context(), filepath.Join(data, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(db)
	registerProject := func(name, root string) domain.Project {
		t.Helper()
		res, execErr := svc.Execute(t.Context(), uuid.NewV4().String(), "POST", "/projects", app.Command{
			Action:   app.CreateProject,
			Name:     &name,
			RootPath: &root,
		})
		if execErr != nil {
			t.Fatal(execErr)
		}
		var p domain.Project
		if unmarshalErr := json.Unmarshal(res.Body, &p); unmarshalErr != nil {
			t.Fatal(unmarshalErr)
		}
		return p
	}
	projA := registerProject("Project A", repoA)
	projB := registerProject("Project B", repoB)
	bind := func(p domain.Project, devName string, dev acp.Profile) {
		t.Helper()
		if _, bindErr := db.CreateProjectACPBinding(t.Context(), store.Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: p.ID,
		}, domain.ProjectACPBinding{
			ProjectID:             p.ID,
			CanonicalRoot:         p.RootPath,
			RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
			ObjectFormat:          "sha1",
			Coordinator:           domain.ProfileRef{Name: "coord-p", Version: coord.Version()},
			Developer:             domain.ProfileRef{Name: devName, Version: dev.Version()},
			MaxConcurrentRequests: 1,
		}); bindErr != nil {
			t.Fatal(bindErr)
		}
	}
	bind(projA, "dev-a-p", devA)
	bind(projB, "dev-b-p", devB)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	matchingCatalog := acp.Config{
		Artelctl:           stubBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord-p": coord,
			"dev-a-p": devA,
			"dev-b-p": devB,
		},
	}
	return boundRestartFixture{
		base:            base,
		binary:          binary,
		data:            data,
		tokenPath:       tokenPath,
		acpCfgPath:      acpCfgPath,
		adapterLog:      adapterLog,
		projA:           projA,
		projB:           projB,
		devB:            devB,
		matchingCatalog: matchingCatalog,
		env:             []string{"HOME=" + base, "XDG_DATA_HOME=" + filepath.Join(base, "xdg-data"), "PATH=/usr/local/bin:/usr/bin:/bin"},
		args:            []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath, "--acp-config", acpCfgPath},
	}
}

func (f boundRestartFixture) writeCatalog(t *testing.T, cfg acp.Config) {
	t.Helper()
	dataBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(f.acpCfgPath, dataBytes, true); err != nil {
		t.Fatal(err)
	}
}

func assertDriftedDaemonCycle(t *testing.T, fx boundRestartFixture, cfg acp.Config, token string, wantCode acp.BindingIssueCode, forbidden ...string) {
	t.Helper()
	fx.writeCatalog(t, cfg)
	d := startTestDaemon(t, fx.binary, fx.args, fx.env)
	time.Sleep(350 * time.Millisecond)
	repA := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d.address, "/v1/projects/"+fx.projA.ID+"/readiness", token)
	repB := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d.address, "/v1/projects/"+fx.projB.ID+"/readiness", token)
	if !repA.Ready || repB.Ready {
		t.Fatalf("expected A ready and B not ready (%s): A=%+v B=%+v", wantCode, repA, repB)
	}
	rawRepB, _ := json.Marshal(repB)
	if !strings.Contains(string(rawRepB), string(wantCode)) {
		t.Fatalf("expected %s for B, got %s", wantCode, rawRepB)
	}
	for _, secret := range forbidden {
		if strings.Contains(string(rawRepB), secret) {
			t.Fatalf("readiness leaked %q: %s", secret, rawRepB)
		}
	}
	if _, statErr := os.Stat(fx.adapterLog); !os.IsNotExist(statErr) {
		t.Fatalf("project B launched adapter unexpectedly (log exists: %v)", statErr)
	}
	stopTestDaemon(t, d, token, fx.base)
}

func TestDaemonRestartVerifiesBoundProfileVersionsWithoutSilentSubstitution(t *testing.T) {
	fx := setupBoundRestartFixture(t)
	fx.writeCatalog(t, fx.matchingCatalog)

	// 1. Start with matching catalog: both A and B report ready=true.
	d1 := startTestDaemon(t, fx.binary, fx.args, fx.env)
	token, err := local.ReadToken(fx.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	repA1 := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d1.address, "/v1/projects/"+fx.projA.ID+"/readiness", token)
	repB1 := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d1.address, "/v1/projects/"+fx.projB.ID+"/readiness", token)
	if !repA1.Ready || !repB1.Ready {
		t.Fatalf("expected both projects ready on matching catalog: A=%+v B=%+v", repA1, repB1)
	}
	stopTestDaemon(t, d1, token, fx.base)

	// Add a ready request on Project B before restarting with modified/missing profiles.
	db, err := store.Open(t.Context(), filepath.Join(fx.data, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: fx.projB.ID, Goal: "Must not run with drifted profile",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 2a. Restart with modified dev-b-p: fails closed without launching adapter.
	driftedCatalog := acp.CloneConfig(fx.matchingCatalog)
	driftedDevB := fx.devB
	driftedDevB.Model = "claude-opus-drifted"
	driftedCatalog.Profiles["dev-b-p"] = driftedDevB
	assertDriftedDaemonCycle(t, fx, driftedCatalog, token, acp.BindingIssueProfileVersionMismatch, "dev-b-p", "claude-opus-drifted")

	// 2b. Restart with dev-b-p removed: fails closed without launching adapter.
	missingCatalog := acp.CloneConfig(fx.matchingCatalog)
	delete(missingCatalog.Profiles, "dev-b-p")
	assertDriftedDaemonCycle(t, fx, missingCatalog, token, acp.BindingIssueProfileMissing, "dev-b-p")

	// 3. Restore exact original catalog and restart: B verifies cleanly again.
	fx.writeCatalog(t, fx.matchingCatalog)
	d3 := startTestDaemon(t, fx.binary, fx.args, fx.env)
	repB3 := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d3.address, "/v1/projects/"+fx.projB.ID+"/readiness", token)
	if !repB3.Ready {
		t.Fatalf("expected project B ready after restoring matching profile version: %+v", repB3)
	}
	stopTestDaemon(t, d3, token, fx.base)

	// 4. Replace project B's Git repo in-place with a sha256 repo (exact same CanonicalRoot and .git path):
	//    daemon startup verification must fail closed for B while A stays ready and B never launches an adapter.
	if err := os.RemoveAll(fx.projB.RootPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fx.projB.RootPath, 0o700); err != nil {
		t.Fatal(err)
	}
	runRestartGit := func(args ...string) {
		t.Helper()
		// #nosec G204 -- Fixed local git setup in test-owned workspace.
		c := exec.CommandContext(t.Context(), "git", append([]string{"-C", fx.projB.RootPath}, args...)...)
		c.Env = []string{"HOME=" + fx.base, "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
		if out, gitErr := c.CombinedOutput(); gitErr != nil {
			t.Fatalf("git %v: %v %s", args, gitErr, out)
		}
	}
	runRestartGit("init", "-q", "--object-format=sha256")
	if err := os.WriteFile(filepath.Join(fx.projB.RootPath, "README.md"), []byte("sha256\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runRestartGit("add", "README.md")
	runRestartGit("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "init sha256")
	assertDriftedDaemonCycle(t, fx, fx.matchingCatalog, token, acp.BindingIssueObjectFormatMismatch, "dev-b-p")
}

func postDaemonAttach(t *testing.T, address, token, key string, payload []byte) (int, []byte) {
	t.Helper()
	client := localtest.Daemon(t, "https://"+address).HTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+address+"/v1/projects/attach", bytes.NewReader(payload))
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	resp, doErr := client.Do(req)
	if doErr != nil {
		t.Fatal(doErr)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return resp.StatusCode, body
}

func assertDaemonProfilesSafe(t *testing.T, address, token string) {
	t.Helper()
	profiles := fetchDaemonJSON[app.ACPProfileCatalogResponse](t, t.Context(), address, "/v1/acp/profiles", token)
	rawProfiles, _ := json.Marshal(profiles)
	if !profiles.ACPConfigLoaded || len(profiles.Profiles) != 2 {
		t.Fatalf("unexpected live /v1/acp/profiles: %s", rawProfiles)
	}
	for _, secret := range []string{"canary-coord-home", "canary-dev-home", "canary-adapter-bin"} {
		if strings.Contains(string(rawProfiles), secret) {
			t.Fatalf("/v1/acp/profiles leaked %q: %s", secret, rawProfiles)
		}
	}
}

func TestDaemonLiveAttachFromZeroProjectsAndSurvivesRestart(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "arteld")
	buildTestDaemon(t, binary, base)

	data := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	acpCfgPath := filepath.Join(base, "private", "acp-catalog.json")
	coordHome := filepath.Join(base, "homes", "canary-coord-home")
	devHome := filepath.Join(base, "homes", "canary-dev-home")
	repoA := filepath.Join(base, "repo-a")
	for _, dir := range []string{coordHome, devHome, repoA} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initRestartGitRepo(t, base, repoA)
	// #nosec G204 -- Fixed local git rev-parse in test-owned temp directory.
	headOut, err := exec.CommandContext(t.Context(), "git", "-C", repoA, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v %s", err, headOut)
	}
	headSHA := strings.TrimSpace(string(headOut))

	adapterLog := filepath.Join(base, "adapter-invoked.log")
	stubBin := filepath.Join(base, "bin", "artelctl")
	adapterBin := filepath.Join(base, "bin", "canary-adapter-bin")
	writeExecutableScript(t, stubBin, "#!/bin/sh\nexit 0\n")
	writeExecutableScript(t, adapterBin, "#!/bin/sh\nprintf 'invoked\\n' >> '"+adapterLog+"'\nexit 1\n")

	coord := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	dev := acp.Profile{Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"}
	rawCfg, err := json.Marshal(acp.Config{
		Artelctl:           stubBin,
		TurnTimeoutSeconds: 120,
		Profiles:           map[string]acp.Profile{"coord": coord, "dev": dev},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(acpCfgPath, rawCfg, false); err != nil {
		t.Fatal(err)
	}

	env := []string{"HOME=" + base, "XDG_DATA_HOME=" + filepath.Join(base, "xdg-data"), "PATH=/usr/local/bin:/usr/bin:/bin"}
	args := []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath, "--acp-config", acpCfgPath}

	d1 := startTestDaemon(t, binary, args, env)
	token, err := local.ReadToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	assertDaemonProfilesSafe(t, d1.address, token)

	attachKey := uuid.NewV4().String()
	attachBody, err := json.Marshal(map[string]any{
		"name":                     "Live Zero-To-One",
		"root_path":                repoA,
		"expected_head":            headSHA,
		"expected_object_format":   "sha1",
		"expected_repo_common_dir": filepath.Join(repoA, ".git"),
		"coordinator":              map[string]any{"name": "coord", "version": coord.Version()},
		"developer":                map[string]any{"name": "dev", "version": dev.Version()},
	})
	if err != nil {
		t.Fatal(err)
	}
	status1, body1 := postDaemonAttach(t, d1.address, token, attachKey, attachBody)
	if status1 != http.StatusCreated {
		t.Fatalf("live attach failed: status=%d body=%s", status1, body1)
	}
	var receipt1 domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(body1, &receipt1); err != nil || !receipt1.CreatedProject || receipt1.HeadRevision != headSHA {
		t.Fatalf("unexpected live attach receipt: %+v err=%v", receipt1, err)
	}
	if rep1 := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d1.address, "/v1/projects/"+receipt1.Project.ID+"/readiness", token); !rep1.Ready {
		t.Fatalf("expected attached project ready without restart: %+v", rep1)
	}
	stopTestDaemon(t, d1, token, base)

	d2 := startTestDaemon(t, binary, args, env)
	if rep2 := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), d2.address, "/v1/projects/"+receipt1.Project.ID+"/readiness", token); !rep2.Ready {
		t.Fatalf("expected attached project ready after restart: %+v", rep2)
	}
	status2, body2 := postDaemonAttach(t, d2.address, token, attachKey, attachBody)
	if status2 != http.StatusCreated || string(body2) != string(body1) {
		t.Fatalf("post-restart idempotent replay diverged: status=%d body=%s vs %s", status2, body2, body1)
	}
	list := fetchDaemonJSON[struct {
		Items []app.ProjectSummary `json:"items"`
	}](t, t.Context(), d2.address, "/v1/projects", token)
	if len(list.Items) != 1 || list.Items[0].ID != receipt1.Project.ID {
		t.Fatalf("expected exactly 1 project after restart+replay, got %+v", list.Items)
	}
	if _, statErr := os.Stat(adapterLog); !os.IsNotExist(statErr) {
		t.Fatalf("adapter invoked unexpectedly: %v", statErr)
	}
	stopTestDaemon(t, d2, token, base)
}

func buildTestCLI(t *testing.T, binary, scope string) {
	t.Helper()
	if reuseCachedTestBinary("artelctl", binary, scope) {
		return
	}
	flags := "-X github.com/lllypuk/artel/internal/local.ownerLockBase=" + scope
	// #nosec G204 -- Builds only the local artelctl binary with an isolated test owner scope.
	if output, err := exec.CommandContext(t.Context(), "go", "build", "-ldflags", flags, "-o", binary, "../artelctl").CombinedOutput(); err != nil {
		t.Fatalf("build artelctl: %v: %s", err, output)
	}
}

func runIsolatedProjectsCLI(t *testing.T, binary string, env []string, wantCode int, args ...string) string {
	t.Helper()
	// #nosec G204 -- Executes the test-built artelctl binary with table-defined arguments and isolated env.
	cmd := exec.CommandContext(t.Context(), binary, append([]string{"projects"}, args...)...)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	gotCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			gotCode = exitErr.ExitCode()
		} else {
			t.Fatalf("artelctl projects %v exec failed: %v", args, err)
		}
	}
	if gotCode != wantCode {
		t.Fatalf("artelctl projects %v: got exit %d want %d\nstdout=%s\nstderr=%s", args, gotCode, wantCode, stdout.String(), stderr.String())
	}
	if wantCode == 0 && stderr.Len() != 0 {
		t.Fatalf("artelctl projects %v unexpected stderr: %s", args, stderr.String())
	}
	return stdout.String()
}

func assertContainsAll(t *testing.T, label, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Fatalf("%s missing %q:\n%s", label, want, text)
		}
	}
}

func assertContainsNone(t *testing.T, label, text string, forbidden ...string) {
	t.Helper()
	for _, secret := range forbidden {
		if strings.Contains(text, secret) {
			t.Fatalf("%s leaked %q", label, secret)
		}
	}
}

func sendDaemonJSONRequest(t *testing.T, address, token, method, path, key string, payload []byte) (int, []byte) {
	t.Helper()
	client := localtest.Daemon(t, "https://"+address).HTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	var bodyReader io.Reader
	if payload != nil {
		bodyReader = bytes.NewReader(payload)
	}
	req, reqErr := http.NewRequestWithContext(t.Context(), method, "https://"+address+path, bodyReader)
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, doErr := client.Do(req)
	if doErr != nil {
		t.Fatal(doErr)
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	return resp.StatusCode, body
}

func TestDaemonCatalogColdStartToLiveAttachCLIE2E(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	daemonBin := filepath.Join(binDir, "arteld")
	cliBin := filepath.Join(binDir, "artelctl")
	buildTestDaemon(t, daemonBin, binDir)
	buildTestCLI(t, cliBin, binDir)

	sentinelLog := filepath.Join(base, "sentinel.log")
	sentinelBody := "#!/bin/sh\nprintf 'invoked\\n' >> '" + sentinelLog + "'\nexit 1\n"
	codexAdapter := filepath.Join(binDir, "codex-acp")
	agyAdapter := filepath.Join(binDir, "agy")
	writeExecutableScript(t, codexAdapter, sentinelBody)
	writeExecutableScript(t, agyAdapter, sentinelBody)

	homeDir := filepath.Join(base, "home")
	coordHome := filepath.Join(base, "homes", "canary-coord-home")
	devHome := filepath.Join(base, "homes", "canary-dev-home")
	dataDir := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	acpCfgPath := filepath.Join(base, "private", "acp.json")
	repoDir := filepath.Join(base, "repo-e2e")
	for _, dir := range []string{homeDir, coordHome, devHome, repoDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initRestartGitRepo(t, base, repoDir)
	// #nosec G204 -- Fixed local git rev-parse in test-owned temp directory.
	headOut, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v %s", err, headOut)
	}
	headSHA := strings.TrimSpace(string(headOut))

	coordProf := acp.Profile{Command: []string{codexAdapter}, Home: coordHome, Model: "gpt-5.4"}
	devProf := acp.Profile{Command: []string{agyAdapter}, Home: devHome, Model: "gemini-neon"}
	rawCfg, err := json.Marshal(acp.Config{
		Artelctl:           cliBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"codex-coordinator": coordProf,
			"agy-developer":     devProf,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(acpCfgPath, rawCfg, false); err != nil {
		t.Fatal(err)
	}

	env := []string{
		"HOME=" + homeDir,
		"XDG_DATA_HOME=" + filepath.Join(homeDir, "xdg-data"),
		"XDG_CONFIG_HOME=" + filepath.Join(homeDir, "xdg-config"),
		"PATH=" + binDir + ":/usr/bin:/bin",
	}

	// 1. Start arteld cold with a trusted named-profile catalog and zero projects.
	daemonArgs := []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenPath, "--acp-config", acpCfgPath}
	d := startTestDaemon(t, daemonBin, daemonArgs, env)
	token, err := local.ReadToken(tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	// 2. Real artelctl projects profiles discovers the running verified TLS daemon (no --endpoint needed).
	profilesOut := runIsolatedProjectsCLI(t, cliBin, env, 0, "profiles", "--json", "--token-file", tokenPath)
	assertContainsAll(t, "profiles", profilesOut, `"acp_config_loaded":true`, `"codex-coordinator"`, `"agy-developer"`)
	assertContainsNone(t, "profiles", profilesOut, token, coordHome, devHome, codexAdapter, agyAdapter)

	// 3. Direct live attach via artelctl projects attach activates the project without restarting arteld.
	attachKey := uuid.NewV4().String()
	attachArgs := []string{
		"attach", "--json", "--token-file", tokenPath,
		"--name", "Live Catalog E2E",
		"--root", repoDir,
		"--expected-head", headSHA,
		"--expected-object-format", "sha1",
		"--expected-repo-common-dir", filepath.Join(repoDir, ".git"),
		"--coordinator", "codex-coordinator",
		"--coordinator-version", coordProf.Version(),
		"--developer", "agy-developer",
		"--developer-version", devProf.Version(),
		"--request-id", attachKey,
	}
	attachOut := runIsolatedProjectsCLI(t, cliBin, env, 0, attachArgs...)
	assertContainsAll(t, "live attach", attachOut, `"created_project":true`, `"head_revision":"`+headSHA+`"`)
	assertContainsNone(t, "live attach", attachOut, token, coordHome, devHome, codexAdapter, agyAdapter)
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(attachOut), &receipt); err != nil {
		t.Fatalf("decode attach receipt: %v\n%s", err, attachOut)
	}

	// 4. Readiness immediately reports ready=true with durable binding without restart.
	readyOut := runIsolatedProjectsCLI(t, cliBin, env, 0, "readiness", "--json", "--token-file", tokenPath, "--project", receipt.Project.ID)
	assertContainsAll(t, "live readiness", readyOut, `"ready":true`, `"binding_source":"durable"`, `"codex-coordinator"`, `"agy-developer"`)
	assertContainsNone(t, "live readiness", readyOut, token, coordHome, devHome, codexAdapter, agyAdapter)

	// 5. Same-key replay returns the exact original receipt; new-key re-attach fails closed (409) without duplicates.
	replayOut := runIsolatedProjectsCLI(t, cliBin, env, 0, attachArgs...)
	if strings.TrimSpace(replayOut) != strings.TrimSpace(attachOut) {
		t.Fatalf("idempotent attach replay diverged:\n%s\nvs\n%s", replayOut, attachOut)
	}
	_ = runIsolatedProjectsCLI(t, cliBin, env, 1,
		"attach", "--json", "--token-file", tokenPath,
		"--name", "Duplicate", "--root", repoDir,
		"--coordinator", "codex-coordinator", "--developer", "agy-developer",
	)
	listOut := runIsolatedProjectsCLI(t, cliBin, env, 0, "list", "--json", "--token-file", tokenPath, "--root", repoDir)
	var listResp struct {
		Items []app.ProjectSummary `json:"items"`
	}
	if err := json.Unmarshal([]byte(listOut), &listResp); err != nil || len(listResp.Items) != 1 || listResp.Items[0].ID != receipt.Project.ID {
		t.Fatalf("expected exactly 1 attached project in CLI list, got %s err=%v", listOut, err)
	}
	if _, statErr := os.Stat(sentinelLog); !os.IsNotExist(statErr) {
		t.Fatalf("catalog attach E2E unexpectedly launched a sentinel binary: %v", statErr)
	}
	stopTestDaemon(t, d, token, binDir)
}

type liveMutationDaemonFixture struct {
	base, binary, data, tokenPath, acpCfgPath, adapterLog string
	repoMain, headSHA, linkedCreate, linkedEdit           string
	env, args                                             []string
}

func setupLiveMutationDaemonFixture(t *testing.T) liveMutationDaemonFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(base, "arteld")
	buildTestDaemon(t, binary, base)

	data := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	acpCfgPath := filepath.Join(base, "private", "acp-catalog.json")
	coordHome := filepath.Join(base, "homes", "coord")
	devHome := filepath.Join(base, "homes", "dev")
	repoMain := filepath.Join(base, "repo-main")
	for _, dir := range []string{coordHome, devHome, repoMain} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initRestartGitRepo(t, base, repoMain)

	runGit := func(args ...string) string {
		t.Helper()
		// #nosec G204 -- Fixed local git command in test-owned temp directory.
		c := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoMain}, args...)...)
		c.Env = []string{"HOME=" + base, "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
		out, gitErr := c.CombinedOutput()
		if gitErr != nil {
			t.Fatalf("git %v: %v %s", args, gitErr, out)
		}
		return strings.TrimSpace(string(out))
	}
	headSHA := runGit("rev-parse", "HEAD")
	linkedCreate := filepath.Join(base, "repo-linked-create")
	linkedEdit := filepath.Join(base, "repo-linked-edit")
	runGit("worktree", "add", "-b", "linked-create", linkedCreate)
	runGit("worktree", "add", "-b", "linked-edit", linkedEdit)

	adapterLog := filepath.Join(base, "sentinel.log")
	stubBin := filepath.Join(base, "bin", "artelctl")
	adapterBin := filepath.Join(base, "bin", "fake-adapter")
	writeExecutableScript(t, stubBin, "#!/bin/sh\nexit 0\n")
	writeExecutableScript(t, adapterBin, "#!/bin/sh\nprintf 'invoked\\n' >> '"+adapterLog+"'\nexit 1\n")

	coord := acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"}
	dev := acp.Profile{Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"}
	rawCfg, err := json.Marshal(acp.Config{
		Artelctl:           stubBin,
		TurnTimeoutSeconds: 120,
		Profiles:           map[string]acp.Profile{"coord": coord, "dev": dev},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(acpCfgPath, rawCfg, false); err != nil {
		t.Fatal(err)
	}
	return liveMutationDaemonFixture{
		base: base, binary: binary, data: data, tokenPath: tokenPath, acpCfgPath: acpCfgPath,
		adapterLog: adapterLog, repoMain: repoMain, headSHA: headSHA,
		linkedCreate: linkedCreate, linkedEdit: linkedEdit,
		env:  []string{"HOME=" + base, "XDG_DATA_HOME=" + filepath.Join(base, "xdg-data"), "PATH=/usr/local/bin:/usr/bin:/bin"},
		args: []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath, "--acp-config", acpCfgPath},
	}
}

func mustPatchDaemonProject(t *testing.T, address, token, projID string, payload []byte) {
	t.Helper()
	if st, b := sendDaemonJSONRequest(t, address, token, http.MethodPatch, "/v1/projects/"+projID, uuid.NewV4().String(), payload); st != http.StatusOK {
		t.Fatalf("PATCH /v1/projects/%s failed: status=%d body=%s", projID, st, b)
	}
}

func assertDaemonReadinessState(t *testing.T, address, token, projID string, wantReady, wantConfigured bool, wantSource app.BindingSource, wantCode string) {
	t.Helper()
	rep := fetchDaemonJSON[app.ProjectReadinessReport](t, t.Context(), address, "/v1/projects/"+projID+"/readiness", token)
	raw, _ := json.Marshal(rep)
	if rep.Ready != wantReady || rep.Configured.ACPProjectConfigured != wantConfigured || (wantSource != "" && rep.Configured.BindingSource != wantSource) {
		t.Fatalf("readiness mismatch (want ready=%v configured=%v source=%s): %s", wantReady, wantConfigured, wantSource, raw)
	}
	if wantCode != "" && !strings.Contains(string(raw), wantCode) {
		t.Fatalf("readiness missing code %q: %s", wantCode, raw)
	}
}

func TestDaemonLiveProjectMutationsRefreshRuntimeWithoutRestart(t *testing.T) {
	fx := setupLiveMutationDaemonFixture(t)
	d := startTestDaemon(t, fx.binary, fx.args, fx.env)
	token, err := local.ReadToken(fx.tokenPath)
	if err != nil {
		t.Fatal(err)
	}

	attachBody, _ := json.Marshal(map[string]any{
		"name": "Live Main", "root_path": fx.repoMain, "expected_head": fx.headSHA,
		"coordinator": map[string]any{"name": "coord"}, "developer": map[string]any{"name": "dev"},
	})
	status, body := postDaemonAttach(t, d.address, token, uuid.NewV4().String(), attachBody)
	if status != http.StatusCreated {
		t.Fatalf("attach failed: status=%d body=%s", status, body)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	projID := receipt.Project.ID
	assertDaemonReadinessState(t, d.address, token, projID, true, true, app.BindingSourceDurable, "")

	createPayload, _ := json.Marshal(map[string]any{"name": "Linked Created", "root_path": fx.linkedCreate})
	if st, b := sendDaemonJSONRequest(t, d.address, token, http.MethodPost, "/v1/projects", uuid.NewV4().String(), createPayload); st != http.StatusCreated {
		t.Fatalf("POST /v1/projects failed: status=%d body=%s", st, b)
	}

	// PATCH root_path immediately flips readiness without restart (proves serveListeners passes api.WithACPRuntime).
	editRoot, _ := json.Marshal(map[string]any{"root_path": fx.linkedEdit, "expected_version": 1})
	mustPatchDaemonProject(t, d.address, token, projID, editRoot)
	assertDaemonReadinessState(t, d.address, token, projID, false, false, app.BindingSourceDurableInvalid, string(acp.BindingIssueRootMismatch))

	restoreRoot, _ := json.Marshal(map[string]any{"root_path": fx.repoMain, "expected_version": 2})
	mustPatchDaemonProject(t, d.address, token, projID, restoreRoot)
	assertDaemonReadinessState(t, d.address, token, projID, true, true, app.BindingSourceDurable, "")

	mustPatchDaemonProject(t, d.address, token, projID, []byte(`{"archived":true,"expected_version":3}`))
	assertDaemonReadinessState(t, d.address, token, projID, false, false, "", "")

	mustPatchDaemonProject(t, d.address, token, projID, []byte(`{"archived":false,"expected_version":4}`))
	assertDaemonReadinessState(t, d.address, token, projID, true, true, app.BindingSourceDurable, "")

	if _, statErr := os.Stat(fx.adapterLog); !os.IsNotExist(statErr) {
		t.Fatalf("live project mutations unexpectedly invoked adapter: %v", statErr)
	}
	stopTestDaemon(t, d, token, fx.base)
}
