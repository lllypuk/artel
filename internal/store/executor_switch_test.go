package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestSwitchExecutorNeverClearsRevmuxOrAcceptanceCheckBlock(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProject(t, s, "switch-gate-proj")
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "external gate block preservation", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "card-1"}); err != nil {
		t.Fatal(err)
	}

	verA := strings.Repeat("a", 64)
	verB := strings.Repeat("b", 64)
	resolve := func(name, ver string) func() (SwitchExecutorResolvedProfile, error) {
		return func() (SwitchExecutorResolvedProfile, error) {
			return SwitchExecutorResolvedProfile{Name: name, Version: ver}, nil
		}
	}

	for _, src := range []string{domain.RequestBlockSourceReview, domain.RequestBlockSourceAcceptanceCheck} {
		// Place coordinator into phase='blocked' with a real work_blocked event from src.
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='blocked', claim='' WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		ev := domain.RequestEvent{
			EventID:     uuid.NewV4().String(),
			Kind:        domain.RequestEventWorkBlocked,
			RequestID:   req.ID,
			ProjectID:   proj.ID,
			OccurredAt:  "2026-12-28T15:00:00Z",
			BlockSource: src,
			Participant: domain.Coordinator,
		}
		if src == domain.RequestBlockSourceReview {
			ev.ReviewID = uuid.NewV4().String()
			ev.ReviewState = string(domain.RequestReviewFailed)
		} else {
			ev.CheckRunID = uuid.NewV4().String()
			ev.CheckState = string(domain.AcceptanceCheckFailed)
		}
		if err := insertRequestEventTx(ctx, tx, ev); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// Switching coordinator MUST fail closed with 409 Conflict and keep phase='blocked'.
		_, err = s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
			Role: domain.ExecutorRoleCoordinator, Profile: "coord-alt", Version: verA,
		}, resolve("coord-alt", verA))
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "conflict" {
			t.Fatalf("src=%s coordinator switch: expected conflict, got %v", src, err)
		}

		// Switching developer MUST NOT unblock coordinator or resume the request!
		if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
			Role: domain.ExecutorRoleDeveloper, Profile: "dev-alt", Version: verB,
		}, resolve("dev-alt", verB)); err != nil {
			t.Fatalf("src=%s developer switch: %v", src, err)
		}
		var phase string
		if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&phase); err != nil || phase != "blocked" {
			t.Fatalf("src=%s coordinator phase=%q err=%v want blocked", src, phase, err)
		}
		if w, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{}); err != nil || w != nil {
			t.Fatalf("src=%s request resumed despite external gate block: work=%+v err=%v", src, w, err)
		}
	}
}

func setupShowProjectionFixture(t *testing.T, s *Store, pinnedSHA, wsBaseSHA, targetSHA string) (req domain.Request, card domain.RequestCard, intentID, claimID, idemKey, devSummary string) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProject(t, s, "v060-show-proj")
	reqRes, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "verify owner-only show projections", ProtocolVersion: domain.RequestProtocolReviewFlow,
	}, &RequestCommitGuard{
		VerifiedCreateBase: &VerifiedCreateBase{
			ProjectID:     proj.ID,
			ProjectRoot:   proj.RootPath,
			BaseRevision:  pinnedSHA,
			RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "card-alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  wsBaseSHA,
		Branch:        "artel/request/" + req.ID,
		WorktreePath:  filepath.Join(proj.RootPath, ".wt", req.ID),
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatal(err)
	}
	verAlt := strings.Repeat("d", 64)
	if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Role: domain.ExecutorRoleDeveloper, Profile: "pi-alt", Version: verAlt,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "pi-alt", Version: verAlt}, nil
	}); err != nil {
		t.Fatal(err)
	}
	intentID = uuid.NewV4().String()
	claimID = uuid.NewV4().String()
	idemKey = uuid.NewV4().String()
	devSummary = "internal-dev-summary-must-not-leak"
	if _, err := s.db.ExecContext(ctx, `INSERT INTO candidate_commit_intents
 (id,request_id,card_id,card_version,claim,attempt_no,idempotency_key,summary,expected_tip,tree_oid,target_sha,status,failure_reason,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		intentID, req.ID, card.ID, 2, claimID, 2, idemKey, devSummary, wsBaseSHA, strings.Repeat("4", 40), targetSHA, "prepared", "", "2026-12-28T16:00:00Z", "2026-12-28T16:01:00Z",
	); err != nil {
		t.Fatal(err)
	}
	return req, card, intentID, claimID, idemKey, devSummary
}

func readShowRequestOrFatal(t *testing.T, s *Store, actor, reqID string) domain.Request {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: actor, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatalf("actor=%s ReadRequest show: %v", actor, err)
	}
	req, ok := raw.(domain.Request)
	if !ok {
		t.Fatalf("expected domain.Request, got %T", raw)
	}
	return req
}

func assertOwnerShowV060Fields(t *testing.T, ownerReq domain.Request, pinnedSHA, wsBaseSHA, targetSHA, intentID string, forbidden []string) {
	t.Helper()
	if ownerReq.PinnedBaseRevision != pinnedSHA {
		t.Fatalf("PinnedBaseRevision=%q want %q", ownerReq.PinnedBaseRevision, pinnedSHA)
	}
	if ownerReq.Workspace == nil || ownerReq.Workspace.BaseRevision != wsBaseSHA {
		t.Fatalf("Workspace.BaseRevision=%+v want %q", ownerReq.Workspace, wsBaseSHA)
	}
	if len(ownerReq.ProfileOverrides) != 1 || ownerReq.ProfileOverrides[0].ProfileName != "pi-alt" || ownerReq.ProfileOverrides[0].AttemptNo != 2 {
		t.Fatalf("unexpected ProfileOverrides: %+v", ownerReq.ProfileOverrides)
	}
	if ownerReq.ActiveCandidateCommit == nil || ownerReq.ActiveCandidateCommit.ID != intentID || ownerReq.ActiveCandidateCommit.Status != domain.CandidateCommitPrepared || ownerReq.ActiveCandidateCommit.TargetSHA != targetSHA {
		t.Fatalf("unexpected ActiveCandidateCommit: %+v", ownerReq.ActiveCandidateCommit)
	}
	ownerJSON, err := json.Marshal(ownerReq)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbid := range forbidden {
		if strings.Contains(string(ownerJSON), forbid) {
			t.Fatalf("owner show JSON leaked internal field %q: %s", forbid, ownerJSON)
		}
	}
}

func insertTestCandidateCommitIntent(t *testing.T, s *Store, reqID, cardID string, attempt int, expectedTip, targetSHA, status, failureReason, ts string) string {
	t.Helper()
	id := uuid.NewV4().String()
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO candidate_commit_intents
 (id,request_id,card_id,card_version,claim,attempt_no,idempotency_key,summary,expected_tip,target_sha,status,failure_reason,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		id, reqID, cardID, 2, uuid.NewV4().String(), attempt, uuid.NewV4().String(), "s", expectedTip, targetSHA, status, failureReason, ts, ts,
	); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestReadShowRequestOwnerOnlyV060Projections(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	pinnedSHA := strings.Repeat("1", 40)
	wsBaseSHA := strings.Repeat("2", 40)
	targetSHA := strings.Repeat("3", 40)
	req, card, intentID, claimID, idemKey, devSummary := setupShowProjectionFixture(t, s, pinnedSHA, wsBaseSHA, targetSHA)

	// Owner receives pinned base separately from workspace base, overrides, and active candidate summary without internal claim/summary.
	ownerReq := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID)
	assertOwnerShowV060Fields(t, ownerReq, pinnedSHA, wsBaseSHA, targetSHA, intentID, []string{claimID, idemKey, devSummary})

	// Non-owner callers (coordinator and developer card participant) MUST NOT receive overrides or candidate commit summary.
	for _, actor := range []string{domain.Coordinator, card.ID} {
		peerReq := readShowRequestOrFatal(t, s, actor, req.ID)
		if len(peerReq.ProfileOverrides) != 0 || peerReq.ActiveCandidateCommit != nil {
			t.Fatalf("actor=%s leaked owner-only fields: overrides=%+v cc=%+v", actor, peerReq.ProfileOverrides, peerReq.ActiveCandidateCommit)
		}
	}

	// Verify computed fields are never persisted into work_requests.record.
	var storedRecord string
	if err := s.db.QueryRowContext(ctx, `SELECT record FROM work_requests WHERE id=?`, req.ID).Scan(&storedRecord); err != nil {
		t.Fatal(err)
	}
	for _, forbid := range []string{"profile_overrides", "active_candidate_commit"} {
		if strings.Contains(storedRecord, forbid) {
			t.Fatalf("work_requests.record must not persist %q: %s", forbid, storedRecord)
		}
	}

	// Once intent transitions to applied, ActiveCandidateCommit clears to nil.
	if _, err := s.db.ExecContext(ctx, `UPDATE candidate_commit_intents SET status='applied' WHERE id=?`, intentID); err != nil {
		t.Fatal(err)
	}
	if cc := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID).ActiveCandidateCommit; cc != nil {
		t.Fatalf("expected nil ActiveCandidateCommit after applied, got %+v", cc)
	}

	// An aborted latest intent on an open request is surfaced to the owner with its failure reason.
	abortID := insertTestCandidateCommitIntent(t, s, req.ID, card.ID, 3, wsBaseSHA, "", "aborted", "ignored untracked file: build.log", "2026-12-28T16:06:00Z")
	ccAbort := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID).ActiveCandidateCommit
	if ccAbort == nil || ccAbort.ID != abortID || ccAbort.Status != domain.CandidateCommitAborted || ccAbort.FailureReason != "ignored untracked file: build.log" {
		t.Fatalf("expected aborted candidate commit summary, got %+v", ccAbort)
	}

	// A subsequent successful intent supersedes the older abort and clears ActiveCandidateCommit.
	insertTestCandidateCommitIntent(t, s, req.ID, card.ID, 4, wsBaseSHA, targetSHA, "applied", "", "2026-12-28T16:08:00Z")
	if ccSuperseded := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID).ActiveCandidateCommit; ccSuperseded != nil {
		t.Fatalf("successful retry must clear prior aborted candidate commit, got %+v", ccSuperseded)
	}

	// Insert a fresh abort before closing the request to verify requestClosed hides it.
	insertTestCandidateCommitIntent(t, s, req.ID, card.ID, 5, wsBaseSHA, "", "aborted", "second abort", "2026-12-28T16:10:00Z")

	// Once the request is closed, an older aborted intent must no longer surface as ActiveCandidateCommit.
	closedReq := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID)
	closedReq.State = domain.RequestClosedExternal
	closedReq.ProfileOverrides = nil
	closedReq.ActiveCandidateCommit = nil
	rawClosed, err := json.Marshal(closedReq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE work_requests SET record=? WHERE id=?`, string(rawClosed), req.ID); err != nil {
		t.Fatal(err)
	}
	if ccClosed := readShowRequestOrFatal(t, s, domain.RequestOwner, req.ID).ActiveCandidateCommit; ccClosed != nil {
		t.Fatalf("closed request must hide prior aborted candidate commit, got %+v", ccClosed)
	}
}
