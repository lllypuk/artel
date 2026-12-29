package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func newUpdateBindingCLIEnv(t *testing.T) *projectCLITestEnv {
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
	cfg := buildUpdateBindingCLICatalog(t)
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachment := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	var handler http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(server.Close)
	handler = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st, api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachment)))
	return &projectCLITestEnv{home: home, dataDir: paths.DataDir, tokenPath: paths.TokenFile, token: token, store: st, server: server, endpoint: server.URL}
}

func buildUpdateBindingCLICatalog(t *testing.T) acp.Config {
	t.Helper()
	toolsDir := canonicalProjectTempDir(t)
	writeBin := func(name string) string {
		p := filepath.Join(toolsDir, name)
		// #nosec G306 -- test executable fixture.
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	devHome := filepath.Join(toolsDir, "dev-home")
	revHome := filepath.Join(toolsDir, "rev-home")
	revCfg := filepath.Join(toolsDir, "rev-cfg")
	for _, d := range []string{devHome, revHome, revCfg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return acp.Config{
		Artelctl:           writeBin("artelctl"),
		TurnTimeoutSeconds: 30,
		Profiles:           map[string]acp.Profile{"dev": {Command: []string{writeBin("fake-acp")}, Home: devHome, Model: "gemini-neon"}},
		ReviewProfiles:     map[string]acp.ReviewConfig{"revmux": {Binary: writeBin("fake-revmux"), ConfigDir: revCfg, Home: revHome, TimeoutSeconds: 30, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3, CodexSandbox: "read-only"}},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"checks": {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{writeBin("fake-check")}}}},
		},
	}
}

func TestProjectsUpdateBindingCLI(t *testing.T) {
	env := newUpdateBindingCLIEnv(t)

	repoDir := canonicalProjectTempDir(t)
	headSHA := initCLIGitRepo(t, repoDir)
	attOut, _ := env.run(t, 0, "attach", "--name", "cli-upd", "--root", repoDir, "--developer", "dev", "--expected-head", headSHA)
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(attOut), &att); err != nil {
		t.Fatal(err)
	}

	// Argument validation errors exit 2.
	_, errText := env.run(t, 2, "update-binding", "--project", att.Project.ID, "--expected-binding-version", "1", "--review-mode", "revmux", "--review", "revmux")
	if !strings.Contains(errText, "--expected-project-version") {
		t.Fatalf("expected missing --expected-project-version error, got: %s", errText)
	}
	env.run(t, 2, "update-binding", "--project", att.Project.ID, "--expected-binding-version", "1", "--review", "revmux", "--clear-review")
	env.run(t, 2, "update-binding", "--project", att.Project.ID, "--expected-binding-version", "1")
	_, replayErr := env.run(t, 2, "update-binding", "--project", att.Project.ID, "--expected-binding-version", "1", "--max-concurrent", "2", "--replay-only")
	if !strings.Contains(replayErr, "--replay-only requires --request-id") {
		t.Fatalf("expected --replay-only without --request-id to fail exit 2, got: %s", replayErr)
	}

	// Valid live update enables revmux + delivery_checks.
	updOut, errText := env.run(t, 0, "update-binding",
		"--project", att.Project.ID,
		"--expected-binding-version", "1",
		"--expected-project-version", "1",
		"--review-mode", "revmux",
		"--review", "revmux",
		"--delivery-checks", "checks",
	)
	if errText != "" {
		t.Fatalf("unexpected stderr: %s", errText)
	}
	var upd domain.ProjectBindingUpdateReceipt
	if err := json.Unmarshal([]byte(updOut), &upd); err != nil {
		t.Fatal(err)
	}
	if upd.Binding.Version != 2 || upd.Project.ReviewMode != domain.ReviewModeRevmux || upd.Binding.DeliveryChecks == nil {
		t.Fatalf("unexpected update receipt: %+v", upd)
	}

	// Readiness reflects binding_version=2 and revmux_configured=true.
	rdOut, _ := env.run(t, 0, "readiness", "--project", att.Project.ID)
	var rd app.ProjectReadinessReport
	if err := json.Unmarshal([]byte(rdOut), &rd); err != nil {
		t.Fatal(err)
	}
	if !rd.Ready || rd.Configured.BindingVersion == nil || *rd.Configured.BindingVersion != 2 || !rd.Configured.RevmuxConfigured {
		t.Fatalf("unexpected readiness after update-binding: %+v", rd.Configured)
	}

	// Verify `projects attach --upgrade-review-mode` validates flags and atomically upgrades unbound coordinator project.
	repoDir2 := canonicalProjectTempDir(t)
	headSHA2 := initCLIGitRepo(t, repoDir2)
	regOut, _ := env.run(t, 0, "register", "--name", "unbound-coord", "--root", repoDir2, "--review-mode", "coordinator")
	var regProj domain.Project
	if err := json.Unmarshal([]byte(regOut), &regProj); err != nil {
		t.Fatal(err)
	}
	env.run(t, 2, "attach", "--name", "new-invalid", "--root", repoDir2, "--developer", "dev", "--review-mode", "revmux", "--review", "revmux", "--upgrade-review-mode")
	env.run(t, 2, "attach", "--project", regProj.ID, "--expected-project-version", "1", "--developer", "dev", "--review-mode", "coordinator", "--upgrade-review-mode")
	env.run(t, 2, "attach", "--project", regProj.ID, "--developer", "dev", "--review-mode", "revmux", "--review", "revmux", "--upgrade-review-mode")
	env.run(t, 2, "attach", "--project", regProj.ID, "--expected-project-version", "1", "--developer", "dev", "--review-mode", "revmux", "--upgrade-review-mode")
	upgOut, errText := env.run(t, 0, "attach",
		"--project", regProj.ID, "--expected-project-version", "1",
		"--root", repoDir2, "--expected-head", headSHA2,
		"--developer", "dev", "--review-mode", "revmux", "--review", "revmux", "--upgrade-review-mode",
	)
	if errText != "" {
		t.Fatalf("unexpected stderr on attach --upgrade-review-mode: %s", errText)
	}
	var upgAtt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(upgOut), &upgAtt); err != nil {
		t.Fatal(err)
	}
	if upgAtt.Project.ReviewMode != domain.ReviewModeRevmux || upgAtt.Project.Version != 2 || upgAtt.Binding.Version != 1 {
		t.Fatalf("unexpected attach --upgrade-review-mode receipt: %+v", upgAtt)
	}
}
