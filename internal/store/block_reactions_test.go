package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func testTokenVerifier(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func buildV16Database(t *testing.T, path string) Snapshot {
	t.Helper()
	before := buildV14Database(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), requestNotificationsSchema); err != nil {
		t.Fatal(err)
	}
	return before
}

func mustCreateBlockBinding(t *testing.T, s *Store, reqID, recipient, verifier string) domain.BlockReactionBinding {
	t.Helper()
	res, err := s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID:   recipient,
		TokenVerifier: verifier,
	})
	if err != nil {
		t.Fatalf("CreateBlockReactionBinding: %v", err)
	}
	var b domain.BlockReactionBinding
	if err := json.Unmarshal(res.Body, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func mustAckBlockReaction(t *testing.T, s *Store, b domain.BlockReactionBinding, verifier string, r domain.BlockReaction, handlerID string) domain.BlockReaction {
	t.Helper()
	res, err := s.AckBlockReaction(t.Context(), b.ID, verifier, r.ID, uuid.NewV4().String(), AckBlockReactionInput{
		ExpectedVersion: r.Version,
		HandlerID:       handlerID,
	})
	if err != nil {
		t.Fatalf("AckBlockReaction: %v", err)
	}
	var out domain.BlockReaction
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustStartBlockReaction(t *testing.T, s *Store, b domain.BlockReactionBinding, verifier string, r domain.BlockReaction, handlerID string) domain.BlockReactionStartResult {
	t.Helper()
	res, err := s.StartBlockReactionAnalysis(t.Context(), b.ID, verifier, r.ID, uuid.NewV4().String(), StartBlockReactionInput{
		ExpectedVersion: r.Version,
		HandlerID:       handlerID,
	})
	if err != nil {
		t.Fatalf("StartBlockReactionAnalysis: %v", err)
	}
	var out domain.BlockReactionStartResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustRecordBlockAttempt(t *testing.T, s *Store, b domain.BlockReactionBinding, verifier, reactionID, attemptID string, in RecordBlockReactionAttemptInput) domain.BlockReactionStartResult {
	t.Helper()
	res, err := s.RecordBlockReactionAttempt(t.Context(), b.ID, verifier, reactionID, attemptID, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("RecordBlockReactionAttempt: %v", err)
	}
	var out domain.BlockReactionStartResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustResolveBlockReaction(t *testing.T, s *Store, reactionID string, expectedVer int64, action string) domain.BlockReaction {
	t.Helper()
	res, err := s.ResolveBlockReaction(t.Context(), reactionID, uuid.NewV4().String(), ResolveBlockReactionInput{
		Action:          action,
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("ResolveBlockReaction(%s): %v", action, err)
	}
	var out domain.BlockReaction
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBlockReactionsMigration(t *testing.T) {
	t.Run("from v16", func(t *testing.T) { checkBlockReactionsMigration(t, 16) })
	t.Run("from v17", func(t *testing.T) { checkBlockReactionsMigration(t, 17) })
}

func checkBlockReactionsMigration(t *testing.T, from int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "migration.sqlite")
	before := buildV16Database(t, path)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if from == 17 {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := migrateACPRecovery(t.Context(), tx, 16); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var version int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != from {
		t.Fatalf("expected v%d fixture, got version=%d err=%v", from, version, err)
	}
	_ = db.Close()

	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open from v%d: %v", from, err)
	}
	defer func() { _ = s.Close() }()
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", version, schemaVersion, err)
	}
	after, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if after.InstanceID != before.InstanceID {
		t.Fatalf("instance changed across migration: %s != %s", after.InstanceID, before.InstanceID)
	}
}

func TestBlockReactionsOptInLateBindingAndAgtermIndependence(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	revSHA := strings.Repeat("a", 40)
	b.addDoneCard(reqID, revSHA)

	// Bind passive agterm notifications only — NO block-reaction binding yet.
	agtermSession := uuid.NewV4().String()
	mustPutBinding(t, b.s, reqID, agtermSession, nil)

	// Exhaust 1-round review limit -> work_blocked emitted.
	mustRequestReview(t, b, reqID, revSHA, "SENSITIVE_VERIFICATION", "", nil)
	exit1 := 1
	claimed := mustClaimReview(t, b.s, b.projectID, 1)
	mustFinishReview(t, b.s, claimed, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 2,
		Sources:     &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{
			{ID: "F1", Severity: "major", Title: "SENSITIVE_FINDING_TITLE", Body: "SENSITIVE_FINDING_BODY", Fix: "SENSITIVE_FIX"},
			{ID: "F2", Severity: "CRITICAL", Title: "SENSITIVE_FINDING_2", Body: "SENSITIVE_BODY_2"},
		},
	}, 1)

	// Passive agterm notification exists, while opt-in block_reactions has ZERO rows until explicitly bound.
	notifs := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, Kind: domain.NotificationKindWorkBlocked})
	if len(notifs.Notifications) != 1 {
		t.Fatalf("expected 1 agterm work_blocked notification, got %+v", notifs.Notifications)
	}
	emptyReactions, err := b.s.ListBlockReactions(t.Context(), BlockReactionQuery{RequestID: reqID})
	if err != nil || len(emptyReactions.Reactions) != 0 {
		t.Fatalf("expected zero block reactions before opt-in binding, got %+v err=%v", emptyReactions, err)
	}

	// Explicit opt-in late binding materializes the currently active review block without touching agterm notifications.
	verA := testTokenVerifier("handler-token-a")
	binding := mustCreateBlockBinding(t, b.s, reqID, "triage-agent-1", verA)
	if binding.Status != domain.BlockReactionBindingActive || binding.Version != 1 || binding.RecipientID != "triage-agent-1" {
		t.Fatalf("unexpected binding: %+v", binding)
	}

	// Duplicate active binding for same (request, recipient) and reused verifier are rejected.
	if _, err := b.s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-agent-1", TokenVerifier: testTokenVerifier("different-token"),
	}); err == nil {
		t.Fatal("expected duplicate active (request, recipient) binding to fail")
	}
	if _, err := b.s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-agent-2", TokenVerifier: verA,
	}); err == nil {
		t.Fatal("expected duplicate verifier reuse to fail")
	}

	page, err := b.s.ListScopedBlockReactions(t.Context(), binding.ID, verA, BlockReactionQuery{ActiveOnly: true})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("expected 1 late-materialized review block reaction, got %+v err=%v", page, err)
	}
	r := page.Reactions[0]
	if r.State != domain.BlockReactionStatePending || r.BlockSource != domain.RequestBlockSourceReview ||
		r.ReviewState != string(domain.RequestReviewFailed) || r.Participant != domain.Coordinator {
		t.Fatalf("unexpected materialized reaction: %+v", r)
	}

	// Clear the block via owner message -> pending reaction supersedes; late binding after clear materializes nothing.
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{
		Recipient: domain.Coordinator, Text: "Owner inspected and cleared block",
	})
	verB := testTokenVerifier("handler-token-b")
	bindingB := mustCreateBlockBinding(t, b.s, reqID, "triage-agent-2", verB)
	pageB, err := b.s.ListScopedBlockReactions(t.Context(), bindingB.ID, verB, BlockReactionQuery{})
	if err != nil || len(pageB.Reactions) != 0 {
		t.Fatalf("expected zero reactions materialized for already-cleared block, got %+v err=%v", pageB, err)
	}

	// Agterm notification binding stayed completely independent and untouched.
	agBind, err := b.s.GetNotificationBinding(t.Context(), reqID)
	if err != nil || agBind.Status != domain.NotificationBindingActive || agBind.SessionID != agtermSession {
		t.Fatalf("agterm binding altered unexpectedly: %+v err=%v", agBind, err)
	}
}

func assertReviewContextNoLeaks(t *testing.T, ctxData domain.BlockReactionContext) {
	t.Helper()
	if ctxData.BlockSource != domain.RequestBlockSourceReview ||
		ctxData.CauseCode != domain.BlockCauseReviewRoundLimitFailed ||
		!ctxData.BlockActive ||
		ctxData.Review == nil ||
		ctxData.ACP != nil {
		t.Fatalf("unexpected review context envelope: %+v", ctxData)
	}
	rv := ctxData.Review
	if !rv.RoundLimitReached || rv.Round != 1 || rv.GatingCount != 2 || rv.FindingsCount != 2 ||
		rv.FindingSeverityCounts["major"] != 1 || rv.FindingSeverityCounts["other"] != 1 || rv.OpenQuestionsCount != 1 {
		t.Fatalf("unexpected review context details: %+v", rv)
	}
	ctxJSON, err := json.Marshal(ctxData)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{
		"SECRET_VERIFICATION", "SECRET_TITLE", "SECRET_BODY",
		"SECRET_FIX", "SECRET_REASON", "SECRET_SEVERITY_INJECTION", "SECRET_OPEN_QUESTION",
		"secret/path.go", "Ship reviewed feature",
	} {
		if strings.Contains(string(ctxJSON), secret) {
			t.Fatalf("context leaked sensitive string %q: %s", secret, ctxJSON)
		}
	}
}

func assertACPTimeoutBlockContext(t *testing.T) {
	t.Helper()
	b2 := board(t)
	reqACP := b2.create()
	verACP := testTokenVerifier("acp-handler-token")
	bindACP := mustCreateBlockBinding(t, b2.Store, reqACP, "acp-triage", verACP)
	a, err := b2.ClaimACP(t.Context(), b2.project)
	if err != nil || a == nil {
		t.Fatalf("ClaimACP: %+v %v", a, err)
	}
	if err := b2.StartACPPrompt(t.Context(), a, "sess-1", "prof-1"); err != nil {
		t.Fatal(err)
	}
	if err := b2.FinishACPWithObservation(t.Context(), a, "turn timed out", ACPTurnFinish{FailureKind: "timeout"}); err != nil {
		t.Fatal(err)
	}
	acpReactions, err := b2.ListScopedBlockReactions(t.Context(), bindACP.ID, verACP, BlockReactionQuery{ActiveOnly: true})
	if err != nil || len(acpReactions.Reactions) != 1 {
		t.Fatalf("expected 1 ACP block reaction, got %+v err=%v", acpReactions, err)
	}
	acpCtx, err := b2.GetScopedBlockReactionContext(t.Context(), bindACP.ID, verACP, acpReactions.Reactions[0].ID)
	if err != nil {
		t.Fatalf("GetScopedBlockReactionContext(acp): %v", err)
	}
	if acpCtx.BlockSource != domain.RequestBlockSourceACP || acpCtx.CauseCode != domain.BlockCauseACPTurnTimeout ||
		!acpCtx.BlockActive || acpCtx.Review != nil || acpCtx.ACP == nil {
		t.Fatalf("unexpected ACP block context envelope: %+v", acpCtx)
	}
	if acpCtx.ACP.Role != domain.Coordinator || acpCtx.ACP.FailureKind != "timeout" || acpCtx.ACP.TurnOutcome != "timeout" {
		t.Fatalf("unexpected ACP block details: %+v", acpCtx.ACP)
	}
	acpCtxJSON, _ := json.Marshal(acpCtx)
	if strings.Contains(string(acpCtxJSON), "prof-1") || strings.Contains(string(acpCtxJSON), "sess-1") {
		t.Fatalf("ACP context leaked profile/session: %s", acpCtxJSON)
	}
}

func assertReviewRecommendationNoMutation(t *testing.T, b *reviewStoreBoard, reqID string, binding domain.BlockReactionBinding, ver string, received domain.BlockReaction, reviewID, eventID string) {
	t.Helper()
	reqBefore, err := b.s.ReadRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	reqBeforeJSON, _ := json.Marshal(reqBefore)

	started := mustStartBlockReaction(t, b.s, binding, ver, received, "worker-1")
	done := mustRecordBlockAttempt(t, b.s, binding, ver, received.ID, started.Attempt.ID, RecordBlockReactionAttemptInput{
		Outcome: domain.BlockReactionAttemptRecommended,
		Recommendation: &domain.BlockRecommendation{
			Classification:    domain.BlockCauseReviewRoundLimitFailed,
			CauseSummary:      "Final review round reached the configured round limit with 2 gating findings.",
			RecommendedAction: domain.BlockActionIncreaseReviewLimitOrFixManually,
			ActionSummary:     "Inspect the latest review findings via owner CLI, apply fixes or adjust max_rounds, then send coordinator an owner message.",
			Options: []domain.BlockRecommendationOption{
				{Label: "Inspect and fix locally", Summary: "Review the 2 gating findings and apply targeted fixes before resuming."},
				{Label: "Raise review limit", Summary: "Increase configured max_rounds and explicitly wake coordinator."},
			},
			EvidenceRefs: []string{"review:" + reviewID, "event:" + eventID},
		},
	})
	if done.Reaction.State != domain.BlockReactionStateRecommended || done.Reaction.Recommendation == nil || !done.Reaction.Recommendation.AdvisoryOnly {
		t.Fatalf("unexpected recommended result: %+v", done)
	}
	ownerDetail, err := b.s.GetBlockReactionPage(t.Context(), received.ID, BlockReactionDetailQuery{})
	if err != nil || ownerDetail.Reaction.State != domain.BlockReactionStateRecommended || len(ownerDetail.Attempts) != 1 {
		t.Fatalf("unexpected owner detail: %+v err=%v", ownerDetail, err)
	}
	reqAfter, err := b.s.ReadRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "show", RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	reqAfterJSON, _ := json.Marshal(reqAfter)
	if string(reqBeforeJSON) != string(reqAfterJSON) {
		t.Fatalf("advisory recommendation mutated underlying request:\nbefore=%s\nafter=%s", reqBeforeJSON, reqAfterJSON)
	}
	var coordPhase string
	if err := b.s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&coordPhase); err != nil || coordPhase != "blocked" {
		t.Fatalf("coordinator should remain blocked after advisory recommendation, got phase=%q err=%v", coordPhase, err)
	}
}

func TestBlockReactionsThreeStageLifecycleAndTypedContext(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	revSHA := strings.Repeat("b", 40)
	b.addDoneCard(reqID, revSHA)

	ver := testTokenVerifier("triage-secret-token-1")
	binding := mustCreateBlockBinding(t, b.s, reqID, "triage-agent", ver)

	mustRequestReview(t, b, reqID, revSHA, "SECRET_VERIFICATION_PROSE", "", nil)
	exit1 := 1
	claimed := mustClaimReview(t, b.s, b.projectID, 1)
	rv := mustFinishReview(t, b.s, claimed, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 2,
		Sources:     &domain.RequestReviewSources{Expected: 3, Reported: 3, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{
			{ID: "F1", File: "secret/path.go", Severity: "major", Title: "SECRET_TITLE_1", Body: "SECRET_BODY_1", Fix: "SECRET_FIX_1", Reason: "SECRET_REASON_1"},
			{ID: "F2", File: "secret/other.go", Severity: "SECRET_SEVERITY_INJECTION", Title: "SECRET_TITLE_2", Body: "SECRET_BODY_2"},
		},
		OpenQuestions: []domain.RequestReviewOpenQuestion{{Question: "SECRET_OPEN_QUESTION"}},
	}, 1)

	evPage, err := b.s.ScopedBlockReactionEvents(t.Context(), binding.ID, ver, ScopedBlockReactionEventQuery{})
	if err != nil || len(evPage.Events) != 1 || evPage.Events[0].Kind != domain.RequestEventWorkBlocked || evPage.Events[0].ReviewID != rv.ID {
		t.Fatalf("unexpected scoped events: %+v err=%v", evPage, err)
	}
	listPage, err := b.s.ListScopedBlockReactions(t.Context(), binding.ID, ver, BlockReactionQuery{ActiveOnly: true})
	if err != nil || len(listPage.Reactions) != 1 {
		t.Fatalf("expected 1 reaction, got %+v err=%v", listPage, err)
	}
	r := listPage.Reactions[0]

	if _, err := b.s.StartBlockReactionAnalysis(t.Context(), binding.ID, ver, r.ID, uuid.NewV4().String(), StartBlockReactionInput{
		ExpectedVersion: r.Version, HandlerID: "worker-1",
	}); err == nil {
		t.Fatal("expected start directly from pending to be rejected")
	}

	ackKey := uuid.NewV4().String()
	ackRes1, err := b.s.AckBlockReaction(t.Context(), binding.ID, ver, r.ID, ackKey, AckBlockReactionInput{
		ExpectedVersion: r.Version, HandlerID: "worker-1",
	})
	if err != nil {
		t.Fatalf("AckBlockReaction: %v", err)
	}
	ackRes2, err := b.s.AckBlockReaction(t.Context(), binding.ID, ver, r.ID, ackKey, AckBlockReactionInput{
		ExpectedVersion: r.Version, HandlerID: "worker-1",
	})
	if err != nil || string(ackRes1.Body) != string(ackRes2.Body) {
		t.Fatalf("expected exact idempotent ack replay: err=%v", err)
	}
	var received domain.BlockReaction
	if err := json.Unmarshal(ackRes1.Body, &received); err != nil {
		t.Fatal(err)
	}
	if received.State != domain.BlockReactionStateReceived || received.ReceivedAt == nil || received.AnalysisStartedAt != nil || received.Recommendation != nil {
		t.Fatalf("unexpected received state: %+v", received)
	}

	ctxData, err := b.s.GetScopedBlockReactionContext(t.Context(), binding.ID, ver, r.ID)
	if err != nil {
		t.Fatalf("GetScopedBlockReactionContext: %v", err)
	}
	assertReviewContextNoLeaks(t, ctxData)
	assertReviewRecommendationNoMutation(t, b, reqID, binding, ver, received, rv.ID, evPage.Events[0].EventID)
	assertACPTimeoutBlockContext(t)
}

func TestBlockReactionsConcurrencyDeduplicationAndClearedBlockGuards(t *testing.T) {
	b := board(t)
	reqID := b.create()
	verA := testTokenVerifier("recipient-a-token")
	verB := testTokenVerifier("recipient-b-token")
	bindA := mustCreateBlockBinding(t, b.Store, reqID, "recipient-a", verA)
	bindB := mustCreateBlockBinding(t, b.Store, reqID, "recipient-b", verB)

	// Block coordinator via ACP stall.
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if err := b.StartACPPrompt(t.Context(), a, "s1", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishACPWithObservation(t.Context(), a, "", ACPTurnFinish{FailureKind: "no_handoff"}); err != nil {
		t.Fatal(err)
	}

	pageA, err := b.ListScopedBlockReactions(t.Context(), bindA.ID, verA, BlockReactionQuery{})
	if err != nil || len(pageA.Reactions) != 1 {
		t.Fatalf("expected 1 reaction for A, got %+v err=%v", pageA, err)
	}
	pageB, err := b.ListScopedBlockReactions(t.Context(), bindB.ID, verB, BlockReactionQuery{})
	if err != nil || len(pageB.Reactions) != 1 {
		t.Fatalf("expected 1 reaction for B, got %+v err=%v", pageB, err)
	}
	rA := pageA.Reactions[0]
	rB := pageB.Reactions[0]

	// Cross-recipient isolation: A cannot read, ack, or inspect context of B's reaction.
	if _, err := b.GetScopedBlockReactionPage(t.Context(), bindA.ID, verA, rB.ID, BlockReactionDetailQuery{}); err == nil {
		t.Fatal("expected cross-recipient GetScopedBlockReactionPage to fail")
	}
	if _, err := b.GetScopedBlockReactionContext(t.Context(), bindA.ID, verA, rB.ID); err == nil {
		t.Fatal("expected cross-recipient GetScopedBlockReactionContext to fail")
	}
	if _, err := b.AckBlockReaction(t.Context(), bindA.ID, verA, rB.ID, uuid.NewV4().String(), AckBlockReactionInput{ExpectedVersion: rB.Version}); err == nil {
		t.Fatal("expected cross-recipient AckBlockReaction to fail")
	}

	// Ack A, verify stale expected_version fails.
	rAAck := mustAckBlockReaction(t, b.Store, bindA, verA, rA, "hA")
	if _, err := b.AckBlockReaction(t.Context(), bindA.ID, verA, rA.ID, uuid.NewV4().String(), AckBlockReactionInput{ExpectedVersion: rA.Version}); err == nil {
		t.Fatal("expected duplicate/stale ack to fail")
	}
	rAStart := mustStartBlockReaction(t, b.Store, bindA, verA, rAAck, "hA")
	// Ack B so B is in received (not yet analyzing).
	rBAck := mustAckBlockReaction(t, b.Store, bindB, verB, rB, "hB")

	// Owner clears the coordinator block while A is analyzing and B is received.
	b.act(reqID, domain.RequestOwner, "", "message", RequestInput{
		Recipient: domain.Coordinator, Text: "Cleared block",
	})

	// B (received) MUST be immediately superseded and cannot start analysis!
	detailB, err := b.GetBlockReactionPage(t.Context(), rB.ID, BlockReactionDetailQuery{})
	if err != nil || detailB.Reaction.State != domain.BlockReactionStateSuperseded || detailB.Reaction.SupersededReason != domain.BlockReactionSupersededBlockCleared {
		t.Fatalf("expected B to be superseded on block clear, got %+v err=%v", detailB.Reaction, err)
	}
	if _, err := b.StartBlockReactionAnalysis(t.Context(), bindB.ID, verB, rB.ID, uuid.NewV4().String(), StartBlockReactionInput{ExpectedVersion: rBAck.Version}); err == nil {
		t.Fatal("expected start on cleared block to fail")
	}

	// A (analyzing) finishes concurrently with recommendation -> transitions cleanly to superseded without publishing stale recommendation!
	finA := mustRecordBlockAttempt(t, b.Store, bindA, verA, rA.ID, rAStart.Attempt.ID, RecordBlockReactionAttemptInput{
		Outcome: domain.BlockReactionAttemptRecommended,
		Recommendation: &domain.BlockRecommendation{
			Classification:    domain.BlockCauseACPTurnStalled,
			CauseSummary:      "Stale summary after clear",
			RecommendedAction: domain.BlockActionInspectACPBlock,
			ActionSummary:     "Stale action",
		},
	})
	if finA.Reaction.State != domain.BlockReactionStateSuperseded || finA.Reaction.Recommendation != nil || finA.Attempt.State != domain.BlockReactionAttemptSuperseded {
		t.Fatalf("expected concurrent completion after block clear to become superseded without recommendation, got %+v", finA)
	}
}

func assertRevocationFencingAndRebind(t *testing.T, b workBoard, reqID string, binding domain.BlockReactionBinding, ver string, reactionID string) {
	t.Helper()
	revRes, err := b.RevokeBlockReactionBinding(t.Context(), binding.ID, uuid.NewV4().String(), &binding.Version)
	if err != nil {
		t.Fatalf("RevokeBlockReactionBinding: %v", err)
	}
	var revoked domain.BlockReactionBinding
	if err := json.Unmarshal(revRes.Body, &revoked); err != nil {
		t.Fatal(err)
	}
	if revoked.Status != domain.BlockReactionBindingRevoked || revoked.RevokedAt == nil {
		t.Fatalf("unexpected revoked binding: %+v", revoked)
	}
	if _, err := b.ListScopedBlockReactions(t.Context(), binding.ID, ver, BlockReactionQuery{}); err == nil {
		t.Fatal("expected revoked binding scoped list to fail")
	}
	if _, err := b.ScopedBlockReactionEvents(t.Context(), binding.ID, ver, ScopedBlockReactionEventQuery{}); err == nil {
		t.Fatal("expected revoked binding scoped events to fail")
	}
	if _, err := b.GetScopedBlockReactionContext(t.Context(), binding.ID, ver, reactionID); err == nil {
		t.Fatal("expected revoked binding context read to fail")
	}
	afterRev, err := b.GetBlockReactionPage(t.Context(), reactionID, BlockReactionDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.ResolveBlockReaction(t.Context(), reactionID, uuid.NewV4().String(), ResolveBlockReactionInput{
		Action: domain.BlockReactionResolveReceived, ExpectedVersion: afterRev.Reaction.Version,
	}); err == nil {
		t.Fatal("expected resolve(received) on revoked binding to fail")
	}
	dismissed := mustResolveBlockReaction(t, b.Store, reactionID, afterRev.Reaction.Version, domain.BlockReactionResolveDismissed)
	if dismissed.State != domain.BlockReactionStateDismissed || dismissed.DismissedAt == nil {
		t.Fatalf("expected dismissed state, got %+v", dismissed)
	}
	if _, err := b.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "recovery-agent", TokenVerifier: ver,
	}); err == nil {
		t.Fatal("expected reusing revoked token verifier to fail")
	}
	ver2 := testTokenVerifier("recovery-handler-token-2")
	rebound := mustCreateBlockBinding(t, b.Store, reqID, "recovery-agent", ver2)
	if rebound.ID == binding.ID || rebound.Status != domain.BlockReactionBindingActive {
		t.Fatalf("expected fresh active binding after revoke, got %+v", rebound)
	}
}

func assertACPBlockContext(t *testing.T, s *Store, b domain.BlockReactionBinding, ver, reactionID, wantCause string, wantActive bool, wantOutcome, wantFailure string) {
	t.Helper()
	got, err := s.GetScopedBlockReactionContext(t.Context(), b.ID, ver, reactionID)
	if err != nil {
		t.Fatalf("GetScopedBlockReactionContext: %v", err)
	}
	if got.CauseCode != wantCause || got.BlockActive != wantActive || got.ACP == nil {
		t.Fatalf("context envelope mismatch: got=%+v wantCause=%s wantActive=%v", got, wantCause, wantActive)
	}
	if got.ACP.TurnOutcome != wantOutcome || got.ACP.FailureKind != wantFailure {
		t.Fatalf("context ACP turn mismatch: got=%+v wantOutcome=%q wantFailure=%q", got.ACP, wantOutcome, wantFailure)
	}
}

func TestBlockReactionsRevokeAndRebindPreventsDuplicateAnalysis(t *testing.T) {
	b := board(t)
	reqID := b.create()
	ver1 := testTokenVerifier("rebind-tok-1")
	ver2 := testTokenVerifier("rebind-tok-2")
	verOther := testTokenVerifier("other-recipient-tok")
	b1 := mustCreateBlockBinding(t, b.Store, reqID, "triage-same", ver1)

	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if err := b.FinishACPWithObservation(t.Context(), a, "spawn failed", ACPTurnFinish{FailureKind: "spawn"}); err != nil {
		t.Fatal(err)
	}

	r1 := mustListScopedReactions(t, b.Store, b1.ID, ver1, BlockReactionQuery{ActiveOnly: true})[0]
	r1Ack := mustAckBlockReaction(t, b.Store, b1, ver1, r1, "h1")
	r1Start := mustStartBlockReaction(t, b.Store, b1, ver1, r1Ack, "h1")

	if _, err := b.RevokeBlockReactionBinding(t.Context(), b1.ID, uuid.NewV4().String(), &b1.Version); err != nil {
		t.Fatal(err)
	}
	b2 := mustCreateBlockBinding(t, b.Store, reqID, "triage-same", ver2)
	if got := mustListScopedReactions(t, b.Store, b2.ID, ver2, BlockReactionQuery{}); len(got) != 0 {
		t.Fatalf("re-binding same recipient while prior reaction is analyzing must not create duplicate: %+v", got)
	}

	bOther := mustCreateBlockBinding(t, b.Store, reqID, "triage-other", verOther)
	if otherList := mustListScopedReactions(t, b.Store, bOther.ID, verOther, BlockReactionQuery{ActiveOnly: true}); len(otherList) != 1 || otherList[0].State != domain.BlockReactionStatePending {
		t.Fatalf("independent recipient should receive its own reaction: %+v", otherList)
	}

	fenced := mustResolveBlockReaction(t, b.Store, r1.ID, r1Start.Reaction.Version+1, domain.BlockReactionResolveUnknown)
	if fenced.State != domain.BlockReactionStateUnknown || fenced.SupersededReason != domain.BlockReactionSupersededBindingRevoked {
		t.Fatalf("expected unknown with binding_revoked superseded_reason, got %+v", fenced)
	}
	handedOff := mustResolveBlockReaction(t, b.Store, r1.ID, fenced.Version, domain.BlockReactionResolveReceived)
	if handedOff.State != domain.BlockReactionStateSuperseded || handedOff.Resolution != domain.BlockReactionResolveReceived || handedOff.ReplacementReactionID == "" {
		t.Fatalf("expected superseded handoff with replacement_reaction_id, got %+v", handedOff)
	}
	b2List := mustListScopedReactions(t, b.Store, b2.ID, ver2, BlockReactionQuery{ActiveOnly: true})
	if len(b2List) != 1 || b2List[0].ID != handedOff.ReplacementReactionID || b2List[0].State != domain.BlockReactionStatePending {
		t.Fatalf("expected 1 handed-off pending reaction on b2, got %+v", b2List)
	}
	assertACPBlockContext(t, b.Store, b2, ver2, b2List[0].ID, domain.BlockCauseACPSetupFailed, true, "failed_start", "spawn")
}

func mustListScopedReactions(t *testing.T, s *Store, bindingID, verifier string, q BlockReactionQuery) []domain.BlockReaction {
	t.Helper()
	page, err := s.ListScopedBlockReactions(t.Context(), bindingID, verifier, q)
	if err != nil {
		t.Fatalf("ListScopedBlockReactions: %v", err)
	}
	return page.Reactions
}

func mustBlockACPTurn(t *testing.T, b workBoard, session, setupReason, failureKind string) {
	t.Helper()
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatalf("ClaimACP: %+v %v", a, err)
	}
	if err := b.StartACPPrompt(t.Context(), a, session, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishACPWithObservation(t.Context(), a, setupReason, ACPTurnFinish{FailureKind: failureKind}); err != nil {
		t.Fatal(err)
	}
}

func TestBlockReactionsACPClaimIsolationAcrossTurns(t *testing.T) {
	b := board(t)
	reqID := b.create()
	ver := testTokenVerifier("acp-claim-isolation-tok")
	binding := mustCreateBlockBinding(t, b.Store, reqID, "acp-claim-agent", ver)

	mustBlockACPTurn(t, b, "s1", "", "no_handoff")
	r1 := mustListScopedReactions(t, b.Store, binding.ID, ver, BlockReactionQuery{})[0]

	b.act(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Resume"})
	mustBlockACPTurn(t, b, "s2", "turn timed out", "timeout")

	all := mustListScopedReactions(t, b.Store, binding.ID, ver, BlockReactionQuery{})
	if len(all) != 2 {
		t.Fatalf("expected 2 reactions across 2 ACP blocks, got %d", len(all))
	}
	r2 := all[1]

	assertACPBlockContext(t, b.Store, binding, ver, r1.ID, domain.BlockCauseACPTurnStalled, false, "stalled", "no_handoff")
	assertACPBlockContext(t, b.Store, binding, ver, r2.ID, domain.BlockCauseACPTurnTimeout, true, "timeout", "timeout")

	if _, err := b.db.ExecContext(t.Context(), "UPDATE block_reactions SET acp_claim_id='' WHERE id=?", r1.ID); err != nil {
		t.Fatal(err)
	}
	assertACPBlockContext(t, b.Store, binding, ver, r1.ID, domain.BlockCauseACPBlockedUnknown, false, "", "")
}

func completeSampleRecommendation(t *testing.T, s *Store, binding domain.BlockReactionBinding, ver string, r domain.BlockReaction, cause, action string) domain.BlockReaction {
	t.Helper()
	ack := mustAckBlockReaction(t, s, binding, ver, r, "worker")
	st := mustStartBlockReaction(t, s, binding, ver, ack, "worker")
	fin := mustRecordBlockAttempt(t, s, binding, ver, r.ID, st.Attempt.ID, RecordBlockReactionAttemptInput{
		Outcome: domain.BlockReactionAttemptRecommended,
		Recommendation: &domain.BlockRecommendation{
			Classification:    cause,
			CauseSummary:      "Cause determined from typed block context.",
			RecommendedAction: action,
			ActionSummary:     "Owner reviews diagnostics and chooses next step.",
		},
	})
	return fin.Reaction
}

func assertRecommendedSupersededAndPreserved(t *testing.T, s *Store, reqID, reactionID, wantReason string) {
	t.Helper()
	activePage, err := s.ListBlockReactions(t.Context(), BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range activePage.Reactions {
		if r.ID == reactionID {
			t.Fatalf("stale recommended reaction %s still returned by active_only=true: %+v", reactionID, r)
		}
	}
	det, err := s.GetBlockReactionPage(t.Context(), reactionID, BlockReactionDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if det.Reaction.State != domain.BlockReactionStateRecommended || det.Reaction.Recommendation == nil ||
		det.Reaction.SupersededAt == nil || det.Reaction.SupersededReason != wantReason || len(det.Attempts) != 1 {
		t.Fatalf("expected preserved recommended with superseded_reason=%s, got %+v", wantReason, det)
	}
}

func TestBlockReactionsRecommendedMarkedStaleOnClearNewReviewAndClose(t *testing.T) {
	// 1. ACP block clear marks recommended stale while preserving recommendation & attempts.
	bACP := board(t)
	reqACP := bACP.create()
	verACP := testTokenVerifier("stale-acp-tok")
	bindACP := mustCreateBlockBinding(t, bACP.Store, reqACP, "stale-agent", verACP)
	a, err := bACP.ClaimACP(t.Context(), bACP.project)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if err := bACP.FinishACPWithObservation(t.Context(), a, "spawn failed", ACPTurnFinish{FailureKind: "spawn"}); err != nil {
		t.Fatal(err)
	}
	rACP := mustListScopedReactions(t, bACP.Store, bindACP.ID, verACP, BlockReactionQuery{ActiveOnly: true})[0]
	completeSampleRecommendation(t, bACP.Store, bindACP, verACP, rACP, domain.BlockCauseACPSetupFailed, domain.BlockActionInspectACPBlock)
	bACP.act(reqACP, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Cleared"})
	assertRecommendedSupersededAndPreserved(t, bACP.Store, reqACP, rACP.ID, domain.BlockReactionSupersededBlockCleared)

	// 2. New review round marks prior review recommended stale (review_superseded), and request close marks recommended stale (request_closed).
	bRev := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqRev := bRev.startWithReadyWorkspace()
	revSHA := strings.Repeat("c", 40)
	bRev.addDoneCard(reqRev, revSHA)
	verRev := testTokenVerifier("stale-rev-tok")
	bindRev := mustCreateBlockBinding(t, bRev.s, reqRev, "stale-rev-agent", verRev)

	// Round 1 degraded (below limit 3) -> recommended -> Round 2 requested -> Round 1 recommended gets review_superseded.
	rv1 := mustRequestReview(t, bRev, reqRev, revSHA, "verified", "", nil)
	c1 := mustClaimReview(t, bRev.s, bRev.projectID, 3)
	mustFinishReview(t, bRev.s, c1, ReviewFinish{
		State:   domain.RequestReviewDegraded,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	}, 3)
	rRev1 := mustListScopedReactions(t, bRev.s, bindRev.ID, verRev, BlockReactionQuery{ActiveOnly: true})[0]
	completeSampleRecommendation(t, bRev.s, bindRev, verRev, rRev1, domain.BlockCauseReviewDegraded, domain.BlockActionRetryDegradedReview)

	mustRequestReview(t, bRev, reqRev, revSHA, "retry verified", rv1.ID, nil)
	assertRecommendedSupersededAndPreserved(t, bRev.s, reqRev, rRev1.ID, domain.BlockReactionSupersededReviewSuperseded)

	// Round 2 passes -> request closes -> any remaining active recommended (tested on a second non-revmux request closed after ACP block) gets request_closed.
	c2 := mustClaimReview(t, bRev.s, bRev.projectID, 3)
	mustFinishReview(t, bRev.s, c2, ReviewFinish{
		State:      domain.RequestReviewPassed,
		GatePassed: true,
		Sources:    cleanSources(),
	}, 3)

	// Close a coordinator-mode request while a non-blocking degraded review recommendation is still active -> request_closed.
	bClose := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqClose := bClose.startWithReadyWorkspace()
	bClose.addDoneCard(reqClose, revSHA)
	verClose := testTokenVerifier("stale-close-tok")
	bindClose := mustCreateBlockBinding(t, bClose.s, reqClose, "stale-close-agent", verClose)
	aClose, err := bClose.s.ClaimACP(t.Context(), bClose.projectID)
	if err != nil || aClose == nil {
		t.Fatal(err)
	}
	if err := bClose.s.FinishACPWithObservation(t.Context(), aClose, "spawn failed", ACPTurnFinish{FailureKind: "spawn"}); err != nil {
		t.Fatal(err)
	}
	rClose := mustListScopedReactions(t, bClose.s, bindClose.ID, verClose, BlockReactionQuery{ActiveOnly: true})[0]
	completeSampleRecommendation(t, bClose.s, bindClose, verClose, rClose, domain.BlockCauseACPSetupFailed, domain.BlockActionInspectACPBlock)
	// Clear coordinator phase directly via DB only to simulate closing while reaction had not been cleared yet, verifying close hook itself marks recommended as request_closed.
	if _, err := bClose.s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant='coordinator'", reqClose); err != nil {
		t.Fatal(err)
	}
	bClose.mutate(reqClose, domain.Coordinator, "", "close", RequestInput{Revision: revSHA, Verification: "ok", Summary: "done"})
	assertRecommendedSupersededAndPreserved(t, bClose.s, reqClose, rClose.ID, domain.BlockReactionSupersededRequestClosed)
}

func assertBlockBindVerifierConflict(t *testing.T, s *Store, reqID, recipient, verifier string) {
	t.Helper()
	_, err := s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: recipient, TokenVerifier: verifier,
	})
	if err == nil {
		t.Fatalf("expected block-reaction bind conflict for reused verifier on recipient %s", recipient)
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "token verifier already registered") || strings.Contains(msg, "observer") || strings.Contains(msg, "delivery") {
		t.Fatalf("unexpected or leaky block-reaction conflict error: %v", err)
	}
}

func assertObserverProvisionVerifierConflict(t *testing.T, s *Store, verifier string) {
	t.Helper()
	_, err := s.MutateObserver(t.Context(), ObserverOwnerMutation{
		ObserverID: uuid.NewV4().String(), Key: uuid.NewV4().String(), Action: "provision", Label: "Cross", Verifier: verifier,
	})
	if !observerIs(err, "idempotency_conflict") {
		t.Fatalf("expected observer idempotency_conflict for reused verifier, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "block_reaction") {
		t.Fatalf("observer conflict error leaked channel name: %v", err)
	}
}

func assertDeliveryEnableVerifierConflict(t *testing.T, s *Store, env deliveryEnv, verifier string) {
	t.Helper()
	m := env.freshEnable(t, s)
	m.Verifier = verifier
	_, err := s.MutateDeliveryBinding(t.Context(), m)
	if !observerIs(err, "idempotency_conflict") {
		t.Fatalf("expected delivery idempotency_conflict for reused verifier, got %v", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "block_reaction") {
		t.Fatalf("delivery conflict error leaked channel name: %v", err)
	}
}

func assertObserverBlockReactionVerifierPair(t *testing.T, b workBoard, reqID string) {
	t.Helper()
	obsKey := uuid.NewV4().String()
	obsID := uuid.NewV4().String()
	verObs := testTokenVerifier("cross-chan-observer-1")
	obsProv := ObserverOwnerMutation{ObserverID: obsID, Key: obsKey, Action: "provision", Label: "Obs1", Verifier: verObs}
	obsRec, err := b.MutateObserver(t.Context(), obsProv)
	if err != nil {
		t.Fatalf("provision observer: %v", err)
	}
	if replay, err := b.MutateObserver(t.Context(), obsProv); err != nil || replay.ObserverID != obsRec.ObserverID {
		t.Fatalf("observer provision replay failed: %+v err=%v", replay, err)
	}
	assertBlockBindVerifierConflict(t, b.Store, reqID, "rec-obs-active", verObs)
	if _, err := b.MutateObserver(t.Context(), ObserverOwnerMutation{
		ObserverID: obsID, Key: uuid.NewV4().String(), Action: "revoke", ExpectedVersion: obsRec.Version,
	}); err != nil {
		t.Fatalf("revoke observer: %v", err)
	}
	assertBlockBindVerifierConflict(t, b.Store, reqID, "rec-obs-revoked", verObs)

	brKey := uuid.NewV4().String()
	verBR := testTokenVerifier("cross-chan-br-1")
	brIn := CreateBlockReactionBindingInput{RecipientID: "rec-br-1", TokenVerifier: verBR}
	brRes1, err := b.CreateBlockReactionBinding(t.Context(), reqID, brKey, brIn)
	if err != nil {
		t.Fatalf("create block binding: %v", err)
	}
	brRes2, err := b.CreateBlockReactionBinding(t.Context(), reqID, brKey, brIn)
	if err != nil || string(brRes1.Body) != string(brRes2.Body) {
		t.Fatalf("block binding idempotent replay failed: err=%v", err)
	}
	var brBind domain.BlockReactionBinding
	if err := json.Unmarshal(brRes1.Body, &brBind); err != nil {
		t.Fatal(err)
	}
	assertObserverProvisionVerifierConflict(t, b.Store, verBR)
	if _, err := b.RevokeBlockReactionBinding(t.Context(), brBind.ID, uuid.NewV4().String(), &brBind.Version); err != nil {
		t.Fatalf("revoke block binding: %v", err)
	}
	assertObserverProvisionVerifierConflict(t, b.Store, verBR)
}

func assertDeliveryBlockReactionVerifierPair(t *testing.T, b workBoard, reqID string) {
	t.Helper()
	env := mustDeliveryEnv(t, b.Store)
	assertBlockBindVerifierConflict(t, b.Store, reqID, "rec-del-active", env.deliveryVerifier)
	assertBlockBindVerifierConflict(t, b.Store, reqID, "rec-del-obs", env.observerVerifier)
	if _, err := b.MutateDeliveryBinding(t.Context(), DeliveryOwnerMutation{
		ObserverID: env.observer, Key: uuid.NewV4().String(), Action: "revoke",
		ExpectedVer: observerView(t, b.Store).Version, BindingID: env.binding.ID,
	}); err != nil {
		t.Fatalf("revoke delivery binding: %v", err)
	}
	assertBlockBindVerifierConflict(t, b.Store, reqID, "rec-del-revoked", env.deliveryVerifier)

	verBR2 := testTokenVerifier("cross-chan-br-2")
	brBind2 := mustCreateBlockBinding(t, b.Store, reqID, "rec-br-2", verBR2)
	assertDeliveryEnableVerifierConflict(t, b.Store, env, verBR2)
	if _, err := b.RevokeBlockReactionBinding(t.Context(), brBind2.ID, uuid.NewV4().String(), &brBind2.Version); err != nil {
		t.Fatalf("revoke block binding 2: %v", err)
	}
	assertDeliveryEnableVerifierConflict(t, b.Store, env, verBR2)

	delEnable := env.freshEnable(t, b.Store)
	delEnable.Verifier = testTokenVerifier("cross-chan-del-independent")
	delBind, err := b.MutateDeliveryBinding(t.Context(), delEnable)
	if err != nil {
		t.Fatalf("independent delivery enable failed: %v", err)
	}
	if replayDel, err := b.MutateDeliveryBinding(t.Context(), delEnable); err != nil || replayDel.ID != delBind.ID {
		t.Fatalf("delivery enable idempotent replay failed: %+v err=%v", replayDel, err)
	}
	verBR3 := testTokenVerifier("cross-chan-br-independent")
	brBind3 := mustCreateBlockBinding(t, b.Store, reqID, "rec-br-3", verBR3)
	if _, err := b.AuthenticateBlockReactionBinding(t.Context(), brBind3.ID, verBR3); err != nil {
		t.Fatalf("independent block-reaction token failed auth: %v", err)
	}
	if _, err := b.AuthenticateBlockReactionBinding(t.Context(), brBind3.ID, delEnable.Verifier); err == nil {
		t.Fatal("delivery verifier must not authenticate block-reaction binding")
	}
	if err := b.AuthenticateObserver(t.Context(), env.observerVerifier); err != nil {
		t.Fatalf("independent observer token failed auth: %v", err)
	}
	if err := b.AuthenticateObserver(t.Context(), verBR3); err == nil {
		t.Fatal("block-reaction verifier must not authenticate observer")
	}
}

func TestBlockReactionsCrossChannelVerifierIsolation(t *testing.T) {
	b := board(t)
	reqID := b.create()
	assertObserverBlockReactionVerifierPair(t, b, reqID)
	assertDeliveryBlockReactionVerifierPair(t, b, reqID)
}

func TestBlockReactionsUnknownOutcomeRestartRecoveryAndRevocation(t *testing.T) {
	b := board(t)
	reqID := b.create()
	ver := testTokenVerifier("recovery-handler-token")
	binding := mustCreateBlockBinding(t, b.Store, reqID, "recovery-agent", ver)

	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(err)
	}
	if err := b.FinishACPWithObservation(t.Context(), a, "spawn failed", ACPTurnFinish{FailureKind: "spawn"}); err != nil {
		t.Fatal(err)
	}

	page, err := b.ListScopedBlockReactions(t.Context(), binding.ID, ver, BlockReactionQuery{ActiveOnly: true})
	if err != nil || len(page.Reactions) != 1 {
		t.Fatalf("expected 1 reaction, got %+v err=%v", page, err)
	}
	r := mustAckBlockReaction(t, b.Store, binding, ver, page.Reactions[0], "h1")

	s1 := mustStartBlockReaction(t, b.Store, binding, ver, r, "h1")
	f1 := mustRecordBlockAttempt(t, b.Store, binding, ver, r.ID, s1.Attempt.ID, RecordBlockReactionAttemptInput{
		Outcome:       domain.BlockReactionAttemptRetryableFailure,
		FailureReason: domain.BlockReactionFailureAnalyzerUnavailable,
	})
	if f1.Reaction.State != domain.BlockReactionStateReceived || f1.Reaction.LastFailureReason != domain.BlockReactionFailureAnalyzerUnavailable {
		t.Fatalf("expected retryable_failure -> received, got %+v", f1)
	}

	s2 := mustStartBlockReaction(t, b.Store, binding, ver, f1.Reaction, "h1")
	if err := b.RecoverBlockReactions(t.Context()); err != nil {
		t.Fatal(err)
	}
	afterRec, err := b.GetBlockReactionPage(t.Context(), r.ID, BlockReactionDetailQuery{})
	if err != nil || afterRec.Reaction.State != domain.BlockReactionStateUnknown || afterRec.Reaction.UnknownReason != domain.BlockReactionUnknownDaemonRestart {
		t.Fatalf("expected unknown(daemon_restart) after recovery, got %+v err=%v", afterRec, err)
	}
	if _, err := b.RecordBlockReactionAttempt(t.Context(), binding.ID, ver, r.ID, s2.Attempt.ID, uuid.NewV4().String(), RecordBlockReactionAttemptInput{
		Outcome: domain.BlockReactionAttemptUnknown, UnknownReason: domain.BlockReactionUnknownTimeout,
	}); err == nil {
		t.Fatal("expected stale pre-restart attempt completion to fail")
	}

	requeued := mustResolveBlockReaction(t, b.Store, r.ID, afterRec.Reaction.Version, domain.BlockReactionResolveReceived)
	if requeued.State != domain.BlockReactionStateReceived || requeued.Resolution != domain.BlockReactionResolveReceived {
		t.Fatalf("expected resolved received, got %+v", requeued)
	}
	s3 := mustStartBlockReaction(t, b.Store, binding, ver, requeued, "h2")
	fenced := mustResolveBlockReaction(t, b.Store, r.ID, s3.Reaction.Version, domain.BlockReactionResolveUnknown)
	if fenced.State != domain.BlockReactionStateUnknown || fenced.UnknownReason != domain.BlockReactionUnknownAbandonedAttempt {
		t.Fatalf("expected fenced unknown(abandoned_attempt), got %+v", fenced)
	}
	assertRevocationFencingAndRebind(t, b, reqID, binding, ver, r.ID)
}
