package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupAttachAPIFixture(t *testing.T, acpLoaded bool) (s *store.Store, h http.Handler, instance string, marker string, cat acp.Config) {
	t.Helper()
	var dataDir, tokenFile string
	s, dataDir, tokenFile, instance = openReadinessFixture(t)
	baseDir := canonicalTempDir(t)
	marker = filepath.Join(baseDir, "sentinel-invoked.log")
	binDir := filepath.Join(baseDir, "canary-secret-bin-dir")
	coordHome := filepath.Join(baseDir, "canary-coord-home")
	devHome := filepath.Join(baseDir, "canary-dev-home")
	revHome := filepath.Join(baseDir, "canary-revmux-home")
	revCfg := filepath.Join(baseDir, "canary-revmux-cfg")
	for _, dir := range []string{binDir, coordHome, devHome, revHome, revCfg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeSentinelExecutable(t, binDir, "canary-artelctl", marker)
	adapterBin := writeSentinelExecutable(t, binDir, "canary-adapter", marker)
	revmuxBin := writeSentinelExecutable(t, binDir, "canary-revmux", marker)
	checkBin := writeSentinelExecutable(t, binDir, "canary-check", marker)

	if acpLoaded {
		cat = acp.Config{
			Artelctl:           artelctlBin,
			TurnTimeoutSeconds: 120,
			Profiles: map[string]acp.Profile{
				"coord": {Command: []string{adapterBin, "--secret-arg"}, Home: coordHome, Model: "gpt-5.4"},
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
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	rt, err := app.NewACPRuntime(t.Context(), s, paths, instance, acpLoaded, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(s, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(s, rt, readiness, paths, instance, nil)
	h = New(t.Context(), s, WithACPRuntime(rt), WithProjectReadiness(readiness), WithProjectAttachment(attachSvc))
	return s, h, instance, marker, cat
}

func TestACPProfilesCatalogOwnerOnlyAndNoSecretLeaks(t *testing.T) {
	// 1. Manual mode (no --acp-config): returns acp_config_loaded=false and empty arrays.
	_, manualH, _, _, _ := setupAttachAPIFixture(t, false)
	manualBody := request(t, manualH, "GET", "/v1/acp/profiles", "", "", 200)
	var manualCat app.ACPProfileCatalogResponse
	if err := json.Unmarshal(manualBody, &manualCat); err != nil {
		t.Fatal(err)
	}
	if manualCat.ACPConfigLoaded || len(manualCat.Profiles) != 0 || len(manualCat.ReviewProfiles) != 0 {
		t.Fatalf("unexpected manual catalog: %+v", manualCat)
	}

	// 2. Loaded catalog: OpenAPI-valid safe metadata without paths, commands, or args.
	_, h, instance, marker, _ := setupAttachAPIFixture(t, true)
	body := request(t, h, "GET", "/v1/acp/profiles", "", "", 200)
	var catalog app.ACPProfileCatalogResponse
	if err := json.Unmarshal(body, &catalog); err != nil {
		t.Fatal(err)
	}
	if !catalog.ACPConfigLoaded || len(catalog.Profiles) != 2 || len(catalog.ReviewProfiles) != 1 || len(catalog.DeliveryCheckProfiles) != 1 {
		t.Fatalf("unexpected loaded catalog: %+v", catalog)
	}
	raw := string(body)
	for _, secret := range []string{"canary-secret-bin-dir", "canary-coord-home", "canary-dev-home", "canary-revmux-home", "canary-revmux-cfg", "canary-adapter", "canary-revmux", "canary-check", "--secret-arg"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("GET /v1/acp/profiles leaked private detail %q in %s", secret, raw)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("GET /v1/acp/profiles executed sentinel: %v", err)
	}
	// Rejects query parameters.
	request(t, h, "GET", "/v1/acp/profiles?role=coord", "", "", 400)

	// Rejects agent/developer grants via Protect.
	const ownerToken = "owner-secret-token"
	const host = "127.0.0.1:12345"
	protected := Protect(ownerToken, host, h)
	reqID := uuid.NewV4().String()
	for _, grant := range []app.RequestCredential{
		app.NewRequestCredential(ownerToken, instance, reqID, domain.Coordinator),
		app.NewRequestCredential(ownerToken, instance, reqID, uuid.NewV4().String()),
	} {
		for _, tc := range []struct{ method, path, payload string }{
			{http.MethodGet, "/v1/acp/profiles", ""},
			{http.MethodGet, "/v1/projects/attach", ""},
			{http.MethodPost, "/v1/projects/attach", `{"name":"x","root_path":"/tmp","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		} {
			r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.payload))
			r.Host = host
			r.Header.Set("Authorization", "Bearer "+grant.Token)
			r.Header.Set("X-Artel-Participant", grant.Participant)
			r.Header.Set("Idempotency-Key", uuid.NewV4().String())
			w := httptest.NewRecorder()
			protected.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("agent grant %s on %s %s: got %d want 401: %s", grant.Participant, tc.method, tc.path, w.Code, w.Body)
			}
		}
	}
}

func assertExplicitEmptyAttachValuesRejected(t *testing.T, s *store.Store, h http.Handler, repo, existingProjID string) {
	t.Helper()
	beforeProjects, err := s.ListProjects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reusableKey := uuid.NewV4().String()
	cases := []struct {
		name string
		key  string
		body string
	}{
		{"empty expected_head", reusableKey, `{"name":"Bad","root_path":"` + repo + `","expected_head":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty expected_repo_common_dir", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","expected_repo_common_dir":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty expected_object_format", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","expected_object_format":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty project_id", uuid.NewV4().String(), `{"project_id":"","name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty name", uuid.NewV4().String(), `{"name":"","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty root_path on new project", uuid.NewV4().String(), `{"name":"Bad","root_path":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty review_mode", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","review_mode":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"zero max_concurrent_requests", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","max_concurrent_requests":0,"coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty coordinator version", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord","version":""},"developer":{"name":"dev"}}`},
		{"empty developer version", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev","version":""}}`},
		{"empty review version", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std","version":""}}`},
		{"empty research version", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev"},"research":{"name":"res","version":""}}`},
		{"empty delivery_checks version", uuid.NewV4().String(), `{"name":"Bad","root_path":"` + repo + `","coordinator":{"name":"coord"},"developer":{"name":"dev"},"delivery_checks":{"name":"checks-std","version":""}}`},
		{"empty root_path on existing project", uuid.NewV4().String(), `{"project_id":"` + existingProjID + `","root_path":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"empty name on existing project", uuid.NewV4().String(), `{"project_id":"` + existingProjID + `","name":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
	}
	for _, tc := range cases {
		request(t, h, "POST", "/v1/projects/attach", tc.body, tc.key, 400)
		if _, found, err := s.LookupMutationReceipt(t.Context(), store.Mutation{Key: tc.key, Method: http.MethodPost, Path: "/v1/projects/attach", Hash: "unused"}); err != nil || found {
			t.Fatalf("%s: rejected 400 wrote receipt or errored: found=%v err=%v", tc.name, found, err)
		}
	}
	afterProjects, err := s.ListProjects(t.Context())
	if err != nil || len(afterProjects) != len(beforeProjects) {
		t.Fatalf("explicit empty values leaked project rows: before=%d after=%d err=%v", len(beforeProjects), len(afterProjects), err)
	}

	// Retrying with the SAME Idempotency-Key after a 400 rejection with a corrected body
	// (omitting optional fields and sending an explicitly empty description) must succeed with 201 and default limit=1.
	fixedBody := `{"name":"Fixed Empty Desc","root_path":"` + repo + `","description":"","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`
	raw := request(t, h, "POST", "/v1/projects/attach", fixedBody, reusableKey, 201)
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.CreatedProject || receipt.Project.Description != "" || receipt.Binding.MaxConcurrentRequests != 1 {
		t.Fatalf("unexpected corrected retry receipt: %+v", receipt)
	}
}

func assertReadyAttachedDurableProjectA(t *testing.T, h http.Handler, projectID string) {
	t.Helper()
	repA, repABody := fetchReadiness(t, h, projectID)
	if !repA.Ready || !repA.Configured.RevmuxConfigured || repA.Configured.BindingSource != app.BindingSourceDurable {
		t.Fatalf("expected attached project A ready with durable binding, got %+v", repA)
	}
	if repA.Configured.MaxConcurrentRequests == nil || *repA.Configured.MaxConcurrentRequests != 2 ||
		repA.Configured.CoordinatorProfile == nil || repA.Configured.CoordinatorProfile.Name != "coord" ||
		repA.Configured.DeveloperProfile == nil || repA.Configured.DeveloperProfile.Name != "dev" ||
		repA.Configured.ReviewProfile == nil || repA.Configured.ReviewProfile.Name != "revmux-std" ||
		repA.Configured.DeliveryChecksProfile == nil || repA.Configured.DeliveryChecksProfile.Name != "checks-std" {
		t.Fatalf("unexpected durable profile refs in readiness: %+v", repA.Configured)
	}
	for _, secret := range []string{"canary-secret-bin-dir", "canary-coord-home", "canary-adapter", "--secret-arg", "gpt-5.4", "gemini-neon"} {
		if strings.Contains(string(repABody), secret) {
			t.Fatalf("readiness leaked %q in %s", secret, repABody)
		}
	}
}

func TestAttachProjectAPIOpenAPIValidationAuthAndLiveReadiness(t *testing.T) {
	s, h, _, marker, cat := setupAttachAPIFixture(t, true)
	repoA, headA := initTestGitRepo(t, true)
	repoB, headB := initTestGitRepo(t, true)
	repoD, _ := initTestGitRepo(t, true)

	// Reject unknown fields (including attempted command/home/policy injection), null fields, duplicate keys, missing Idempotency-Key.
	badPayloads := []string{
		`{"name":"Bad","root_path":"` + repoA + `","coordinator":{"name":"coord","command":["/bin/sh"]},"developer":{"name":"dev"}}`,
		`{"name":"Bad","root_path":"` + repoA + `","coordinator":{"name":"coord"},"developer":{"name":"dev"},"delivery_policy":{"publish_branch":true}}`,
		`{"name":"Bad","root_path":"` + repoA + `","coordinator":null,"developer":{"name":"dev"}}`,
		`{"name":"Bad","name":"Dup","root_path":"` + repoA + `","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`,
	}
	for _, body := range badPayloads {
		request(t, h, "POST", "/v1/projects/attach", body, uuid.NewV4().String(), 400)
	}
	request(t, h, "POST", "/v1/projects/attach", `{"name":"NoKey","root_path":"`+repoA+`","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`, "", 400)

	// Attach new project A with revmux + delivery checks and pinned profile versions.
	attachPayload, err := json.Marshal(map[string]any{
		"name":                     "Project A",
		"root_path":                repoA,
		"review_mode":              "revmux",
		"expected_head":            headA,
		"expected_object_format":   "sha1",
		"expected_repo_common_dir": filepath.Join(repoA, ".git"),
		"coordinator":              map[string]any{"name": "coord", "version": cat.Profiles["coord"].Version()},
		"developer":                map[string]any{"name": "dev", "version": cat.Profiles["dev"].Version()},
		"review":                   map[string]any{"name": "revmux-std", "version": cat.ReviewProfiles["revmux-std"].Version()},
		"delivery_checks":          map[string]any{"name": "checks-std", "version": cat.DeliveryCheckProfiles["checks-std"].Version()},
		"max_concurrent_requests":  2,
	})
	if err != nil {
		t.Fatal(err)
	}
	keyA := uuid.NewV4().String()
	assertAbsentAttachment(t, h, keyA, string(attachPayload))
	bodyA := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), keyA, 201)
	var receiptA domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(bodyA, &receiptA); err != nil {
		t.Fatal(err)
	}
	if !receiptA.CreatedProject || receiptA.HeadRevision != headA || receiptA.Binding.MaxConcurrentRequests != 2 {
		t.Fatalf("unexpected attach receipt A: %+v", receiptA)
	}
	// Ensure no private paths/commands leaked in receipt.
	for _, secret := range []string{"canary-secret-bin-dir", "canary-coord-home", "canary-adapter", "--secret-arg"} {
		if strings.Contains(string(bodyA), secret) {
			t.Fatalf("POST /v1/projects/attach leaked %q in %s", secret, bodyA)
		}
	}

	history := request(t, h, "GET", "/v1/projects/attach", "", keyA, 200)
	if !strings.Contains(string(history), receiptA.Project.ID) {
		t.Fatalf("committed attachment missing from history: %s", history)
	}
	request(t, h, "POST", "/v1/projects/attach?replay_only=true", string(attachPayload), keyA, 201)
	request(t, h, "POST", "/v1/projects/attach?replay_only=true", strings.Replace(string(attachPayload), headA, strings.Repeat("a", len(headA)), 1), keyA, 409)

	// Same-key retry returns exact same receipt; different payload with same key returns 409; different key on same root returns 409.
	replayA := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), keyA, 201)
	if string(replayA) != string(bodyA) {
		t.Fatalf("same-key replay diverged:\n%s\nvs\n%s", replayA, bodyA)
	}
	request(t, h, "POST", "/v1/projects/attach", `{"name":"Other","root_path":"`+repoA+`","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`, keyA, 409)
	request(t, h, "POST", "/v1/projects/attach", string(attachPayload), uuid.NewV4().String(), 409)

	// Immediately visible via GET /v1/projects, GET /v1/snapshot, and GET /v1/projects/{id}/readiness without restart.
	assertReadyAttachedDurableProjectA(t, h, receiptA.Project.ID)
	snapBody := request(t, h, "GET", "/v1/snapshot", "", "", 200)
	if !strings.Contains(string(snapBody), receiptA.Project.ID) {
		t.Fatalf("attached project missing from /v1/snapshot: %s", snapBody)
	}

	// Attach existing unbound project B: fails if open request exists, succeeds on clean unbound project.
	projB := createTestProject(t, h, "Existing B", repoB, domain.ReviewModeCoordinator)
	assertExplicitEmptyAttachValuesRejected(t, s, h, repoD, projB.ID)
	repoC, headC := initTestGitRepo(t, true)
	projC := createTestProject(t, h, "Existing C With Open Queue", repoC, domain.ReviewModeCoordinator)
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: projC.ID, Goal: "Pre-existing open request",
	}); err != nil {
		t.Fatal(err)
	}
	attachC, _ := json.Marshal(map[string]any{
		"project_id":    projC.ID,
		"expected_head": headC,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	request(t, h, "POST", "/v1/projects/attach", string(attachC), uuid.NewV4().String(), 409)

	attachB, _ := json.Marshal(map[string]any{
		"project_id":    projB.ID,
		"root_path":     repoB,
		"expected_head": headB,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	bodyB := request(t, h, "POST", "/v1/projects/attach", string(attachB), uuid.NewV4().String(), 201)
	var receiptB domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(bodyB, &receiptB); err != nil {
		t.Fatal(err)
	}
	if receiptB.CreatedProject || receiptB.Project.ID != projB.ID {
		t.Fatalf("unexpected existing attach receipt B: %+v", receiptB)
	}
	repB, _ := fetchReadiness(t, h, projB.ID)
	if !repB.Ready {
		t.Fatalf("expected attached existing project B ready, got %+v", repB)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("attach/readiness executed sentinel executable: %v", err)
	}
}

func TestProjectArchiveRestartUnarchiveViaPATCHRestoresBindingWithoutRestart(t *testing.T) {
	s, h, instance, marker, cat := setupAttachAPIFixture(t, true)
	repo, head := initTestGitRepo(t, true)

	attachPayload, _ := json.Marshal(map[string]any{
		"name":          "Archive Restart Bound",
		"root_path":     repo,
		"expected_head": head,
		"review_mode":   "revmux",
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
		"review":        map[string]any{"name": "revmux-std"},
	})
	body := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), uuid.NewV4().String(), 201)
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	projID := receipt.Project.ID
	if rep, _ := fetchReadiness(t, h, projID); !rep.Ready || !rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected attached project ready before archive, got %+v", rep)
	}

	// Archive via PATCH /v1/projects/{id}.
	request(t, h, "PATCH", "/v1/projects/"+projID, `{"archived":true,"expected_version":1}`, uuid.NewV4().String(), 200)

	// Simulate daemon restart against the same SQLite store and catalog.
	paths := local.Paths{DataDir: s.DataDir(), TokenFile: filepath.Join(canonicalTempDir(t), "owner.token")}
	rtRestarted, err := app.NewACPRuntime(t.Context(), s, paths, instance, true, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rtRestarted.Snapshot().Resolved.Config.Projects[projID]; ok {
		t.Fatalf("archived project %s should not be loaded into restarted runtime", projID)
	}
	readinessRestarted := app.NewProjectReadinessWithRuntime(s, paths, instance, rtRestarted)
	attachRestarted := app.NewProjectAttachmentService(s, rtRestarted, readinessRestarted, paths, instance, nil)
	hRestarted := New(t.Context(), s, WithACPRuntime(rtRestarted), WithProjectReadiness(readinessRestarted), WithProjectAttachment(attachRestarted))

	if rep, _ := fetchReadiness(t, hRestarted, projID); rep.Ready || rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected archived project after restart not ready/configured, got %+v", rep)
	}

	// Unarchive via PATCH /v1/projects/{id}: restores stored binding in runtime without restart or re-attach.
	unarchiveKey := uuid.NewV4().String()
	request(t, hRestarted, "PATCH", "/v1/projects/"+projID, `{"archived":false,"expected_version":2}`, unarchiveKey, 200)
	if rep, _ := fetchReadiness(t, hRestarted, projID); !rep.Ready || !rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected unarchived project immediately ready with restored binding, got %+v", rep)
	}
	// Idempotent replay after lost HTTP response stays 200 and ready.
	request(t, hRestarted, "PATCH", "/v1/projects/"+projID, `{"archived":false,"expected_version":2}`, unarchiveKey, 200)
	if rep, _ := fetchReadiness(t, hRestarted, projID); !rep.Ready || !rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected unarchived project still ready after idempotent replay, got %+v", rep)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("archive/unarchive readiness executed sentinel executable: %v", err)
	}
}

func TestProjectCreateAndEditRootPathViaHTTPUpdatesRuntimeReadinessAndSharedRepo(t *testing.T) {
	_, h, _, marker, _ := setupAttachAPIFixture(t, true)
	repo, head := initTestGitRepo(t, true)
	linkedCreate := filepath.Join(filepath.Dir(repo), "http-linked-create")
	linkedEdit := filepath.Join(filepath.Dir(repo), "http-linked-edit")
	runGitTest(t, repo, "worktree", "add", "-b", "http-linked-create", linkedCreate)
	runGitTest(t, repo, "worktree", "add", "-b", "http-linked-edit", linkedEdit)

	attachPayload, _ := json.Marshal(map[string]any{
		"name":          "Bound Main HTTP",
		"root_path":     repo,
		"expected_head": head,
		"review_mode":   "revmux",
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
		"review":        map[string]any{"name": "revmux-std"},
	})
	body := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), uuid.NewV4().String(), 201)
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(body, &receipt); err != nil {
		t.Fatal(err)
	}
	projID := receipt.Project.ID

	// POST /v1/projects on a linked worktree succeeds and refreshes runtime without restart.
	createPayload, _ := json.Marshal(map[string]any{"name": "HTTP Linked", "root_path": linkedCreate})
	createBody := request(t, h, "POST", "/v1/projects", string(createPayload), uuid.NewV4().String(), 201)
	var createdProj domain.Project
	if err := json.Unmarshal(createBody, &createdProj); err != nil {
		t.Fatal(err)
	}

	// PATCH /v1/projects/{id} changing ONLY root_path to another linked worktree (same Git common dir)
	// immediately flips readiness to not ready with acp_binding_root_mismatch without restart.
	editPayload, _ := json.Marshal(map[string]any{"root_path": linkedEdit, "expected_version": 1})
	editKey := uuid.NewV4().String()
	request(t, h, "PATCH", "/v1/projects/"+projID, string(editPayload), editKey, 200)
	repMismatch, _ := fetchReadiness(t, h, projID)
	if repMismatch.Ready || repMismatch.Configured.BindingSource != app.BindingSourceDurableInvalid || !hasIssueCode(repMismatch.Checks.ACP.Issues, string(acp.BindingIssueRootMismatch)) {
		t.Fatalf("expected acp_binding_root_mismatch after root_path PATCH, got %+v", repMismatch)
	}
	// Idempotent replay stays 200 and preserves mismatch.
	request(t, h, "PATCH", "/v1/projects/"+projID, string(editPayload), editKey, 200)

	// Restore original root_path via PATCH -> readiness immediately recovers without restart or re-attach.
	restorePayload, _ := json.Marshal(map[string]any{"root_path": repo, "expected_version": 2})
	request(t, h, "PATCH", "/v1/projects/"+projID, string(restorePayload), uuid.NewV4().String(), 200)
	repRestored, _ := fetchReadiness(t, h, projID)
	if !repRestored.Ready || !repRestored.Configured.ACPProjectConfigured || repRestored.Configured.BindingSource != app.BindingSourceDurable {
		t.Fatalf("expected readiness restored after reverting root_path, got %+v", repRestored)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("root_path readiness executed sentinel executable: %v", err)
	}
}

func seedFinishedConsumedRequest(t *testing.T, s *store.Store, projectID, head string) {
	t.Helper()
	mustMut := func(target store.RequestTarget, in store.RequestInput) store.Result {
		res, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), in)
		if err != nil {
			t.Fatalf("%s failed: %v", target.Action, err)
		}
		return res
	}
	var req domain.Request
	if err := json.Unmarshal(mustMut(store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, store.RequestInput{
		ProjectID: projectID, Goal: "Finished historical HTTP request", ProtocolVersion: domain.RequestProtocolReviewFlow,
	}).Body, &req); err != nil {
		t.Fatal(err)
	}
	claimed, err := s.ClaimACP(t.Context(), projectID)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimACP failed: claimed=%+v err=%v", claimed, err)
	}
	if err := s.StartACPPrompt(t.Context(), claimed, "http-hist-sess", "coord"); err != nil {
		t.Fatal(err)
	}
	mustMut(store.RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: req.ID}, store.RequestInput{})
	var card domain.RequestCard
	if err := json.Unmarshal(mustMut(store.RequestTarget{Actor: domain.Coordinator, Action: "add-card", RequestID: req.ID}, store.RequestInput{Title: "Hist card"}).Body, &card); err != nil {
		t.Fatal(err)
	}
	mustMut(store.RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID}, store.RequestInput{State: "development", ExpectedVersion: 1})
	mustMut(store.RequestTarget{Actor: card.ID, Action: "move", RequestID: req.ID, CardID: card.ID}, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: head})
	mustMut(store.RequestTarget{Actor: domain.Coordinator, Action: "move", RequestID: req.ID, CardID: card.ID}, store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	mustMut(store.RequestTarget{Actor: domain.Coordinator, Action: "close", RequestID: req.ID}, store.RequestInput{
		Revision: head, Verification: "ok", Summary: "completed historically", CardVersions: []string{card.ID + "@4"},
	})
	if err := s.FinishACP(t.Context(), claimed, ""); err != nil {
		t.Fatal(err)
	}
}

func TestAttachProjectHTTPPreCanceledAndHistoricalFinishedProject(t *testing.T) {
	s, dataDir, tokenFile, instance := openReadinessFixture(t)
	baseDir := canonicalTempDir(t)
	marker := filepath.Join(baseDir, "http-attach-sentinel.log")
	binDir := filepath.Join(baseDir, "bin")
	coordHome := filepath.Join(baseDir, "coord-home")
	devHome := filepath.Join(baseDir, "dev-home")
	for _, dir := range []string{binDir, coordHome, devHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeSentinelExecutable(t, binDir, "artelctl", marker)
	adapterBin := writeSentinelExecutable(t, binDir, "adapter", marker)
	cat := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 120,
		Profiles: map[string]acp.Profile{
			"coord": {Command: []string{adapterBin}, Home: coordHome, Model: "gpt-5.4"},
			"dev":   {Command: []string{adapterBin}, Home: devHome, Model: "gemini-neon"},
		},
	}
	paths := local.Paths{DataDir: dataDir, TokenFile: tokenFile}
	rt, err := app.NewACPRuntime(t.Context(), s, paths, instance, true, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(s, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(s, rt, readiness, paths, instance, nil)
	h := New(t.Context(), s, WithACPRuntime(rt), WithProjectReadiness(readiness), WithProjectAttachment(attachSvc))

	// 1. Pre-canceled HTTP POST /v1/projects/attach aborts cleanly without persisting any project or binding.
	repoPre, headPre := initTestGitRepo(t, true)
	prePayload, _ := json.Marshal(map[string]any{
		"name":          "HTTP Pre-Canceled",
		"root_path":     repoPre,
		"expected_head": headPre,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	preCtx, cancelPre := context.WithCancel(t.Context())
	cancelPre()
	reqPre := httptest.NewRequestWithContext(preCtx, http.MethodPost, "/v1/projects/attach", strings.NewReader(string(prePayload)))
	reqPre.Header.Set("Content-Type", "application/json")
	reqPre.Header.Set("Idempotency-Key", uuid.NewV4().String())
	recPre := httptest.NewRecorder()
	h.ServeHTTP(recPre, reqPre)
	if recPre.Code == http.StatusCreated {
		t.Fatalf("pre-canceled HTTP attach unexpectedly succeeded: %s", recPre.Body)
	}
	if list, err := s.ListProjects(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("pre-canceled HTTP attach leaked projects: %+v err=%v", list, err)
	}

	// 2. Existing unbound project with a finished done request (wake=1, consumed=1) attaches via HTTP and is immediately ready.
	repoHist, headHist := initTestGitRepo(t, true)
	createPayload, _ := json.Marshal(map[string]any{
		"name":        "HTTP Historical Unbound",
		"root_path":   repoHist,
		"review_mode": "coordinator",
	})
	var proj domain.Project
	if err := json.Unmarshal(request(t, h, "POST", "/v1/projects", string(createPayload), uuid.NewV4().String(), 201), &proj); err != nil {
		t.Fatal(err)
	}
	seedFinishedConsumedRequest(t, s, proj.ID, headHist)

	attachPayload, _ := json.Marshal(map[string]any{
		"project_id":    proj.ID,
		"root_path":     repoHist,
		"expected_head": headHist,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	key := uuid.NewV4().String()
	attachBody := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), key, 201)
	if rep, _ := fetchReadiness(t, h, proj.ID); !rep.Ready || !rep.Configured.ACPProjectConfigured {
		t.Fatalf("expected attached historical project immediately ready, got %+v", rep)
	}
	replayBody := request(t, h, "POST", "/v1/projects/attach", string(attachPayload), key, 201)
	if string(replayBody) != string(attachBody) {
		t.Fatalf("HTTP attach replay diverged:\n%s\nvs\n%s", replayBody, attachBody)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("HTTP attach executed sentinel: %v", err)
	}
}

func TestAttachProjectAndRequestUTF8ByteBoundaries(t *testing.T) {
	s, h, _, _, _ := setupAttachAPIFixture(t, true)
	repoAttach, headAttach := initTestGitRepo(t, true)
	repoCreate, _ := initTestGitRepo(t, true)

	// 8192 two-byte UTF-8 runes = exactly 16384 UTF-8 bytes; + "a" = 8193 runes (well below 16384 runes) but 16385 bytes.
	exact16K := strings.Repeat("я", 8192)
	over16K := exact16K + "a"

	// 1. POST /v1/projects/attach enforces project description limit in UTF-8 bytes (not code points).
	overAttachBody, err := json.Marshal(map[string]any{
		"name":          "UTF8 Over Attach",
		"root_path":     repoAttach,
		"description":   over16K,
		"expected_head": headAttach,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	overKey := uuid.NewV4().String()
	request(t, h, "POST", "/v1/projects/attach", string(overAttachBody), overKey, 400)
	if list, err := s.ListProjects(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("oversized UTF-8 attach description leaked projects: %+v err=%v", list, err)
	}

	exactAttachBody, err := json.Marshal(map[string]any{
		"name":          "UTF8 Exact Attach",
		"root_path":     repoAttach,
		"description":   exact16K,
		"expected_head": headAttach,
		"coordinator":   map[string]any{"name": "coord"},
		"developer":     map[string]any{"name": "dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawReceipt := request(t, h, "POST", "/v1/projects/attach", string(exactAttachBody), uuid.NewV4().String(), 201)
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(rawReceipt, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Project.Description != exact16K {
		t.Fatalf("attached project description length=%d want %d", len(receipt.Project.Description), len(exact16K))
	}

	// 2. POST /v1/projects and PATCH /v1/projects/{id} enforce project description limit in UTF-8 bytes.
	overCreateBody, _ := json.Marshal(map[string]any{"name": "UTF8 Over Project", "root_path": repoCreate, "description": over16K})
	request(t, h, "POST", "/v1/projects", string(overCreateBody), uuid.NewV4().String(), 400)

	exactCreateBody, _ := json.Marshal(map[string]any{"name": "UTF8 Exact Project", "root_path": repoCreate, "description": exact16K})
	rawProj := request(t, h, "POST", "/v1/projects", string(exactCreateBody), uuid.NewV4().String(), 201)
	var proj domain.Project
	if err := json.Unmarshal(rawProj, &proj); err != nil {
		t.Fatal(err)
	}
	if proj.Description != exact16K {
		t.Fatalf("created project description length=%d want %d", len(proj.Description), len(exact16K))
	}

	overPatchBody, _ := json.Marshal(map[string]any{"expected_version": proj.Version, "description": over16K})
	request(t, h, "PATCH", "/v1/projects/"+proj.ID, string(overPatchBody), uuid.NewV4().String(), 400)

	exactPatchBody, _ := json.Marshal(map[string]any{"expected_version": proj.Version, "description": exact16K})
	rawPatched := request(t, h, "PATCH", "/v1/projects/"+proj.ID, string(exactPatchBody), uuid.NewV4().String(), 200)
	var patched domain.Project
	if err := json.Unmarshal(rawPatched, &patched); err != nil {
		t.Fatal(err)
	}
	if patched.Description != exact16K {
		t.Fatalf("patched project description length=%d want %d", len(patched.Description), len(exact16K))
	}

	// 3. POST /acp/v1/requests enforces request goal limit in UTF-8 bytes.
	ownerToken := uuid.NewV4().String()
	protectedOwner := Protect(ownerToken, "127.0.0.1:7331", h)
	overReqBody, _ := json.Marshal(map[string]any{"project_id": proj.ID, "goal": over16K})
	callOwnerRaw(t, protectedOwner, app.RequestCredential{Token: ownerToken}, "POST", "/acp/v1/requests", string(overReqBody), uuid.NewV4().String(), 400)

	exactReqBody, _ := json.Marshal(map[string]any{"project_id": proj.ID, "goal": exact16K})
	rawWorkReq := callOwnerRaw(t, protectedOwner, app.RequestCredential{Token: ownerToken}, "POST", "/acp/v1/requests", string(exactReqBody), uuid.NewV4().String(), 200)
	var workReq domain.Request
	if err := json.Unmarshal(rawWorkReq, &workReq); err != nil {
		t.Fatal(err)
	}
	if workReq.Goal != exact16K {
		t.Fatalf("created request goal length=%d want %d", len(workReq.Goal), len(exact16K))
	}
}

func validateOpenAPISchemaValue(t *testing.T, schemaName string, rawJSON string) error {
	t.Helper()
	doc := contract(t)
	s := doc.Components.Schemas[schemaName]
	if s == nil || s.Value == nil {
		t.Fatalf("missing OpenAPI schema %s", schemaName)
	}
	var val any
	if err := json.Unmarshal([]byte(rawJSON), &val); err != nil {
		t.Fatalf("unmarshal test JSON %s: %v", rawJSON, err)
	}
	return s.Value.VisitJSON(val)
}

func TestAttachProjectOpenAPISchemaMutualExclusivityAndProfileNamePattern(t *testing.T) {
	doc := contract(t)
	attachSchema := doc.Components.Schemas["AttachProjectRequest"]
	if attachSchema == nil || attachSchema.Value == nil || len(attachSchema.Value.OneOf) != 2 {
		t.Fatalf("expected AttachProjectRequest to define 2 mutually exclusive oneOf variants, got %+v", attachSchema)
	}
	newProjDesc := attachSchema.Value.OneOf[0].Value.Properties["description"]
	if newProjDesc == nil || newProjDesc.Value == nil {
		t.Fatal("missing description property on new-project AttachProjectRequest variant")
	}
	if newProjDesc.Value.Description == "" || newProjDesc.Value.Extensions["x-max-utf8-bytes"] != float64(16384) && newProjDesc.Value.Extensions["x-max-utf8-bytes"] != 16384 {
		t.Fatalf("expected description with x-max-utf8-bytes=16384, got desc=%q ext=%#v", newProjDesc.Value.Description, newProjDesc.Value.Extensions["x-max-utf8-bytes"])
	}

	sampleID := uuid.NewV4().String()
	validAttachPayloads := []struct {
		name string
		body string
	}{
		{"new_project", `{"name":"New","root_path":"/tmp/repo","description":"ok","coordinator":{"name":"coord.v1"},"developer":{"name":"dev_1"}}`},
		{"existing_project", `{"project_id":"` + sampleID + `","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"existing_project_with_root", `{"project_id":"` + sampleID + `","root_path":"/tmp/repo","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"new_direct_only_without_coordinator", `{"name":"DirectOnly","root_path":"/tmp/repo","developer":{"name":"dev"}}`},
		{"existing_direct_only_without_coordinator", `{"project_id":"` + sampleID + `","developer":{"name":"dev"}}`},
	}
	for _, tc := range validAttachPayloads {
		if err := validateOpenAPISchemaValue(t, "AttachProjectRequest", tc.body); err != nil {
			t.Fatalf("OpenAPI rejected valid AttachProjectRequest %s: %v", tc.name, err)
		}
	}

	invalidAttachPayloads := []struct {
		name string
		body string
	}{
		{"both_project_id_and_name", `{"project_id":"` + sampleID + `","name":"Both","root_path":"/tmp/repo","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"existing_with_description", `{"project_id":"` + sampleID + `","description":"nope","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"neither_target", `{"coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"new_missing_root_path", `{"name":"NoRoot","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"new_missing_name", `{"root_path":"/tmp/repo","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`},
		{"missing_developer", `{"name":"NoDev","root_path":"/tmp/repo","coordinator":{"name":"coord"}}`},
		{"dotdot_profile_name", `{"name":"BadProf","root_path":"/tmp/repo","coordinator":{"name":"bad..name"},"developer":{"name":"dev"}}`},
	}
	for _, tc := range invalidAttachPayloads {
		if err := validateOpenAPISchemaValue(t, "AttachProjectRequest", tc.body); err == nil {
			t.Fatalf("OpenAPI accepted invalid AttachProjectRequest %s: %s", tc.name, tc.body)
		}
	}

	for _, tc := range []struct {
		name string
		want bool
	}{
		{"a", true},
		{"a.", true},
		{"a.b", true},
		{"codex-coord.v1_2", true},
		{"a..b", false},
		{"a..", false},
		{"..a", false},
		{"a...b", false},
		{".a", false},
		{"-a", false},
	} {
		err := validateOpenAPISchemaValue(t, "ProfileName", `"`+tc.name+`"`)
		if (err == nil) != tc.want {
			t.Fatalf("OpenAPI ProfileName(%q): valid=%v want %v (err=%v)", tc.name, err == nil, tc.want, err)
		}
		if domain.ValidProfileName(tc.name) != tc.want {
			t.Fatalf("domain.ValidProfileName(%q): got %v want %v", tc.name, !tc.want, tc.want)
		}
	}

	// Verify live HTTP handler rejects consecutive-dot profile names and conflicting target combinations with 400.
	_, h, _, _, _ := setupAttachAPIFixture(t, true)
	repo, _ := initTestGitRepo(t, true)
	for _, body := range []string{
		`{"name":"DotDot","root_path":"` + repo + `","coordinator":{"name":"bad..coord"},"developer":{"name":"dev"}}`,
		`{"project_id":"` + sampleID + `","name":"Conflict","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`,
		`{"project_id":"` + sampleID + `","description":"Conflict","coordinator":{"name":"coord"},"developer":{"name":"dev"}}`,
	} {
		request(t, h, "POST", "/v1/projects/attach", body, uuid.NewV4().String(), 400)
	}
}

func assertAbsentAttachment(t *testing.T, h http.Handler, key, payload string) {
	t.Helper()
	const path = "/v1/projects/attach"
	request(t, h, "GET", path, "", "", 400)
	request(t, h, "POST", path+"?replay_only=true", payload, key, 409)
	request(t, h, "POST", path+"?replay_only=false", payload, key, 400)
	raw := request(t, h, "GET", path, "", key, 200)
	if strings.Contains(string(raw), "receipt") {
		t.Fatalf("absent key must stay empty after replay-only submission: %s", raw)
	}
}
