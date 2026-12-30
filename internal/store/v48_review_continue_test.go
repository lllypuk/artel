package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestV48MigrationUpgradeRollbackAndFutureVersion(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v48-migrate.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateProject(t, s, "v48-proj")
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{ProjectID: proj.ID, Goal: "Migrate v47 to v48"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}

	// Downgrade cleanly to v47.
	if _, err := s.db.ExecContext(ctx, `DROP TABLE request_review_grants; PRAGMA user_version=47;`); err != nil {
		t.Fatalf("downgrade to v47: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Broken v48 DDL rolls back cleanly to v47.
	orig := v48Schema
	v48Schema = orig + "\nBROKEN V48 DDL;"
	broken, err := Open(ctx, dbPath)
	v48Schema = orig
	if err == nil {
		_ = broken.Close()
		t.Fatal("broken v48 migration succeeded")
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver, tblCount int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 47 {
		t.Fatalf("rolled back version=%d want 47 (err=%v)", ver, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='request_review_grants'").Scan(&tblCount); err != nil || tblCount != 0 {
		t.Fatalf("partial request_review_grants left behind: %d (%v)", tblCount, err)
	}
	_ = raw.Close()

	// Clean upgrade v47 -> v48 passes foreign_key_check and preserves existing request.
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v47->v48: %v", err)
	}
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d (err=%v)", ver, schemaVersion, err)
	}
	fkRows, err := upgraded.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("foreign_key_check failed after v48 upgrade")
	}
	_ = fkRows.Close()

	// Future version fails closed.
	if _, err := upgraded.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = upgraded.Close()
	if future, err := Open(ctx, dbPath); err == nil {
		_ = future.Close()
		t.Fatal("expected fail-closed error on future schema version")
	}
}

func decodeReviewContinueResult(t *testing.T, res Result) domain.RequestReviewContinueResult {
	t.Helper()
	var out domain.RequestReviewContinueResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatalf("decode RequestReviewContinueResult: %v (%s)", err, res.Body)
	}
	return out
}

func readBudgetForActor(t *testing.T, s *Store, reqID, actor string, policy *ReviewPolicy) domain.RequestReviewBudget {
	t.Helper()
	val, err := s.ReadRequest(t.Context(), RequestTarget{Action: "review-budget", Actor: actor, RequestID: reqID}, RequestQuery{ReviewPolicy: policy})
	if err != nil {
		t.Fatalf("read review-budget (%s): %v", actor, err)
	}
	b, ok := val.(domain.RequestReviewBudget)
	if !ok {
		t.Fatalf("unexpected review-budget type %T", val)
	}
	return b
}

func insertConsumedCandidateReviewErrorOp(t *testing.T, s *Store, reqID, cardID, rev string) {
	t.Helper()
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, `INSERT INTO request_tech_ops(
 id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at
) VALUES(?,?,?,?,?,'candidate_review',1,'hybrid','v1','','failed',1,'candidate review error','[]','review_error','','','2026-12-30T10:00:00Z','2026-12-30T10:00:01Z','2026-12-30T10:02:00Z','2026-12-30T10:02:00Z')`,
		uuid.NewV4().String(), reqID, cardID, 3, rev)
	if err != nil {
		t.Fatalf("insert candidate_review error op: %v", err)
	}
}

func latestReviewBlockEventID(t *testing.T, s *Store, reqID string) string {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(page.Events) - 1; i >= 0; i-- {
		ev := page.Events[i]
		isReviewBlock := ev.BlockSource == domain.RequestBlockSourceReview ||
			(ev.BlockSource == domain.RequestBlockSourceACP && ev.ReasonCode == domain.RequestBlockReasonReviewRoundLimit)
		if ev.Kind == domain.RequestEventWorkBlocked && isReviewBlock && ev.Participant != "" {
			return ev.EventID
		}
	}
	t.Fatalf("no participant review work_blocked event found in %+v", page.Events)
	return ""
}

// TestPilotCase87CandidateReviewErrorAndLimitContinuation reproduces #87:
// 1 candidate_review(review_error) + 4 request-review rounds (error -> FAIL 12 -> FAIL 6 -> FAIL 5)
// hitting limit 5 with .round=4, followed by owner-only review-continue on a new verified SHA,
// covering auth, active-turn conflict, stale block/review CAS, idempotent replay, and clean close.
func TestPilotCase87CandidateReviewErrorAndLimitContinuation(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	policy := &ReviewPolicy{MaxRounds: 5}
	sha4 := strings.Repeat("4", 40)
	shaFix := strings.Repeat("5", 40)
	reqID, card, r1, r4, blockEvID := runPilotCase87Exhaustion(t, b, policy, sha4)

	assertPilotCase87BudgetAndShow(t, b, reqID, card.ID, blockEvID, policy)
	assertPilotCase87ContinueGuards(t, b, reqID, card, r1.ID, r4.ID, blockEvID, sha4, shaFix, policy)
	assertPilotCase87ContinueReplayAndClose(t, b, reqID, r4.ID, blockEvID, shaFix, policy)
}

func runPilotCase87Exhaustion(t *testing.T, b *reviewStoreBoard, policy *ReviewPolicy, sha4 string) (string, domain.RequestCard, domain.RequestReview, domain.RequestReview, string) {
	t.Helper()
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	reqID, card := b.createStartedWithAcceptedCard(sha1)
	insertConsumedCandidateReviewErrorOp(t, b.s, reqID, card.ID, sha1)

	exit1, exit2 := 1, 2
	r1 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{
		State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "revmux synthesis failed (idle_timeout)",
		Diagnostic: &domain.RequestReviewDiagnostic{Category: domain.RequestReviewDiagnosticSynthesisFailed, Stage: "synthesis", ReasonCode: "idle_timeout", NextStep: "retry_review"},
	}, 5)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry after synthesis error"})

	card = b.reworkAndAccept(reqID, card, sha2, "fix r1")
	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha2, Verification: "v2"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 12, Sources: cleanSources()}, 5)

	card = b.reworkAndAccept(reqID, card, sha3, "fix r2")
	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha3, Verification: "v3"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 6, Sources: cleanSources()}, 5)

	card = b.reworkAndAccept(reqID, card, sha4, "fix r3")
	r4Queued := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha4, Verification: "v4"}, policy))
	r4 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 5, Sources: cleanSources()}, 5)
	if r4.Round != 4 || r4Queued.ID != r4.ID || !strings.Contains(r4.StopReason, "review round limit (5) reached") {
		t.Fatalf("expected round 4 hitting limit 5, got %+v", r4)
	}
	return reqID, card, r1, r4, latestReviewBlockEventID(t, b.s, reqID)
}

func assertPilotCase87BudgetAndShow(t *testing.T, b *reviewStoreBoard, reqID, cardID, blockEvID string, policy *ReviewPolicy) {
	t.Helper()
	assertPilotCase87Budget(t, b, reqID, blockEvID, policy)
	assertPilotCase87ShowVisibility(t, b, reqID, cardID, policy)
}

func assertPilotCase87Budget(t *testing.T, b *reviewStoreBoard, reqID, blockEvID string, policy *ReviewPolicy) {
	t.Helper()
	budget := readBudgetForActor(t, b.s, reqID, domain.Coordinator, policy)
	if budget.BaseMaxRounds != 5 || budget.EffectiveMaxRounds != 5 || budget.ConsumedRounds != 5 || budget.RemainingRounds != 0 || !budget.Exhausted {
		t.Fatalf("unexpected exhausted budget totals: %+v", budget)
	}
	if budget.RequestReviewRounds != 4 || budget.CandidateReviewRounds != 1 || budget.CandidateReviewErrorRounds != 1 ||
		budget.TechnicalErrorRounds != 1 || budget.VerifiedFailedRounds != 3 || budget.VerifiedPassedRounds != 0 {
		t.Fatalf("unexpected round breakdown: %+v", budget)
	}
	if budget.LatestVerifiedRound != 4 || budget.LatestVerifiedGatingCount == nil || *budget.LatestVerifiedGatingCount != 5 {
		t.Fatalf("expected latest verified gating count = 5 (never summed across rounds), got %+v", budget)
	}
	if budget.CurrentReviewBlockEventID != blockEvID ||
		!slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") ||
		slices.Contains(budget.AvailableActions, "owner_close_external") ||
		budget.UnavailableReasons["close_external"] != "record external-completion first" ||
		budget.UnavailableReasons["follow_up"] != "request must be done" {
		t.Fatalf("unexpected actionability in budget: %+v", budget)
	}
}

func assertPilotCase87ShowVisibility(t *testing.T, b *reviewStoreBoard, reqID, cardID string, policy *ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	showOwnerVal, err := b.s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{ReviewPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if showOwner := showOwnerVal.(domain.Request); showOwner.ReviewBudget == nil || showOwner.ReviewBudget.ConsumedRounds != 5 {
		t.Fatalf("expected review_budget on owner show, got %+v", showOwner.ReviewBudget)
	}
	showDevVal, err := b.s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: cardID, RequestID: reqID}, RequestQuery{ReviewPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	if showDev := showDevVal.(domain.Request); showDev.ReviewBudget != nil {
		t.Fatalf("developer show must not expose review_budget: %+v", showDev.ReviewBudget)
	}
}

func assertPilotCase87ContinueGuards(t *testing.T, b *reviewStoreBoard, reqID string, card domain.RequestCard, r1ID, r4ID, blockEvID, sha4, shaFix string, policy *ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	b.mutateExpectErrWithPolicy(reqID, domain.Coordinator, "review-continue", RequestInput{
		Revision: shaFix, Verification: "v5", Reason: "coord attempt", ExpectedBlockEventID: blockEvID,
	}, policy, "forbidden")
	b.mutateExpectErrWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: shaFix, Verification: "v5"}, policy, "conflict")

	// Unchanged failed sha4 is rejected before rework.
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha4, Verification: "v5", Reason: "same failed sha", ExpectedBlockEventID: blockEvID, ExpectedReviewID: r4ID,
	}, policy, "conflict")

	// Accept fixed revision shaFix FIRST so the active-block & review CAS checks actually run!
	card = b.reworkAndAccept(reqID, card, shaFix, "fix remaining 5 findings")
	assertErrContains := func(in RequestInput, wantSub string) {
		t.Helper()
		_, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "review-continue", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), in, &RequestCommitGuard{ReviewPolicy: policy})
		if err == nil || !strings.Contains(err.Error(), wantSub) {
			t.Fatalf("expected error containing %q, got %v", wantSub, err)
		}
	}
	assertErrContains(RequestInput{
		Revision: shaFix, Verification: "v5", Reason: "missing block id", ExpectedReviewID: r4ID,
	}, "expected_block_event_id required")
	assertErrContains(RequestInput{
		Revision: shaFix, Verification: "v5", Reason: "stale block id", ExpectedBlockEventID: uuid.NewV4().String(), ExpectedReviewID: r4ID,
	}, "expected_block_event_id does not match")
	assertErrContains(RequestInput{
		Revision: shaFix, Verification: "v5", Reason: "stale review id", ExpectedBlockEventID: blockEvID, ExpectedReviewID: r1ID,
	}, "expected_review_id does not match")

	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='running', claim='active-claim' WHERE request_id=? AND participant=?", reqID, card.ID); err != nil {
		t.Fatal(err)
	}
	assertErrContains(RequestInput{
		Revision: shaFix, Verification: "v5", Reason: "conflict with active dev turn", ExpectedBlockEventID: blockEvID, ExpectedReviewID: r4ID,
	}, "active ACP turn")
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle', claim='' WHERE request_id=? AND participant=?", reqID, card.ID); err != nil {
		t.Fatal(err)
	}
}

func assertPilotCase87ContinueReplayAndClose(t *testing.T, b *reviewStoreBoard, reqID, r4ID, blockEvID, shaFix string, policy *ReviewPolicy) {
	t.Helper()
	contKey := uuid.NewV4().String()
	contIn := RequestInput{
		Revision:             shaFix,
		Verification:         "verified fixes for 5 findings on shaFix",
		Reason:               "1 candidate_review error and 1 synthesis error consumed base budget",
		ExpectedBlockEventID: blockEvID,
		ExpectedReviewID:     r4ID,
	}
	res1 := b.mutateKeyWithPolicy(reqID, domain.RequestOwner, contKey, "review-continue", contIn, policy)
	cont := decodeReviewContinueResult(t, res1)
	if cont.Grant.GrantNo != 1 || cont.Grant.ExtraRounds != 1 || cont.Grant.TargetRevision != shaFix ||
		cont.Grant.ExpectedBlockEventID != blockEvID || cont.Grant.ReviewID != cont.Review.ID ||
		cont.Review.Round != 5 || cont.Review.RequestedBy != domain.RequestOwner ||
		cont.Budget.EffectiveMaxRounds != 6 || cont.Budget.OwnerGrantedRounds != 1 || cont.Budget.OwnerGrantsRemaining != 2 {
		t.Fatalf("unexpected review-continue result: %+v", cont)
	}

	resReplay := b.mutateKeyWithPolicy(reqID, domain.RequestOwner, contKey, "review-continue", contIn, policy)
	if !bytes.Equal(res1.Body, resReplay.Body) {
		t.Fatalf("expected byte-exact idempotent replay")
	}
	badReplay := contIn
	badReplay.Reason = "different reason"
	b.mutateExpectErrKeyWithPolicy(reqID, domain.RequestOwner, contKey, "review-continue", badReplay, policy, "conflict")
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", contIn, policy, "conflict")

	c5 := mustClaimReview(t, b.s, b.projectID, 5)
	if c5.Review.ID != cont.Review.ID || c5.TaskMaxRounds < 1 {
		t.Fatalf("unexpected claimed continuation review: %+v", c5)
	}
	zero := 0
	passed := mustFinishReview(t, b.s, c5, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 5)
	if passed.State != domain.RequestReviewPassed || passed.Round != 5 {
		t.Fatalf("expected round 5 passed, got %+v", passed)
	}
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{Revision: shaFix, Verification: "all green", Summary: "Closed after audited continuation"})
	finalBudget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy)
	if finalBudget.RequestReviewRounds != 5 || len(finalBudget.Grants) != 1 || finalBudget.VerifiedPassedRounds != 1 ||
		!slices.Contains(finalBudget.AvailableActions, "follow_up") {
		t.Fatalf("unexpected post-close budget/history: %+v", finalBudget)
	}
}

// TestPilotCase88PostOwnerMessageContinuationAndGrantCap reproduces #88:
// error -> error -> FAIL 10 -> degraded 1/2 (3 gating, participant="") -> FAIL 2 (limit 5),
// owner message lifts block, fixes land on new SHA 8648a0e..., stale block rejected,
// owner review-continue runs round 6, and hard grant cap (3) cannot be exceeded.
func TestPilotCase88PostOwnerMessageContinuationAndGrantCap(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	policy := &ReviewPolicy{MaxRounds: 5}
	sha8648 := "8648a0e000000000000000000000000000000001"
	reqID, card, r5, staleBlockID := runPilotCase88ExhaustionAndFix(t, b, policy, sha8648)
	assertPilotCase88BudgetAndStaleBlock(t, b, reqID, r5.ID, staleBlockID, sha8648, policy)
	assertPilotCase88GrantsRestartAndCap(t, b, reqID, card, r5.ID, sha8648, policy)
}

func runPilotCase88ExhaustionAndFix(t *testing.T, b *reviewStoreBoard, policy *ReviewPolicy, sha8648 string) (string, domain.RequestCard, domain.RequestReview, string) {
	t.Helper()
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)
	reqID, card := b.createStartedWithAcceptedCard(sha1)
	exit1, exit2 := 1, 2

	r1 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "synthesis exited -1"}, 5)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry r1"})

	r2 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v2", RetryOf: r1.ID}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "synthesis exited -1"}, 5)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry r2"})

	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v3", RetryOf: r2.ID}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 10, Sources: cleanSources()}, 5)

	card = b.reworkAndAccept(reqID, card, sha2, "fix 10 findings")
	r4 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha2, Verification: "v4"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{
		State: domain.RequestReviewDegraded, ExitCode: &exit1, GatingCount: 3,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs+impl"}},
	}, 5)

	card = b.reworkAndAccept(reqID, card, sha3, "address degraded findings")
	r5Queued := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha3, Verification: "v5"}, policy))
	r5 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: cleanSources()}, 5)
	if r5.Round != 5 || r5Queued.ID != r5.ID || r4.Round != 4 {
		t.Fatalf("unexpected rounds r4=%+v r5=%+v", r4, r5)
	}
	staleBlockID := latestReviewBlockEventID(t, b.s, reqID)

	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "fix the last 2 findings"})
	card = b.reworkAndAccept(reqID, card, sha8648, "fixed 2 findings on 8648a0e")
	return reqID, card, r5, staleBlockID
}

func assertPilotCase88BudgetAndStaleBlock(t *testing.T, b *reviewStoreBoard, reqID, r5ID, staleBlockID, sha8648 string, policy *ReviewPolicy) {
	t.Helper()
	budget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy)
	if budget.TechnicalErrorRounds != 2 || budget.IncompleteRosterRounds != 1 || budget.VerifiedFailedRounds != 2 ||
		budget.LatestVerifiedRound != 5 || budget.LatestVerifiedGatingCount == nil || *budget.LatestVerifiedGatingCount != 2 ||
		budget.CurrentReviewBlockEventID != "" || budget.UnavailableReasons["close_external"] != "request has pending scheduled ACP work" ||
		!slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("unexpected #88 budget summary: %+v", budget)
	}
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha8648, Verification: "v6", Reason: "stale block", ExpectedBlockEventID: staleBlockID, ExpectedReviewID: r5ID,
	}, policy, "conflict")
}

func assertPilotCase88GrantsRestartAndCap(t *testing.T, b *reviewStoreBoard, reqID string, card domain.RequestCard, r5ID, sha8648 string, policy *ReviewPolicy) {
	t.Helper()
	exit1 := 1
	c6Res := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha8648, Verification: "v6 on 8648a0e", Reason: "3 prior rounds were infra/degraded; re-check new SHA", ExpectedReviewID: r5ID,
	}, policy))
	if c6Res.Review.Round != 6 || c6Res.Budget.EffectiveMaxRounds != 6 || c6Res.Budget.OwnerGrantsRemaining != 2 {
		t.Fatalf("unexpected grant 1 result: %+v", c6Res)
	}
	claimed6 := mustClaimReview(t, b.s, b.projectID, 5)
	if claimed6.Review.ID != c6Res.Review.ID {
		t.Fatalf("expected round 6 claimed, got %+v", claimed6)
	}
	if err := b.s.RecoverReviewsWithMaxRounds(t.Context(), map[string]int{b.projectID: 5}); err != nil {
		t.Fatalf("RecoverReviewsWithMaxRounds: %v", err)
	}
	r6BlockID := latestReviewBlockEventID(t, b.s, reqID)
	c7Res := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha8648, Verification: "v7 retry after restart", Reason: "daemon restart interrupted round 6",
		ExpectedBlockEventID: r6BlockID, ExpectedReviewID: c6Res.Review.ID,
	}, policy))
	if c7Res.Grant.GrantNo != 2 || c7Res.Review.RetryOf != c6Res.Review.ID || c7Res.Budget.OwnerGrantsRemaining != 1 {
		t.Fatalf("unexpected grant 2 retry result: %+v", c7Res)
	}
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 5)

	shaFinal := strings.Repeat("f", 40)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "fix last finding"})
	card = b.reworkAndAccept(reqID, card, shaFinal, "fixed final finding")
	c8Res := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: shaFinal, Verification: "v8 final grant", Reason: "final bounded continuation", ExpectedReviewID: c7Res.Review.ID,
	}, policy))
	if c8Res.Grant.GrantNo != 3 || c8Res.Budget.OwnerGrantsRemaining != 0 || c8Res.Budget.EffectiveMaxRounds != 8 {
		t.Fatalf("unexpected grant 3 result: %+v", c8Res)
	}
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 5)

	shaOver := strings.Repeat("9", 40)
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "try over cap"})
	_ = b.reworkAndAccept(reqID, card, shaOver, "over cap sha")
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: shaOver, Verification: "v9 over cap", Reason: "exceeding grant cap", ExpectedReviewID: c8Res.Review.ID,
	}, policy, "conflict")
	cappedBudget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy)
	if cappedBudget.OwnerGrantsRemaining != 0 || slices.Contains(cappedBudget.AvailableActions, "owner_review_continue_on_new_revision") ||
		!strings.Contains(cappedBudget.UnavailableReasons["review_continue"], "grant cap") {
		t.Fatalf("expected grant cap reflected in budget: %+v", cappedBudget)
	}
}

func (b *reviewStoreBoard) mutateKeyWithPolicy(reqID, actor, key, action string, in RequestInput, policy *ReviewPolicy) Result {
	b.t.Helper()
	res, err := b.s.MutateRequestVerified(b.t.Context(), RequestTarget{Action: action, Actor: actor, RequestID: reqID}, key, in, &RequestCommitGuard{ReviewPolicy: policy})
	if err != nil {
		b.t.Fatalf("%s(%s): %v", action, actor, err)
	}
	return res
}

func (b *reviewStoreBoard) mutateWithPolicy(reqID, actor, action string, in RequestInput, policy *ReviewPolicy) Result {
	b.t.Helper()
	return b.mutateKeyWithPolicy(reqID, actor, uuid.NewV4().String(), action, in, policy)
}

func (b *reviewStoreBoard) mutateExpectErrKeyWithPolicy(reqID, actor, key, action string, in RequestInput, policy *ReviewPolicy, wantCode string) {
	b.t.Helper()
	_, err := b.s.MutateRequestVerified(b.t.Context(), RequestTarget{Action: action, Actor: actor, RequestID: reqID}, key, in, &RequestCommitGuard{ReviewPolicy: policy})
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != wantCode {
		b.t.Fatalf("%s(%s): got err=%v want code %q", action, actor, err, wantCode)
	}
}

func (b *reviewStoreBoard) mutateExpectErrWithPolicy(reqID, actor, action string, in RequestInput, policy *ReviewPolicy, wantCode string) {
	b.t.Helper()
	b.mutateExpectErrKeyWithPolicy(reqID, actor, uuid.NewV4().String(), action, in, policy, wantCode)
}

func (b *reviewStoreBoard) createStartedWithAcceptedCard(sha string) (string, domain.RequestCard) {
	b.t.Helper()
	reqID := b.startWithReadyWorkspace()
	card := b.addDoneCard(reqID, sha)
	return reqID, card
}

// TestFinal88UnblockedReviewLimitExternalClosureAndFlowConfirm reproduces the
// exact ФИНАЛ-88 counterexample:
//   - review_required=true, mandatory review budget exhausted (2/2, FAIL 2),
//   - block lifted, coordinator asks owner decision, owner answers "pause without
//     continuing", coordinator cleanly finishes turn -> running/queued/blocked/waiting=0,
//   - external-completion (initiator_agent) recorded on a descendant SHA without
//     altering original cards/workspace,
//   - owner closes via expected_review_id -> closed_external (never done, result=nil,
//     review_id pinned, history & external_completion preserved) -> flow confirm succeeds
//     with owner_confirm_external.
func TestFinal88UnblockedReviewLimitExternalClosureAndFlowConfirm(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	b.s.SetACPClock(func() time.Time { return now })
	policy := &ReviewPolicy{MaxRounds: 2}

	req, card, r1, r2, staleBlockID := setupFinal88IdleExhaustedRequest(t, b, policy, func(ts time.Time) { now = ts })
	shaDesc := "8648a0e000000000000000000000000000000099"

	// Before recording external-completion, review-budget explains that external-completion is required.
	preBudget := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy)
	if slices.Contains(preBudget.AvailableActions, "owner_close_external") ||
		!strings.Contains(preBudget.UnavailableReasons["close_external"], "external-completion") {
		t.Fatalf("expected external-completion prerequisite in budget, got %+v", preBudget)
	}

	// Record initiator_agent external completion on descendant revision.
	src := string(domain.ExternalAssistanceInitiatorAgent)
	if _, err := b.s.RecordExternalCompletion(ctx, req.ID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision: shaDesc, AssistanceSource: &src,
	}); err != nil {
		t.Fatalf("RecordExternalCompletion: %v", err)
	}
	readyBudget := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy)
	if !slices.Contains(readyBudget.AvailableActions, "owner_close_external") {
		t.Fatalf("expected owner_close_external available once idle+exhausted+external_completion recorded: %+v", readyBudget)
	}

	assertFinal88CloseExternalGuards(t, b, req.ID, r1.ID, r2.ID, staleBlockID, shaDesc, policy)
	assertFinal88CloseExternalCommitAndFlowConfirm(t, b, req, card, r2.ID, shaDesc, policy, func(ts time.Time) { now = ts })
}

func setupFinal88IdleExhaustedRequest(
	t *testing.T,
	b *reviewStoreBoard,
	policy *ReviewPolicy,
	setNow func(time.Time),
) (domain.Request, domain.RequestCard, domain.RequestReview, domain.RequestReview, string) {
	t.Helper()
	ctx := t.Context()
	createRes := b.mutate("", domain.RequestOwner, "", "create", RequestInput{
		ProjectID: b.projectID, Goal: "Final-88 unblocked external closure", DeliveryGoalID: "goal-final-88",
	})
	var req domain.Request
	if err := json.Unmarshal(createRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	b.startReadyRequest(req.ID)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	card := b.addDoneCard(req.ID, sha1)
	exit1, exit2 := 1, 2

	// Round 1: error, owner message lifts block.
	r1 := decodeReview(t, b.mutateWithPolicy(req.ID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 2), ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "synthesis error"}, 2)
	b.mutate(req.ID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "continue after error"})

	// Round 2: FAIL 2 -> hits limit 2/2 and blocks coordinator (seq 323).
	card = b.reworkAndAccept(req.ID, card, sha2, "fix r1")
	r2 := decodeReview(t, b.mutateWithPolicy(req.ID, domain.Coordinator, "request-review", RequestInput{Revision: sha2, Verification: "v2"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 2), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: cleanSources()}, 2)
	staleBlockID := latestReviewBlockEventID(t, b.s, req.ID)

	// Owner message lifts block; coordinator asks decision (seq 326), owner answers pause (seq 328),
	// coordinator confirms stop in a clean completed turn -> running=queued=blocked=waiting=0.
	setNow(time.Date(2026, 12, 30, 20, 10, 0, 0, time.UTC))
	b.mutate(req.ID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "check status"})
	var dec domain.RequestDecision
	if err := json.Unmarshal(b.mutate(req.ID, domain.Coordinator, "", "ask", RequestInput{
		Question: "Review limit reached; continue or pause?", Scope: "review", Options: []string{"continue", "pause"}, Recommendation: "pause",
	}).Body, &dec); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MutateRequest(ctx, RequestTarget{
		Action: "answer", Actor: domain.RequestOwner, RequestID: req.ID, DecisionID: dec.ID,
	}, uuid.NewV4().String(), RequestInput{Choice: "pause"}); err != nil {
		t.Fatal(err)
	}

	// Run coordinator turn to consume its wake and cleanly confirm pause.
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP coordinator confirm stop: %+v %v", claim, err)
	}
	setNow(time.Date(2026, 12, 30, 20, 11, 0, 0, time.UTC))
	if err := b.s.StartACPPrompt(ctx, claim, "sess-final-88", "codex"); err != nil {
		t.Fatal(err)
	}
	b.mutate(req.ID, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "Paused without continuing as instructed."})
	setNow(time.Date(2026, 12, 30, 20, 12, 0, 0, time.UTC))
	if err := b.s.FinishACP(ctx, claim, ""); err != nil {
		t.Fatal(err)
	}
	// Verify exact steady-state live counts: running=queued=blocked=waiting=0.
	rep, err := b.s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: req.ID, Period: MetricsPeriod{AsOf: time.Date(2026, 12, 30, 20, 15, 0, 0, time.UTC)}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Live.Counts.RunningAssignments != 0 || rep.Live.Counts.QueuedAssignments != 0 ||
		rep.Live.Counts.BlockedAssignments != 0 || rep.Live.Counts.WaitingForOwnerDecisions != 0 {
		t.Fatalf("expected steady-state running/queued/blocked/waiting=0, got %+v", rep.Live.Counts)
	}
	return req, card, r1, r2, staleBlockID
}

func assertFinal88CloseExternalGuards(t *testing.T, b *reviewStoreBoard, reqID, r1ID, r2ID, staleBlockID, shaDesc string, policy *ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	expectErr := func(label string, in CloseExternalRequestInput, pol *ReviewPolicy, wantCode string) {
		t.Helper()
		_, err := b.s.CloseExternalRequestWithPolicy(ctx, reqID, uuid.NewV4().String(), in, pol)
		assertStoreErrCode(t, err, wantCode)
	}

	expectErr("both block and review", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, BlockEventID: staleBlockID, ExpectedReviewID: r2ID}, policy, "invalid_request")
	expectErr("neither block nor review", CloseExternalRequestInput{Reason: "x", Revision: shaDesc}, policy, "invalid_request")
	expectErr("stale block_event_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, BlockEventID: staleBlockID}, policy, "conflict")
	expectErr("stale expected_review_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r1ID}, policy, "conflict")
	expectErr("mismatched revision", CloseExternalRequestInput{Reason: "x", Revision: strings.Repeat("9", 40), ExpectedReviewID: r2ID}, policy, "conflict")
	expectErr("not exhausted under larger policy", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r2ID}, &ReviewPolicy{MaxRounds: 5}, "conflict")

	// Active blocked assignment must force block_event_id instead of expected_review_id.
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	expectErr("blocked assignment rejects expected_review_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r2ID}, policy, "conflict")
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}

	// Pending scheduled ACP wake rejects expected_review_id.
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET wake=consumed+1 WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	expectErr("pending wake rejects expected_review_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r2ID}, policy, "conflict")
	if _, err := b.s.db.ExecContext(ctx, "UPDATE acp_assignments SET wake=consumed WHERE request_id=? AND participant=?", reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}

	// Open unanswered owner decision rejects expected_review_id.
	openDecID := uuid.NewV4().String()
	openDecRec, _ := json.Marshal(domain.RequestDecision{ID: openDecID, RequestID: reqID, Question: "still open?"})
	if _, err := b.s.db.ExecContext(ctx, "INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)", openDecID, reqID, string(openDecRec)); err != nil {
		t.Fatal(err)
	}
	expectErr("open owner decision rejects expected_review_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r2ID}, policy, "conflict")
	if _, err := b.s.db.ExecContext(ctx, "DELETE FROM request_decisions WHERE id=?", openDecID); err != nil {
		t.Fatal(err)
	}

	// Latest review already passed rejects expected_review_id even when budget is exhausted.
	if _, err := b.s.db.ExecContext(ctx, "UPDATE request_reviews SET state='passed', record=json_set(record,'$.state','passed') WHERE id=?", r2ID); err != nil {
		t.Fatal(err)
	}
	expectErr("passed latest review rejects expected_review_id", CloseExternalRequestInput{Reason: "x", Revision: shaDesc, ExpectedReviewID: r2ID}, policy, "conflict")
	if _, err := b.s.db.ExecContext(ctx, "UPDATE request_reviews SET state='failed', record=json_set(record,'$.state','failed') WHERE id=?", r2ID); err != nil {
		t.Fatal(err)
	}
}

func assertFinal88CloseExternalCommitAndFlowConfirm(
	t *testing.T,
	b *reviewStoreBoard,
	req domain.Request,
	card domain.RequestCard,
	r2ID, shaDesc string,
	policy *ReviewPolicy,
	setNow func(time.Time),
) {
	t.Helper()
	ctx := t.Context()
	setNow(time.Date(2026, 12, 30, 20, 20, 0, 0, time.UTC))
	closeKey := uuid.NewV4().String()
	closeIn := CloseExternalRequestInput{
		Reason:           "Owner paused at 2/2 review limit and accepted initiator descendant commit",
		Revision:         shaDesc,
		ExpectedReviewID: r2ID,
	}
	res1, err := b.s.CloseExternalRequestWithPolicy(ctx, req.ID, closeKey, closeIn, policy)
	if err != nil {
		t.Fatalf("CloseExternalRequestWithPolicy: %v", err)
	}
	var closure domain.ExternalRequestClosure
	if err := json.Unmarshal(res1.Body, &closure); err != nil {
		t.Fatal(err)
	}
	if closure.ReviewID != r2ID || closure.BlockEventID != "" || closure.Revision != shaDesc ||
		closure.FlowUnitID == "" || closure.FlowOutcomeAtClose != "open" || closure.FlowCancelled {
		t.Fatalf("unexpected Final-88 closure receipt: %+v", closure)
	}
	// Exact idempotent replay (including reason whitespace trim) returns identical bytes; conflicting payload -> 409.
	replayIn := closeIn
	replayIn.Reason = "  " + closeIn.Reason + "\n"
	res2, err := b.s.CloseExternalRequestWithPolicy(ctx, req.ID, closeKey, replayIn, policy)
	if err != nil || !bytes.Equal(res1.Body, res2.Body) {
		t.Fatalf("expected byte-exact replay, err=%v", err)
	}
	badIn := closeIn
	badIn.Reason = "altered reason"
	if _, err := b.s.CloseExternalRequestWithPolicy(ctx, req.ID, closeKey, badIn, policy); err == nil {
		t.Fatal("expected 409 on conflicting close-external replay")
	}

	// Verify closed_external state (never done), null result, preserved cards/reviews/external_completion.
	assertFinal88PostCloseAndFlowConfirm(t, b, req, card, closure.FlowUnitID, r2ID, shaDesc, policy, setNow)
}

func assertFinal88PostCloseAndFlowConfirm(
	t *testing.T,
	b *reviewStoreBoard,
	req domain.Request,
	card domain.RequestCard,
	flowUnitID, r2ID, shaDesc string,
	policy *ReviewPolicy,
	setNow func(time.Time),
) {
	t.Helper()
	ctx := t.Context()
	showVal, err := b.s.ReadRequest(ctx, RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: req.ID}, RequestQuery{ReviewPolicy: policy})
	if err != nil {
		t.Fatal(err)
	}
	shown := showVal.(domain.Request)
	if shown.State != domain.RequestClosedExternal || shown.Result != nil || !shown.ReviewRequired ||
		shown.ExternalClosure == nil || shown.ExternalClosure.ReviewID != r2ID {
		t.Fatalf("unexpected shown request after Final-88 close-external: %+v", shown)
	}
	cardVal, err := b.s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if gotCard := cardVal.(domain.RequestCard); gotCard.State == "done" || gotCard.Revision != card.Revision {
		t.Fatalf("close-external must not mark card done or alter original revision: %+v", gotCard)
	}

	// Flow confirm on descendant revision now succeeds as owner_confirm_external!
	setNow(time.Date(2026, 12, 30, 20, 25, 0, 0, time.UTC))
	confirmRes, err := b.s.ConfirmFlowDelivery(ctx, flowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID:   req.ID,
		Revision:    shaDesc,
		DeliveredAt: "2026-12-30T20:24:00Z",
	})
	if err != nil {
		t.Fatalf("ConfirmFlowDelivery after Final-88 close-external: %v", err)
	}
	var unit domain.FlowUnit
	if err := json.Unmarshal(confirmRes.Body, &unit); err != nil {
		t.Fatal(err)
	}
	if unit.Outcome != domain.FlowOutcomeDelivered || unit.DeliverySource != domain.FlowDeliverySourceOwnerConfirmExternal {
		t.Fatalf("expected delivered/owner_confirm_external, got %+v", unit)
	}
}

// TestReviewContinueLoweredLimitSupersededOpsAndOwnerUnblockMetrics covers
// Round-1 revmux findings:
//   - consumed > effectiveMax (lowered base max_rounds) fails closed without spending a grant,
//   - superseded charged candidate_review errors stay in candidate_review_error_rounds,
//   - active coordinator review block with rounds remaining omits request_review from budget,
//   - review-continue releasing a review block increments operations.interventions.owner_unblocks.
func TestReviewContinueLoweredLimitSupersededOpsAndOwnerUnblockMetrics(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	reqID, card := b.createStartedWithAcceptedCard(sha1)
	exit1, exit2 := 1, 2

	// Superseded charged candidate_review synthesis failure must stay counted as candidate_review_error_rounds,
	// whereas a normal failed verdict (review_failed) must not.
	if _, err := b.s.db.ExecContext(ctx, `INSERT INTO request_tech_ops(
 id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at
) VALUES
 (?,?,?,3,?,'candidate_review',1,'hybrid','v1','','superseded',1,'synth err','[]','review_synthesis_failed','','','2026-12-30T10:00:00Z','2026-12-30T10:00:01Z','2026-12-30T10:02:00Z','2026-12-30T10:03:00Z'),
 (?,?,?,3,?,'candidate_review',2,'hybrid','v1','','failed',1,'code findings','[]','review_failed','','','2026-12-30T10:03:00Z','2026-12-30T10:03:01Z','2026-12-30T10:04:00Z','2026-12-30T10:04:00Z')`,
		uuid.NewV4().String(), reqID, card.ID, sha1, uuid.NewV4().String(), reqID, card.ID, sha1); err != nil {
		t.Fatal(err)
	}

	// Round 1 technical error under policy max=5 -> coordinator is review-blocked with 2 rounds remaining;
	// budget must NOT advertise request_review while blocked.
	policy5 := &ReviewPolicy{MaxRounds: 5}
	_ = decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy5))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 5), ReviewFinish{State: domain.RequestReviewError, ExitCode: &exit2, StopReason: "synth err"}, 5)

	midBudget := readBudgetForActor(t, b.s, reqID, domain.Coordinator, policy5)
	if midBudget.CandidateReviewRounds != 2 || midBudget.CandidateReviewErrorRounds != 1 ||
		slices.Contains(midBudget.AvailableActions, "request_review") ||
		!strings.Contains(midBudget.UnavailableReasons["request_review"], "blocked") {
		t.Fatalf("unexpected mid-budget under coordinator review block: %+v", midBudget)
	}

	// Lower base max_rounds to 2 while consumed is already 3 (2 cand + 1 req) -> review-continue MUST fail closed!
	policy2 := &ReviewPolicy{MaxRounds: 2}
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "lift block"})
	card = b.reworkAndAccept(reqID, card, sha2, "fix")
	overBudget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy2)
	if slices.Contains(overBudget.AvailableActions, "owner_review_continue_on_new_revision") ||
		!strings.Contains(overBudget.UnavailableReasons["review_continue"], "exceed effective limit") {
		t.Fatalf("expected over-limit budget refusal, got %+v", overBudget)
	}
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "v2", Reason: "must not waste grant",
	}, policy2, "conflict")

	// Under policy max=4, round 2 fails at 4/4 (review-blocked); releasing via review-continue increments owner_unblocks!
	policy4 := &ReviewPolicy{MaxRounds: 4}
	r2 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha2, Verification: "v2"}, policy4))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 4), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 4)
	blockEvID := latestReviewBlockEventID(t, b.s, reqID)
	_ = b.reworkAndAccept(reqID, card, sha3, "fix final")

	beforeRep, err := b.s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	_ = decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha3, Verification: "v3", Reason: "grant +1 releasing active block",
		ExpectedBlockEventID: blockEvID, ExpectedReviewID: r2.ID,
	}, policy4))
	afterRep, err := b.s.RequestMetrics(ctx, RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(2 * time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	if afterRep.Operations.Interventions.OwnerUnblocks != beforeRep.Operations.Interventions.OwnerUnblocks+1 {
		t.Fatalf("expected review-continue block release to increment owner_unblocks: before=%d after=%d",
			beforeRep.Operations.Interventions.OwnerUnblocks, afterRep.Operations.Interventions.OwnerUnblocks)
	}
}

// TestDirectModeReviewLimitBlockOnAcceptedFixAllowsContinuation reproduces
// bugs+impl-3: a direct-mode request fails round 1 under max_rounds=2, reworks
// onto an accepted fix sha2, then policy lowers max_rounds to 1. DirectBlockReviewLimit
// records a review-source block so review-budget advertises continuation and
// review-continue releases it via expected_block_event_id.
func TestDirectModeReviewLimitBlockOnAcceptedFixAllowsContinuation(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	res := b.mutate("", domain.RequestOwner, "", "create", RequestInput{
		ProjectID: b.projectID, Goal: "direct limit lowered during rework", ExecutionMode: domain.ExecutionModeDirect,
	})
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID: req.ID, ProjectRoot: "/test-review", RepoCommonDir: "/test-review/.git",
		BaseRevision: b.baseSHA, Branch: RequestWorkspaceBranchPrefix + req.ID, WorktreePath: "/tmp/wt-" + req.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: "/test-review/.git/worktrees/" + req.ID, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	card, _, err := b.s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version})
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: sha1})
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, sha1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 1: ok=%v err=%v", ok, err)
	}
	card.Version += 3
	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: sha1}}, ReviewPolicy{MaxRounds: 2}, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	exit1 := 1
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 2), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 2)
	if ok, err := b.s.DirectReworkCard(ctx, req.ID, card.ID, card.Version, "fix finding"); err != nil || !ok {
		t.Fatalf("DirectReworkCard: ok=%v err=%v", ok, err)
	}
	card.Version++
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2})
	card.Version++
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, sha2, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 2: ok=%v err=%v", ok, err)
	}
	card.Version++

	// Policy lowered to 1 -> DirectBlockReviewLimit records a review block against r1!
	if err := b.s.DirectBlockReviewLimit(ctx, req.ID, card.ID, card.Version, sha2, 1, "direct-mode shared review round limit (1) reached before final review"); err != nil {
		t.Fatalf("DirectBlockReviewLimit: %v", err)
	}
	blockEvID := latestReviewBlockEventID(t, b.s, req.ID)
	policy1 := &ReviewPolicy{MaxRounds: 1}
	budget := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if budget.CurrentReviewBlockEventID != blockEvID || !slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("expected direct review-limit block eligible for continuation, got %+v", budget)
	}
	cont := decodeReviewContinueResult(t, b.mutateWithPolicy(req.ID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "direct fix verified", Reason: "grant +1 after lowered limit",
		ExpectedBlockEventID: blockEvID, ExpectedReviewID: r1.ID,
	}, policy1))
	if cont.Review.Round != 2 || cont.Budget.EffectiveMaxRounds != 2 {
		t.Fatalf("unexpected direct continuation result: %+v", cont)
	}
}

// TestDirectModeReviewLimitAfterPassedReviewAndThirdGrantPassClose covers
// Round-2 revmux findings:
//  1. Direct-mode max_rounds=1 where round 1 PASSED on sha1, then rework lands
//     on accepted sha2: DirectBlockReviewLimit emits an acp/review_round_limit_reached
//     block recognized by review-budget & review-continue (while unrelated plain
//     acp blocks remain rejected and switch-executor cannot bypass review limit).
//  2. When the 3rd owner-granted round PASSES (OwnerGrantsRemaining == 0),
//     review-budget still advertises "close" while reporting grant cap for review_continue.
func TestDirectModeReviewLimitAfterPassedReviewAndThirdGrantPassClose(t *testing.T) {
	t.Run("direct_limit_after_passed_review", func(t *testing.T) {
		assertDirectLimitAfterPassedReviewCase(t)
	})
	t.Run("direct_limit_after_passed_review_same_sha_new_version", func(t *testing.T) {
		assertDirectLimitAfterPassedReviewSameSHANewVersionCase(t)
	})
	t.Run("third_grant_passed_still_advertises_close", func(t *testing.T) {
		assertThirdGrantPassedStillAdvertisesClose(t)
	})
}

func assertDirectLimitAfterPassedReviewSameSHANewVersionCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	shaA := strings.Repeat("a", 40)
	req, card := setupDirectAcceptedCardForContinueTest(t, b, "direct passed same sha new card version", shaA)
	policy1 := &ReviewPolicy{MaxRounds: 1}
	zero := 0

	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, shaA, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: shaA}}, *policy1, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 1)

	// Acceptance rework -> developer resubmits same shaA -> accepted at new card version -> DirectBlockReviewLimit!
	if ok, err := b.s.DirectReworkCard(ctx, req.ID, card.ID, card.Version, "acceptance check rework"); err != nil || !ok {
		t.Fatalf("DirectReworkCard: ok=%v err=%v", ok, err)
	}
	card.Version++
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: shaA})
	card.Version++
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, shaA, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 2: ok=%v err=%v", ok, err)
	}
	card.Version++
	if err := b.s.DirectBlockReviewLimit(ctx, req.ID, card.ID, card.Version, shaA, 1, "direct review limit (1) reached for new card snapshot"); err != nil {
		t.Fatalf("DirectBlockReviewLimit: %v", err)
	}
	blkEvID := latestReviewBlockEventID(t, b.s, req.ID)
	budget := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if !slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") || budget.CurrentReviewBlockEventID != blkEvID {
		t.Fatalf("expected owner_review_continue_on_new_revision when card version changed past passed review: %+v", budget)
	}
	cont := decodeReviewContinueResult(t, b.mutateWithPolicy(req.ID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: shaA, Verification: "new snapshot verified", Reason: "grant +1 for new card version after acceptance rework",
		ExpectedBlockEventID: blkEvID, ExpectedReviewID: r1.ID,
	}, policy1))
	if cont.Review.Round != 2 || cont.Budget.EffectiveMaxRounds != 2 {
		t.Fatalf("unexpected continuation result for new card version: %+v", cont)
	}
}

func setupDirectAcceptedCardForContinueTest(t *testing.T, b *reviewStoreBoard, goal, sha1 string) (domain.Request, domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	res := b.mutate("", domain.RequestOwner, "", "create", RequestInput{
		ProjectID: b.projectID, Goal: goal, ExecutionMode: domain.ExecutionModeDirect,
	})
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID: req.ID, ProjectRoot: "/test-review", RepoCommonDir: "/test-review/.git",
		BaseRevision: b.baseSHA, Branch: RequestWorkspaceBranchPrefix + req.ID, WorktreePath: "/tmp/wt-" + req.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: "/test-review/.git/worktrees/" + req.ID, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	card, _, err := b.s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version})
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: sha1})
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, sha1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 1: ok=%v err=%v", ok, err)
	}
	card.Version += 3
	return req, card
}

func assertDirectLimitAfterPassedReviewCase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	sha1, sha2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	req, card := setupDirectAcceptedCardForContinueTest(t, b, "direct limit after passed review", sha1)

	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: sha1}}, ReviewPolicy{MaxRounds: 1}, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	zero := 0
	policy1 := &ReviewPolicy{MaxRounds: 1}
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 1)
	// Direct mode passed at sha1: must not advertise close (403 in direct) or review-continue on unchanged passed sha1.
	bPassed := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if slices.Contains(bPassed.AvailableActions, "close") || slices.Contains(bPassed.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("direct-mode passed budget at sha1 must not advertise close or review-continue: %+v", bPassed)
	}
	if ok, err := b.s.DirectReworkCard(ctx, req.ID, card.ID, card.Version, "acceptance check rework"); err != nil || !ok {
		t.Fatalf("DirectReworkCard: ok=%v err=%v", ok, err)
	}
	card.Version++
	// While card is awaiting resubmit after post-pass rework, neither close nor review-continue may be advertised.
	bRework := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if slices.Contains(bRework.AvailableActions, "close") || slices.Contains(bRework.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("direct-mode post-pass rework budget must not advertise close or review-continue: %+v", bRework)
	}
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2})
	card.Version++
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, sha2, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 2: ok=%v err=%v", ok, err)
	}
	card.Version++

	if err := b.s.DirectBlockReviewLimit(ctx, req.ID, card.ID, card.Version, sha2, 1, "direct-mode shared review round limit (1) reached before final review"); err != nil {
		t.Fatalf("DirectBlockReviewLimit: %v", err)
	}
	assertDirectPassedReviewLimitEventAndContinue(t, b, req.ID, card.ID, r1.ID, sha2)
}

func assertDirectPassedReviewLimitEventAndContinue(t *testing.T, b *reviewStoreBoard, reqID, cardID, r1ID, sha2 string) {
	t.Helper()
	ctx := t.Context()
	page, err := b.s.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil || len(page.Events) == 0 {
		t.Fatalf("RequestEvents: %+v %v", page, err)
	}
	blkEv := page.Events[len(page.Events)-1]
	if blkEv.Kind != domain.RequestEventWorkBlocked || blkEv.BlockSource != domain.RequestBlockSourceACP || blkEv.ReasonCode != domain.RequestBlockReasonReviewRoundLimit {
		t.Fatalf("expected acp/review_round_limit_reached event, got %+v", blkEv)
	}
	if _, err := b.s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Profile: "dev-2", Version: strings.Repeat("2", 64), CardID: cardID, ExpectedBlockEventID: blkEv.EventID,
	}, func() (SwitchExecutorResolvedProfile, error) {
		return SwitchExecutorResolvedProfile{Name: "dev-2", Version: strings.Repeat("2", 64)}, nil
	}); err == nil {
		t.Fatal("switch-executor must reject review_round_limit_reached block")
	}

	policy1 := &ReviewPolicy{MaxRounds: 1}
	budget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy1)
	if budget.CurrentReviewBlockEventID != blkEv.EventID ||
		!slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") ||
		slices.Contains(budget.AvailableActions, "close") {
		t.Fatalf("expected review-limit block eligible for continuation (and no close), got %+v", budget)
	}
	b.mutateExpectErrWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "v2", Reason: "missing block id", ExpectedReviewID: r1ID,
	}, policy1, "conflict")
	cont := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "v2", Reason: "grant +1 after acceptance rework",
		ExpectedBlockEventID: blkEv.EventID, ExpectedReviewID: r1ID,
	}, policy1))
	if cont.Review.Round != 2 || cont.Budget.EffectiveMaxRounds != 2 {
		t.Fatalf("unexpected continuation result: %+v", cont)
	}
}

func assertThirdGrantPassedStillAdvertisesClose(t *testing.T) {
	t.Helper()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	policy := &ReviewPolicy{MaxRounds: 1}
	sha1, sha2, sha3, sha4 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40), strings.Repeat("4", 40)
	reqID, card := b.createStartedWithAcceptedCard(sha1)
	exit1, zero := 1, 0

	// Base round 1 fails.
	r1 := decodeReview(t, b.mutateWithPolicy(reqID, domain.Coordinator, "request-review", RequestInput{Revision: sha1, Verification: "v1"}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 1)

	// Grants 1 and 2 fail.
	lastRevID := r1.ID
	for i, sha := range []string{sha2, sha3} {
		blkID := latestReviewBlockEventID(t, b.s, reqID)
		card = b.reworkAndAccept(reqID, card, sha, fmt.Sprintf("fix %d", i+1))
		cont := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
			Revision: sha, Verification: "v", Reason: "grant", ExpectedBlockEventID: blkID, ExpectedReviewID: lastRevID,
		}, policy))
		mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 1)
		lastRevID = cont.Review.ID
	}

	// Grant 3 (final allowed grant) PASSES!
	blk3 := latestReviewBlockEventID(t, b.s, reqID)
	card = b.reworkAndAccept(reqID, card, sha4, "final fix")
	_ = decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha4, Verification: "v4", Reason: "grant 3", ExpectedBlockEventID: blk3, ExpectedReviewID: lastRevID,
	}, policy))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 1)

	// Budget is at grant cap (0 grants remaining) AND latest review PASSED -> "close" MUST be advertised!
	budget := readBudgetForActor(t, b.s, reqID, domain.Coordinator, policy)
	if budget.OwnerGrantsRemaining != 0 || !slices.Contains(budget.AvailableActions, "close") ||
		!strings.Contains(budget.UnavailableReasons["review_continue"], "grant cap") {
		t.Fatalf("expected close advertised after 3rd granted round passed, got %+v", budget)
	}
	// If coordinator reworks a card AFTER the passed review, "close" must NO LONGER be advertised
	// (neither while awaiting rework nor after accepting an unreviewed revision)!
	sha5 := strings.Repeat("5", 40)
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "post-pass fix"})
	bAfterRework := readBudgetForActor(t, b.s, reqID, domain.Coordinator, policy)
	if slices.Contains(bAfterRework.AvailableActions, "close") {
		t.Fatalf("close must not be advertised after post-pass card rework: %+v", bAfterRework)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version + 1, Revision: sha5})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version + 2, Reason: "accepted sha5"})
	bAfterSha5 := readBudgetForActor(t, b.s, reqID, domain.Coordinator, policy)
	if slices.Contains(bAfterSha5.AvailableActions, "close") {
		t.Fatalf("close must not be advertised when accepted cards moved past passed review: %+v", bAfterSha5)
	}
}

// TestDirectModeExhaustedFailedReviewOwnerReworkAndContinuation covers
// Round-3 revmux finding adversarial-1:
//   - Direct mode with max_rounds=1: round 1 FAILS on accepted sha1 -> card stays
//     accepted at failed sha1 and blocked with work_blocked(review, r1).
//   - review-budget advertises owner_rework_card_before_review_continue (not
//     owner_review_continue_on_new_revision yet!).
//   - Owner cannot self-accept (403) or rework without exhaustion (409), but CAN
//     run owner rework (move --review-action rework) -> releases block, wakes
//     developer, preserves consumed budget 1/1.
//   - While awaiting resubmit, budget does not advertise review_continue.
//   - Developer resubmits sha2 -> DirectAcceptCard -> DirectBlockReviewLimit ->
//     budget now advertises owner_review_continue_on_new_revision -> owner calls
//     review-continue on sha2 -> round 2 passes!
func TestDirectModeExhaustedFailedReviewOwnerReworkAndContinuation(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	sha1, sha2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	req, card := setupDirectAcceptedCardForContinueTest(t, b, "direct exhausted failed review recovery", sha1)
	policy1 := &ReviewPolicy{MaxRounds: 1}

	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: sha1}}, *policy1, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	// Bind a notification receiver before round 1 fails so we verify the post-rework
	// DirectBlockReviewLimit emits a fresh acp:<eventID> notification rather than
	// colliding with the earlier review:<r1> delivery key.
	mustPutBinding(t, b.s, req.ID, uuid.NewV4().String(), nil)
	exit1 := 1
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 2, Sources: cleanSources()}, 1)
	if err := b.s.DirectBlockRequest(ctx, req.ID, card.ID, card.Version, sha1, domain.RequestBlockSourceReview, "direct review limit (1) reached"); err != nil {
		t.Fatalf("DirectBlockRequest: %v", err)
	}
	// Confirm delivery of the initial review:<r1> block notification (so dedup would suppress a reused key!).
	notifs1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req.ID, Limit: 20})
	if len(notifs1.Notifications) != 1 || notifs1.Notifications[0].SourceID != "review:"+r1.ID {
		t.Fatalf("expected 1 review:<r1> notification, got %+v", notifs1.Notifications)
	}
	claimed1 := mustClaimNotif(t, b.s, notifs1.Notifications[0], "rx-direct")
	queued1 := mustRecordAttempt(t, b.s, notifs1.Notifications[0].ID, claimed1.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustConfirmNotif(t, b.s, notifs1.Notifications[0].ID, queued1.Notification.Version)

	// Step 1: card accepted at failed sha1 -> budget advertises owner_rework_card_before_review_continue.
	b1 := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if !slices.Contains(b1.AvailableActions, "owner_rework_card_before_review_continue") ||
		slices.Contains(b1.AvailableActions, "owner_review_continue_on_new_revision") {
		t.Fatalf("expected owner_rework_card_before_review_continue while card at failed sha1: %+v", b1)
	}
	// Owner non-rework move in direct mode remains forbidden (403); rework under non-exhausted policy (max=2) conflicts (409).
	if _, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "no self accept",
	}, &RequestCommitGuard{ReviewPolicy: policy1}); err == nil {
		t.Fatal("owner accept in direct mode must be forbidden")
	}
	if _, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "not exhausted",
	}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 2}}); err == nil {
		t.Fatal("owner rework when budget not exhausted must fail with conflict")
	}

	// Step 2: owner rework moves card to rework_requested, releases block, wakes developer, preserves 1/1 budget.
	reworkRes, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix the 2 revmux findings",
	}, &RequestCommitGuard{ReviewPolicy: policy1})
	if err != nil {
		t.Fatalf("direct owner rework failed: %v", err)
	}
	if err := json.Unmarshal(reworkRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if card.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected rework_requested, got %+v", card)
	}
	bWait := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if bWait.ConsumedRounds != 1 || slices.Contains(bWait.AvailableActions, "owner_review_continue_on_new_revision") ||
		!strings.Contains(bWait.UnavailableReasons["review_continue"], "waiting for direct-mode card") {
		t.Fatalf("unexpected budget while awaiting direct developer resubmit: %+v", bWait)
	}

	// Step 3: developer claims wake, resubmits sha2 -> accepted -> DirectBlockReviewLimit -> review-continue passes!
	assertDirectReworkResubmitAndContinuePass(t, b, req.ID, card, r1.ID, sha2, policy1)
}

func assertDirectReworkResubmitAndContinuePass(t *testing.T, b *reviewStoreBoard, reqID string, card domain.RequestCard, r1ID, sha2 string, policy1 *ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	zero := 0
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.Participant != card.ID {
		t.Fatalf("expected developer woken after direct owner rework, got claim=%+v err=%v", claim, err)
	}
	if err := b.s.StartACPPrompt(ctx, claim, "sess-direct-rework", "dev"); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2})
	card.Version++
	if err := b.s.FinishACP(ctx, claim, ""); err != nil {
		t.Fatal(err)
	}
	if ok, err := b.s.DirectAcceptCard(ctx, reqID, card.ID, card.Version, sha2, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard sha2: ok=%v err=%v", ok, err)
	}
	card.Version++
	if err := b.s.DirectBlockReviewLimit(ctx, reqID, card.ID, card.Version, sha2, 1, "direct review limit (1) reached before final review"); err != nil {
		t.Fatalf("DirectBlockReviewLimit sha2: %v", err)
	}
	blkEv2 := latestReviewBlockEventID(t, b.s, reqID)
	// Post-rework DirectBlockReviewLimit must materialize a fresh pending acp:<blkEv2> notification
	// (never suppressed by the already-confirmed review:<r1> notification).
	freshNotif := mustFindPendingACPBlockNotif(t, b.s, reqID, blkEv2)
	bReady := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy1)
	if !slices.Contains(bReady.AvailableActions, "owner_review_continue_on_new_revision") ||
		slices.Contains(bReady.AvailableActions, "close") ||
		bReady.CurrentReviewBlockEventID != blkEv2 {
		t.Fatalf("expected owner_review_continue_on_new_revision (and no close) on accepted sha2: %+v", bReady)
	}
	cont := decodeReviewContinueResult(t, b.mutateWithPolicy(reqID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "direct fix sha2 verified", Reason: "grant +1 after owner-authorized rework",
		ExpectedBlockEventID: blkEv2, ExpectedReviewID: r1ID,
	}, policy1))
	// review-continue must supersede the pending acp:<blkEv2> notification too.
	nDetail, err := b.s.GetNotification(ctx, freshNotif.ID)
	if err != nil || nDetail.Notification.State != domain.NotificationStateSuperseded {
		t.Fatalf("expected acp:<blkEv2> notification superseded after review-continue, got %+v err=%v", nDetail.Notification, err)
	}
	passed := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 1)
	if cont.Review.Round != 2 || passed.State != domain.RequestReviewPassed {
		t.Fatalf("unexpected direct continuation outcome: cont=%+v passed=%+v", cont, passed)
	}
}

func mustFindPendingACPBlockNotif(t *testing.T, s *Store, reqID, blockEvID string) domain.RequestNotification {
	t.Helper()
	page := mustListNotifs(t, s, NotificationQuery{RequestID: reqID, Limit: 20})
	for _, n := range page.Notifications {
		if n.SourceID == "acp:"+blockEvID {
			if n.State != domain.NotificationStatePending || n.EventID != blockEvID {
				t.Fatalf("expected pending acp:%s notification, got %+v", blockEvID, n)
			}
			return n
		}
	}
	t.Fatalf("expected fresh pending acp:%s notification after post-rework limit block, got %+v", blockEvID, page.Notifications)
	return domain.RequestNotification{}
}

// TestDirectPlanReapprovalClearsReviewLimitBlock verifies Round-11 finding
// adversarial-1: approving a replacement plan clears a direct-mode
// acp/review_round_limit_reached block (releasing the assignment and
// superseding signals) so the developer can be dispatched on rework while
// preserving consumed review rounds.
func TestDirectPlanReapprovalClearsReviewLimitBlock(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqRes := b.mutate("", domain.RequestOwner, "", "create", RequestInput{
		ProjectID: b.projectID, Goal: "direct plan reapproval clears review limit block",
		ExecutionMode: domain.ExecutionModeDirect, RequirePlanApproval: true,
	})
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	_, prop1 := mustClaimAndCompleteResearch(t, b.s, b.projectID, b.baseSHA, "Plan v1")
	if _, err := b.s.DecideRequestPlan(ctx, req.ID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: prop1.Version, Decision: domain.PlanDecisionApprove, Note: "approve v1",
	}); err != nil {
		t.Fatalf("approve plan v1: %v", err)
	}
	if _, _, err := b.s.PinRequestWorkspace(ctx, RequestWorkspace{
		RequestID: req.ID, ProjectRoot: "/test-review", RepoCommonDir: "/test-review/.git",
		BaseRevision: b.baseSHA, Branch: RequestWorkspaceBranchPrefix + req.ID, WorktreePath: "/tmp/wt-" + req.ID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MarkRequestWorkspaceReady(ctx, req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: "/test-review/.git/worktrees/" + req.ID, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	card, _, err := b.s.StartDirectRequest(ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	sha1, sha2 := strings.Repeat("a", 40), strings.Repeat("b", 40)
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version})
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: card.Version + 1, Revision: sha1})
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version+2, sha1, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 1: ok=%v err=%v", ok, err)
	}
	card.Version += 3
	policy1 := &ReviewPolicy{MaxRounds: 1}
	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: sha1}}, *policy1, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	exit1 := 1
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 1)
	if err := b.s.DirectBlockRequest(ctx, req.ID, card.ID, card.Version, sha1, domain.RequestBlockSourceReview, "limit reached"); err != nil {
		t.Fatal(err)
	}
	// Owner rework -> developer submits sha2 -> accepted -> DirectBlockReviewLimit emits acp/review_round_limit_reached.
	if _, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix",
	}, &RequestCommitGuard{ReviewPolicy: policy1}); err != nil {
		t.Fatal(err)
	}
	card.Version++
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2})
	card.Version++
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, sha2, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard 2: ok=%v err=%v", ok, err)
	}
	card.Version++
	if err := b.s.DirectBlockReviewLimit(ctx, req.ID, card.ID, card.Version, sha2, 1, "limit reached on sha2"); err != nil {
		t.Fatal(err)
	}
	assertDirectPlanReapprovalUnblocksDeveloper(t, b, req.ID, card.ID, policy1)
}

func assertDirectPlanReapprovalUnblocksDeveloper(t *testing.T, b *reviewStoreBoard, reqID, cardID string, policy1 *ReviewPolicy) {
	t.Helper()
	ctx := t.Context()
	blkEvID := latestReviewBlockEventID(t, b.s, reqID)
	if _, err := b.s.ReopenRequestPlanApproval(ctx, reqID, uuid.NewV4().String(), ReopenPlanApprovalInput{Note: "change approach"}); err != nil {
		t.Fatalf("ReopenRequestPlanApproval: %v", err)
	}
	_, prop2 := mustClaimAndCompleteResearch(t, b.s, b.projectID, b.baseSHA, "Plan v2")
	if _, err := b.s.DecideRequestPlan(ctx, reqID, uuid.NewV4().String(), PlanDecisionInput{
		ExpectedVersion: prop2.Version, Decision: domain.PlanDecisionApprove, Note: "approve v2",
	}); err != nil {
		t.Fatalf("approve plan v2: %v", err)
	}
	var resolvedBy, reason string
	if err := b.s.db.QueryRowContext(ctx, `SELECT resolved_by, reason FROM request_block_resolutions WHERE request_id=? AND block_event_id=?`, reqID, blkEvID).Scan(&resolvedBy, &reason); err != nil {
		t.Fatalf("expected request_block_resolutions row for cleared review-limit block %s: %v", blkEvID, err)
	}
	if resolvedBy != domain.RequestOwner || reason != "plan_reapproved" {
		t.Fatalf("unexpected block resolution row: resolved_by=%q reason=%q", resolvedBy, reason)
	}
	claim, err := b.s.ClaimACP(ctx, b.projectID)
	if err != nil || claim == nil || claim.Participant != cardID {
		t.Fatalf("expected developer dispatchable after replacement plan approval, got claim=%+v err=%v", claim, err)
	}
	budget := readBudgetForActor(t, b.s, reqID, domain.RequestOwner, policy1)
	if budget.ConsumedRounds != 1 || budget.CurrentReviewBlockEventID != "" {
		t.Fatalf("expected consumed=1 preserved and review-limit block cleared, got %+v", budget)
	}
}

// TestDirectUnresolvedCandidateReviewBlocksReviewContinue verifies Round-11
// finding adversarial-2: an unresolved terminal candidate_review tech-op on
// the current accepted direct card snapshot blocks review-continue even after
// an addressed owner message temporarily clears the assignment block.
func TestDirectUnresolvedCandidateReviewBlocksReviewContinue(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	sha1 := strings.Repeat("a", 40)
	req, card := setupDirectAcceptedCardForContinueTest(t, b, "direct unresolved candidate_review blocks continue", sha1)
	policy1 := &ReviewPolicy{MaxRounds: 1}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := b.s.db.ExecContext(ctx, `INSERT INTO request_tech_ops(
 id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,claim,status,budget_consumed,summary,findings_json,error_code,block_event_id,blocked_participant,created_at,started_at,finished_at,updated_at
) VALUES(?,?,?,?,?,'candidate_review',1,'hybrid','v1','','unavailable',1,'candidate_review failed','[]','review_error','','',?,?,?,?)`,
		uuid.NewV4().String(), req.ID, card.ID, card.Version, sha1, now, now, now, now); err != nil {
		t.Fatal(err)
	}

	budget := readBudgetForActor(t, b.s, req.ID, domain.RequestOwner, policy1)
	if slices.Contains(budget.AvailableActions, "owner_review_continue_on_new_revision") ||
		!strings.Contains(budget.UnavailableReasons["review_continue"], "unresolved technical operation") {
		t.Fatalf("unresolved candidate_review must suppress review_continue in budget: %+v", budget)
	}
	b.mutateExpectErrWithPolicy(req.ID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha1, Verification: "v1", Reason: "must reject while tech-op unresolved",
	}, policy1, "conflict")
	// Direct owner retry via request-review must also reject while a terminal tech-op is unresolved.
	b.mutateExpectErrWithPolicy(req.ID, domain.RequestOwner, "request-review", RequestInput{
		Revision: sha1, Verification: "v1", RetryOf: uuid.NewV4().String(),
	}, &ReviewPolicy{MaxRounds: 3}, "conflict")
}

// TestCandidateReviewUsesGrantInclusiveEffectiveLimit verifies Round-12 finding
// adversarial-3: after an owner review continuation grant (+1) and raising base
// max_rounds to 3 (effective limit 4), candidate_review admission, claim, and
// auto-rework all compare usage against the grant-inclusive effective limit 4
// rather than base limit 3.
func TestCandidateReviewUsesGrantInclusiveEffectiveLimit(t *testing.T) {
	ctx := t.Context()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	sha1, sha2, sha3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	req, card := setupDirectAcceptedCardForContinueTest(t, b, "candidate_review uses grant-inclusive limit", sha1)
	policy1 := &ReviewPolicy{MaxRounds: 1}
	exit1 := 1

	// Round 1 fails at max_rounds=1, owner reworks -> sha2 accepted -> owner grants round 2 (+1) which also fails.
	if _, ok, err := b.s.DirectStartFinalReview(ctx, req.ID, sha1, []domain.VerifiedCard{{CardID: card.ID, Version: card.Version, Revision: sha1}}, *policy1, nil); err != nil || !ok {
		t.Fatalf("DirectStartFinalReview: ok=%v err=%v", ok, err)
	}
	r1 := mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 1), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 1)
	if err := b.s.DirectBlockRequest(ctx, req.ID, card.ID, card.Version, sha1, domain.RequestBlockSourceReview, "limit 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.MutateRequestVerified(ctx, RequestTarget{Action: "move", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix 1",
	}, &RequestCommitGuard{ReviewPolicy: policy1}); err != nil {
		t.Fatal(err)
	}
	card.Version++
	b.mutate(req.ID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha2})
	card.Version++
	if ok, err := b.s.DirectAcceptCard(ctx, req.ID, card.ID, card.Version, sha2, nil); err != nil || !ok {
		t.Fatalf("DirectAcceptCard sha2: ok=%v err=%v", ok, err)
	}
	card.Version++
	if err := b.s.DirectBlockReviewLimit(ctx, req.ID, card.ID, card.Version, sha2, 1, "limit 1 before r2"); err != nil {
		t.Fatal(err)
	}
	blkEv := latestReviewBlockEventID(t, b.s, req.ID)
	_ = decodeReviewContinueResult(t, b.mutateWithPolicy(req.ID, domain.RequestOwner, "review-continue", RequestInput{
		Revision: sha2, Verification: "v2", Reason: "grant +1", ExpectedBlockEventID: blkEv, ExpectedReviewID: r1.ID,
	}, policy1))
	mustFinishReview(t, b.s, mustClaimReview(t, b.s, b.projectID, 3), ReviewFinish{State: domain.RequestReviewFailed, ExitCode: &exit1, GatingCount: 1, Sources: cleanSources()}, 3)

	// Raise base max_rounds to 3 -> effective limit is 3 + 1 grant = 4.
	// Rework to sha3 (submitted, pending_review), run candidate_review (3rd round of 4):
	// claim gets EffectiveMaxReviewRounds=4, failure triggers auto-rework (3 < 4), and retry admission succeeds!
	assertCandidateReviewRespectsEffectiveLimitFour(t, b, req.ID, card, sha3)
}

func assertCandidateReviewRespectsEffectiveLimitFour(t *testing.T, b *reviewStoreBoard, reqID string, card domain.RequestCard, sha3 string) {
	t.Helper()
	ctx := t.Context()
	if ok, err := b.s.DirectReworkCard(ctx, reqID, card.ID, card.Version, "fix 2 under raised base 3"); err != nil || !ok {
		t.Fatalf("DirectReworkCard: ok=%v err=%v", ok, err)
	}
	card.Version++
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version, Revision: sha3})
	card.Version++

	techPolicy := TechOpPolicy{MaxReviewRounds: 3, MaxAutoReworkAttempts: 3}
	if _, err := b.s.CreateRequestTechOp(ctx, RequestTarget{Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), domain.CreateTechOpInput{
		CardID: card.ID, ExpectedVersion: card.Version, Revision: sha3, Kind: domain.TechOpKindCandidateReview,
	}, techPolicy); err != nil {
		t.Fatalf("CreateRequestTechOp(candidate_review) under effective limit 4: %v", err)
	}
	work, err := b.s.ClaimProjectWork(ctx, b.projectID, ProjectWorkClaimOptions{ReviewMaxRounds: 3})
	if err != nil || work == nil || work.TechOp == nil {
		t.Fatalf("ClaimProjectWork(candidate_review): %+v err=%v", work, err)
	}
	if work.TechOp.EffectiveMaxReviewRounds != 4 {
		t.Fatalf("expected EffectiveMaxReviewRounds=4, got %d", work.TechOp.EffectiveMaxReviewRounds)
	}
	fin, err := b.s.FinishTechOp(ctx, work.TechOp.Op.ID, work.TechOp.Op.Claim, TechOpFinish{
		Status: domain.TechOpStatusFailed, BudgetConsumed: true, Summary: "1 gating finding",
		Findings: []domain.TechOpFinding{{Severity: "major", Title: "fix me"}}, Policy: techPolicy,
	})
	if err != nil {
		t.Fatalf("FinishTechOp: %v", err)
	}
	if fin.Status != domain.TechOpStatusFailed {
		t.Fatalf("unexpected finish outcome: %+v", fin)
	}
	// Card must have been auto-reworked (3 used < 4 effective) rather than blocked at base 3!
	rawCard, err := b.s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: reqID, CardID: card.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	updatedCard := rawCard.(domain.RequestCard)
	if updatedCard.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("expected auto-rework under effective limit 4 (3/4 used), got card=%+v", updatedCard)
	}
}
