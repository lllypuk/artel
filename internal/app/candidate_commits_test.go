package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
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
		ProjectID: proj.ID, Goal: "test candidate commit",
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
	work := handoffCoordToDevCard(t, db, ws, proj.ID, req.ID, card.ID)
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

func handoffCoordToDevCard(t *testing.T, db *store.Store, ws *RequestWorkspaces, projID, reqID, cardID string) *store.ClaimedProjectWork {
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
	if err := db.StartACPPrompt(ctx, work.Assignment, "sess-dev-1", "prof-key"); err != nil {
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
