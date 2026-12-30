package api

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestReviewContinueHTTPRealGitStaleSHAAndAuth exercises POST /reviews/continue
// and GET /reviews/budget end-to-end against real Git worktree verification,
// checking owner-only auth, stale-SHA rejection, idempotent replay, and budget JSON.
func TestReviewContinueHTTPRealGitStaleSHAAndAuth(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{})
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	var baseSHA string
	f.project, _, baseSHA = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "HTTP review-continue stale SHA & auth",
	}, 200))
	if req.PinnedBaseRevision != baseSHA {
		t.Fatalf("unexpected base %q != %q", req.PinnedBaseRevision, baseSHA)
	}
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	// Submit revision 1 and exhaust maxRounds=1 with a failed review.
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v1\n", "v1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	r1 := workDecode[domain.RequestReview](t, f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "v1 check",
	}, 200))
	claimed1, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed1 == nil {
		t.Fatalf("ClaimReview 1: %+v %v", claimed1, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(ctx, claimed1, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}

	// Owner lifts block, developer commits sha2, then commits sha3 so sha2 becomes stale in Git!
	f.call(f.owner, "POST", basePath+"/channel", uuid.NewV4().String(), map[string]any{"recipient": domain.Coordinator, "text": "fix findings"}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix 2"}, 200)
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v2\n", "v2")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": sha2}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 6, "reason": "fixed"}, 200)

	// GET /reviews/budget: owner & coordinator allowed (200), developer forbidden (403).
	budget := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !budget.Exhausted || budget.EffectiveMaxRounds != 1 || budget.VerifiedFailedRounds != 1 {
		t.Fatalf("unexpected HTTP review-budget: %+v", budget)
	}
	f.call(dev, "GET", basePath+"/reviews/budget", "", nil, 403)

	// POST /reviews/continue: coordinator & developer forbidden (403).
	f.call(coord, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "v2", "reason": "coord forbidden",
	}, 403)
	f.call(dev, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "v2", "reason": "dev forbidden",
	}, 403)

	// Advance workspace HEAD to sha3 without updating card -> sha2 is now STALE in real Git -> 409!
	sha3 := commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v3\n", "v3")
	f.call(f.owner, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "stale sha2", "reason": "stale git head test", "expected_review_id": r1.ID,
	}, 409)

	// Resubmit & accept sha3 -> owner review-continue on sha3 succeeds + idempotent replay!
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "rework", "expected_version": 7, "reason": "sync sha3"}, 200)
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "resubmit", "expected_version": 8, "revision": sha3}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 9, "reason": "synced"}, 200)

	// Verify review-continue is covered by extended workspace HTTP timeouts and rejects null/empty CAS IDs with 400.
	if !needsWorkspaceTimeout("review-continue") {
		t.Fatal("review-continue must use extended workspace HTTP timeout")
	}
	for _, badBody := range []map[string]any{
		{"revision": sha3, "verification": "v3", "reason": "null block", "expected_block_event_id": nil},
		{"revision": sha3, "verification": "v3", "reason": "empty block", "expected_block_event_id": ""},
		{"revision": sha3, "verification": "v3", "reason": "null review", "expected_review_id": nil},
		{"revision": sha3, "verification": "v3", "reason": "empty review", "expected_review_id": ""},
	} {
		f.call(f.owner, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), badBody, 400)
	}

	contKey := uuid.NewV4().String()
	contBody := map[string]any{
		"revision": sha3, "verification": "v3 green", "reason": "audited continuation on latest SHA",
		"expected_review_id": r1.ID,
	}
	raw1 := f.call(f.owner, "POST", basePath+"/reviews/continue", contKey, contBody, 200)
	raw2 := f.call(f.owner, "POST", basePath+"/reviews/continue", contKey, contBody, 200)
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("expected byte-exact HTTP replay for review-continue")
	}
	cont := workDecode[domain.RequestReviewContinueResult](t, raw1)
	if cont.Review.Round != 2 || cont.Grant.GrantNo != 1 || cont.Grant.TargetRevision != sha3 || cont.Budget.EffectiveMaxRounds != 2 {
		t.Fatalf("unexpected HTTP review-continue result: %+v", cont)
	}
}

// TestCloseExternalReviewLimitHTTPContractAndAuth exercises PUT /close-external
// with expected_review_id through full OpenAPI contract validation (checkContract),
// auth checks, XOR/null input rejection, active-block rejection, and byte-exact replay.
func TestCloseExternalReviewLimitHTTPContractAndAuth(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "HTTP Final-88 close-external",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v1\n", "v1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	r1 := workDecode[domain.RequestReview](t, f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "v1 check",
	}, 200))
	claimed1, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed1 == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed1, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(ctx, claimed1, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}

	descSHA := "8648a0e000000000000000000000000000000077"
	f.call(f.owner, "PUT", basePath+"/external-completion", uuid.NewV4().String(), map[string]any{
		"revision": descSHA, "assistance_source": "initiator_agent",
	}, 201)

	// While still review-blocked, expected_review_id must fail with 409 (block_event_id required).
	f.call(f.owner, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "still blocked", "revision": descSHA, "expected_review_id": r1.ID,
	}, 409)

	// Lift block, run and complete coordinator turn so request is idle (running=queued=blocked=waiting=0).
	f.call(f.owner, "POST", basePath+"/channel", uuid.NewV4().String(), map[string]any{"recipient": domain.Coordinator, "text": "pause"}, 200)
	claim, err := f.store.ClaimACP(ctx, f.project)
	if err != nil || claim == nil {
		t.Fatalf("ClaimACP: %+v %v", claim, err)
	}
	if err := f.store.StartACPPrompt(ctx, claim, "sess-http-88", "codex"); err != nil {
		t.Fatal(err)
	}
	f.call(coord, "POST", basePath+"/channel", uuid.NewV4().String(), map[string]any{"recipient": domain.RequestOwner, "text": "stopped"}, 200)
	if err := f.store.FinishACP(ctx, claim, ""); err != nil {
		t.Fatal(err)
	}

	// Non-owner rejected; invalid XOR/null payloads rejected with 400.
	f.call(coord, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "coord forbidden", "revision": descSHA, "expected_review_id": r1.ID,
	}, 401)
	f.call(f.owner, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "both", "revision": descSHA, "block_event_id": uuid.NewV4().String(), "expected_review_id": r1.ID,
	}, 400)
	f.call(f.owner, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "neither", "revision": descSHA,
	}, 400)
	f.call(f.owner, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "null review", "revision": descSHA, "expected_review_id": nil,
	}, 400)

	// Valid review-limit external closure passes OpenAPI response contract and replays byte-identically!
	closeKey := uuid.NewV4().String()
	closeBody := map[string]any{
		"reason": "Owner closed idle review-limited request externally", "revision": descSHA, "expected_review_id": r1.ID,
	}
	raw1 := f.call(f.owner, "PUT", basePath+"/close-external", closeKey, closeBody, 200)
	raw2 := f.call(f.owner, "PUT", basePath+"/close-external", closeKey, closeBody, 200)
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("expected byte-exact HTTP replay for review-limit close-external")
	}
	closure := workDecode[domain.ExternalRequestClosure](t, raw1)
	if closure.ReviewID != r1.ID || closure.BlockEventID != "" || closure.Revision != descSHA {
		t.Fatalf("unexpected HTTP close-external receipt: %+v", closure)
	}
}

// TestDirectModeOwnerReworkHTTP verifies the HTTP + RequestWorkspaces owner
// rework path on an exhausted failed direct-mode review, while preserving 403
// for non-rework owner moves and coordinator-mode owner rework.
func TestDirectModeOwnerReworkHTTP(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	var repoPath string
	f.project, repoPath, _ = gitEventProject(t, f.store)
	ver := strings.Repeat("a", 64)
	if _, err := f.store.CreateProjectACPBinding(ctx, store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: f.project,
	}, domain.ProjectACPBinding{
		ProjectID:             f.project,
		CanonicalRoot:         repoPath,
		RepoCommonDir:         filepath.Join(repoPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: ver},
		Developer:             domain.ProfileRef{Name: "dev", Version: ver},
		Review:                &domain.ProfileRef{Name: "revmux", Version: ver},
		MaxConcurrentRequests: 1,
	}); err != nil {
		t.Fatal(err)
	}
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})

	// Create and start a direct-mode request with a single accepted card at sha1.
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Direct owner rework HTTP test", "execution_mode": domain.ExecutionModeDirect,
	}, 200))
	reqWS, err := ws.Prepare(ctx, req.ID, repoPath)
	if err != nil {
		t.Fatal(err)
	}
	card, ok, err := f.store.StartDirectRequest(ctx, req.ID)
	if err != nil || !ok {
		t.Fatalf("StartDirectRequest: ok=%v err=%v", ok, err)
	}
	basePath := "/acp/v1/requests/" + req.ID
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, reqWS.Binding.WorktreePath, "direct.txt", "v1\n", "direct v1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	if accepted, err := f.store.DirectAcceptCard(ctx, req.ID, card.ID, 3, sha1, nil); err != nil || !accepted {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", accepted, err)
	}

	// Exhaust maxRounds=1 with a failed review and direct review block.
	if _, ok, err := f.store.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: 4, Revision: sha1}}, store.ReviewPolicy{MaxRounds: 1}, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	claimed, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DirectBlockRequest(ctx, req.ID, card.ID, 4, sha1, domain.RequestBlockSourceReview, "direct review limit (1) reached"); err != nil {
		t.Fatal(err)
	}

	// Non-rework owner move is 403; valid owner rework is 200 and transitions card to rework_requested.
	f.call(f.owner, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "accept", "expected_version": 4, "reason": "forbidden",
	}, 403)
	reworked := workDecode[domain.RequestCard](t, f.call(f.owner, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix revmux finding",
	}, 200))
	if reworked.ReviewStatus != domain.CardReviewStatusReworkRequested || reworked.Version != 5 {
		t.Fatalf("unexpected reworked card: %+v", reworked)
	}
	// Coordinator-mode owner move remains 403.
	coordReq := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Coordinator mode owner move stays forbidden",
	}, 200))
	coordCred := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+coordReq.ID+"/credentials/coordinator", "", nil, 200))
	f.call(coordCred, "POST", "/acp/v1/requests/"+coordReq.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	coordCard := workDecode[domain.RequestCard](t, f.call(coordCred, "POST", "/acp/v1/requests/"+coordReq.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	f.call(f.owner, "POST", "/acp/v1/requests/"+coordReq.ID+"/cards/"+coordCard.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1, "reason": "forbidden",
	}, 403)
}

// TestReviewBudgetSuppressesCloseWhenBoundBranchAdvances verifies Round-5
// revmux finding adversarial-1: once an exhausted coordinator review passes at
// shaB and the bound Git branch advances to shaC without changing accepted card
// versions, BOTH GET /requests/{id} (show.review_budget) and standalone
// GET /requests/{id}/reviews/budget drop "close" from available_actions.
func TestReviewBudgetSuppressesCloseWhenBoundBranchAdvances(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})

	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Bound branch advance invalidates budget close",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	shaB := commitWorktreeFile(t, started.Workspace.Path, "b.txt", "b\n", "commit B")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": shaB}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok B"}, 200)

	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": shaB, "verification": "vB"}, 200)
	claimed, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	zero := 0
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}

	// While bound branch HEAD is at reviewed shaB, both show and review-budget advertise "close".
	showB := workDecode[domain.Request](t, f.call(coord, "GET", basePath, "", nil, 200))
	budgetB := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if showB.ReviewBudget == nil || !slices.Contains(showB.ReviewBudget.AvailableActions, "close") || !slices.Contains(budgetB.AvailableActions, "close") {
		t.Fatalf("expected close advertised at reviewed shaB: show=%+v budget=%+v", showB.ReviewBudget, budgetB)
	}

	// Advance bound branch to shaC without changing card versions -> BOTH must suppress "close"!
	_ = commitWorktreeFile(t, started.Workspace.Path, "c.txt", "c\n", "commit C")
	showC := workDecode[domain.Request](t, f.call(coord, "GET", basePath, "", nil, 200))
	budgetC := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if showC.ReviewBudget == nil || slices.Contains(showC.ReviewBudget.AvailableActions, "close") || slices.Contains(budgetC.AvailableActions, "close") {
		t.Fatalf("bound branch advance to shaC must suppress close in show & review-budget: show=%+v budget=%+v", showC.ReviewBudget, budgetC)
	}
}

// TestReviewBudgetSuppressesSameRevisionRetryOnBranchDrift verifies Round-6
// revmux finding adversarial-1: when an exhausted incomplete review (error) at
// shaB encounters bound-branch drift to shaC, BOTH coordinator and direct mode
// suppress owner_review_continue_retry_same_revision in show and review-budget
// while preserving owner_review_continue_on_new_revision (coordinator) or
// owner_rework_card_before_review_continue (direct).
func TestReviewBudgetSuppressesSameRevisionRetryOnBranchDrift(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	var repoPath string
	f.project, repoPath, _ = gitEventProject(t, f.store)
	ver := strings.Repeat("a", 64)
	if _, err := f.store.CreateProjectACPBinding(ctx, store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: f.project,
	}, domain.ProjectACPBinding{
		ProjectID: f.project, CanonicalRoot: repoPath, RepoCommonDir: filepath.Join(repoPath, ".git"), ObjectFormat: "sha1",
		Coordinator: domain.ProfileRef{Name: "coord", Version: ver}, Developer: domain.ProfileRef{Name: "dev", Version: ver},
		Review: &domain.ProfileRef{Name: "revmux", Version: ver}, MaxConcurrentRequests: 2,
	}); err != nil {
		t.Fatal(err)
	}
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})

	assertCoordinatorBranchDriftSuppressesSameRevRetry(t, f)
	assertDirectBranchDriftSuppressesSameRevRetry(t, f, ws, repoPath)
}

func assertCoordinatorBranchDriftSuppressesSameRevRetry(t *testing.T, f workAPI) {
	t.Helper()
	ctx := t.Context()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Coordinator branch drift suppresses same-rev retry",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	c1 := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	c2 := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C2"}, 200))
	dev1 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+c1.ID, "", nil, 200))
	dev2 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+c2.ID, "", nil, 200))

	f.call(dev1, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	shaA := commitWorktreeFile(t, started.Workspace.Path, "a.txt", "a\n", "A")
	f.call(dev1, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": shaA}, 200)
	f.call(coord, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok A"}, 200)

	f.call(dev2, "POST", basePath+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	shaB := commitWorktreeFile(t, started.Workspace.Path, "b.txt", "b\n", "B")
	f.call(dev2, "POST", basePath+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": shaB}, 200)
	f.call(coord, "POST", basePath+"/cards/"+c2.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok B"}, 200)

	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": shaB, "verification": "vB", "card_versions": []string{c1.ID + "@4", c2.ID + "@4"},
	}, 200)
	claimed, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit2 := 2
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "branch drifted"}, 1); err != nil {
		t.Fatal(err)
	}

	// At shaB, retry_same_revision is available in both show and review-budget.
	bAtB := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !slices.Contains(bAtB.AvailableActions, "owner_review_continue_retry_same_revision") {
		t.Fatalf("expected retry_same_revision at shaB: %+v", bAtB)
	}
	// Advance bound branch to shaC -> retry_same_revision dropped, new_revision preserved!
	_ = commitWorktreeFile(t, started.Workspace.Path, "c.txt", "c\n", "C")
	showC := workDecode[domain.Request](t, f.call(f.owner, "GET", basePath, "", nil, 200))
	bAtC := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*showC.ReviewBudget, bAtC} {
		if slices.Contains(b.AvailableActions, "owner_review_continue_retry_same_revision") ||
			!slices.Contains(b.AvailableActions, "owner_review_continue_on_new_revision") {
			t.Fatalf("coordinator branch drift must drop retry_same_revision and keep on_new_revision: %+v", b)
		}
	}
}

func assertDirectBranchDriftSuppressesSameRevRetry(t *testing.T, f workAPI, ws *app.RequestWorkspaces, repoPath string) {
	t.Helper()
	ctx := t.Context()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Direct branch drift suppresses same-rev retry", "execution_mode": domain.ExecutionModeDirect,
	}, 200))
	reqWS, err := ws.Prepare(ctx, req.ID, repoPath)
	if err != nil {
		t.Fatal(err)
	}
	card, ok, err := f.store.StartDirectRequest(ctx, req.ID)
	if err != nil || !ok {
		t.Fatalf("StartDirectRequest: ok=%v err=%v", ok, err)
	}
	basePath := "/acp/v1/requests/" + req.ID
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	shaB := commitWorktreeFile(t, reqWS.Binding.WorktreePath, "db.txt", "b\n", "direct B")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": shaB}, 200)
	if accepted, err := f.store.DirectAcceptCard(ctx, req.ID, card.ID, 3, shaB, nil); err != nil || !accepted {
		t.Fatalf("DirectAcceptCard: ok=%v err=%v", accepted, err)
	}
	if _, ok, err := f.store.DirectStartFinalReview(ctx, req.ID, shaB, []domain.VerifiedCard{{CardID: card.ID, Version: 4, Revision: shaB}}, store.ReviewPolicy{MaxRounds: 1}, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	claimed, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit2 := 2
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "branch drifted"}, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.store.DirectBlockRequest(ctx, req.ID, card.ID, 4, shaB, domain.RequestBlockSourceReview, "direct review error"); err != nil {
		t.Fatal(err)
	}

	bAtB := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !slices.Contains(bAtB.AvailableActions, "owner_review_continue_retry_same_revision") ||
		!slices.Contains(bAtB.AvailableActions, "owner_rework_card_before_review_continue") {
		t.Fatalf("direct at shaB should offer retry_same_revision and rework: %+v", bAtB)
	}
	// Advance bound branch to shaC -> retry_same_revision dropped, owner rework preserved!
	_ = commitWorktreeFile(t, reqWS.Binding.WorktreePath, "dc.txt", "c\n", "direct C")
	showC := workDecode[domain.Request](t, f.call(f.owner, "GET", basePath, "", nil, 200))
	bAtC := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*showC.ReviewBudget, bAtC} {
		if slices.Contains(b.AvailableActions, "owner_review_continue_retry_same_revision") ||
			!slices.Contains(b.AvailableActions, "owner_rework_card_before_review_continue") {
			t.Fatalf("direct branch drift must drop retry_same_revision and keep rework: %+v", b)
		}
	}
}

// TestReviewBudgetNonExhaustedPassAndUnresolvedDecisions verifies Round-7
// revmux findings adversarial-1 and adversarial-2:
//  1. On a non-exhausted budget (max_rounds=3), a matching passed review
//     advertises "close" (even if the revmux worker is later unavailable) and
//     suppresses "request_review" until the target changes.
//  2. While an owner decision is unanswered, both show and review-budget
//     suppress continuation actions with unavailable_reasons.review_continue
//     telling the caller to answer owner decisions, and advertise continuation
//     again once answered.
func TestReviewBudgetNonExhaustedPassAndUnresolvedDecisions(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)

	assertNonExhaustedPassAdvertisesCloseOnly(t, f, ws)
	assertUnresolvedDecisionBlocksBudgetContinue(t, f, ws)
}

func assertNonExhaustedPassAdvertisesCloseOnly(t *testing.T, f workAPI, ws *app.RequestWorkspaces) {
	t.Helper()
	ctx := t.Context()
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 3}})
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Non-exhausted pass advertises close",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "p1.txt", "p1\n", "p1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": sha1, "verification": "v1"}, 200)
	claimed, err := f.store.ClaimReview(ctx, f.project, 3)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	zero := 0
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}

	// Non-exhausted (1/3) passed target -> advertises "close", suppresses "request_review"!
	show1 := workDecode[domain.Request](t, f.call(coord, "GET", basePath, "", nil, 200))
	b1 := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*show1.ReviewBudget, b1} {
		if b.Exhausted || !slices.Contains(b.AvailableActions, "close") || slices.Contains(b.AvailableActions, "request_review") {
			t.Fatalf("non-exhausted matching pass must advertise close and suppress request_review: %+v", b)
		}
	}
	// Even if review worker becomes unavailable after a matching pass, close stays advertised!
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 3, Unavailable: true}})
	bUnavail := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !slices.Contains(bUnavail.AvailableActions, "close") || slices.Contains(bUnavail.AvailableActions, "request_review") {
		t.Fatalf("close must remain advertised even when review worker is unavailable after pass: %+v", bUnavail)
	}
	f.call(coord, "POST", basePath+"/close", uuid.NewV4().String(), map[string]any{"revision": sha1, "verification": "v1", "summary": "closed on round 1 pass"}, 200)

	// Archiving the project suppresses follow_up on completed requests in both show and review-budget
	// (matching POST /follow-up HTTP 409).
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{"archived": true, "expected_version": 2}, 200)
	showArch := workDecode[domain.Request](t, f.call(f.owner, "GET", basePath, "", nil, 200))
	bArch := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*showArch.ReviewBudget, bArch} {
		if slices.Contains(b.AvailableActions, "follow_up") || b.UnavailableReasons["follow_up"] != "project is archived" {
			t.Fatalf("archived completed request must suppress follow_up: %+v", b)
		}
	}
	f.call(f.owner, "POST", basePath+"/follow-up", uuid.NewV4().String(), map[string]any{"goal": "blocked by archive"}, 409)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{"archived": false, "expected_version": 3}, 200)
}

func assertUnresolvedDecisionBlocksBudgetContinue(t *testing.T, f workAPI, ws *app.RequestWorkspaces) {
	t.Helper()
	ctx := t.Context()
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 1}})
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Unresolved decision blocks review-continue in budget",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "d1.txt", "d1\n", "d1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	r1 := workDecode[domain.RequestReview](t, f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": sha1, "verification": "v1"}, 200))
	claimed, err := f.store.ClaimReview(ctx, f.project, 1)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 1); err != nil {
		t.Fatal(err)
	}
	f.call(f.owner, "POST", basePath+"/channel", uuid.NewV4().String(), map[string]any{"recipient": domain.Coordinator, "text": "fix it"}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix"}, 200)
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "d1.txt", "d2\n", "d2")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": sha2}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 6, "reason": "fixed"}, 200)

	// Coordinator asks owner to authorize review-continue -> decision is open!
	dec := workDecode[domain.RequestDecision](t, f.call(coord, "POST", basePath+"/decisions", uuid.NewV4().String(), map[string]any{
		"question": "Authorize review-continue on sha2?", "scope": "review", "options": []string{"Authorize", "Pause"}, "recommendation": "Authorize",
	}, 200))
	showOpen := workDecode[domain.Request](t, f.call(f.owner, "GET", basePath, "", nil, 200))
	bOpen := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*showOpen.ReviewBudget, bOpen} {
		if slices.Contains(b.AvailableActions, "owner_review_continue_on_new_revision") ||
			!strings.Contains(b.UnavailableReasons["review_continue"], "owner decisions must be answered") {
			t.Fatalf("unresolved decision must suppress review_continue in budget: %+v", b)
		}
	}
	f.call(f.owner, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "v2", "reason": "before answering", "expected_review_id": r1.ID,
	}, 409)

	// Answer decision -> budget advertises owner_review_continue_on_new_revision and review-continue succeeds!
	f.call(f.owner, "POST", basePath+"/decisions/"+dec.ID+"/answer", uuid.NewV4().String(), map[string]any{"choice": "Authorize"}, 200)
	bAnswered := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !slices.Contains(bAnswered.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("expected owner_review_continue_on_new_revision after answering decision: %+v", bAnswered)
	}
	f.call(f.owner, "POST", basePath+"/reviews/continue", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "v2", "reason": "authorized", "expected_review_id": r1.ID,
	}, 200)
}

// TestReviewBudgetBlockedActiveWorkAndFailedHeadRequestReview verifies Round-8
// revmux findings bugs+impl-1 and adversarial-1:
//  1. A blocked request with a pending review and recorded external-completion
//     suppresses owner_close_external in both show and review-budget (matching
//     PUT /close-external HTTP 409).
//  2. On a non-exhausted coordinator request, after round 1 fails on sha1,
//     both show and review-budget suppress request_review on failed sha1 and
//     while awaiting rework, and advertise request_review once a new fix sha2
//     is accepted.
func TestReviewBudgetBlockedActiveWorkAndFailedHeadRequestReview(t *testing.T) {
	ctx := t.Context()
	f := workAPI{
		t:     t,
		path:  filepath.Join(t.TempDir(), "artel.sqlite"),
		owner: app.RequestCredential{Token: "owner-secret"},
	}
	var err error
	f.store, err = store.Open(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.store.Close() })
	ws := app.NewRequestWorkspaces(f.store, filepath.Dir(f.path))
	f.handler = protectWorkFixture(t, f.store, f.owner.Token, "127.0.0.1:7331", New(ctx, f.store, WithRequestWorkspaces(ws)))

	f.project, _, _ = gitEventProject(t, f.store)
	f.call(f.owner, "PATCH", "/v1/projects/"+f.project, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": domain.ReviewModeRevmux,
	}, 200)
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{f.project: {MaxRounds: 3}})

	assertBlockedPendingReviewSuppressesCloseExternal(t, f)
	assertFailedHeadAndReworkSuppressRequestReview(t, f)
}

func assertBlockedPendingReviewSuppressesCloseExternal(t *testing.T, f workAPI) {
	t.Helper()
	ctx := t.Context()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Blocked coordinator with pending review suppresses close_external",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	c1 := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+c1.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "x.txt", "x1\n", "x1")
	f.call(dev, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+c1.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	// Claim coordinator in setup, queue a pending review, then fail setup -> coordinator is blocked while review is pending!
	coordClaim, err := f.store.ClaimACP(ctx, f.project)
	if err != nil || coordClaim == nil || coordClaim.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP coord: %+v %v", coordClaim, err)
	}
	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": sha1, "verification": "v1"}, 200)
	if err := f.store.FinishACPWithObservation(ctx, coordClaim, "coordinator setup failed while review pending", store.ACPTurnFinish{FailureKind: "config", IsRecovery: true}); err != nil {
		t.Fatal(err)
	}
	f.call(f.owner, "PUT", basePath+"/external-completion", uuid.NewV4().String(), map[string]any{
		"revision": sha1, "assistance_source": "initiator_agent",
	}, 201)

	blkEvID := mustFindParticipantBlockEventID(t, f.store, req.ID, domain.Coordinator)

	// While review is pending, both show and review-budget suppress owner_close_external
	// (matching PUT /close-external HTTP 409).
	show := workDecode[domain.Request](t, f.call(f.owner, "GET", basePath, "", nil, 200))
	budget := workDecode[domain.RequestReviewBudget](t, f.call(f.owner, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*show.ReviewBudget, budget} {
		if slices.Contains(b.AvailableActions, "owner_close_external") ||
			!strings.Contains(b.UnavailableReasons["close_external"], "pending or running review") {
			t.Fatalf("blocked request with pending review must suppress owner_close_external: %+v", b)
		}
	}
	f.call(f.owner, "PUT", basePath+"/close-external", uuid.NewV4().String(), map[string]any{
		"reason": "review still pending", "revision": sha1, "block_event_id": blkEvID,
	}, 409)
}

func mustFindParticipantBlockEventID(t *testing.T, s *store.Store, reqID, participant string) string {
	t.Helper()
	evPage, err := s.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID})
	if err != nil || len(evPage.Events) == 0 {
		t.Fatalf("RequestEvents: %+v %v", evPage, err)
	}
	for i := len(evPage.Events) - 1; i >= 0; i-- {
		if evPage.Events[i].Kind == domain.RequestEventWorkBlocked && evPage.Events[i].Participant == participant {
			return evPage.Events[i].EventID
		}
	}
	t.Fatalf("expected work_blocked event for %s in %+v", participant, evPage.Events)
	return ""
}

func assertFailedHeadAndReworkSuppressRequestReview(t *testing.T, f workAPI) {
	t.Helper()
	ctx := t.Context()
	req := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]any{
		"project_id": f.project, "goal": "Failed head and rework suppress request_review",
	}, 200))
	basePath := "/acp/v1/requests/" + req.ID
	coord := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/coordinator", "", nil, 200))
	started := workDecode[domain.Request](t, f.call(coord, "POST", basePath+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	card := workDecode[domain.RequestCard](t, f.call(coord, "POST", basePath+"/cards", uuid.NewV4().String(), map[string]string{"title": "C1"}, 200))
	dev := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", basePath+"/credentials/"+card.ID, "", nil, 200))

	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "development", "expected_version": 1}, 200)
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "y.txt", "y1\n", "y1")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "expected_version": 2, "revision": sha1}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 3, "reason": "ok"}, 200)

	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": sha1, "verification": "v1"}, 200)
	claimed, err := f.store.ClaimReview(ctx, f.project, 3)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: %+v %v", claimed, err)
	}
	exit1 := 1
	if _, err := f.store.FinishReview(ctx, claimed, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	}, 3); err != nil {
		t.Fatal(err)
	}

	// 1. After round 1 fails (1/3), sha1 is still accepted -> must NOT advertise request_review!
	showFailed := workDecode[domain.Request](t, f.call(coord, "GET", basePath, "", nil, 200))
	bFailed := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	for _, b := range []domain.RequestReviewBudget{*showFailed.ReviewBudget, bFailed} {
		if slices.Contains(b.AvailableActions, "request_review") ||
			!strings.Contains(b.UnavailableReasons["request_review"], "new revision") {
			t.Fatalf("failed sha1 must suppress request_review: %+v", b)
		}
	}

	// 2. While card is in rework_requested -> must NOT advertise request_review!
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "rework", "expected_version": 4, "reason": "fix"}, 200)
	bRework := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if slices.Contains(bRework.AvailableActions, "request_review") ||
		!strings.Contains(bRework.UnavailableReasons["request_review"], "all cards must be accepted") {
		t.Fatalf("rework_requested card must suppress request_review: %+v", bRework)
	}

	// 3. After developer commits sha2 and coordinator accepts sha2 -> request_review IS advertised and succeeds!
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "y.txt", "y2\n", "y2")
	f.call(dev, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "resubmit", "expected_version": 5, "revision": sha2}, 200)
	f.call(coord, "POST", basePath+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{"state": "review", "review_action": "accept", "expected_version": 6, "reason": "fixed"}, 200)
	bReady := workDecode[domain.RequestReviewBudget](t, f.call(coord, "GET", basePath+"/reviews/budget", "", nil, 200))
	if !slices.Contains(bReady.AvailableActions, "request_review") {
		t.Fatalf("accepted fix sha2 must advertise request_review: %+v", bReady)
	}
	f.call(coord, "POST", basePath+"/reviews", uuid.NewV4().String(), map[string]any{"revision": sha2, "verification": "v2"}, 200)
}
