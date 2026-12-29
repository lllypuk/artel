package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func newProjectAttachCLITestEnv(t *testing.T) (*projectCLITestEnv, *atomic.Pointer[string], string, acp.Config) {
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

	baseDir := canonicalProjectTempDir(t)
	marker := filepath.Join(baseDir, "cli-sentinel.log")
	binDir := filepath.Join(baseDir, "private-cli-bins")
	coordHome := filepath.Join(baseDir, "private-coord-home")
	devHome := filepath.Join(baseDir, "private-dev-home")
	revHome := filepath.Join(baseDir, "private-rev-home")
	revCfg := filepath.Join(baseDir, "private-rev-cfg")
	for _, dir := range []string{binDir, coordHome, devHome, revHome, revCfg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	adapterBin := writeProjectSentinel(t, binDir, "fake-acp", marker)
	revmuxBin := writeProjectSentinel(t, binDir, "fake-revmux", marker)
	checkBin := writeProjectSentinel(t, binDir, "fake-check", marker)

	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"},
		},
		ReviewProfiles: map[string]acp.ReviewConfig{
			"revmux-std": {
				Binary:         revmuxBin,
				ConfigDir:      revCfg,
				Home:           revHome,
				TimeoutSeconds: 60,
				InitialProfile: "hybrid",
				ConfirmProfile: "hybrid-final",
				MaxRounds:      3,
				CodexSandbox:   "read-only",
			},
		},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"checks-std": {
				Default:        "unit",
				TimeoutSeconds: 30,
				Checks: map[string]acp.DeliveryCheck{
					"unit": {Command: []string{checkBin}},
				},
			},
		},
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	var dropAfterCommitKey atomic.Pointer[string]
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if target := dropAfterCommitKey.Load(); target != nil && r.Method == http.MethodPost && r.URL.Path == "/v1/projects/attach" && r.Header.Get("Idempotency-Key") == *target {
			// Execute the real attach handler to commit in SQLite, then drop the TCP connection
			// (falling back to HTTP 500 if hijacking is unavailable) to model a lost response after durable commit.
			dropAfterCommitKey.Store(nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, r)
			if rec.Code != http.StatusCreated {
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithACPRuntime(rt), api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachSvc)))
	return &projectCLITestEnv{
		home:      home,
		dataDir:   paths.DataDir,
		tokenPath: paths.TokenFile,
		token:     token,
		store:     st,
		server:    server,
		endpoint:  server.URL,
	}, &dropAfterCommitKey, marker, cfg
}

func assertCLIProfilesSafe(t *testing.T, env *projectCLITestEnv) {
	t.Helper()
	profOut, profErr := env.run(t, 0, "profiles", "--json")
	if profErr != "" {
		t.Fatalf("unexpected profiles stderr: %s", profErr)
	}
	var catalog app.ACPProfileCatalogResponse
	if err := json.Unmarshal([]byte(profOut), &catalog); err != nil {
		t.Fatalf("decode profiles JSON: %v\n%s", err, profOut)
	}
	if !catalog.ACPConfigLoaded || len(catalog.Profiles) != 2 || len(catalog.ReviewProfiles) != 1 || len(catalog.DeliveryCheckProfiles) != 1 {
		t.Fatalf("unexpected profiles output: %+v", catalog)
	}
	for _, secret := range []string{"private-cli-bins", "private-coord-home", "private-rev-cfg", "fake-acp"} {
		if strings.Contains(profOut, secret) {
			t.Fatalf("profiles CLI output leaked %q: %s", secret, profOut)
		}
	}
}

func assertCLIAttachErrorsAndRetryHint(t *testing.T, env *projectCLITestEnv, projBID, repoA string) {
	t.Helper()
	_, _ = env.run(t, 2, "attach", "--project", projBID, "--name", "InvalidBoth", "--coordinator", "coord", "--developer", "dev")
	_, _ = env.run(t, 2, "attach", "--name", "MissingDev", "--root", repoA, "--coordinator", "coord")
	_, _ = env.run(t, 2, "attach", "--name", "OrphanCoordVer", "--root", repoA, "--developer", "dev", "--coordinator-version", strings.Repeat("a", 64))
	_, _ = env.run(t, 2, "attach", "--name", "OrphanRevVer", "--root", repoA, "--coordinator", "coord", "--developer", "dev", "--review-version", strings.Repeat("a", 64))
	_, errBadHead := env.run(t, 1, "attach", "--name", "WrongHead", "--root", repoA, "--expected-head", strings.Repeat("0", 40), "--coordinator", "coord", "--developer", "dev")
	if !strings.Contains(errBadHead, "expected_head") {
		t.Fatalf("expected expected_head error message, got %q", errBadHead)
	}
	errServer := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errServer.Close()
	retryKey := uuid.NewV4().String()
	var outBuf, errBuf bytes.Buffer
	code := run([]string{
		"projects", "attach",
		"--endpoint", errServer.URL,
		"--token-file", env.tokenPath,
		"--name", "LostResp",
		"--root", repoA,
		"--coordinator", "coord",
		"--developer", "dev",
		"--request-id", retryKey,
	}, &outBuf, &errBuf)
	if code != 1 || !strings.Contains(errBuf.String(), "--request-id "+retryKey) {
		t.Fatalf("expected exit 1 with retry hint, got code=%d stderr=%q", code, errBuf.String())
	}
}

func TestProjectsProfilesAndAttachCLI(t *testing.T) {
	env, dropAfterCommitKey, marker, cfg := newProjectAttachCLITestEnv(t)
	assertCLIProfilesSafe(t, env)

	reposDir := canonicalProjectTempDir(t)
	repoA, headA := newTempGitRepo(t, reposDir, "cli-repo-a")
	reqKey := uuid.NewV4().String()
	attachArgs := []string{
		"attach",
		"--name", "CLI Repo A",
		"--root", repoA,
		"--review-mode", "revmux",
		"--expected-head", headA,
		"--expected-object-format", "sha1",
		"--expected-repo-common-dir", filepath.Join(repoA, ".git"),
		"--coordinator", "coord",
		"--coordinator-version", cfg.Profiles["coord"].Version(),
		"--developer", "dev",
		"--review", "revmux-std",
		"--delivery-checks", "checks-std",
		"--max-concurrent", "2",
		"--request-id", reqKey,
	}
	out1, err1 := env.run(t, 0, attachArgs...)
	if err1 != "" {
		t.Fatalf("unexpected attach stderr: %s", err1)
	}
	var receipt1 domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(out1), &receipt1); err != nil {
		t.Fatalf("decode attach receipt: %v\n%s", err, out1)
	}
	if !receipt1.CreatedProject || receipt1.HeadRevision != headA || receipt1.Binding.MaxConcurrentRequests != 2 {
		t.Fatalf("unexpected CLI attach receipt: %+v", receipt1)
	}
	out2, err2 := env.run(t, 0, attachArgs...)
	if err2 != "" || strings.TrimSpace(out2) != strings.TrimSpace(out1) {
		t.Fatalf("attach CLI replay diverged:\n%s\nvs\n%s\nstderr=%s", out2, out1, err2)
	}
	repA, _ := env.checkReadiness(t, receipt1.Project.ID, 0)
	if !repA.Ready || !repA.Configured.RevmuxConfigured {
		t.Fatalf("expected CLI-attached project ready, got %+v", repA)
	}

	repoB, headB := newTempGitRepo(t, reposDir, "cli-repo-b")
	projB := env.registerProject(t, "--name", "CLI Repo B", "--root", repoB)
	outB, errB := env.run(t, 0, "attach",
		"--project", projB.ID,
		"--root", repoB,
		"--expected-head", headB,
		"--coordinator", "coord",
		"--developer", "dev",
	)
	if errB != "" {
		t.Fatalf("unexpected attach existing stderr: %s", errB)
	}
	var receiptB domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(outB), &receiptB); err != nil {
		t.Fatal(err)
	}
	if receiptB.CreatedProject || receiptB.Project.ID != projB.ID {
		t.Fatalf("unexpected existing CLI attach receipt: %+v", receiptB)
	}
	if repB, _ := env.checkReadiness(t, projB.ID, 0); !repB.Ready {
		t.Fatalf("expected existing CLI-attached project B ready, got %+v", repB)
	}
	assertCLIAttachErrorsAndRetryHint(t, env, projB.ID, repoA)
	assertCLIAttachLostResponseAfterCommitRetry(t, env, dropAfterCommitKey, reposDir)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("CLI profiles/attach/readiness executed sentinel executable: %v", err)
	}
}

func assertCLIAttachLostResponseAfterCommitRetry(t *testing.T, env *projectCLITestEnv, dropAfterCommitKey *atomic.Pointer[string], reposDir string) {
	t.Helper()
	repoLost, headLost := newTempGitRepo(t, reposDir, "cli-repo-lost-response")
	lostKey := uuid.NewV4().String()

	// Drop the HTTP response strictly AFTER the server committed the attach in SQLite.
	dropAfterCommitKey.Store(&lostKey)
	defer dropAfterCommitKey.Store(nil)

	args := []string{
		"attach",
		"--name", "CLI Lost Response",
		"--root", repoLost,
		"--expected-head", headLost,
		"--coordinator", "coord",
		"--developer", "dev",
		"--request-id", lostKey,
	}
	_, errLost := env.run(t, 1, args...)
	if !strings.Contains(errLost, "--request-id "+lostKey) {
		t.Fatalf("expected retry hint with --request-id %s after lost response, got %q", lostKey, errLost)
	}

	// Binding was committed in SQLite despite the lost client response.
	bindings, err := env.store.ListProjectACPBindings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var committedID string
	for _, b := range bindings {
		if b.CanonicalRoot == repoLost {
			committedID = b.ProjectID
		}
	}
	if committedID == "" {
		t.Fatal("expected SQLite binding committed before lost response")
	}

	// Retry with the exact same --request-id recovers the original receipt with no duplicate binding.
	outRetry, errRetry := env.run(t, 0, args...)
	if errRetry != "" {
		t.Fatalf("unexpected retry stderr: %s", errRetry)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(outRetry), &receipt); err != nil {
		t.Fatalf("decode retry receipt: %v\n%s", err, outRetry)
	}
	if !receipt.CreatedProject || receipt.Project.ID != committedID || receipt.HeadRevision != headLost {
		t.Fatalf("unexpected lost-response retry receipt: %+v want project %s", receipt, committedID)
	}
	if rep, _ := env.checkReadiness(t, committedID, 0); !rep.Ready || rep.Configured.BindingSource != app.BindingSourceDurable {
		t.Fatalf("expected retried project ready without restart, got %+v", rep)
	}
	bindingsAfter, err := env.store.ListProjectACPBindings(t.Context())
	if err != nil || len(bindingsAfter) != len(bindings) {
		t.Fatalf("retry created duplicate bindings: before=%d after=%d err=%v", len(bindings), len(bindingsAfter), err)
	}
}
