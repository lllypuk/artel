package app_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func createTaskResultRequestEnv(t *testing.T, goal string) (*store.Store, *app.RequestWorkspaces, domain.Project, domain.Request, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	s, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ws := app.NewRequestWorkspaces(s, dataDir)

	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runActivityAppGit(t, repoDir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("init\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runActivityAppGit(t, repoDir, "add", "README.md")
	runActivityAppGit(t, repoDir, "commit", "-q", "-m", "init")
	baseSHA := runActivityAppGit(t, repoDir, "rev-parse", "HEAD")

	svc := app.New(s)
	projName := "task-result-repo"
	projRes, err := svc.Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	res, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "create", Actor: domain.RequestOwner,
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID:       proj.ID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolTaskResult,
	})
	if err != nil {
		t.Fatalf("create task_result_v1 request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatalf("start task_result_v1 request: %v", err)
	}
	return s, ws, proj, req, baseSHA
}

func mustAddSlice1Card(t *testing.T, ws *app.RequestWorkspaces, reqID, title string, deps ...string) domain.RequestCard {
	t.Helper()
	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title: title, DependsOn: deps,
		Spec: &domain.TaskSpec{
			Subject:            title,
			DeliverableKind:    domain.DeliverableKindGit,
			DeliveryTarget:     domain.DeliveryTargetLocal,
			ExpectedResult:     "Verified local Git deliverable for " + title,
			AcceptanceCriteria: "Changes match task goal and pass verification",
			VerificationMethod: "go test ./...",
		},
	})
	if err != nil {
		t.Fatalf("add-card %s: %v", title, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func assertCardPatchFiles(t *testing.T, ws *app.RequestWorkspaces, reqID, cardID, scope string, mustInclude, mustExclude []string) {
	t.Helper()
	patch, err := ws.InspectCardDiffPatch(t.Context(), reqID, cardID, scope)
	if err != nil || !patch.Available {
		t.Fatalf("InspectCardDiffPatch(%s,%s): patch=%+v err=%v", cardID, scope, patch, err)
	}
	for _, want := range mustInclude {
		if !strings.Contains(patch.Patch, want) {
			t.Fatalf("expected %s diff (%s) to include %q:\n%s", cardID, scope, want, patch.Patch)
		}
	}
	for _, forbid := range mustExclude {
		if strings.Contains(patch.Patch, forbid) {
			t.Fatalf("expected %s diff (%s) to exclude %q:\n%s", cardID, scope, forbid, patch.Patch)
		}
	}
}

func mustCardWorkspace(t *testing.T, s *store.Store, cardID, wantBase string) store.RequestWorkspace {
	t.Helper()
	cws, ok, err := s.CardWorkspace(t.Context(), cardID)
	if err != nil || !ok || cws.Branch != store.CardWorkspaceBranchPrefix+cardID || cws.BaseRevision != wantBase {
		t.Fatalf("unexpected card %s workspace: %+v ok=%v err=%v wantBase=%s", cardID, cws, ok, err, wantBase)
	}
	return cws
}

// Observable failure: in task_result_v1, two independent tasks from one request
// must get isolated artel/task/<card-id> branches and worktrees (never colliding
// with artel/request/<req> or mixing commits), task A must be independently
// accepted with a clean diff BEFORE sibling D finishes, dependent task B must
// branch from A's verified head (task diff = B only, chain diff = A+B without D),
// and divergent multi-parent Git dependencies must fail closed.
func TestTaskResultV1IsolatedCardWorktreesDiffChainAndDivergentMultiDep(t *testing.T) {
	ctx := t.Context()
	s, ws, _, req, baseSHA := createTaskResultRequestEnv(t, "Deliver independent A and D plus B depending on A")

	cardA := mustAddSlice1Card(t, ws, req.ID, "Task A: independent fix")
	cardD := mustAddSlice1Card(t, ws, req.ID, "Task D: independent module")
	cardB := mustAddSlice1Card(t, ws, req.ID, "Task B: feature on top of A", cardA.ID)

	cardA = mustWorkspaceMove(t, ws, req.ID, cardA.ID, cardA.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	cardD = mustWorkspaceMove(t, ws, req.ID, cardD.ID, cardD.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	wsA := mustCardWorkspace(t, s, cardA.ID, baseSHA)
	wsD := mustCardWorkspace(t, s, cardD.ID, baseSHA)
	if wsA.WorktreePath == wsD.WorktreePath {
		t.Fatalf("sibling tasks must not share worktree path: %s", wsA.WorktreePath)
	}

	shaA := commitWorktreeFile(t, wsA.WorktreePath, "fix_a.txt", "fix A\n", "task A fix")
	shaD := commitWorktreeFile(t, wsD.WorktreePath, "mod_d.txt", "module D\n", "task D module")

	cardA = mustWorkspaceMove(t, ws, req.ID, cardA.ID, cardA.ID, store.RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Reason: "submit A"})
	cardA = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardA.ID, store.RequestInput{State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept A"})
	if cardA.State != "done" || cardA.ResultState == nil || cardA.ResultState.AcceptedResultVersion != 1 {
		t.Fatalf("expected card A done immediately upon acceptance, got %+v", cardA)
	}
	assertCardPatchFiles(t, ws, req.ID, cardA.ID, "task", []string{"fix_a.txt"}, []string{"mod_d.txt"})

	if _, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
		Verification: "ok", Summary: "premature",
	}); err == nil {
		t.Fatal("expected request close to fail while B and D remain unfinished")
	}

	cardB = mustWorkspaceMove(t, ws, req.ID, cardB.ID, cardB.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	wsB := mustCardWorkspace(t, s, cardB.ID, shaA)
	shaB := commitWorktreeFile(t, wsB.WorktreePath, "feat_b.txt", "feature B\n", "task B feature")
	cardB = mustWorkspaceMove(t, ws, req.ID, cardB.ID, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Reason: "submit B"})
	cardB = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept B"})

	assertCardPatchFiles(t, ws, req.ID, cardB.ID, "task", []string{"feat_b.txt"}, []string{"fix_a.txt", "mod_d.txt"})
	assertCardPatchFiles(t, ws, req.ID, cardB.ID, "chain", []string{"feat_b.txt", "fix_a.txt"}, []string{"mod_d.txt"})

	cardD = mustWorkspaceMove(t, ws, req.ID, cardD.ID, cardD.ID, store.RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD, Reason: "submit D"})
	_ = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardD.ID, store.RequestInput{State: "review", ExpectedVersion: cardD.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept D"})

	cardM := mustAddSlice1Card(t, ws, req.ID, "Task M: divergent multi-dep", cardA.ID, cardD.ID)
	mustWorkspaceFailMove(t, ws, req.ID, cardM.ID, cardM.ID, store.RequestInput{State: "development", ExpectedVersion: 1}, "conflict")
}

// Observable failure: an independent multi-deliverable task_result_v1 request
// must close cleanly once all its independent tasks are done WITHOUT requiring
// unrelated branches to be stacked on one linear branch, and a single-feature
// indivisible task request (negative control) must close with 1 task carrying
// its verified single-commit revision.
func TestTaskResultV1MultiDeliverableAndSingleTaskClose(t *testing.T) {
	ctx := t.Context()
	s, ws, _, req, _ := createTaskResultRequestEnv(t, "Ship independent A and D")

	addLocal := func(title string) domain.RequestCard {
		return mustAddSlice1Card(t, ws, req.ID, title)
	}
	cardA := addLocal("Independent A")
	cardD := addLocal("Independent D")

	finishCard := func(c domain.RequestCard, file, content string) domain.RequestCard {
		c = mustWorkspaceMove(t, ws, req.ID, c.ID, c.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
		cws, ok, err := s.CardWorkspace(ctx, c.ID)
		if err != nil || !ok {
			t.Fatalf("CardWorkspace(%s): ok=%v err=%v", c.ID, ok, err)
		}
		sha := commitWorktreeFile(t, cws.WorktreePath, file, content, "commit "+file)
		c = mustWorkspaceMove(t, ws, req.ID, c.ID, c.ID, store.RequestInput{State: "review", ExpectedVersion: c.Version, Revision: sha})
		return mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, c.ID, store.RequestInput{State: "review", ExpectedVersion: c.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accepted"})
	}
	cardA = finishCard(cardA, "a.go", "package a\n")
	cardD = finishCard(cardD, "d.go", "package d\n")

	// Multi-deliverable close with a foreign/unverified SHA must fail closed (never stored as Request.Result.Revision).
	cwsA, _, _ := s.CardWorkspace(ctx, cardA.ID)
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     cwsA.BaseRevision,
		Verification: "attempt bogus SHA",
		Summary:      "must reject non-empty revision on multi-task close",
		CardVersions: []string{cardA.ID + "@4", cardD.ID + "@4"},
	}); err == nil {
		t.Fatal("expected multi-task close with non-empty revision to fail closed")
	}

	closeRes, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Verification: "both A and D verified independently",
		Summary:      "Completed independent deliverables A and D.",
		CardVersions: []string{
			cardA.ID + "@4",
			cardD.ID + "@4",
		},
	})
	if err != nil {
		t.Fatalf("close multi-deliverable task_result_v1: %v", err)
	}
	var closed domain.Request
	_ = json.Unmarshal(closeRes.Body, &closed)
	if closed.State != "done" || closed.Result == nil || closed.Result.Revision != "" || len(closed.Result.Cards) != 2 {
		t.Fatalf("unexpected closed multi-deliverable request: %+v", closed)
	}

	// Negative control: one indivisible feature + tests stays a single task and closes with its exact SHA.
	s2, ws2, _, req2, _ := createTaskResultRequestEnv(t, "Implement indivisible feature with its tests")
	c1 := mustAddSlice1Card(t, ws2, req2.ID, "Feature X with unit tests")
	c1 = mustWorkspaceMove(t, ws2, req2.ID, c1.ID, c1.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	cws1, ok, err := s2.CardWorkspace(ctx, c1.ID)
	if err != nil || !ok {
		t.Fatalf("CardWorkspace(c1): ok=%v err=%v", ok, err)
	}
	sha1 := commitWorktreeFile(t, cws1.WorktreePath, "feat_x_test.go", "package x\n", "feature X + tests")
	c1 = mustWorkspaceMove(t, ws2, req2.ID, c1.ID, c1.ID, store.RequestInput{State: "review", ExpectedVersion: c1.Version, Revision: sha1})
	c1 = mustWorkspaceMove(t, ws2, req2.ID, domain.Coordinator, c1.ID, store.RequestInput{State: "review", ExpectedVersion: c1.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "verified feature + tests"})

	closeRes2, err := ws2.MutateRequest(ctx, store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: req2.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Verification: "unit tests pass",
		Summary:      "Implemented feature X with tests in one indivisible task.",
	})
	if err != nil {
		t.Fatalf("close single-task request: %v", err)
	}
	var closed2 domain.Request
	_ = json.Unmarshal(closeRes2.Body, &closed2)
	if closed2.State != "done" || closed2.Result == nil || closed2.Result.Revision != sha1 || len(closed2.Result.Cards) != 1 {
		t.Fatalf("unexpected single-task close result: %+v", closed2)
	}
}

// Observable failure: when upstream B advances from B@v1 to B@v2 after C@v1 was
// accepted, resubmitting C from C's stale worktree without incorporating B@v2
// MUST fail closed in real Git ancestry verification (never recording C@v2 as
// depending on B@v2 when its commit lacks B@v2). Once C merges B@v2 and commits
// C@v2, resubmission succeeds and C@v2's task diff is strictly shaB2..shaC2.
func TestTaskResultV1ResubmitRejectsStaleDependencyAncestryAndSucceedsAfterMerge(t *testing.T) {
	ctx := t.Context()
	s, ws, _, req, _ := createTaskResultRequestEnv(t, "Reverify C against updated upstream B")

	cardB := mustAddSlice1Card(t, ws, req.ID, "Upstream B")
	cardC := mustAddSlice1Card(t, ws, req.ID, "Downstream C", cardB.ID)

	cardB = mustWorkspaceMove(t, ws, req.ID, cardB.ID, cardB.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	wsB, _, _ := s.CardWorkspace(ctx, cardB.ID)
	shaB1 := commitWorktreeFile(t, wsB.WorktreePath, "b.txt", "b v1\n", "B v1")
	cardB = mustWorkspaceMove(t, ws, req.ID, cardB.ID, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1})
	cardB = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept B v1"})

	cardC = mustWorkspaceMove(t, ws, req.ID, cardC.ID, cardC.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	wsC := mustCardWorkspace(t, s, cardC.ID, shaB1)
	shaC1 := commitWorktreeFile(t, wsC.WorktreePath, "c.txt", "c v1\n", "C v1")
	cardC = mustWorkspaceMove(t, ws, req.ID, cardC.ID, cardC.ID, store.RequestInput{State: "review", ExpectedVersion: cardC.Version, Revision: shaC1})
	cardC = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardC.ID, store.RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept C v1"})

	// Rework B -> B@v2 accepted; already-done C is invalidated to review/reverify_required.
	cardB = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardB.ID, store.RequestInput{State: "done", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionRework, Reason: "rework B"})
	shaB2 := commitWorktreeFile(t, wsB.WorktreePath, "b.txt", "b v2\n", "B v2")
	cardB = mustWorkspaceMove(t, ws, req.ID, cardB.ID, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaB2})
	_ = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardB.ID, store.RequestInput{State: "review", ExpectedVersion: cardB.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept B v2"})

	cardC = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardC.ID, store.RequestInput{State: "review", ExpectedVersion: cardC.Version + 1, ReviewAction: domain.CardReviewActionRework, Reason: "update C for B v2"})

	// Stale commit in C's worktree WITHOUT incorporating shaB2 MUST fail closed!
	staleShaC := commitWorktreeFile(t, wsC.WorktreePath, "c.txt", "c stale v2\n", "C stale without B v2")
	mustWorkspaceFailMove(t, ws, req.ID, cardC.ID, cardC.ID, store.RequestInput{
		State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: staleShaC,
	}, "conflict")

	// Merge shaB2 into C's worktree and commit C@v2 -> resubmit and accept succeed, and task diff is strictly shaB2..shaC2!
	runActivityAppGit(t, wsC.WorktreePath, "merge", "--no-edit", shaB2)
	shaC2 := commitWorktreeFile(t, wsC.WorktreePath, "c.txt", "c v2 on B v2\n", "C v2 incorporating B v2")
	cardC = mustWorkspaceMove(t, ws, req.ID, cardC.ID, cardC.ID, store.RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionResubmit, Revision: shaC2})
	cardC = mustWorkspaceMove(t, ws, req.ID, domain.Coordinator, cardC.ID, store.RequestInput{State: "review", ExpectedVersion: cardC.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept C v2"})
	if cardC.State != "done" || cardC.ResultState == nil || cardC.ResultState.AcceptedResultVersion != 2 {
		t.Fatalf("expected C done v2, got %+v", cardC)
	}
	assertCardPatchFiles(t, ws, req.ID, cardC.ID, "task", []string{"c.txt"}, []string{"b.txt"})
}
