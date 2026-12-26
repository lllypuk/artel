package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const handoffFactProfileKey = "profile-handoff-fact"

type handoffFactFixture struct {
	t             *testing.T
	s             *Store
	projectID     string
	requestID     string
	cardID        string
	branch        string
	startHead     string
	headRevision  string
	repoCommonDir string
	worktreePath  string
	claim         *ACPAssignment
	moveKey       string
	moveBody      []byte
}

func handoffFactInsertMessage(t *testing.T, s *Store, requestID, author, recipient, text, createdAt string) int64 {
	t.Helper()
	id := uuid.NewV4().String()
	record := domain.ChannelMessage{ID: id, RequestID: requestID, Author: author, Recipient: recipient, Text: text, CreatedAt: createdAt}
	raw, err := json.Marshal(record)
	handoffNoErr(t, err)
	res, err := s.db.ExecContext(t.Context(), "INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", string(raw), id, requestID)
	handoffNoErr(t, err)
	rowid, err := res.LastInsertId()
	handoffNoErr(t, err)
	return rowid
}

func newHandoffFactBase(t *testing.T) *handoffFactFixture {
	t.Helper()
	return newHandoffFactBaseOn(t, openTest(t))
}

func newHandoffFactBaseOn(t *testing.T, s *Store) *handoffFactFixture {
	t.Helper()
	p := mustCreateProject(t, s, "handoff-fact")
	req := mustCreateWorkRequest(t, s, p.ID, "handoff fact request")
	b := workBoard{t, s, p.ID}
	coord := b.start(req.ID, domain.Coordinator)
	b.act(req.ID, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(req.ID, domain.Coordinator, "", "add-card", RequestInput{Title: "handoff fact card"})
	b.end(coord)

	branch := RequestWorkspaceBranchPrefix + req.ID
	repoCommon := filepath.Join(p.RootPath, ".git")
	worktreePath := filepath.Join(t.TempDir(), "wt-"+req.ID)
	_, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   p.RootPath,
		RepoCommonDir: repoCommon,
		BaseRevision:  handoffTestHeadA,
		Branch:        branch,
		WorktreePath:  worktreePath,
		State:         RequestWorkspaceBinding,
	})
	handoffNoErr(t, err)
	_, err = s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1",
		WorktreeIno: "2",
		GitFileDev:  "3",
		GitFileIno:  "4",
		AdminGitDir: filepath.Join(t.TempDir(), "admin"),
		AdminMarker: uuid.NewV4().String(),
	})
	handoffNoErr(t, err)
	_, err = s.CreateProjectACPBinding(t.Context(), Mutation{
		Key:    uuid.NewV4().String(),
		Method: "POST",
		Path:   "/v1/projects/bind",
		Hash:   "handoff-fact-binding",
	}, domain.ProjectACPBinding{
		ProjectID:             p.ID,
		CanonicalRoot:         p.RootPath,
		RepoCommonDir:         repoCommon,
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord-handoff", Version: strings.Repeat("a", 64)},
		Developer:             domain.ProfileRef{Name: "dev-handoff", Version: strings.Repeat("b", 64)},
		Review:                &domain.ProfileRef{Name: "rev-handoff", Version: strings.Repeat("c", 64)},
		MaxConcurrentRequests: 1,
	})
	handoffNoErr(t, err)
	return &handoffFactFixture{
		t:             t,
		s:             s,
		projectID:     p.ID,
		requestID:     req.ID,
		cardID:        cardID,
		branch:        branch,
		startHead:     handoffTestHeadA,
		headRevision:  handoffTestHeadB,
		repoCommonDir: repoCommon,
		worktreePath:  worktreePath,
	}
}

func (f *handoffFactFixture) startVerified(t *testing.T) *ACPAssignment {
	t.Helper()
	claim, err := f.s.ClaimACP(t.Context(), f.projectID)
	if err != nil || claim == nil || claim.RequestID != f.requestID || claim.Participant != f.cardID {
		t.Fatalf("claim developer failed: claim=%+v err=%v want request=%s card=%s", claim, err, f.requestID, f.cardID)
	}
	handoffNoErr(t, f.s.StartACPPromptWithMeta(t.Context(), claim, "sess-"+claim.Claim, handoffFactProfileKey, ACPTurnStart{
		VerifiedBranch: handoffStringPtr(f.branch),
		VerifiedHead:   handoffStringPtr(f.startHead),
	}))
	f.claim = claim
	return claim
}

func (f *handoffFactFixture) startUnverified(t *testing.T) *ACPAssignment {
	t.Helper()
	claim, err := f.s.ClaimACP(t.Context(), f.projectID)
	if err != nil || claim == nil || claim.RequestID != f.requestID || claim.Participant != f.cardID {
		t.Fatalf("claim developer failed: claim=%+v err=%v want request=%s card=%s", claim, err, f.requestID, f.cardID)
	}
	handoffNoErr(t, f.s.StartACPPromptWithMeta(t.Context(), claim, "sess-"+claim.Claim, handoffFactProfileKey, ACPTurnStart{}))
	f.claim = claim
	return claim
}

func (f *handoffFactFixture) moveWithClaim(t *testing.T) {
	t.Helper()
	key := uuid.NewV4().String()
	res, err := f.s.MutateRequest(t.Context(), RequestTarget{
		RequestID: f.requestID,
		Actor:     f.cardID,
		CardID:    f.cardID,
		Action:    "move",
		Claim:     f.claim.Claim,
	}, key, RequestInput{ExpectedVersion: 1, State: "development"})
	handoffNoErr(t, err)
	f.moveKey = key
	f.moveBody = res.Body
}

func newHandoffFactFixture(t *testing.T) *handoffFactFixture {
	t.Helper()
	f := newHandoffFactBase(t)
	f.startVerified(t)
	f.moveWithClaim(t)
	return f
}

func (f *handoffFactFixture) validObs() ACPTurnFinish {
	return ACPTurnFinish{
		PromptFinished:   true,
		StopReason:       handoffStringPtr("end_turn"),
		HandoffClearance: HandoffClearanceUnknown,
		ProfileKey:       handoffFactProfileKey,
		HandoffEvidence: &ACPHandoffFinishEvidence{
			Branch:               f.branch,
			StartHead:            f.startHead,
			HeadRevision:         f.headRevision,
			CleanTree:            true,
			StartHeadIsAncestor:  true,
			VerifiedUnderTipLock: true,
		},
	}
}

func handoffFactReceiptKey(f *handoffFactFixture) string {
	return acpHandoffFactReceiptKey(f.claim.Claim, acpHandoffFactOperation)
}

func handoffFactServerMessageCount(t *testing.T, s *Store, reqID, author, recipient string) int {
	t.Helper()
	return handoffCount(t, s, `SELECT count(*) FROM request_channel
 WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?
 AND json_extract(record,'$.text') LIKE 'Server-side handoff recovery:%'`, reqID, author, recipient)
}

func assertHandoffFactAbsent(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM acp_handoff_fact_messages WHERE claim_id=?", f.claim.Claim)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM acp_handoff_fact_messages WHERE request_id=?", f.requestID)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM mutation_receipts WHERE key=?", handoffFactReceiptKey(f))
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM mutation_receipts WHERE path=?", acpHandoffFactOperation)
	if n := handoffFactServerMessageCount(t, f.s, f.requestID, f.cardID, domain.Coordinator); n != 0 {
		t.Fatalf("unexpected server handoff fact messages = %d, want 0", n)
	}
}

func assertHandoffFactBlocked(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	assertHandoffFactAbsent(t, f)
	var phase, claim string
	var handedOff int
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(),
		"SELECT phase,claim,handed_off FROM acp_assignments WHERE request_id=? AND participant=?",
		f.requestID, f.cardID).Scan(&phase, &claim, &handedOff))
	if phase != "blocked" || claim != "" || handedOff != 0 {
		t.Fatalf("assignment after old block = phase=%q claim=%q handed_off=%d, want blocked/''/0", phase, claim, handedOff)
	}
	turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
	handoffNoErr(t, err)
	if turn.Status != "closed" || turn.Blocked != true || turn.Outcome == nil || *turn.Outcome != "stalled" ||
		turn.FailureKind == nil || *turn.FailureKind != "no_handoff" {
		t.Fatalf("turn after old block = %+v, want stalled/no_handoff blocked", turn)
	}
	if n := countWorkBlockedEvents(t, f.s, f.requestID); n != 1 {
		t.Fatalf("work_blocked events = %d, want 1", n)
	}
	if notices := arteldBlockNotices(t, f.s, f.requestID); len(notices) != 1 {
		t.Fatalf("block notices = %+v, want 1", notices)
	}
}

func assertNoHandoffFactSideEffects(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if n := countWorkBlockedEvents(t, s, reqID); n != 0 {
		t.Fatalf("work_blocked events = %d, want 0", n)
	}
	if notices := arteldBlockNotices(t, s, reqID); len(notices) != 0 {
		t.Fatalf("unexpected block notices: %+v", notices)
	}
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM request_notifications WHERE request_id=?", reqID)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM request_callbacks WHERE request_id=?", reqID)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM block_reactions WHERE request_id=?", reqID)
}

func assertHandoffFactRecorded(t *testing.T, f *handoffFactFixture) domain.ChannelMessage {
	t.Helper()
	key := handoffFactReceiptKey(f)
	if !observerUUID(key) {
		t.Fatalf("deterministic handoff fact receipt key %q is not a canonical UUID", key)
	}
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM acp_handoff_fact_messages WHERE claim_id=? AND request_id=? AND participant=? AND receipt_key=? AND start_head=? AND head_revision=?",
		f.claim.Claim, f.requestID, f.cardID, key, f.startHead, f.headRevision)
	var msgID, markerStart, markerHead, createdAt string
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), `SELECT message_id,start_head,head_revision,created_at
 FROM acp_handoff_fact_messages WHERE claim_id=?`, f.claim.Claim).Scan(&msgID, &markerStart, &markerHead, &createdAt))
	if markerStart != f.startHead || markerHead != f.headRevision || createdAt == "" {
		t.Fatalf("unexpected marker row: message=%q start=%q head=%q created=%q", msgID, markerStart, markerHead, createdAt)
	}
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=? AND method='ACP' AND path=? AND status=200", key, acpHandoffFactOperation)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", key)

	var raw []byte
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), `SELECT record FROM request_channel
 WHERE id=?`, msgID).Scan(&raw))
	var msg domain.ChannelMessage
	handoffNoErr(t, json.Unmarshal(raw, &msg))
	wantText := acpHandoffFactMessageText(f.cardID, f.headRevision)
	if msg.ID != msgID || msg.RequestID != f.requestID || msg.Author != f.cardID || msg.Recipient != domain.Coordinator ||
		msg.Text != wantText || msg.CreatedAt != createdAt {
		t.Fatalf("unexpected server fact message: %+v (want text %q)", msg, wantText)
	}
	for _, forbidden := range []string{"tests passed", "ready for review", "accepted", "command"} {
		if strings.Contains(strings.ToLower(msg.Text), forbidden) {
			t.Fatalf("server fact message contains forbidden claim %q: %q", forbidden, msg.Text)
		}
	}
	if !strings.Contains(msg.Text, "Server-side handoff recovery") || !strings.Contains(msg.Text, "development") ||
		!strings.Contains(msg.Text, f.headRevision) || !strings.Contains(msg.Text, "Inspect existing") {
		t.Fatalf("server fact template missing required facts: %q", msg.Text)
	}
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM request_channel WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?",
		f.requestID, f.cardID, domain.Coordinator)
	return msg
}

// Observable failure: a verified end_turn with both server-side facts could
// omit the coordinator fact message, duplicate it, wake the developer, mutate
// the card, or emit block side effects instead of completing the turn.
type handoffFactPositiveCase struct {
	name      string
	head      string
	clearance string
}

func handoffFactCardRaw(t *testing.T, f *handoffFactFixture) []byte {
	t.Helper()
	var raw []byte
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), "SELECT record FROM request_cards WHERE request_id=? AND id=?", f.requestID, f.cardID).Scan(&raw))
	return raw
}

func assertHandoffFactPositiveCounts(t *testing.T, f *handoffFactFixture, beforeTurns int) {
	t.Helper()
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE claim=?", f.claim.Claim)
	handoffExpectCount(t, f.s, beforeTurns, "SELECT count(*) FROM acp_turns WHERE request_id=?", f.requestID)
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM request_transitions WHERE request_id=? AND card_id=?", f.requestID, f.cardID)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM request_reviews WHERE request_id=?", f.requestID)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM request_decisions WHERE request_id=?", f.requestID)
	assertNoHandoffFactSideEffects(t, f.s, f.requestID)
}

func assertHandoffFactPositiveTurn(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
	handoffNoErr(t, err)
	if turn.Status != "closed" || turn.Outcome == nil || *turn.Outcome != "completed" || turn.FailureKind != nil ||
		turn.HandedOff != 1 || turn.Blocked || turn.StopReason == nil || *turn.StopReason != "end_turn" {
		t.Fatalf("turn after positive fact = %+v, want completed/handed_off=1/blocked=0", turn)
	}
}

func assertHandoffFactPositiveDeveloper(t *testing.T, f *handoffFactFixture, devWake, devConsumed int, devDirected bool) {
	t.Helper()
	var phase, claim string
	var handedOff int
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(),
		"SELECT phase,claim,handed_off FROM acp_assignments WHERE request_id=? AND participant=?",
		f.requestID, f.cardID).Scan(&phase, &claim, &handedOff))
	if phase != "idle" || claim != "" || handedOff != 0 {
		t.Fatalf("developer assignment after fact = phase=%q claim=%q handed_off=%d", phase, claim, handedOff)
	}
	wake, consumed, directed, _ := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	if wake != devWake || consumed != devConsumed || directed != devDirected {
		t.Fatalf("developer wake changed: after=(%d,%d,%v) before=(%d,%d,%v)", wake, consumed, directed, devWake, devConsumed, devDirected)
	}
}

func assertHandoffFactPositiveCoordinator(t *testing.T, f *handoffFactFixture, coordWake, coordConsumed int) {
	t.Helper()
	cw, cc, cd, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	if cw != coordWake || cc != coordConsumed || !cd {
		t.Fatalf("coordinator schedule = (%d,%d,directed=%v), want wake/consumed (%d,%d) preserved and directed=true",
			cw, cc, cd, coordWake, coordConsumed)
	}
}

func assertHandoffFactPositiveCard(t *testing.T, f *handoffFactFixture, cardBefore []byte) {
	t.Helper()
	cardRaw := handoffFactCardRaw(t, f)
	if string(cardRaw) != string(cardBefore) {
		t.Fatalf("card record changed after fact: before=%s after=%s", cardBefore, cardRaw)
	}
	var card domain.RequestCard
	handoffNoErr(t, json.Unmarshal(cardRaw, &card))
	if card.State != "development" || card.Version != 2 || card.Revision != "" {
		t.Fatalf("card changed after fact: %+v", card)
	}
}

func assertHandoffFactPositiveCredentialAndNextClaim(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	_, err := f.s.MutateRequest(t.Context(), RequestTarget{
		RequestID: f.requestID, Actor: f.cardID, CardID: f.cardID, Action: "move", Claim: f.claim.Claim,
	}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 2, State: "review", Revision: handoffTestHeadB})
	assertDomainErrCode(t, err, "unauthorized")
	next, err := f.s.ClaimACP(t.Context(), f.projectID)
	handoffNoErr(t, err)
	if next == nil || next.RequestID != f.requestID || next.Participant != domain.Coordinator {
		t.Fatalf("next claim = %+v, want coordinator only", next)
	}
	handoffNoErr(t, f.s.ReleaseACPSetup(t.Context(), next, handoffFactProfileKey, ACPTurnStart{}))
}

func runHandoffFactPositiveCase(t *testing.T, tc handoffFactPositiveCase) {
	t.Helper()
	f := newHandoffFactFixture(t)
	f.headRevision = tc.head
	obs := f.validObs()
	obs.HandoffClearance = tc.clearance
	beforeTurns := handoffCount(t, f.s, "SELECT count(*) FROM acp_turns WHERE request_id=?", f.requestID)
	cardBefore := handoffFactCardRaw(t, f)
	coordWake, coordConsumed, _, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	devWake, devConsumed, devDirected, _ := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
	assertHandoffFactRecorded(t, f)
	assertHandoffFactPositiveCounts(t, f, beforeTurns)
	assertHandoffFactPositiveTurn(t, f)
	assertHandoffFactPositiveDeveloper(t, f, devWake, devConsumed, devDirected)
	assertHandoffFactPositiveCoordinator(t, f, coordWake, coordConsumed)
	assertHandoffFactPositiveCard(t, f, cardBefore)
	assertHandoffFactPositiveCredentialAndNextClaim(t, f)
}

// Observable failure: a verified end_turn with both server-side facts could
// omit the coordinator fact message, duplicate it, wake the developer, mutate
// the card, or emit block side effects instead of completing the turn.
func TestHandoffRecoveryRecordsServerFactOnVerifiedEndTurn(t *testing.T) {
	for _, tc := range []handoffFactPositiveCase{
		{name: "unknown_clearance_sha1_head", head: handoffTestHeadB, clearance: HandoffClearanceUnknown},
		{name: "clear_clearance_sha256_head", head: strings.Repeat("c", 64), clearance: HandoffClearanceClear},
		{name: "empty_clearance_defaults_unknown", head: handoffTestHeadB, clearance: ""},
	} {
		t.Run(tc.name, func(t *testing.T) { runHandoffFactPositiveCase(t, tc) })
	}
}

func handoffFactAssignmentState(t *testing.T, s *Store, reqID, participant string) (wake, consumed int, directed bool, phase string) {
	t.Helper()
	if err := s.db.QueryRowContext(t.Context(),
		"SELECT wake,consumed,directed,phase FROM acp_assignments WHERE request_id=? AND participant=?",
		reqID, participant).Scan(&wake, &consumed, &directed, &phase); err != nil {
		t.Fatal(err)
	}
	return wake, consumed, directed, phase
}

func assertHandoffFactAssignmentBlocked(t *testing.T, f *handoffFactFixture) {
	t.Helper()
	assertHandoffFactAbsent(t, f)
	var phase, claim string
	var handedOff int
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(),
		"SELECT phase,claim,handed_off FROM acp_assignments WHERE request_id=? AND participant=?",
		f.requestID, f.cardID).Scan(&phase, &claim, &handedOff))
	if phase != "blocked" || claim != "" || handedOff != 0 {
		t.Fatalf("assignment = phase=%q claim=%q handed_off=%d, want blocked/''/0", phase, claim, handedOff)
	}
}

// Observable failure: denied clearance, adapter failures, setup reasons, an
// explicit recovery pass, or missing end_turn confirmation could still publish
// a server handoff fact or suppress the old block path.
func TestHandoffRecoveryExcludesDeniedAndUncertainOutcomes(t *testing.T) {
	t.Run("denied_clearance_keeps_old_block", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.HandoffClearance = HandoffClearanceDenied
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("invalid_clearance_value_keeps_old_block", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.HandoffClearance = "maybe"
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("veto_clearance_keeps_old_block", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.HandoffClearance = HandoffClearanceVeto
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
		assertHandoffFactBlocked(t, f)
	})
	for _, tc := range []struct {
		name string
		obs  ACPTurnFinish
	}{
		{name: "failure_kind_timeout", obs: ACPTurnFinish{FailureKind: "timeout", PromptFinished: true, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("end_turn")}},
		{name: "failure_kind_rpc_error", obs: ACPTurnFinish{FailureKind: "rpc_error", PromptFinished: true, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("end_turn")}},
		{name: "failure_kind_wire_error", obs: ACPTurnFinish{FailureKind: "wire_error", PromptFinished: true, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("end_turn")}},
		{name: "stop_reason_refusal", obs: ACPTurnFinish{PromptFinished: true, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("refusal")}},
		{name: "stop_reason_max_tokens", obs: ACPTurnFinish{PromptFinished: true, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("max_tokens")}},
		{name: "stop_reason_missing", obs: ACPTurnFinish{PromptFinished: true, HandoffClearance: HandoffClearanceUnknown}},
		{name: "prompt_not_finished", obs: ACPTurnFinish{PromptFinished: false, HandoffClearance: HandoffClearanceUnknown, StopReason: handoffStringPtr("end_turn")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffFactFixture(t)
			obs := f.validObs()
			obs.FailureKind = tc.obs.FailureKind
			obs.PromptFinished = tc.obs.PromptFinished
			obs.StopReason = tc.obs.StopReason
			handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
			assertHandoffFactBlocked(t, f)
		})
	}
	t.Run("setup_reason_blocks_without_fact", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.FailureKind = "rpc_error"
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "rpc failed", obs))
		assertHandoffFactAssignmentBlocked(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "interrupted" || turn.HandedOff != 0 {
			t.Fatalf("turn = %+v, want interrupted without handoff", turn)
		}
	})
	t.Run("timeout_with_setup_reason_blocks_without_fact", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.FailureKind = "timeout"
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "ACP turn timed out", obs))
		assertHandoffFactAssignmentBlocked(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "timeout" || !turn.Blocked {
			t.Fatalf("turn = %+v, want timeout blocked", turn)
		}
	})
	t.Run("is_recovery_never_uses_fact", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		obs := f.validObs()
		obs.IsRecovery = true
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, unknownACP, obs))
		assertHandoffFactAssignmentBlocked(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "interrupted" || turn.FailureKind == nil || *turn.FailureKind != "daemon_restart" {
			t.Fatalf("turn = %+v, want interrupted/daemon_restart", turn)
		}
	})
	t.Run("canceled_context_writes_nothing", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := f.s.FinishACPWithObservation(ctx, f.claim, "", f.validObs()); err == nil {
			t.Fatal("canceled context unexpectedly finished turn")
		}
		assertHandoffFactAbsent(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Status != "open" || turn.Blocked {
			t.Fatalf("turn after canceled finish = %+v, want open", turn)
		}
	})
}

// Observable failure: simplified FinishACP without observation, missing or
// stale caller evidence, or only one of the two facts could enable the server
// handoff fact message.
func TestHandoffRecoveryRequiresObservationEvidenceAndBothFacts(t *testing.T) {
	t.Run("simplified_finish_without_observation", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		handoffNoErr(t, f.s.FinishACP(t.Context(), f.claim, ""))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("missing_snapshot_from_unverified_start", func(t *testing.T) {
		f := newHandoffFactBase(t)
		f.startUnverified(t)
		f.moveWithClaim(t)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("deleted_start_snapshot", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		mustExecStore(t, f.s, "DELETE FROM acp_turn_starts WHERE claim_id=?", f.claim.Claim)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("no_development_move_receipt", func(t *testing.T) {
		f := newHandoffFactBase(t)
		f.startVerified(t)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("manual_move_without_claim_link", func(t *testing.T) {
		f := newHandoffFactBase(t)
		f.startVerified(t)
		res, err := f.s.MutateRequest(t.Context(), RequestTarget{
			RequestID: f.requestID,
			Actor:     f.cardID,
			CardID:    f.cardID,
			Action:    "move",
		}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 1, State: "development"})
		handoffNoErr(t, err)
		var card domain.RequestCard
		handoffNoErr(t, json.Unmarshal(res.Body, &card))
		if card.State != "development" {
			t.Fatalf("manual move result = %+v", card)
		}
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
	})
	evidenceCases := []struct {
		name   string
		mutate func(f *handoffFactFixture, obs *ACPTurnFinish)
	}{
		{name: "nil_evidence", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence = nil }},
		{name: "dirty_tree", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.CleanTree = false }},
		{name: "start_not_ancestor", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.StartHeadIsAncestor = false }},
		{name: "not_verified_under_tip_lock", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.VerifiedUnderTipLock = false }},
		{name: "branch_mismatch", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.Branch = "other/branch" }},
		{name: "head_equals_start", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.HeadRevision = f.startHead }},
		{name: "invalid_head", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.HandoffEvidence.HeadRevision = "short" }},
		{name: "start_head_mismatch_snapshot", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) {
			obs.HandoffEvidence.StartHead = strings.Repeat("d", 40)
		}},
		{name: "profile_key_mismatch", mutate: func(f *handoffFactFixture, obs *ACPTurnFinish) { obs.ProfileKey = "other-profile" }},
	}
	for _, tc := range evidenceCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffFactFixture(t)
			obs := f.validObs()
			tc.mutate(f, &obs)
			handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", obs))
			assertHandoffFactBlocked(t, f)
		})
	}
}

// Observable failure: partial handoffs (handed_off=1/2) could trigger a second
// server-side fact message or overwrite existing handoff behavior.
func TestHandoffRecoveryExcludesPartialHandoffs(t *testing.T) {
	t.Run("handed_off_one_existing_message", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		_, err := f.s.MutateRequest(t.Context(), RequestTarget{
			RequestID: f.requestID,
			Actor:     f.cardID,
			Action:    "message",
			Claim:     f.claim.Claim,
		}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "developer interim handoff"})
		handoffNoErr(t, err)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactAbsent(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "completed" || turn.HandedOff != 1 || turn.Blocked {
			t.Fatalf("turn = %+v, want completed/handed_off=1", turn)
		}
		handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM request_channel WHERE request_id=? AND json_extract(record,'$.recipient')=?", f.requestID, domain.Coordinator)
		handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM request_channel WHERE request_id=? AND json_extract(record,'$.text')='developer interim handoff'", f.requestID)
	})
	t.Run("handed_off_two", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		mustExecStore(t, f.s, "UPDATE acp_assignments SET handed_off=2 WHERE request_id=? AND participant=? AND claim=?", f.requestID, f.cardID, f.claim.Claim)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactAbsent(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "completed" || turn.HandedOff != 2 || turn.Blocked {
			t.Fatalf("turn = %+v, want completed/handed_off=2", turn)
		}
	})
}

// Observable failure: a manual, foreign, corrupt, replayed, or stale move
// receipt could be accepted as proof that this claim moved its own card into
// development.
func TestHandoffRecoveryRejectsInvalidOrForeignDevelopmentReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *handoffFactFixture)
	}{
		{name: "link_belongs_to_other_participant", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE acp_claim_receipts SET participant=? WHERE receipt_key=?", domain.Coordinator, f.moveKey)
		}},
		{name: "link_belongs_to_other_claim", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE acp_claim_receipts SET claim=? WHERE receipt_key=?", uuid.NewV4().String(), f.moveKey)
		}},
		{name: "receipt_path_not_move", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE mutation_receipts SET path='message' WHERE key=?", f.moveKey)
		}},
		{name: "receipt_body_not_json", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE mutation_receipts SET body=? WHERE key=?", []byte("not-json"), f.moveKey)
		}},
		{name: "receipt_body_not_development", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE mutation_receipts SET body=json_set(CAST(body AS TEXT),'$.state','review') WHERE key=?`, f.moveKey)
		}},
		{name: "transition_author_foreign", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE request_transitions SET record=json_set(record,'$.Author',?) WHERE request_id=? AND card_id=?`, domain.Coordinator, f.requestID, f.cardID)
		}},
		{name: "transition_from_not_planned", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE request_transitions SET record=json_set(record,'$.From','development') WHERE request_id=? AND card_id=?`, f.requestID, f.cardID)
		}},
		{name: "transition_missing", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "DELETE FROM request_transitions WHERE request_id=? AND card_id=?", f.requestID, f.cardID)
		}},
		{name: "card_developer_foreign", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE request_cards SET record=json_set(record,'$.developer',?) WHERE request_id=? AND id=?`, domain.Coordinator, f.requestID, f.cardID)
		}},
		{name: "card_changed_after_receipt", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE request_cards SET record=json_set(record,'$.version',3) WHERE request_id=? AND id=?`, f.requestID, f.cardID)
		}},
		{name: "dependency_invalidation_after_receipt", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE request_cards SET record=json_set(record,'$.version',3) WHERE request_id=? AND id=?`, f.requestID, f.cardID)
			tr := domain.CardTransition{
				RequestID: f.requestID,
				CardID:    f.cardID,
				From:      "development",
				To:        "development",
				Action:    domain.CardTransitionActionDependencyInvalidated,
				Revision:  "",
				Version:   3,
				Author:    domain.Coordinator,
				Reason:    "dependency changed",
				CreatedAt: "2026-12-25T10:05:00Z",
			}
			raw, err := json.Marshal(tr)
			handoffNoErr(t, err)
			mustExecStore(t, f.s, "INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", string(raw), f.requestID, f.cardID)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffFactFixture(t)
			tc.mutate(t, f)
			handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
			assertHandoffFactBlocked(t, f)
		})
	}
}

// Observable failure: owner intervention must be decided by channel insertion
// order around the verified start mark, while colleague messages or messages
// to other recipients must not block the server fact.
func TestHandoffRecoveryOwnerInterventionUsesChannelInsertionOrder(t *testing.T) {
	t.Run("owner_message_after_start_blocks_with_older_timestamp", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		handoffFactInsertMessage(t, f.s, f.requestID, domain.RequestOwner, f.cardID, "owner direction during turn", "2020-01-01T00:00:00Z")
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
		handoffExpectCount(t, f.s, 1, `SELECT count(*) FROM request_channel
 WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?`, f.requestID, domain.RequestOwner, f.cardID)
	})
	t.Run("owner_message_after_start_preserves_directed", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		_, err := f.s.MutateRequest(t.Context(), RequestTarget{RequestID: f.requestID, Actor: domain.RequestOwner, Action: "message"},
			uuid.NewV4().String(), RequestInput{Recipient: f.cardID, Text: "owner direction during turn"})
		handoffNoErr(t, err)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
		_, _, directed, phase := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
		if !directed || phase != "blocked" {
			t.Fatalf("owner directed intervention = directed=%v phase=%q, want directed=true blocked", directed, phase)
		}
		var claim string
		handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), "SELECT claim FROM acp_assignments WHERE request_id=? AND participant=?", f.requestID, f.cardID).Scan(&claim))
		if claim != "" {
			t.Fatalf("claim after block = %q, want ''", claim)
		}
	})
	t.Run("owner_message_before_start_does_not_block", func(t *testing.T) {
		f := newHandoffFactBase(t)
		handoffFactInsertMessage(t, f.s, f.requestID, domain.RequestOwner, f.cardID, "owner direction before start", "2030-01-01T00:00:00Z")
		f.startVerified(t)
		f.moveWithClaim(t)
		var mark int64
		handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), "SELECT owner_channel_mark FROM acp_turn_starts WHERE claim_id=?", f.claim.Claim).Scan(&mark))
		if mark <= 0 {
			t.Fatalf("start snapshot missing owner mark: %d", mark)
		}
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactRecorded(t, f)
	})
	t.Run("owner_message_replay_after_start_does_not_block", func(t *testing.T) {
		f := newHandoffFactBase(t)
		key := uuid.NewV4().String()
		target := RequestTarget{RequestID: f.requestID, Actor: domain.RequestOwner, Action: "message"}
		in := RequestInput{Recipient: f.cardID, Text: "owner direction before start"}
		first, err := f.s.MutateRequest(t.Context(), target, key, in)
		handoffNoErr(t, err)
		f.startVerified(t)
		f.moveWithClaim(t)
		replayed, err := f.s.MutateRequest(t.Context(), target, key, in)
		handoffNoErr(t, err)
		if string(replayed.Body) != string(first.Body) {
			t.Fatal("owner message replay body changed")
		}
		handoffExpectCount(t, f.s, 1, `SELECT count(*) FROM request_channel
 WHERE request_id=? AND json_extract(record,'$.author')=? AND json_extract(record,'$.recipient')=?`, f.requestID, domain.RequestOwner, f.cardID)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactRecorded(t, f)
	})
	t.Run("colleague_and_other_recipient_messages_do_not_block", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		handoffFactInsertMessage(t, f.s, f.requestID, domain.Coordinator, f.cardID, "colleague question", "2030-01-01T00:00:00Z")
		handoffFactInsertMessage(t, f.s, f.requestID, domain.RequestOwner, domain.Coordinator, "owner to coordinator", "2030-01-01T00:00:00Z")
		handoffFactInsertMessage(t, f.s, f.requestID, f.cardID, domain.RequestOwner, "developer to owner", "2030-01-01T00:00:00Z")
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactRecorded(t, f)
	})
}

func handoffInsertPendingReview(t *testing.T, s *Store, requestID string) {
	t.Helper()
	id := uuid.NewV4().String()
	mustExecStore(t, s, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,retry_of,claim,record
) VALUES(?,?,1,1,?,?,?,'pending',?,?,'[]','verified','','','{}')`,
		id, requestID, "task-"+id, "run-"+id, "revmux-handoff", handoffTestHeadA, handoffTestHeadB)
}

// Observable failure: a closed request, archived project, active review, or
// changed binding/profile/workspace/card must not publish a stale server
// handoff fact message instead of the previous block or reconcile path.
func TestHandoffRecoveryRejectsChangedRequestBindingProfileAndCard(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *handoffFactFixture)
	}{
		{name: "closed_request", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, `UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?`, f.requestID)
		}},
		{name: "archived_project", mutate: func(t *testing.T, f *handoffFactFixture) {
			archiveStoreProject(t, f.s, f.projectID)
		}},
		{name: "active_review", mutate: func(t *testing.T, f *handoffFactFixture) {
			handoffInsertPendingReview(t, f.s, f.requestID)
		}},
		{name: "project_root_changed", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE projects SET root_path=? WHERE id=?", filepath.Join(t.TempDir(), "moved-root"), f.projectID)
		}},
		{name: "binding_canonical_root_changed", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE project_acp_bindings SET canonical_root=? WHERE project_id=?", filepath.Join(t.TempDir(), "other-root"), f.projectID)
		}},
		{name: "binding_repo_changed", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE project_acp_bindings SET repo_common_dir=? WHERE project_id=?", filepath.Join(t.TempDir(), "other.git"), f.projectID)
		}},
		{name: "workspace_binding_changed", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE request_workspaces SET project_root=? WHERE request_id=?", filepath.Join(t.TempDir(), "other-ws-root"), f.requestID)
		}},
		{name: "profile_changed_on_assignment", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE acp_assignments SET profile_key='changed-profile' WHERE request_id=? AND participant=?", f.requestID, f.cardID)
		}},
		{name: "profile_changed_on_turn", mutate: func(t *testing.T, f *handoffFactFixture) {
			mustExecStore(t, f.s, "UPDATE acp_turns SET profile_key='changed-profile' WHERE claim_id=?", f.claim.Claim)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHandoffFactFixture(t)
			tc.mutate(t, f)
			handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
			assertHandoffFactBlocked(t, f)
		})
	}
	t.Run("card_moved_to_review_after_development_receipt", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		_, err := f.s.MutateRequest(t.Context(), RequestTarget{
			RequestID: f.requestID,
			Actor:     f.cardID,
			CardID:    f.cardID,
			Action:    "move",
			Claim:     f.claim.Claim,
		}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 2, State: "review", Revision: f.headRevision})
		handoffNoErr(t, err)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactAbsent(t, f)
		turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, err)
		if turn.Outcome == nil || *turn.Outcome != "completed" || turn.HandedOff != 2 || turn.Blocked {
			t.Fatalf("turn after review handoff = %+v, want completed/handed_off=2", turn)
		}
		handoffExpectCount(t, f.s, 2, "SELECT count(*) FROM request_transitions WHERE request_id=? AND card_id=?", f.requestID, f.cardID)
		if n := countWorkBlockedEvents(t, f.s, f.requestID); n != 0 {
			t.Fatalf("work_blocked events = %d, want 0", n)
		}
	})
}

// Observable failure: legacy or unknown request protocols could enter the
// review-flow-only server handoff path, or unknown protocols could mutate state.
func TestHandoffRecoveryRequiresReviewFlowProtocol(t *testing.T) {
	t.Run("legacy_request_excluded", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		setStoreRequestProtocol(t, f.s, f.requestID, domain.RequestProtocolLegacy)
		handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
		assertHandoffFactBlocked(t, f)
	})
	t.Run("unknown_protocol_conflicts_without_fact", func(t *testing.T) {
		f := newHandoffFactFixture(t)
		setStoreRequestProtocol(t, f.s, f.requestID, "review_flow_v99")
		err := f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs())
		assertDomainErrCode(t, err, "conflict")
		assertHandoffFactAbsent(t, f)
		turn, turnErr := f.s.ACPTurn(t.Context(), f.claim.Claim)
		handoffNoErr(t, turnErr)
		if turn.Status != "open" || turn.Phase != "running" || turn.Blocked {
			t.Fatalf("turn after unknown protocol finish = %+v, want open running", turn)
		}
		if n := countWorkBlockedEvents(t, f.s, f.requestID); n != 0 {
			t.Fatalf("work_blocked events = %d, want 0", n)
		}
	})
}

// Observable failure: RecoverACP could infer end_turn or duplicate a server
// handoff fact across repeated restart recovery of setup and running turns.

// Observable failure: repeated or concurrent finish, replay of an old mutation
// key, or daemon restart after commit could duplicate or lose the server fact.
// Observable failure: repeated finish or replay of an old mutation key could
// duplicate the server fact, change its message, or accept the old claim.
func TestHandoffRecoveryRepeatFinishAndReplayOldKey(t *testing.T) {
	f := newHandoffFactFixture(t)
	handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
	msg := assertHandoffFactRecorded(t, f)
	if err := f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()); err == nil {
		t.Fatal("repeated finish unexpectedly succeeded")
	}
	assertHandoffFactRecorded(t, f)
	replayed, err := f.s.MutateRequest(t.Context(), RequestTarget{
		RequestID: f.requestID, Actor: f.cardID, CardID: f.cardID, Action: "move",
	}, f.moveKey, RequestInput{ExpectedVersion: 1, State: "development"})
	handoffNoErr(t, err)
	if string(replayed.Body) != string(f.moveBody) {
		t.Fatal("old move receipt replay body changed")
	}
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", f.moveKey)
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM request_transitions WHERE request_id=? AND card_id=?", f.requestID, f.cardID)
	if _, err := f.s.MutateRequest(t.Context(), RequestTarget{
		RequestID: f.requestID, Actor: f.cardID, CardID: f.cardID, Action: "move", Claim: f.claim.Claim,
	}, f.moveKey, RequestInput{ExpectedVersion: 1, State: "development"}); err == nil {
		t.Fatal("old claim credential unexpectedly accepted after finish")
	}
	ackMsg := assertHandoffFactRecorded(t, f)
	if ackMsg.ID != msg.ID {
		t.Fatalf("server fact message changed after replay: %q != %q", ackMsg.ID, msg.ID)
	}
}

// Observable failure: two concurrent finish handlers for one claim could
// publish two server fact messages, receipts, or markers.
func TestHandoffRecoveryConcurrentFinishSingleFact(t *testing.T) {
	f := newHandoffFactFixture(t)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = f.s.FinishACPWithObservation(context.Background(), f.claim, "", f.validObs())
		}(i)
	}
	wg.Wait()
	nilCount := 0
	for _, err := range errs {
		if err == nil {
			nilCount++
		}
	}
	if nilCount != 1 {
		t.Fatalf("concurrent finish results = %v, want exactly one success", errs)
	}
	assertHandoffFactRecorded(t, f)
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM acp_handoff_fact_messages")
	handoffExpectCount(t, f.s, 1, "SELECT count(*) FROM mutation_receipts WHERE path=?", acpHandoffFactOperation)
}

// Observable failure: a committed server fact could disappear or be duplicated
// across daemon restart and repeated restart recovery.
func TestHandoffRecoveryCommitDurableAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff-fact-durable.sqlite")
	s, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	f := newHandoffFactBaseOn(t, s)
	f.startVerified(t)
	f.moveWithClaim(t)
	handoffNoErr(t, s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
	handoffNoErr(t, s.Close())
	reopened, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	f.s = reopened
	for range 2 {
		handoffNoErr(t, reopened.RecoverACP(t.Context()))
	}
	assertHandoffFactRecorded(t, f)
	handoffExpectCount(t, reopened, 1, "SELECT count(*) FROM acp_handoff_fact_messages")
	handoffExpectCount(t, reopened, 1, "SELECT count(*) FROM mutation_receipts WHERE path=?", acpHandoffFactOperation)
	if err := reopened.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()); err == nil {
		t.Fatal("finish after reopen unexpectedly succeeded")
	}
	assertHandoffFactRecorded(t, f)
}

// Observable failure: a failure after the fact writes but before commit could
// leave a persisted message, receipt, marker, schedule change, or fake end_turn
// in the recovered turn.
func TestHandoffRecoveryPreCommitFailureRollsBackAndRecovers(t *testing.T) {
	f := newHandoffFactFixture(t)
	coordWake, coordConsumed, coordDirected, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	mustExecStore(t, f.s, `CREATE TRIGGER fail_after_fact_update BEFORE UPDATE OF status ON acp_turns
 WHEN NEW.status='closed' BEGIN SELECT RAISE(ABORT,'fault'); END;`)
	if err := f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()); err == nil {
		t.Fatal("finish unexpectedly committed despite late turn failure")
	}
	assertHandoffFactAbsent(t, f)
	turn, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
	handoffNoErr(t, err)
	if turn.Status != "open" || turn.Phase != "running" || turn.Blocked || turn.HandedOff != 0 {
		t.Fatalf("turn after pre-commit failure = %+v, want open running", turn)
	}
	cw, cc, cd, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	if cw != coordWake || cc != coordConsumed || cd != coordDirected {
		t.Fatalf("coordinator schedule leaked before commit rollback: after=(%d,%d,%v) before=(%d,%d,%v)", cw, cc, cd, coordWake, coordConsumed, coordDirected)
	}
	if n := countWorkBlockedEvents(t, f.s, f.requestID); n != 0 {
		t.Fatalf("work_blocked events after failed commit = %d, want 0", n)
	}
	mustExecStore(t, f.s, "DROP TRIGGER fail_after_fact_update;")
	handoffNoErr(t, f.s.RecoverACP(t.Context()))
	handoffNoErr(t, f.s.RecoverACP(t.Context()))
	assertHandoffFactAssignmentBlocked(t, f)
	recovered, err := f.s.ACPTurn(t.Context(), f.claim.Claim)
	handoffNoErr(t, err)
	if recovered.Outcome == nil || *recovered.Outcome != "interrupted" || recovered.FailureKind == nil || *recovered.FailureKind != "daemon_restart" || !recovered.Blocked || recovered.HandedOff != 0 {
		t.Fatalf("turn after restart recovery = %+v, want interrupted/daemon_restart blocked", recovered)
	}
}

func assertHandoffFactWriteFailureFallback(t *testing.T, trigger string) {
	t.Helper()
	f := newHandoffFactFixture(t)
	coordWake, coordConsumed, coordDirected, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	devWake, devConsumed, devDirected, _ := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	mustExecStore(t, f.s, trigger)
	handoffNoErr(t, f.s.FinishACPWithObservation(t.Context(), f.claim, "", f.validObs()))
	assertHandoffFactBlocked(t, f)
	cw, cc, cd, _ := handoffFactAssignmentState(t, f.s, f.requestID, domain.Coordinator)
	if cw != coordWake || cc != coordConsumed || cd != coordDirected {
		t.Fatalf("coordinator schedule leaked after rollback: after=(%d,%d,%v) before=(%d,%d,%v)", cw, cc, cd, coordWake, coordConsumed, coordDirected)
	}
	dw, dc, dd, _ := handoffFactAssignmentState(t, f.s, f.requestID, f.cardID)
	if dw != devWake || dc != devConsumed || dd != devDirected {
		t.Fatalf("developer schedule leaked after rollback: after=(%d,%d,%v) before=(%d,%d,%v)", dw, dc, dd, devWake, devConsumed, devDirected)
	}
	handoffNoErr(t, f.s.RecoverACP(t.Context()))
	handoffNoErr(t, f.s.RecoverACP(t.Context()))
	assertHandoffFactAbsent(t, f)
	handoffExpectCount(t, f.s, 0, "SELECT count(*) FROM acp_handoff_fact_messages")
}

// Observable failure: if writing the message or marker fails, the transaction
// could commit partial fact state instead of falling back to the old block.
func TestHandoffRecoveryFactWriteFailureFallsBackToOldBlock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{name: "message_insert_fails", trigger: `CREATE TRIGGER fail_handoff_fact_message BEFORE INSERT ON request_channel
 WHEN json_extract(NEW.record,'$.recipient')='coordinator' BEGIN SELECT RAISE(ABORT,'fault'); END;`},
		{name: "marker_insert_fails", trigger: `CREATE TRIGGER fail_handoff_fact_marker BEFORE INSERT ON acp_handoff_fact_messages
 BEGIN SELECT RAISE(ABORT,'fault'); END;`},
	} {
		t.Run(tc.name, func(t *testing.T) { assertHandoffFactWriteFailureFallback(t, tc.trigger) })
	}
}

// Observable failure: scheduling the server fact message could unblock a
// blocked coordinator or create block notifications, callbacks, or reactions.

// Observable failure: the server fact operation receipt key could be random,
// non-canonical, or shared across claims or operation kinds.
