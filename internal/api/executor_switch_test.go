package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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

func doSwitchHTTP(t *testing.T, h http.Handler, path, token, participant, key, body string, wantStatus int) []byte {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewBufferString(body))
	r.Host = "127.0.0.1:7331"
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	if participant != "" {
		r.Header.Set("X-Artel-Participant", participant)
	}
	original := r.Clone(r.Context())
	original.Body = io.NopCloser(bytes.NewBufferString(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != wantStatus {
		t.Fatalf("POST %s status=%d want %d body=%s", path, w.Code, wantStatus, w.Body.String())
	}
	checkContract(t, original, w)
	return w.Body.Bytes()
}

func TestSwitchExecutorHTTPContractAndAuth(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	homesDir := filepath.Join(root, "homes")
	repoDir := filepath.Join(root, "repo")
	for _, dir := range []string{dataDir, homesDir, repoDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	profHome := filepath.Join(homesDir, "dev-alt")
	if err := os.Mkdir(profHome, 0o700); err != nil {
		t.Fatal(err)
	}
	devAlt := acp.Profile{Command: []string{"/bin/echo", "dev-alt"}, Home: profHome, Model: "model-alt"}
	cfg := acp.Config{Artelctl: "/bin/true", Profiles: map[string]acp.Profile{"dev-alt": devAlt}}
	instance, err := s.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.NewACPRuntime(ctx, s, local.Paths{DataDir: dataDir}, instance, true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	const ownerToken = "owner-secret-token"
	h := protectWorkFixture(t, s, ownerToken, "127.0.0.1:7331", New(ctx, s, WithACPRuntime(rt)))

	projName := "switch-api-proj"
	pRes, err := app.New(s).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(pRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := s.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "switch api contract",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}

	path := "/acp/v1/requests/" + req.ID + "/switch-executor"
	k := uuid.NewV4().String()
	body := `{"role":"developer","profile":"dev-alt","version":"` + devAlt.Version() + `"}`
	resp1 := doSwitchHTTP(t, h, path, ownerToken, "", k, body, http.StatusOK)
	var out domain.SwitchExecutorResult
	if err := json.Unmarshal(resp1, &out); err != nil {
		t.Fatal(err)
	}
	if out.Override.ProfileName != "dev-alt" || out.Override.AttemptNo != 2 {
		t.Fatalf("unexpected response: %+v", out)
	}
	resp2 := doSwitchHTTP(t, h, path, ownerToken, "", k, body, http.StatusOK)
	if !bytes.Equal(resp2, resp1) {
		t.Fatalf("replay mismatch")
	}
	badVer := `{"role":"developer","profile":"dev-alt","version":"0000000000000000000000000000000000000000000000000000000000000000"}`
	doSwitchHTTP(t, h, path, ownerToken, "", uuid.NewV4().String(), badVer, http.StatusConflict)

	// Explicitly provided empty optional fields MUST return 400 (never fall back to role=developer or bypass ABA).
	for _, badBody := range []string{
		`{"profile":"dev-alt","card_id":""}`,
		`{"profile":"dev-alt","role":""}`,
		`{"profile":"dev-alt","version":""}`,
		`{"profile":"dev-alt","expected_block_event_id":""}`,
	} {
		doSwitchHTTP(t, h, path, ownerToken, "", uuid.NewV4().String(), badBody, http.StatusBadRequest)
	}

	coordCred := app.NewRequestCredential(ownerToken, instance, req.ID, domain.Coordinator)
	doSwitchHTTP(t, h, path, coordCred.Token, domain.Coordinator, uuid.NewV4().String(), body, http.StatusForbidden)
}
