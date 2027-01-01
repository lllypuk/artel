package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func runAcceptE2EGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	// #nosec G204 -- isolated temp git repo
	cmd := exec.CommandContext(t.Context(), "git", full...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func httpJSONReq(t *testing.T, h http.Handler, method, path, token, participant, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, &buf)
	req.Host = "127.0.0.1:0"
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+token)
	if participant != "" {
		req.Header.Set("X-Artel-Participant", participant)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

type acceptanceE2EEnv struct {
	t         *testing.T
	store     *store.Store
	workers   *app.ACPWorkers
	handler   http.Handler
	ownerTok  string
	projID    string
	reqID     string
	cardID    string
	coordCred app.RequestCredential
	devCred   app.RequestCredential
	worktree  string
}

func writeTestVerifierScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test verifier script
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func setupAcceptanceE2EEnv(t *testing.T, browserIsolation string) *acceptanceE2EEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	privateDir := filepath.Join(base, "private")
	repoDir := filepath.Join(base, "repo")
	verifiersDir := filepath.Join(base, "verifiers")
	agentHome := filepath.Join(base, "agent-home")
	for _, d := range []string{dataDir, privateDir, repoDir, verifiersDir, agentHome} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	tokenFile := filepath.Join(privateDir, "owner.token")
	ownerTok, err := local.InitToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	runAcceptE2EGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptE2EGit(t, repoDir, "add", "README.md")
	runAcceptE2EGit(t, repoDir, "commit", "-m", "init")

	jsVerifier := writeTestVerifierScript(t, verifiersDir, "check_js.sh", "#!/bin/sh\ntest ! -e .git && test -f \"$ARTEL_CHECK_WORKDIR/vendor/required.js\" || { echo 'required JS bundle missing' >&2; exit 1; }\necho 'js bundle ok'\n")
	dbVerifier := writeTestVerifierScript(t, verifiersDir, "check_db.sh", "#!/bin/sh\necho 'row1' > \"$ARTEL_CHECK_TMPDB_DIR/app.db\" && grep -q row1 \"$ARTEL_CHECK_TMPDB_DIR/app.db\" && echo 'temp db ok'\n")
	brVerifier := writeTestVerifierScript(t, verifiersDir, "check_browser.sh", "#!/bin/sh\ngrep -q '<form' \"$ARTEL_CHECK_WORKDIR/form.html\" || { echo 'form markup missing' >&2; exit 1; }\necho 'browser form ok'\n")
	fakeBin := writeTestVerifierScript(t, verifiersDir, "fake-agent", "#!/bin/sh\nsleep 5\n")

	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ws := app.NewRequestWorkspaces(s, dataDir)
	h := api.Protect(ownerTok, "127.0.0.1:0", api.New(t.Context(), s, api.WithRequestWorkspaces(ws)), local.DaemonRecord{Endpoint: "https://127.0.0.1:1"})

	proj := createE2EProjectAndSeedConfig(t, h, ownerTok, repoDir)
	cfg := acp.Config{
		Artelctl: fakeBin,
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator: acp.Profile{Command: []string{fakeBin}, Home: agentHome, Model: "m1"},
				Developer:   acp.Profile{Command: []string{fakeBin}, Home: agentHome, Model: "m1"},
				DeliveryChecks: &acp.DeliveryChecksConfig{
					Default:        "art_js",
					TimeoutSeconds: 15,
					Checks: map[string]acp.DeliveryCheck{
						"art_js":   {Command: []string{jsVerifier}, Isolation: acp.DeliveryCheckIsolationExternal},
						"integ_db": {Command: []string{dbVerifier}},
						"br_form":  {Command: []string{brVerifier}, Isolation: browserIsolation},
					},
				},
			},
		},
	}
	runtime, err := app.NewACPRuntime(t.Context(), s, local.Paths{DataDir: dataDir, TokenFile: tokenFile}, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws = app.NewRequestWorkspacesWithRuntime(s, dataDir, runtime)
	h = api.Protect(ownerTok, "127.0.0.1:0", api.New(t.Context(), s, api.WithRequestWorkspaces(ws)), local.DaemonRecord{Endpoint: "https://127.0.0.1:1"})
	workers := &app.ACPWorkers{
		Config: cfg, Runtime: runtime, Database: s,
		Paths: local.Paths{DataDir: dataDir, TokenFile: tokenFile}, OwnerToken: ownerTok,
		Endpoint: "https://127.0.0.1:1", Workspaces: ws,
	}
	reqID, cardID, coordCred, devCred, wtPath := createStartedE2ERequestAndCard(t, h, s, ownerTok, instance, proj.ID)
	return &acceptanceE2EEnv{
		t: t, store: s, workers: workers, handler: h, ownerTok: ownerTok,
		projID: proj.ID, reqID: reqID, cardID: cardID,
		coordCred: coordCred, devCred: devCred, worktree: wtPath,
	}
}

func createE2EProjectAndSeedConfig(t *testing.T, h http.Handler, ownerTok, repoDir string) domain.Project {
	t.Helper()
	projRec := httpJSONReq(t, h, "POST", "/v1/projects", ownerTok, "", uuid.NewV4().String(), map[string]any{
		"name":      "form-app",
		"root_path": repoDir,
		"acceptance_checks": []map[string]any{
			{"id": "js_bundle", "kind": "artifact", "source": "trusted_verifier", "profile": "art_js"},
			{"id": "db_restart", "kind": "integration", "source": "trusted_verifier", "profile": "integ_db"},
		},
	})
	if projRec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", projRec.Code, projRec.Body.String())
	}
	var proj domain.Project
	if err := json.Unmarshal(projRec.Body.Bytes(), &proj); err != nil {
		t.Fatal(err)
	}
	return proj
}

func createStartedE2ERequestAndCard(t *testing.T, h http.Handler, s *store.Store, ownerTok, instance, projID string) (string, string, app.RequestCredential, app.RequestCredential, string) {
	t.Helper()
	reqRec := httpJSONReq(t, h, "POST", "/acp/v1/requests", ownerTok, "", uuid.NewV4().String(), map[string]any{
		"project_id":       projID,
		"goal":             "Local HTML form with JS bundle, temp DB and browser check",
		"protocol_version": domain.RequestProtocolReviewFlow,
		"acceptance_checks": []map[string]any{
			{"id": "browser_form", "kind": "browser", "source": "trusted_verifier", "profile": "br_form"},
		},
	})
	if reqRec.Code != http.StatusOK && reqRec.Code != http.StatusCreated {
		t.Fatalf("create request status=%d body=%s", reqRec.Code, reqRec.Body.String())
	}
	var req domain.Request
	if err := json.Unmarshal(reqRec.Body.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	coordCred := app.NewRequestCredential(ownerTok, instance, req.ID, domain.Coordinator)
	if rec := httpJSONReq(t, h, "POST", "/acp/v1/requests/"+req.ID+"/start", coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	cardRec := httpJSONReq(t, h, "POST", "/acp/v1/requests/"+req.ID+"/cards", coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"title": "form-card"})
	if cardRec.Code != http.StatusOK && cardRec.Code != http.StatusCreated {
		t.Fatalf("add-card status=%d body=%s", cardRec.Code, cardRec.Body.String())
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRec.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	reqWS, found, err := s.RequestWorkspace(t.Context(), req.ID)
	if err != nil || !found {
		t.Fatalf("workspace missing: found=%v err=%v", found, err)
	}
	return req.ID, card.ID, coordCred, app.NewRequestCredential(ownerTok, instance, req.ID, card.ID), reqWS.WorktreePath
}

// Observable failure (GitLab issue #2 end-to-end synthetic scenario):
// All cards accepted + honest non-empty --verification, but required JS
// artifact / real temp-DB integration / browser checks are missing or failed
// -> close fails closed (HTTP 409) with zero side effects; after fixing code on
// a new SHA and running all 3 isolated bwrap checks, close succeeds once.
func TestAcceptanceChecksE2ESyntheticReproThroughAPIAndIsolatedBwrap(t *testing.T) {
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bwrap unavailable on host")
	}
	env := setupAcceptanceE2EEnv(t, acp.DeliveryCheckIsolationBwrap)
	sha1 := submitAndAcceptFormWithoutJS(t, env)
	assertCloseRejectedAndCheckFailsOnSHA1(t, env, sha1)
	sha2 := fixJSBundleAndAcceptOnSHA2(t, env)
	assertChecksPassAndCloseSucceedsOnSHA2(t, env, sha2)
}

func submitAndAcceptFormWithoutJS(t *testing.T, env *acceptanceE2EEnv) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(env.worktree, "form.html"), []byte("<form></form>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptE2EGit(t, env.worktree, "add", "form.html")
	runAcceptE2EGit(t, env.worktree, "commit", "-m", "form without js bundle")
	sha1 := runAcceptE2EGit(t, env.worktree, "rev-parse", "HEAD")

	mustOK := func(rec *httptest.ResponseRecorder, step string) {
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", step, rec.Code, rec.Body.String())
		}
	}
	mustOK(httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.devCred.Token, env.cardID, uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}), "dev start")
	mustOK(httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.devCred.Token, env.cardID, uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}), "dev submit sha1")
	mustOK(httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 3, "review_action": "accept", "reason": "ok"}), "coord accept sha1")
	return sha1
}

func assertCloseRejectedAndCheckFailsOnSHA1(t *testing.T, env *acceptanceE2EEnv, sha1 string) {
	t.Helper()
	closeRec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/close", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "HTTP ok; JS missing, DB/browser untested", "summary": "done",
	})
	if closeRec.Code != http.StatusConflict || !strings.Contains(closeRec.Body.String(), "js_bundle") {
		t.Fatalf("expected 409 missing checks, got %d %s", closeRec.Code, closeRec.Body.String())
	}
	runRec1 := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/checks/run", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"revision": sha1})
	if runRec1.Code != http.StatusCreated && runRec1.Code != http.StatusOK {
		t.Fatalf("run-checks sha1 status=%d body=%s", runRec1.Code, runRec1.Body.String())
	}
	runAllQueuedChecks(t, env.workers, env.store, env.projID, 3)

	showAfterFail := httpJSONReq(t, env.handler, "GET", "/acp/v1/requests/"+env.reqID, env.ownerTok, "", "", nil)
	if showAfterFail.Code != http.StatusOK || !strings.Contains(showAfterFail.Body.String(), `"acceptance_status":"checks_failed"`) || !strings.Contains(showAfterFail.Body.String(), "failed with exit 1") {
		t.Fatalf("expected checks_failed with structured diagnostic, got %d %s", showAfterFail.Code, showAfterFail.Body.String())
	}
	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/close", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "still failing", "summary": "nope",
	}); rec.Code != http.StatusConflict {
		t.Fatalf("close must remain 409 after failed check, got %d %s", rec.Code, rec.Body.String())
	}
}

func fixJSBundleAndAcceptOnSHA2(t *testing.T, env *acceptanceE2EEnv) string {
	t.Helper()
	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 4, "review_action": "rework", "reason": "add vendor/required.js"}); rec.Code != http.StatusOK {
		t.Fatalf("rework: %d %s", rec.Code, rec.Body.String())
	}
	if err := os.MkdirAll(filepath.Join(env.worktree, "vendor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env.worktree, "vendor", "required.js"), []byte("window.ok=true;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptE2EGit(t, env.worktree, "add", "vendor/required.js")
	runAcceptE2EGit(t, env.worktree, "commit", "-m", "add required JS bundle")
	sha2 := runAcceptE2EGit(t, env.worktree, "rev-parse", "HEAD")

	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.devCred.Token, env.cardID, uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 5, "review_action": "resubmit", "revision": sha2}); rec.Code != http.StatusOK {
		t.Fatalf("resubmit sha2: %d %s", rec.Code, rec.Body.String())
	}
	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/cards/"+env.cardID+"/transition", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 6, "review_action": "accept", "reason": "verified"}); rec.Code != http.StatusOK {
		t.Fatalf("accept sha2: %d %s", rec.Code, rec.Body.String())
	}
	return sha2
}

func assertChecksPassAndCloseSucceedsOnSHA2(t *testing.T, env *acceptanceE2EEnv, sha2 string) {
	t.Helper()
	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/checks/run", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"revision": sha2}); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("run-checks sha2: %d %s", rec.Code, rec.Body.String())
	}
	runAllQueuedChecks(t, env.workers, env.store, env.projID, 3)

	finalClose := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/close", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "js_bundle, db_restart, and browser_form passed", "summary": "Form verified and complete",
	})
	if finalClose.Code != http.StatusOK || !strings.Contains(finalClose.Body.String(), `"state":"done"`) || !strings.Contains(finalClose.Body.String(), `"criteria_version":1`) {
		t.Fatalf("final close on sha2 failed: %d %s", finalClose.Code, finalClose.Body.String())
	}
}

func runAllQueuedChecks(t *testing.T, workers *app.ACPWorkers, s *store.Store, projID string, want int) {
	t.Helper()
	snap := workers.Runtime.Snapshot()
	proj := snap.Resolved.Config.Projects[projID]
	for i := 0; i < want; i++ {
		work, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || work == nil || work.AcceptanceCheck == nil {
			t.Fatalf("claim queued check #%d: work=%+v err=%v", i, work, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		err = workers.ExecuteClaimedAcceptanceCheckForTest(ctx, snap, work.AcceptanceCheck, proj.DeliveryChecks)
		cancel()
		if err != nil {
			t.Fatalf("execute claimed check #%d: %v", i, err)
		}
	}
}

// Observable failure: a daemon started without --acp-config must reject
// run-checks at admission (HTTP 409) instead of queuing eternal unserviced rows,
// and an active ACPWorkers.Run loop must dispatch queued acceptance checks and
// persist terminal passed outcomes end-to-end.
func TestAcceptanceChecksAdmissionGuardAndWorkerPoolDispatch(t *testing.T) {
	// Uses external verifier mode for all 3 checks so real ACPWorkers.Run
	// dispatch is always exercised even on external-only hosts without bwrap.
	env := setupAcceptanceE2EEnv(t, acp.DeliveryCheckIsolationExternal)
	sha1 := submitAndAcceptFormWithoutJS(t, env)

	// 1. Unserviced daemon (no --acp-config) rejects run-checks fail-closed before queuing.
	noACPRT, err := app.NewACPRuntime(t.Context(), env.store, env.workers.Paths, "inst", false, acp.Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	noACPWS := app.NewRequestWorkspacesWithRuntime(env.store, env.workers.Paths.DataDir, noACPRT)
	noACPH := api.Protect(env.ownerTok, "127.0.0.1:0", api.New(t.Context(), env.store, api.WithRequestWorkspaces(noACPWS)), local.DaemonRecord{Endpoint: "https://127.0.0.1:1"})
	if rec := httpJSONReq(t, noACPH, "POST", "/acp/v1/requests/"+env.reqID+"/checks/run", env.ownerTok, "", uuid.NewV4().String(), map[string]any{"revision": sha1}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not configured") {
		t.Fatalf("unserviced daemon must reject run-checks with 409, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Fix JS bundle on sha2 and verify real ACPWorkers.Run dispatches all 3 checks!
	sha2 := fixJSBundleAndAcceptOnSHA2(t, env)
	if rec := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/checks/run", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{"revision": sha2}); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("run-checks sha2: %d %s", rec.Code, rec.Body.String())
	}

	workerCtx, cancelWorkers := context.WithCancel(t.Context())
	doneCh := make(chan error, 1)
	go func() { doneCh <- env.workers.Run(workerCtx) }()
	workersStopped := false
	stopWorkers := func() {
		if !workersStopped {
			workersStopped = true
			cancelWorkers()
			if runErr := <-doneCh; runErr != nil && !errors.Is(runErr, context.Canceled) {
				t.Errorf("ACPWorkers.Run error: %v", runErr)
			}
		}
	}
	defer stopWorkers()

	deadline := time.Now().Add(20 * time.Second)
	for {
		rec := httpJSONReq(t, env.handler, "GET", "/acp/v1/requests/"+env.reqID+"/checks", env.ownerTok, "", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("checks read: %d %s", rec.Code, rec.Body.String())
		}
		var snap domain.RequestAcceptanceSnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		if snap.Status == domain.AcceptanceStatusChecksPassed {
			stopWorkers()
			if err := env.store.RecoverACP(t.Context()); err != nil {
				t.Fatalf("RecoverACP after worker stop: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for ACPWorkers.Run to complete checks; last status=%s checks=%+v", snap.Status, snap.Checks)
		}
		time.Sleep(20 * time.Millisecond)
	}

	finalClose := httpJSONReq(t, env.handler, "POST", "/acp/v1/requests/"+env.reqID+"/close", env.coordCred.Token, domain.Coordinator, uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "worker-dispatched checks passed", "summary": "Closed after worker pool dispatch",
	})
	if finalClose.Code != http.StatusOK || !strings.Contains(finalClose.Body.String(), `"state":"done"`) {
		t.Fatalf("close after worker pool dispatch failed: %d %s", finalClose.Code, finalClose.Body.String())
	}
}
