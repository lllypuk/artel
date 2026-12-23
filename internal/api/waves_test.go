package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

func setupWavesAPIFixture(t *testing.T) (h http.Handler, instance, marker string) {
	t.Helper()
	s, _, inst, mark, cat := setupAttachAPIFixture(t, true)
	paths := local.Paths{DataDir: s.DataDir()}
	rt, err := app.NewACPRuntime(t.Context(), s, paths, inst, true, cat, nil)
	if err != nil {
		t.Fatal(err)
	}
	readiness := app.NewProjectReadinessWithRuntime(s, paths, inst, rt)
	attachSvc := app.NewProjectAttachmentService(s, rt, readiness, paths, inst, nil)
	waveSvc := app.NewWaveService(s, attachSvc, readiness, nil)
	h = New(t.Context(), s, WithACPRuntime(rt), WithProjectReadiness(readiness), WithProjectAttachment(attachSvc), WithWaves(waveSvc))
	return h, inst, mark
}

func assertWaveAdmissionNotice(t *testing.T, label string, notice waveAdmissionNoticeDTO) {
	t.Helper()
	if notice.Status != waveAdmissionNotStarted || notice.Started {
		t.Fatalf("%s: unexpected admission status=%q started=%v", label, notice.Status, notice.Started)
	}
	if !strings.Contains(strings.ToLower(notice.ApprovalWarning), "future admission") {
		t.Fatalf("%s: approval_warning must warn about future admission: %q", label, notice.ApprovalWarning)
	}
	if !strings.Contains(strings.ToLower(notice.StatusNotice), "not started") {
		t.Fatalf("%s: status_notice must state admission has not started: %q", label, notice.StatusNotice)
	}
}

func assertDecideWaveOpenAPIContract(t *testing.T) {
	t.Helper()
	doc := contract(t)
	for _, check := range []struct {
		schema string
		fields []string
	}{
		{"DecideWaveRequest", []string{"expected_version", "expected_digest", "decision"}},
		{"WaveAdmissionNotice", []string{"status", "started", "approval_warning", "status_notice"}},
		{"WaveVersion", []string{"admission"}},
		{"WaveView", []string{"admission"}},
	} {
		schemaRef := doc.Components.Schemas[check.schema]
		if schemaRef == nil || schemaRef.Value == nil {
			t.Fatalf("missing OpenAPI schema %s", check.schema)
		}
		for _, field := range check.fields {
			if !slices.Contains(schemaRef.Value.Required, field) {
				t.Fatalf("%s.required missing %q: %v", check.schema, field, schemaRef.Value.Required)
			}
		}
	}
	decidePath := doc.Paths.Find("/v1/waves/{id}/decisions")
	if decidePath == nil || decidePath.Post == nil || !strings.Contains(strings.ToLower(decidePath.Post.Description), "future admission") {
		t.Fatalf("POST /v1/waves/{id}/decisions description must document approved future admission consequences")
	}
}

func assertWaveDecideDigestGuards(t *testing.T, h http.Handler, waveID, validDigest string) {
	t.Helper()
	path := "/v1/waves/" + waveID + "/decisions"

	// Missing, empty, null, and malformed expected_digest are rejected with 400.
	for _, body := range []string{
		`{"expected_version":1,"decision":"approved"}`,
		`{"expected_version":1,"expected_digest":"","decision":"approved"}`,
		`{"expected_version":1,"expected_digest":null,"decision":"approved"}`,
		`{"expected_version":1,"expected_digest":"not-a-hex-digest","decision":"approved"}`,
	} {
		request(t, h, "POST", path, body, uuid.NewV4().String(), 400)
	}

	// Foreign 64-hex digest is rejected with 409 conflict and current_version.
	foreignDigest := strings.Repeat("0", 64)
	if foreignDigest == validDigest {
		foreignDigest = strings.Repeat("f", 64)
	}
	foreignBody := `{"expected_version":1,"expected_digest":` + jsonQuote(t, foreignDigest) + `,"decision":"approved"}`
	errRaw := request(t, h, "POST", path, foreignBody, uuid.NewV4().String(), 409)
	var conflictErr domain.Error
	if err := json.Unmarshal(errRaw, &conflictErr); err != nil {
		t.Fatal(err)
	}
	if conflictErr.Code != "conflict" || !conflictErr.HasCurrentVersion || conflictErr.CurrentVersion != 1 {
		t.Fatalf("foreign digest returned unexpected error: %+v", conflictErr)
	}

	// None of the rejected attempts recorded a decision, and pre-decision GET shows admission notice.
	viewRaw := request(t, h, "GET", "/v1/waves/"+waveID, "", "", 200)
	var view waveViewDTO
	if err := json.Unmarshal(viewRaw, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Decisions) != 0 {
		t.Fatalf("expected 0 recorded decisions after invalid/foreign digest rejections, got %d", len(view.Decisions))
	}
	assertWaveAdmissionNotice(t, "get before decision", view.Admission)
	if len(view.Versions) != 1 {
		t.Fatalf("expected 1 version in pre-decision GET, got %d", len(view.Versions))
	}
	assertWaveAdmissionNotice(t, "get.versions[0] before decision", view.Versions[0].Admission)
}

func assertConcurrentWaveDecideSingleWinner(t *testing.T, h http.Handler, waveID string, version int64, digest string) {
	t.Helper()
	path := "/v1/waves/" + waveID + "/decisions"
	body, err := json.Marshal(map[string]any{
		"expected_version": version,
		"expected_digest":  digest,
		"decision":         "approved",
		"comment":          "concurrent approval race",
	})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	codes := make([]int, 2)
	bodies := make([]string, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(string(body)))
			r.Header.Set("Idempotency-Key", uuid.NewV4().String())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			codes[idx] = rec.Code
			bodies[idx] = rec.Body.String()
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount, conflictCount := 0, 0
	for i, code := range codes {
		switch code {
		case http.StatusCreated:
			createdCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("concurrent decide[%d] unexpected status=%d body=%s", i, code, bodies[i])
		}
	}
	if createdCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly one 201 and one 409 from concurrent approvals, got codes=%v bodies=%v", codes, bodies)
	}
}

func assertWavesOwnerOnlyAuth(t *testing.T, h http.Handler, instance, waveID, specV1, specV2, decideBody string) {
	t.Helper()
	ownerAuth := uuid.NewV4().String()
	const host = "127.0.0.1:12345"
	protected := Protect(ownerAuth, host, h)
	reqID := uuid.NewV4().String()

	routes := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/waves/preview", specV1},
		{http.MethodGet, "/v1/waves", ""},
		{http.MethodPost, "/v1/waves", specV1},
		{http.MethodGet, "/v1/waves/" + waveID, ""},
		{http.MethodPost, "/v1/waves/" + waveID + "/versions", specV2},
		{http.MethodPost, "/v1/waves/" + waveID + "/decisions", decideBody},
	}

	type authCase struct {
		label, authHeader, participant string
	}
	coordGrant := app.NewRequestCredential(ownerAuth, instance, reqID, domain.Coordinator)
	devGrant := app.NewRequestCredential(ownerAuth, instance, reqID, uuid.NewV4().String())
	cases := []authCase{
		{label: "missing-auth"},
		{label: "wrong-bearer", authHeader: "Bearer " + uuid.NewV4().String()},
		{label: "coordinator-grant", authHeader: "Bearer " + coordGrant.Token, participant: coordGrant.Participant},
		{label: "developer-grant", authHeader: "Bearer " + devGrant.Token, participant: devGrant.Participant},
	}

	for _, ac := range cases {
		for _, tc := range routes {
			r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
			r.Host = host
			if ac.authHeader != "" {
				r.Header.Set("Authorization", ac.authHeader)
			}
			if ac.participant != "" {
				r.Header.Set("X-Artel-Participant", ac.participant)
			}
			if tc.method == http.MethodPost && tc.path != "/v1/waves/preview" {
				r.Header.Set("Idempotency-Key", uuid.NewV4().String())
			}
			rec := httptest.NewRecorder()
			protected.ServeHTTP(rec, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s accepted %s: status=%d body=%s", tc.method, tc.path, ac.label, rec.Code, rec.Body.String())
			}
		}
	}

	// Owner bearer token succeeds through Protect.
	ownerReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/waves", http.NoBody)
	ownerReq.Host = host
	ownerReq.Header.Set("Authorization", "Bearer "+ownerAuth)
	ownerRec := httptest.NewRecorder()
	protected.ServeHTTP(ownerRec, ownerReq)
	if ownerRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/waves rejected valid owner token: status=%d body=%s", ownerRec.Code, ownerRec.Body.String())
	}
}

func assertWaveInjectionAndSpoofGuards(t *testing.T, h http.Handler, ffsRoot string) {
	t.Helper()
	// Empty list validates against OpenAPI with an empty JSON array.
	emptyList := request(t, h, "GET", "/v1/waves", "", "", 200)
	if strings.TrimSpace(string(emptyList)) != `{"items":[]}` {
		t.Fatalf("unexpected empty GET /v1/waves payload: %s", emptyList)
	}

	// Reject untrusted injected fields (command/permissions) strictly.
	injectedPayload := `{"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + jsonQuote(t, ffsRoot) + `,"coordinator":{"name":"coord","command":["/bin/sh"]},"developer":{"name":"dev"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"do work"}]}`
	request(t, h, "POST", "/v1/waves/preview", injectedPayload, "", 400)

	injectedPermPayload := `{"title":"Bad","projects":[{"key":"FFS","name":"FFS","root_path":` + jsonQuote(t, ffsRoot) + `,"coordinator":{"name":"coord"},"developer":{"name":"dev"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"do work","permissions":{"allows_merge":true}}]}`
	request(t, h, "POST", "/v1/waves/preview", injectedPermPayload, "", 400)

	// Tampered profile version is flagged as blocked in preview without running any process.
	spoofedProfilePayload := `{"title":"Spoof","projects":[{"key":"FFS","name":"FFS","root_path":` + jsonQuote(t, ffsRoot) + `,"review_mode":"coordinator","coordinator":{"name":"coord","version":"` + strings.Repeat("0", 64) + `"},"developer":{"name":"dev"}}],"items":[{"key":"FFS-1","project_key":"FFS","goal":"do work"}]}`
	spoofRaw := request(t, h, "POST", "/v1/waves/preview", spoofedProfilePayload, "", 200)
	var spoofPrev domain.WaveVersion
	if err := json.Unmarshal(spoofRaw, &spoofPrev); err != nil {
		t.Fatal(err)
	}
	if spoofPrev.BlockedProjects != 1 || spoofPrev.ReadyItems != 0 {
		t.Fatalf("spoofed profile version was not blocked: %+v", spoofPrev)
	}
}

func assertWaveCreateAndApproveV1(t *testing.T, h http.Handler, specV1, previewDigest string) (waveCreateReceiptDTO, string) {
	t.Helper()
	request(t, h, "POST", "/v1/waves", specV1, "", 400)
	createKey := uuid.NewV4().String()
	createBody := request(t, h, "POST", "/v1/waves", specV1, createKey, 201)
	replayBody := request(t, h, "POST", "/v1/waves", specV1, createKey, 201)
	if string(createBody) != string(replayBody) {
		t.Fatal("create replay did not return exact receipt")
	}
	request(t, h, "POST", "/v1/waves", strings.Replace(specV1, "API Wave 1", "API Wave Tampered", 1), createKey, 409)
	var created waveCreateReceiptDTO
	if err := json.Unmarshal(createBody, &created); err != nil {
		t.Fatal(err)
	}
	if created.Version.Digest != previewDigest {
		t.Fatalf("create version digest=%s want preview digest=%s", created.Version.Digest, previewDigest)
	}
	assertWaveAdmissionNotice(t, "create", created.Version.Admission)
	listBody := request(t, h, "GET", "/v1/waves", "", "", 200)
	if !strings.Contains(string(listBody), created.Wave.ID) {
		t.Fatalf("GET /v1/waves did not include created wave: %s", listBody)
	}
	showBody := request(t, h, "GET", "/v1/waves/"+created.Wave.ID, "", "", 200)
	if !strings.Contains(string(showBody), created.Version.Digest) {
		t.Fatalf("GET /v1/waves/{id} missing version digest: %s", showBody)
	}

	assertWaveDecideDigestGuards(t, h, created.Wave.ID, created.Version.Digest)
	decideKey := uuid.NewV4().String()
	decideBody := `{"expected_version":1,"expected_digest":` + jsonQuote(t, created.Version.Digest) + `,"decision":"approved","comment":"single approval"}`
	decBody := request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", decideBody, decideKey, 201)
	decReplay := request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", decideBody, decideKey, 201)
	if string(decBody) != string(decReplay) {
		t.Fatal("decide replay did not return exact receipt")
	}
	tamperedDecide := `{"expected_version":1,"expected_digest":` + jsonQuote(t, created.Version.Digest) + `,"decision":"rejected","comment":"tampered replay"}`
	request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", tamperedDecide, decideKey, 409)
	request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", decideBody, uuid.NewV4().String(), 409)
	return created, decideBody
}

func assertWaveReviseAndConcurrentApproveV2(t *testing.T, h http.Handler, waveID, specV2, staleDecideBody string) {
	t.Helper()
	reviseKey := uuid.NewV4().String()
	v2Body := request(t, h, "POST", "/v1/waves/"+waveID+"/versions", specV2, reviseKey, 201)
	v2Replay := request(t, h, "POST", "/v1/waves/"+waveID+"/versions", specV2, reviseKey, 201)
	if string(v2Body) != string(v2Replay) {
		t.Fatal("revise replay did not return exact receipt")
	}
	request(t, h, "POST", "/v1/waves/"+waveID+"/versions", strings.Replace(specV2, "API Wave 1", "API Wave Substituted", 1), reviseKey, 409)
	var v2 waveVersionDTO
	if err := json.Unmarshal(v2Body, &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.UnchangedItems != 1 || v2.ChangedItems != 1 {
		t.Fatalf("unexpected v2 response: %+v", v2)
	}
	assertWaveAdmissionNotice(t, "revise v2", v2.Admission)
	request(t, h, "POST", "/v1/waves/"+waveID+"/versions", specV2, uuid.NewV4().String(), 409)
	staleDecideErrRaw := request(t, h, "POST", "/v1/waves/"+waveID+"/decisions", staleDecideBody, uuid.NewV4().String(), 409)
	var staleDecideErr domain.Error
	if err := json.Unmarshal(staleDecideErrRaw, &staleDecideErr); err != nil {
		t.Fatal(err)
	}
	if staleDecideErr.CurrentVersion != 2 || !staleDecideErr.HasCurrentVersion {
		t.Fatalf("stale decide returned unexpected error: %+v", staleDecideErr)
	}

	assertConcurrentWaveDecideSingleWinner(t, h, waveID, 2, v2.Digest)
	finalViewRaw := request(t, h, "GET", "/v1/waves/"+waveID, "", "", 200)
	var finalView waveViewDTO
	if err := json.Unmarshal(finalViewRaw, &finalView); err != nil {
		t.Fatal(err)
	}
	if len(finalView.Versions) != 2 || len(finalView.Decisions) != 2 {
		t.Fatalf("unexpected final wave counts: versions=%d decisions=%d", len(finalView.Versions), len(finalView.Decisions))
	}
	assertWaveAdmissionNotice(t, "get after v2 decision", finalView.Admission)
	for i, ver := range finalView.Versions {
		assertWaveAdmissionNotice(t, "get.versions["+string(rune('0'+i))+"]", ver.Admission)
	}
}

func TestWavesAPIOpenAPIContractAuthAndInjectionGuards(t *testing.T) {
	assertDecideWaveOpenAPIContract(t)
	h, instance, marker := setupWavesAPIFixture(t)
	ffsRoot, _ := initTestGitRepo(t, true)
	webRoot, _ := initTestGitRepo(t, true)

	assertWaveInjectionAndSpoofGuards(t, h, ffsRoot)

	// Valid preview (FFS ready, WEB blocked without revmux) validates against OpenAPI.
	specV1 := `{
		"title":"API Wave 1",
		"epic_key":"api-wave-1",
		"projects":[
			{"key":"FFS","name":"FFS","root_path":` + jsonQuote(t, ffsRoot) + `,"review_mode":"revmux","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"},"max_concurrent_requests":2},
			{"key":"WEB","name":"WEB","root_path":` + jsonQuote(t, webRoot) + `,"review_mode":"coordinator","coordinator":{"name":"coord"},"developer":{"name":"dev"}}
		],
		"items":[
			{"key":"FFS-1","project_key":"FFS","goal":"Implement FFS-1","review_required":true},
			{"key":"WEB-1","project_key":"WEB","goal":"Implement WEB-1","review_required":true}
		]
	}`
	prevBody := request(t, h, "POST", "/v1/waves/preview", specV1, "", 200)
	var prev waveVersionDTO
	if err := json.Unmarshal(prevBody, &prev); err != nil {
		t.Fatal(err)
	}
	if prev.ReadyItems != 1 || prev.BlockedItems != 1 || prev.PendingAttachments != 1 {
		t.Fatalf("unexpected preview counts: %+v", prev)
	}
	assertWaveAdmissionNotice(t, "preview", prev.Admission)

	created, decideBody := assertWaveCreateAndApproveV1(t, h, specV1, prev.Digest)

	specV2 := `{
		"expected_version":1,
		"title":"API Wave 1",
		"epic_key":"api-wave-1",
		"projects":[
			{"key":"FFS","name":"FFS","root_path":` + jsonQuote(t, ffsRoot) + `,"review_mode":"revmux","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"},"max_concurrent_requests":2},
			{"key":"WEB","name":"WEB","root_path":` + jsonQuote(t, webRoot) + `,"review_mode":"revmux","coordinator":{"name":"coord"},"developer":{"name":"dev"},"review":{"name":"revmux-std"}}
		],
		"items":[
			{"key":"FFS-1","project_key":"FFS","goal":"Implement FFS-1","review_required":true},
			{"key":"WEB-1","project_key":"WEB","goal":"Implement WEB-1","review_required":true}
		]
	}`
	assertWaveReviseAndConcurrentApproveV2(t, h, created.Wave.ID, specV2, decideBody)
	assertWavesOwnerOnlyAuth(t, h, instance, created.Wave.ID, specV1, specV2, decideBody)

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("wave API executed sentinel: %v", err)
	}
}

func buildWaveUTF8Spec(t *testing.T, expectedVersion int64, repoRoot, description, goal string) string {
	t.Helper()
	payload := map[string]any{
		"title": "UTF-8 Byte Boundary Wave",
		"projects": []map[string]any{
			{
				"key":         "UTF",
				"name":        "UTF Project",
				"root_path":   repoRoot,
				"description": description,
				"review_mode": "coordinator",
				"coordinator": map[string]any{"name": "coord"},
				"developer":   map[string]any{"name": "dev"},
			},
		},
		"items": []map[string]any{
			{
				"key":         "UTF-1",
				"project_key": "UTF",
				"goal":        goal,
			},
		},
	}
	if expectedVersion > 0 {
		payload["expected_version"] = expectedVersion
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestWavesUTF8ByteLimitBoundaries(t *testing.T) {
	h, _, marker := setupWavesAPIFixture(t)
	repoRoot, _ := initTestGitRepo(t, true)

	// Multi-byte UTF-8 ("я" = 2 bytes per rune):
	// exact16K = 8192 runes = 16384 bytes; over16K = 8193 runes (< 16384 runes) = 16385 bytes.
	// exact4K  = 2048 runes = 4096 bytes;  over4K  = 2049 runes (< 4096 runes)  = 4097 bytes.
	exact16K := strings.Repeat("я", 8192)
	over16K := exact16K + "a"
	exact4K := strings.Repeat("я", 2048)
	over4K := exact4K + "a"

	// 1. Project description > 16384 UTF-8 bytes fails with 400; exact 16384 bytes succeeds.
	request(t, h, "POST", "/v1/waves/preview", buildWaveUTF8Spec(t, 0, repoRoot, over16K, "valid goal"), "", 400)
	request(t, h, "POST", "/v1/waves", buildWaveUTF8Spec(t, 0, repoRoot, over16K, "valid goal"), uuid.NewV4().String(), 400)

	// 2. Item goal > 16384 UTF-8 bytes fails with 400; exact 16384 bytes succeeds on preview, create, and revise.
	request(t, h, "POST", "/v1/waves/preview", buildWaveUTF8Spec(t, 0, repoRoot, "valid desc", over16K), "", 400)
	request(t, h, "POST", "/v1/waves", buildWaveUTF8Spec(t, 0, repoRoot, "valid desc", over16K), uuid.NewV4().String(), 400)

	exactSpec := buildWaveUTF8Spec(t, 0, repoRoot, exact16K, exact16K)
	prevRaw := request(t, h, "POST", "/v1/waves/preview", exactSpec, "", 200)
	var prev domain.WaveVersion
	if err := json.Unmarshal(prevRaw, &prev); err != nil {
		t.Fatal(err)
	}
	if prev.Projects[0].Description != exact16K || prev.Items[0].Goal != exact16K {
		t.Fatalf("preview did not preserve exact 16384-byte UTF-8 fields: desc=%d goal=%d", len(prev.Projects[0].Description), len(prev.Items[0].Goal))
	}

	createRaw := request(t, h, "POST", "/v1/waves", exactSpec, uuid.NewV4().String(), 201)
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(createRaw, &created); err != nil {
		t.Fatal(err)
	}
	if created.Version.Projects[0].Description != exact16K || created.Version.Items[0].Goal != exact16K {
		t.Fatalf("create did not preserve exact 16384-byte UTF-8 fields: desc=%d goal=%d", len(created.Version.Projects[0].Description), len(created.Version.Items[0].Goal))
	}

	// Revise rejects 16385-byte description or goal, and accepts exact 16384-byte multi-byte fields.
	request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/versions", buildWaveUTF8Spec(t, 1, repoRoot, over16K, exact16K), uuid.NewV4().String(), 400)
	request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/versions", buildWaveUTF8Spec(t, 1, repoRoot, exact16K, over16K), uuid.NewV4().String(), 400)
	v2Raw := request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/versions", buildWaveUTF8Spec(t, 1, repoRoot, exact16K, exact16K), uuid.NewV4().String(), 201)
	var v2 domain.WaveVersion
	if err := json.Unmarshal(v2Raw, &v2); err != nil {
		t.Fatal(err)
	}
	if v2.Version != 2 || v2.Projects[0].Description != exact16K || v2.Items[0].Goal != exact16K {
		t.Fatalf("revise did not preserve exact 16384-byte UTF-8 fields: ver=%d desc=%d goal=%d", v2.Version, len(v2.Projects[0].Description), len(v2.Items[0].Goal))
	}

	// 3. Decision comment > 4096 UTF-8 bytes fails with 400 without consuming version; exact 4096 bytes succeeds.
	overDecideBody, _ := json.Marshal(map[string]any{
		"expected_version": 2,
		"expected_digest":  v2.Digest,
		"decision":         "approved",
		"comment":          over4K,
	})
	request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", string(overDecideBody), uuid.NewV4().String(), 400)

	exactDecideBody, _ := json.Marshal(map[string]any{
		"expected_version": 2,
		"expected_digest":  v2.Digest,
		"decision":         "approved",
		"comment":          exact4K,
	})
	decRaw := request(t, h, "POST", "/v1/waves/"+created.Wave.ID+"/decisions", string(exactDecideBody), uuid.NewV4().String(), 201)
	var dec domain.WaveDecision
	if err := json.Unmarshal(decRaw, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.Comment != exact4K {
		t.Fatalf("decision comment length=%d want %d", len(dec.Comment), len(exact4K))
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("wave UTF-8 boundary API test executed sentinel: %v", err)
	}
}
