package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

type candidateCommitFixture struct {
	db      *store.Store
	ws      *RequestWorkspaces
	projID  string
	repoDir string
	reqID   string
	cardID  string
	cardVer int64
	claim   string
	wtPath  string
	baseSHA string
}

func setupCandidateCommitFixture(t *testing.T) candidateCommitFixture {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	if err := os.Chmod(dataDir, 0o700); err != nil { // #nosec G302 -- private test dir
		t.Fatal(err)
	}
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repoDir, revA, _ := setupTwoCommitRepoForPinTest(t)
	projName := "cand-commit-proj"
	resProj, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	var proj domain.Project
	if err := json.Unmarshal(resProj.Body, &proj); err != nil {
		t.Fatal(err)
	}
	ws := NewRequestWorkspaces(db, dataDir)

	resCreate, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "test candidate commit", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req := decodeRequestResult(t, resCreate)

	resStart, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start request: %v", err)
	}
	started := decodeRequestResult(t, resStart)

	resCard, err := ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{
		Title: "dev card",
	})
	if err != nil {
		t.Fatalf("add card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(resCard.Body, &card); err != nil {
		t.Fatal(err)
	}
	work := handoffCoordToDevCard(t, db, ws, proj.ID, req.ID, card.ID, started.Workspace.Branch, revA)
	resDevMove, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID, Claim: work.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "development", ExpectedVersion: card.Version,
	})
	if err != nil {
		t.Fatalf("move planned->development: %v", err)
	}
	if err := json.Unmarshal(resDevMove.Body, &card); err != nil {
		t.Fatal(err)
	}
	return candidateCommitFixture{
		db:      db,
		ws:      ws,
		projID:  proj.ID,
		repoDir: repoDir,
		reqID:   req.ID,
		cardID:  card.ID,
		cardVer: card.Version,
		claim:   work.Assignment.Claim,
		wtPath:  started.Workspace.Path,
		baseSHA: revA,
	}
}

func handoffCoordToDevCard(t *testing.T, db *store.Store, ws *RequestWorkspaces, projID, reqID, cardID, branch, verifiedHead string) *store.ClaimedProjectWork {
	t.Helper()
	ctx := t.Context()
	coordWork, err := db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{})
	if err != nil || coordWork == nil || coordWork.Assignment == nil || coordWork.Assignment.Participant != domain.Coordinator {
		t.Fatalf("claim coordinator: work=%+v err=%v", coordWork, err)
	}
	if err := db.StartACPPrompt(ctx, coordWork.Assignment, "sess-coord-1", "prof-key"); err != nil {
		t.Fatalf("start coord prompt: %v", err)
	}
	if _, err := ws.MutateRequest(ctx, store.RequestTarget{
		Action: "message", Actor: domain.Coordinator, RequestID: reqID, Claim: coordWork.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{
		Recipient: cardID, Text: "please implement dev card",
	}); err != nil {
		t.Fatalf("coord message to dev card: %v", err)
	}
	if err := db.FinishACP(ctx, coordWork.Assignment, ""); err != nil {
		t.Fatalf("finish coord: %v", err)
	}
	work, err := db.ClaimProjectWork(ctx, projID, store.ProjectWorkClaimOptions{})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.Participant != cardID {
		t.Fatalf("claim dev card: work=%+v err=%v", work, err)
	}
	meta := store.ACPTurnStart{}
	if branch != "" && verifiedHead != "" {
		meta.VerifiedBranch = &branch
		meta.VerifiedHead = &verifiedHead
	}
	if err := db.StartACPPromptWithMeta(ctx, work.Assignment, "sess-dev-1", "prof-key", meta); err != nil {
		t.Fatalf("start dev prompt: %v", err)
	}
	return work
}

func submitFixtureCandidate(t *testing.T, f candidateCommitFixture, summary string) domain.CandidateCommitIntent {
	t.Helper()
	key := uuid.NewV4().String()
	target := store.RequestTarget{Action: "submit-candidate", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: f.claim}
	res, err := f.db.SubmitCandidateCommitIntent(t.Context(), target, key, f.cardVer, summary)
	if err != nil {
		t.Fatalf("SubmitCandidateCommitIntent: %v", err)
	}
	if res.Status != http.StatusAccepted {
		t.Fatalf("status=%d want 202", res.Status)
	}
	// Replay with same key returns exact same 202.
	replay, err := f.db.SubmitCandidateCommitIntent(t.Context(), target, key, f.cardVer, summary)
	if err != nil || replay.Status != http.StatusAccepted || string(replay.Body) != string(res.Body) {
		t.Fatalf("replay mismatch: status=%d err=%v", replay.Status, err)
	}
	// Second submit on same claim under a NEW key must fail with 409 conflict (#352).
	_, dupErr := f.db.SubmitCandidateCommitIntent(t.Context(), target, uuid.NewV4().String(), f.cardVer, summary)
	assertConflictError(t, dupErr, "second submit-candidate on same claim with new key")

	var intent domain.CandidateCommitIntent
	if err := json.Unmarshal(res.Body, &intent); err != nil {
		t.Fatal(err)
	}
	return intent
}

func TestCandidateCommitCrashBeforeAndAfterCASAndRecovery(t *testing.T) {
	t.Run("crash_after_prepared_before_cas", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "feature.txt"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: add feature.txt")

		// While open intent exists, RecoverACP must NOT tear down the running claim,
		// and ClaimProjectWork must NOT schedule anyone on this request.
		if err := f.db.RecoverACP(t.Context()); err != nil {
			t.Fatalf("RecoverACP with open intent: %v", err)
		}
		if w, err := f.db.ClaimProjectWork(t.Context(), f.projID, store.ProjectWorkClaimOptions{}); err != nil || w != nil {
			t.Fatalf("expected no claim while commit intent open, got work=%+v err=%v", w, err)
		}

		// Simulate daemon crash right AFTER durable 'prepared' and BEFORE Git CAS.
		var preparedSHA string
		crashErr := errors.New("simulated crash before CAS")
		_, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterPreparedBeforeCAS: func(_, targetSHA string) error {
				preparedSHA = targetSHA
				return crashErr
			},
		})
		if !errors.Is(err, crashErr) {
			t.Fatalf("expected simulated pre-CAS crash, got %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("branch tip=%q want unchanged %q before CAS", gotTip, f.baseSHA)
		}

		// Restart reconciliation applies the EXACT same preparedSHA via one CAS and closes assignment cleanly.
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits pre-CAS: %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != preparedSHA {
			t.Fatalf("after recovery tip=%q want exact prepared %q", gotTip, preparedSHA)
		}
		if status := runGitForPinTest(t, f.wtPath, "status", "--porcelain"); status != "" {
			t.Fatalf("expected clean worktree after recovery, got %q", status)
		}
		cardRaw, err := f.db.ReadRequest(t.Context(), store.RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: f.reqID, CardID: f.cardID}, store.RequestQuery{})
		if err != nil {
			t.Fatalf("read card: %v", err)
		}
		card := cardRaw.(domain.RequestCard)
		if card.State != "review" || card.Revision != preparedSHA {
			t.Fatalf("card state=%s rev=%s want review @ %s", card.State, card.Revision, preparedSHA)
		}
	})

	t.Run("crash_after_cas_before_sqlite_applied", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "part2.txt"), []byte("part2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: add part2.txt")

		var casSHA string
		crashErr := errors.New("simulated crash after CAS")
		_, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterCASBeforeSQLite: func(_, targetSHA string) error {
				casSHA = targetSHA
				return crashErr
			},
		})
		if !errors.Is(err, crashErr) {
			t.Fatalf("expected simulated post-CAS crash, got %v", err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits post-CAS: %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != casSHA {
			t.Fatalf("after post-CAS recovery tip=%q want exact %q (no second commit)", gotTip, casSHA)
		}
		cardRaw, err := f.db.ReadRequest(t.Context(), store.RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: f.reqID, CardID: f.cardID}, store.RequestQuery{})
		if err != nil {
			t.Fatalf("read card: %v", err)
		}
		card := cardRaw.(domain.RequestCard)
		if card.State != "review" || card.Revision != casSHA {
			t.Fatalf("card state=%s rev=%s want review @ %s", card.State, card.Revision, casSHA)
		}
	})
}

func TestCandidateCommitGuardsForbiddenPathsTipDriftAndNoImplicitCommit(t *testing.T) {
	t.Run("forbidden_sensitive_dirty_path_fails_closed", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "attempt with secret file")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil {
			t.Fatalf("expected clean fail-closed abort, got err=%v", err)
		}
		if res.Status != domain.CandidateCommitAborted {
			t.Fatalf("status=%s want aborted", res.Status)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("branch tip moved despite forbidden .env: %s != %s", gotTip, f.baseSHA)
		}
	})

	t.Run("gitignored_untracked_file_fails_closed_and_archive_blocked_while_intent_open", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, ".gitignore"), []byte("*.generated.go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.wtPath, "schema.generated.go"), []byte("package gen\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.wtPath, "ok.txt"), []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: untracked ignored generated file")
		// Archiving the project while an open candidate commit intent exists MUST fail with 409 (#375).
		archivedTrue := true
		_, archErr := New(f.db).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+f.projID, Command{
			Action: EditProject, ProjectID: f.projID, Archived: &archivedTrue, ExpectedVersion: 1,
		})
		assertConflictError(t, archErr, "archive project with open candidate commit intent")

		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil {
			t.Fatalf("expected clean fail-closed abort, got err=%v", err)
		}
		if res.Status != domain.CandidateCommitAborted {
			t.Fatalf("status=%s want aborted for untracked ignored file", res.Status)
		}
		if !strings.Contains(res.FailureReason, "ignored or excluded") {
			t.Fatalf("expected clear ignored-files abort reason, got %q", res.FailureReason)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("branch tip moved despite untracked ignored file: %s != %s", gotTip, f.baseSHA)
		}
	})

	t.Run("tip_drift_and_tampered_index_fail_closed", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "ok.txt"), []byte("v1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: ok.txt")
		// Crash after prepared, then drift branch tip externally before recovery.
		crashErr := errors.New("crash before CAS")
		_, _ = f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterPreparedBeforeCAS: func(_, _ string) error { return crashErr },
		})
		if err := os.WriteFile(filepath.Join(f.wtPath, "foreign.txt"), []byte("foreign\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "foreign.txt")
		runGitForPinTest(t, f.wtPath, "commit", "-m", "external drift")
		driftedTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD")

		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits on drift: %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != driftedTip {
			t.Fatalf("recovery overwrote drifted tip: got %s want %s", gotTip, driftedTip)
		}
	})

	t.Run("dirty_files_without_submit_candidate_never_commit", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "unsubmitted.txt"), []byte("draft\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits: %v", err)
		}
		if err := f.db.RecoverACP(t.Context()); err != nil {
			t.Fatalf("RecoverACP: %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("dirty tree without submit_candidate must never commit: %s != %s", gotTip, f.baseSHA)
		}
	})
}

func TestCandidateCommitStagedUnstagedAndValidationGuards(t *testing.T) {
	t.Run("staged_and_unstaged_changes_commit_cleanly", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "staged.txt"), []byte("S\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "staged.txt")
		if err := os.WriteFile(filepath.Join(f.wtPath, "unstaged.txt"), []byte("U\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: staged + unstaged")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil {
			t.Fatalf("finalize staged+unstaged: %v", err)
		}
		if res.Status != domain.CandidateCommitApplied || res.TargetSHA == "" {
			t.Fatalf("status=%s target=%s want applied", res.Status, res.TargetSHA)
		}
		if st := runGitForPinTest(t, f.wtPath, "status", "--porcelain"); st != "" {
			t.Fatalf("expected clean tree after staged+unstaged commit, got %q", st)
		}
	})

	t.Run("rejects_oversized_summary_and_equal_sha_foreign_branch", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		target := store.RequestTarget{Action: "submit-candidate", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: f.claim}
		_, err := f.db.SubmitCandidateCommitIntent(t.Context(), target, uuid.NewV4().String(), f.cardVer, strings.Repeat("x", 4097))
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "invalid_request" {
			t.Fatalf("expected 400 invalid_request for 4097-byte summary, got %v", err)
		}
		if err := os.WriteFile(filepath.Join(f.wtPath, "x.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: x")
		// Switch worktree HEAD to an equal-SHA foreign branch -> MUST abort fail-closed.
		runGitForPinTest(t, f.wtPath, "checkout", "-q", "-b", "foreign-equal-sha")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil {
			t.Fatalf("finalize on foreign branch: %v", err)
		}
		if res.Status != domain.CandidateCommitAborted {
			t.Fatalf("expected aborted on equal-SHA foreign branch, got %s", res.Status)
		}
	})
	t.Run("force_added_ignored_file_is_preserved_in_candidate_commit", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, ".gitignore"), []byte("*.ignored\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.wtPath, "fixture.ignored"), []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "-f", "fixture.ignored")
		if err := os.WriteFile(filepath.Join(f.wtPath, "normal.txt"), []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: keep force-added ignored fixture")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil || res.Status != domain.CandidateCommitApplied {
			t.Fatalf("finalize force-added ignored: status=%s err=%v", res.Status, err)
		}
		treeFiles := runGitForPinTest(t, f.wtPath, "ls-tree", "-r", "--name-only", res.TargetSHA)
		if !strings.Contains(treeFiles, "fixture.ignored") || !strings.Contains(treeFiles, "normal.txt") {
			t.Fatalf("expected both fixture.ignored and normal.txt in commit tree, got:\n%s", treeFiles)
		}
		if st := runGitForPinTest(t, f.wtPath, "status", "--porcelain"); st != "" {
			t.Fatalf("expected clean tree after force-added commit, got %q", st)
		}
	})
}

func TestCandidateCommitWorktreeIdentityReplacementAbortsSubmitted(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	if err := os.WriteFile(filepath.Join(f.wtPath, "rep.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = submitFixtureCandidate(t, f, "feat: replaced .git file")
	// Replace linked worktree's .git file with identical content on a new inode -> ErrWorkspaceReplaced.
	gitFile := filepath.Join(f.wtPath, ".git")
	// #nosec G304 -- test worktree .git file inside t.TempDir().
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	tmpGit := filepath.Join(f.wtPath, ".git.new")
	// #nosec G703 -- fixed filename inside test worktree t.TempDir().
	if err := os.WriteFile(tmpGit, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpGit, gitFile); err != nil {
		t.Fatal(err)
	}
	// RecoverCandidateCommits MUST deterministically abort the submitted intent (not loop forever).
	if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
		t.Fatalf("expected clean deterministic abort on ErrWorkspaceReplaced, got err=%v", err)
	}
	open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
	if err != nil || open != nil {
		t.Fatalf("expected submitted intent aborted after ErrWorkspaceReplaced, got %+v err=%v", open, err)
	}
}

func TestCandidateCommitPrePrepareDriftReviewGuardAndAbort(t *testing.T) {
	t.Run("drift_before_prepared_fails_closed", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		intent := submitFixtureCandidate(t, f, "feat: pre-prepare drift")
		if intent.ExpectedTip != f.baseSHA {
			t.Fatalf("expected_tip=%q want %q", intent.ExpectedTip, f.baseSHA)
		}
		// Advance branch tip externally BEFORE PrepareCandidateCommit runs.
		if err := os.WriteFile(filepath.Join(f.wtPath, "drift.txt"), []byte("drift\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "drift.txt")
		runGitForPinTest(t, f.wtPath, "commit", "-m", "external pre-prepare drift")
		driftedTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD")

		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil {
			t.Fatalf("finalize on pre-prepare drift: %v", err)
		}
		if res.Status != domain.CandidateCommitAborted {
			t.Fatalf("expected aborted on pre-prepare drift, got %s", res.Status)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != driftedTip {
			t.Fatalf("branch tip moved despite pre-prepare drift: %s != %s", gotTip, driftedTip)
		}
	})

	t.Run("review_without_rework_requested_rejected_before_202", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		// Commit directly and move card to review (review_status=pending, NOT rework_requested).
		if err := os.WriteFile(filepath.Join(f.wtPath, "r.txt"), []byte("r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "r.txt")
		runGitForPinTest(t, f.wtPath, "commit", "-m", "review commit")
		rev := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD")
		moveRes, err := f.ws.MutateRequest(t.Context(), store.RequestTarget{
			Action: "move", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: f.claim,
		}, uuid.NewV4().String(), store.RequestInput{
			State: "review", ExpectedVersion: f.cardVer, Revision: rev,
		})
		if err != nil {
			t.Fatalf("move to review: %v", err)
		}
		var card domain.RequestCard
		if err := json.Unmarshal(moveRes.Body, &card); err != nil {
			t.Fatal(err)
		}
		_, err = f.db.SubmitCandidateCommitIntent(t.Context(), store.RequestTarget{
			Action: "submit-candidate", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: f.claim,
		}, uuid.NewV4().String(), card.Version, "should reject without rework_requested")
		assertConflictError(t, err, "submit-candidate on review card without rework_requested")
	})
}

func TestCandidateCommitAbortAfter202UnblocksRequest(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	if err := os.WriteFile(filepath.Join(f.wtPath, "aborted.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	intent := submitFixtureCandidate(t, f, "feat: aborted turn")
	// Simulate turn failure (reason != "") after 202.
	aborted, err := f.db.AbortCandidateCommitIntent(t.Context(), intent.ID, "developer turn failed after candidate submission", store.ACPTurnFinish{
		FailureKind: "rpc_error",
	})
	if err != nil {
		t.Fatalf("AbortCandidateCommitIntent: %v", err)
	}
	if aborted.Status != domain.CandidateCommitAborted {
		t.Fatalf("status=%s want aborted", aborted.Status)
	}
	// Restart recovery must NOT commit aborted intent's dirty files.
	if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
		t.Fatalf("RecoverCandidateCommits: %v", err)
	}
	if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
		t.Fatalf("aborted intent committed dirty file: %s != %s", gotTip, f.baseSHA)
	}
	// Verify RequestEventWorkBlocked was recorded for the aborted candidate commit.
	eventsPage, err := f.db.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: f.reqID, Limit: 100})
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	foundBlock := false
	for _, ev := range eventsPage.Events {
		if ev.Kind == domain.RequestEventWorkBlocked && ev.BlockSource == domain.RequestBlockSourceACP && ev.Participant == f.cardID {
			foundBlock = true
			break
		}
	}
	if !foundBlock {
		t.Fatalf("expected work_blocked ACP event for card after abort")
	}
	// Verify requestNoActiveExecutor is no longer wedged: owner message to blocked card unblocks and claims it cleanly.
	if _, err := f.ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "message", Actor: domain.RequestOwner, RequestID: f.reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Recipient: f.cardID, Text: "please retry after aborted commit",
	}); err != nil {
		t.Fatalf("owner unblock message to dev card: %v", err)
	}
	work, err := f.db.ClaimProjectWork(t.Context(), f.projID, store.ProjectWorkClaimOptions{})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.Participant != f.cardID {
		t.Fatalf("expected dev card claimable after abort + owner unblock, got work=%+v err=%v", work, err)
	}
}

func TestCandidateCommitAfterCASBeforeSyncUnstageAndWorkerAbort(t *testing.T) {
	t.Run("crash_after_cas_before_index_sync_preserves_prepared_and_reconciles", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "sync.txt"), []byte("sync\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: sync crash test")
		var casSHA string
		crashErr := errors.New("simulated crash right after update-ref before read-tree")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterCASBeforeSync: func(_, targetSHA string) error {
				casSHA = targetSHA
				return crashErr
			},
		})
		if !errors.Is(err, crashErr) || res.Status != domain.CandidateCommitPrepared {
			t.Fatalf("expected preserved prepared intent on post-CAS pre-sync crash, got status=%s err=%v", res.Status, err)
		}
		// Branch tip moved, index NOT yet synced. Simulate a transient index.lock
		// during the first recovery attempt -> RecoverCandidateCommits MUST preserve
		// 'prepared' (never abort!), and a subsequent recovery MUST finish cleanly!
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != casSHA {
			t.Fatalf("branch tip=%q want %q", gotTip, casSHA)
		}
		idxPath := runGitForPinTest(t, f.wtPath, "rev-parse", "--git-path", "index")
		if !filepath.IsAbs(idxPath) {
			idxPath = filepath.Join(f.wtPath, idxPath)
		}
		lockPath := idxPath + ".lock"
		// 1. Foreign index.lock -> RecoverCandidateCommits MUST preserve prepared AND NEVER delete foreign lock!
		if err := os.WriteFile(lockPath, []byte("foreign git lock\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err == nil {
			t.Fatalf("expected recovery error while foreign index.lock is held")
		}
		if _, statErr := os.Stat(lockPath); statErr != nil {
			t.Fatalf("foreign index.lock was improperly removed: %v", statErr)
		}
		stillOpen, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || stillOpen == nil || stillOpen.Status != domain.CandidateCommitPrepared {
			t.Fatalf("expected intent to stay prepared after foreign lock error, got %+v err=%v", stillOpen, err)
		}
		// 2. Replace with daemon-owned sentinel lock (simulating SIGKILL during index publish):
		// RecoverCandidateCommits MUST remove ONLY its own sentinel lock and reconcile cleanly!
		if err := os.WriteFile(lockPath, worktree.CandidateIndexLockSentinel(intent.ID), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits with daemon-owned sentinel lock: %v", err)
		}
		if st := runGitForPinTest(t, f.wtPath, "status", "--porcelain"); st != "" {
			t.Fatalf("expected clean worktree after pre-sync recovery, got %q", st)
		}
	})
}

func TestCandidateCommitUnavailableRepoPostCASPreservesPrepared(t *testing.T) {
	t.Run("crash_after_cas_with_temporarily_unavailable_repo_preserves_prepared_until_restored", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "unavail.txt"), []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: unavailable repo post-CAS")
		var casSHA string
		crashErr := errors.New("crash after CAS")
		_, _ = f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterCASBeforeSQLite: func(_, targetSHA string) error {
				casSHA = targetSHA
				return crashErr
			},
		})
		// Temporarily move worktree aside so mgr.Verify fails on restart -> MUST NOT abort prepared!
		movedPath := f.wtPath + ".temporarily-offline"
		if err := os.Rename(f.wtPath, movedPath); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err == nil {
			t.Fatalf("expected recovery error while worktree offline")
		}
		stillOpen, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || stillOpen == nil || stillOpen.Status != domain.CandidateCommitPrepared {
			t.Fatalf("expected prepared preserved while repo offline, got %+v err=%v", stillOpen, err)
		}
		// Restore worktree -> next recovery reconciles exact casSHA with one submission!
		if err := os.Rename(movedPath, f.wtPath); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits after repo restored: %v", err)
		}
		cardRaw, err := f.db.ReadRequest(t.Context(), store.RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: f.reqID, CardID: f.cardID}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		card := cardRaw.(domain.RequestCard)
		if card.State != "review" || card.Revision != casSHA {
			t.Fatalf("card state=%s rev=%s want review @ %s", card.State, card.Revision, casSHA)
		}
	})

	t.Run("unstaging_staged_file_after_prepared_fails_closed_before_cas", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		if err := os.WriteFile(filepath.Join(f.wtPath, "a.txt"), []byte("a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runGitForPinTest(t, f.wtPath, "add", "a.txt")
		intent := submitFixtureCandidate(t, f, "feat: staged then unstaged")
		crashErr := errors.New("pause after prepared")
		_, _ = f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
			AfterPreparedBeforeCAS: func(_, _ string) error { return crashErr },
		})
		// Unstage a.txt without modifying worktree file -> index_tree_oid changes back to baseTree -> MUST fail closed!
		runGitForPinTest(t, f.wtPath, "reset", "-q", "HEAD", "a.txt")
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("RecoverCandidateCommits: %v", err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("branch moved despite unstaged index drift: %s != %s", gotTip, f.baseSHA)
		}
	})
}

func TestCandidateCommitMissingStartHeadAndWorkerAbortTelemetry(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	// Abort first turn via real worker pool method with reason != "" and non-zero usage telemetry.
	if err := os.WriteFile(filepath.Join(f.wtPath, "w.txt"), []byte("w\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = submitFixtureCandidate(t, f, "feat: worker abort")
	pool := &acpWorkerPool{w: &ACPWorkers{Database: f.db}, workspaces: f.ws}
	totalTok := int64(1234)
	handled, err := pool.finalizeOpenCandidateCommitIntent(t.Context(), &store.ACPAssignment{
		ProjectID: f.projID, RequestID: f.reqID, Participant: f.cardID, Claim: f.claim,
	}, "adapter failed after 202", false, store.ACPTurnFinish{
		FailureKind:    "rpc_error",
		PromptFinished: true,
		Usage:          store.ACPTurnUsage{TotalTokens: &totalTok},
	})
	if err != nil || !handled {
		t.Fatalf("finalizeOpenCandidateCommitIntent: handled=%v err=%v", handled, err)
	}
	if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
		t.Fatalf("worker abort committed file: %s != %s", gotTip, f.baseSHA)
	}
	// Verify full acp_turns telemetry (usage_total_tokens) was persisted via finishACPTurn!
	report, err := f.db.RequestMetrics(t.Context(), store.RequestMetricsQuery{RequestID: f.reqID})
	if err != nil {
		t.Fatalf("RequestMetrics: %v", err)
	}
	if report.Usage.TotalTokens.Total == nil || *report.Usage.TotalTokens.Total < totalTok {
		t.Fatalf("expected persisted total tokens >= %d, got %+v", totalTok, report.Usage.TotalTokens)
	}
	// Unblock card and start a turn WITHOUT start_head -> SubmitCandidateCommitIntent MUST reject 409 before 202!
	if _, err := f.ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "message", Actor: domain.RequestOwner, RequestID: f.reqID,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: f.cardID, Text: "retry"}); err != nil {
		t.Fatal(err)
	}
	w2, err := f.db.ClaimProjectWork(t.Context(), f.projID, store.ProjectWorkClaimOptions{})
	if err != nil || w2 == nil || w2.Assignment == nil {
		t.Fatalf("claim w2: %+v %v", w2, err)
	}
	if err := f.db.StartACPPrompt(t.Context(), w2.Assignment, "sess-no-head", "pk"); err != nil {
		t.Fatal(err)
	}
	_, noHeadErr := f.db.SubmitCandidateCommitIntent(t.Context(), store.RequestTarget{
		Action: "submit-candidate", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: w2.Assignment.Claim,
	}, uuid.NewV4().String(), f.cardVer, "missing start head")
	assertConflictError(t, noHeadErr, "submit-candidate without verified turn start_head")
}

func TestCandidateCommitMarkerlessUnmergedIndexAborts(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	// Create a markerless unmerged UU index record (stages 1, 2, 3) with NO
	// MERGE_HEAD / CHERRY_PICK_HEAD / REBASE_HEAD operation marker.
	b2Path := filepath.Join(f.wtPath, "conflict.txt")
	if err := os.WriteFile(b2Path, []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b1 := runGitForPinTest(t, f.wtPath, "hash-object", "-w", b2Path)
	if err := os.WriteFile(b2Path, []byte("ours\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b2 := runGitForPinTest(t, f.wtPath, "hash-object", "-w", b2Path)
	if err := os.WriteFile(b2Path, []byte("theirs\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b3 := runGitForPinTest(t, f.wtPath, "hash-object", "-w", b2Path)
	indexInfo := "100644 " + b1 + " 1\tconflict.txt\n" +
		"100644 " + b2 + " 2\tconflict.txt\n" +
		"100644 " + b3 + " 3\tconflict.txt\n"
	// #nosec G204 -- fixed local git executable in test t.TempDir().
	cmd := exec.CommandContext(t.Context(), "git", "-C", f.wtPath, "update-index", "--index-info")
	cmd.Stdin = strings.NewReader(indexInfo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git update-index --index-info: %v\n%s", err, out)
	}
	_ = submitFixtureCandidate(t, f, "feat: markerless unmerged conflict")
	// RecoverCandidateCommits MUST deterministically abort the submitted intent
	// rather than letting git write-tree fail as an operational error forever.
	if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
		t.Fatalf("expected deterministic abort on markerless UU index, got err=%v", err)
	}
	open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
	if err != nil || open != nil {
		t.Fatalf("expected submitted intent aborted after UU index, got %+v err=%v", open, err)
	}
	if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
		t.Fatalf("branch tip moved despite UU index: %s != %s", gotTip, f.baseSHA)
	}
}

func TestCandidateCommitPostCASIgnoredFilePreservesPrepared(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	if err := os.WriteFile(filepath.Join(f.wtPath, ".gitignore"), []byte("*.generated.tmp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.wtPath, "feature.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	intent := submitFixtureCandidate(t, f, "feat: post-cas ignored file guard")
	var casSHA string
	crashErr := errors.New("crash after CAS before SQLite")
	_, _ = f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, &CandidateCommitHooks{
		AfterCASBeforeSQLite: func(_, targetSHA string) error {
			casSHA = targetSHA
			return crashErr
		},
	})
	// Create an untracked ignored file AFTER CAS before restart recovery.
	ignoredPath := filepath.Join(f.wtPath, "postcas.generated.tmp")
	if err := os.WriteFile(ignoredPath, []byte("secret-or-artifact\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Recovery MUST NOT reconcile while the ignored file exists and MUST
	// preserve 'prepared' (never abort a post-CAS intent!).
	if err := f.ws.RecoverCandidateCommits(t.Context()); !errors.Is(err, worktree.ErrIgnoredCandidateFiles) {
		t.Fatalf("expected ErrIgnoredCandidateFiles on post-CAS recovery with ignored file, got %v", err)
	}
	stillOpen, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
	if err != nil || stillOpen == nil || stillOpen.Status != domain.CandidateCommitPrepared {
		t.Fatalf("expected prepared preserved on post-CAS ignored file, got %+v err=%v", stillOpen, err)
	}
	// Once the ignored file is removed, recovery reconciles cleanly to review @ casSHA.
	if err := os.Remove(ignoredPath); err != nil {
		t.Fatal(err)
	}
	if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
		t.Fatalf("RecoverCandidateCommits after removing ignored file: %v", err)
	}
	cardRaw, err := f.db.ReadRequest(t.Context(), store.RequestTarget{
		Action: "card", Actor: domain.RequestOwner, RequestID: f.reqID, CardID: f.cardID,
	}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	card := cardRaw.(domain.RequestCard)
	if card.State != "review" || card.Revision != casSHA {
		t.Fatalf("card state=%s rev=%s want review @ %s", card.State, card.Revision, casSHA)
	}
}

func prepareAcceptedCardAAndOpenIntentB(t *testing.T, f candidateCommitFixture) (domain.RequestCard, domain.CandidateCommitIntent) {
	t.Helper()
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(f.wtPath, "a.txt"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitForPinTest(t, f.wtPath, "add", "a.txt")
	runGitForPinTest(t, f.wtPath, "commit", "-m", "card A")
	revA := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD")
	moveRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: f.cardID, RequestID: f.reqID, CardID: f.cardID, Claim: f.claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: f.cardVer, Revision: revA})
	if err != nil {
		t.Fatalf("move card A to review: %v", err)
	}
	var cardA domain.RequestCard
	if err := json.Unmarshal(moveRes.Body, &cardA); err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishACP(ctx, &store.ACPAssignment{ProjectID: f.projID, RequestID: f.reqID, Participant: f.cardID, Claim: f.claim}, ""); err != nil {
		t.Fatal(err)
	}
	accRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.reqID, CardID: f.cardID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionAccept, Reason: "accept A",
	})
	if err != nil {
		t.Fatalf("accept card A: %v", err)
	}
	if err := json.Unmarshal(accRes.Body, &cardA); err != nil {
		t.Fatal(err)
	}
	addBRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "add-card", Actor: domain.Coordinator, RequestID: f.reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Title: "card B", DependsOn: []string{f.cardID},
	})
	if err != nil {
		t.Fatalf("add card B: %v", err)
	}
	var cardB domain.RequestCard
	if err := json.Unmarshal(addBRes.Body, &cardB); err != nil {
		t.Fatal(err)
	}
	wsRec, _, err := f.db.RequestWorkspace(ctx, f.reqID)
	if err != nil {
		t.Fatal(err)
	}
	workB := handoffCoordToDevCard(t, f.db, f.ws, f.projID, f.reqID, cardB.ID, wsRec.Branch, revA)
	devBRes, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "move", Actor: cardB.ID, RequestID: f.reqID, CardID: cardB.ID, Claim: workB.Assignment.Claim,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: cardB.Version})
	if err != nil {
		t.Fatalf("move B to development: %v", err)
	}
	if err := json.Unmarshal(devBRes.Body, &cardB); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.wtPath, "b.txt"), []byte("b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	subRes, err := f.db.SubmitCandidateCommitIntent(ctx, store.RequestTarget{
		Action: "submit-candidate", Actor: cardB.ID, RequestID: f.reqID, CardID: cardB.ID, Claim: workB.Assignment.Claim,
	}, uuid.NewV4().String(), cardB.Version, "feat: card B candidate")
	if err != nil {
		t.Fatalf("submit-candidate B: %v", err)
	}
	var intentB domain.CandidateCommitIntent
	if err := json.Unmarshal(subRes.Body, &intentB); err != nil {
		t.Fatal(err)
	}
	return cardA, intentB
}

func TestCandidateCommitFencesConcurrentDependencyRework(t *testing.T) {
	f := setupCandidateCommitFixture(t)
	cardA, intentB := prepareAcceptedCardAAndOpenIntentB(t, f)
	// While card B's candidate commit intent is open, manual coordinator rework on
	// dependency card A MUST be rejected with 409 so B's version cannot drift!
	_, reworkErr := f.ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: f.reqID, CardID: cardA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ExpectedVersion: cardA.Version, ReviewAction: domain.CardReviewActionRework, Reason: "racy rework",
	})
	assertConflictError(t, reworkErr, "rework dependency A while B has open candidate commit intent")
	// Finalizing card B's candidate commit MUST then succeed cleanly!
	doneB, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intentB, store.ACPTurnFinish{}, nil)
	if err != nil || doneB.Status != domain.CandidateCommitApplied {
		t.Fatalf("finalize B: status=%s err=%v", doneB.Status, err)
	}
}

func TestCandidateCommitRelativeTMPDIRAndDeterministicSentinels(t *testing.T) {
	t.Run("relative_tmpdir_still_commits_cleanly", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		relTmpHost := t.TempDir()
		t.Chdir(relTmpHost)
		t.Setenv("TMPDIR", ".")
		if err := os.WriteFile(filepath.Join(f.wtPath, "reltmp.txt"), []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: relative TMPDIR")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil || res.Status != domain.CandidateCommitApplied {
			t.Fatalf("expected clean commit under TMPDIR=., got status=%s err=%v", res.Status, err)
		}
	})

	t.Run("deterministic_sentinels_and_deleted_worktree_abort_submitted", func(t *testing.T) {
		for _, err := range []error{worktree.ErrActivityOutputLimit, worktree.ErrWorkspaceLost, worktree.ErrBranchCollision} {
			if !isDeterministicCandidateWorktreeFailure(err) {
				t.Fatalf("expected %v to be deterministic for submitted intents", err)
			}
		}
		if !strings.Contains(SafeWorkspaceReason(worktree.ErrActivityOutputLimit), "too many untracked files") {
			t.Fatalf("unexpected SafeWorkspaceReason(ErrActivityOutputLimit): %q", SafeWorkspaceReason(worktree.ErrActivityOutputLimit))
		}
		f := setupCandidateCommitFixture(t)
		_ = submitFixtureCandidate(t, f, "feat: deleted worktree pre-CAS")
		if err := os.RemoveAll(f.wtPath); err != nil {
			t.Fatal(err)
		}
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("expected clean abort when worktree deleted pre-CAS, got %v", err)
		}
		open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || open != nil {
			t.Fatalf("expected submitted intent aborted when worktree deleted pre-CAS, got %+v err=%v", open, err)
		}
	})
}

func TestCandidateCommitSpecialFilesAndPermissions(t *testing.T) {
	t.Run("fifo_replacing_tracked_file_aborts_deterministically", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		tracked := filepath.Join(f.wtPath, "a.txt")
		if err := os.Remove(tracked); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(tracked, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		_ = submitFixtureCandidate(t, f, "feat: fifo tracked replacement")
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("expected deterministic abort on FIFO replacing tracked file, got err=%v", err)
		}
		open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || open != nil {
			t.Fatalf("expected submitted intent aborted on FIFO replacement, got %+v err=%v", open, err)
		}
	})

	t.Run("unreadable_regular_file_aborts_deterministically", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("chmod 000 still readable as root")
		}
		f := setupCandidateCommitFixture(t)
		unreadable := filepath.Join(f.wtPath, "locked.txt")
		if err := os.WriteFile(unreadable, []byte("secret\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
		_ = submitFixtureCandidate(t, f, "feat: unreadable file")
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("expected deterministic abort on chmod 000 file, got err=%v", err)
		}
		open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || open != nil {
			t.Fatalf("expected submitted intent aborted on unreadable file, got %+v err=%v", open, err)
		}
	})

	t.Run("tracked_file_replaced_by_directory_commits_cleanly", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		tracked := filepath.Join(f.wtPath, "a.txt")
		if err := os.Remove(tracked); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(tracked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tracked, "index.md"), []byte("dir\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: replace tracked file with dir")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil || res.Status != domain.CandidateCommitApplied {
			t.Fatalf("expected tracked-file-to-dir commit to succeed, got status=%s err=%v", res.Status, err)
		}
	})
}

func TestCandidateCommitTMPDIRInsideWorktreeAndSafeCRLFConversion(t *testing.T) {
	t.Run("tmpdir_equal_to_worktree_never_leaks_temp_index_into_commit", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		t.Chdir(f.wtPath)
		t.Setenv("TMPDIR", f.wtPath)
		if err := os.WriteFile(filepath.Join(f.wtPath, "clean.txt"), []byte("clean\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		intent := submitFixtureCandidate(t, f, "feat: TMPDIR equals worktree")
		res, err := f.ws.FinalizeSubmittedCandidateCommit(t.Context(), intent, store.ACPTurnFinish{}, nil)
		if err != nil || res.Status != domain.CandidateCommitApplied {
			t.Fatalf("expected clean commit when TMPDIR==wtPath, got status=%s err=%v", res.Status, err)
		}
		treeFiles := runGitForPinTest(t, f.wtPath, "ls-tree", "-r", "--name-only", res.TargetSHA)
		if strings.Contains(treeFiles, "artel-cand-idx") || strings.Contains(treeFiles, "artel-snap-idx") {
			t.Fatalf("temp index leaked into commit tree:\n%s", treeFiles)
		}
		if st := runGitForPinTest(t, f.wtPath, "status", "--porcelain"); st != "" {
			t.Fatalf("expected clean tree after commit with TMPDIR==wtPath, got %q", st)
		}
	})

	t.Run("safecrlf_irreversible_eol_aborts_deterministically", func(t *testing.T) {
		f := setupCandidateCommitFixture(t)
		runGitForPinTest(t, f.wtPath, "config", "core.safecrlf", "true")
		if err := os.WriteFile(filepath.Join(f.wtPath, ".gitattributes"), []byte("*.crlf text\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.wtPath, "mixed.crlf"), []byte("line1\nline2\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = submitFixtureCandidate(t, f, "feat: irreversible crlf")
		if err := f.ws.RecoverCandidateCommits(t.Context()); err != nil {
			t.Fatalf("expected deterministic abort on core.safecrlf=true conversion error, got %v", err)
		}
		open, err := f.db.OpenCandidateCommitIntentForClaim(t.Context(), f.claim)
		if err != nil || open != nil {
			t.Fatalf("expected submitted intent aborted after safecrlf failure, got %+v err=%v", open, err)
		}
		if gotTip := runGitForPinTest(t, f.wtPath, "rev-parse", "HEAD"); gotTip != f.baseSHA {
			t.Fatalf("branch tip moved despite safecrlf failure: %s != %s", gotTip, f.baseSHA)
		}
	})
}
