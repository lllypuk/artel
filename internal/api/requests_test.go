package api

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// #nosec G204 -- Fixed local git command in temporary test directory.
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initGitRepo(t *testing.T, dir string) string {
	t.Helper()
	runGitTest(t, dir, "init", "-q")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "base.txt")
	runGitTest(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
	return runGitTest(t, dir, "rev-parse", "HEAD")
}

func gitEventProject(t *testing.T, s *store.Store) (projectID, repoDir, baseSHA string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	baseSHA = initGitRepo(t, repoDir)
	name := "Project"
	res, err := app.New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &name,
		RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(res.Body, &p); err != nil {
		t.Fatal(err)
	}
	return p.ID, repoDir, baseSHA
}

func commitWorktreeFile(t *testing.T, wtDir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wtDir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, wtDir, "add", name)
	runGitTest(t, wtDir, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", msg)
	return runGitTest(t, wtDir, "rev-parse", "HEAD")
}

func privateDBPath(t *testing.T) string {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dataDir, "artel.sqlite")
}

type workAPI struct {
	t                  *testing.T
	store              *store.Store
	handler            http.Handler
	project, path      string
	owner              app.RequestCredential
	useDefaultProtocol bool
}

func protectWorkFixture(t *testing.T, s *store.Store, token, host string, handler http.Handler) http.Handler {
	t.Helper()
	instance, err := s.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	record, _, err := local.NewDaemonTLS(host, instance)
	if err != nil {
		t.Fatal(err)
	}
	return Protect(token, host, handler, record)
}

func (f *workAPI) reopen() {
	f.t.Helper()
	if f.store != nil {
		if err := f.store.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
	var err error
	f.store, err = store.Open(f.t.Context(), f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.handler = protectWorkFixture(f.t, f.store, f.owner.Token, "127.0.0.1:7331", New(f.t.Context(), f.store))
}

func (f *workAPI) call(who app.RequestCredential, method, path, key string, body any, status int) []byte {
	f.t.Helper()
	var rawBody string
	if body != nil {
		if !f.useDefaultProtocol && method == "POST" && path == "/acp/v1/requests" && status == http.StatusOK {
			switch m := body.(type) {
			case map[string]string:
				if m["protocol_version"] == "" && m["execution_mode"] != domain.ExecutionModeDirect {
					cp := make(map[string]string, len(m)+1)
					for k, v := range m {
						cp[k] = v
					}
					cp["protocol_version"] = domain.RequestProtocolReviewFlow
					body = cp
				}
			case map[string]any:
				if _, ok := m["protocol_version"]; !ok && m["execution_mode"] != domain.ExecutionModeDirect {
					cp := make(map[string]any, len(m)+1)
					for k, v := range m {
						cp[k] = v
					}
					cp["protocol_version"] = domain.RequestProtocolReviewFlow
					body = cp
				}
			}
		}
		data, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		rawBody = string(data)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:7331"
		r.Header.Set("Authorization", "Bearer "+who.Token)
		if who.Participant != "" {
			r.Header.Set("X-Artel-Participant", who.Participant)
		}
		if who.Claim != "" {
			r.Header.Set("X-Artel-Claim", who.Claim)
		}
		f.handler.ServeHTTP(w, r)
	})
	return request(f.t, h, method, path, rawBody, key, status)
}

func workDecode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func claimRunningAPIGrant(t *testing.T, f *workAPI, projectID, requestID, participant, session string) (*store.ACPAssignment, app.RequestCredential) {
	t.Helper()
	var held []*store.ACPAssignment
	var target *store.ACPAssignment
	for range 16 {
		work, err := f.store.ClaimProjectWork(t.Context(), projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 16})
		if err != nil {
			t.Fatal(err)
		}
		if work == nil || work.Assignment == nil {
			break
		}
		if work.Assignment.RequestID == requestID && work.Assignment.Participant == participant {
			target = work.Assignment
			break
		}
		held = append(held, work.Assignment)
	}
	for _, other := range held {
		if err := f.store.ReleaseACPSetup(t.Context(), other, "profile-a", store.ACPTurnStart{}); err != nil {
			t.Fatal(err)
		}
	}
	if target == nil {
		t.Fatalf("could not claim (%s, %s) in project %s", requestID, participant, projectID)
	}
	if err := f.store.StartACPPrompt(t.Context(), target, session, "profile-a"); err != nil {
		t.Fatal(err)
	}
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	grant := app.NewClaimCredential(f.owner.Token, instance, requestID, participant, target.Claim)
	return target, grant
}

func assertStartedWorkspaceExposure(t *testing.T, f *workAPI, coord, dev app.RequestCredential, r, other domain.Request, startRaw []byte, baseSHA string) domain.Request {
	t.Helper()
	started := workDecode[domain.Request](t, startRaw)
	wantWT := filepath.Join(filepath.Dir(f.path)+".worktrees", r.ID)
	if started.Workspace == nil || started.Workspace.BaseRevision != baseSHA ||
		started.Workspace.Branch != store.RequestWorkspaceBranchPrefix+r.ID ||
		started.Workspace.Path != wantWT || started.Workspace.State != store.RequestWorkspaceReady {
		t.Fatalf("unexpected workspace on start: %+v", started.Workspace)
	}
	for _, secret := range []string{"repo_common_dir", "admin_marker", "worktree_dev", "git_file_dev"} {
		if strings.Contains(string(startRaw), secret) {
			t.Fatalf("workspace internals leaked %q in %s", secret, startRaw)
		}
	}
	path := "/acp/v1/requests/" + r.ID
	if shown := workDecode[domain.Request](t, f.call(dev, "GET", path, "", nil, 200)); shown.Workspace == nil || *shown.Workspace != *started.Workspace {
		t.Fatalf("developer show missing workspace: %+v", shown.Workspace)
	}
	if shownCoord := workDecode[domain.Request](t, f.call(coord, "GET", path, "", nil, 200)); shownCoord.Workspace == nil || *shownCoord.Workspace != *started.Workspace {
		t.Fatalf("coordinator show missing workspace: %+v", shownCoord.Workspace)
	}
	if outcome := workDecode[domain.RequestOutcome](t, f.call(dev, "GET", path+"/result", "", nil, 200)); outcome.Workspace == nil || *outcome.Workspace != *started.Workspace || outcome.Result != nil {
		t.Fatalf("developer result missing workspace: %+v", outcome)
	}
	if listed := workDecode[store.RequestPage](t, f.call(f.owner, "GET", "/acp/v1/requests?project_id="+f.project, "", nil, 200)); len(listed.Items) != 2 || workDecode[domain.Request](t, listed.Items[0]).Workspace == nil || workDecode[domain.Request](t, listed.Items[1]).Workspace != nil || other.ID == "" {
		t.Fatalf("list workspace mismatch: %+v", listed.Items)
	}
	return started
}

func TestRequestRoleLifecycleAndRestart(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	var repoDir, baseSHA string
	f.project, repoDir, baseSHA = gitEventProject(t, f.store)
	create := func() domain.Request {
		return workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{"project_id": f.project, "goal": "Explicit goal"}, 200))
	}
	r, other := create(), create()
	path := "/acp/v1/requests/" + r.ID
	otherPath := "/acp/v1/requests/" + other.ID
	if r.Goal != "Explicit goal" || r.State != "todo" || r.Workspace != nil || r.Result != nil {
		t.Fatal(r)
	}
	credential := func(path, part string) app.RequestCredential {
		return workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+part, "", nil, 200))
	}
	coord := credential(path, domain.Coordinator)
	start := map[string]string{}
	f.call(f.owner, "POST", path+"/start", uuid.NewV4().String(), start, 403)
	startRaw := f.call(coord, "POST", path+"/start", uuid.NewV4().String(), start, 200)
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Build"}, 200))
	dep := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]any{"title": "Check", "depends_on": []string{card.ID}}, 200))
	dev := credential(path, card.Developer)
	depDev := credential(path, dep.Developer)
	started := assertStartedWorkspaceExposure(t, &f, coord, dev, r, other, startRaw, baseSHA)
	f.call(dev, "GET", "/v1/snapshot", "", nil, 401)
	f.call(dev, "GET", otherPath, "", nil, 401)
	f.call(dev, "GET", path+"/credentials/coordinator", "", nil, 403)
	f.call(dev, "GET", path+"/cards/"+dep.ID, "", nil, 403)
	page := workDecode[store.RequestPage](t, f.call(dev, "GET", path+"/cards", "", nil, 200))
	if len(page.Items) != 1 || workDecode[domain.RequestCard](t, page.Items[0]).ID != card.ID {
		t.Fatal("developer board not scoped")
	}
	key := uuid.NewV4().String()
	message := map[string]string{"recipient": "coordinator", "text": "Which fixture?"}
	first := f.call(dev, "POST", path+"/channel", key, message, 200)
	msg := workDecode[domain.ChannelMessage](t, first)
	if msg.Author != card.ID || msg.Recipient != "coordinator" || msg.RequestID != r.ID {
		t.Fatal(msg)
	}
	f.call(dev, "POST", otherPath+"/channel", key, message, 401)
	f.call(depDev, "POST", path+"/channel", key, message, 409)
	f.call(dev, "POST", path+"/channel", key, map[string]string{"recipient": "coordinator", "text": "Changed"}, 409)
	f.call(coord, "POST", path+"/channel", uuid.NewV4().String(), map[string]string{"recipient": card.ID, "text": "Use local fixture"}, 200)
	trans := func(who app.RequestCredential, id, state string, version int64, extra map[string]string, want int) {
		t.Helper()
		body := map[string]any{"state": state, "expected_version": version}
		for k, v := range extra {
			body[k] = v
		}
		f.call(who, "POST", path+"/cards/"+id+"/transition", uuid.NewV4().String(), body, want)
	}
	trans(depDev, dep.ID, "development", 1, nil, 409)
	trans(dev, dep.ID, "development", 1, nil, 403)
	trans(dev, card.ID, "development", 1, nil, 200)
	oldSHA := commitWorktreeFile(t, started.Workspace.Path, "draft.txt", "v1\n", "first draft")
	trans(dev, card.ID, "review", 2, map[string]string{"revision": oldSHA}, 200)
	trans(coord, card.ID, "review", 3, map[string]string{"review_action": "rework"}, 400)
	trans(coord, card.ID, "review", 3, map[string]string{"review_action": "rework", "reason": "Fixture fails review"}, 200)
	trans(dev, card.ID, "review", 4, map[string]string{"review_action": "resubmit"}, 400)
	sha := commitWorktreeFile(t, started.Workspace.Path, "draft.txt", "v2\n", "revised draft")
	trans(dev, card.ID, "review", 4, map[string]string{"review_action": "resubmit", "revision": sha}, 200)
	trans(dev, card.ID, "review", 5, map[string]string{"review_action": "accept", "reason": "self accept"}, 403)
	trans(dev, card.ID, "testing", 5, map[string]string{"reason": "self testing"}, 403)
	trans(dev, card.ID, "review", 5, map[string]string{"review_action": "rework"}, 403)
	trans(coord, card.ID, "review", 5, map[string]string{"review_action": "accept", "reason": "Verified card candidate"}, 200)
	trans(coord, dep.ID, "done", 1, map[string]string{"reason": "bypass", "revision": sha}, 409)
	trans(coord, dep.ID, "development", 1, map[string]string{"reason": "coord start"}, 403)
	trans(depDev, dep.ID, "development", 1, nil, 200)
	integrated := commitWorktreeFile(t, started.Workspace.Path, "check.txt", "ok\n", "integrate check")
	trans(depDev, dep.ID, "review", 2, map[string]string{"revision": integrated}, 200)
	trans(coord, dep.ID, "review", 3, map[string]string{"review_action": "accept", "reason": "swap sha", "revision": oldSHA}, 409)
	trans(coord, dep.ID, "review", 3, map[string]string{"review_action": "accept", "reason": "Verified the fixture against the card"}, 200)
	decision := workDecode[domain.RequestDecision](t, f.call(coord, "POST", path+"/decisions", uuid.NewV4().String(), map[string]any{"question": "Which spelling?", "options": []string{"one", "two"}, "recommendation": "one", "scope": "public flag"}, 200))
	closeBody := map[string]any{"revision": integrated, "verification": "CLI scenario passed on this revision", "summary": "Итог по двум карточкам в локальной ветке", "card_versions": []string{card.ID + "@6", dep.ID + "@4"}}
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), closeBody, 409)
	f.reopen()
	if replay := f.call(dev, "POST", path+"/channel", key, message, 200); !bytes.Equal(replay, first) {
		t.Fatal("restart changed receipt")
	}
	f.checkChannelPage(path, depDev, card.ID)
	answerPath := path + "/decisions/" + decision.ID + "/answer"
	f.call(dev, "POST", answerPath, uuid.NewV4().String(), map[string]string{"choice": "two"}, 403)
	answered := workDecode[domain.RequestDecision](t, f.call(f.owner, "POST", answerPath, uuid.NewV4().String(), map[string]string{"choice": "two"}, 200))
	if answered.AnsweredBy != "owner" || answered.Scope != "public flag" || answered.Author != "coordinator" || answered.Recipient != "owner" {
		t.Fatal(answered)
	}
	otherCoord := credential(otherPath, domain.Coordinator)
	f.call(otherCoord, "GET", path+"/decisions", "", nil, 401)
	if otherDecs := workDecode[store.RequestPage](t, f.call(otherCoord, "GET", otherPath+"/decisions", "", nil, 200)); len(otherDecs.Items) != 0 {
		t.Fatalf("same-project peer request leaked prior decisions: %+v", otherDecs)
	}
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]string{"revision": oldSHA, "verification": "stale revision", "summary": "stale summary"}, 409)
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), closeBody, 200)
	f.checkOutcome(path, card.ID, dev, integrated, closeBody["verification"].(string), closeBody["summary"].(string), started.Workspace)
	if head := runGitTest(t, repoDir, "rev-parse", "HEAD"); head != baseSHA {
		t.Fatalf("main repo HEAD changed: got %s want %s", head, baseSHA)
	}
	if status := runGitTest(t, repoDir, "status", "--porcelain"); status != "" {
		t.Fatalf("main repo dirtied: %q", status)
	}
	if _, err := os.Stat(started.Workspace.Path); err != nil {
		t.Fatalf("worktree removed after close: %v", err)
	}
}

func (f *workAPI) checkChannelPage(path string, reader app.RequestCredential, recipient string) {
	t := f.t
	t.Helper()
	messages := workDecode[store.RequestPage](t, f.call(reader, "GET", path+"/channel?limit=1", "", nil, 200))
	if len(messages.Items) != 1 || messages.NextAfter == 0 {
		t.Fatal(messages)
	}
	last := workDecode[store.RequestPage](t, f.call(reader, "GET", path+"/channel?after="+strconv.FormatInt(messages.NextAfter, 10), "", nil, 200))
	if len(last.Items) != 1 || last.NextAfter != 0 || workDecode[domain.ChannelMessage](t, last.Items[0]).Recipient != recipient {
		t.Fatal(last)
	}
}

func (f *workAPI) checkOutcome(path, cardID string, dev app.RequestCredential, integrated, verification, summary string, wantWS *domain.RequestWorkspace) {
	t := f.t
	t.Helper()
	result := workDecode[domain.Request](t, f.call(dev, "GET", path, "", nil, 200))
	if result.State != "done" || result.Workspace == nil || *result.Workspace != *wantWS ||
		result.Result == nil || len(result.Result.Cards) != 2 || result.Result.Revision != integrated ||
		result.Result.Verification != verification || result.Result.Summary != summary {
		t.Fatal(result)
	}
	outcome := workDecode[domain.RequestOutcome](t, f.call(dev, "GET", path+"/result", "", nil, 200))
	if outcome.Workspace == nil || *outcome.Workspace != *wantWS || outcome.Result == nil ||
		outcome.Result.Revision != integrated || outcome.Result.Summary != summary {
		t.Fatal(outcome)
	}
	audit := workDecode[store.RequestPage](t, f.call(f.owner, "GET", path+"/cards/"+cardID+"/transitions", "", nil, 200))
	if len(audit.Items) != 6 || workDecode[domain.CardTransition](t, audit.Items[2]).Reason != "Fixture fails review" ||
		workDecode[domain.CardTransition](t, audit.Items[5]).Action != domain.CardTransitionActionCloseDone {
		t.Fatal(audit)
	}
}

func TestRequestDirectStartValidationAndReceiptReplayAfterLoss(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	// 1) Non-Git project rejects direct start with 409, zero workspace binding, and path-free error.
	nonGitProj := eventProject(t, f.store)
	rNonGit := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": nonGitProj, "goal": "non-git project",
	}, 200))
	coordNonGit := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rNonGit.ID+"/credentials/coordinator", "", nil, 200))
	errNonGit := f.call(coordNonGit, "POST", "/acp/v1/requests/"+rNonGit.ID+"/start", uuid.NewV4().String(), map[string]any{}, 409)
	if strings.Contains(string(errNonGit), filepath.Dir(f.path)) {
		t.Fatalf("error leaked daemon path: %s", errNonGit)
	}
	if _, found, err := f.store.RequestWorkspace(t.Context(), rNonGit.ID); err != nil || found {
		t.Fatalf("failed start persisted workspace binding: found=%v err=%v", found, err)
	}

	// 2) Valid Git project: direct start without ACP workers prepares isolated worktrees for r1 and r2.
	var repoDir, baseSHA string
	f.project, repoDir, baseSHA = gitEventProject(t, f.store)
	createReq := func(goal string) (domain.Request, app.RequestCredential) {
		req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
			"project_id": f.project, "goal": goal,
		}, 200))
		coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))
		return req, coord
	}
	r1, coord1 := createReq("first request")
	r2, coord2 := createReq("second request")

	// Unauthorized start leaves zero side effects.
	f.call(f.owner, "POST", "/acp/v1/requests/"+r1.ID+"/start", uuid.NewV4().String(), map[string]any{}, 403)
	if _, found, err := f.store.RequestWorkspace(t.Context(), r1.ID); err != nil || found {
		t.Fatalf("unauthorized start created workspace: found=%v err=%v", found, err)
	}

	startKey1 := uuid.NewV4().String()
	startBody1 := f.call(coord1, "POST", "/acp/v1/requests/"+r1.ID+"/start", startKey1, map[string]any{}, 200)
	started1 := workDecode[domain.Request](t, startBody1)
	if started1.Workspace == nil || started1.Workspace.BaseRevision != baseSHA || started1.Workspace.State != store.RequestWorkspaceReady {
		t.Fatalf("unexpected r1 workspace: %+v", started1.Workspace)
	}
	// Repeat start with new key conflicts cleanly; reusing startKey1 on different action conflicts.
	f.call(coord1, "POST", "/acp/v1/requests/"+r1.ID+"/start", uuid.NewV4().String(), map[string]any{}, 409)
	f.call(coord1, "POST", "/acp/v1/requests/"+r1.ID+"/cards", startKey1, map[string]string{"title": "Collision"}, 409)

	started2 := workDecode[domain.Request](t, f.call(coord2, "POST", "/acp/v1/requests/"+r2.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	otherSHA := commitWorktreeFile(t, started2.Workspace.Path, "other.txt", "other\n", "other commit")
	mainSHA := commitWorktreeFile(t, repoDir, "main.txt", "main\n", "main commit")

	// 3) Revision validation on r1: reject base, foreign, main-repo, and non-tip developer submissions.
	p1 := "/acp/v1/requests/" + r1.ID
	c1 := workDecode[domain.RequestCard](t, f.call(coord1, "POST", p1+"/cards", uuid.NewV4().String(), map[string]string{"title": "Card 1"}, 200))
	c2 := workDecode[domain.RequestCard](t, f.call(coord1, "POST", p1+"/cards", uuid.NewV4().String(), map[string]string{"title": "Card 2"}, 200))
	dev1 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", p1+"/credentials/"+c1.ID, "", nil, 200))
	dev2 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", p1+"/credentials/"+c2.ID, "", nil, 200))
	f.call(dev1, "POST", p1+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	f.call(dev2, "POST", p1+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)

	commit1 := commitWorktreeFile(t, started1.Workspace.Path, "a.txt", "one\n", "commit one")
	f.call(dev2, "POST", p1+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": commit1,
	}, 200)
	commit2 := commitWorktreeFile(t, started1.Workspace.Path, "b.txt", "two\n", "commit two")

	for _, badSHA := range []string{baseSHA, otherSHA, mainSHA, commit1} {
		errBody := f.call(dev1, "POST", p1+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "expected_version": 2, "revision": badSHA,
		}, 409)
		if strings.Contains(string(errBody), repoDir) || strings.Contains(string(errBody), started1.Workspace.Path) {
			t.Fatalf("revision rejection leaked path: %s", errBody)
		}
	}

	moveKey1 := uuid.NewV4().String()
	moveBody1 := f.call(dev1, "POST", p1+"/cards/"+c1.ID+"/transition", moveKey1, map[string]any{
		"state": "review", "expected_version": 2, "revision": commit2,
	}, 200)
	// Coordinator cannot substitute another SHA and can accept card 2 at its ancestor commit1 in (base, commit2].
	for _, subSHA := range []string{baseSHA, otherSHA, commit2} {
		f.call(coord1, "POST", p1+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "review_action": "accept", "expected_version": 3, "reason": "substitute", "revision": subSHA,
		}, 409)
	}
	f.call(coord1, "POST", p1+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ancestor commit1", "revision": commit1,
	}, 200)
	f.call(coord1, "POST", p1+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "accepted tip",
	}, 200)

	// Close rejects non-tip commit1, foreign otherSHA, and baseSHA; accepts commit2 with exact versions.
	for _, badClose := range []string{baseSHA, otherSHA, mainSHA, commit1} {
		f.call(coord1, "POST", p1+"/close", uuid.NewV4().String(), map[string]any{
			"revision": badClose, "verification": "bad", "summary": "bad close summary", "card_versions": []string{c1.ID + "@4", c2.ID + "@4"},
		}, 409)
	}
	// A valid branch tip can still exclude one of the completed cards.
	runGitTest(t, started1.Workspace.Path, "reset", "--soft", commit1)
	f.call(coord1, "POST", p1+"/close", uuid.NewV4().String(), map[string]any{
		"revision": commit1, "verification": "missing card 1", "summary": "missing card summary", "card_versions": []string{c1.ID + "@4", c2.ID + "@4"},
	}, 409)
	// Closing with the restored tip must still succeed at the same card versions.
	runGitTest(t, started1.Workspace.Path, "reset", "--soft", commit2)
	closeKey1 := uuid.NewV4().String()
	closeBody1 := f.call(coord1, "POST", p1+"/close", closeKey1, map[string]any{
		"revision": commit2, "verification": "verified commit2", "summary": "verified commit2 summary", "card_versions": []string{c1.ID + "@4", c2.ID + "@4"},
	}, 200)

	// 4) Unready ("binding") workspace blocks revision-bearing move and close without unbound fallback.
	assertBindingWorkspaceBlocksMove(&f, createReq, repoDir, baseSHA, mainSHA)

	// 5) Worktree loss blocks retained-revision move->done and close, allows return->development,
	// and preserves exact byte-for-byte receipt replay for start/move/close even after loss.
	assertLostWorktreeAndReplay(&f, createReq, started1.Workspace.Path, p1, c1.ID, c2.ID, coord1, dev1, startKey1, startBody1, moveKey1, moveBody1, closeKey1, closeBody1, commit2)
}

func assertBindingWorkspaceBlocksMove(f *workAPI, createReq func(string) (domain.Request, app.RequestCredential), repoDir, baseSHA, mainSHA string) {
	f.t.Helper()
	rBinding, coordBinding := createReq("binding-only request")
	pBind := "/acp/v1/requests/" + rBinding.ID
	if _, _, err := f.store.PinRequestWorkspace(f.t.Context(), store.RequestWorkspace{
		RequestID:     rBinding.ID,
		ProjectRoot:   repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		BaseRevision:  baseSHA,
		Branch:        store.RequestWorkspaceBranchPrefix + rBinding.ID,
		WorktreePath:  filepath.Join(filepath.Dir(f.path)+".worktrees", rBinding.ID),
		State:         store.RequestWorkspaceBinding,
	}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.store.MutateRequest(f.t.Context(), store.RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: rBinding.ID}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		f.t.Fatal(err)
	}
	bindCard := workDecode[domain.RequestCard](f.t, f.call(coordBinding, "POST", pBind+"/cards", uuid.NewV4().String(), map[string]string{"title": "Unready"}, 200))
	devBind := workDecode[app.RequestCredential](f.t, f.call(f.owner, "GET", pBind+"/credentials/"+bindCard.ID, "", nil, 200))
	f.call(devBind, "POST", pBind+"/cards/"+bindCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, 200)
	f.call(devBind, "POST", pBind+"/cards/"+bindCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": mainSHA,
	}, 409)
}

func assertLostWorktreeAndReplay(f *workAPI, createReq func(string) (domain.Request, app.RequestCredential), wt1, p1, c1ID, c2ID string, coord1, dev1 app.RequestCredential, startKey1 string, startBody1 []byte, moveKey1 string, moveBody1 []byte, closeKey1 string, closeBody1 []byte, commit2 string) {
	f.t.Helper()
	rLost, coordLost := createReq("lost worktree request")
	pLost := "/acp/v1/requests/" + rLost.ID
	startedLost := workDecode[domain.Request](f.t, f.call(coordLost, "POST", pLost+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	cardLost := workDecode[domain.RequestCard](f.t, f.call(coordLost, "POST", pLost+"/cards", uuid.NewV4().String(), map[string]string{"title": "Lost card"}, 200))
	devLost := workDecode[app.RequestCredential](f.t, f.call(f.owner, "GET", pLost+"/credentials/"+cardLost.ID, "", nil, 200))
	f.call(devLost, "POST", pLost+"/cards/"+cardLost.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	lostSHA := commitWorktreeFile(f.t, startedLost.Workspace.Path, "lost.txt", "lost\n", "lost work")
	f.call(devLost, "POST", pLost+"/cards/"+cardLost.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": lostSHA}, 200)

	if err := os.RemoveAll(startedLost.Workspace.Path); err != nil {
		f.t.Fatal(err)
	}
	f.call(coordLost, "POST", pLost+"/cards/"+cardLost.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "accept without worktree",
	}, 409)
	f.call(coordLost, "POST", pLost+"/cards/"+cardLost.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 3, "reason": "return after worktree loss",
	}, 200)

	if err := os.RemoveAll(wt1); err != nil {
		f.t.Fatal(err)
	}
	if got := f.call(coord1, "POST", p1+"/start", startKey1, map[string]any{}, 200); !bytes.Equal(got, startBody1) {
		f.t.Fatal("start receipt replay differed after worktree removal")
	}
	if got := f.call(dev1, "POST", p1+"/cards/"+c1ID+"/transition", moveKey1, map[string]any{"state": "review", "expected_version": 2, "revision": commit2}, 200); !bytes.Equal(got, moveBody1) {
		f.t.Fatal("move receipt replay differed after worktree removal")
	}
	if got := f.call(coord1, "POST", p1+"/close", closeKey1, map[string]any{"revision": commit2, "verification": "verified commit2", "summary": "verified commit2 summary", "card_versions": []string{c1ID + "@4", c2ID + "@4"}}, 200); !bytes.Equal(got, closeBody1) {
		f.t.Fatal("close receipt replay differed after worktree removal")
	}
}

func TestRequestCardAcceptanceReturnFromDoneAndBypassProtection(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	var baseSHA string
	f.project, _, baseSHA = gitEventProject(t, f.store)

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Verify intermediate stages, SHA immutability, and done return",
	}, 200))
	// Explicitly exercise pre-v0.3.0 legacy return-from-done contract over HTTP.
	rawDB, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?", req.ID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	path := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Stage flow"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+card.ID, "", nil, 200))

	move := func(who app.RequestCredential, state string, ver int64, extra map[string]string, want int) domain.RequestCard {
		t.Helper()
		body := map[string]any{"state": state, "expected_version": ver}
		for k, v := range extra {
			body[k] = v
		}
		raw := f.call(who, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), body, want)
		if want != 200 {
			return domain.RequestCard{}
		}
		return workDecode[domain.RequestCard](t, raw)
	}

	// Coordinator cannot start or submit work.
	move(coord, "development", 1, map[string]string{"reason": "bypass start"}, 403)
	move(dev, "development", 1, nil, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "feature.txt", "v1\n", "first submission")
	move(coord, "review", 2, map[string]string{"reason": "bypass submit", "revision": sha1}, 403)
	card = move(dev, "review", 2, map[string]string{"revision": sha1}, 200)

	// Git tip reset removes sha1 from (base, tip], blocking coordinator acceptance until restored.
	runGitTest(t, started.Workspace.Path, "reset", "--hard", baseSHA)
	move(coord, "testing", 3, map[string]string{"reason": "enter testing"}, 409)
	move(coord, "done", 3, map[string]string{"reason": "accept missing commit"}, 409)
	runGitTest(t, started.Workspace.Path, "merge", "--ff-only", sha1)

	// Intermediate stages are coordinator-only and reject SHA substitution.
	shaFake := commitWorktreeFile(t, started.Workspace.Path, "extra.txt", "extra\n", "later commit")
	move(coord, "testing", 3, map[string]string{"reason": "swap", "revision": shaFake}, 409)
	card = move(coord, "testing", 3, map[string]string{"reason": "enter testing", "revision": sha1}, 200)
	move(dev, "pull_request", card.Version, map[string]string{"reason": "dev pr"}, 403)
	move(dev, "development", card.Version, nil, 403)

	// Return from testing -> development clears revision, then resubmit shaFake.
	card = move(coord, "development", card.Version, map[string]string{"reason": "needs revision during testing"}, 200)
	if card.Revision != "" || card.State != "development" {
		t.Fatalf("expected cleared revision after testing return: %+v", card)
	}
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "feature.txt", "v2\n", "second submission")
	move(dev, "review", card.Version, map[string]string{"revision": sha1}, 409)
	card = move(dev, "review", card.Version, map[string]string{"revision": sha2}, 200)

	// Walk full coordinator acceptance graph to done.
	card = move(coord, "testing", card.Version, map[string]string{"reason": "testing"}, 200)
	card = move(coord, "pull_request", card.Version, map[string]string{"reason": "pr check"}, 200)
	card = move(coord, "release", card.Version, map[string]string{"reason": "release check"}, 200)
	move(coord, "done", card.Version, map[string]string{"reason": "swap", "revision": sha1}, 409)
	card = move(coord, "done", card.Version, map[string]string{"reason": "accepted"}, 200)
	if card.Revision != sha2 {
		t.Fatalf("expected sha2 preserved at done, got %s", card.Revision)
	}

	// Return from done -> development clears revision and blocks close until resubmitted and accepted.
	card = move(coord, "development", card.Version, map[string]string{"reason": "revmux found defect"}, 200)
	if card.Revision != "" || card.State != "development" {
		t.Fatalf("expected cleared revision after done return: %+v", card)
	}
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "stale close", "summary": "stale close summary", "card_versions": []string{card.ID + "@" + strconv.FormatInt(card.Version, 10)},
	}, 409)

	sha3 := commitWorktreeFile(t, started.Workspace.Path, "feature.txt", "v3\n", "third submission")
	card = move(dev, "review", card.Version, map[string]string{"revision": sha3}, 200)
	card = move(coord, "done", card.Version, map[string]string{"reason": "verified final fix"}, 200)
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha3, "verification": "verified sha3", "summary": "verified sha3 summary", "card_versions": []string{card.ID + "@" + strconv.FormatInt(card.Version, 10)},
	}, 200)

	// Returning a card from done after close is rejected.
	move(coord, "development", card.Version, map[string]string{"reason": "too late"}, 409)

	audit := workDecode[store.RequestPage](t, f.call(f.owner, "GET", path+"/cards/"+card.ID+"/transitions", "", nil, 200))
	if len(audit.Items) != 12 {
		t.Fatalf("expected 12 preserved transitions, got %d", len(audit.Items))
	}
}

func TestRequestBearerMustBeCanonicalAndDatabaseBound(t *testing.T) {
	s, h := fixture(t)
	const host = "127.0.0.1:7331"
	owner := "test-owner"
	handler := Protect(owner, host, h)
	id := uuid.NewV4().String()
	for _, auth := range []string{"test-owner", "bearer test-owner", "Bearer  test-owner", "Bearer " + app.NewRequestCredential(owner, uuid.NewV4().String(), id, "coordinator").Token} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Host = host
			r.Header.Set("Authorization", auth)
			if strings.Contains(auth, "Bearer ") {
				r.Header.Set("X-Artel-Participant", "coordinator")
			}
			handler.ServeHTTP(w, r)
		})
		request(t, h, "GET", "/acp/v1/requests/"+id, "", "", 401)
	}
	if _, err := s.RequestInstance(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRequestReviewHTTPContractVisibilityAndBoundaries(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	s, err := store.Open(t.Context(), f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.store = s
	t.Cleanup(func() {
		if f.store != nil {
			_ = f.store.Close()
		}
	})
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(t.Context(), f.store, WithRequestWorkspaces(ws)))
	var baseSHA string
	f.project, _, baseSHA = gitEventProject(t, f.store)

	rOpen, rOpenCreateKey, rOpenCreateBody := createHTTPRequestAndVerifyReviewVisibility(t, &f, baseSHA)

	// Unserviced project must reject request-review with 409 without creating pending rows.
	coordOpen := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rOpen.ID+"/credentials/coordinator", "", nil, 200))
	c1, c2, dev1, tip1 := prepareTwoDoneCardsHTTP(t, &f, rOpen.ID, coordOpen)
	f.call(coordOpen, "POST", "/acp/v1/requests/"+rOpen.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": tip1, "verification": "no worker configured", "card_versions": []string{c1.ID + "@3", c2.ID + "@3"},
	}, 409)

	// Enable trusted review policy and verify full HTTP contract across failed -> rework -> degraded -> retry -> passed -> close.
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 3}})
	exerciseReviewHTTPFlow(t, &f, ws, rOpen.ID, coordOpen, dev1, c1, c2, tip1)

	// Verify byte-exact replay of a pre-v13 WorkRequestReceipt without review_required.
	assertPreV13WorkRequestReceiptReplay(t, &f, rOpenCreateKey, rOpenCreateBody)
}

func createHTTPRequestAndVerifyReviewVisibility(t *testing.T, f *workAPI, baseSHA string) (domain.Request, string, string) {
	t.Helper()
	createBody := `{"project_id":"` + f.project + `","goal":"Review visibility & HTTP lifecycle","protocol_version":"review_flow_v1"}`
	createKey := uuid.NewV4().String()
	rOpen := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", createKey, map[string]string{
		"project_id": f.project, "goal": "Review visibility & HTTP lifecycle",
	}, 200))
	if rOpen.ReviewRequired {
		t.Fatalf("expected coordinator project request review_required=false, got true")
	}

	// Switch project to revmux -> open todo request reflects review_required=true.
	pVer := int64(1)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{"review_mode": "revmux", "expected_version": pVer}, 200)
	pVer++
	if shown := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rOpen.ID, "", nil, 200)); !shown.ReviewRequired {
		t.Fatalf("expected open request to show review_required=true after mode upgrade")
	}
	if listed := listHTTPRequestsByID(t, f); !listed[rOpen.ID].ReviewRequired {
		t.Fatalf("expected list to show review_required=true for open request")
	}

	// Start request -> latches review_required=1; downgrading project keeps review_required=true.
	coordOpen := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rOpen.ID+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coordOpen, "POST", "/acp/v1/requests/"+rOpen.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	if !started.ReviewRequired || started.Workspace == nil || started.Workspace.BaseRevision != baseSHA {
		t.Fatalf("expected latched review_required=true on start: %+v", started)
	}
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{"review_mode": "coordinator", "expected_version": pVer}, 200)
	pVer++
	if shown := workDecode[domain.Request](t, f.call(coordOpen, "GET", "/acp/v1/requests/"+rOpen.ID, "", nil, 200)); !shown.ReviewRequired {
		t.Fatalf("expected latched review_required=true after project downgrade")
	}

	// A request created and closed under coordinator mode retains review_required=false even if project upgrades later.
	rClosed := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Coordinator only request",
	}, 200))
	coordClosed := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rClosed.ID+"/credentials/coordinator", "", nil, 200))
	startedClosed := workDecode[domain.Request](t, f.call(coordClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	cardClosed := workDecode[domain.RequestCard](t, f.call(coordClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "Quick"}, 200))
	devClosed := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rClosed.ID+"/credentials/"+cardClosed.ID, "", nil, 200))
	f.call(devClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/cards/"+cardClosed.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	closedSHA := commitWorktreeFile(t, startedClosed.Workspace.Path, "quick.txt", "ok\n", "quick")
	f.call(devClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/cards/"+cardClosed.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": closedSHA}, 200)
	f.call(coordClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/cards/"+cardClosed.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)
	closedRes := workDecode[domain.Request](t, f.call(coordClosed, "POST", "/acp/v1/requests/"+rClosed.ID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": closedSHA, "verification": "verified", "summary": "quick summary",
	}, 200))
	if closedRes.ReviewRequired {
		t.Fatalf("expected closed coordinator request review_required=false")
	}
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{"review_mode": "revmux", "expected_version": pVer}, 200)
	if shown := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+rClosed.ID, "", nil, 200)); shown.ReviewRequired {
		t.Fatalf("expected closed coordinator request to stay review_required=false after upgrade")
	}
	if listed := listHTTPRequestsByID(t, f); listed[rClosed.ID].ReviewRequired || !listed[rOpen.ID].ReviewRequired {
		t.Fatalf("unexpected list review_required values: closed=%v open=%v", listed[rClosed.ID].ReviewRequired, listed[rOpen.ID].ReviewRequired)
	}
	return rOpen, createKey, createBody
}

func listHTTPRequestsByID(t *testing.T, f *workAPI) map[string]domain.Request {
	t.Helper()
	page := workDecode[store.RequestPage](t, f.call(f.owner, "GET", "/acp/v1/requests?project_id="+f.project, "", nil, 200))
	out := make(map[string]domain.Request, len(page.Items))
	for _, raw := range page.Items {
		r := workDecode[domain.Request](t, raw)
		out[r.ID] = r
	}
	return out
}

func prepareTwoDoneCardsHTTP(t *testing.T, f *workAPI, reqID string, coord app.RequestCredential) (domain.RequestCard, domain.RequestCard, app.RequestCredential, string) {
	t.Helper()
	path := "/acp/v1/requests/" + reqID
	shown := workDecode[domain.Request](t, f.call(coord, "GET", path, "", nil, 200))
	c1 := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Part 1"}, 200))
	c2 := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]any{"title": "Part 2", "depends_on": []string{c1.ID}}, 200))
	dev1 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+c1.ID, "", nil, 200))
	dev2 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+c2.ID, "", nil, 200))

	f.call(dev1, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, shown.Workspace.Path, "p1.txt", "buggy\n", "part 1")
	f.call(dev1, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	c1 = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok 1"}, 200))

	f.call(dev2, "POST", path+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha2 := commitWorktreeFile(t, shown.Workspace.Path, "p2.txt", "ok\n", "part 2")
	f.call(dev2, "POST", path+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha2}, 200)
	c2 = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok 2"}, 200))

	tip := commitWorktreeFile(t, shown.Workspace.Path, "integrated.txt", "merged\n", "integration")
	return c1, c2, dev1, tip
}

func exerciseReviewHTTPFlow(t *testing.T, f *workAPI, _ *app.RequestWorkspaces, reqID string, coord, dev1 app.RequestCredential, c1, c2 domain.RequestCard, tip1 string) {
	t.Helper()
	path := "/acp/v1/requests/" + reqID
	reviewsPath := path + "/reviews"
	cardVersions := []string{c1.ID + "@4", c2.ID + "@4"}

	assertReviewAuthAndValidationHTTP(t, f, reviewsPath, coord, dev1, tip1, cardVersions)
	submitFailedHTTPReviewRound(t, f, reviewsPath, coord, tip1, cardVersions)
	c1, tip2, cardVersions2 := reworkCardForConfirmHTTPReview(t, f, path, coord, dev1, c1, c2)
	rv2 := submitDegradedConfirmHTTPReview(t, f, reviewsPath, coord, tip2, cardVersions2)
	retryDegradedAndCloseHTTPReview(t, f, path, reviewsPath, coord, tip2, cardVersions2, rv2.ID)
	_ = c1
}

func assertReviewAuthAndValidationHTTP(t *testing.T, f *workAPI, reviewsPath string, coord, dev1 app.RequestCredential, tip1 string, cardVersions []string) {
	t.Helper()
	f.call(f.owner, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{"revision": tip1, "verification": "v", "card_versions": cardVersions}, 403)
	f.call(dev1, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{"revision": tip1, "verification": "v", "card_versions": cardVersions}, 403)
	f.call(dev1, "GET", reviewsPath, "", nil, 403)
	f.call(dev1, "GET", reviewsPath+"/"+uuid.NewV4().String(), "", nil, 403)
	f.call(coord, "GET", reviewsPath+"/not-a-uuid", "", nil, 400)
	f.call(coord, "GET", reviewsPath+"/"+uuid.NewV4().String(), "", nil, 404)
	f.call(coord, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{"revision": tip1, "verification": "missing versions"}, 409)
}

func submitFailedHTTPReviewRound(t *testing.T, f *workAPI, reviewsPath string, coord app.RequestCredential, tip1 string, cardVersions []string) {
	t.Helper()
	reqKey1 := uuid.NewV4().String()
	reqPayload1 := map[string]any{"revision": tip1, "verification": "integrated scenario", "card_versions": cardVersions}
	raw1 := f.call(coord, "POST", reviewsPath, reqKey1, reqPayload1, 200)
	if replay := f.call(coord, "POST", reviewsPath, reqKey1, reqPayload1, 200); !bytes.Equal(raw1, replay) {
		t.Fatalf("expected byte-exact request-review replay")
	}
	f.call(coord, "POST", reviewsPath, reqKey1, map[string]any{"revision": tip1, "verification": "changed", "card_versions": cardVersions}, 409)
	rv1 := workDecode[domain.RequestReview](t, raw1)
	if rv1.Round != 1 || rv1.Profile != "hybrid" || rv1.State != domain.RequestReviewPending {
		t.Fatalf("unexpected round 1: %+v", rv1)
	}
	claimed1, err := f.store.ClaimReview(t.Context(), f.project, 3)
	if err != nil || claimed1 == nil {
		t.Fatalf("ClaimReview 1: %+v %v", claimed1, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(t.Context(), claimed1, store.ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID: "m1", File: "p1.txt", Line: 1, EndLine: 1, Severity: "major", Confidence: 95,
			Title: "Bug in p1", Body: "Needs fix", Fix: "Write fixed", Verdict: "confirmed", Reason: "verified",
			Sources: []string{"reviewer"}, Lenses: []string{"bugs"},
		}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	gotOwner1 := workDecode[domain.RequestReview](t, f.call(f.owner, "GET", reviewsPath+"/"+rv1.ID, "", nil, 200))
	if gotOwner1.State != domain.RequestReviewFailed || len(gotOwner1.Findings) != 1 || gotOwner1.Findings[0].Severity != "major" {
		t.Fatalf("unexpected owner review read: %+v", gotOwner1)
	}
}

func reworkCardForConfirmHTTPReview(t *testing.T, f *workAPI, path string, coord, dev1 app.RequestCredential, c1, c2 domain.RequestCard) (domain.RequestCard, string, []string) {
	t.Helper()
	c1 = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": c1.Version, "reason": "Fix major finding m1",
	}, 200))
	if c1.Revision != "" || c1.State != "review" || c1.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected cleared revision on rework: %+v", c1)
	}
	shown := workDecode[domain.Request](t, f.call(coord, "GET", path, "", nil, 200))
	tip2 := commitWorktreeFile(t, shown.Workspace.Path, "p1.txt", "fixed\n", "fix p1")
	c1 = workDecode[domain.RequestCard](t, f.call(dev1, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": c1.Version, "revision": tip2,
	}, 200))
	c1 = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": c1.Version, "reason": "verified fix",
	}, 200))
	// Dependent c2 was invalidated when c1 was reworked; re-verify and re-accept it on the updated base.
	c2 = workDecode[domain.RequestCard](t, f.call(coord, "GET", path+"/cards/"+c2.ID, "", nil, 200))
	c2 = workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": c2.Version, "reason": "re-verified after c1 fix",
	}, 200))
	return c1, tip2, []string{c1.ID + "@" + strconv.FormatInt(c1.Version, 10), c2.ID + "@" + strconv.FormatInt(c2.Version, 10)}
}

func submitDegradedConfirmHTTPReview(t *testing.T, f *workAPI, reviewsPath string, coord app.RequestCredential, tip2 string, cardVersions2 []string) domain.RequestReview {
	t.Helper()
	rv2 := workDecode[domain.RequestReview](t, f.call(coord, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "re-verified after fix", "card_versions": cardVersions2,
	}, 200))
	if rv2.Round != 2 || rv2.Profile != "hybrid-final" {
		t.Fatalf("expected round 2 hybrid-final, got %+v", rv2)
	}
	claimed2, err := f.store.ClaimReview(t.Context(), f.project, 3)
	if err != nil || claimed2 == nil {
		t.Fatalf("ClaimReview 2: %+v %v", claimed2, err)
	}
	exit0 := 0
	if _, err := f.store.FinishReview(t.Context(), claimed2, store.ReviewFinish{
		State:      domain.RequestReviewDegraded,
		ExitCode:   &exit0,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
		StopReason: "degraded sources",
	}, 3); err != nil {
		t.Fatal(err)
	}
	return rv2
}

func retryDegradedAndCloseHTTPReview(t *testing.T, f *workAPI, path, reviewsPath string, coord app.RequestCredential, tip2 string, cardVersions2 []string, degradedID string) {
	t.Helper()
	f.call(coord, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "blind retry", "card_versions": cardVersions2,
	}, 409)
	rv3 := workDecode[domain.RequestReview](t, f.call(coord, "POST", reviewsPath, uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "explicit retry", "card_versions": cardVersions2, "retry_of": degradedID,
	}, 200))
	if rv3.Round != 3 || rv3.RetryOf != degradedID || rv3.Profile != "hybrid-final" {
		t.Fatalf("unexpected retry review: %+v", rv3)
	}
	claimed3, err := f.store.ClaimReview(t.Context(), f.project, 3)
	if err != nil || claimed3 == nil {
		t.Fatalf("ClaimReview 3: %+v %v", claimed3, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(t.Context(), claimed3, store.ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   &exit1,
		GatePassed: true,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}
	page1 := workDecode[store.RequestPage](t, f.call(coord, "GET", reviewsPath+"?limit=2", "", nil, 200))
	if len(page1.Items) != 2 || page1.NextAfter == 0 {
		t.Fatalf("unexpected page 1: %+v", page1)
	}
	page2 := workDecode[store.RequestPage](t, f.call(f.owner, "GET", reviewsPath+"?after="+strconv.FormatInt(page1.NextAfter, 10)+"&limit=2", "", nil, 200))
	if len(page2.Items) != 1 || page2.NextAfter != 0 {
		t.Fatalf("unexpected page 2: %+v", page2)
	}
	closed := workDecode[domain.Request](t, f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": tip2, "verification": "verified after hybrid-final", "summary": "verified after hybrid-final summary", "card_versions": cardVersions2,
	}, 200))
	if !closed.ReviewRequired || closed.Result == nil || closed.Result.Revision != tip2 {
		t.Fatalf("unexpected closed request: %+v", closed)
	}
}

func assertPreV13WorkRequestReceiptReplay(t *testing.T, f *workAPI, key, rawBody string) {
	t.Helper()
	var reqMap map[string]any
	replayBefore := f.call(f.owner, "POST", "/acp/v1/requests", key, map[string]string{
		"project_id": f.project, "goal": "Review visibility & HTTP lifecycle",
	}, 200)
	if err := json.Unmarshal(replayBefore, &reqMap); err != nil {
		t.Fatal(err)
	}
	delete(reqMap, "review_required")
	stripped, err := json.Marshal(reqMap)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store = nil
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE mutation_receipts SET body=? WHERE key=?", stripped, key); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	got := f.call(f.owner, "POST", "/acp/v1/requests", key, json.RawMessage(rawBody), 200)
	if !bytes.Equal(got, stripped) {
		t.Fatalf("expected byte-exact pre-v13 WorkRequestReceipt replay, got %s", got)
	}
}

func TestRequestCloseSummaryAPIAndLegacyContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() {
		if f.store != nil {
			_ = f.store.Close()
		}
	})
	f.project, _, _ = gitEventProject(t, f.store)

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Собрать понятный итог для владельца",
	}, 200))
	path := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "Work"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+card.ID, "", nil, 200))
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha := commitWorktreeFile(t, started.Workspace.Path, "summary.txt", "ok\n", "work")
	f.call(dev, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha}, 200)
	f.call(coord, "POST", path+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	// request-review does not accept summary.
	f.call(coord, "POST", path+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok", "summary": "not allowed on request-review",
	}, 400)

	// Negative close validation: missing, whitespace, oversized multi-byte UTF-8, and non-coordinator actors.
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok",
	}, 400)
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok", "summary": "  \n\t ",
	}, 400)
	f.call(coord, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok", "summary": strings.Repeat("ж", 4097),
	}, 400)
	f.call(f.owner, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok", "summary": "owner forbidden",
	}, 403)
	f.call(dev, "POST", path+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha, "verification": "ok", "summary": "dev forbidden",
	}, 403)

	// Valid close persists verbatim summary, enforces idempotency key mismatch, and replays identically.
	wantSummary := "Что изменилось: добавлен обязательный итог.\nКак проверить: artelctl requests result."
	closeKey := uuid.NewV4().String()
	closePayload := map[string]any{"revision": sha, "verification": "make lint test", "summary": wantSummary}
	closedRaw := f.call(coord, "POST", path+"/close", closeKey, closePayload, 200)
	f.call(coord, "POST", path+"/close", closeKey, map[string]any{
		"revision": sha, "verification": "make lint test", "summary": "Изменённый итог",
	}, 409)
	if replay := f.call(coord, "POST", path+"/close", closeKey, closePayload, 200); !bytes.Equal(replay, closedRaw) {
		t.Fatalf("close replay mismatch: %s vs %s", replay, closedRaw)
	}

	f.reopen()
	shown := workDecode[domain.Request](t, f.call(f.owner, "GET", path, "", nil, 200))
	if shown.Result == nil || shown.Result.Summary != wantSummary {
		t.Fatalf("unexpected shown summary after reopen: %+v", shown.Result)
	}
	outcome := workDecode[domain.RequestOutcome](t, f.call(f.owner, "GET", path+"/result", "", nil, 200))
	if outcome.Result == nil || outcome.Result.Summary != wantSummary {
		t.Fatalf("unexpected outcome summary after reopen: %+v", outcome.Result)
	}

	// Legacy closed record without summary continues to pass OpenAPI validation on show, result, and list.
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store = nil
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.result.summary') WHERE id=?", req.ID); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	legacyShowRaw := f.call(f.owner, "GET", path, "", nil, 200)
	legacyResultRaw := f.call(f.owner, "GET", path+"/result", "", nil, 200)
	legacyListRaw := f.call(f.owner, "GET", "/acp/v1/requests?project_id="+f.project, "", nil, 200)
	for _, raw := range [][]byte{legacyShowRaw, legacyResultRaw, legacyListRaw} {
		if bytes.Contains(raw, []byte(`"summary"`)) {
			t.Fatalf("expected legacy response to omit summary, got %s", raw)
		}
	}
}

func TestClaimScopedCredentialRejectedAfterAttemptEndsOrRetries(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: strings.Repeat("b", 64)}}
	f.reopen()
	defer func() { _ = f.store.Close() }()
	f.project, _, _ = gitEventProject(t, f.store)
	f.store.SetACPSetupRetryPolicy(store.ACPSetupRetryPolicy{MaxRetries: 2, BaseDelay: 0})

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project,
		"goal":       "verify claim-scoped credentials",
	}, 200))
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	path := "/acp/v1/requests/" + req.ID

	// Claim 1 in phase='setup' (before StartACPPrompt): reads, writes, and replays MUST be rejected (HTTP 401).
	c1, err := f.store.ClaimACP(t.Context(), f.project)
	if err != nil || c1 == nil {
		t.Fatalf("claim 1: %+v %v", c1, err)
	}
	cred1 := app.NewClaimCredential(f.owner.Token, instance, req.ID, domain.Coordinator, c1.Claim)
	f.call(cred1, "GET", path, "", nil, 401)
	f.call(cred1, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 401)
	f.call(cred1, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "too early"}, 401)

	// Owner token must never accept X-Artel-Claim.
	badOwner := app.RequestCredential{Token: f.owner.Token, Claim: c1.Claim}
	f.call(badOwner, "GET", path, "", nil, 401)

	// Attempt 1 fails transiently during setup -> claim 1 stays revoked.
	if err := f.store.FinishACPWithObservation(t.Context(), c1, "invalid or interrupted ACP exchange", store.ACPTurnFinish{
		FailureKind:    "init",
		SetupRetryable: true,
	}); err != nil {
		t.Fatal(err)
	}
	f.call(cred1, "GET", path, "", nil, 401)
	f.call(cred1, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 401)
	// Stripping X-Artel-Claim must still fail because HMAC domain differs from manual participant tokens.
	stripped := app.RequestCredential{RequestID: req.ID, Participant: domain.Coordinator, Token: cred1.Token}
	f.call(stripped, "GET", path, "", nil, 401)

	// Claim 2 in phase='setup' is also rejected until StartACPPrompt commits phase='running'.
	c2, err := f.store.ClaimACP(t.Context(), f.project)
	if err != nil || c2 == nil || c2.Claim == c1.Claim {
		t.Fatalf("claim 2: %+v %v", c2, err)
	}
	cred2 := app.NewClaimCredential(f.owner.Token, instance, req.ID, domain.Coordinator, c2.Claim)
	f.call(cred1, "GET", path, "", nil, 401)
	f.call(cred2, "GET", path, "", nil, 401)
	if err := f.store.StartACPPrompt(t.Context(), c2, "sess-2", "prof-2"); err != nil {
		t.Fatal(err)
	}
	// Once phase='running', cred2 reads, writes, and replays succeed while cred1 stays rejected.
	f.call(cred1, "GET", path, "", nil, 401)
	f.call(cred2, "GET", path, "", nil, 200)
	startKey := uuid.NewV4().String()
	startRaw := f.call(cred2, "POST", path+"/start", startKey, map[string]any{}, 200)
	if replay := f.call(cred2, "POST", path+"/start", startKey, map[string]any{}, 200); !bytes.Equal(replay, startRaw) {
		t.Fatalf("running claim replay mismatch: %s vs %s", replay, startRaw)
	}
	f.call(cred2, "POST", path+"/cards", uuid.NewV4().String(), map[string]string{"title": "card 1"}, 200)
	if err := f.store.FinishACP(t.Context(), c2, ""); err != nil {
		t.Fatal(err)
	}
	// Once attempt 2 finishes, cred2 is revoked for reads, writes, AND receipt replays.
	f.call(cred2, "GET", path, "", nil, 401)
	f.call(cred2, "POST", path+"/start", startKey, map[string]any{}, 401)
	f.call(cred2, "POST", path+"/channel", uuid.NewV4().String(), map[string]string{"recipient": "owner", "text": "stale"}, 401)

	// Manual owner-issued participant credential remains valid for explicit manual replay/reads.
	manualCoord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	if replay := f.call(manualCoord, "POST", path+"/start", startKey, map[string]any{}, 200); !bytes.Equal(replay, startRaw) {
		t.Fatalf("manual credential replay mismatch across Claim omission: %s vs %s", replay, startRaw)
	}
}

func TestRequestPlanningConsultationAPIContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": f.project, "goal": "Complex change requiring pre-implementation planning consultation",
	}, 200))
	path := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/coordinator", "", nil, 200))
	f.call(coord, "POST", path+"/start", uuid.NewV4().String(), map[string]any{}, 200)

	// Direct card omits consultation; consultation card sets consultation="pending".
	direct := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Direct card",
	}, 200))
	if direct.Consultation != "" {
		t.Fatalf("expected direct card without consultation, got %+v", direct)
	}
	consult := workDecode[domain.RequestCard](t, f.call(coord, "POST", path+"/cards", uuid.NewV4().String(), map[string]any{
		"title":        "Initial design",
		"depends_on":   []string{direct.ID},
		"consultation": true,
	}, 200))
	if consult.State != "planned" || consult.Consultation != domain.CardConsultationPending || consult.Version != 1 {
		t.Fatalf("unexpected consultation card: %+v", consult)
	}
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+consult.ID, "", nil, 200))
	directDev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", path+"/credentials/"+direct.ID, "", nil, 200))

	// Developer cannot start development while consultation is pending, and neither developer nor owner can approve.
	f.call(dev, "POST", path+"/cards/"+consult.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, 409)
	f.call(dev, "POST", path+"/cards/"+consult.ID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "self approve",
	}, 403)
	f.call(f.owner, "POST", path+"/cards/"+consult.ID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "owner approve",
	}, 403)

	assertPrematureConsultationApprovalsRejected(t, &f, path, coord, dev, directDev, consult.ID)

	// After the consultation exchange completes and the developer's turn finishes,
	// coordinator approves with updated title, clearing depends_on to [] (empty vs omitted hash check).
	approveKey := uuid.NewV4().String()
	approveRaw := f.call(coord, "POST", path+"/cards/"+consult.ID+"/approve", approveKey, map[string]any{
		"expected_version": 1,
		"title":            "Revised design after consultation",
		"depends_on":       []string{},
		"reason":           "Applied developer feedback and removed unneeded dependency",
	}, 200)
	approved := workDecode[domain.RequestCard](t, approveRaw)
	if approved.Title != "Revised design after consultation" || approved.Consultation != domain.CardConsultationResolved || approved.Version != 2 || len(approved.DependsOn) != 0 {
		t.Fatalf("unexpected approved card: %+v", approved)
	}
	assertApproveReplayAndTransition(t, &f, path, coord, dev, consult.ID, approveKey, approveRaw)
}

func assertPrematureConsultationApprovalsRejected(t *testing.T, f *workAPI, path string, coord, dev, directDev app.RequestCredential, cardID string) {
	t.Helper()
	// Premature approval checks: no messages, wrong order (dev message before coord question),
	// question-only without reply, and reply from a different card must all fail with 409
	// without changing version or recording transitions.
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "no exchange",
	}, 409)
	f.call(dev, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "unsolicited message before question",
	}, 200)
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "reply predates question",
	}, 409)
	f.call(coord, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": cardID, "text": "Goal/constraints/hypothesis and risk question",
	}, 200)
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "same turn after question only",
	}, 409)
	f.call(directDev, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "foreign card reply after question",
	}, 200)
	f.call(dev, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.RequestOwner, "text": "note to owner instead of coordinator",
	}, 200)
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "foreign or non-coordinator reply",
	}, 409)

	// Run coordinator turn sending the addressed consultation question; same-turn approve must fail (409).
	coordClaim, err := f.store.ClaimACP(t.Context(), f.project)
	if err != nil || coordClaim == nil || coordClaim.Participant != domain.Coordinator {
		t.Fatalf("claim coordinator: %+v %v", coordClaim, err)
	}
	if err := f.store.StartACPPrompt(t.Context(), coordClaim, "coord-sess", "coord-prof"); err != nil {
		t.Fatal(err)
	}
	f.call(coord, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": cardID, "text": "Follow-up consultation question",
	}, 200)
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "same turn after follow-up question only",
	}, 409)
	if err := f.store.FinishACP(t.Context(), coordClaim, ""); err != nil {
		t.Fatal(err)
	}
	assertPendingCardUnchanged(t, f, path, cardID)

	// Claim and run the developer's consultation turn; approval MUST stay rejected (409)
	// while the consultation turn is active even after the developer posts its reply.
	devClaim, err := f.store.ClaimACP(t.Context(), f.project)
	if err != nil || devClaim == nil || devClaim.Participant != cardID {
		t.Fatalf("expected consult card claim via directed message, got %+v %v", devClaim, err)
	}
	if err := f.store.StartACPPrompt(t.Context(), devClaim, "dev-sess", "dev-prof"); err != nil {
		t.Fatal(err)
	}
	f.call(dev, "POST", path+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "Grounded proposal after inspecting repository",
	}, 200)
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "premature approval during active consultation turn",
	}, 409)
	assertPendingCardUnchanged(t, f, path, cardID)
	if err := f.store.FinishACP(t.Context(), devClaim, ""); err != nil {
		t.Fatal(err)
	}
}

func assertApproveReplayAndTransition(t *testing.T, f *workAPI, path string, coord, dev app.RequestCredential, cardID, approveKey string, approveRaw []byte) {
	t.Helper()
	// Exact idempotent replay succeeds; reusing key with omitted depends_on conflicts.
	if replay := f.call(coord, "POST", path+"/cards/"+cardID+"/approve", approveKey, map[string]any{
		"expected_version": 1,
		"title":            "Revised design after consultation",
		"depends_on":       []string{},
		"reason":           "Applied developer feedback and removed unneeded dependency",
	}, 200); !bytes.Equal(replay, approveRaw) {
		t.Fatalf("approve replay mismatch: %s vs %s", replay, approveRaw)
	}
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", approveKey, map[string]any{
		"expected_version": 1,
		"title":            "Revised design after consultation",
		"reason":           "Applied developer feedback and removed unneeded dependency",
	}, 409)
	// Second approval with new key is rejected.
	f.call(coord, "POST", path+"/cards/"+cardID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 2, "reason": "duplicate",
	}, 409)

	// Transition history records planned->planned coordinator approval with reason.
	trPage := workDecode[store.RequestPage](t, f.call(f.owner, "GET", path+"/cards/"+cardID+"/transitions", "", nil, 200))
	if len(trPage.Items) != 1 {
		t.Fatalf("expected 1 transition, got %+v", trPage)
	}
	tr := workDecode[domain.CardTransition](t, trPage.Items[0])
	if tr.From != "planned" || tr.To != "planned" || tr.Author != domain.Coordinator || tr.Version != 2 || tr.Reason == "" {
		t.Fatalf("unexpected approval transition: %+v", tr)
	}

	// Now developer can move planned -> development at version 2, and approve replay still works.
	moved := workDecode[domain.RequestCard](t, f.call(dev, "POST", path+"/cards/"+cardID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 2,
	}, 200))
	if moved.State != "development" || moved.Version != 3 || moved.Consultation != domain.CardConsultationResolved {
		t.Fatalf("unexpected moved card: %+v", moved)
	}
	if replay := f.call(coord, "POST", path+"/cards/"+cardID+"/approve", approveKey, map[string]any{
		"expected_version": 1,
		"title":            "Revised design after consultation",
		"depends_on":       []string{},
		"reason":           "Applied developer feedback and removed unneeded dependency",
	}, 200); !bytes.Equal(replay, approveRaw) {
		t.Fatalf("approve replay after development start mismatch: %s vs %s", replay, approveRaw)
	}
}

func assertPendingCardUnchanged(t *testing.T, f *workAPI, path, cardID string) {
	t.Helper()
	cur := workDecode[domain.RequestCard](t, f.call(f.owner, "GET", path+"/cards/"+cardID, "", nil, 200))
	if cur.State != "planned" || cur.Consultation != domain.CardConsultationPending || cur.Version != 1 {
		t.Fatalf("premature approve mutated card: %+v", cur)
	}
	trs := workDecode[store.RequestPage](t, f.call(f.owner, "GET", path+"/cards/"+cardID+"/transitions", "", nil, 200))
	if len(trs.Items) != 0 {
		t.Fatalf("premature approve recorded transitions: %+v", trs)
	}
}

func callRawProtected(t *testing.T, handler http.Handler, who *app.RequestCredential, method, path, key string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, reader)
	req.Host = "127.0.0.1:7331"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if who != nil {
		req.Header.Set("Authorization", "Bearer "+who.Token)
		if who.Participant != "" {
			req.Header.Set("X-Artel-Participant", who.Participant)
		}
		if who.Claim != "" {
			req.Header.Set("X-Artel-Claim", who.Claim)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertRemovedEpicRoutesStatus(t *testing.T, f *workAPI, projectID, reqID string, grant app.RequestCredential) {
	t.Helper()
	goalID := uuid.NewV4().String()
	routes := []struct {
		who    app.RequestCredential
		method string
		path   string
		body   any
	}{
		{f.owner, http.MethodPost, "/acp/v1/projects/" + projectID + "/epic-goals", map[string]any{"brief": "Old epic"}},
		{f.owner, http.MethodGet, "/acp/v1/projects/" + projectID + "/epic-goals/" + goalID, nil},
		{f.owner, http.MethodPost, "/acp/v1/projects/" + projectID + "/epic-goals/" + goalID + "/proposals", map[string]any{"expected_version": 0}},
		{f.owner, http.MethodPost, "/acp/v1/projects/" + projectID + "/epic-goals/" + goalID + "/decisions", map[string]any{"expected_version": 1, "decision": "approved"}},
		{f.owner, http.MethodPost, "/acp/v1/projects/" + projectID + "/epic-goals/" + goalID + "/research", map[string]any{"expected_version": 0}},
		{grant, http.MethodPost, "/acp/v1/requests/" + reqID + "/epic-channel", map[string]any{"text": "Decision"}},
		{grant, http.MethodGet, "/acp/v1/requests/" + reqID + "/epic-channel", nil},
		{grant, http.MethodPost, "/acp/v1/requests/" + reqID + "/epic-channel/ack", map[string]any{"through_seq": 1}},
		{f.owner, http.MethodGet, "/v1/kanban/goals", nil},
	}
	for _, tc := range routes {
		key := ""
		if tc.method == http.MethodPost {
			key = uuid.NewV4().String()
		}
		unauth := callRawProtected(t, f.handler, nil, tc.method, tc.path, key, tc.body)
		if unauth.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth: status=%d want=401 body=%s", tc.method, tc.path, unauth.Code, unauth.Body.String())
		}
		authed := callRawProtected(t, f.handler, &tc.who, tc.method, tc.path, key, tc.body)
		if authed.Code != http.StatusNotFound {
			t.Fatalf("%s %s with auth: status=%d want=404 body=%s", tc.method, tc.path, authed.Code, authed.Body.String())
		}
	}
	// Legacy goal_id query parameter on /v1/kanban/tasks must be explicitly rejected with 400 invalid_request.
	kanbanBad := callRawProtected(t, f.handler, &f.owner, http.MethodGet, "/v1/kanban/tasks?goal_id="+goalID, "", nil)
	if kanbanBad.Code != http.StatusBadRequest || decodeRawErrorMap(t, kanbanBad.Body.Bytes())["code"] != "invalid_request" {
		t.Fatalf("GET /v1/kanban/tasks?goal_id=...: status=%d want=400 invalid_request body=%s", kanbanBad.Code, kanbanBad.Body.String())
	}
}

func assertRemovedEpicFieldsNoWriteOrWake(
	t *testing.T,
	f *workAPI,
	projectID string,
	reqTodo, reqWork domain.Request,
	c1, cConsult domain.RequestCard,
	coordTodo, coordWork, dev1 app.RequestCredential,
	baseSHA string,
) {
	t.Helper()
	todoPath := "/acp/v1/requests/" + reqTodo.ID
	workPath := "/acp/v1/requests/" + reqWork.ID

	// Reject epic_key on create without creating any request.
	f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": projectID, "goal": "Must not be created", "epic_key": "epic-15",
	}, http.StatusBadRequest)

	// Reject expected_epic_version on start, add-card, approve-card, move, save-plan, message, ask, request-review, close.
	f.call(coordTodo, http.MethodPost, todoPath+"/start", uuid.NewV4().String(), map[string]any{
		"expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Must not exist", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/cards/"+cConsult.ID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "Must not approve", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(dev1, http.MethodPost, workPath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1, "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/plan", uuid.NewV4().String(), map[string]any{
		"expected_version": 0, "text": "Must not save", "card_ids": []string{c1.ID}, "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(f.owner, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "Must not wake coordinator", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "owner", "text": "Must not post", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Q?", "scope": "s", "options": []string{"a", "b"}, "recommendation": "a", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": baseSHA, "verification": "v", "expected_epic_version": 1,
	}, http.StatusBadRequest)
	f.call(coordWork, http.MethodPost, workPath+"/close", uuid.NewV4().String(), map[string]any{
		"revision": baseSHA, "verification": "v", "summary": "s", "expected_epic_version": 1,
	}, http.StatusBadRequest)
}

func assertRemovedEpicRejectionLeftZeroSideEffects(
	t *testing.T,
	f *workAPI,
	projectID string,
	reqTodo, reqWork domain.Request,
	c1, cConsult domain.RequestCard,
	wantMsgCount, wantEventSeq int64,
) {
	t.Helper()
	workPath := "/acp/v1/requests/" + reqWork.ID
	if listed := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests?project_id="+projectID, "", nil, http.StatusOK)); len(listed.Items) != 2 {
		t.Fatalf("rejected epic calls created requests: got %d want 2", len(listed.Items))
	}
	if shownTodo := workDecode[domain.Request](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqTodo.ID, "", nil, http.StatusOK)); shownTodo.State != "todo" || shownTodo.Workspace != nil {
		t.Fatalf("rejected start mutated todo request: %+v", shownTodo)
	}
	if shownWork := workDecode[domain.Request](t, f.call(f.owner, http.MethodGet, workPath, "", nil, http.StatusOK)); shownWork.State != "in_progress" || shownWork.Result != nil {
		t.Fatalf("rejected close mutated in_progress request: %+v", shownWork)
	}
	if cards := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, workPath+"/cards", "", nil, http.StatusOK)); len(cards.Items) != 2 {
		t.Fatalf("rejected add-card mutated cards: got %d want 2", len(cards.Items))
	}
	if gotC1 := workDecode[domain.RequestCard](t, f.call(f.owner, http.MethodGet, workPath+"/cards/"+c1.ID, "", nil, http.StatusOK)); gotC1.State != "planned" || gotC1.Version != 1 {
		t.Fatalf("rejected move mutated c1: %+v", gotC1)
	}
	assertPendingCardUnchanged(t, f, workPath, cConsult.ID)
	if plan := workDecode[domain.RequestPlanView](t, f.call(f.owner, http.MethodGet, workPath+"/plan", "", nil, http.StatusOK)); plan.Current != nil {
		t.Fatalf("rejected save-plan recorded plan: %+v", plan)
	}
	if msgs := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, workPath+"/channel", "", nil, http.StatusOK)); int64(len(msgs.Items)) != wantMsgCount {
		t.Fatalf("rejected message mutated channel: got %d want %d", len(msgs.Items), wantMsgCount)
	}
	if decs := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, workPath+"/decisions", "", nil, http.StatusOK)); len(decs.Items) != 0 {
		t.Fatalf("rejected ask recorded decision: %+v", decs)
	}
	if revs := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, workPath+"/reviews", "", nil, http.StatusOK)); len(revs.Items) != 0 {
		t.Fatalf("rejected request-review recorded review: %+v", revs)
	}
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	evPage := workDecode[store.RequestEventPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/events?instance_id="+instance+"&after=0", "", nil, http.StatusOK))
	if int64(len(evPage.Events)) != wantEventSeq {
		t.Fatalf("rejected epic calls emitted request_events: got %d want %d", len(evPage.Events), wantEventSeq)
	}
	// None of the rejected operations may wake any idle participant.
	work, err := f.store.ClaimProjectWork(t.Context(), projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 16})
	if err != nil {
		t.Fatal(err)
	}
	if work != nil {
		t.Fatalf("rejected epic calls woke participant: %+v", work.Assignment)
	}
}

// Observable failure: an older HTTP client sending removed epic routes
// (including /v1/kanban/goals and epic research), legacy goal_id query filter,
// or removed fields (epic_key, expected_epic_version) could silently create an
// ordinary request, mutate cards or plans, post messages, or wake participants
// without its old preconditions, or bypass authentication on removed paths.
// Coverage gap: existing HTTP tests only validate current routes and fields and
// do not assert 401/404 for removed epic paths, 400 invalid for goal_id, or
// 400 with zero writes/wakes across create, save-plan, direct card mutations,
// and lifecycle routes.
func TestRemovedEpicHTTPRoutesAndFieldsRejectedWithoutSideEffects(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner-removed-epic"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	projectID, _, baseSHA := gitEventProject(t, f.store)

	// Create two requests: reqTodo stays todo; reqWork starts with a planned card
	// and a consultation-ready card, then all active turns finish so no work is queued.
	reqTodo := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": projectID, "goal": "Todo baseline",
	}, http.StatusOK))
	reqWork := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": projectID, "goal": "Work baseline",
	}, http.StatusOK))

	coordTodoAssign, grantCoordTodo := claimRunningAPIGrant(t, &f, projectID, reqTodo.ID, domain.Coordinator, "sess-todo-1")
	coordWorkAssign, grantCoordWork := claimRunningAPIGrant(t, &f, projectID, reqWork.ID, domain.Coordinator, "sess-work-1")

	workPath := "/acp/v1/requests/" + reqWork.ID
	f.call(grantCoordWork, http.MethodPost, workPath+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)
	c1 := workDecode[domain.RequestCard](t, f.call(grantCoordWork, http.MethodPost, workPath+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Direct card",
	}, http.StatusOK))
	cConsult := workDecode[domain.RequestCard](t, f.call(grantCoordWork, http.MethodPost, workPath+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Consult card", "consultation": true,
	}, http.StatusOK))
	f.call(grantCoordWork, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": cConsult.ID, "text": "Consult question",
	}, http.StatusOK)
	// Finish todo and work coordinator turns, and run dev turns so queue becomes empty.
	f.call(grantCoordTodo, http.MethodPost, "/acp/v1/requests/"+reqTodo.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "owner", "text": "idle todo",
	}, http.StatusOK)
	if err := f.store.FinishACP(t.Context(), coordTodoAssign, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishACP(t.Context(), coordWorkAssign, ""); err != nil {
		t.Fatal(err)
	}
	devConsultAssign, grantDevConsult := claimRunningAPIGrant(t, &f, projectID, reqWork.ID, cConsult.ID, "sess-dev-consult")
	f.call(grantDevConsult, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "Consult reply",
	}, http.StatusOK)
	if err := f.store.FinishACP(t.Context(), devConsultAssign, ""); err != nil {
		t.Fatal(err)
	}
	// Drain coordinator wake caused by consult reply and dev1 wake caused by add-card.
	coordDrain, grantCoordDrain := claimRunningAPIGrant(t, &f, projectID, reqWork.ID, domain.Coordinator, "sess-work-2")
	f.call(grantCoordDrain, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "owner", "text": "idle coord",
	}, http.StatusOK)
	if err := f.store.FinishACP(t.Context(), coordDrain, ""); err != nil {
		t.Fatal(err)
	}
	dev1Drain, grantDev1Drain := claimRunningAPIGrant(t, &f, projectID, reqWork.ID, c1.ID, "sess-dev1-1")
	f.call(grantDev1Drain, http.MethodPost, workPath+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": "owner", "text": "idle dev1",
	}, http.StatusOK)
	if err := f.store.FinishACP(t.Context(), dev1Drain, ""); err != nil {
		t.Fatal(err)
	}

	// Ensure queue is idle before negative checks.
	if pending, err := f.store.ClaimProjectWork(t.Context(), projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 16}); err != nil || pending != nil {
		t.Fatalf("expected idle queue before negative checks, got pending=%+v err=%v", pending, err)
	}

	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	baselineEvents := workDecode[store.RequestEventPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/events?instance_id="+instance+"&after=0", "", nil, http.StatusOK))
	baselineMsgs := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, workPath+"/channel", "", nil, http.StatusOK))

	staticCoordTodo := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqTodo.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	staticCoordWork := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, workPath+"/credentials/coordinator", "", nil, http.StatusOK))
	staticDev1 := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, workPath+"/credentials/"+c1.ID, "", nil, http.StatusOK))

	assertRemovedEpicRoutesStatus(t, &f, projectID, reqWork.ID, staticCoordWork)
	assertRemovedEpicFieldsNoWriteOrWake(t, &f, projectID, reqTodo, reqWork, c1, cConsult, staticCoordTodo, staticCoordWork, staticDev1, baseSHA)
	assertRemovedEpicRejectionLeftZeroSideEffects(t, &f, projectID, reqTodo, reqWork, c1, cConsult, int64(len(baselineMsgs.Items)), int64(len(baselineEvents.Events)))
}

// Observable failure: replaying a v34 start receipt containing epic_key over
// HTTP could violate the OpenAPI contract, leak epic_key into GET WorkRequest,
// fail to forbid epic_key in WorkRequest schema, or loosen additionalProperties.
func TestLegacyV34ReceiptReplayAndOpenAPIContract(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner"}}
	f.reopen()
	projectID, _, _ := gitEventProject(t, f.store)

	req := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": projectID, "goal": "V34 replay contract check",
	}, http.StatusOK))
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, http.StatusOK))

	startKey := uuid.NewV4().String()
	startBody := f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", startKey, map[string]any{}, http.StatusOK)

	// Simulate a pre-v35 database where both work_requests.record and the stored
	// start receipt carried a legacy epic_key, then reopen (upgrading v34->v35).
	var receiptObj map[string]any
	if err := json.Unmarshal(startBody, &receiptObj); err != nil {
		t.Fatal(err)
	}
	receiptObj["epic_key"] = "epic-v34-replay"
	v34ReceiptBytes, err := json.Marshal(receiptObj)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	// Compute the exact pre-v35 start payload hash independently of v35 store
	// hashing so any accidental change in request hash format fails replay.
	rawV34HashInput := `{"Target":{"Action":"start","Actor":"coordinator","RequestID":"` + req.ID + `","CardID":"","DecisionID":"","ReviewID":""},"Input":{}}`
	sum := sha256.Sum256([]byte(rawV34HashInput))
	v34StartHash := hex.EncodeToString(sum[:])

	var storedHash string
	if err := rawDB.QueryRowContext(t.Context(), "SELECT payload_hash FROM mutation_receipts WHERE key=?", startKey).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash != v34StartHash {
		t.Fatalf("start payload_hash drifted from v34 format: got %s want %s", storedHash, v34StartHash)
	}
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"UPDATE work_requests SET record=json_set(record,'$.epic_key','epic-v34-replay') WHERE id=?", []any{req.ID}},
		{"UPDATE mutation_receipts SET body=?, payload_hash=? WHERE key=?", []any{v34ReceiptBytes, v34StartHash, startKey}},
		{"DROP TABLE legacy_request_epic_keys", nil},
		{"PRAGMA user_version=34", nil},
	} {
		if _, err := rawDB.ExecContext(t.Context(), stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen API against the upgraded v35 store.
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	// Byte-exact replay of v34 start receipt with epic_key validates against WorkRequestReceipt.
	replayed := f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", startKey, map[string]any{}, http.StatusOK)
	if string(replayed) != string(v34ReceiptBytes) {
		t.Fatalf("HTTP v34 replay was not byte-identical:\ngot  %s\nwant %s", replayed, v34ReceiptBytes)
	}
	// Obsolete input field is still rejected even with the same Idempotency-Key.
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", startKey, map[string]any{
		"expected_epic_version": 1,
	}, http.StatusBadRequest)

	// Current GET WorkRequest omits epic_key and passes WorkRequest schema.
	shown := f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID, "", nil, http.StatusOK)
	if strings.Contains(string(shown), "epic_key") {
		t.Fatalf("GET /acp/v1/requests/{id} leaked legacy epic_key: %s", shown)
	}

	// Directly verify OpenAPI schema enforces WorkRequest forbids epic_key while
	// WorkRequestReceipt allows legacy epic_key and still rejects unknown fields.
	doc := contract(t)
	workReqSchema := doc.Components.Schemas["WorkRequest"].Value
	workReceiptSchema := doc.Components.Schemas["WorkRequestReceipt"].Value
	var objWithEpicKey map[string]any
	if err := json.Unmarshal(v34ReceiptBytes, &objWithEpicKey); err != nil {
		t.Fatal(err)
	}
	if err := workReceiptSchema.VisitJSON(objWithEpicKey); err != nil {
		t.Fatalf("WorkRequestReceipt must accept legacy v34 receipt with epic_key: %v", err)
	}
	if err := workReqSchema.VisitJSON(objWithEpicKey); err == nil {
		t.Fatalf("WorkRequest schema must reject epic_key in current representations")
	}
	objWithExtra := map[string]any{}
	for k, v := range objWithEpicKey {
		objWithExtra[k] = v
	}
	objWithExtra["unexpected_extra"] = true
	if err := workReceiptSchema.VisitJSON(objWithExtra); err == nil {
		t.Fatalf("WorkRequestReceipt must reject unknown fields (additionalProperties: false)")
	}
}

func setupReviewFlowWorkAPI(t *testing.T) (*workAPI, domain.Request, app.RequestCredential) {
	t.Helper()
	path := privateDBPath(t)
	s, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	projID, _, _ := gitEventProject(t, s)
	token := strings.Repeat("7", 64)
	f := &workAPI{
		t:       t,
		store:   s,
		handler: protectWorkFixture(t, s, token, "127.0.0.1:7331", New(t.Context(), s)),
		project: projID,
		path:    path,
		owner:   app.RequestCredential{Token: token},
	}
	t.Cleanup(func() { _ = f.store.Close() })

	createdRaw := f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": projID,
		"goal":       "HTTP OpenAPI review flow",
	}, http.StatusOK)
	req := workDecode[domain.Request](t, createdRaw)
	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?", domain.RequestProtocolReviewFlow, req.ID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	started := workDecode[domain.Request](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK))
	if started.ProtocolVersion != domain.RequestProtocolReviewFlow || started.Workspace == nil {
		t.Fatalf("unexpected started review_flow request: %+v", started)
	}
	return f, started, coord
}

func assertReviewFlowNegativeHTTPGuards(t *testing.T, f *workAPI, reqID, cardID string, coord, dev app.RequestCredential) {
	t.Helper()
	trPath := "/acp/v1/requests/" + reqID + "/cards/" + cardID + "/transition"
	// 1. Older client attempting manual done -> 409 Conflict.
	f.call(coord, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "done", "expected_version": 3, "reason": "legacy manual done",
	}, http.StatusConflict)
	// 2. Invalid review_action or missing state -> 400 Bad Request.
	f.call(coord, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "bogus", "expected_version": 3, "reason": "bad",
	}, http.StatusBadRequest)
	f.call(coord, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"review_action": "accept", "expected_version": 3, "reason": "missing state",
	}, http.StatusBadRequest)
	// 3. Unauthorized role -> 403 Forbidden.
	f.call(dev, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "self accept",
	}, http.StatusForbidden)
	f.call(dev, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 3, "reason": "self rework",
	}, http.StatusForbidden)
	// 4. Stale version -> 409 Conflict.
	f.call(coord, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 2, "reason": "stale",
	}, http.StatusConflict)
	// 5. Expired/non-running claim -> 401 Unauthorized.
	expiredClaim := coord
	expiredClaim.Claim = uuid.NewV4().String()
	f.call(expiredClaim, http.MethodPost, trPath, uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "bad claim",
	}, http.StatusUnauthorized)
}

func TestReviewFlowHTTPAndOpenAPIContract(t *testing.T) {
	f, started, coord := setupReviewFlowWorkAPI(t)
	reqID := started.ID
	shown := workDecode[domain.Request](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID, "", nil, http.StatusOK))
	if shown.ProtocolVersion != domain.RequestProtocolReviewFlow {
		t.Fatalf("GET show protocol_version=%q, want %q", shown.ProtocolVersion, domain.RequestProtocolReviewFlow)
	}

	cardA := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Card A",
	}, http.StatusOK))
	cardB := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards", uuid.NewV4().String(), map[string]any{
		"title":      "Card B",
		"depends_on": []string{cardA.ID},
	}, http.StatusOK))
	devA := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+cardA.ID, "", nil, http.StatusOK))
	devB := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+cardB.ID, "", nil, http.StatusOK))

	sha1 := commitWorktreeFile(t, started.Workspace.Path, "a1.txt", "a1\n", "a1")
	f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, http.StatusOK)
	subA := workDecode[domain.RequestCard](t, f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": sha1,
	}, http.StatusOK))
	if subA.ReviewStatus != domain.CardReviewStatusPendingReview || subA.ReviewRound != 1 {
		t.Fatalf("unexpected submitted A: %+v", subA)
	}

	assertReviewFlowNegativeHTTPGuards(t, f, reqID, cardA.ID, coord, devA)

	reworkKey := uuid.NewV4().String()
	reworkBody := map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 3, "reason": "please refine a1",
	}
	reworkRaw1 := f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", reworkKey, reworkBody, http.StatusOK)
	reworkRaw2 := f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", reworkKey, reworkBody, http.StatusOK)
	if string(reworkRaw1) != string(reworkRaw2) {
		t.Fatalf("rework replay differed:\n%s\nvs\n%s", reworkRaw1, reworkRaw2)
	}

	sha2 := commitWorktreeFile(t, started.Workspace.Path, "a2.txt", "a2\n", "a2")
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 4, "revision": sha2, "reason": "wrong role",
	}, http.StatusForbidden)
	resubA := workDecode[domain.RequestCard](t, f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 4, "revision": sha2,
	}, http.StatusOK))
	if resubA.ReviewStatus != domain.CardReviewStatusPendingReview || resubA.ReviewRound != 2 {
		t.Fatalf("unexpected resubmitted A: %+v", resubA)
	}
	accA := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 5, "reason": "A looks good",
	}, http.StatusOK))
	if accA.ReviewStatus != domain.CardReviewStatusAccepted || accA.Acceptance == nil || accA.Acceptance.Revision != sha2 {
		t.Fatalf("unexpected accepted A: %+v", accA)
	}

	shaB := commitWorktreeFile(t, started.Workspace.Path, "b1.txt", "b1\n", "b1")
	f.call(devB, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, http.StatusOK)
	f.call(devB, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": shaB,
	}, http.StatusOK)
	accB := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "B looks good",
	}, http.StatusOK))
	if accB.Acceptance == nil || len(accB.Acceptance.Dependencies) != 1 || accB.Acceptance.Dependencies[0].CardID != cardA.ID {
		t.Fatalf("expected B acceptance pinning A, got %+v", accB.Acceptance)
	}

	// Rework A -> B becomes reverify_required; A resubmits & re-accepted; B re-accepted without dummy commit.
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 6, "reason": "second tweak",
	}, http.StatusOK)
	gotBReverify := workDecode[domain.RequestCard](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	if gotBReverify.ReviewStatus != domain.CardReviewStatusReverifyRequired || gotBReverify.Acceptance != nil || gotBReverify.Revision != shaB {
		t.Fatalf("expected B reverify_required with preserved SHA, got %+v", gotBReverify)
	}
	shaA3 := commitWorktreeFile(t, started.Workspace.Path, "a3.txt", "a3\n", "a3")
	f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 7, "revision": shaA3,
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 8, "reason": "A final ok",
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": gotBReverify.Version, "reason": "B re-verified on updated base",
	}, http.StatusOK)

	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision":      shaA3,
		"verification":  "verified integrated head",
		"summary":       "All cards accepted and closed",
		"card_versions": []string{cardA.ID + "@9", cardB.ID + "@6"},
	}, http.StatusOK)
	cardsPage := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards", "", nil, http.StatusOK))
	if len(cardsPage.Items) != 2 {
		t.Fatalf("expected 2 cards, got %d", len(cardsPage.Items))
	}
	trPage := workDecode[store.RequestPage](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transitions", "", nil, http.StatusOK))
	var actions []string
	for _, raw := range trPage.Items {
		actions = append(actions, workDecode[domain.CardTransition](t, raw).Action)
	}
	wantActions := []string{
		domain.CardTransitionActionStart,
		domain.CardTransitionActionSubmit,
		domain.CardTransitionActionAccept,
		domain.CardTransitionActionDependencyInvalidated,
		domain.CardTransitionActionAccept,
		domain.CardTransitionActionCloseDone,
	}
	if strings.Join(actions, ",") != strings.Join(wantActions, ",") {
		t.Fatalf("card B transition actions=%v, want %v", actions, wantActions)
	}
}

func assertCardReadiness(t *testing.T, label string, c domain.RequestCard, wantReady bool, wantUnsat []string) {
	t.Helper()
	if c.DependenciesReady == nil || *c.DependenciesReady != wantReady {
		t.Fatalf("%s: dependencies_ready=%v want %v (%+v)", label, c.DependenciesReady, wantReady, c)
	}
	if !slices.Equal(c.UnsatisfiedDependencies, wantUnsat) {
		t.Fatalf("%s: unsatisfied_dependencies=%v want %v (%+v)", label, c.UnsatisfiedDependencies, wantUnsat, c)
	}
}

// TestReviewFlowDeveloperCardReadinessAndEmptyReviewAction verifies:
//   - Developer-scoped GET /cards/{card} and GET /cards report computed
//     dependencies_ready and unsatisfied_dependencies across planned, accepted,
//     rework_requested (while prerequisite is reworked vs re-accepted), and
//     closed states without embedding those computed fields on mutation receipts.
//   - Explicitly empty "review_action": "" is rejected with HTTP 400 on both
//     review_flow_v1 and legacy requests, while omitted review_action succeeds.
func TestReviewFlowDeveloperCardReadinessAndEmptyReviewAction(t *testing.T) {
	f, started, coord := setupReviewFlowWorkAPI(t)
	reqID := started.ID

	rawCardA := f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards", uuid.NewV4().String(), map[string]any{"title": "A"}, http.StatusOK)
	if strings.Contains(string(rawCardA), "dependencies_ready") {
		t.Fatalf("mutation receipt must omit computed dependencies_ready: %s", rawCardA)
	}
	cardA := workDecode[domain.RequestCard](t, rawCardA)
	cardB := workDecode[domain.RequestCard](t, f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "B", "depends_on": []string{cardA.ID},
	}, http.StatusOK))
	devA := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+cardA.ID, "", nil, http.StatusOK))
	devB := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/credentials/"+cardB.ID, "", nil, http.StatusOK))

	// Explicit empty review_action is rejected with 400 on review_flow_v1.
	badRF := f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1, "review_action": "",
	}, http.StatusBadRequest)
	if !strings.Contains(string(badRF), `"invalid_request"`) {
		t.Fatalf("expected invalid_request for empty review_action on review_flow_v1, got %s", badRF)
	}

	// While A is unaccepted, developer B sees dependencies_ready=false, unsatisfied=[A] on both card and cards endpoints.
	gotB0 := workDecode[domain.RequestCard](t, f.call(devB, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	assertCardReadiness(t, "B before A accepted", gotB0, false, []string{cardA.ID})
	pageB0 := workDecode[store.RequestPage](t, f.call(devB, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards", "", nil, http.StatusOK))
	if len(pageB0.Items) != 1 {
		t.Fatalf("expected developer-scoped cards page to have 1 card, got %d", len(pageB0.Items))
	}
	assertCardReadiness(t, "B page before A accepted", workDecode[domain.RequestCard](t, pageB0.Items[0]), false, []string{cardA.ID})

	// Omitted review_action succeeds on review_flow_v1; accept A -> B becomes ready.
	shaA1 := commitWorktreeFile(t, started.Workspace.Path, "ra1.txt", "ra1\n", "ra1")
	f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, http.StatusOK)
	f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": shaA1,
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 3, "reason": "A ok",
	}, http.StatusOK)

	gotB1 := workDecode[domain.RequestCard](t, f.call(devB, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	assertCardReadiness(t, "B after A accepted", gotB1, true, nil)

	// B submits, receives rework, and A is also reworked -> B sees dependencies_ready=false while in rework_requested.
	shaB1 := commitWorktreeFile(t, started.Workspace.Path, "rb1.txt", "rb1\n", "rb1")
	f.call(devB, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, http.StatusOK)
	f.call(devB, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": shaB1,
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 3, "reason": "fix B",
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix A",
	}, http.StatusOK)

	gotB2 := workDecode[domain.RequestCard](t, f.call(devB, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	if gotB2.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected B rework_requested, got %+v", gotB2)
	}
	assertCardReadiness(t, "B rework_requested while A reworked", gotB2, false, []string{cardA.ID})

	// A resubmits & is re-accepted -> B sees dependencies_ready=true again.
	shaA2 := commitWorktreeFile(t, started.Workspace.Path, "ra2.txt", "ra2\n", "ra2")
	f.call(devA, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": shaA2,
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardA.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 6, "reason": "A ok v2",
	}, http.StatusOK)

	gotB3 := workDecode[domain.RequestCard](t, f.call(devB, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	assertCardReadiness(t, "B rework_requested after A re-accepted", gotB3, true, nil)

	// B resubmits, is accepted, and request closes -> finalized B still reports dependencies_ready=true.
	shaB2 := commitWorktreeFile(t, started.Workspace.Path, "rb2.txt", "rb2\n", "rb2")
	f.call(devB, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "resubmit", "expected_version": gotB3.Version, "revision": shaB2,
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": gotB3.Version + 1, "reason": "B ok v2",
	}, http.StatusOK)
	f.call(coord, http.MethodPost, "/acp/v1/requests/"+reqID+"/close", uuid.NewV4().String(), map[string]any{
		"revision": shaB2, "verification": "verified", "summary": "done",
		"card_versions": []string{cardA.ID + "@7", fmt.Sprintf("%s@%d", cardB.ID, gotB3.Version+2)},
	}, http.StatusOK)

	gotBDone := workDecode[domain.RequestCard](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+reqID+"/cards/"+cardB.ID, "", nil, http.StatusOK))
	assertCardReadiness(t, "B after close", gotBDone, true, nil)

	// Legacy request: explicit empty review_action is also rejected with 400, while omitted succeeds.
	leg := workDecode[domain.Request](t, f.call(f.owner, http.MethodPost, "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Legacy empty review_action",
	}, http.StatusOK))
	rawDB, err := sql.Open("sqlite", f.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?", leg.ID); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	legCoord := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+leg.ID+"/credentials/coordinator", "", nil, http.StatusOK))
	f.call(legCoord, http.MethodPost, "/acp/v1/requests/"+leg.ID+"/start", uuid.NewV4().String(), map[string]any{}, http.StatusOK)
	legCard := workDecode[domain.RequestCard](t, f.call(legCoord, http.MethodPost, "/acp/v1/requests/"+leg.ID+"/cards", uuid.NewV4().String(), map[string]any{"title": "L1"}, http.StatusOK))
	legDev := workDecode[app.RequestCredential](t, f.call(f.owner, http.MethodGet, "/acp/v1/requests/"+leg.ID+"/credentials/"+legCard.ID, "", nil, http.StatusOK))

	badLeg := f.call(legDev, http.MethodPost, "/acp/v1/requests/"+leg.ID+"/cards/"+legCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1, "review_action": "",
	}, http.StatusBadRequest)
	if !strings.Contains(string(badLeg), `"invalid_request"`) {
		t.Fatalf("expected invalid_request for empty review_action on legacy request, got %s", badLeg)
	}
	f.call(legDev, http.MethodPost, "/acp/v1/requests/"+leg.ID+"/cards/"+legCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, http.StatusOK)
}

func TestHTTPGetMutationReceipt(t *testing.T) {
	f, _, coord := setupReviewFlowWorkAPI(t)

	receiptKey := uuid.NewV4().String()
	// Participant credential is strictly rejected on owner-only receipt endpoint.
	f.call(coord, http.MethodGet, "/acp/v1/receipts/"+receiptKey, "", nil, http.StatusUnauthorized)
	// Invalid UUID rejected with 400.
	f.call(f.owner, http.MethodGet, "/acp/v1/receipts/not-a-uuid", "", nil, http.StatusBadRequest)
	// Uncommitted key returns found=false.
	miss := workDecode[store.MutationReceiptStatus](t, f.call(f.owner, http.MethodGet, "/acp/v1/receipts/"+receiptKey, "", nil, http.StatusOK))
	if miss.Found || miss.Key != receiptKey {
		t.Fatalf("expected missing receipt, got %+v", miss)
	}
	// Commit a request with receiptKey, then confirm found=true with exact method/path/status.
	f.call(f.owner, http.MethodPost, "/acp/v1/requests", receiptKey, map[string]any{
		"project_id": f.project, "goal": "Receipt target",
	}, http.StatusOK)
	hit := workDecode[store.MutationReceiptStatus](t, f.call(f.owner, http.MethodGet, "/acp/v1/receipts/"+receiptKey, "", nil, http.StatusOK))
	if !hit.Found || hit.Key != receiptKey || hit.Method != "ACP" || hit.Path != "create" || hit.Status != http.StatusOK {
		t.Fatalf("expected committed receipt, got %+v", hit)
	}
}
