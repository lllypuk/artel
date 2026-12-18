package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustCreateEpicProject(t *testing.T, s *Store, name string) domain.Project {
	t.Helper()
	p := domain.Project{
		ID:        uuid.NewV4().String(),
		Name:      name,
		RootPath:  filepath.Join(t.TempDir(), name),
		Version:   1,
		CreatedAt: "2026-12-18T00:00:00Z",
		UpdatedAt: "2026-12-18T00:00:00Z",
	}
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: name}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		snap.Queues[p.ID] = []string{}
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "project.create", ProjectID: p.ID, Timestamp: p.CreatedAt, Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustCreateWorkRequest(t *testing.T, s *Store, projectID, goal, epicKey string) domain.Request {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID,
		Goal:      goal,
		EpicKey:   epicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func mustClaimAndStartParticipant(t *testing.T, s *Store, projectID, session string) *ACPAssignment {
	t.Helper()
	work, err := s.ClaimProjectWork(t.Context(), projectID, ProjectWorkClaimOptions{MaxConcurrent: 8})
	if err != nil || work == nil || work.Assignment == nil {
		t.Fatalf("ClaimProjectWork(%s): work=%+v err=%v", projectID, work, err)
	}
	if err := s.StartACPPrompt(t.Context(), work.Assignment, session, "profile-a"); err != nil {
		t.Fatalf("StartACPPrompt(%s): %v", work.Assignment.Participant, err)
	}
	return work.Assignment
}

func mustClaimAndStartTarget(t *testing.T, s *Store, projectID, requestID, participant, session string) *ACPAssignment {
	t.Helper()
	var held []*ACPAssignment
	for range 16 {
		work, err := s.ClaimProjectWork(t.Context(), projectID, ProjectWorkClaimOptions{MaxConcurrent: 16})
		if err != nil {
			t.Fatal(err)
		}
		if work == nil || work.Assignment == nil {
			break
		}
		if work.Assignment.RequestID == requestID && work.Assignment.Participant == participant {
			for _, other := range held {
				if err := s.ReleaseACPSetup(t.Context(), other, "profile-a", ACPTurnStart{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.StartACPPrompt(t.Context(), work.Assignment, session, "profile-a"); err != nil {
				t.Fatal(err)
			}
			return work.Assignment
		}
		held = append(held, work.Assignment)
	}
	for _, other := range held {
		_ = s.ReleaseACPSetup(t.Context(), other, "profile-a", ACPTurnStart{})
	}
	t.Fatalf("could not claim target (%s, %s) in project %s", requestID, participant, projectID)
	return nil
}

func mustPublishEpic(t *testing.T, s *Store, target RequestTarget, key, text string) (Result, domain.EpicChannelMessage) {
	t.Helper()
	res, err := s.PublishEpicChannelMessage(t.Context(), target, key, PublishEpicChannelInput{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	var msg domain.EpicChannelMessage
	if err := json.Unmarshal(res.Body, &msg); err != nil {
		t.Fatal(err)
	}
	return res, msg
}

func mustReadEpic(t *testing.T, s *Store, target RequestTarget, q EpicChannelQuery) domain.EpicChannelPage {
	t.Helper()
	page, err := s.ReadEpicChannel(t.Context(), target, q)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func mustAckEpic(t *testing.T, s *Store, target RequestTarget, key string, seq int64) (Result, domain.EpicChannelCursor) {
	t.Helper()
	res, err := s.AckEpicChannel(t.Context(), target, key, AckEpicChannelInput{ThroughSeq: seq})
	if err != nil {
		t.Fatal(err)
	}
	var cur domain.EpicChannelCursor
	if err := json.Unmarshal(res.Body, &cur); err != nil {
		t.Fatal(err)
	}
	return res, cur
}

func assertDomainErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var derr *domain.Error
	if !errors.As(err, &derr) || derr.Code != wantCode {
		t.Fatalf("got err=%v want domain.Error{Code:%q}", err, wantCode)
	}
}

type acpAssignmentSnapshot struct {
	requestID, participant, phase string
	wake, consumed, directed      int
	handedOff                     int
}

func snapshotACPAssignments(t *testing.T, s *Store) []acpAssignmentSnapshot {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), `SELECT request_id,participant,wake,consumed,directed,phase,handed_off
 FROM acp_assignments ORDER BY request_id,participant`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []acpAssignmentSnapshot
	for rows.Next() {
		var r acpAssignmentSnapshot
		if err := rows.Scan(&r.requestID, &r.participant, &r.wake, &r.consumed, &r.directed, &r.phase, &r.handedOff); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertEpicScopeIsolated(t *testing.T, s *Store, name string, claim *ACPAssignment, wantProj, wantEpic string) {
	t.Helper()
	target := RequestTarget{Actor: domain.Coordinator, RequestID: claim.RequestID, Claim: claim.Claim}
	page := mustReadEpic(t, s, target, EpicChannelQuery{Mode: domain.EpicChannelModeHistory})
	if len(page.Items) != 0 || page.EpicKey != wantEpic || page.ProjectID != wantProj {
		t.Fatalf("%s leaked items: %+v", name, page)
	}
	_, err := s.AckEpicChannel(t.Context(), target, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 1})
	assertDomainErrCode(t, err, "conflict")
	_, ownMsg := mustPublishEpic(t, s, target, uuid.NewV4().String(), "Scoped "+name)
	if ownMsg.Seq != 1 {
		t.Fatalf("%s seq=%d want 1 (cross-scope counter leak)", name, ownMsg.Seq)
	}
}

func mustStartRequestAndAddCard(t *testing.T, s *Store, projectID, reqID string) (domain.RequestCard, *ACPAssignment) {
	t.Helper()
	coord := mustClaimAndStartTarget(t, s, projectID, reqID, domain.Coordinator, "sess-start-"+reqID)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID, Claim: coord.Claim}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID, Claim: coord.Claim}, uuid.NewV4().String(), RequestInput{Title: "Dev B"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), coord, ""); err != nil {
		t.Fatal(err)
	}
	dev := mustClaimAndStartTarget(t, s, projectID, reqID, card.ID, "sess-dev-"+card.ID)
	return card, dev
}

// TestEpicChannelIsolationMetadataAndNoWake verifies visible failures:
// - Cross-epic, cross-project (same epic_key), and unbound requests leaking messages.
// - Publishing waking agents, setting handed_off, or polluting request_channel.
// - Invalid epic_key accepted on create.
func TestEpicChannelIsolationMetadataAndNoWake(t *testing.T) {
	s := openTest(t)
	p1 := mustCreateEpicProject(t, s, "proj-1")
	p2 := mustCreateEpicProject(t, s, "proj-2")

	for _, bad := range []string{"Epic-15", "epic 15", "-epic", "epic/15", "epic:15", strings.Repeat("a", 129)} {
		_, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
			ProjectID: p1.ID,
			Goal:      "bad epic key",
			EpicKey:   bad,
		})
		assertDomainErrCode(t, err, "invalid_request")
	}

	reqA := mustCreateWorkRequest(t, s, p1.ID, "Request A", "epic-15")
	reqB := mustCreateWorkRequest(t, s, p1.ID, "Request B", "epic-15")
	reqOtherEpic := mustCreateWorkRequest(t, s, p1.ID, "Other epic", "epic-99")
	reqOtherProj := mustCreateWorkRequest(t, s, p2.ID, "Other project same epic", "epic-15")
	reqUnbound := mustCreateWorkRequest(t, s, p1.ID, "Unbound request", "")

	coordA := mustClaimAndStartTarget(t, s, p1.ID, reqA.ID, domain.Coordinator, "sess-a1")
	cardB, devB := mustStartRequestAndAddCard(t, s, p1.ID, reqB.ID)
	coordOtherEpic := mustClaimAndStartTarget(t, s, p1.ID, reqOtherEpic.ID, domain.Coordinator, "sess-oe1")
	coordOtherProj := mustClaimAndStartTarget(t, s, p2.ID, reqOtherProj.ID, domain.Coordinator, "sess-op1")
	coordUnbound := mustClaimAndStartTarget(t, s, p1.ID, reqUnbound.ID, domain.Coordinator, "sess-u1")

	beforeAssignments := snapshotACPAssignments(t, s)
	var channelCountBefore int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel").Scan(&channelCountBefore); err != nil {
		t.Fatal(err)
	}

	// Coordinator of reqA publishes seq 1 (bogus caller Action must be ignored internally).
	_, msg1 := mustPublishEpic(t, s, RequestTarget{
		Action:    "bogus-action",
		Actor:     domain.Coordinator,
		RequestID: reqA.ID,
		Claim:     coordA.Claim,
	}, uuid.NewV4().String(), "Decision 1 from reqA coordinator")
	assertEpicMsgFields(t, msg1, 1, p1.ID, "epic-15", reqA.ID, domain.Coordinator, domain.EpicChannelAuthorRoleCoordinator)

	// Developer of reqB publishes seq 2 into the same (p1, epic-15).
	_, msg2 := mustPublishEpic(t, s, RequestTarget{
		Actor:     cardB.ID,
		RequestID: reqB.ID,
		Claim:     devB.Claim,
	}, uuid.NewV4().String(), "Decision 2 from reqB dev")
	assertEpicMsgFields(t, msg2, 2, p1.ID, "epic-15", reqB.ID, cardB.ID, domain.EpicChannelAuthorRoleDeveloper)

	// Publishing must NOT modify acp_assignments or request_channel.
	if after := snapshotACPAssignments(t, s); !reflect.DeepEqual(beforeAssignments, after) {
		t.Fatalf("acp_assignments mutated by epic publish:\nbefore=%+v\nafter=%+v", beforeAssignments, after)
	}
	var channelCountAfter int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel").Scan(&channelCountAfter); err != nil {
		t.Fatal(err)
	}
	if channelCountAfter != channelCountBefore {
		t.Fatalf("request_channel mutated: before=%d after=%d", channelCountBefore, channelCountAfter)
	}

	assertEpicScopeIsolated(t, s, "other-epic", coordOtherEpic, p1.ID, "epic-99")
	assertEpicScopeIsolated(t, s, "other-project", coordOtherProj, p2.ID, "epic-15")

	unboundTarget := RequestTarget{Actor: domain.Coordinator, RequestID: reqUnbound.ID, Claim: coordUnbound.Claim}
	_, err := s.PublishEpicChannelMessage(t.Context(), unboundTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "nope"})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.ReadEpicChannel(t.Context(), unboundTarget, EpicChannelQuery{})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.AckEpicChannel(t.Context(), unboundTarget, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 1})
	assertDomainErrCode(t, err, "forbidden")

	if _, err := s.MutateRequest(t.Context(), RequestTarget{
		Action:    "message",
		Actor:     domain.Coordinator,
		RequestID: reqA.ID,
		Claim:     coordA.Claim,
	}, uuid.NewV4().String(), RequestInput{Recipient: domain.RequestOwner, Text: "normal channel msg"}); err != nil {
		t.Fatalf("regular channel message failed: %v", err)
	}
}

func assertEpicMsgFields(t *testing.T, msg domain.EpicChannelMessage, seq int64, projID, epicKey, srcReq, author, role string) {
	t.Helper()
	if msg.Seq != seq || msg.ProjectID != projID || msg.EpicKey != epicKey ||
		msg.SourceRequestID != srcReq || msg.Author != author || msg.AuthorRole != role {
		t.Fatalf("unexpected epic msg: %+v", msg)
	}
	if _, err := time.Parse(time.RFC3339Nano, msg.CreatedAt); err != nil {
		t.Fatalf("invalid created_at %q: %v", msg.CreatedAt, err)
	}
}

// TestEpicChannelAuthClaimAndIdempotentReplayAcrossSessions verifies visible failures:
// - Empty claim, owner actor, or stale/setup claim bypassing authorization or replaying receipts.
// - Retrying publish after lost response under a new session and new claim duplicating records.
func TestEpicChannelAuthClaimAndIdempotentReplayAcrossSessions(t *testing.T) {
	s := openTest(t)
	p := mustCreateEpicProject(t, s, "proj-auth")
	req := mustCreateWorkRequest(t, s, p.ID, "Request Auth", "epic-auth")

	// Owner is forbidden on publish, unread, history, and ack.
	ownerTarget := RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}
	_, err := s.PublishEpicChannelMessage(t.Context(), ownerTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "owner"})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.ReadEpicChannel(t.Context(), ownerTarget, EpicChannelQuery{Mode: domain.EpicChannelModeUnread})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.ReadEpicChannel(t.Context(), ownerTarget, EpicChannelQuery{Mode: domain.EpicChannelModeHistory})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.AckEpicChannel(t.Context(), ownerTarget, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 1})
	assertDomainErrCode(t, err, "forbidden")

	// Empty claim for coordinator must be rejected with unauthorized.
	emptyClaimTarget := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, Claim: ""}
	_, err = s.PublishEpicChannelMessage(t.Context(), emptyClaimTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "no claim"})
	assertDomainErrCode(t, err, "unauthorized")
	_, err = s.ReadEpicChannel(t.Context(), emptyClaimTarget, EpicChannelQuery{})
	assertDomainErrCode(t, err, "unauthorized")
	_, err = s.AckEpicChannel(t.Context(), emptyClaimTarget, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 1})
	assertDomainErrCode(t, err, "unauthorized")

	// Claim in phase='setup' (before StartACPPrompt) must be rejected.
	work, err := s.ClaimProjectWork(t.Context(), p.ID, ProjectWorkClaimOptions{MaxConcurrent: 4})
	if err != nil || work == nil || work.Assignment == nil {
		t.Fatalf("ClaimProjectWork: %+v %v", work, err)
	}
	setupTarget := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, Claim: work.Assignment.Claim}
	_, err = s.PublishEpicChannelMessage(t.Context(), setupTarget, uuid.NewV4().String(), PublishEpicChannelInput{Text: "setup phase"})
	assertDomainErrCode(t, err, "unauthorized")

	// Transition to phase='running' and publish with key1.
	if err := s.StartACPPrompt(t.Context(), work.Assignment, "session-1", "profile-a"); err != nil {
		t.Fatal(err)
	}
	key1 := uuid.NewV4().String()
	firstRes, _ := mustPublishEpic(t, s, setupTarget, key1, "Idempotent decision")

	// End turn -> claim1 is now stale. Replaying key1 with stale claim1 MUST fail BEFORE receipt replay!
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: req.ID, Claim: work.Assignment.Claim}, uuid.NewV4().String(), RequestInput{Recipient: domain.RequestOwner, Text: "handoff"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), work.Assignment, ""); err != nil {
		t.Fatal(err)
	}
	_, err = s.PublishEpicChannelMessage(t.Context(), setupTarget, key1, PublishEpicChannelInput{Text: "Idempotent decision"})
	assertDomainErrCode(t, err, "unauthorized")

	// Wake coordinator again for a brand-new session & new claim2.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "next turn"}); err != nil {
		t.Fatal(err)
	}
	turn2 := mustClaimAndStartParticipant(t, s, p.ID, "session-2")
	if turn2.Claim == work.Assignment.Claim {
		t.Fatal("expected fresh claim on turn 2")
	}
	turn2Target := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, Claim: turn2.Claim}

	// Retry with SAME key1 and SAME text under new claim2 replays original receipt without duplicating.
	replayRes, _ := mustPublishEpic(t, s, turn2Target, key1, "Idempotent decision")
	if string(replayRes.Body) != string(firstRes.Body) {
		t.Fatalf("replay body mismatch:\ngot  %s\nwant %s", replayRes.Body, firstRes.Body)
	}
	if page := mustReadEpic(t, s, turn2Target, EpicChannelQuery{Mode: domain.EpicChannelModeHistory}); len(page.Items) != 1 {
		t.Fatalf("expected exactly 1 row after idempotent replay, got %+v", page)
	}

	// Reusing key1 with different text must conflict.
	_, err = s.PublishEpicChannelMessage(t.Context(), turn2Target, key1, PublishEpicChannelInput{Text: "Different decision"})
	assertDomainErrCode(t, err, "conflict")
}

func assertEpicPaginationAndHistory(t *testing.T, s *Store, targetB RequestTarget) {
	t.Helper()
	unread := mustReadEpic(t, s, targetB, EpicChannelQuery{Limit: 1})
	if unread.ReadSeq != 1 || len(unread.Items) != 1 || unread.Items[0].Seq != 2 || unread.NextAfter != 2 {
		t.Fatalf("unexpected paginated unread page 1: %+v", unread)
	}
	unread2 := mustReadEpic(t, s, targetB, EpicChannelQuery{After: unread.NextAfter, Limit: 1})
	if len(unread2.Items) != 1 || unread2.Items[0].Seq != 3 || unread2.NextAfter != 0 {
		t.Fatalf("unexpected paginated unread page 2: %+v", unread2)
	}
	mustAckEpic(t, s, targetB, uuid.NewV4().String(), 2)
	_, lateCur := mustAckEpic(t, s, targetB, uuid.NewV4().String(), 1)
	if lateCur.LastReadSeq != 2 {
		t.Fatalf("cursor regressed on late ack(1): %+v", lateCur)
	}
	hist := mustReadEpic(t, s, targetB, EpicChannelQuery{Mode: domain.EpicChannelModeHistory})
	if hist.ReadSeq != 2 || len(hist.Items) != 3 || hist.Items[0].Seq != 1 || hist.Items[2].Seq != 3 {
		t.Fatalf("unexpected full history: %+v", hist)
	}
}

func assertEpicCursorPaginationAndMonotonicity(t *testing.T, s *Store, targetA, targetB RequestTarget) (ackKey1 string, ackRes Result) {
	t.Helper()
	mustPublishEpic(t, s, targetA, uuid.NewV4().String(), "msg-1")

	// Reading unread twice has NO side effect (simulates lost read response).
	for attempt := range 2 {
		page := mustReadEpic(t, s, targetB, EpicChannelQuery{})
		if page.Mode != domain.EpicChannelModeUnread || page.ReadSeq != 0 || len(page.Items) != 1 || page.Items[0].Seq != 1 {
			t.Fatalf("read attempt %d unexpected page: %+v", attempt, page)
		}
	}

	// Invalid / future through_seq rejected.
	_, err := s.AckEpicChannel(t.Context(), targetB, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 0})
	assertDomainErrCode(t, err, "invalid_request")
	_, err = s.AckEpicChannel(t.Context(), targetB, uuid.NewV4().String(), AckEpicChannelInput{ThroughSeq: 2})
	assertDomainErrCode(t, err, "conflict")

	// Parallel msg-2 from reqA and self-publish msg-3 from reqB before reqB acks seq 1.
	mustPublishEpic(t, s, targetA, uuid.NewV4().String(), "msg-2")
	mustPublishEpic(t, s, targetB, uuid.NewV4().String(), "msg-3-self")

	ackKey1 = uuid.NewV4().String()
	var cur domain.EpicChannelCursor
	ackRes, cur = mustAckEpic(t, s, targetB, ackKey1, 1)
	if cur.LastReadSeq != 1 || cur.RequestID != targetB.RequestID || cur.Participant != domain.Coordinator {
		t.Fatalf("unexpected cursor: %+v", cur)
	}
	assertEpicPaginationAndHistory(t, s, targetB)
	return ackKey1, ackRes
}

// TestEpicChannelReadAckParallelPublishAndRestart verifies visible failures:
// - Reading implicitly advancing cursor (losing unread on lost response).
// - Parallel publish swallowed by ack, or late ack regressing cursor.
// - Read position lost across DB reopen and session/claim change, or history hidden by read cursor.
func TestEpicChannelReadAckParallelPublishAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epic-restart.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateEpicProject(t, s, "proj-cursor")
	reqA := mustCreateWorkRequest(t, s, p.ID, "Req A", "epic-cursor")
	reqB := mustCreateWorkRequest(t, s, p.ID, "Req B", "epic-cursor")

	coordA := mustClaimAndStartTarget(t, s, p.ID, reqA.ID, domain.Coordinator, "sess-a1")
	coordB := mustClaimAndStartTarget(t, s, p.ID, reqB.ID, domain.Coordinator, "sess-b1")
	targetA := RequestTarget{Actor: domain.Coordinator, RequestID: reqA.ID, Claim: coordA.Claim}
	targetB := RequestTarget{Actor: domain.Coordinator, RequestID: reqB.ID, Claim: coordB.Claim}

	ackKey1, ackRes := assertEpicCursorPaginationAndMonotonicity(t, s, targetA, targetB)

	for _, a := range []*ACPAssignment{coordA, coordB} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: a.RequestID, Claim: a.Claim}, uuid.NewV4().String(), RequestInput{Recipient: domain.RequestOwner, Text: "done turn"}); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishACP(t.Context(), a, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen DB and start a fresh turn (new session & new claim) for reqB.
	s2, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	if _, err := s2.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqB.ID}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "resume after restart"}); err != nil {
		t.Fatal(err)
	}
	coordB2 := mustClaimAndStartTarget(t, s2, p.ID, reqB.ID, domain.Coordinator, "sess-b2-after-restart")
	targetB2 := RequestTarget{Actor: domain.Coordinator, RequestID: reqB.ID, Claim: coordB2.Claim}

	afterRestart := mustReadEpic(t, s2, targetB2, EpicChannelQuery{})
	if afterRestart.ReadSeq != 2 || len(afterRestart.Items) != 1 || afterRestart.Items[0].Seq != 3 {
		t.Fatalf("cursor not preserved across restart/session change: %+v", afterRestart)
	}
	replayedAck, _ := mustAckEpic(t, s2, targetB2, ackKey1, 1)
	if string(replayedAck.Body) != string(ackRes.Body) {
		t.Fatalf("ack replay mismatch after restart:\ngot  %s\nwant %s", replayedAck.Body, ackRes.Body)
	}
	if check := mustReadEpic(t, s2, targetB2, EpicChannelQuery{}); check.ReadSeq != 2 {
		t.Fatalf("replay regressed stored cursor: %+v", check)
	}
}

// TestEpicChannelMigrationFromV25 verifies upgrading a v25 database preserves
// existing requests without epic_key and installs v26 epic channel tables.
func TestEpicChannelMigrationFromV25(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v25.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateEpicProject(t, s, "proj-v25")
	existing := mustCreateWorkRequest(t, s, p.ID, "Legacy request", "")
	if _, err := s.db.ExecContext(t.Context(), `DROP TABLE epic_channel_reads; DROP TABLE epic_channel_messages; PRAGMA user_version=25;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade from v25 failed: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d want %d err=%v", ver, schemaVersion, err)
	}
	shown, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: existing.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	gotReq, ok := shown.(domain.Request)
	if !ok || gotReq.ID != existing.ID || gotReq.EpicKey != "" {
		t.Fatalf("unexpected legacy request after upgrade: %+v", shown)
	}
}
