package api

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runAPITestGit(t *testing.T, dir string, args ...string) string {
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

// Observable failure: the 5 new issue #2 P1/P2 HTTP endpoints (follow-up,
// chain, preflight, worktrees cleanup-preview, worktrees cleanup) must conform
// to api/openapi.yaml and enforce owner-only authorization boundaries.
func TestIssue2P1P2OpenAPIContractsAndAuthBoundaries(t *testing.T) {
	s, raw := fixture(t)
	protected := protectWorkFixture(t, s, "test-owner", "127.0.0.1:7331", raw)
	ownerH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer test-owner")
		protected.ServeHTTP(w, r)
	})

	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runAPITestGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "main.txt"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAPITestGit(t, repoDir, "add", "main.txt")
	runAPITestGit(t, repoDir, "commit", "-m", "init")

	projBody := request(t, ownerH, http.MethodPost, "/v1/projects",
		`{"name":"p1p2-api","root_path":"`+repoDir+`"}`, uuid.NewV4().String(), http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(projBody, &proj); err != nil {
		t.Fatal(err)
	}

	// 1. GET /v1/projects/{id}/preflight validates against OpenAPI and rejects malformed query escaping (revmux 01 [2]).
	preflightBody := request(t, ownerH, http.MethodGet, "/v1/projects/"+proj.ID+"/preflight", "", "", http.StatusOK)
	var pf app.ProjectPreflightReport
	if err := json.Unmarshal(preflightBody, &pf); err != nil || pf.Project.ID != proj.ID {
		t.Fatalf("unexpected preflight response: %s (%v)", preflightBody, err)
	}
	request(t, ownerH, http.MethodGet, "/v1/projects/"+proj.ID+"/preflight?check=%ZZ", "", "", http.StatusBadRequest)
	request(t, ownerH, http.MethodGet, "/v1/projects/"+proj.ID+"/worktrees/cleanup-preview?target_branch=main&request_id=%ZZ", "", "", http.StatusBadRequest)

	// Create, start, submit, accept, and close parent request A.
	reqBody := request(t, ownerH, http.MethodPost, "/acp/v1/requests",
		`{"project_id":"`+proj.ID+`","goal":"parent A","protocol_version":"review_flow_v1"}`, uuid.NewV4().String(), http.StatusOK)
	var reqA domain.Request
	_ = json.Unmarshal(reqBody, &reqA)

	instance, _ := s.RequestInstance(t.Context())
	coordGrant := app.NewRequestCredential("test-owner", instance, reqA.ID, domain.Coordinator)
	coordH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer "+coordGrant.Token)
		r.Header.Set("X-Artel-Participant", domain.Coordinator)
		protected.ServeHTTP(w, r)
	})

	startBody := request(t, coordH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/start", `{}`, uuid.NewV4().String(), http.StatusOK)
	var startedA domain.Request
	_ = json.Unmarshal(startBody, &startedA)
	cardBody := request(t, coordH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/cards", `{"title":"c1"}`, uuid.NewV4().String(), http.StatusOK)
	var card domain.RequestCard
	_ = json.Unmarshal(cardBody, &card)

	devGrant := app.NewRequestCredential("test-owner", instance, reqA.ID, card.ID)
	devH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer "+devGrant.Token)
		r.Header.Set("X-Artel-Participant", card.ID)
		protected.ServeHTTP(w, r)
	})
	request(t, devH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/cards/"+card.ID+"/transition",
		`{"state":"development","expected_version":1}`, uuid.NewV4().String(), http.StatusOK)
	_ = os.WriteFile(filepath.Join(startedA.Workspace.Path, "a.txt"), []byte("a\n"), 0o600)
	runAPITestGit(t, startedA.Workspace.Path, "add", "a.txt")
	runAPITestGit(t, startedA.Workspace.Path, "commit", "-m", "a")
	shaA := runAPITestGit(t, startedA.Workspace.Path, "rev-parse", "HEAD")
	request(t, devH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","expected_version":2,"revision":"`+shaA+`"}`, uuid.NewV4().String(), http.StatusOK)
	request(t, coordH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/cards/"+card.ID+"/transition",
		`{"state":"review","review_action":"accept","expected_version":3,"reason":"ok"}`, uuid.NewV4().String(), http.StatusOK)
	request(t, coordH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/close",
		`{"revision":"`+shaA+`","verification":"ok","summary":"done A","card_versions":["`+card.ID+`@4"]}`, uuid.NewV4().String(), http.StatusOK)

	// 2. Agent grant is forbidden from follow-up and chain (per-request isolation);
	// follow-up rejects undeclared delivery_limit field (revmux 01 [1]).
	request(t, coordH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/follow-up",
		`{"goal":"forbidden"}`, uuid.NewV4().String(), http.StatusForbidden)
	request(t, coordH, http.MethodGet, "/acp/v1/requests/"+reqA.ID+"/chain", "", "", http.StatusForbidden)
	request(t, ownerH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/follow-up",
		`{"goal":"bad limit","delivery_limit":"local_only"}`, uuid.NewV4().String(), http.StatusBadRequest)

	// 3. Owner creates follow-up B and reads chain -> both validate against OpenAPI!
	fuBody := request(t, ownerH, http.MethodPost, "/acp/v1/requests/"+reqA.ID+"/follow-up",
		`{"goal":"follow-up B","notes":["check edge case"]}`, uuid.NewV4().String(), http.StatusOK)
	var fu domain.FollowUpCreateResult
	if err := json.Unmarshal(fuBody, &fu); err != nil || fu.Continuation.PinnedBaseRevision != shaA || fu.TeamSuggestion == nil {
		t.Fatalf("unexpected follow-up response: %s (%v)", fuBody, err)
	}
	chainBody := request(t, ownerH, http.MethodGet, "/acp/v1/requests/"+fu.Request.ID+"/chain", "", "", http.StatusOK)
	var chain domain.RequestChain
	if err := json.Unmarshal(chainBody, &chain); err != nil || len(chain.Nodes) != 2 {
		t.Fatalf("unexpected chain response: %s (%v)", chainBody, err)
	}

	// 4. Merge A into main, run cleanup-preview and confirmed cleanup -> both validate against OpenAPI!
	runAPITestGit(t, repoDir, "merge", "--no-ff", "-m", "merge A", shaA)
	prevBody := request(t, ownerH, http.MethodGet, "/v1/projects/"+proj.ID+"/worktrees/cleanup-preview?target_branch=main", "", "", http.StatusOK)
	var prev domain.WorktreeCleanupPreview
	if err := json.Unmarshal(prevBody, &prev); err != nil || prev.EligibleCount != 1 {
		t.Fatalf("unexpected cleanup-preview response: %s (%v)", prevBody, err)
	}
	execBody := request(t, ownerH, http.MethodPost, "/v1/projects/"+proj.ID+"/worktrees/cleanup",
		`{"target_branch":"main","preview_digest":"`+prev.PreviewDigest+`","confirm":true}`, uuid.NewV4().String(), http.StatusOK)
	var res domain.WorktreeCleanupResult
	if err := json.Unmarshal(execBody, &res); err != nil || res.CleanedCount != 1 || !res.Cleaned[0].BranchKept {
		t.Fatalf("unexpected cleanup execute response: %s (%v)", execBody, err)
	}

	// Confirm GET /acp/v1/requests/{id} and /result still validate against OpenAPI when workspace.state=="cleaned"!
	request(t, ownerH, http.MethodGet, "/acp/v1/requests/"+reqA.ID, "", "", http.StatusOK)
	request(t, ownerH, http.MethodGet, "/acp/v1/requests/"+reqA.ID+"/result", "", "", http.StatusOK)
	_ = store.RequestWorkspaceCleaned
}
