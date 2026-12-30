package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestPatchProjectBindingOpenAPIAndAuth(t *testing.T) {
	dataDir := canonicalTempDir(t)
	st, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	instance, err := st.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	binDir := canonicalTempDir(t)
	marker := filepath.Join(binDir, "marker.log")
	artelctlBin := writeSentinelExecutable(t, binDir, "artelctl", marker)
	adapterBin := writeSentinelExecutable(t, binDir, "fake-acp", marker)
	revmuxBin := writeSentinelExecutable(t, binDir, "fake-revmux", marker)
	checkBin := writeSentinelExecutable(t, binDir, "fake-check", marker)
	coordHome := filepath.Join(binDir, "coord-home")
	devHome := filepath.Join(binDir, "dev-home")
	revHome := filepath.Join(binDir, "rev-home")
	revCfg := filepath.Join(binDir, "rev-cfg")
	for _, dir := range []string{coordHome, devHome, revHome, revCfg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 30,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"},
		},
		ReviewProfiles: map[string]acp.ReviewConfig{
			"revmux": {Binary: revmuxBin, ConfigDir: revCfg, Home: revHome, TimeoutSeconds: 30, InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3, CodexSandbox: "read-only"},
		},
		DeliveryCheckProfiles: map[string]acp.DeliveryChecksConfig{
			"checks": {Default: "unit", TimeoutSeconds: 30, Checks: map[string]acp.DeliveryCheck{"unit": {Command: []string{checkBin}}}},
		},
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: filepath.Join(dataDir, "owner.token")}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachment := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	h := New(t.Context(), st, WithProjectReadiness(readiness), WithProjectAttachment(attachment))

	repoDir, headSHA := initTestGitRepo(t, true)
	attBody, _ := json.Marshal(map[string]any{
		"name":          "api-demo",
		"root_path":     repoDir,
		"expected_head": headSHA,
		"developer":     map[string]any{"name": "dev"},
	})
	rawAtt := request(t, h, http.MethodPost, "/v1/projects/attach", string(attBody), uuid.NewV4().String(), http.StatusCreated)
	var att domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(rawAtt), &att); err != nil {
		t.Fatal(err)
	}

	// OpenAPI-validated PATCH /v1/projects/{id}/binding.
	updBody, _ := json.Marshal(map[string]any{
		"expected_binding_version": 1,
		"expected_project_version": att.Project.Version,
		"review_mode":              "revmux",
		"review":                   map[string]any{"name": "revmux"},
		"delivery_checks":          map[string]any{"name": "checks"},
	})
	updKey := uuid.NewV4().String()
	rawUpd := request(t, h, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", string(updBody), updKey, http.StatusOK)
	var upd domain.ProjectBindingUpdateReceipt
	if err := json.Unmarshal([]byte(rawUpd), &upd); err != nil {
		t.Fatal(err)
	}
	if upd.Binding.Version != 2 || upd.Project.ReviewMode != domain.ReviewModeRevmux {
		t.Fatalf("unexpected update receipt: %+v", upd)
	}

	// Readiness returns binding_version=2 and passes OpenAPI validation.
	rawReadiness := request(t, h, http.MethodGet, "/v1/projects/"+att.Project.ID+"/readiness", "", "", http.StatusOK)
	var rep app.ProjectReadinessReport
	if err := json.Unmarshal([]byte(rawReadiness), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Configured.BindingVersion == nil || *rep.Configured.BindingVersion != 2 {
		t.Fatalf("expected readiness binding_version=2, got %+v", rep.Configured)
	}

	// Replay-only with an absent key MUST return 409 without modifying binding version.
	absentReplayKey := uuid.NewV4().String()
	replayBody, _ := json.Marshal(map[string]any{
		"expected_binding_version": 2,
		"max_concurrent_requests":  3,
	})
	request(t, h, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding?replay_only=true", string(replayBody), absentReplayKey, http.StatusConflict)
	rawRdAfterAbsent := request(t, h, http.MethodGet, "/v1/projects/"+att.Project.ID+"/readiness", "", "", http.StatusOK)
	var repAfterAbsent app.ProjectReadinessReport
	if err := json.Unmarshal([]byte(rawRdAfterAbsent), &repAfterAbsent); err != nil {
		t.Fatal(err)
	}
	if repAfterAbsent.Configured.BindingVersion == nil || *repAfterAbsent.Configured.BindingVersion != 2 {
		t.Fatalf("replay_only with absent key must not mutate binding, got %+v", repAfterAbsent.Configured)
	}

	// Replay-only with the committed updKey returns the original 200 receipt.
	rawReplay := request(t, h, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding?replay_only=true", string(updBody), updKey, http.StatusOK)
	if string(rawReplay) != string(rawUpd) {
		t.Fatalf("replay_only with committed key diverged:\ngot:  %s\nwant: %s", rawReplay, rawUpd)
	}

	// Unknown JSON field rejected with 400.
	request(t, h, http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", `{"expected_binding_version":2,"unknown":1}`, uuid.NewV4().String(), http.StatusBadRequest)

	// Agent token must be rejected with 401 on protected handler.
	ownerTok := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	protected := Protect(ownerTok, "127.0.0.1:7331", h)
	reqWithAuth(t, protected, "not-owner-token", http.MethodPatch, "/v1/projects/"+att.Project.ID+"/binding", string(updBody), uuid.NewV4().String(), http.StatusUnauthorized)
}
