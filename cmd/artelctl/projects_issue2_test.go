package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
)

// Observable failure (Navigator #196): repeatable fs.Func flags (--check on
// projects preflight and --request on projects worktrees cleanup-preview|cleanup)
// must reach the HTTP endpoint without parseProjectsFlags rejecting them as empty.
func TestProjectsPreflightAndWorktreesRepeatableFlagsCLI(t *testing.T) {
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(privDir, "owner.token")
	if _, err := local.InitToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	projID := uuid.NewV4().String()
	req1 := uuid.NewV4().String()
	req2 := uuid.NewV4().String()

	var gotPreflightChecks []string
	var gotPreviewRequests []string
	var gotExecInput domain.WorktreeCleanupExecuteInput

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/projects/" + projID + "/preflight":
			gotPreflightChecks = r.URL.Query()["check"]
			_ = json.NewEncoder(w).Encode(app.ProjectPreflightReport{
				Ready:             true,
				EnvironmentStatus: domain.EnvironmentAvailable,
				Project:           app.ProjectSummary{ID: projID, Name: "p", RootPath: "/tmp/p", ReviewMode: domain.ReviewModeCoordinator, Version: 1},
				Executor:          []app.ExecutorRolePreflight{},
				Verifier:          app.VerifierReadinessCheck{Status: app.CheckPass, Profiles: []app.VerifierProfilePreflight{}, Issues: []app.ReadinessIssue{}},
				RequiredChecks:    []app.RequiredCheckPreflight{},
				Unverified:        []app.UnverifiedItem{},
			})
		case "/v1/projects/" + projID + "/worktrees/cleanup-preview":
			q, _ := url.ParseQuery(r.URL.RawQuery)
			gotPreviewRequests = q["request_id"]
			_ = json.NewEncoder(w).Encode(domain.WorktreeCleanupPreview{
				ProjectID:      projID,
				TargetBranch:   q.Get("target_branch"),
				TargetRevision: "0123456789abcdef0123456789abcdef01234567",
				BranchPolicy:   "keep_local_branch",
				PreviewDigest:  "digest-123",
				Eligible:       []domain.WorktreeCleanupItem{},
				Skipped:        []domain.WorktreeCleanupItem{},
				GeneratedAt:    "2026-12-26T00:00:00Z",
			})
		case "/v1/projects/" + projID + "/worktrees/cleanup":
			_ = json.NewDecoder(r.Body).Decode(&gotExecInput)
			_ = json.NewEncoder(w).Encode(domain.WorktreeCleanupResult{
				ProjectID:      projID,
				TargetBranch:   gotExecInput.TargetBranch,
				TargetRevision: "0123456789abcdef0123456789abcdef01234567",
				BranchPolicy:   "keep_local_branch",
				PreviewDigest:  gotExecInput.PreviewDigest,
				Cleaned:        []domain.WorktreeCleanupItem{},
				Skipped:        []domain.WorktreeCleanupItem{},
				CompletedAt:    "2026-12-26T00:00:00Z",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var out, errOut bytes.Buffer
	code := projectsCmd([]string{
		"preflight", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--project", projID, "--check", "p_art", "--check", "p_br",
	}, &out, &errOut)
	if code != 0 || !slices.Equal(gotPreflightChecks, []string{"p_art", "p_br"}) {
		t.Fatalf("preflight failed: code=%d checks=%v err=%s", code, gotPreflightChecks, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = projectsCmd([]string{
		"worktrees", "cleanup-preview", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--project", projID, "--target-branch", "main", "--request", req1, "--request", req2,
	}, &out, &errOut)
	if code != 0 || !slices.Equal(gotPreviewRequests, []string{req1, req2}) {
		t.Fatalf("cleanup-preview failed: code=%d reqs=%v err=%s", code, gotPreviewRequests, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = projectsCmd([]string{
		"worktrees", "cleanup", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--project", projID, "--target-branch", "main", "--preview-digest", "digest-123",
		"--confirm", "--request", req1, "--request", req2,
	}, &out, &errOut)
	if code != 0 || !gotExecInput.Confirm || !slices.Equal(gotExecInput.RequestIDs, []string{req1, req2}) {
		t.Fatalf("cleanup execute failed: code=%d input=%+v err=%s", code, gotExecInput, errOut.String())
	}
}

// Observable failure (revmux 01 [4], [5]): artelctl requests follow-up must
// decode the nested FollowUpCreateResult.Request.ID (not fail on empty top-level
// id) and artelctl requests chain must succeed cleanly.
func TestRequestsFollowUpAndChainCLI(t *testing.T) {
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(privDir, "owner.token")
	if _, err := local.InitToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	parentID := uuid.NewV4().String()
	childID := uuid.NewV4().String()
	projID := uuid.NewV4().String()

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/acp/v1/requests/" + parentID + "/follow-up":
			_ = json.NewEncoder(w).Encode(domain.FollowUpCreateResult{
				Request: domain.Request{
					ID:        childID,
					ProjectID: projID,
					Goal:      "child goal",
					State:     "todo",
				},
				Continuation: domain.RequestContinuation{
					ParentRequestID:    parentID,
					RootRequestID:      parentID,
					ChainDepth:         1,
					PinnedBaseRevision: "0123456789abcdef0123456789abcdef01234567",
				},
			})
		case "/acp/v1/requests/" + childID + "/chain":
			_ = json.NewEncoder(w).Encode(domain.RequestChain{
				RootRequestID:   parentID,
				TargetRequestID: childID,
				ProjectID:       projID,
				Nodes:           []domain.RequestChainNode{{RequestID: parentID, Goal: "p"}, {RequestID: childID, Goal: "child goal"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	var out, errOut bytes.Buffer
	code := requests([]string{
		"follow-up", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--request", parentID, "--goal", "child goal",
	}, &out, &errOut)
	if code != 0 || !bytes.Contains(out.Bytes(), []byte(childID)) {
		t.Fatalf("requests follow-up failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	code = requests([]string{
		"chain", "--endpoint", srv.URL, "--token-file", tokenFile,
		"--request", childID,
	}, &out, &errOut)
	if code != 0 || !bytes.Contains(out.Bytes(), []byte(parentID)) {
		t.Fatalf("requests chain failed: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
}
