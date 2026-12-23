package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unicode"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

type wavesCLITestEnv struct {
	endpoint  string
	tokenFile string
	token     string
	instance  string
	marker    string
	handler   http.Handler
}

func newWavesCLITestEnv(t *testing.T) wavesCLITestEnv {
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
	marker := filepath.Join(baseDir, "waves-cli-sentinel.log")
	binDir := filepath.Join(baseDir, "waves-cli-bins")
	coordHome := filepath.Join(baseDir, "waves-cli-coord")
	devHome := filepath.Join(baseDir, "waves-cli-dev")
	revHome := filepath.Join(baseDir, "waves-cli-rev")
	revCfg := filepath.Join(baseDir, "waves-cli-rev-cfg")
	for _, dir := range []string{binDir, coordHome, devHome, revHome, revCfg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	adapterBin := writeProjectSentinel(t, binDir, "fake-acp", marker)
	revmuxBin := writeProjectSentinel(t, binDir, "fake-revmux", marker)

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
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	waveSvc := app.NewWaveService(st, attachSvc, readiness, nil)

	apiHandler := api.New(t.Context(), st,
		api.WithACPRuntime(rt),
		api.WithProjectReadiness(readiness),
		api.WithProjectAttachment(attachSvc),
		api.WithWaves(waveSvc),
	)
	var protected http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protected.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	protected = api.Protect(token, server.Listener.Addr().String(), apiHandler)
	return wavesCLITestEnv{
		endpoint:  server.URL,
		tokenFile: paths.TokenFile,
		token:     token,
		instance:  instance,
		marker:    marker,
		handler:   apiHandler,
	}
}

func runWavesCLI(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, strings.TrimSpace(out.String()), strings.TrimSpace(errOut.String())
}

func assertCLIWaveAdmissionNotice(t *testing.T, label string, notice waveAdmissionNotice) {
	t.Helper()
	if notice.Status != waveAdmissionNotStarted || notice.Started {
		t.Fatalf("%s: unexpected admission notice status=%q started=%v", label, notice.Status, notice.Started)
	}
	if !strings.Contains(strings.ToLower(notice.ApprovalWarning), "future admission") {
		t.Fatalf("%s: missing approval_warning text: %q", label, notice.ApprovalWarning)
	}
	if !strings.Contains(strings.ToLower(notice.StatusNotice), "not started") {
		t.Fatalf("%s: missing status_notice text: %q", label, notice.StatusNotice)
	}
}

func assertCLIWaveAdmissionText(t *testing.T, label, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, want := range []string{"admission: status=not_started started=false", "approval warning:", "future admission", "admission status:", "not started"} {
		if !strings.Contains(lower, want) {
			t.Fatalf("%s: text output missing %q:\n%s", label, want, text)
		}
	}
}

func assertCLIWaveTextDetails(t *testing.T, label, text, ffsHead, webHead string, expectDecideHint bool) {
	t.Helper()
	assertCLIWaveAdmissionText(t, label, text)
	for _, want := range []string{
		"name=FFS",
		"name=WEB",
		"repo_common_dir=",
		"head=" + ffsHead,
		"head=" + webHead,
		"Epic key: item-epic-ffs",
		"Epic key: item-epic-web",
		"Expected base: " + ffsHead,
		"Depends on: FFS-1",
		"Merge condition: branch=main required_revisions=" + ffsHead + " required_item_keys=FFS-1 grants_merge_or_push=false",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("%s: text output missing %q:\n%s", label, want, text)
		}
	}
	if strings.Contains(text, "--decision approved|") || strings.Contains(text, "--decision approved ") || strings.HasSuffix(text, "--decision approved") {
		t.Fatalf("%s: unsafe copyable decide hint prefilled approved or shell pipe:\n%s", label, text)
	}
	if expectDecideHint {
		for _, want := range []string{
			"Allowed --decision values: approved, rejected, cancelled",
			"--decision CHOOSE_DECISION",
		} {
			if !strings.Contains(text, want) {
				t.Fatalf("%s: text output missing safe decide hint %q:\n%s", label, want, text)
			}
		}
	}
}

func TestWavesCLIFlowReplayAndErrorExitCodes(t *testing.T) {
	env := newWavesCLITestEnv(t)
	reposDir := canonicalProjectTempDir(t)
	ffsRoot, ffsHead := newTempGitRepo(t, reposDir, "cli-wave-ffs")
	webRoot, webHead := newTempGitRepo(t, reposDir, "cli-wave-web")

	catalog := assertWavesCLIProfileCatalogAndVersioning(t, env, ffsRoot)
	specDir := t.TempDir()
	specV1Path := filepath.Join(specDir, "wave-v1.json")
	specV1 := map[string]any{
		"title":    "CLI Wave 1",
		"epic_key": "cli-wave-1",
		"projects": []map[string]any{
			{
				"key":                     "FFS",
				"name":                    "FFS",
				"root_path":               ffsRoot,
				"review_mode":             "revmux",
				"coordinator":             map[string]any{"name": "coord", "version": catalog["coord"]},
				"developer":               map[string]any{"name": "dev", "version": catalog["dev"]},
				"review":                  map[string]any{"name": "revmux-std", "version": catalog["revmux-std"]},
				"max_concurrent_requests": 2,
			},
			{
				"key":         "WEB",
				"name":        "WEB",
				"root_path":   webRoot,
				"review_mode": "coordinator",
				"coordinator": map[string]any{"name": "coord", "version": catalog["coord"]},
				"developer":   map[string]any{"name": "dev", "version": catalog["dev"]},
			},
		},
		"items": []map[string]any{
			{
				"key":                    "FFS-1",
				"project_key":            "FFS",
				"goal":                   "Implement FFS-1",
				"epic_key":               "item-epic-ffs",
				"expected_base_revision": ffsHead,
				"review_required":        true,
			},
			{
				"key":             "WEB-1",
				"project_key":     "WEB",
				"goal":            "Implement WEB-1",
				"epic_key":        "item-epic-web",
				"review_required": true,
				"depends_on":      []string{"FFS-1"},
				"merge_conditions": []map[string]any{
					{
						"target_branch":      "main",
						"required_revisions": []string{ffsHead},
						"required_item_keys": []string{"FFS-1"},
					},
				},
			},
		},
	}
	rawV1, err := json.Marshal(specV1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specV1Path, rawV1, 0o600); err != nil {
		t.Fatal(err)
	}

	tamperedV1Path := filepath.Join(specDir, "wave-v1-tampered.json")
	if err := os.WriteFile(tamperedV1Path, bytes.Replace(rawV1, []byte("CLI Wave 1"), []byte("CLI Wave Tampered"), 1), 0o600); err != nil {
		t.Fatal(err)
	}

	assertWavesCLIHelpAndFlags(t, specV1Path)
	previewDigest := assertWavesCLIPreview(t, env.endpoint, env.tokenFile, specV1Path, ffsHead, webHead)
	created := assertWavesCLICreateListAndShow(t, env, specV1Path, tamperedV1Path, previewDigest, ffsHead, webHead)
	assertWavesCLIDecideV1(t, env, created)
	assertWavesCLIReviseRejectsInvalidPayloads(t, env.endpoint, env.tokenFile, specDir, ffsRoot, webRoot, created.Wave.ID)
	v2 := assertWavesCLIReviseAndRetryHint(t, env, specDir, specV1Path, specV1, created, ffsHead, webHead)
	assertWavesCLILostResponseReplayAndOwnerOnlyAuth(t, env, created.Wave.ID, v2)
	assertWavesCLIZeroSideEffects(t, env)
}

func assertWavesCLIProfileCatalogAndVersioning(t *testing.T, env wavesCLITestEnv, ffsRoot string) map[string]string {
	t.Helper()
	code, out, errOut := runWavesCLI("projects", "profiles", "--endpoint", env.endpoint, "--token-file", env.tokenFile)
	if code != 0 {
		t.Fatalf("projects profiles failed: code=%d err=%q", code, errOut)
	}
	var cat app.ACPProfileCatalogResponse
	if err := json.Unmarshal([]byte(out), &cat); err != nil {
		t.Fatal(err)
	}
	versions := make(map[string]string)
	for _, p := range cat.Profiles {
		versions[p.Name] = p.Version
	}
	for _, p := range cat.ReviewProfiles {
		versions[p.Name] = p.Version
	}
	for _, name := range []string{"coord", "dev", "revmux-std"} {
		if !domain.ValidProfileVersion(versions[name]) {
			t.Fatalf("missing valid catalog version for %s: %+v", name, versions)
		}
	}

	// Pinning a wrong 64-hex profile version blocks the project in read-only preview.
	spoofPath := filepath.Join(t.TempDir(), "spoof-profile.json")
	spoofSpec, err := json.Marshal(map[string]any{
		"title": "Spoofed profile version",
		"projects": []map[string]any{
			{
				"key":         "FFS",
				"name":        "FFS",
				"root_path":   ffsRoot,
				"review_mode": "coordinator",
				"coordinator": map[string]any{"name": "coord", "version": strings.Repeat("0", 64)},
				"developer":   map[string]any{"name": "dev", "version": versions["dev"]},
			},
		},
		"items": []map[string]any{
			{"key": "FFS-1", "project_key": "FFS", "goal": "Should be blocked", "review_required": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spoofPath, spoofSpec, 0o600); err != nil {
		t.Fatal(err)
	}
	code, spoofOut, errOut := runWavesCLI("waves", "preview", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", spoofPath)
	if code != 0 {
		t.Fatalf("spoofed profile preview failed: code=%d err=%q", code, errOut)
	}
	var spoofPreview waveVersionResponse
	if err := json.Unmarshal([]byte(spoofOut), &spoofPreview); err != nil {
		t.Fatal(err)
	}
	if spoofPreview.BlockedProjects != 1 || spoofPreview.ReadyItems != 0 {
		t.Fatalf("expected mismatched profile version to block project: %+v", spoofPreview)
	}
	assertCLIWaveAdmissionNotice(t, "spoof preview", spoofPreview.Admission)
	return versions
}

func assertWavesCLIHelpAndFlags(t *testing.T, specV1Path string) {
	t.Helper()
	if code, out, _ := runWavesCLI("--help"); code != 0 || !strings.Contains(out, "init --help") || !strings.Contains(out, "waves --help") {
		t.Fatalf("top-level --help missing init or waves: code=%d out=%q", code, out)
	}
	if code, out, _ := runWavesCLI("init", "--help"); code != 0 || !strings.Contains(out, "--replay-only") {
		t.Fatalf("init --help regressed: code=%d out=%q", code, out)
	}
	if code, out, _ := runWavesCLI("waves", "--help"); code != 0 ||
		!strings.Contains(out, "--expected-digest HEX") ||
		!strings.Contains(out, "not_started") ||
		!strings.Contains(out, "--format json|text") {
		t.Fatalf("waves --help missing required flags or admission notice: code=%d out=%q", code, out)
	}
	if code, out, _ := runWavesCLI("waves", "decide", "--help"); code != 0 ||
		!strings.Contains(out, "--expected-digest") ||
		!strings.Contains(out, "persisted create/revise/show") ||
		!strings.Contains(strings.ToLower(out), "preview has version 0") ||
		!strings.Contains(strings.ToLower(out), "future admission") {
		t.Fatalf("waves decide --help missing persisted-version digest guidance or warning: code=%d out=%q", code, out)
	}
	if code, _, _ := runWavesCLI("waves", "create"); code != 2 {
		t.Fatalf("expected exit 2 for missing --file, got %d", code)
	}
	if code, _, _ := runWavesCLI("waves", "preview", "--file", specV1Path, "--json", "--format", "text"); code != 2 {
		t.Fatalf("expected exit 2 for conflicting --json and --format text, got %d", code)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--wave", "not-a-uuid", "--expected-version", "1", "--expected-digest", strings.Repeat("a", 64), "--decision", "approved"); code != 2 {
		t.Fatalf("expected exit 2 for bad --wave UUID, got %d", code)
	}
}

func assertWavesCLIPreview(t *testing.T, endpoint, tokenFile, specV1Path, ffsHead, webHead string) string {
	t.Helper()
	// JSON preview preserves admission notice fields.
	code, out, errOut := runWavesCLI("waves", "preview", "--endpoint", endpoint, "--token-file", tokenFile, "--file", specV1Path, "--json")
	if code != 0 {
		t.Fatalf("waves preview failed: code=%d err=%q", code, errOut)
	}
	var preview waveVersionResponse
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatalf("invalid preview JSON: %v", err)
	}
	if preview.ReadyItems != 1 || preview.BlockedItems != 1 {
		t.Fatalf("unexpected preview counts: %+v", preview)
	}
	assertCLIWaveAdmissionNotice(t, "preview JSON", preview.Admission)

	// Text preview shows pre-decision approval warning, admission not_started, digest, identity, conditions, and blockers.
	code, textOut, errOut := runWavesCLI("waves", "preview", "--endpoint", endpoint, "--token-file", tokenFile, "--file", specV1Path, "--format", "text")
	if code != 0 {
		t.Fatalf("waves preview --format text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveTextDetails(t, "preview text", textOut, ffsHead, webHead, false)
	if !strings.Contains(textOut, preview.Digest) || !strings.Contains(textOut, "FFS-1") || !strings.Contains(textOut, "WEB-1") {
		t.Fatalf("preview text missing digest or items:\n%s", textOut)
	}
	return preview.Digest
}

func assertWavesCLICreateListAndShow(t *testing.T, env wavesCLITestEnv, specV1Path, tamperedV1Path, previewDigest, ffsHead, webHead string) waveCreateResponse {
	t.Helper()
	reqID := uuid.NewV4().String()
	code, createOut, errOut := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1Path, "--request-id", reqID)
	if code != 0 {
		t.Fatalf("waves create failed: code=%d err=%q", code, errOut)
	}
	code, replayOut, errOut := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1Path, "--request-id", reqID)
	if code != 0 || replayOut != createOut {
		t.Fatalf("waves create replay mismatch: code=%d err=%q", code, errOut)
	}
	if code, _, _ := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", tamperedV1Path, "--request-id", reqID); code != 1 {
		t.Fatalf("expected exit 1 on modified create payload with same --request-id, got %d", code)
	}

	var created waveCreateResponse
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatal(err)
	}
	if created.Version.Digest != previewDigest {
		t.Fatalf("create digest=%s want preview digest=%s", created.Version.Digest, previewDigest)
	}
	assertCLIWaveAdmissionNotice(t, "create JSON", created.Version.Admission)

	// Text format on create replay prints human-readable composition, admission notice, and safe decide hint.
	code, createTextOut, errOut := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1Path, "--request-id", reqID, "--format", "text")
	if code != 0 {
		t.Fatalf("waves create --format text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveTextDetails(t, "create text", createTextOut, ffsHead, webHead, true)
	if !strings.Contains(createTextOut, "--expected-digest "+created.Version.Digest) {
		t.Fatalf("create text missing exact decide digest hint:\n%s", createTextOut)
	}

	code, listOut, errOut := runWavesCLI("waves", "list", "--endpoint", env.endpoint, "--token-file", env.tokenFile)
	if code != 0 || !strings.Contains(listOut, created.Wave.ID) {
		t.Fatalf("waves list failed: code=%d out=%q err=%q", code, listOut, errOut)
	}
	code, showOut, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--wave", created.Wave.ID)
	if code != 0 {
		t.Fatalf("waves show failed: code=%d err=%q", code, errOut)
	}
	var view waveViewResponse
	if err := json.Unmarshal([]byte(showOut), &view); err != nil {
		t.Fatal(err)
	}
	assertCLIWaveAdmissionNotice(t, "show JSON", view.Admission)
	if len(view.Versions) != 1 {
		t.Fatalf("expected 1 version in show, got %d", len(view.Versions))
	}
	assertCLIWaveAdmissionNotice(t, "show.versions[0] JSON", view.Versions[0].Admission)

	code, showTextOut, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--wave", created.Wave.ID, "--format", "text")
	if code != 0 {
		t.Fatalf("waves show --format text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveTextDetails(t, "show text", showTextOut, ffsHead, webHead, true)
	if !strings.Contains(showTextOut, created.Version.Digest) {
		t.Fatalf("show text missing digest:\n%s", showTextOut)
	}
	return created
}

func assertWavesCLIDecideV1(t *testing.T, env wavesCLITestEnv, created waveCreateResponse) {
	t.Helper()
	// Decide enforces mandatory --expected-digest locally (exit 2) and rejects foreign digest on server (exit 1).
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--decision", "approved"); code != 2 {
		t.Fatalf("expected exit 2 when --expected-digest is omitted, got %d", code)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", "", "--decision", "approved"); code != 2 {
		t.Fatalf("expected exit 2 when --expected-digest is empty, got %d", code)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", "not-hex", "--decision", "approved"); code != 2 {
		t.Fatalf("expected exit 2 when --expected-digest is invalid hex, got %d", code)
	}
	foreignDigest := strings.Repeat("0", 64)
	if foreignDigest == created.Version.Digest {
		foreignDigest = strings.Repeat("f", 64)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", foreignDigest, "--decision", "approved"); code != 1 {
		t.Fatalf("expected exit 1 on foreign --expected-digest, got %d", code)
	}

	// Running the safe Next placeholder verbatim must fail locally with exit 2 without recording a decision.
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest,
		"--decision", "CHOOSE_DECISION"); code != 2 {
		t.Fatalf("expected exit 2 when --decision uses unreplaced placeholder, got %d", code)
	}

	// Exact decide + replay + modified payload rejection + duplicate decision conflict.
	decideKey := uuid.NewV4().String()
	code, decOut, errOut := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest,
		"--decision", "approved", "--comment", "cli approval", "--request-id", decideKey)
	if code != 0 || !strings.Contains(decOut, `"decision":"approved"`) {
		t.Fatalf("waves decide failed: code=%d out=%q err=%q", code, decOut, errOut)
	}
	code, decReplayOut, errOut := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest,
		"--decision", "approved", "--comment", "cli approval", "--request-id", decideKey)
	if code != 0 || decReplayOut != decOut {
		t.Fatalf("waves decide replay mismatch: code=%d err=%q", code, errOut)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest,
		"--decision", "rejected", "--comment", "cli approval", "--request-id", decideKey); code != 1 {
		t.Fatalf("expected exit 1 on modified decide payload with same --request-id, got %d", code)
	}
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest,
		"--decision", "approved"); code != 1 {
		t.Fatalf("expected exit 1 on duplicate wave decision, got %d", code)
	}
}

func assertWavesCLIReviseRejectsInvalidPayloads(t *testing.T, endpoint, tokenFile, specDir, ffsRoot, webRoot, waveID string) {
	t.Helper()
	ffsJSON, _ := json.Marshal(ffsRoot)
	webJSON, _ := json.Marshal(webRoot)
	badSpecs := []struct {
		name     string
		wantCode int
		raw      string
	}{
		{
			name:     "duplicate review_required",
			wantCode: 1,
			raw:      `{"title":"Bad","projects":[{"key":"WEB","name":"WEB","root_path":` + string(webJSON) + `,"review_mode":"coordinator","coordinator":{"name":"coord"},"developer":{"name":"dev"}}],"items":[{"key":"WEB-1","project_key":"WEB","goal":"work","review_required":true,"review_required":false}]}`,
		},
		{
			name:     "null review_required",
			wantCode: 1,
			raw:      `{"title":"Bad","projects":[{"key":"WEB","name":"WEB","root_path":` + string(webJSON) + `,"review_mode":"coordinator","coordinator":{"name":"coord"},"developer":{"name":"dev"}}],"items":[{"key":"WEB-1","project_key":"WEB","goal":"work","review_required":null}]}`,
		},
		{
			name:     "empty coordinator version",
			wantCode: 1,
			raw:      `{"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + string(ffsJSON) + `,"review_mode":"revmux","coordinator":{"name":"coord","version":""},"developer":{"name":"dev"},"review":{"name":"revmux-std"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"work","review_required":true}]}`,
		},
		{
			name:     "zero max_concurrent_requests",
			wantCode: 1,
			raw:      `{"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + string(ffsJSON) + `,"review_mode":"revmux","max_concurrent_requests":0,"coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"work","review_required":true}]}`,
		},
		{
			name:     "empty expected_head",
			wantCode: 1,
			raw:      `{"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + string(ffsJSON) + `,"review_mode":"revmux","expected_head":"","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"work","review_required":true}]}`,
		},
		{
			name:     "expected_version in file",
			wantCode: 2,
			raw:      `{"expected_version":1,"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + string(ffsJSON) + `,"review_mode":"revmux","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"work","review_required":true}]}`,
		},
	}
	for i, tc := range badSpecs {
		p := filepath.Join(specDir, "bad-revise-"+string(rune('a'+i))+".json")
		if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runWavesCLI("waves", "revise", "--endpoint", endpoint, "--token-file", tokenFile,
			"--wave", waveID, "--expected-version", "1", "--file", p)
		if code != tc.wantCode {
			t.Fatalf("%s: expected exit %d, got %d (out=%q err=%q)", tc.name, tc.wantCode, code, out, errOut)
		}
	}
	code, showOut, errOut := runWavesCLI("waves", "show", "--endpoint", endpoint, "--token-file", tokenFile, "--wave", waveID)
	if code != 0 {
		t.Fatalf("waves show after rejected revisions failed: code=%d err=%q", code, errOut)
	}
	var view waveViewResponse
	if err := json.Unmarshal([]byte(showOut), &view); err != nil {
		t.Fatal(err)
	}
	if view.Wave.CurrentVersion != 1 || len(view.Versions) != 1 {
		t.Fatalf("invalid revise persisted version into history: current=%d versions=%d", view.Wave.CurrentVersion, len(view.Versions))
	}
}

func assertWavesCLIReviseAndRetryHint(
	t *testing.T,
	env wavesCLITestEnv,
	specDir, specV1Path string,
	specV1 map[string]any,
	created waveCreateResponse,
	ffsHead, webHead string,
) waveVersionResponse {
	t.Helper()
	specV2Path := filepath.Join(specDir, "wave-v2.json")
	specV1["projects"].([]map[string]any)[1]["review_mode"] = "revmux"
	specV1["projects"].([]map[string]any)[1]["review"] = map[string]any{"name": "revmux-std"}
	rawV2, _ := json.Marshal(specV1)
	if err := os.WriteFile(specV2Path, rawV2, 0o600); err != nil {
		t.Fatal(err)
	}
	reviseKey := uuid.NewV4().String()
	code, revOut, errOut := runWavesCLI("waves", "revise", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--file", specV2Path, "--request-id", reviseKey)
	if code != 0 {
		t.Fatalf("waves revise failed: code=%d err=%q", code, errOut)
	}
	code, revReplayOut, errOut := runWavesCLI("waves", "revise", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--file", specV2Path, "--request-id", reviseKey)
	if code != 0 || revReplayOut != revOut {
		t.Fatalf("waves revise replay mismatch: code=%d err=%q", code, errOut)
	}
	code, revTextOut, errOut := runWavesCLI("waves", "revise", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--file", specV2Path, "--request-id", reviseKey, "--format", "text")
	if code != 0 {
		t.Fatalf("waves revise --format text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveTextDetails(t, "revise text", revTextOut, ffsHead, webHead, true)
	if !strings.Contains(revTextOut, "Diff from v1:") {
		t.Fatalf("revise text missing diff summary:\n%s", revTextOut)
	}
	var v2 waveVersionResponse
	if err := json.Unmarshal([]byte(revOut), &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.UnchangedItems != 1 || v2.ChangedItems != 1 {
		t.Fatalf("unexpected v2 CLI output: %+v", v2)
	}
	assertCLIWaveAdmissionNotice(t, "revise JSON", v2.Admission)

	// Stale version v1 cannot be decided after v2 exists.
	if code, _, _ := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", created.Wave.ID, "--expected-version", "1", "--expected-digest", created.Version.Digest, "--decision", "approved"); code != 1 {
		t.Fatalf("expected exit 1 on stale version decision, got %d", code)
	}

	srv500 := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()
	retryKey := uuid.NewV4().String()
	code, _, errOut = runWavesCLI("waves", "create", "--endpoint", srv500.URL, "--token-file", env.tokenFile, "--file", specV1Path, "--request-id", retryKey)
	if code != 1 || !strings.Contains(errOut, "--request-id "+retryKey) {
		t.Fatalf("expected exit 1 with retry hint, got code=%d err=%q", code, errOut)
	}
	return v2
}

func assertWavesCLILostResponseReplayAndOwnerOnlyAuth(t *testing.T, env wavesCLITestEnv, waveID string, v2 waveVersionResponse) {
	t.Helper()
	// Simulate a lost response after commit on POST /v1/waves/{id}/decisions:
	// the first request commits on the real handler, then drops the response with 500;
	// repeating the exact command with the same --request-id replays the committed receipt.
	var dropped atomic.Bool
	var proxyHandler http.Handler
	dropProxy := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHandler.ServeHTTP(w, r)
	}))
	defer dropProxy.Close()
	realProtected := api.Protect(env.token, dropProxy.Listener.Addr().String(), env.handler)
	proxyHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/decisions") && dropped.CompareAndSwap(false, true) {
			rec := httptest.NewRecorder()
			realProtected.ServeHTTP(rec, r)
			if rec.Code != http.StatusCreated {
				t.Errorf("expected real decide commit 201 before dropping response, got %d", rec.Code)
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		realProtected.ServeHTTP(w, r)
	})

	decideKey := uuid.NewV4().String()
	code, out, errOut := runWavesCLI("waves", "decide", "--endpoint", dropProxy.URL, "--token-file", env.tokenFile,
		"--wave", waveID, "--expected-version", "2", "--expected-digest", v2.Digest,
		"--decision", "approved", "--comment", "after lost response", "--request-id", decideKey)
	if code != 1 || out != "" || !strings.Contains(errOut, "--request-id "+decideKey) {
		t.Fatalf("lost response should exit 1 with retry hint: code=%d out=%q err=%q", code, out, errOut)
	}
	code, replayOut, errOut := runWavesCLI("waves", "decide", "--endpoint", dropProxy.URL, "--token-file", env.tokenFile,
		"--wave", waveID, "--expected-version", "2", "--expected-digest", v2.Digest,
		"--decision", "approved", "--comment", "after lost response", "--request-id", decideKey)
	if code != 0 {
		t.Fatalf("replay after lost response failed: code=%d err=%q", code, errOut)
	}
	var dec domain.WaveDecision
	if err := json.Unmarshal([]byte(replayOut), &dec); err != nil {
		t.Fatal(err)
	}
	if dec.WaveID != waveID || dec.WaveVersion != 2 || dec.VersionDigest != v2.Digest || dec.Decision != domain.WaveDecisionApproved {
		t.Fatalf("unexpected replayed decision receipt: %+v", dec)
	}

	// Non-owner credentials (agent grant token) are rejected with exit 1.
	badTokenDir := filepath.Join(canonicalProjectTempDir(t), "agent-cred")
	if err := os.MkdirAll(badTokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grant := app.NewRequestCredential(env.token, env.instance, uuid.NewV4().String(), domain.Coordinator)
	badTokenFile := filepath.Join(badTokenDir, "agent.token")
	if err := os.WriteFile(badTokenFile, []byte(grant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runWavesCLI("waves", "list", "--endpoint", env.endpoint, "--token-file", badTokenFile); code != 1 || !strings.Contains(errOut, "401") {
		t.Fatalf("expected exit 1 (401) for non-owner token, got code=%d err=%q", code, errOut)
	}
}

func assertWavesCLIZeroSideEffects(t *testing.T, env wavesCLITestEnv) {
	t.Helper()
	if _, err := os.Stat(env.marker); !os.IsNotExist(err) {
		t.Fatalf("waves CLI executed sentinel: %v", err)
	}
	code, projOut, errOut := runWavesCLI("projects", "list", "--endpoint", env.endpoint, "--token-file", env.tokenFile)
	if code != 0 || strings.TrimSpace(projOut) != `{"items":[]}` {
		t.Fatalf("approving wave must not attach or create projects yet: code=%d out=%q err=%q", code, projOut, errOut)
	}
	code, snapOut, errOut := runWavesCLI("snapshot", "--json", "--endpoint", env.endpoint, "--token-file", env.tokenFile)
	if code != 0 {
		t.Fatalf("snapshot failed: code=%d err=%q", code, errOut)
	}
	var snap struct {
		Projects []json.RawMessage `json:"projects"`
		Tasks    []json.RawMessage `json:"tasks"`
		Queues   []json.RawMessage `json:"queues"`
	}
	if err := json.Unmarshal([]byte(snapOut), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Projects) != 0 || len(snap.Tasks) != 0 || len(snap.Queues) != 0 {
		t.Fatalf("approving wave must not create projects, tasks, or queues: %s", snapOut)
	}
	code, evOut, errOut := runWavesCLI("requests", "events", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--after", "0")
	if code != 0 {
		t.Fatalf("requests events failed: code=%d err=%q", code, errOut)
	}
	var evResp struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(evOut), &evResp); err != nil {
		t.Fatal(err)
	}
	if len(evResp.Items) != 0 {
		t.Fatalf("approving wave must not emit request lifecycle events: %s", evOut)
	}
}

func TestWavesCLIDecideReceiptValidation(t *testing.T) {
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

	waveID := uuid.NewV4().String()
	digest := strings.Repeat("a", 64)
	otherDigest := strings.Repeat("b", 64)
	baseReceipt := func() domain.WaveDecision {
		return domain.WaveDecision{
			ID:                    uuid.NewV4().String(),
			WaveID:                waveID,
			WaveVersion:           1,
			VersionDigest:         digest,
			Decision:              domain.WaveDecisionApproved,
			Actor:                 domain.RequestOwner,
			AuthorizedAttachments: []domain.WaveAuthorizedAttachment{},
			AuthorizedItems:       []domain.WaveAuthorizedItem{},
		}
	}

	cases := []struct {
		name   string
		mutate func(*domain.WaveDecision)
	}{
		{name: "wrong wave_id", mutate: func(d *domain.WaveDecision) { d.WaveID = uuid.NewV4().String() }},
		{name: "wrong wave_version", mutate: func(d *domain.WaveDecision) { d.WaveVersion = 2 }},
		{name: "wrong version_digest", mutate: func(d *domain.WaveDecision) { d.VersionDigest = otherDigest }},
		{name: "wrong decision", mutate: func(d *domain.WaveDecision) { d.Decision = domain.WaveDecisionRejected }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := baseReceipt()
			tc.mutate(&rec)
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(raw)
			}))
			defer srv.Close()

			reqKey := uuid.NewV4().String()
			code, out, errOut := runWavesCLI("waves", "decide", "--endpoint", srv.URL, "--token-file", paths.TokenFile,
				"--wave", waveID, "--expected-version", "1", "--expected-digest", digest,
				"--decision", "approved", "--request-id", reqKey)
			if code != 1 || out != "" || !strings.Contains(errOut, "--request-id "+reqKey) {
				t.Fatalf("%s: expected exit 1 with retry hint, got code=%d out=%q err=%q", tc.name, code, out, errOut)
			}
		})
	}

	// Missing admission notice in preview response is rejected with exit 1.
	t.Run("preview missing admission", func(t *testing.T) {
		specPath := filepath.Join(t.TempDir(), "spec.json")
		if err := os.WriteFile(specPath, []byte(`{"title":"x","projects":[],"items":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		badPreview, err := json.Marshal(domain.WaveVersion{
			Version:   0,
			Digest:    digest,
			Title:     "x",
			Projects:  []domain.WaveProjectSpec{},
			Items:     []domain.WaveWorkItem{},
			CreatedBy: domain.RequestOwner,
		})
		if err != nil {
			t.Fatal(err)
		}
		srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(badPreview)
		}))
		defer srv.Close()

		code, out, errOut := runWavesCLI("waves", "preview", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--file", specPath)
		if code != 1 || out != "" || !strings.Contains(errOut, "invalid wave preview response") {
			t.Fatalf("expected exit 1 on missing admission notice, got code=%d out=%q err=%q", code, out, errOut)
		}
	})
}

func TestWavesCLITextExistingProjectMinimalSpec(t *testing.T) {
	env := newWavesCLITestEnv(t)
	reposDir := canonicalProjectTempDir(t)
	appRoot, appHead := newTempGitRepo(t, reposDir, "cli-wave-existing-app")

	code, attachOut, errOut := runWavesCLI("projects", "attach",
		"--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--name", "Existing App", "--root", appRoot, "--expected-head", appHead,
		"--coordinator", "coord", "--developer", "dev", "--max-concurrent", "1")
	if code != 0 {
		t.Fatalf("projects attach failed: code=%d err=%q", code, errOut)
	}
	var attached domain.ProjectAttachmentReceipt
	if err := json.Unmarshal([]byte(attachOut), &attached); err != nil {
		t.Fatal(err)
	}

	specPath := filepath.Join(t.TempDir(), "minimal-existing.json")
	rawSpec, err := json.Marshal(map[string]any{
		"title": "Minimal existing project wave",
		"projects": []map[string]any{
			{"key": "APP", "project_id": attached.Project.ID},
		},
		"items": []map[string]any{
			{"key": "APP-1", "project_key": "APP", "goal": "Prepare release checklist"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specPath, rawSpec, 0o600); err != nil {
		t.Fatal(err)
	}

	code, textOut, errOut := runWavesCLI("waves", "preview", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specPath, "--format", "text")
	if code != 0 {
		t.Fatalf("waves preview minimal existing failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveAdmissionText(t, "minimal existing preview text", textOut)
	for _, want := range []string{
		"name=Existing App",
		"project_id=" + attached.Project.ID,
		"kind=existing",
		"head=" + appHead,
		"APP-1",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("minimal existing preview text missing %q:\n%s", want, textOut)
		}
	}
}

func seedBig18VersionCLIWave(t *testing.T, env wavesCLITestEnv, bigRoot string) (waveID, lastDigest string) {
	t.Helper()
	specDir := t.TempDir()
	goalPad := strings.Repeat("a", 16000)
	writeBigSpec := func(ver int) string {
		items := make([]map[string]any, 15)
		for i := range 15 {
			items[i] = map[string]any{
				"key":             fmt.Sprintf("BIG-%d", i+1),
				"project_key":     "BIG",
				"goal":            fmt.Sprintf("v%02d-item%02d-%s", ver, i+1, goalPad),
				"review_required": false,
			}
		}
		raw, err := json.Marshal(map[string]any{
			"title": fmt.Sprintf("Big Wave v%02d", ver),
			"projects": []map[string]any{{
				"key":         "BIG",
				"name":        "BIG",
				"root_path":   bigRoot,
				"review_mode": "coordinator",
				"coordinator": map[string]any{"name": "coord"},
				"developer":   map[string]any{"name": "dev"},
			}},
			"items": items,
		})
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(specDir, fmt.Sprintf("big-v%02d.json", ver))
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	code, createOut, errOut := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", writeBigSpec(1))
	if code != 0 {
		t.Fatalf("big wave create failed: code=%d err=%q", code, errOut)
	}
	var created waveCreateResponse
	if err := json.Unmarshal([]byte(createOut), &created); err != nil {
		t.Fatal(err)
	}
	waveID = created.Wave.ID
	lastDigest = created.Version.Digest
	for ver := 2; ver <= 18; ver++ {
		if ver == 2 || ver == 10 {
			code, _, errOut = runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
				"--wave", waveID, "--expected-version", strconv.Itoa(ver-1), "--expected-digest", lastDigest, "--decision", "rejected")
			if code != 0 {
				t.Fatalf("big wave reject v%d failed: code=%d err=%q", ver-1, code, errOut)
			}
		}
		code, revOut, errOut := runWavesCLI("waves", "revise", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--expected-version", strconv.Itoa(ver-1), "--file", writeBigSpec(ver))
		if code != 0 {
			t.Fatalf("big wave revise v%d failed: code=%d err=%q", ver, code, errOut)
		}
		var saved waveVersionResponse
		if err := json.Unmarshal([]byte(revOut), &saved); err != nil {
			t.Fatal(err)
		}
		lastDigest = saved.Digest
	}
	return waveID, lastDigest
}

func TestWavesCLILargeHistoryOver4MiBShowAndPagination(t *testing.T) {
	env := newWavesCLITestEnv(t)
	reposDir := canonicalProjectTempDir(t)
	bigRoot, _ := newTempGitRepo(t, reposDir, "cli-wave-big")

	// Build 18 versions each with 15 x 16000-byte ASCII goals (~245 KiB each -> >4.4 MiB total history).
	waveID, lastDigest := seedBig18VersionCLIWave(t, env, bigRoot)

	// Default waves show (JSON & text) succeeds within the 4 MiB CLI limit and shows authoritative v18.
	code, showJSON, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--wave", waveID)
	if code != 0 {
		t.Fatalf("waves show on >4MiB history failed: code=%d err=%q", code, errOut)
	}
	var view waveViewResponse
	if err := json.Unmarshal([]byte(showJSON), &view); err != nil {
		t.Fatal(err)
	}
	if view.CurrentVersion.Version != 18 || view.CurrentVersion.Digest != lastDigest || !view.HasMoreVersions || view.NextVersionsAfter <= 0 {
		t.Fatalf("unexpected >4MiB show JSON: cur=v%d hasMore=%v next=%d", view.CurrentVersion.Version, view.HasMoreVersions, view.NextVersionsAfter)
	}
	assertCLIWaveAdmissionNotice(t, ">4MiB show current_version", view.CurrentVersion.Admission)

	// Historical page (v1..v2) in --format text still presents v18 as current and NEVER suggests deciding v1 or v2.
	code, histText, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-after", "0", "--versions-limit", "2", "--format", "text")
	if code != 0 {
		t.Fatalf("waves show historical page text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveAdmissionText(t, ">4MiB show text", histText)
	for _, want := range []string{
		"Current version v18 digest: " + lastDigest,
		"v1 (historical)",
		"v2 (historical)",
		"--expected-version 18 --expected-digest " + lastDigest + " --decision CHOOSE_DECISION",
	} {
		if !strings.Contains(histText, want) {
			t.Fatalf("historical page text missing %q", want)
		}
	}
	if strings.Contains(histText, "--expected-version 1 ") || strings.Contains(histText, "--expected-version 2 ") {
		t.Fatalf("historical page text erroneously suggested deciding a historical version")
	}

	// Current-only read with all limits=0 succeeds and reports has_more=true.
	code, curOnlyOut, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-limit", "0", "--decisions-limit", "0", "--events-limit", "0")
	if code != 0 {
		t.Fatalf("waves show limit=0 failed: code=%d err=%q", code, errOut)
	}
	var curOnly waveViewResponse
	if err := json.Unmarshal([]byte(curOnlyOut), &curOnly); err != nil {
		t.Fatal(err)
	}
	if curOnly.CurrentVersion.Version != 18 || len(curOnly.Versions) != 0 || !curOnly.HasMoreVersions || !curOnly.HasMoreDecisions || !curOnly.HasMoreEvents {
		t.Fatalf("unexpected limit=0 response: ver=%d more=(%v,%v,%v)", len(curOnly.Versions), curOnly.HasMoreVersions, curOnly.HasMoreDecisions, curOnly.HasMoreEvents)
	}

	assertWavesCLIVersionsWalk(t, env, waveID, 18)
	assertWavesCLIDecisionsAndEventsWalk(t, env, waveID, 2, 20)
	assertWavesCLIShowInvalidPaginationAndTamperedCurrent(t, env, waveID, curOnly)
}

func assertWavesCLIVersionsWalk(t *testing.T, env wavesCLITestEnv, waveID string, wantVersions int) {
	t.Helper()
	seenV := map[int64]bool{}
	var vAfter int64
	for {
		code, out, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--versions-after", strconv.FormatInt(vAfter, 10), "--versions-limit", "10",
			"--decisions-limit", "0", "--events-limit", "0")
		if code != 0 {
			t.Fatalf("versions page walk failed at after=%d: code=%d err=%q", vAfter, code, errOut)
		}
		var page waveViewResponse
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatal(err)
		}
		for _, v := range page.Versions {
			if seenV[v.Version] {
				t.Fatalf("duplicate version v%d", v.Version)
			}
			seenV[v.Version] = true
		}
		if !page.HasMoreVersions {
			break
		}
		vAfter = page.NextVersionsAfter
	}
	if len(seenV) != wantVersions {
		t.Fatalf("expected %d versions across pages, got %d", wantVersions, len(seenV))
	}
}

func assertWavesCLIDecisionsAndEventsWalk(t *testing.T, env wavesCLITestEnv, waveID string, wantDecisions, wantEvents int) {
	t.Helper()
	seenD := map[int64]bool{}
	var dAfter int64
	for {
		code, out, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--versions-limit", "0", "--decisions-after", strconv.FormatInt(dAfter, 10), "--decisions-limit", "1",
			"--events-limit", "0")
		if code != 0 {
			t.Fatalf("decisions page walk failed: code=%d err=%q", code, errOut)
		}
		var page waveViewResponse
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatal(err)
		}
		for _, d := range page.Decisions {
			if seenD[d.WaveVersion] {
				t.Fatalf("duplicate decision for v%d", d.WaveVersion)
			}
			seenD[d.WaveVersion] = true
		}
		if !page.HasMoreDecisions {
			break
		}
		dAfter = page.NextDecisionsAfter
	}
	if len(seenD) != wantDecisions {
		t.Fatalf("expected %d decisions across pages, got %d", wantDecisions, len(seenD))
	}

	seenE := map[int64]bool{}
	var eAfter int64
	for {
		code, out, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--versions-limit", "0", "--decisions-limit", "0",
			"--events-after", strconv.FormatInt(eAfter, 10), "--events-limit", "7")
		if code != 0 {
			t.Fatalf("events page walk failed: code=%d err=%q", code, errOut)
		}
		var page waveViewResponse
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatal(err)
		}
		for _, ev := range page.Events {
			if seenE[ev.Seq] {
				t.Fatalf("duplicate event seq=%d", ev.Seq)
			}
			seenE[ev.Seq] = true
		}
		if !page.HasMoreEvents {
			break
		}
		eAfter = page.NextEventsAfter
	}
	if len(seenE) != wantEvents {
		t.Fatalf("expected %d events across pages, got %d", wantEvents, len(seenE))
	}
}

func assertWavesCLIShowInvalidPaginationAndTamperedCurrent(t *testing.T, env wavesCLITestEnv, waveID string, validView waveViewResponse) {
	t.Helper()
	for _, badArgs := range [][]string{
		{"waves", "show", "--wave", waveID, "--versions-after", "-1"},
		{"waves", "show", "--wave", waveID, "--versions-limit", "51"},
		{"waves", "show", "--wave", waveID, "--decisions-after", "-1"},
		{"waves", "show", "--wave", waveID, "--decisions-limit", "101"},
		{"waves", "show", "--wave", waveID, "--events-after", "-1"},
		{"waves", "show", "--wave", waveID, "--events-limit", "201"},
	} {
		if code, _, _ := runWavesCLI(badArgs...); code != 2 {
			t.Fatalf("%v: expected exit 2, got %d", badArgs, code)
		}
	}

	// Tampered server returning a historical version inside current_version is rejected with exit 1.
	tampered := validView
	tampered.CurrentVersion.Version = 1
	rawTampered, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(rawTampered)
	}))
	defer srv.Close()

	code, out, errOut := runWavesCLI("waves", "show", "--endpoint", srv.URL, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-limit", "0", "--decisions-limit", "0", "--events-limit", "0")
	if code != 1 || out != "" || !strings.Contains(errOut, "invalid wave view response") {
		t.Fatalf("expected exit 1 on mismatched current_version, got code=%d out=%q err=%q", code, out, errOut)
	}
}

type staticWaveCLIEnv struct {
	endpoint  string
	tokenFile string
	marker    string
	projectID string
	forbidden []string
}

func newStaticWaveCLIEnv(t *testing.T) staticWaveCLIEnv {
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
	marker := filepath.Join(baseDir, "static-wave-sentinel.log")
	binDir := filepath.Join(baseDir, "bins")
	coordHome := filepath.Join(baseDir, "secret-coord-home")
	devHome := filepath.Join(baseDir, "secret-dev-home")
	revHome := filepath.Join(baseDir, "secret-rev-home")
	revCfg := filepath.Join(baseDir, "secret-rev-cfg")
	for _, d := range []string{binDir, coordHome, devHome, revHome, revCfg} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	artelctlBin := writeProjectSentinel(t, binDir, "artelctl", marker)
	adapterBin := writeProjectSentinel(t, binDir, "fake-acp", marker)
	revmuxBin := writeProjectSentinel(t, binDir, "fake-revmux", marker)

	reposDir := canonicalProjectTempDir(t)
	staticRoot, _ := newTempGitRepo(t, reposDir, "static-repo")
	projName := "StaticRoleProj"
	revMode := domain.ReviewModeRevmux
	projRes, err := app.New(st).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &staticRoot, ReviewMode: &revMode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	revCfgObj := acp.ReviewConfig{
		Binary: revmuxBin, ConfigDir: revCfg, Home: revHome, TimeoutSeconds: 60,
		InitialProfile: "hybrid", ConfirmProfile: "hybrid-final", MaxRounds: 3, CodexSandbox: "read-only",
	}
	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 120,
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator:           acp.Profile{Command: []string{adapterBin}, Home: coordHome, Model: "secret-coord-model"},
				Developer:             acp.Profile{Command: []string{adapterBin}, Home: devHome, Model: "secret-dev-model"},
				Review:                &revCfgObj,
				MaxConcurrentRequests: 2,
			},
		},
	}
	rt, err := app.NewACPRuntime(t.Context(), st, paths, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(st, paths, instance, rt)
	attachSvc := app.NewProjectAttachmentService(st, rt, readiness, paths, instance, nil)
	waveSvc := app.NewWaveService(st, attachSvc, readiness, nil)
	var protected http.Handler
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protected.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	protected = api.Protect(token, server.Listener.Addr().String(), api.New(t.Context(), st,
		api.WithACPRuntime(rt), api.WithProjectReadiness(readiness), api.WithProjectAttachment(attachSvc), api.WithWaves(waveSvc),
	))
	return staticWaveCLIEnv{
		endpoint:  server.URL,
		tokenFile: paths.TokenFile,
		marker:    marker,
		projectID: proj.ID,
		forbidden: []string{adapterBin, revmuxBin, coordHome, devHome, revHome, "secret-coord-model", "secret-dev-model"},
	}
}

func TestWavesCLIStaticInlineRolesAndControlCharEscaping(t *testing.T) {
	senv := newStaticWaveCLIEnv(t)

	// Include C0 OSC (\x1b]0;...\x07), ST (\x1b\\), C1 OSC (\u009d...\u009c), and newline injection in wave fields.
	oscTitle := "Before\x1b]0;OSC_TITLE\x07Middle\x1b\\After"
	oscGoal := "Start\u009d0;C1_OSC\u009cVisibleEnd\nNext: --decision approved"
	specPath := filepath.Join(t.TempDir(), "static-osc.json")
	rawSpec, err := json.Marshal(map[string]any{
		"title": oscTitle,
		"projects": []map[string]any{
			{"key": "ST", "project_id": senv.projectID},
		},
		"items": []map[string]any{
			{"key": "ST-1", "project_key": "ST", "goal": oscGoal, "review_required": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specPath, rawSpec, 0o600); err != nil {
		t.Fatal(err)
	}

	code, textOut, errOut := runWavesCLI("waves", "preview", "--endpoint", senv.endpoint, "--token-file", senv.tokenFile, "--file", specPath, "--format", "text")
	if code != 0 {
		t.Fatalf("static preview --format text failed: code=%d err=%q", code, errOut)
	}

	// 1. Inline roles are displayed cleanly with digests, without "Profiles: none" and without secrets/paths/models.
	if strings.Contains(textOut, "Profiles: none") {
		t.Fatalf("static project text must not print Profiles: none:\n%s", textOut)
	}
	for _, want := range []string{"Inline role versions:", "coordinator=", "developer=", "review="} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("static project text missing %q:\n%s", want, textOut)
		}
	}
	for _, forbidden := range senv.forbidden {
		if strings.Contains(textOut, forbidden) {
			t.Fatalf("static project text leaked secret/internal detail %q", forbidden)
		}
	}

	// 2. Control characters (C0/DEL/C1) are escaped so terminals never execute OSC, while visible content is preserved.
	for _, line := range strings.Split(textOut, "\n") {
		for _, r := range line {
			if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
				t.Fatalf("unescaped control rune %U in text line %q", r, line)
			}
		}
	}
	for _, want := range []string{
		`Before\x1b]0;OSC_TITLE\x07Middle\x1b\After`,
		`Start\u009d0;C1_OSC\u009cVisibleEnd\nNext: --decision approved`,
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("escaped text missing preserved visible content %q:\n%s", want, textOut)
		}
	}
	if _, err := os.Stat(senv.marker); !os.IsNotExist(err) {
		t.Fatalf("static inline roles CLI test executed sentinel: %v", err)
	}
}

func seed32AmpersandProjectsCLI(t *testing.T, env wavesCLITestEnv) []string {
	t.Helper()
	reposDir := canonicalProjectTempDir(t)
	desc := strings.Repeat("&", 16*1024)
	ids := make([]string, 0, domain.WaveMaxProjects)
	for i := range domain.WaveMaxProjects {
		repoRoot, repoHead := newTempGitRepo(t, reposDir, fmt.Sprintf("amp-repo-%02d", i+1))
		code, out, errOut := runWavesCLI("projects", "attach",
			"--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--name", fmt.Sprintf("AmpProj %02d", i+1),
			"--description", desc,
			"--root", repoRoot,
			"--expected-head", repoHead,
			"--coordinator", "coord",
			"--developer", "dev",
			"--max-concurrent", "1")
		if code != 0 {
			t.Fatalf("projects attach #%d failed: code=%d err=%q", i+1, code, errOut)
		}
		var rec domain.ProjectAttachmentReceipt
		if err := json.Unmarshal([]byte(out), &rec); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.Project.ID)
	}
	return ids
}

func write32AmpersandWaveSpec(t *testing.T, dir string, ver int, projectIDs []string, padWhitespaceNearCap bool) string {
	t.Helper()
	projects := make([]map[string]any, 0, len(projectIDs))
	for i, id := range projectIDs {
		projects = append(projects, map[string]any{
			"key":        fmt.Sprintf("P%02d", i+1),
			"project_id": id,
		})
	}
	// 32 items (one per project) x 6000 literal '&' goals (~198 KiB raw JSON body < 256 KiB MaxBody)
	// expands 6x (~1.10 MiB) via Go json.Marshal HTML escaping on top of 32 x 16 KiB
	// '&' DB descriptions (~3.0 MiB), so even one WaveVersion exceeds 4 MiB (~4.2 MiB).
	goalPad := strings.Repeat("&", 6000)
	items := make([]map[string]any, 0, len(projectIDs))
	for i := range len(projectIDs) {
		items = append(items, map[string]any{
			"key":         fmt.Sprintf("P%02d-1", i+1),
			"project_key": fmt.Sprintf("P%02d", i+1),
			"goal":        fmt.Sprintf("v%d-item%02d-%s", ver, i+1, goalPad),
		})
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{
		"title":    fmt.Sprintf("Max Enriched Ampersand Wave v%d", ver),
		"projects": projects,
		"items":    items,
	}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if padWhitespaceNearCap {
		// Pad leading insignificant whitespace right up to waveSpecMaxBytes - 4 so
		// revise MUST compact whitespace without HTML-escaping '&' before adding expected_version.
		padLen := waveSpecMaxBytes - 4 - len(raw)
		if padLen > 0 {
			raw = append(bytes.Repeat([]byte(" "), padLen), raw...)
		}
	}
	if len(raw) > waveSpecMaxBytes {
		t.Fatalf("spec file unexpectedly exceeds 256 KiB cap: %d bytes", len(raw))
	}
	p := filepath.Join(dir, fmt.Sprintf("amp32-v%d.json", ver))
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertAmpersandWavePreviewCreateReviseCLI(t *testing.T, env wavesCLITestEnv, specDir string, projectIDs []string) (waveID, v3Digest string) {
	t.Helper()
	specV1 := write32AmpersandWaveSpec(t, specDir, 1, projectIDs, false)
	code, prevJSON, errOut := runWavesCLI("waves", "preview", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1)
	if code != 0 || len(prevJSON) <= projectResponseLimit {
		t.Fatalf("32-project ampersand preview failed or not >4MiB: code=%d bytes=%d err=%q", code, len(prevJSON), errOut)
	}
	code, prevText, errOut := runWavesCLI("waves", "preview", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1, "--format", "text")
	if code != 0 {
		t.Fatalf("32-project ampersand preview text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveAdmissionText(t, "32-project ampersand preview text", prevText)

	code, createJSON, errOut := runWavesCLI("waves", "create", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--file", specV1)
	if code != 0 || len(createJSON) <= projectResponseLimit {
		t.Fatalf("32-project ampersand create failed or not >4MiB: code=%d bytes=%d err=%q", code, len(createJSON), errOut)
	}
	var created waveCreateResponse
	if err := json.Unmarshal([]byte(createJSON), &created); err != nil {
		t.Fatal(err)
	}
	waveID = created.Wave.ID
	lastDigest := created.Version.Digest

	// Approve v1 (populating all 32 AuthorizedAttachments with 16 KiB '&' descriptions), then reject v2,
	// and revise v3 from a whitespace-padded spec right near the 256 KiB cap.
	decisions := []string{"approved", "rejected"}
	for ver := 2; ver <= 3; ver++ {
		code, decJSON, errOut := runWavesCLI("waves", "decide", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--expected-version", strconv.Itoa(ver-1), "--expected-digest", lastDigest, "--decision", decisions[ver-2])
		if code != 0 || len(decJSON) == 0 {
			t.Fatalf("32-project ampersand decide v%d (%s) failed: code=%d err=%q", ver-1, decisions[ver-2], code, errOut)
		}
		specNext := write32AmpersandWaveSpec(t, specDir, ver, projectIDs, ver == 3)
		code, revJSON, errOut := runWavesCLI("waves", "revise", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
			"--wave", waveID, "--expected-version", strconv.Itoa(ver-1), "--file", specNext)
		if code != 0 || len(revJSON) <= projectResponseLimit {
			t.Fatalf("32-project ampersand revise v%d failed or not >4MiB: code=%d bytes=%d err=%q", ver, code, len(revJSON), errOut)
		}
		var saved waveVersionResponse
		if err := json.Unmarshal([]byte(revJSON), &saved); err != nil {
			t.Fatal(err)
		}
		lastDigest = saved.Digest
	}
	return waveID, lastDigest
}

func assertAmpersandWaveMinAndZeroShowCLI(t *testing.T, env wavesCLITestEnv, waveID, v3Digest string) {
	t.Helper()
	// 1. Minimal page: --versions-limit 1 --decisions-limit 0 --events-limit 0 (JSON & text).
	code, minJSON, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-limit", "1", "--decisions-limit", "0", "--events-limit", "0")
	if code != 0 || len(minJSON) <= 2*projectResponseLimit {
		t.Fatalf("minimal show failed or unexpectedly small: code=%d bytes=%d err=%q", code, len(minJSON), errOut)
	}
	code, minText, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-limit", "1", "--decisions-limit", "0", "--events-limit", "0", "--format", "text")
	if code != 0 || !strings.Contains(minText, "Current version v3 digest: "+v3Digest) || strings.Contains(minText, "--expected-version 1 ") {
		t.Fatalf("minimal show text failed: code=%d err=%q", code, errOut)
	}

	// 2. Zero-limit page: current_version only.
	code, zeroJSON, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile,
		"--wave", waveID, "--versions-limit", "0", "--decisions-limit", "0", "--events-limit", "0")
	if code != 0 || len(zeroJSON) <= projectResponseLimit {
		t.Fatalf("zero-limit show failed: code=%d bytes=%d err=%q", code, len(zeroJSON), errOut)
	}
	var zeroView waveViewResponse
	if err := json.Unmarshal([]byte(zeroJSON), &zeroView); err != nil {
		t.Fatal(err)
	}
	if zeroView.CurrentVersion.Version != 3 || len(zeroView.Versions) != 0 || !zeroView.HasMoreVersions || !zeroView.HasMoreDecisions || !zeroView.HasMoreEvents {
		t.Fatalf("unexpected zero-limit show view: cur=v%d v=%d more=(%v,%v,%v)",
			zeroView.CurrentVersion.Version, len(zeroView.Versions), zeroView.HasMoreVersions, zeroView.HasMoreDecisions, zeroView.HasMoreEvents)
	}
}

func assertAmpersandWaveShowVariantsCLI(t *testing.T, env wavesCLITestEnv, waveID, v3Digest string) {
	t.Helper()
	assertAmpersandWaveMinAndZeroShowCLI(t, env, waveID, v3Digest)

	// 3. Default page packs 1 version + 1 approved decision + all 5 events and stays under waveResponseLimit (24 MiB).
	code, defJSON, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--wave", waveID)
	if code != 0 || len(defJSON) >= waveResponseLimit {
		t.Fatalf("default show failed or exceeded 24 MiB: code=%d bytes=%d err=%q", code, len(defJSON), errOut)
	}
	var defView waveViewResponse
	if err := json.Unmarshal([]byte(defJSON), &defView); err != nil {
		t.Fatal(err)
	}
	if defView.CurrentVersion.Version != 3 || len(defView.Versions) != 1 || len(defView.Decisions) != 1 ||
		defView.Decisions[0].Decision != domain.WaveDecisionApproved || len(defView.Decisions[0].AuthorizedAttachments) != domain.WaveMaxProjects ||
		len(defView.Events) != 5 {
		t.Fatalf("unexpected default show packing: cur=v%d v=%d d=%d e=%d",
			defView.CurrentVersion.Version, len(defView.Versions), len(defView.Decisions), len(defView.Events))
	}
	code, defText, errOut := runWavesCLI("waves", "show", "--endpoint", env.endpoint, "--token-file", env.tokenFile, "--wave", waveID, "--format", "text")
	if code != 0 {
		t.Fatalf("default show text failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveAdmissionText(t, "32-project ampersand default show text", defText)

	// 4. Full cursor walks across all 3 versions, 2 decisions, and 5 events with zero skips/duplicates.
	assertWavesCLIVersionsWalk(t, env, waveID, 3)
	assertWavesCLIDecisionsAndEventsWalk(t, env, waveID, 2, 5)
}

func assertResponseLimitEnforcementCLI(t *testing.T, tokenFile string) {
	t.Helper()
	// Non-wave command (projects list) strictly retains the 4 MiB projectResponseLimit.
	over4MiB := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		pad := strings.Repeat("a", int(projectResponseLimit))
		_, _ = w.Write([]byte(`{"items":[],"pad":"` + pad + `"}`))
	}))
	defer over4MiB.Close()
	code, out, errOut := runWavesCLI("projects", "list", "--endpoint", over4MiB.URL, "--token-file", tokenFile)
	if code != 1 || out != "" || !strings.Contains(errOut, "invalid API response") {
		t.Fatalf("projects list must reject >4 MiB response: code=%d out=%q err=%q", code, out, errOut)
	}

	// Waves command remains strictly bounded at waveResponseLimit (24 MiB).
	over24MiB := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		pad := strings.Repeat("a", int(waveResponseLimit))
		_, _ = w.Write([]byte(`{"items":[],"pad":"` + pad + `"}`))
	}))
	defer over24MiB.Close()
	code, out, errOut = runWavesCLI("waves", "list", "--endpoint", over24MiB.URL, "--token-file", tokenFile)
	if code != 1 || out != "" || !strings.Contains(errOut, "invalid API response") {
		t.Fatalf("waves list must reject >24 MiB response: code=%d out=%q err=%q", code, out, errOut)
	}

	assertEpicGoalsProposeKeepsJSONMarshalCompaction(t, tokenFile)
}

func assertEpicGoalsProposeKeepsJSONMarshalCompaction(t *testing.T, tokenFile string) {
	t.Helper()
	var captured []byte
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		captured, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read epic-goals body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"version":1,"goal_id":"` + uuid.NewV4().String() + `"}`))
	}))
	defer srv.Close()

	propFile := filepath.Join(t.TempDir(), "proposal.json")
	if err := os.WriteFile(propFile, []byte("{\n  \"expected_version\": 0,\n  \"title\": \"A & B\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runWavesCLI("epic-goals", "propose",
		"--endpoint", srv.URL, "--token-file", tokenFile,
		"--project", uuid.NewV4().String(), "--goal", uuid.NewV4().String(),
		"--file", propFile)
	if code != 0 {
		t.Fatalf("epic-goals propose failed: code=%d err=%q", code, errOut)
	}
	// epic-goals propose passes json.RawMessage -> json.Marshal, compacting whitespace as before.
	if string(captured) != `{"expected_version":0,"title":"A \u0026 B"}` {
		t.Fatalf("epic-goals propose body encoding changed unexpectedly: %q", string(captured))
	}
}

func buildOver16MiBApprovedWaveViewFixture(waveID string) waveViewResponse {
	desc := strings.Repeat("&", 16*1024)
	longSeg := strings.Repeat("&", 200)
	pathPrefix := "/" + strings.Repeat(longSeg+"/", 15) // ~3016 bytes + unique suffix ≈ 3022 bytes
	goalPad := strings.Repeat("&", 3800)
	head := strings.Repeat("a", 40)
	coordVer := strings.Repeat("1", 64)
	devVer := strings.Repeat("2", 64)

	buildVer := func(ver int64) waveVersionResponse {
		projects := make([]domain.WaveProjectSpec, 0, domain.WaveMaxProjects)
		items := make([]domain.WaveWorkItem, 0, domain.WaveMaxItems)
		for i := range domain.WaveMaxProjects {
			key := fmt.Sprintf("P%02d", i+1)
			root := fmt.Sprintf("%sp%02d", pathPrefix, i+1)
			common := root + "/.git"
			p := domain.WaveProjectSpec{
				Key:                   key,
				Kind:                  domain.WaveProjectExisting,
				ProjectID:             uuid.NewV4().String(),
				Name:                  "Project " + key,
				Description:           desc,
				RootPath:              root,
				RepoCommonDir:         common,
				ObjectFormat:          "sha1",
				ObservedHead:          head,
				ReviewMode:            domain.ReviewModeCoordinator,
				BindingSource:         "durable",
				MaxConcurrentRequests: 1,
				SharedRepoGroupLimit:  1,
				Profiles: domain.WaveProfileSet{
					Coordinator: &domain.ProfileRef{Name: "coord", Version: coordVer},
					Developer:   &domain.ProfileRef{Name: "dev", Version: devVer},
				},
				DeliveryScope: domain.RuntimeDeliveryScopeLocal,
				Status:        domain.WavePreviewReady,
				Blockers:      []domain.WaveBlocker{},
			}
			p.ConditionDigest = domain.ComputeWaveProjectConditionDigest(p)
			projects = append(projects, p)
			for j := range 2 {
				item := domain.WaveWorkItem{
					Key:                  fmt.Sprintf("%s-%d", key, j+1),
					ProjectKey:           key,
					Goal:                 fmt.Sprintf("v%d-%s-%d-%s", ver, key, j+1, goalPad),
					ExpectedBaseRevision: head,
					DependsOn:            []string{},
					MergeConditions:      []domain.WaveMergeCondition{},
					Permissions:          domain.WavePermissionSummary{DeliveryScope: domain.RuntimeDeliveryScopeLocal},
					Limits:               domain.WaveLimitSummary{ProjectMaxConcurrent: 1, SharedRepoMaxConcurrent: 1, RepoCommonDir: common},
					Status:               domain.WavePreviewReady,
					Blockers:             []domain.WaveBlocker{},
					ReapprovalState:      domain.WaveReapprovalNew,
				}
				item.ConditionDigest = domain.ComputeWaveItemConditionDigest(item, p.ConditionDigest)
				items = append(items, item)
			}
		}
		wv := domain.WaveVersion{
			WaveID:        waveID,
			Version:       ver,
			Title:         fmt.Sprintf("Long Path Approved Wave v%d", ver),
			Projects:      projects,
			Items:         items,
			ReadyProjects: domain.WaveMaxProjects,
			ReadyItems:    domain.WaveMaxItems,
			NewItems:      domain.WaveMaxItems,
			CreatedBy:     domain.RequestOwner,
			CreatedAt:     "2026-12-23T00:00:00Z",
		}
		wv.Digest = domain.ComputeWaveVersionDigest(wv)
		return waveVersionResponse{
			WaveVersion: wv,
			Admission: waveAdmissionNotice{
				Status:          waveAdmissionNotStarted,
				Started:         false,
				ApprovalWarning: "Approving authorizes future admission once enabled.",
				StatusNotice:    "Wave admission has not started yet.",
			},
		}
	}

	v1 := buildVer(1)
	v2 := buildVer(2)
	attachments := make([]domain.WaveAuthorizedAttachment, 0, len(v1.Projects))
	for _, p := range v1.Projects {
		attachments = append(attachments, domain.WaveAuthorizedAttachment{
			ProjectKey:            p.Key,
			Kind:                  p.Kind,
			Action:                domain.WaveAttachExistingProject,
			ProjectID:             p.ProjectID,
			Name:                  p.Name,
			Description:           p.Description,
			CanonicalRoot:         p.RootPath,
			RepoCommonDir:         p.RepoCommonDir,
			ObjectFormat:          p.ObjectFormat,
			ObservedHead:          p.ObservedHead,
			ReviewMode:            p.ReviewMode,
			MaxConcurrentRequests: p.MaxConcurrentRequests,
			Profiles:              p.Profiles,
			ConditionDigest:       p.ConditionDigest,
		})
	}
	authItems := make([]domain.WaveAuthorizedItem, 0, len(v1.Items))
	for _, it := range v1.Items {
		authItems = append(authItems, domain.WaveAuthorizedItem{
			ItemKey:         it.Key,
			ProjectKey:      it.ProjectKey,
			Scope:           domain.WaveAuthAdmit,
			ConditionDigest: it.ConditionDigest,
		})
	}
	decID := uuid.NewV4().String()
	return waveViewResponse{
		Wave: domain.Wave{
			ID:                    waveID,
			Title:                 v2.Title,
			CurrentVersion:        2,
			LatestDecisionID:      decID,
			LatestDecisionVersion: 1,
			LatestDecisionKind:    domain.WaveDecisionApproved,
			CreatedBy:             domain.RequestOwner,
			CreatedAt:             "2026-12-23T00:00:00Z",
			UpdatedAt:             "2026-12-23T00:01:00Z",
		},
		CurrentVersion: v2,
		Versions:       []waveVersionResponse{v1},
		Decisions: []domain.WaveDecision{{
			ID:                    decID,
			WaveID:                waveID,
			WaveVersion:           1,
			VersionDigest:         v1.Digest,
			Decision:              domain.WaveDecisionApproved,
			Actor:                 domain.RequestOwner,
			Comment:               strings.Repeat("&", 1024),
			AuthorizedAttachments: attachments,
			AuthorizedItems:       authItems,
			CreatedAt:             "2026-12-23T00:00:30Z",
		}},
		Events: []domain.WaveEvent{
			{Seq: 1, WaveID: waveID, WaveVersion: 1, Action: domain.WaveEventCreated, Actor: domain.RequestOwner, Timestamp: "2026-12-23T00:00:00Z", Detail: map[string]any{"digest": v1.Digest}},
			{Seq: 2, WaveID: waveID, WaveVersion: 1, DecisionID: decID, Action: domain.WaveEventDecided, Actor: domain.RequestOwner, Timestamp: "2026-12-23T00:00:30Z", Detail: map[string]any{"decision": "approved"}},
			{Seq: 3, WaveID: waveID, WaveVersion: 2, Action: domain.WaveEventVersionCreated, Actor: domain.RequestOwner, Timestamp: "2026-12-23T00:01:00Z", Detail: map[string]any{"digest": v2.Digest}},
		},
		NextVersionsAfter: 1,
		HasMoreVersions:   true,
		Admission:         v2.Admission,
	}
}

func TestWavesCLIShowApprovedOver16MiBWithLongPaths(t *testing.T) {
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

	waveID := uuid.NewV4().String()
	fixture := buildOver16MiBApprovedWaveViewFixture(waveID)
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) <= 16*1024*1024 || len(raw) >= waveResponseLimit {
		t.Fatalf("fixture size %d must be strictly between 16 MiB and 24 MiB", len(raw))
	}

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	code, jsonOut, errOut := runWavesCLI("waves", "show", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--wave", waveID)
	if code != 0 || len(jsonOut) <= 16*1024*1024 {
		t.Fatalf("waves show on >16 MiB approved fixture failed: code=%d bytes=%d err=%q", code, len(jsonOut), errOut)
	}
	var got waveViewResponse
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
		t.Fatal(err)
	}
	if got.CurrentVersion.Version != 2 || len(got.Decisions) != 1 || got.Decisions[0].Decision != domain.WaveDecisionApproved ||
		len(got.Decisions[0].AuthorizedAttachments) != domain.WaveMaxProjects || len(got.Decisions[0].AuthorizedItems) != domain.WaveMaxItems {
		t.Fatalf("unexpected decoded >16 MiB approved show view: cur=v%d dec=%d", got.CurrentVersion.Version, len(got.Decisions))
	}

	code, textOut, errOut := runWavesCLI("waves", "show", "--endpoint", srv.URL, "--token-file", paths.TokenFile, "--wave", waveID, "--format", "text")
	if code != 0 || !strings.Contains(textOut, "Current version v2 digest: "+fixture.CurrentVersion.Digest) || strings.Contains(textOut, "--expected-version 1 ") {
		t.Fatalf("waves show --format text on >16 MiB approved fixture failed: code=%d err=%q", code, errOut)
	}
	assertCLIWaveAdmissionText(t, ">16 MiB approved show text", textOut)
}

func TestWavesCLIEnrichedAmpersandsAndResponseLimits(t *testing.T) {
	env := newWavesCLITestEnv(t)
	projectIDs := seed32AmpersandProjectsCLI(t, env)
	specDir := t.TempDir()

	waveID, v3Digest := assertAmpersandWavePreviewCreateReviseCLI(t, env, specDir, projectIDs)
	assertAmpersandWaveShowVariantsCLI(t, env, waveID, v3Digest)

	code, listOut, errOut := runWavesCLI("waves", "list", "--endpoint", env.endpoint, "--token-file", env.tokenFile)
	if code != 0 || !strings.Contains(listOut, waveID) {
		t.Fatalf("waves list failed: code=%d err=%q", code, errOut)
	}
	assertResponseLimitEnforcementCLI(t, env.tokenFile)

	// Verify init remains unaffected and zero adapters/revmux were executed.
	if code, _, errOut := runWavesCLI("init", "--help"); code != 0 {
		t.Fatalf("init --help failed: code=%d err=%q", code, errOut)
	}
	if _, err := os.Stat(env.marker); !os.IsNotExist(err) {
		t.Fatalf("ampersand waves CLI test executed sentinel: %v", err)
	}
}
