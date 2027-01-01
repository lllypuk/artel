package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func assertCoordinatorIdleAndSiblingAcceptWhileBDecisionOpen(
	t *testing.T, s *Store, projID, reqID string, cardD domain.RequestCard, workD *ClaimedProjectWork,
) {
	t.Helper()
	ctx := t.Context()
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'`, reqID); err != nil {
		t.Fatal(err)
	}
	coordIdleClaim, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 2})
	if err != nil || coordIdleClaim == nil || coordIdleClaim.Assignment == nil || coordIdleClaim.Assignment.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claimable while B has review-bound decision and D review is running, got %+v err=%v", coordIdleClaim, err)
	}
	if err := s.StartACPPrompt(ctx, coordIdleClaim.Assignment, "s-coord-idle", "k-coord"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coordIdleClaim.Assignment, ""); err != nil {
		t.Fatalf("FinishACP coordinator with zero handoff while B review decision open and D review active: %v", err)
	}
	var coordPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, reqID).Scan(&coordPhase); err != nil || coordPhase != "idle" {
		t.Fatalf("expected coordinator phase=idle (no false no_handoff), got %q err=%v", coordPhase, err)
	}
	if _, err := s.FinishCardReview(ctx, workD.Review, passReviewFinish(), 2); err != nil {
		t.Fatalf("FinishCardReview(D pass): %v", err)
	}
	coordAcceptClaim, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 2})
	if err != nil || coordAcceptClaim == nil || coordAcceptClaim.Assignment == nil || coordAcceptClaim.Assignment.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator woken to accept D while B's review decision remains open, got %+v err=%v", coordAcceptClaim, err)
	}
	if err := s.StartACPPrompt(ctx, coordAcceptClaim.Assignment, "s-coord-acc", "k-coord"); err != nil {
		t.Fatal(err)
	}
	cardD = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardD.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardD.Version, Reason: "accept D independently",
	})
	if cardD.State != "done" {
		t.Fatalf("expected D accepted to done while B decision open, got %q", cardD.State)
	}
	if err := s.FinishACP(ctx, coordAcceptClaim.Assignment, ""); err != nil {
		t.Fatalf("FinishACP coordinator after accepting D: %v", err)
	}
}

// Observable failure (Navigator Finding #7): an open review-bound owner
// decision on card B MUST scope only to B (and B's dependents) and MUST NOT
// block independent sibling card D's developer turn, D's card-request-review,
// D's pending card_reviews execution, or coordinator turns processing D.
func TestTaskResultV1ReviewBoundDecisionOnBDoesNotBlockSiblingD(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s3-f7.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-s3-f7")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Decision scoping across sibling cards")
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D", nil, nil)
	baseRev := strings.Repeat("a", 40)
	shaB1 := strings.Repeat("b", 40)
	shaD1 := strings.Repeat("d", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardD.ID, baseRev)

	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB1, Evidence: "B v1"})
	if cw, cErr := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 2}); cErr == nil && cw != nil && cw.Assignment != nil && cw.Assignment.Participant == domain.Coordinator {
		mustCompleteACPTurn(t, s, cw.Assignment, func() {
			mustRequestCardReview(t, s, req.ID, cardB.ID, shaB1, "B v1", 2)
		})
	} else {
		mustRequestCardReview(t, s, req.ID, cardB.ID, shaB1, "B v1", 2)
	}
	rvB1 := mustClaimAndFinishCardReview(t, s, proj.ID, cardB.ID, 2, failReviewFinish(1))

	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "ask", Actor: domain.Coordinator, RequestID: req.ID,
	}, uuid.NewV4().String(), RequestInput{
		Question: "How should B proceed?", Scope: "card B review", ReviewID: rvB1.ID,
		Options: []string{"rework", "pause"}, Recommendation: "rework",
	}); err != nil {
		t.Fatalf("ask review-bound decision for B: %v", err)
	}
	// Rework B and resubmit a fresh shaB2 so the rejection below proves B's open
	// review-bound decision blocks card-request-review (not unchanged-failed-SHA).
	cardB = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardB.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardB.Version, Reason: "rework B",
	})
	shaB2 := strings.Repeat("e", 40)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardB.Version, Revision: shaB2, Evidence: "B v2",
	})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB2, Verification: "retry fresh shaB2"}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err == nil || !strings.Contains(err.Error(), "decision") {
		t.Fatalf("expected B card-request-review on fresh shaB2 to be blocked specifically by B's open review decision, got %v", err)
	}

	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: cardD.Version})
	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD1, Evidence: "D v1"})

	coordClaim, err := s.ClaimACP(ctx, proj.ID)
	if err != nil || coordClaim == nil || coordClaim.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claimable for sibling D despite B's review-bound decision, got %+v err=%v", coordClaim, err)
	}
	if err := s.StartACPPrompt(ctx, coordClaim, "s-coord-d", "k-coord"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, Claim: coordClaim.Claim, RequestID: req.ID, CardID: cardD.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaD1, Verification: "D v1"}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err != nil {
		t.Fatalf("expected sibling D card-request-review to succeed despite B's review-bound decision, got %v", err)
	}
	if err := s.FinishACP(ctx, coordClaim, ""); err != nil {
		t.Fatalf("FinishACP coordinator after queuing D review: %v", err)
	}
	workD, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 2})
	if err != nil || workD == nil || workD.Review == nil || workD.Review.CardID != cardD.ID {
		t.Fatalf("expected ClaimProjectWork to claim D's pending review while B's question is open, got %+v err=%v", workD, err)
	}
	assertCoordinatorIdleAndSiblingAcceptWhileBDecisionOpen(t, s, proj.ID, req.ID, cardD, workD)
}

// Observable failure (Navigator Finding #6): reworking accepted card A when
// dependent card B has an open prepared candidate_commit_intents row MUST fail
// closed 409 so B's post-CAS candidate commit recovery cannot be corrupted.
func TestTaskResultV1OpenCandidateIntentBlocksUpstreamReworkInvalidation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s3-f6.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProjectWithReviewMode(t, s, "tr-s3-f6", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Upstream rework blocked by open candidate intent")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B", []string{cardA.ID}, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, shaA)

	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A ok"})
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A"})

	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	// Claim developer turn for B so SubmitCandidateCommitIntent passes turn ownership check.
	if cw, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2}); err == nil && cw != nil && cw.Assignment != nil && cw.Assignment.Participant == domain.Coordinator {
		mustCompleteACPTurn(t, s, cw.Assignment, func() {
			_, _ = s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
				Recipient: domain.RequestOwner, Text: "waiting for B",
			})
		})
	}
	wB, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wB == nil || wB.Assignment == nil || wB.Assignment.Participant != cardB.ID {
		t.Fatalf("expected claim for B developer turn, got %+v err=%v", wB, err)
	}
	if err := s.StartACPPromptWithMeta(ctx, wB.Assignment, "sess-b", "prof", ACPTurnStart{TurnStartHead: &shaA}); err != nil {
		t.Fatal(err)
	}
	intentRes, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{
		Action: "submit-candidate", Actor: cardB.ID, RequestID: req.ID, CardID: cardB.ID, Claim: wB.Assignment.Claim,
	}, uuid.NewV4().String(), cardB.Version, "B candidate")
	if err != nil {
		t.Fatalf("SubmitCandidateCommitIntent(B): %v", err)
	}
	var intent struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(intentRes.Body, &intent); err != nil || intent.ID == "" {
		t.Fatalf("decode candidate commit intent: body=%s err=%v", intentRes.Body, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE candidate_commit_intents SET status='prepared', target_sha=? WHERE id=?`, strings.Repeat("b", 40), intent.ID); err != nil {
		t.Fatalf("mark candidate intent prepared: %v", err)
	}

	// Coordinator trying to rework A while dependent B has a prepared candidate commit MUST fail closed 409!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "done", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "rework A",
	}); err == nil {
		t.Fatal("expected rework on A to fail closed 409 while dependent B has an open prepared candidate_commit_intent")
	}
}

// Observable failure (Navigator Findings #5 & #9): artifact submission must
// require non-empty evidence and cap artifact_content at 192 KiB so valid
// payloads fit inside the 256 KiB HTTP JSON envelope.
func TestTaskResultV1ArtifactEvidenceRequiredAnd192KiBLimit(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s3-art.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProjectWithReviewMode(t, s, "tr-s3-art", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Artifact evidence and size limit")
	card := mustAddTaskResultCard(t, s, req.ID, "Artifact Note", nil, &domain.TaskSpec{
		Subject: "audit", ExpectedResult: "report", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "has findings", VerificationMethod: "review",
	})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})

	// Missing evidence rejected!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: card.Version, ArtifactContent: "# Report\n",
	}); err == nil {
		t.Fatal("expected artifact submit without evidence to be rejected")
	}
	// >192 KiB rejected!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: card.Version,
		ArtifactContent: strings.Repeat("x", 192*1024+1),
		Evidence:        "too big",
	}); err == nil {
		t.Fatal("expected >192 KiB artifact_content to be rejected")
	}
	// Exactly 192 KiB with non-empty evidence accepted!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: card.Version,
		ArtifactContent: strings.Repeat("a", 192*1024),
		Evidence:        "verified 192 KiB report",
	}); err != nil {
		t.Fatalf("expected 192 KiB artifact with evidence to succeed, got %v", err)
	}
}

// Observable failure (Navigator Finding #1 defense-in-depth CAS): resolving a
// stale v1 unknown delivery as confirm_succeeded when v2 is the card's current
// accepted result MUST NOT overwrite v2's publication_state or move v2 to done.
func TestTaskResultV1StaleV1DeliveryConfirmDoesNotCompleteV2(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-s3-f1-cas.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProjectWithReviewMode(t, s, "tr-s3-f1-cas", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Stale v1 delivery CAS protection")
	card := mustAddTaskResultCard(t, s, req.ID, "MR Card CAS", nil, &domain.TaskSpec{
		Subject: "mr", ExpectedResult: "mr", DeliverableKind: domain.DeliverableKindGit,
		DeliveryTarget: domain.DeliveryTargetMR, AcceptanceCriteria: "ok", VerificationMethod: "test",
	})
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)

	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accept v1"})
	// Rework to v2 and accept v2 (card is now in pull_request at v2 / sha2).
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{State: "pull_request", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "rework to v2"})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2, Evidence: "v2"})
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accept v2"})

	// Insert a stale historical unknown delivery pinned to v1 / sha1.
	staleDelID := uuid.NewV4().String()
	staleAttID := uuid.NewV4().String()
	now := "2027-01-01T00:00:00Z"
	if _, err := s.db.ExecContext(ctx, `INSERT INTO card_deliveries(
 id,request_id,card_id,result_version,project_id,idempotency_key,request_path,request_hash,
 action,target_branch,verified_revision,base_revision,branch,state,version,attempt_count,
 active_attempt_id,project_policy_version,request_limit_version,external_ref,outcome_summary,
 unknown_reason,failure_reason,resolution,resolution_reason,created_at,updated_at,finished_at,resolved_at
) VALUES(?,?,?,1,?,?,?,'h','create_pull_request','',?,?,?,'unknown',2,1,'',1,1,'','','response_lost','','','',?,?,?,NULL)`,
		staleDelID, req.ID, card.ID, proj.ID, uuid.NewV4().String(), "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/deliveries",
		sha1, baseRev, "artel/task/"+card.ID, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO card_delivery_attempts(
 id,delivery_id,attempt_number,state,external_ref,failure_reason,unknown_reason,started_at,finished_at,resolution,resolved_at
) VALUES(?,?,1,'unknown','','','response_lost',?,?,'',NULL)`, staleAttID, staleDelID, now, now); err != nil {
		t.Fatal(err)
	}

	// Resolving stale v1 as confirm_succeeded MUST NOT mark v2 published or move card to done!
	if _, err := s.ResolveCardDelivery(ctx, req.ID, card.ID, staleDelID, uuid.NewV4().String(), ResolveRevisionDeliveryInput{
		ExpectedVersion: 2, Resolution: domain.RevisionDeliveryResolveConfirmSucceeded,
		Reason: "historical v1 MR existed", ExternalRef: "mr/stale-1",
	}); err != nil {
		t.Fatalf("resolve stale v1 delivery: %v", err)
	}
	val, err := s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	after := val.(domain.RequestCard)
	if after.State != "pull_request" || after.ResultState == nil || after.ResultState.AcceptedResultVersion != 2 ||
		after.ResultState.PublicationState == domain.CardPublicationStatePublished || after.ResultState.PublicationRef == "mr/stale-1" {
		t.Fatalf("stale v1 confirm corrupted v2 card state: state=%q rs=%+v", after.State, after.ResultState)
	}
}

func assertLatestReviewChainFailAndCardProgress(t *testing.T, s *Store, proj domain.Project, reqID string) {
	t.Helper()
	ctx := t.Context()
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	shaB1 := strings.Repeat("b", 40)
	shaB2 := strings.Repeat("c", 40)
	if _, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO request_pinned_bases(request_id,base_revision,repo_common_dir,created_at) VALUES(?,?,?,?)`,
		reqID, baseRev, filepath.Join(proj.RootPath, ".git"), "2027-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, reqID, "Task A Base", nil, nil)
	card := mustAddTaskResultCard(t, s, reqID, "Task ChainFail", []string{cardA.ID}, nil)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, card.ID, shaA)

	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v1"})
	mustRequestCardReview(t, s, reqID, cardA.ID, shaA, "A pass", 3)
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, cardA.ID, 3, passReviewFinish())
	cardA = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A",
	})

	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: shaB1, Evidence: "v1"})

	// Round 1 (scope=task, shaA..shaB1) PASSES, Round 2 (scope=chain, baseRev..shaB1) FAILS on the same (result_version=1, shaB1).
	mustRequestCardReview(t, s, reqID, card.ID, shaB1, "task pass", 3)
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 3, passReviewFinish())
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: shaB1, Verification: "chain check", ReviewScope: domain.CardReviewScopeChain,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 3}}); err != nil {
		t.Fatalf("queue chain review after task pass: %v", err)
	}
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 3, failReviewFinish(2))

	// Accept MUST fail closed because the latest review round (chain) failed!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "try stale pass",
	}); err == nil {
		t.Fatal("expected accept to fail closed when latest review round (chain) failed after earlier task PASS")
	}

	// Manual testing->pull_request stage advance MUST fail closed in task_result_v1!
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{State: "testing", ExpectedVersion: card.Version, Reason: "advance to testing"})
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{State: "pull_request", ExpectedVersion: card.Version, Reason: "manual bypass"}); err == nil {
		t.Fatal("expected manual testing->pull_request stage advance to fail closed in task_result_v1")
	}

	// Rework -> resubmit shaB2 -> Round 3 passes -> accept -> done; tech_ops on done card MUST fail closed!
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix chain findings",
	})
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: shaB2, Evidence: "v2",
	})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: shaB2, Verification: "re-pass", ReviewScope: domain.CardReviewScopeChain,
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 3}}); err != nil {
		t.Fatalf("queue round 3 review: %v", err)
	}
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 3, passReviewFinish())
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "passed round 3",
	})
	if card.State != "done" {
		t.Fatalf("expected card state=done after accept, got %q", card.State)
	}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{
		Action: "run-tech-op", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: card.Version, Revision: shaB2, Kind: domain.TechOpKindCandidateCheck,
	}, TechOpPolicy{DefaultCheckProfile: "unit", AllowedCheckProfiles: map[string]bool{"unit": true}}); err == nil {
		t.Fatal("expected tech_ops on done task_result_v1 card to fail closed 409")
	}

	// Progress readiness on task_result_v1 show MUST report ready_to_close when all cards are done!
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	shown := showVal.(domain.Request)
	if shown.Progress == nil || shown.Progress.ResultReadiness != domain.ResultReadyToClose {
		t.Fatalf("expected task_result_v1 progress.result_readiness=ready_to_close when all cards done, got %+v", shown.Progress)
	}
}

func assertHardUnavailableBlocksAndNotifies(
	t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, sha2 string, guard *RequestCommitGuard,
) {
	t.Helper()
	ctx := t.Context()
	sessID := uuid.NewV4().String()
	nBindRes, err := s.PutNotificationBinding(ctx, reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	})
	if err != nil {
		t.Fatalf("create notification binding: %v", err)
	}
	var nBind domain.NotificationBinding
	_ = json.Unmarshal(nBindRes.Body, &nBind)

	convID := uuid.NewV4().String()
	cbBindRes, err := s.PutCallbackBinding(ctx, reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: convID,
	})
	if err != nil {
		t.Fatalf("create callback binding: %v", err)
	}
	var cbBind domain.CallbackBinding
	_ = json.Unmarshal(cbBindRes.Body, &cbBind)

	verifier := strings.Repeat("a", 64)
	brBindRes, err := s.CreateBlockReactionBinding(ctx, reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-card", TokenVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("create block reaction binding: %v", err)
	}
	var brBind domain.BlockReactionBinding
	_ = json.Unmarshal(brBindRes.Body, &brBind)

	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "retry v2"})
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2, Evidence: "v2"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha2, ExpectedResultVersion: 2}, guard); err != nil {
		t.Fatalf("queue check v2: %v", err)
	}
	claimedInfra := mustClaimCardCheckForTest(t, s, projID, reqID)
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimedInfra, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "sandbox missing",
	}); err != nil {
		t.Fatal(err)
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, reqID, card.ID).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("expected hard unavailable check to block card assignment, phase=%q err=%v", phase, err)
	}
	assertActiveCardAcceptanceSignals(t, s, reqID, claimedInfra.Run.ID, nBind, sessID, cbBind, convID, brBind, verifier)

	// Re-queuing card-run-checks as owner must unblock and supersede prior card acceptance signals!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha2, ExpectedResultVersion: 2}, guard); err != nil {
		t.Fatalf("owner retry check v2: %v", err)
	}
	activeBR, err := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(activeBR.Reactions) != 0 {
		t.Fatalf("expected owner retry to supersede card acceptance block reaction, got %+v err=%v", activeBR.Reactions, err)
	}
}

func assertActiveCardAcceptanceSignals(
	t *testing.T, s *Store, reqID, runID string,
	nBind domain.NotificationBinding, sessID string,
	cbBind domain.CallbackBinding, convID string,
	brBind domain.BlockReactionBinding, verifier string,
) {
	t.Helper()
	ctx := t.Context()
	notifPage, err := s.ListNotifications(ctx, NotificationQuery{RequestID: reqID})
	if err != nil || len(notifPage.Notifications) < 1 {
		t.Fatalf("expected hard card acceptance block notification, got %+v err=%v", notifPage.Notifications, err)
	}
	n := notifPage.Notifications[len(notifPage.Notifications)-1]
	if _, err := s.ClaimNotification(ctx, n.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n.Version, BindingID: nBind.ID, SessionID: sessID, ReceiverID: "rx-n",
	}); err != nil {
		t.Fatalf("ClaimNotification on active card_acceptance block must succeed: %v", err)
	}
	cbPage, err := s.ListCallbacks(ctx, CallbackQuery{RequestID: reqID})
	if err != nil || len(cbPage.Callbacks) < 1 {
		t.Fatalf("expected hard card acceptance block callback, got %+v err=%v", cbPage.Callbacks, err)
	}
	cb := cbPage.Callbacks[len(cbPage.Callbacks)-1]
	if _, err := s.ClaimCallback(ctx, cb.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cb.Version, BindingID: cbBind.ID, ConversationID: convID, ReceiverID: "rx-cb",
	}); err != nil {
		t.Fatalf("ClaimCallback on active card_acceptance block must succeed: %v", err)
	}
	brPage, err := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(brPage.Reactions) != 1 {
		t.Fatalf("expected 1 active card acceptance block reaction, got %+v err=%v", brPage.Reactions, err)
	}
	br := brPage.Reactions[0]
	rCtx, err := s.GetScopedBlockReactionContext(ctx, brBind.ID, verifier, br.ID)
	if err != nil {
		t.Fatalf("GetScopedBlockReactionContext for card acceptance block must succeed: %v", err)
	}
	if rCtx.AcceptanceCheck == nil || rCtx.AcceptanceCheck.CheckRunID != runID ||
		rCtx.AcceptanceCheck.CheckID != "unit" || rCtx.AcceptanceCheck.CheckKind != string(domain.AcceptanceCheckKindIntegration) {
		t.Fatalf("unexpected card acceptance block reaction context: %+v", rCtx.AcceptanceCheck)
	}
	if _, err := s.AckBlockReaction(ctx, brBind.ID, verifier, br.ID, uuid.NewV4().String(), AckBlockReactionInput{
		ExpectedVersion: br.Version, HandlerID: "triage-card",
	}); err != nil {
		t.Fatalf("AckBlockReaction on active card_acceptance block must succeed: %v", err)
	}
}

func drainCoordinatorWakeForTest(t *testing.T, s *Store, projID, reqID string) {
	t.Helper()
	ctx := t.Context()
	for range 4 {
		w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2})
		if err != nil {
			t.Fatal(err)
		}
		if w == nil {
			break
		}
		if w.Assignment != nil {
			mustCompleteACPTurn(t, s, w.Assignment, func() {
				_, _ = s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: w.Assignment.Participant, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
					Recipient: domain.RequestOwner, Text: "drain turn",
				})
			})
		}
	}
}

func assertCardAcceptanceOutcomesAndNotifications(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-acc-fix", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Check failed vs unavailable vs cancelled",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatalf("create request with acceptance checks: %v", err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddTaskResultCard(t, s, req.ID, "Task Check", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	drainCoordinatorWakeForTest(t, s, proj.ID, req.ID)

	// 1. Ordinary AcceptanceCheckFailed MUST wake coordinator without blocking card or emitting work_blocked!
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatalf("queue card check v1: %v", err)
	}
	claimed1 := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	one := 1
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimed1, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckFailed, Summary: "unit failed", ExitCode: &one,
	}); err != nil {
		t.Fatal(err)
	}
	var phase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&phase); err != nil || phase == "blocked" {
		t.Fatalf("ordinary AcceptanceCheckFailed must NOT block card assignment, phase=%q err=%v", phase, err)
	}
	var coordWake, coordConsumed int
	if err := s.db.QueryRowContext(ctx, `SELECT wake, consumed FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&coordWake, &coordConsumed); err != nil || coordWake <= coordConsumed {
		t.Fatalf("ordinary AcceptanceCheckFailed must wake coordinator, wake=%d consumed=%d err=%v", coordWake, coordConsumed, err)
	}
	var blockedEvents int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM request_events WHERE request_id=? AND kind='work_blocked'`, req.ID).Scan(&blockedEvents); err != nil || blockedEvents != 0 {
		t.Fatalf("ordinary AcceptanceCheckFailed must emit 0 work_blocked events, got %d err=%v", blockedEvents, err)
	}

	// 2. Stale check finishing after project archive/input drift converts to cancelled without blocking, and snapshot is awaiting_checks (never checks_passed)!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatalf("queue second check v1: %v", err)
	}
	claimedStale := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET archived=1 WHERE id=?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	finStale, err := s.FinishCardAcceptanceCheck(ctx, claimedStale, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "stale infra err",
	})
	if err != nil {
		t.Fatal(err)
	}
	if finStale.State != domain.AcceptanceCheckCancelled {
		t.Fatalf("expected stale terminal outcome to convert to cancelled, got %q", finStale.State)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET archived=0 WHERE id=?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, card.ID).Scan(&phase); err != nil || phase == "blocked" {
		t.Fatalf("cancelled stale check must NOT block card assignment, phase=%q err=%v", phase, err)
	}
	snapVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-checks", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, RequestQuery{Revision: sha1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if snap := snapVal.(domain.CardAcceptanceSnapshot); snap.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks {
		t.Fatalf("expected cancelled latest outcome to summarize as awaiting_checks (never checks_passed), got %q outcomes=%+v", snap.AcceptanceStatus, snap.Outcomes)
	}

	// 3. Hard infra AcceptanceCheckUnavailable on fresh v2 MUST block card, emit work_blocked, AND materialize a notification!
	assertHardUnavailableBlocksAndNotifies(t, s, proj.ID, req.ID, card, sha2, guard)
}

func mustClaimCardCheckForTest(t *testing.T, s *Store, projID, reqID string) *ClaimedAcceptanceCheck {
	t.Helper()
	ctx := t.Context()
	for range 4 {
		w, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2})
		if err != nil {
			t.Fatal(err)
		}
		if w == nil {
			break
		}
		if w.AcceptanceCheck != nil {
			return w.AcceptanceCheck
		}
		if w.Assignment != nil {
			_ = s.StartACPPrompt(ctx, w.Assignment, "s", "k")
			_ = s.FinishACP(ctx, w.Assignment, "")
		}
	}
	t.Fatalf("no card acceptance check claimed for request %s", reqID)
	return nil
}

func assertMixedDepsBaseAndDependentFences(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-mixed-fences")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Mixed deps and dependent workflow fences")
	cardGit := mustAddTaskResultCard(t, s, req.ID, "Dep Git", nil, nil)
	cardArt := mustAddTaskResultCard(t, s, req.ID, "Dep Art", nil, &domain.TaskSpec{
		Subject: "spec", ExpectedResult: "spec note", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "clear", VerificationMethod: "review",
	})
	cardChild := mustAddTaskResultCard(t, s, req.ID, "Child Git", []string{cardGit.ID, cardArt.ID}, nil)
	baseRev := strings.Repeat("1", 40)
	shaGit := strings.Repeat("a", 40)
	shaChild := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardGit.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardChild.ID, baseRev)

	cardGit = mustMoveTaskResultCard(t, s, req.ID, cardGit.ID, cardGit.ID, RequestInput{State: "development", ExpectedVersion: cardGit.Version})
	cardGit = mustMoveTaskResultCard(t, s, req.ID, cardGit.ID, cardGit.ID, RequestInput{State: "review", ExpectedVersion: cardGit.Version, Revision: shaGit, Evidence: "git ok"})
	mustRequestCardReview(t, s, req.ID, cardGit.ID, shaGit, "git ok", 2)
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, cardGit.ID, 2, passReviewFinish())
	cardGit = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardGit.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardGit.Version, Reason: "accept git"})

	cardArt = mustMoveTaskResultCard(t, s, req.ID, cardArt.ID, cardArt.ID, RequestInput{State: "development", ExpectedVersion: cardArt.Version})
	cardArt = mustMoveTaskResultCard(t, s, req.ID, cardArt.ID, cardArt.ID, RequestInput{State: "review", ExpectedVersion: cardArt.Version, ArtifactContent: "# Spec\n", Evidence: "art ok"})
	cardArt = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardArt.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardArt.Version, Reason: "accept art"})

	// Submitting Child Git with mixed [Git, Artifact] deps MUST record BaseRevision == shaGit!
	cardChild = mustMoveTaskResultCard(t, s, req.ID, cardChild.ID, cardChild.ID, RequestInput{State: "development", ExpectedVersion: cardChild.Version})
	cardChild = mustMoveTaskResultCard(t, s, req.ID, cardChild.ID, cardChild.ID, RequestInput{State: "review", ExpectedVersion: cardChild.Version, Revision: shaChild, Evidence: "child ok"})
	resVal, err := s.ReadRequest(ctx, RequestTarget{Action: "card-results", Actor: domain.RequestOwner, RequestID: req.ID, CardID: cardChild.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	resJSON, _ := json.Marshal(resVal)
	var page struct {
		Items []domain.CardResult `json:"items"`
	}
	_ = json.Unmarshal(resJSON, &page)
	if len(page.Items) != 1 || page.Items[0].BaseRevision != shaGit {
		t.Fatalf("expected mixed Git+artifact dep card to set BaseRevision=%s, got %+v", shaGit, page.Items)
	}

	// Reworking cardGit while dependent cardChild has an active pending/running review MUST fail closed 409!
	mustRequestCardReview(t, s, req.ID, cardChild.ID, shaChild, "child rev", 2)
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardGit.ID,
	}, uuid.NewV4().String(), RequestInput{
		State: "done", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardGit.Version, Reason: "rework while child reviewing",
	}); err == nil {
		t.Fatal("expected upstream rework on cardGit to fail closed 409 while dependent cardChild has an active review")
	}
}

// Observable failure (Revmux Round 1 + Navigator be10a2e fixes): verifies latest-round
// review gate (task PASS -> chain FAIL), forbidden manual pull_request bypass and
// done-card tech_ops, task_result_v1 progress readiness, ordinary vs hard check failure
// semantics + notification emission, cancelled check status summarization, mixed
// Git+artifact base_revision, and active-workflow rework fencing on dependents.
func TestTaskResultV1RevmuxFixesBatchA(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-a.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateRevmuxProject(t, s, "tr-revmux-a")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Batch A review/stage/progress invariants")
	assertLatestReviewChainFailAndCardProgress(t, s, proj, req.ID)
	assertCardAcceptanceOutcomesAndNotifications(t, s)
	assertMixedDepsBaseAndDependentFences(t, s)
}

func assertPaginatedLargeCardResultsUnder4MiB(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProjectWithReviewMode(t, s, "tr-res-page", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Paginated 25x190KiB artifact versions")
	card := mustAddTaskResultCard(t, s, req.ID, "Large Artifact History", nil, &domain.TaskSpec{
		Subject: "report", ExpectedResult: "markdown", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "valid", VerificationMethod: "review",
	})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	payload := strings.Repeat("x", 190*1024)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ArtifactContent: payload, Evidence: "v1",
	})
	for v := 2; v <= 25; v++ {
		card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "next",
		})
		card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
			State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version,
			ArtifactContent: payload, Evidence: "v",
		})
	}
	var after int64
	total := 0
	pages := 0
	for {
		val, err := s.ReadRequest(ctx, RequestTarget{
			Action: "card-results", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
		}, RequestQuery{After: after, Limit: 50})
		if err != nil {
			t.Fatalf("paginated card-results page %d after=%d: %v", pages, after, err)
		}
		raw, err := json.Marshal(val)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > requestResponseBytes {
			t.Fatalf("card-results page exceeded %d bytes: got %d", requestResponseBytes, len(raw))
		}
		var page struct {
			Items     []domain.CardResult `json:"items"`
			NextAfter int64               `json:"next_after,omitempty"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == 0 {
			t.Fatalf("expected non-empty page at after=%d", after)
		}
		total += len(page.Items)
		pages++
		if page.NextAfter == 0 {
			break
		}
		after = page.NextAfter
	}
	if total != 25 || pages < 2 {
		t.Fatalf("expected 25 versions across >=2 bounded pages, got total=%d pages=%d", total, pages)
	}
	exactVal, err := s.ReadRequest(ctx, RequestTarget{
		Action: "card-results", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, RequestQuery{Version: 25})
	if err != nil {
		t.Fatalf("card-results ?version=25: %v", err)
	}
	exactRaw, _ := json.Marshal(exactVal)
	var exact struct {
		Items []domain.CardResult `json:"items"`
	}
	if err := json.Unmarshal(exactRaw, &exact); err != nil {
		t.Fatal(err)
	}
	if len(exact.Items) != 1 || exact.Items[0].ResultVersion != 25 {
		t.Fatalf("expected exact version 25, got %+v", exact.Items)
	}
}

func assertAcceptedCardRejectsReviewsAndContinue(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-accepted-rev")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Reject review actions on already-accepted cards")
	card := mustAddTaskResultCard(t, s, req.ID, "Accepted Task", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	mustRequestCardReview(t, s, req.ID, card.ID, sha1, "r1", 2)
	rv := mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 2, passReviewFinish())
	_ = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accept",
	})
	for _, scope := range []string{domain.CardReviewScopeTask, domain.CardReviewScopeChain} {
		if _, err := s.MutateRequest(ctx, RequestTarget{
			Action: "card-request-review", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
		}, uuid.NewV4().String(), RequestInput{
			Revision: sha1, Summary: "post-accept", ReviewScope: scope,
		}); err == nil {
			t.Fatalf("expected card-request-review(scope=%s) on accepted card to fail closed 409", scope)
		}
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "card-review-continue", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		ExpectedReviewID: rv.ID, Revision: sha1, Reason: "post-accept grant",
	}); err == nil {
		t.Fatal("expected card-review-continue on accepted card to fail closed 409")
	}
}

func assertCardAcceptanceSnapshotPinnedToLatestVersionOnSameSHA(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-same-sha", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Same SHA v1 vs v2 check isolation",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddTaskResultCard(t, s, req.ID, "Same SHA Task", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})

	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimed, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "v1 passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	// Rework and resubmit v2 with the exact same SHA: v1's pass MUST NOT satisfy v2!
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "rework",
	})
	_ = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha1, Evidence: "v2",
	})
	snapVal, err := s.ReadRequest(ctx, RequestTarget{
		Action: "card-checks", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, RequestQuery{Revision: sha1, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	snap := snapVal.(domain.CardAcceptanceSnapshot)
	if snap.ResultVersion != 2 || snap.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks {
		t.Fatalf("expected ?revision=%s on v2 to bind ResultVersion=2 and awaiting_checks, got %+v", sha1, snap)
	}
}

func assertWithdrawnArtifactRejectsCardChecks(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-art-withdrawn", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Reject checks on withdrawn artifact candidate",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddTaskResultCard(t, s, req.ID, "Artifact Task", nil, &domain.TaskSpec{
		Subject: "doc", ExpectedResult: "note", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "ok", VerificationMethod: "review",
	})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{
		State: "review", ExpectedVersion: card.Version, ArtifactContent: "# v1\n", Evidence: "v1",
	})
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "needs changes",
	})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{ExpectedResultVersion: 1}, guard); err == nil {
		t.Fatal("expected card-run-checks on rework_requested artifact card to fail closed 409")
	}
}

func assertDegradedCardReviewBelowLimitClaimable(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-degraded-rev")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Degraded card review below round limit signals")
	sessID := uuid.NewV4().String()
	nBindRes, err := s.PutNotificationBinding(ctx, req.ID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var nBind domain.NotificationBinding
	_ = json.Unmarshal(nBindRes.Body, &nBind)
	verifier := strings.Repeat("b", 64)
	brBindRes, err := s.CreateBlockReactionBinding(ctx, req.ID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-rev", TokenVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	var brBind domain.BlockReactionBinding
	_ = json.Unmarshal(brBindRes.Body, &brBind)

	card := mustAddTaskResultCard(t, s, req.ID, "Degraded Review Task", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	mustRequestCardReview(t, s, req.ID, card.ID, sha1, "r1", 3)
	exitCode := 2
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 3, ReviewFinish{
		State:      domain.RequestReviewDegraded,
		ExitCode:   &exitCode,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs"}},
		StopReason: "missing reviewer",
	})

	notifPage, err := s.ListNotifications(ctx, NotificationQuery{RequestID: req.ID})
	if err != nil || len(notifPage.Notifications) < 1 {
		t.Fatalf("expected degraded card review notification, got %+v err=%v", notifPage.Notifications, err)
	}
	n := notifPage.Notifications[len(notifPage.Notifications)-1]
	if _, err := s.ClaimNotification(ctx, n.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n.Version, BindingID: nBind.ID, SessionID: sessID, ReceiverID: "rx-deg",
	}); err != nil {
		t.Fatalf("ClaimNotification on degraded card review (participant='') must succeed: %v", err)
	}
	brPage, err := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(brPage.Reactions) != 1 {
		t.Fatalf("expected 1 active degraded card review block reaction, got %+v err=%v", brPage.Reactions, err)
	}
	br := brPage.Reactions[0]
	if _, err := s.GetScopedBlockReactionContext(ctx, brBind.ID, verifier, br.ID); err != nil {
		t.Fatalf("GetScopedBlockReactionContext on degraded card review must succeed: %v", err)
	}
	if _, err := s.AckBlockReaction(ctx, brBind.ID, verifier, br.ID, uuid.NewV4().String(), AckBlockReactionInput{
		ExpectedVersion: br.Version, HandlerID: "triage-rev",
	}); err != nil {
		t.Fatalf("AckBlockReaction on degraded card review must succeed: %v", err)
	}
}

func assertLocalReworkSuppressesSubmitCandidateAndCandidateCheckWake(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-local-rework-wake")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Suppress coordinator wake under local_rework pause")
	card := mustAddTaskResultCard(t, s, req.ID, "Paused Card", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	mustRequestCardReview(t, s, req.ID, card.ID, sha1, "r1", 1)
	rv := mustClaimAndFinishCardReview(t, s, proj.ID, card.ID, 1, failReviewFinish(1))
	bVal, err := s.ReadRequest(ctx, RequestTarget{
		Action: "card-review-budget", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, RequestQuery{ReviewPolicy: &ReviewPolicy{MaxRounds: 1}})
	if err != nil {
		t.Fatal(err)
	}
	budget := bVal.(domain.CardReviewBudget)
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "card-review-pause", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{
		Mode: domain.ReviewPauseModeLocalRework, ExpectedReviewID: rv.ID,
		ExpectedBlockEventID: budget.CurrentReviewBlockEventID, Reason: "local fix",
	}); err != nil {
		t.Fatalf("set card-review-pause local_rework: %v", err)
	}
	drainCoordinatorWakeForTest(t, s, proj.ID, req.ID)
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix locally",
	})
	// Part A: CompleteCandidateCommitIntent under local_rework must NOT wake coordinator.
	wDev, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wDev == nil || wDev.Assignment == nil || wDev.Assignment.Participant != card.ID {
		t.Fatalf("expected developer claim for paused card, got %+v err=%v", wDev, err)
	}
	if err := s.StartACPPromptWithMeta(ctx, wDev.Assignment, "sess-dev", "prof", ACPTurnStart{TurnStartHead: &baseRev}); err != nil {
		t.Fatal(err)
	}
	intentRes, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{
		Action: "submit-candidate", Actor: card.ID, RequestID: req.ID, CardID: card.ID, Claim: wDev.Assignment.Claim,
	}, uuid.NewV4().String(), card.Version, "local fix v2")
	if err != nil {
		t.Fatalf("SubmitCandidateCommitIntent: %v", err)
	}
	var intent struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(intentRes.Body, &intent)
	if err := s.MarkCandidateCommitIntentPrepared(ctx, intent.ID, baseRev, sha2, sha2, sha2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteCandidateCommitIntent(ctx, intent.ID, domain.CandidateCommitApplied, ACPTurnFinish{}); err != nil {
		t.Fatalf("CompleteCandidateCommitIntent: %v", err)
	}
	var coordWake, coordConsumed int
	if err := s.db.QueryRowContext(ctx, `SELECT wake, consumed FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&coordWake, &coordConsumed); err != nil || coordWake != coordConsumed {
		t.Fatalf("CompleteCandidateCommitIntent under local_rework must not wake coordinator, wake=%d consumed=%d err=%v", coordWake, coordConsumed, err)
	}
	// Part B: candidate_check TechOpStatusPassed under local_rework must NOT wake coordinator.
	card = mustReadCardForTest(t, s, req.ID, card.ID)
	policy := TechOpPolicy{DefaultCheckProfile: "unit", AllowedCheckProfiles: map[string]bool{"unit": true}}
	if _, err := s.CreateRequestTechOp(ctx, RequestTarget{
		Action: "tech-ops", Actor: domain.RequestOwner, RequestID: req.ID,
	}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: card.Version, Revision: sha2, Kind: domain.TechOpKindCandidateCheck,
	}, policy); err != nil {
		t.Fatalf("CreateRequestTechOp candidate_check: %v", err)
	}
	wOp, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wOp == nil || wOp.TechOp == nil {
		t.Fatalf("expected ClaimProjectWork to claim candidate_check tech op, got %+v err=%v", wOp, err)
	}
	if _, err := s.FinishTechOp(ctx, wOp.TechOp.Op.ID, wOp.TechOp.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusPassed, Summary: "ok", Policy: policy,
	}); err != nil {
		t.Fatalf("FinishTechOp: %v", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT wake, consumed FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&coordWake, &coordConsumed); err != nil || coordWake != coordConsumed {
		t.Fatalf("candidate_check pass under local_rework must not wake coordinator, wake=%d consumed=%d err=%v", coordWake, coordConsumed, err)
	}
}

func mustReadCardForTest(t *testing.T, s *Store, reqID, cardID string) domain.RequestCard {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return val.(domain.RequestCard)
}

// Observable failure (Revmux Round 2 + Navigator t2h 4461022 fixes): verifies
// paginated 4 MiB card-results and ?version=N, rejected review/continue on
// accepted cards, ?revision=SHA version pinning across re-submissions of the
// same SHA, rejected checks on withdrawn rework_requested artifacts, claimable
// notifications/block-reactions for degraded below-limit card reviews, and
// suppressed coordinator wakes for submit-candidate/candidate_check under
// per-card local_rework pause.
func TestTaskResultV1RevmuxFixesBatch2(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-2.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	assertPaginatedLargeCardResultsUnder4MiB(t, s)
	assertAcceptedCardRejectsReviewsAndContinue(t, s)
	assertCardAcceptanceSnapshotPinnedToLatestVersionOnSameSHA(t, s)
	assertWithdrawnArtifactRejectsCardChecks(t, s)
	assertDegradedCardReviewBelowLimitClaimable(t, s)
	assertLocalReworkSuppressesSubmitCandidateAndCandidateCheckWake(t, s)
}

func assertLateBindingCardReviewAndAcceptanceSignals(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateRevmuxProject(t, s, "tr-late-bind")
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Late binding for degraded card review and hard card check block",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B Degraded Review", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D Check Unavailable", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaB := strings.Repeat("a", 40)
	shaD := strings.Repeat("d", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardD.ID, baseRev)

	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	mustRequestCardReview(t, s, req.ID, cardB.ID, shaB, "B r1", 3)
	exitCode := 2
	rvB := mustClaimAndFinishCardReview(t, s, proj.ID, cardB.ID, 3, ReviewFinish{
		State:      domain.RequestReviewDegraded,
		ExitCode:   &exitCode,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs"}},
		StopReason: "degraded B",
	})

	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: cardD.Version})
	cardD = mustMoveTaskResultCard(t, s, req.ID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: cardD.Version, Revision: shaD, Evidence: "D v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardD.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaD, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	claimedD := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimedD, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "verifier down",
	}); err != nil {
		t.Fatal(err)
	}

	// Bind notifications, callbacks, and block reactions LATE (after both blocks already happened)!
	sessID := uuid.NewV4().String()
	nBindRes, err := s.PutNotificationBinding(ctx, req.ID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var nBind domain.NotificationBinding
	_ = json.Unmarshal(nBindRes.Body, &nBind)

	convID := uuid.NewV4().String()
	cbBindRes, err := s.PutCallbackBinding(ctx, req.ID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: convID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cbBind domain.CallbackBinding
	_ = json.Unmarshal(cbBindRes.Body, &cbBind)

	verifier := strings.Repeat("c", 64)
	brBindRes, err := s.CreateBlockReactionBinding(ctx, req.ID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "late-triage", TokenVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	var brBind domain.BlockReactionBinding
	_ = json.Unmarshal(brBindRes.Body, &brBind)

	assertLateCardSignalsPresentAndClaimable(t, s, req.ID, cardB.ID, rvB.ID, cardD.ID, claimedD.Run.ID, nBind, sessID, cbBind, convID, brBind, verifier)

	// Explicit retry of B's degraded card review MUST supersede B's participantless signals
	// across all 3 tables WITHOUT touching D's active acceptance-check signals!
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "card-request-review", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{
		Revision: shaB, Verification: "retry B", RetryOf: rvB.ID,
	}); err != nil {
		t.Fatalf("retry degraded card B review: %v", err)
	}
	assertRetrySupersededBPreservedD(t, s, req.ID, cardD.ID)
}

func assertLateCardSignalsPresentAndClaimable(
	t *testing.T, s *Store, reqID, cardBID, rvBID, cardDID, runDID string,
	nBind domain.NotificationBinding, sessID string,
	cbBind domain.CallbackBinding, convID string,
	brBind domain.BlockReactionBinding, verifier string,
) {
	t.Helper()
	assertLateCardNotificationsAndCallbacks(t, s, reqID, nBind, sessID, cbBind, convID)
	assertLateCardBlockReactions(t, s, reqID, cardBID, rvBID, cardDID, runDID, brBind, verifier)
}

func assertLateCardNotificationsAndCallbacks(
	t *testing.T, s *Store, reqID string,
	nBind domain.NotificationBinding, sessID string,
	cbBind domain.CallbackBinding, convID string,
) {
	t.Helper()
	ctx := t.Context()
	nPage, err := s.ListNotifications(ctx, NotificationQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(nPage.Notifications) != 2 {
		t.Fatalf("expected 2 late active notifications (degraded review B + check D), got %+v err=%v", nPage.Notifications, err)
	}
	for _, n := range nPage.Notifications {
		if n.BlockSource == domain.RequestBlockSourceACP {
			t.Fatalf("late card notification must not fall back to ACP: %+v", n)
		}
		claimRes, err := s.ClaimNotification(ctx, n.ID, uuid.NewV4().String(), ClaimNotificationInput{
			ExpectedVersion: n.Version, BindingID: nBind.ID, SessionID: sessID, ReceiverID: "late-n",
		})
		if err != nil {
			t.Fatalf("ClaimNotification on late card signal %+v failed: %v", n, err)
		}
		var cl domain.NotificationClaimResult
		_ = json.Unmarshal(claimRes.Body, &cl)
		if _, err := s.RecordNotificationAttempt(ctx, n.ID, cl.Attempt.ID, uuid.NewV4().String(), RecordNotificationAttemptInput{
			Outcome: domain.NotificationAttemptQueued,
		}); err != nil {
			t.Fatalf("RecordNotificationAttempt on late card signal: %v", err)
		}
	}
	cbPage, err := s.ListCallbacks(ctx, CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(cbPage.Callbacks) != 2 {
		t.Fatalf("expected 2 late active callbacks, got %+v err=%v", cbPage.Callbacks, err)
	}
	for _, cb := range cbPage.Callbacks {
		if cb.BlockSource == domain.RequestBlockSourceACP {
			t.Fatalf("late card callback must not fall back to ACP: %+v", cb)
		}
		claimRes, err := s.ClaimCallback(ctx, cb.ID, uuid.NewV4().String(), ClaimCallbackInput{
			ExpectedVersion: cb.Version, BindingID: cbBind.ID, ConversationID: convID, ReceiverID: "late-cb",
		})
		if err != nil {
			t.Fatalf("ClaimCallback on late card signal %+v failed: %v", cb, err)
		}
		var cl domain.CallbackClaimResult
		_ = json.Unmarshal(claimRes.Body, &cl)
		if _, err := s.RecordCallbackAttempt(ctx, cb.ID, cl.Attempt.ID, uuid.NewV4().String(), RecordCallbackAttemptInput{
			Outcome: domain.CallbackAttemptAccepted,
		}); err != nil {
			t.Fatalf("RecordCallbackAttempt on late card signal: %v", err)
		}
	}
}

func assertLateCardBlockReactions(
	t *testing.T, s *Store, reqID, cardBID, rvBID, cardDID, runDID string,
	brBind domain.BlockReactionBinding, verifier string,
) {
	t.Helper()
	ctx := t.Context()
	brPage, err := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(brPage.Reactions) != 2 {
		t.Fatalf("expected 2 late active block reactions, got %+v err=%v", brPage.Reactions, err)
	}
	var sawB, sawD bool
	for _, br := range brPage.Reactions {
		rCtx, err := s.GetScopedBlockReactionContext(ctx, brBind.ID, verifier, br.ID)
		if err != nil {
			t.Fatalf("GetScopedBlockReactionContext(%+v): %v", br, err)
		}
		if br.BlockSource == domain.RequestBlockSourceReview && br.ReviewID == rvBID && br.Participant == "" &&
			br.SourceID == domain.CardReviewSourceID(cardBID, rvBID) && rCtx.Review != nil && rCtx.Review.CardID == cardBID {
			sawB = true
		}
		if br.BlockSource == domain.RequestBlockSourceAcceptanceCheck && br.Participant == cardDID &&
			rCtx.AcceptanceCheck != nil && rCtx.AcceptanceCheck.CheckRunID == runDID {
			sawD = true
		}
		if _, err := s.AckBlockReaction(ctx, brBind.ID, verifier, br.ID, uuid.NewV4().String(), AckBlockReactionInput{
			ExpectedVersion: br.Version, HandlerID: "late-triage",
		}); err != nil {
			t.Fatalf("AckBlockReaction(%+v): %v", br, err)
		}
	}
	if !sawB || !sawD {
		t.Fatalf("expected both late card review B (%v) and card check D (%v) reactions, got %+v", sawB, sawD, brPage.Reactions)
	}
}

func isSupersededPtr(ts *string) bool {
	return ts != nil && *ts != ""
}

func assertRetrySupersededBPreservedD(t *testing.T, s *Store, reqID, cardDID string) {
	t.Helper()
	ctx := t.Context()
	nAll, err := s.ListNotifications(ctx, NotificationQuery{RequestID: reqID})
	if err != nil || len(nAll.Notifications) != 2 {
		t.Fatalf("list notifications after retry B: %+v err=%v", nAll.Notifications, err)
	}
	for _, n := range nAll.Notifications {
		if n.BlockSource == domain.RequestBlockSourceReview && !isSupersededPtr(n.SupersededAt) {
			t.Fatalf("expected retry of B to mark participantless review notification superseded: %+v", n)
		}
		if n.BlockSource == domain.RequestBlockSourceAcceptanceCheck && isSupersededPtr(n.SupersededAt) {
			t.Fatalf("retry of B must NOT supersede D's acceptance notification: %+v", n)
		}
	}
	cbAll, err := s.ListCallbacks(ctx, CallbackQuery{RequestID: reqID})
	if err != nil || len(cbAll.Callbacks) != 2 {
		t.Fatalf("list callbacks after retry B: %+v err=%v", cbAll.Callbacks, err)
	}
	for _, cb := range cbAll.Callbacks {
		if cb.BlockSource == domain.RequestBlockSourceReview && !isSupersededPtr(cb.SupersededAt) {
			t.Fatalf("expected retry of B to mark participantless review callback superseded: %+v", cb)
		}
		if cb.BlockSource == domain.RequestBlockSourceAcceptanceCheck && isSupersededPtr(cb.SupersededAt) {
			t.Fatalf("retry of B must NOT supersede D's acceptance callback: %+v", cb)
		}
	}
	brAct, err := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(brAct.Reactions) != 1 || brAct.Reactions[0].Participant != cardDID ||
		brAct.Reactions[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck {
		t.Fatalf("expected only D's acceptance reaction active after retrying B, got %+v err=%v", brAct.Reactions, err)
	}
}

func assertMultiCardTaskResultFlowTargetBranchConfirm(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	base := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	s.SetACPClock(func() time.Time { return base })
	defer s.SetACPClock(nil)
	proj := mustCreateProjectWithReviewMode(t, s, "tr-flow-multi", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Multi-card target_branch confirmation",
		ProtocolVersion: domain.RequestProtocolTaskResult, FlowTargetBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	shaMerged := strings.Repeat("f", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)

	for _, pair := range []struct {
		card *domain.RequestCard
		sha  string
	}{{&cardA, shaA}, {&cardB, shaB}} {
		c := mustMoveTaskResultCard(t, s, req.ID, pair.card.ID, pair.card.ID, RequestInput{State: "development", ExpectedVersion: pair.card.Version})
		c = mustMoveTaskResultCard(t, s, req.ID, pair.card.ID, pair.card.ID, RequestInput{State: "review", ExpectedVersion: c.Version, Revision: pair.sha, Evidence: "done"})
		*pair.card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, pair.card.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: c.Version, Reason: "ok"})
	}
	s.SetACPClock(func() time.Time { return base.Add(10 * time.Minute) })
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Verification: "both accepted", Summary: "multi-card done",
		CardVersions: []string{fmt.Sprintf("%s@%d", cardA.ID, cardA.Version), fmt.Sprintf("%s@%d", cardB.ID, cardB.Version)},
	}); err != nil {
		t.Fatalf("close multi-card task_result_v1: %v", err)
	}
	s.SetACPClock(func() time.Time { return base.Add(20 * time.Minute) })
	// Unrelated SHA must still be rejected 409!
	if _, err := s.ConfirmFlowDelivery(ctx, req.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: req.ID, Revision: strings.Repeat("9", 40),
		DeliveredAt: base.Add(15 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: shaMerged,
	}); err == nil {
		t.Fatal("expected unrelated revision to fail flow confirm 409")
	}
	// Accepted card revision shaB + merged target revision MUST succeed!
	confRes, err := s.ConfirmFlowDelivery(ctx, req.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: req.ID, Revision: shaB,
		DeliveredAt: base.Add(15 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: shaMerged,
	})
	if err != nil {
		t.Fatalf("ConfirmFlowDelivery for multi-card task_result_v1 failed: %v", err)
	}
	var unit domain.FlowUnit
	_ = json.Unmarshal(confRes.Body, &unit)
	if unit.Outcome != domain.FlowOutcomeDelivered || unit.DeliveredRevision != shaB || unit.DeliveredTargetRevision != shaMerged {
		t.Fatalf("unexpected delivered flow unit: %+v", unit)
	}
	// Both owner show and Kanban projection MUST reflect delivery_stage=delivered (#5 / t2h #1)!
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if shown := showVal.(domain.Request); shown.DeliveryStage != domain.KanbanDeliveryStageDelivered {
		t.Fatalf("expected show delivery_stage=delivered for confirmed multi-card task_result_v1, got %q", shown.DeliveryStage)
	}
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: proj.ID})
	if err != nil || len(kb.Tasks) == 0 {
		t.Fatalf("KanbanTasks: %+v err=%v", kb, err)
	}
	foundDelivered := false
	for _, item := range kb.Tasks {
		if item.RequestID == req.ID && item.DeliveryStage == domain.KanbanDeliveryStageDelivered {
			foundDelivered = true
		}
	}
	if !foundDelivered {
		t.Fatalf("expected KanbanTasks to project delivery_stage=delivered for multi-card task_result_v1, got %+v", kb.Tasks)
	}
}

func assertExternalClosureFencesActiveCardWorkAndAcceptsCardCheckBlock(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateRevmuxProject(t, s, "tr-ext-close-card")
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "External closure card work fences + card check block acceptance",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A Blocked Check", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B Active Work", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)

	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaA, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	claimedA := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimedA, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "infra missing",
	}); err != nil {
		t.Fatal(err)
	}
	var blockEventID string
	if err := s.db.QueryRowContext(ctx, `SELECT event_id FROM request_events
 WHERE request_id=? AND kind='work_blocked' AND json_extract(record,'$.participant')=? ORDER BY seq DESC LIMIT 1`,
		req.ID, cardA.ID).Scan(&blockEventID); err != nil || blockEventID == "" {
		t.Fatalf("lookup card A block event: id=%q err=%v", blockEventID, err)
	}
	if _, err := s.RecordExternalCompletion(ctx, req.ID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: shaA}); err != nil {
		t.Fatal(err)
	}

	// Sibling card B has an active pending card_reviews row -> CloseExternalRequest MUST fail 409!
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	mustRequestCardReview(t, s, req.ID, cardB.ID, shaB, "B rev", 2)
	if _, err := s.CloseExternalRequest(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "too early during card review", Revision: shaA, BlockEventID: blockEventID,
	}); err == nil {
		t.Fatal("expected CloseExternalRequest to fail closed 409 while sibling card B has pending card_reviews")
	}
	_ = mustClaimAndFinishCardReview(t, s, proj.ID, cardB.ID, 2, passReviewFinish())

	// Sibling card B has a queued card_acceptance_runs row -> CloseExternalRequest MUST fail 409!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloseExternalRequest(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "too early during card check", Revision: shaA, BlockEventID: blockEventID,
	}); err == nil {
		t.Fatal("expected CloseExternalRequest to fail closed 409 while sibling card B has queued card_acceptance_runs")
	}
	claimedB := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimedB, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "B passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}

	// Now zero active work remains -> CloseExternalRequest against card A's current card_acceptance block MUST succeed (#4)!
	if _, err := s.CloseExternalRequest(ctx, req.ID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "landed manually", Revision: shaA, BlockEventID: blockEventID,
	}); err != nil {
		t.Fatalf("CloseExternalRequest against current card acceptance block must succeed, got %v", err)
	}
}

func mustClaimStartedCoordForTest(t *testing.T, s *Store, projID, label string) *ACPAssignment {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || w == nil || w.Assignment == nil || w.Assignment.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claim %s, got %+v err=%v", label, w, err)
	}
	if err := s.StartACPPrompt(t.Context(), w.Assignment, "sess-c", "prof-c"); err != nil {
		t.Fatal(err)
	}
	return w.Assignment
}

func assertCoordPhaseForTest(t *testing.T, s *Store, reqID, wantPhase, label string) (wake, consumed int) {
	t.Helper()
	var phase string
	if err := s.db.QueryRowContext(t.Context(), `SELECT phase, wake, consumed FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, reqID).Scan(&phase, &wake, &consumed); err != nil || phase != wantPhase {
		t.Fatalf("%s: expected coordinator phase=%q, got %q err=%v", label, wantPhase, phase, err)
	}
	return wake, consumed
}

func assertConcurrentDeveloperHandoffWakeAndCoordIdleRace(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-conc-races")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Concurrent dev handoff, running coord wake, and mid-turn review pass")
	coord1 := mustClaimStartedCoordForTest(t, s, proj.ID, "1")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	_ = mustAddTaskResultCard(t, s, req.ID, "Task B Dep", []string{cardA.ID}, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)

	// #7: Developer A starts running (consumes wake & clears directed) BEFORE coordinator finishes!
	wDev, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wDev == nil || wDev.Assignment == nil || wDev.Assignment.Participant != cardA.ID {
		t.Fatalf("expected concurrent developer A claim, got %+v err=%v", wDev, err)
	}
	if err := s.StartACPPromptWithMeta(ctx, wDev.Assignment, "sess-a", "prof-a", ACPTurnStart{TurnStartHead: &baseRev}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coord1, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, req.ID, "idle", "#7 running dev with consumed wake")

	assertRunningCoordSubmitWakeAndMidTurnReviewPass(t, s, proj.ID, req.ID, cardA, wDev.Assignment.Claim, baseRev, shaA)
}

func assertRunningCoordSubmitWakeAndMidTurnReviewPass(
	t *testing.T, s *Store, projID, reqID string, cardA domain.RequestCard, devClaim, baseRev, shaA string,
) {
	t.Helper()
	ctx := t.Context()
	// #8: Start a new coordinator turn while dev A submits via CompleteCandidateCommitIntent -> coordinator wake MUST persist!
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'`, reqID); err != nil {
		t.Fatal(err)
	}
	coord2 := mustClaimStartedCoordForTest(t, s, projID, "2")
	cardA = mustMoveTaskResultCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	intentRes, err := s.SubmitCandidateCommitIntent(ctx, RequestTarget{
		Action: "submit-candidate", Actor: cardA.ID, RequestID: reqID, CardID: cardA.ID, Claim: devClaim,
	}, uuid.NewV4().String(), cardA.Version, "submit while coord running")
	if err != nil {
		t.Fatal(err)
	}
	var intent struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(intentRes.Body, &intent)
	if err := s.MarkCandidateCommitIntentPrepared(ctx, intent.ID, baseRev, shaA, shaA, shaA); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteCandidateCommitIntent(ctx, intent.ID, domain.CandidateCommitApplied, ACPTurnFinish{}); err != nil {
		t.Fatal(err)
	}
	if wake2, consumed2 := assertCoordPhaseForTest(t, s, reqID, "running", "#8 running coord wake"); wake2 <= consumed2 {
		t.Fatalf("#8: CompleteCandidateCommitIntent must wake running coordinator, wake=%d consumed=%d", wake2, consumed2)
	}
	if err := s.FinishACP(ctx, coord2, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, reqID, "idle", "#8/#9 coord finish idle with wake")

	// #9 explicit: coordinator starts turn while card A review is running, review passes mid-turn,
	// coordinator finishes with handed_off=0 -> MUST return to idle with wake preserved!
	coord3 := mustClaimStartedCoordForTest(t, s, projID, "3")
	mustRequestCardReview(t, s, reqID, cardA.ID, shaA, "rev A", 2)
	if err := s.FinishACP(ctx, coord3, ""); err != nil {
		t.Fatal(err)
	}
	wRev, err := s.ClaimProjectWork(ctx, projID, ProjectWorkClaimOptions{MaxConcurrent: 2, ReviewMaxRounds: 2})
	if err != nil || wRev == nil || wRev.Review == nil || wRev.Review.CardID != cardA.ID {
		t.Fatalf("expected card A review claim, got %+v err=%v", wRev, err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE acp_assignments SET wake=wake+1 WHERE request_id=? AND participant='coordinator'`, reqID); err != nil {
		t.Fatal(err)
	}
	coord4 := mustClaimStartedCoordForTest(t, s, projID, "4")
	if _, err := s.FinishCardReview(ctx, wRev.Review, passReviewFinish(), 2); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coord4, ""); err != nil {
		t.Fatal(err)
	}
	if wake4, consumed4 := assertCoordPhaseForTest(t, s, reqID, "idle", "#9 mid-turn review pass"); wake4 <= consumed4 {
		t.Fatalf("#9: coordinator must preserve wake after mid-turn review pass, wake=%d consumed=%d", wake4, consumed4)
	}
}

// Observable failure (Revmux Round 3 + Navigator t2h b73f633 fixes): verifies late
// binding for per-card review/check blocks (including participantless degraded
// card reviews), superseding participantless review alerts on retry without
// touching sibling card checks, multi-card task_result_v1 target_branch flow
// confirmation, external closure active card review/check guards and card check
// block verification without SourceID, and concurrent developer/coordinator
// handoff, wake, and mid-turn review completion races.
func TestTaskResultV1RevmuxFixesBatch3(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-3.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	assertLateBindingCardReviewAndAcceptanceSignals(t, s)
	assertMultiCardTaskResultFlowTargetBranchConfirm(t, s)
	assertExternalClosureFencesActiveCardWorkAndAcceptsCardCheckBlock(t, s)
	assertConcurrentDeveloperHandoffWakeAndCoordIdleRace(t, s)
}

func assertRunningDeveloperSubmissionDeferAndWake(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-running-sub")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Running developer move-to-review race")
	coord1 := mustClaimStartedCoordForTest(t, s, proj.ID, "sub-c1")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	if err := s.FinishACP(ctx, coord1, ""); err != nil {
		t.Fatal(err)
	}

	wDev, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wDev == nil || wDev.Assignment == nil || wDev.Assignment.Participant != cardA.ID {
		t.Fatalf("expected developer A claim, got %+v err=%v", wDev, err)
	}
	if err := s.StartACPPromptWithMeta(ctx, wDev.Assignment, "sess-a", "prof-a", ACPTurnStart{TurnStartHead: &baseRev}); err != nil {
		t.Fatal(err)
	}
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	// Developer moves to review (sets handed_off=2 and wakes coordinator) while developer turn is STILL running!
	_ = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "ready"})

	// Coordinator claims wake while developer A is STILL running, cannot start review yet, ends turn with handed_off=0!
	coord2 := mustClaimStartedCoordForTest(t, s, proj.ID, "sub-c2")
	if err := s.FinishACP(ctx, coord2, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, req.ID, "idle", "#1 coord idle while submitting dev still running")

	// Developer A now finishes its handed_off=2 turn -> coordinator MUST be woken once so review proceeds!
	if err := s.FinishACP(ctx, wDev.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	if wake, consumed := assertCoordPhaseForTest(t, s, req.ID, "idle", "#1 dev finish wakes coord"); wake <= consumed {
		t.Fatalf("#1: expected developer finish (handed_off=2) to wake coordinator, wake=%d consumed=%d", wake, consumed)
	}
}

func assertTaskResultRejectsRequestLevelWaiveAndRunChecks(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-no-waive", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Reject request-level waive-check and run-checks on task_result_v1",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutNotificationBinding(ctx, req.ID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Task A", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaA, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimed, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "down",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{
		Action: "waive-check", Actor: domain.RequestOwner, RequestID: req.ID, CheckID: "unit",
	}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: shaA, Scope: "all", Reason: "must fail",
	}); err == nil {
		t.Fatal("expected request-level waive-check on task_result_v1 to fail closed 409")
	}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "run-checks", Actor: domain.RequestOwner, RequestID: req.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaA}, guard); err == nil {
		t.Fatal("expected request-level run-checks on task_result_v1 to fail closed 409")
	}
	nPage, err := s.ListNotifications(ctx, NotificationQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(nPage.Notifications) != 1 {
		t.Fatalf("rejected waive-check must preserve card acceptance notification, got %+v err=%v", nPage.Notifications, err)
	}
}

func assertStartupReconcileEmitsSingleCardCheckBlockEvent(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{
		{ID: "unit_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"},
		{ID: "unit_b", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"},
	}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-reconcile-once", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Startup reconcile emits single block event per card version",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	sessID := uuid.NewV4().String()
	nBindRes, _ := s.PutNotificationBinding(ctx, req.ID, uuid.NewV4().String(), PutNotificationBindingInput{Client: domain.NotificationClientAgterm, SessionID: sessID})
	var nBind domain.NotificationBinding
	_ = json.Unmarshal(nBindRes.Body, &nBind)
	convID := uuid.NewV4().String()
	cbBindRes, _ := s.PutCallbackBinding(ctx, req.ID, uuid.NewV4().String(), PutCallbackBindingInput{Client: domain.CallbackClientCodex, ConversationID: convID})
	var cbBind domain.CallbackBinding
	_ = json.Unmarshal(cbBindRes.Body, &cbBind)
	verifier := strings.Repeat("d", 64)
	brBindRes, _ := s.CreateBlockReactionBinding(ctx, req.ID, uuid.NewV4().String(), CreateBlockReactionBindingInput{RecipientID: "reconcile-rx", TokenVerifier: verifier})
	var brBind domain.BlockReactionBinding
	_ = json.Unmarshal(brBindRes.Body, &brBind)

	card := mustAddTaskResultCard(t, s, req.ID, "Two Checks Card", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUnservicedAcceptanceChecks(ctx, map[string]bool{}); err != nil {
		t.Fatalf("ReconcileUnservicedAcceptanceChecks: %v", err)
	}
	var evCount int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM request_events WHERE request_id=? AND kind='work_blocked'`, req.ID).Scan(&evCount); err != nil || evCount != 1 {
		t.Fatalf("expected exactly 1 work_blocked event for 2 reconciled sibling checks, got %d err=%v", evCount, err)
	}
	nPage, _ := s.ListNotifications(ctx, NotificationQuery{RequestID: req.ID, ActiveOnly: true})
	cbPage, _ := s.ListCallbacks(ctx, CallbackQuery{RequestID: req.ID, ActiveOnly: true})
	brPage, _ := s.ListBlockReactions(ctx, BlockReactionQuery{RequestID: req.ID, ActiveOnly: true})
	if len(nPage.Notifications) != 1 || len(cbPage.Callbacks) != 1 || len(brPage.Reactions) != 1 {
		t.Fatalf("expected 1 alert per channel, got n=%d cb=%d br=%d", len(nPage.Notifications), len(cbPage.Callbacks), len(brPage.Reactions))
	}
	if _, err := s.ClaimNotification(ctx, nPage.Notifications[0].ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nPage.Notifications[0].Version, BindingID: nBind.ID, SessionID: sessID, ReceiverID: "rx",
	}); err != nil {
		t.Fatalf("ClaimNotification on reconciled card check failed: %v", err)
	}
	if _, err := s.ClaimCallback(ctx, cbPage.Callbacks[0].ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cbPage.Callbacks[0].Version, BindingID: cbBind.ID, ConversationID: convID, ReceiverID: "rx",
	}); err != nil {
		t.Fatalf("ClaimCallback on reconciled card check failed: %v", err)
	}
	if _, err := s.AckBlockReaction(ctx, brBind.ID, verifier, brPage.Reactions[0].ID, uuid.NewV4().String(), AckBlockReactionInput{
		ExpectedVersion: brPage.Reactions[0].Version, HandlerID: "reconcile-rx",
	}); err != nil {
		t.Fatalf("AckBlockReaction on reconciled card check failed: %v", err)
	}
}

func assertTaskResultRequestAcceptanceReadProjection(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-req-acc-read", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Request show/list/checks reflect card acceptance evidence",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddTaskResultCard(t, s, req.ID, "Single Card", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	claimed := mustClaimCardCheckForTest(t, s, proj.ID, req.ID)
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, claimed, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "unit ok", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "ok",
	})
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "passed", Summary: "done", CardVersions: []string{fmt.Sprintf("%s@%d", card.ID, card.Version)},
	}); err != nil {
		t.Fatalf("close single card task_result_v1: %v", err)
	}
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	shown := showVal.(domain.Request)
	if shown.AcceptanceStatus != domain.AcceptanceStatusChecksPassed || len(shown.AcceptanceChecks) != 1 || shown.AcceptanceChecks[0].Status != "passed" ||
		shown.Result == nil || len(shown.Result.AcceptanceChecks) != 1 || shown.Result.AcceptanceChecks[0].Status != "passed" {
		t.Fatalf("expected show and persisted Result to report checks_passed, got status=%q checks=%+v result=%+v", shown.AcceptanceStatus, shown.AcceptanceChecks, shown.Result)
	}
	chkVal, err := s.ReadRequest(ctx, RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if snap := chkVal.(domain.RequestAcceptanceSnapshot); snap.Status != domain.AcceptanceStatusChecksPassed || len(snap.Checks) != 1 || snap.Checks[0].Status != "passed" {
		t.Fatalf("expected request checks snapshot to report checks_passed, got %+v", snap)
	}
}

func assertHandoffRecoveryCardReviewScopedToParticipant(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateRevmuxProject(t, s, "tr-handoff-scope")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Handoff recovery scopes card_reviews to participant")
	cardB := mustAddTaskResultCard(t, s, req.ID, "Task B", nil, nil)
	cardD := mustAddTaskResultCard(t, s, req.ID, "Task D", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaB := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	_ = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	mustRequestCardReview(t, s, req.ID, cardB.ID, shaB, "B rev", 2)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, okB, err := handoffRecoveryRequestTx(ctx, tx, &ACPAssignment{RequestID: req.ID, Participant: cardB.ID, Workspace: proj.RootPath}); err != nil || okB {
		t.Fatalf("expected active card review on B to block B's handoff recovery, ok=%v err=%v", okB, err)
	}
	if _, okD, err := handoffRecoveryRequestTx(ctx, tx, &ACPAssignment{RequestID: req.ID, Participant: cardD.ID, Workspace: proj.RootPath}); err != nil || !okD {
		t.Fatalf("expected active card review on B NOT to block independent D's handoff recovery, ok=%v err=%v", okD, err)
	}
}

// Observable failure (Revmux Round 4 + Navigator t2h ba4585b fixes): verifies
// running-developer review readiness deferral & finish wake, rejection of
// request-level waive-check/run-checks on task_result_v1, single-event startup
// reconciliation for sibling card checks, request show/checks/close projection
// of card acceptance evidence, and per-participant card_reviews scoping in
// handoff recovery.
func TestTaskResultV1RevmuxFixesBatch4(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-4.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	assertRunningDeveloperSubmissionDeferAndWake(t, s)
	assertTaskResultRejectsRequestLevelWaiveAndRunChecks(t, s)
	assertStartupReconcileEmitsSingleCardCheckBlockEvent(t, s)
	assertTaskResultRequestAcceptanceReadProjection(t, s)
	assertHandoffRecoveryCardReviewScopedToParticipant(t, s)
}

func assertNoCriteriaTaskResultChecksStatusNotRequired(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProjectWithReviewMode(t, s, "tr-no-crit", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Task-result without acceptance criteria")
	chkVal, err := s.ReadRequest(ctx, RequestTarget{
		Action: "checks", Actor: domain.RequestOwner, RequestID: req.ID,
	}, RequestQuery{Limit: 10})
	if err != nil {
		t.Fatalf("read checks without criteria: %v", err)
	}
	if snap := chkVal.(domain.RequestAcceptanceSnapshot); snap.Status != domain.AcceptanceStatusNotRequired {
		t.Fatalf("#1: expected status=not_required without criteria, got %q", snap.Status)
	}
}

func assertWithdrawnAndInvalidatedCardChecksStatusStale(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-stale-checks", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Withdrawn and reverify cards must not report checks_passed",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Card B Dep", []string{cardA.ID}, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)

	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v1"})
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaA, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "A passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	// Rework A without resubmitting -> current checks MUST become awaiting_checks/stale_revision while ?revision=shaA stays passed!
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "rework A",
	})
	cSnap := mustReadCardChecksSnapForTest(t, s, req.ID, cardA.ID, "")
	if cSnap.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks || len(cSnap.Outcomes) != 1 || cSnap.Outcomes[0].Status != "stale_revision" {
		t.Fatalf("t2h: expected reworked card-checks to be awaiting_checks/stale_revision, got %+v", cSnap)
	}
	histSnap := mustReadCardChecksSnapForTest(t, s, req.ID, cardA.ID, shaA)
	if histSnap.AcceptanceStatus != domain.AcceptanceStatusChecksPassed {
		t.Fatalf("t2h: historical ?revision=shaA must preserve checks_passed, got %+v", histSnap)
	}

	// Resubmit & accept A, pass B, then rework A -> B becomes reverify_required and MUST NOT report checks_passed!
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v2"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaA, ExpectedResultVersion: 2}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "A v2 passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A",
	})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: shaB, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "B passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	// Invalidate A -> B becomes reverify_required!
	_ = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "done", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "rework A invalidates B",
	})
	bSnap := mustReadCardChecksSnapForTest(t, s, req.ID, cardB.ID, "")
	if bSnap.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks || len(bSnap.Outcomes) != 1 || bSnap.Outcomes[0].Status != "stale_revision" {
		t.Fatalf("t2h: expected invalidated dependent card B to report awaiting_checks/stale_revision, got %+v", bSnap)
	}
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if shown := showVal.(domain.Request); shown.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks {
		t.Fatalf("t2h: request show must report awaiting_checks after withdrawal/invalidation, got %q", shown.AcceptanceStatus)
	}
}

func mustReadCardChecksSnapForTest(t *testing.T, s *Store, reqID, cardID, rev string) domain.CardAcceptanceSnapshot {
	t.Helper()
	v, err := s.ReadRequest(t.Context(), RequestTarget{
		Action: "card-checks", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID,
	}, RequestQuery{Revision: rev, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	return v.(domain.CardAcceptanceSnapshot)
}

func assertTaskResultMessageOnlyReviewAndConsultationFinishWakes(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	// #4: Consultation developer replies to coordinator; coordinator consumes wake while dev is still running; dev finishes idle and restores coordinator wake!
	proj := mustCreateRevmuxProject(t, s, "tr-msg-consult")
	req := createStartedTaskResultRequest(t, s, proj.ID, "Consultation and review message-only finish races")
	coord1 := mustClaimStartedCoordForTest(t, s, proj.ID, "mc-c1")
	cRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Title: "Consult Card", Consultation: true,
		Spec: &domain.TaskSpec{
			Subject: "s", ExpectedResult: "r", DeliverableKind: domain.DeliverableKindGit,
			DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "ok", VerificationMethod: "test",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var cardC domain.RequestCard
	_ = json.Unmarshal(cRes.Body, &cardC)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: cardC.ID, Text: "Please propose plan",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coord1, ""); err != nil {
		t.Fatal(err)
	}
	wDevC, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wDevC == nil || wDevC.Assignment == nil || wDevC.Assignment.Participant != cardC.ID {
		t.Fatalf("expected consult dev C claim, got %+v err=%v", wDevC, err)
	}
	if err := s.StartACPPrompt(ctx, wDevC.Assignment, "sess-c-dev", "prof-dev"); err != nil {
		t.Fatal(err)
	}
	// Dev C replies to coordinator -> wakes coordinator!
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: cardC.ID, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "Proposal ready",
	}); err != nil {
		t.Fatal(err)
	}
	// Coordinator consumes directed wake while Dev C is STILL running!
	coord2 := mustClaimStartedCoordForTest(t, s, proj.ID, "mc-c2")
	// Coordinator finishes idle cleanly (cannot approve-card yet while Dev C is running) -> must NOT block!
	if err := s.FinishACP(ctx, coord2, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, req.ID, "idle", "#4 coord idle while consult dev running")
	// Dev C now finishes its handed_off=1 turn -> must stay idle (NOT blocked!) AND wake coordinator!
	if err := s.FinishACP(ctx, wDevC.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	var devPhase string
	if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, cardC.ID).Scan(&devPhase); err != nil || devPhase != "idle" {
		t.Fatalf("#4: consult dev C must finish idle after replying, phase=%q err=%v", devPhase, err)
	}
	if wake, consumed := assertCoordPhaseForTest(t, s, req.ID, "idle", "#4 consult dev finish restores coord wake"); wake <= consumed {
		t.Fatalf("#4: consult dev finish must restore coordinator wake, wake=%d consumed=%d", wake, consumed)
	}

	// #2: Message-only developer turn on pending_review card restores coordinator wake when coordinator already consumed wake!
	assertMessageOnlyPendingReviewFinishWakesCoord(t, s, proj, req.ID, cardC)
}

func assertMessageOnlyPendingReviewFinishWakesCoord(t *testing.T, s *Store, proj domain.Project, reqID string, cardC domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	baseRev := strings.Repeat("1", 40)
	shaC := strings.Repeat("c", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, reqID, cardC.ID, baseRev)
	coord3 := mustClaimStartedCoordForTest(t, s, proj.ID, "mc-c3")
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: reqID, CardID: cardC.ID}, uuid.NewV4().String(), RequestInput{
		ExpectedVersion: cardC.Version, Reason: "approved",
	}); err != nil {
		t.Fatalf("#4: approve-card after consult dev finish must succeed: %v", err)
	}
	cardC = mustReadCardForTest(t, s, reqID, cardC.ID)
	cardC = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "development", ExpectedVersion: cardC.Version})
	_ = mustMoveTaskResultCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: cardC.Version, Revision: shaC, Evidence: "v1"})
	// Coordinator sends directed question to dev C (now pending_review).
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: cardC.ID, Text: "Clarify edge case?",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coord3, ""); err != nil {
		t.Fatal(err)
	}
	var wDevMsg, coord4 *ACPAssignment
	for range 2 {
		w, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
		if err != nil || w == nil || w.Assignment == nil {
			t.Fatalf("expected concurrent coord/dev claim on pending_review card, got %+v err=%v", w, err)
		}
		switch w.Assignment.Participant {
		case cardC.ID:
			wDevMsg = w.Assignment
		case domain.Coordinator:
			coord4 = w.Assignment
		}
	}
	if wDevMsg == nil {
		t.Fatal("expected message-only dev claim on pending_review card")
	}
	if err := s.StartACPPrompt(ctx, wDevMsg, "sess-c-dev", "prof-dev"); err != nil {
		t.Fatal(err)
	}
	if coord4 != nil {
		if err := s.StartACPPrompt(ctx, coord4, "sess-c", "prof-c"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: cardC.ID, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "Edge case handled",
	}); err != nil {
		t.Fatal(err)
	}
	if coord4 == nil {
		coord4 = mustClaimStartedCoordForTest(t, s, proj.ID, "mc-c4")
	} else {
		// Coordinator finishes its initial turn (which had unconsumed wake from dev reply) and consumes that reply wake in coord4b while dev is still running!
		if err := s.FinishACP(ctx, coord4, ""); err != nil {
			t.Fatal(err)
		}
		coord4 = mustClaimStartedCoordForTest(t, s, proj.ID, "mc-c4b")
	}
	if err := s.FinishACP(ctx, coord4, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, reqID, "idle", "#2 coord idle while pending_review dev running")
	if err := s.FinishACP(ctx, wDevMsg, ""); err != nil {
		t.Fatal(err)
	}
	if wake, consumed := assertCoordPhaseForTest(t, s, reqID, "idle", "#2 pending_review message-only dev finish wakes coord"); wake <= consumed {
		t.Fatalf("#2: message-only developer finish on pending_review card must wake coordinator, wake=%d consumed=%d", wake, consumed)
	}
}

func assertTaskResultCloseReviewUpgradeVerifiedStageAndProgress(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-upgrade-ver", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Review mode upgrade close fence, verified delivery_stage, and progress env unavailable",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddTaskResultCard(t, s, req.ID, "Single Git Card", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})

	// #5: Unavailable card check BEFORE card acceptance MUST surface in request show progress!
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "docker missing",
	}); err != nil {
		t.Fatal(err)
	}
	showUnavailVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if sp := showUnavailVal.(domain.Request).Progress; sp == nil || sp.ChecksTotal != 1 || sp.ChecksUnavailable != 1 ||
		sp.VerificationReadiness != domain.VerificationEnvUnavailable || sp.EnvironmentStatus != domain.EnvironmentUnavailable ||
		sp.ResultReadiness != domain.ResultEnvUnavailable {
		t.Fatalf("#5: expected task_result_v1 progress to reflect card checks_unavailable, got %+v", sp)
	}

	// Owner retries check -> passes -> accept under coordinator mode -> THEN upgrade project to revmux!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "unit passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accept under coord mode",
	})
	// Upgrade project to revmux while request is open!
	proj.ReviewMode = domain.ReviewModeRevmux
	projRaw, _ := json.Marshal(proj)
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET review_mode='revmux', record=? WHERE id=?`, string(projRaw), proj.ID); err != nil {
		t.Fatal(err)
	}
	assertUpgradedRevmuxProgressAndCloseBlocked(t, s, req.ID, card, sha1)
	assertVerifiedSingleCardCloseShowsVerifiedStage(t, s, proj.ID, req.ID, card, sha1, guard)
}

func assertUpgradedRevmuxProgressAndCloseBlocked(t *testing.T, s *Store, reqID string, card domain.RequestCard, sha1 string) {
	t.Helper()
	ctx := t.Context()
	// #1 / t2h#1: Progress MUST report review_required=true, review_satisfied=false, awaiting_verification (NEVER ready_to_close)!
	showUpgradedVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if sp := showUpgradedVal.(domain.Request).Progress; sp == nil || !sp.ReviewRequired || sp.ReviewSatisfied || sp.ResultReadiness != domain.ResultAwaitingVerification {
		t.Fatalf("#1/t2h#1: expected awaiting_verification when revmux review missing after project upgrade, got %+v", sp)
	}
	// #3: Closing WITHOUT a passing card review MUST now fail closed 409!
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "try close", Summary: "missing revmux", CardVersions: []string{fmt.Sprintf("%s@%d", card.ID, card.Version)},
	}); err == nil {
		t.Fatal("#3: expected task_result_v1 close to fail closed 409 after project upgrade to review_mode=revmux without card review")
	}
}

func assertVerifiedSingleCardCloseShowsVerifiedStage(
	t *testing.T, s *Store, projID, reqID string, card domain.RequestCard, sha1 string, guard *RequestCommitGuard,
) {
	t.Helper()
	ctx := t.Context()
	// Rework -> resubmit -> pass check & revmux review -> accept -> close -> #6: BOTH show & Kanban report delivery_stage=verified!
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "done", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "run revmux",
	})
	card = mustMoveTaskResultCard(t, s, reqID, card.ID, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha1, Evidence: "v2",
	})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{
		Action: "card-run-checks", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), RequestInput{Revision: sha1, ExpectedResultVersion: 2}, guard); err != nil {
		t.Fatal(err)
	}
	zero := 0
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, projID, reqID), AcceptanceCheckFinish{
		State: domain.AcceptanceCheckPassed, Summary: "unit v2 passed", ExitCode: &zero,
	}); err != nil {
		t.Fatal(err)
	}
	mustRequestCardReview(t, s, reqID, card.ID, sha1, "v2 rev", 2)
	_ = mustClaimAndFinishCardReview(t, s, projID, card.ID, 2, passReviewFinish())
	card = mustMoveTaskResultCard(t, s, reqID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "verified",
	})
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "verified", Summary: "done", CardVersions: []string{fmt.Sprintf("%s@%d", card.ID, card.Version)},
	}); err != nil {
		t.Fatalf("close verified single card: %v", err)
	}
	showClosedVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if shown := showClosedVal.(domain.Request); shown.DeliveryStage != domain.KanbanDeliveryStageVerified {
		t.Fatalf("#6: expected owner show delivery_stage=verified for closed single-Git card with revmux+checks, got %q", shown.DeliveryStage)
	}
}

// Observable failure (Revmux Round 5 + Navigator t2h ee998fc fixes): verifies
// status=not_required on task_result_v1 without criteria, stale_revision after
// rework/invalidation while preserving historical ?revision PASS, message-only
// review & consultation finish coordinator wake restoration, review-mode upgrade
// close fencing, progress card-check unavailability projection, and owner show
// verified delivery_stage parity with Kanban.
func TestTaskResultV1RevmuxFixesBatch5(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	assertNoCriteriaTaskResultChecksStatusNotRequired(t, s)
	assertWithdrawnAndInvalidatedCardChecksStatusStale(t, s)
	assertTaskResultMessageOnlyReviewAndConsultationFinishWakes(t, s)
	assertTaskResultCloseReviewUpgradeVerifiedStageAndProgress(t, s)
}

func assertArtifactOnlyProgressIgnoresMissingGitProfile(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{
		{ID: "git_unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "git_prof"},
		{ID: "art_lint", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "art_prof"},
	}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-art-prof", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Artifact-only request ignores missing git check profile",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	_ = mustAddTaskResultCard(t, s, req.ID, "Artifact Card", nil, &domain.TaskSpec{
		Subject: "doc", ExpectedResult: "report", DeliverableKind: domain.DeliverableKindArtifact,
		DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "valid", VerificationMethod: "lint",
	})
	// Policy configures ONLY art_prof (git_prof is missing); artifact-only request MUST stay EnvironmentAvailable!
	showVal, err := s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{
		AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"art_prof": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sp := showVal.(domain.Request).Progress; sp == nil || sp.ChecksTotal != 1 || sp.EnvironmentStatus != domain.EnvironmentAvailable || sp.VerificationReadiness == domain.VerificationEnvUnavailable {
		t.Fatalf("t2h#2: artifact-only progress must ignore non-applicable missing git profile, got %+v", sp)
	}
}

func assertAcceptingOrdinaryCardWakesCoordForPendingConsultation(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProjectWithReviewMode(t, s, "tr-accept-consult", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Accept ordinary card wakes coord for unaddressed consultation")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Ordinary A", nil, nil)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Title: "Unaddressed Consultation", Consultation: true,
		Spec: &domain.TaskSpec{
			Subject: "s", ExpectedResult: "r", DeliverableKind: domain.DeliverableKindGit,
			DeliveryTarget: domain.DeliveryTargetLocal, AcceptanceCriteria: "ok", VerificationMethod: "test",
		},
	}); err != nil {
		t.Fatal(err)
	}
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "v1"})
	// Claim coordinator turn, accept A (sets handed_off=2), finish -> coordinator MUST be woken for pending consultation!
	coord := mustClaimStartedCoordForTest(t, s, proj.ID, "accept-consult")
	_ = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A",
	})
	if err := s.FinishACP(ctx, coord, ""); err != nil {
		t.Fatal(err)
	}
	if wake, consumed := assertCoordPhaseForTest(t, s, req.ID, "idle", "#2 accept A wakes coord for consultation"); wake <= consumed {
		t.Fatalf("#2: accepting ordinary card with pending consultation must wake coordinator, wake=%d consumed=%d", wake, consumed)
	}
}

func assertCardCheckAdmissionRejectsStaleDepsAndStaleCancelWakes(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	checks := []domain.AcceptanceCheckSpec{{ID: "unit", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "unit"}}
	proj := mustCreateProjectWithReviewMode(t, s, "tr-stale-deps", domain.ReviewModeCoordinator)
	resReq, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Reject card-run-checks on stale deps and wake coord on stale cancel",
		ProtocolVersion: domain.RequestProtocolTaskResult, AcceptanceChecks: checks,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(resReq.Body, &req)
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardA := mustAddTaskResultCard(t, s, req.ID, "Dep A", nil, nil)
	cardB := mustAddTaskResultCard(t, s, req.ID, "Child B", []string{cardA.ID}, nil)
	baseRev := strings.Repeat("1", 40)
	shaA1 := strings.Repeat("a", 40)
	shaA2 := strings.Repeat("c", 40)
	shaB := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)
	guard := &RequestCommitGuard{AcceptancePolicy: &AcceptanceCheckPolicy{Profiles: map[string]bool{"unit": true}}}
	zero := 0

	// Pass & accept A v1.
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA1, Evidence: "A v1"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{Revision: shaA1, ExpectedResultVersion: 1}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, Summary: "ok", ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}
	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A1"})

	// Submit B pinning A@v1, then rework & re-accept A at v2 (leaving B reverify_required with stale A@v1 pin).
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})

	cardA = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "done", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "rework A"})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: shaA2, Evidence: "A v2"})
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardA.ID}, uuid.NewV4().String(), RequestInput{Revision: shaA2, ExpectedResultVersion: 2}, guard); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishCardAcceptanceCheck(ctx, mustClaimCardCheckForTest(t, s, proj.ID, req.ID), AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, Summary: "ok2", ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}
	_ = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A2"})

	// Admission on B with stale A@v1 pin MUST now fail closed 409!
	if _, err := s.MutateRequestVerified(ctx, RequestTarget{Action: "card-run-checks", Actor: domain.Coordinator, RequestID: req.ID, CardID: cardB.ID}, uuid.NewV4().String(), RequestInput{Revision: shaB, ExpectedResultVersion: 1}, guard); err == nil {
		t.Fatal("#3: expected card-run-checks on B with stale dependency pin A@v1 to fail closed 409")
	}
	// Drain coordinator wake, seed a queued check row for B with stale dep pin, and claim -> stale cancel MUST wake coordinator!
	drainCoordinatorWakeForTest(t, s, proj.ID, req.ID)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO card_acceptance_runs(
 id,request_id,card_id,result_version,project_id,criteria_version,check_id,verifier_profile,verifier_config_digest,
 revision,artifact_digest,state,attempt,claim,summary,exit_code,started_at,finished_at,superseded_by,created_at
) VALUES(?,?,?,1,?,1,'unit','unit','',?,'','queued',99,'','',NULL,'','','',?)`,
		uuid.NewV4().String(), req.ID, cardB.ID, proj.ID, shaB, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	wAfter, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	// ClaimProjectWork cancelled the stale check and woke coordinator (returning coordinator claim immediately or leaving wake>consumed)!
	if wAfter == nil || wAfter.Assignment == nil || wAfter.Assignment.Participant != domain.Coordinator {
		if wake, consumed := assertCoordPhaseForTest(t, s, req.ID, "idle", "#3 stale cancel wakes coord"); wake <= consumed {
			t.Fatalf("#3: expected stale queued check cancellation to wake coordinator, wAfter=%+v wake=%d consumed=%d", wAfter, wake, consumed)
		}
	}
}

func assertCardDeliveryEnforcesLatchedSQLReviewRequired(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProjectWithReviewMode(t, s, "tr-deliv-latch", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "Card delivery enforces latched work_requests.review_required")
	cardA := mustAddTaskResultCard(t, s, req.ID, "Card A", nil, &domain.TaskSpec{
		Subject: "a", ExpectedResult: "mr a", DeliverableKind: domain.DeliverableKindGit,
		DeliveryTarget: domain.DeliveryTargetMR, AcceptanceCriteria: "ok", VerificationMethod: "test",
	})
	cardB := mustAddTaskResultCard(t, s, req.ID, "Card B", nil, nil)
	baseRev := strings.Repeat("1", 40)
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardA.ID, baseRev)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, cardB.ID, baseRev)

	// Accept A under coordinator review (no revmux review).
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: cardA.Version})
	cardA = mustMoveTaskResultCard(t, s, req.ID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: cardA.Version, Revision: shaA, Evidence: "A v1"})
	_ = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "accept A"})

	// Switch project to revmux, request review for B (latching SQL work_requests.review_required=1), then switch project BACK to coordinator!
	proj.ReviewMode = domain.ReviewModeRevmux
	rawRev, _ := json.Marshal(proj)
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET review_mode='revmux', record=? WHERE id=?`, string(rawRev), proj.ID); err != nil {
		t.Fatal(err)
	}
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: cardB.Version})
	cardB = mustMoveTaskResultCard(t, s, req.ID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: cardB.Version, Revision: shaB, Evidence: "B v1"})
	mustRequestCardReview(t, s, req.ID, cardB.ID, shaB, "B rev", 2)
	proj.ReviewMode = domain.ReviewModeCoordinator
	rawCoord, _ := json.Marshal(proj)
	if _, err := s.db.ExecContext(ctx, `UPDATE projects SET review_mode='coordinator', record=? WHERE id=?`, string(rawCoord), proj.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := s.SetProjectDeliveryPolicy(ctx, proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, CreatePullRequest: boolVal(true),
	}); err != nil {
		t.Fatal(err)
	}
	// PrepareCardDelivery on unreviewed A MUST fail closed 409 due to latched SQL review_required=1!
	if _, err := s.PrepareCardDelivery(ctx, PrepareCardDeliveryInput{
		RequestID: req.ID, CardID: cardA.ID, IdempotencyKey: uuid.NewV4().String(),
		Action: domain.DeliveryActionCreatePullRequest, TargetBranch: "main",
		ExpectedResultVersion: 1, ExpectedRevision: shaA,
	}); err == nil || !strings.Contains(err.Error(), "review") {
		t.Fatalf("#4: expected PrepareCardDelivery on unreviewed card A to fail on latched SQL review_required=1, got %v", err)
	}
}

// Observable failure (Revmux Round 6 + Navigator t2h 8f12042 fixes): verifies
// artifact-only progress ignores missing non-applicable Git check profiles,
// accepting an ordinary card wakes coordinator for pending consultations,
// card-check admission rejects stale dependency pins and stale-cancel wakes
// coordinator, and per-card delivery enforces latched SQL review_required=1.
func TestTaskResultV1RevmuxFixesBatch6(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "task-result-revmux-6.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	assertArtifactOnlyProgressIgnoresMissingGitProfile(t, s)
	assertAcceptingOrdinaryCardWakesCoordForPendingConsultation(t, s)
	assertCardCheckAdmissionRejectsStaleDepsAndStaleCancelWakes(t, s)
	assertCardDeliveryEnforcesLatchedSQLReviewRequired(t, s)
	assertAllDoneDirectedReplyConcurrentFinishWakesClose(t, s)
}

func assertAllDoneDirectedReplyConcurrentFinishWakesClose(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	proj := mustCreateProjectWithReviewMode(t, s, "tr-alldone-reply", domain.ReviewModeCoordinator)
	req := createStartedTaskResultRequest(t, s, proj.ID, "All-done directed reply concurrent finish race")
	card := mustAddTaskResultCard(t, s, req.ID, "Final Card", nil, nil)
	baseRev := strings.Repeat("1", 40)
	sha1 := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseRev)
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "development", ExpectedVersion: card.Version})
	card = mustMoveTaskResultCard(t, s, req.ID, card.ID, card.ID, RequestInput{State: "review", ExpectedVersion: card.Version, Revision: sha1, Evidence: "v1"})
	// Coordinator accepts the last card AND sends a directed follow-up question to the developer before closing.
	coord1 := mustClaimStartedCoordForTest(t, s, proj.ID, "ad-c1")
	card = mustMoveTaskResultCard(t, s, req.ID, domain.Coordinator, card.ID, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "accept",
	})
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: card.ID, Text: "Confirm release notes?",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(ctx, coord1, ""); err != nil {
		t.Fatal(err)
	}
	// Developer claims the directed question and replies to coordinator while STILL running.
	wDev, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{MaxConcurrent: 2})
	if err != nil || wDev == nil || wDev.Assignment == nil || wDev.Assignment.Participant != card.ID {
		t.Fatalf("expected directed dev claim on accepted card, got %+v err=%v", wDev, err)
	}
	if err := s.StartACPPrompt(ctx, wDev.Assignment, "sess-d", "prof-d"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "message", Actor: card.ID, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "Release notes confirmed",
	}); err != nil {
		t.Fatal(err)
	}
	// Coordinator consumes the reply wake BEFORE dev finishes; close is still fenced by active dev, so coord ends idle!
	coord2 := mustClaimStartedCoordForTest(t, s, proj.ID, "ad-c2")
	if err := s.FinishACP(ctx, coord2, ""); err != nil {
		t.Fatal(err)
	}
	assertCoordPhaseForTest(t, s, req.ID, "idle", "all-done coord idle while accepted card dev still running")
	// Developer now finishes -> coordinator MUST be woken and able to close!
	if err := s.FinishACP(ctx, wDev.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	if wake, consumed := assertCoordPhaseForTest(t, s, req.ID, "idle", "all-done dev finish wakes coord for close"); wake <= consumed {
		t.Fatalf("expected accepted card dev finish to wake coordinator for close, wake=%d consumed=%d", wake, consumed)
	}
	coord3 := mustClaimStartedCoordForTest(t, s, proj.ID, "ad-c3")
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "verified", Summary: "done", CardVersions: []string{fmt.Sprintf("%s@%d", card.ID, card.Version)},
	}); err != nil {
		t.Fatalf("coordinator close after dev reply finish must succeed: %v", err)
	}
	if err := s.FinishACP(ctx, coord3, ""); err != nil {
		t.Fatal(err)
	}
}
