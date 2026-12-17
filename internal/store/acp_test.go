package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type workBoard struct {
	*testing.T
	*Store
	project string
}

func board(t *testing.T) workBoard {
	t.Helper()
	s := openTest(t)
	p, _ := seed(t, s)
	return workBoard{t, s, p.ID}
}
func (b workBoard) act(request, actor, card, action string, in RequestInput) string {
	b.Helper()
	r, err := b.MutateRequest(b.Context(), RequestTarget{RequestID: request, Actor: actor, CardID: card, Action: action}, uuid.NewV4().String(), in)
	if err != nil {
		b.Fatal(action, err)
	}
	var v struct{ ID string }
	if e := json.Unmarshal(r.Body, &v); e != nil {
		b.Fatal(e)
	}
	return v.ID
}
func (b workBoard) create() string {
	return b.act("", "owner", "", "create", RequestInput{ProjectID: b.project, Goal: "isolated local fixture"})
}
func (b workBoard) start(request, actor string) *ACPAssignment {
	b.Helper()
	a, err := b.ClaimACP(b.Context(), b.project)
	if err != nil || a == nil || a.RequestID != request || a.Participant != actor {
		b.Fatalf("want %s %s, got %+v %v", request, actor, a, err)
	}
	if err = b.StartACPPrompt(b.Context(), a, uuid.NewV4().String(), "test-profile"); err != nil {
		b.Fatal(err)
	}
	b.idle()
	return a
}
func (b workBoard) idle() {
	b.Helper()
	if a, err := b.ClaimACP(b.Context(), b.project); err != nil || a != nil {
		b.Fatalf("unexpected claim %+v %v", a, err)
	}
}
func (b workBoard) end(a *ACPAssignment) {
	b.Helper()
	if err := b.FinishACP(b.Context(), a, ""); err != nil {
		b.Fatal(err)
	}
}

func TestACPProjectRoundRobinDependenciesAndAddressedWake(t *testing.T) {
	b := board(t)
	a := b.create()
	ca := b.start(a, "coordinator")
	b.act(a, "coordinator", "", "start", RequestInput{})
	a1 := b.act(a, "coordinator", "", "add-card", RequestInput{Title: "A1"})
	a2 := b.act(a, "coordinator", "", "add-card", RequestInput{Title: "A2", DependsOn: []string{a1}})
	b.end(ca)
	r := b.create()
	cb := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	b1 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "B1"})
	b.end(cb)
	first := b.start(a, a1)
	b.act(a, a1, a1, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(a, a1, a1, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(first)
	second := b.start(r, b1)
	b.act(r, b1, "", "message", RequestInput{Recipient: "owner", Text: "waiting on local input"})
	b.end(second)
	review := b.start(a, "coordinator")
	b.act(a, "coordinator", "", "message", RequestInput{Recipient: a1, Text: "please inspect before return"})
	b.end(review)
	fix := b.start(a, a1) // Directed message to a submitted card; developer cannot self-return.
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: a, Actor: a1, CardID: a1, Action: "move"}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 3}); err == nil {
		t.Fatal("developer self-returned card from review")
	}
	b.act(a, a1, "", "message", RequestInput{Recipient: "coordinator", Text: "confirmed findings, ready for return"})
	b.end(fix)
	review = b.start(a, "coordinator")
	b.act(a, "coordinator", a1, "move", RequestInput{State: "development", ExpectedVersion: 3, Reason: "please fix the scenario"})
	b.end(review)
	fix = b.start(a, a1) // Coordinator return wakes developer without an extra message.
	b.act(a, a1, a1, "move", RequestInput{State: "review", ExpectedVersion: 4, Revision: strings.Repeat("b", 40)})
	b.end(fix)
	review = b.start(a, "coordinator")
	b.act(a, "coordinator", a1, "move", RequestInput{State: "done", ExpectedVersion: 5, Reason: "checked revised scenario"})
	b.end(review)
	b.start(a, a2)
}

func TestACPRecoveryRequiresEvidenceOrExplicitOwnerInstruction(t *testing.T) {
	b := board(t)
	now := time.Now().UTC()
	b.SetACPClock(func() time.Time { return now })
	r := b.create()
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(a, err)
	}
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(DefaultACPSetupRetryDelay)
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	id := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "inspect first"})
	b.end(coord)
	dev := b.start(r, id)
	b.act(r, id, id, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, id, "", "message", RequestInput{Recipient: "coordinator", Text: "starting"})
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
	value, err := b.ReadRequest(t.Context(), RequestTarget{Action: "channel", Actor: "owner", RequestID: r}, RequestQuery{})
	if err != nil || !strings.Contains(string(value.(RequestPage).Items[1]), "outcome unknown") {
		t.Fatal(value, err)
	}
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: id, Text: "ordinary wake must stay blocked"})
	b.idle()
	b.act(r, "owner", "", "message", RequestInput{Recipient: id, Text: "inspected the repo; continue the staged change"})
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: id, Text: "confirmed"})
	b.end(coord)
	resumed := b.start(r, id)
	if resumed.Session == "" || resumed.Claim == dev.Claim {
		t.Fatal("missing durable context or stale claim")
	}
	b.act(r, id, id, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("d", 40)})
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.start(r, "coordinator")
	b.act(r, "coordinator", id, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"})
	b.act(r, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("d", 40), Verification: "checked", Summary: "closed after recovery"})
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.idle()
}

func TestACPOwnerDecisionAllowsIndependentWork(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	card := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "independent"})
	decision := b.act(r, "coordinator", "", "ask", RequestInput{Question: "which option?", Scope: "next card", Options: []string{"a", "b"}, Recommendation: "a"})
	b.end(coord)
	dev := b.start(r, card)
	b.act(r, card, "", "message", RequestInput{Recipient: "coordinator", Text: "question"})
	b.end(dev)
	b.idle()
	other := b.create()
	next := b.start(other, "coordinator")
	b.act(other, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "other request served"})
	b.end(next)
	_, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.RequestOwner, DecisionID: decision, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "b"})
	if err != nil {
		t.Fatal(err)
	}
	b.start(r, "coordinator")
}

func TestACPNewlyReadyRequestGetsNextSlot(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	a1 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "A1"})
	a2 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "A2"})
	b.end(coord)
	other := b.create()
	coord = b.start(other, "coordinator")
	b.act(other, "coordinator", "", "start", RequestInput{})
	b.act(other, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "waiting for instructions"})
	b.end(coord)
	first := b.start(r, a1)
	b1 := b.act(other, "coordinator", "", "add-card", RequestInput{Title: "B1, ready during A1"})
	b.act(r, a1, "", "message", RequestInput{Recipient: "owner", Text: "A1 is waiting"})
	b.end(first)
	second := b.start(other, b1)
	b.act(other, b1, "", "message", RequestInput{Recipient: "owner", Text: "B1 is waiting"})
	b.end(second)
	b.start(r, a2)
}

func TestACPContinuousArrivalsCannotOvertakeWaitingCard(t *testing.T) {
	b := board(t)
	first := b.create()
	coord := b.start(first, "coordinator")
	b.act(first, "coordinator", "", "start", RequestInput{})
	card := b.act(first, "coordinator", "", "add-card", RequestInput{Title: "waiting"})
	b.end(coord)
	second := b.create()
	coord = b.start(second, "coordinator")
	b.create()
	b.act(second, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "ready for another request"})
	b.end(coord)
	b.start(first, card)
}

func TestACPDirectedTurnPreservesBlockedDevelopment(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	a := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "first"})
	dependent := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "second", DependsOn: []string{a}})
	b.end(coord)
	first := b.start(r, a)
	b.act(r, a, a, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, a, "", "message", RequestInput{Recipient: dependent, Text: "which file?"})
	b.end(first)
	reply := b.start(r, dependent)
	_, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: dependent, CardID: dependent, Action: "move"},
		uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})
	if err == nil || !strings.Contains(err.Error(), "unfinished dependency") {
		t.Fatal("dependency guard", err)
	}
	b.act(r, dependent, "", "message", RequestInput{Recipient: a, Text: "the greeting file"})
	b.end(reply)
	first = b.start(r, a)
	b.act(r, a, a, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(first)
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", a, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"})
	b.end(coord)
	b.start(r, dependent)
}

func TestACPPromptConsumesSetupMessagesOnly(t *testing.T) {
	for _, duringTurn := range []bool{false, true} {
		b := board(t)
		r := b.create()
		a, err := b.ClaimACP(t.Context(), b.project)
		if a == nil || err != nil {
			t.Fatal(a, err)
		}
		input := RequestInput{Recipient: "coordinator", Text: "clarification"}
		b.act(r, "owner", "", "message", input)
		if err = b.StartACPPrompt(t.Context(), a, "session", "profile"); err != nil {
			t.Fatal(err)
		}
		if duringTurn {
			b.act(r, "owner", "", "message", input)
		}
		b.act(r, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "one more question"})
		b.end(a)
		if duringTurn {
			b.start(r, "coordinator")
		} else {
			b.idle()
		}
	}
}

func TestACPReviewBacklogAndRecoveredSubmissionKeepPinnedWorkspace(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	root := coord.Workspace
	b.act(r, "coordinator", "", "start", RequestInput{})
	one := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "first"})
	two := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "second"})
	// Both submissions arrive before the next review prompt. Accepting the first
	// card is the coordinator's last durable action before a crash.
	b.act(r, one, one, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, one, one, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
	b.act(r, two, two, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, two, two, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
	b.act(r, "coordinator", one, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified first candidate"})
	if _, err := b.db.ExecContext(t.Context(), "UPDATE projects SET root_path='/replacement' WHERE id=?", b.project); err != nil {
		t.Fatal(err)
	}
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	coord = b.start(r, "coordinator")
	if coord.Workspace != root {
		t.Fatal("review changed checkout", coord.Workspace)
	}
	b.act(r, "coordinator", two, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified candidate"})
	b.end(coord)
	// The outstanding close gets a coordinator wake too.
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "awaiting final integrated revision"})
	b.end(coord)
	next := b.create()
	if a := b.start(next, "coordinator"); a.Workspace != "/replacement" {
		t.Fatal("new request workspace", a.Workspace)
	}
}

func TestACPReassignedCheckoutWaitsForItsPreviousTurn(t *testing.T) {
	b := board(t)
	r := b.create()
	turn := b.start(r, "coordinator")
	if _, err := b.db.ExecContext(t.Context(), "UPDATE projects SET root_path='/elsewhere' WHERE id=?", b.project); err != nil {
		t.Fatal(err)
	}
	second := workBoard{t, b.Store, uuid.NewV4().String()}
	if _, err := b.db.ExecContext(t.Context(), `INSERT INTO projects(id,root_path,archived,record)
 SELECT ?,?,0,json_set(record,'$.id',?) FROM projects WHERE id=?`, second.project, turn.Workspace, second.project, b.project); err != nil {
		t.Fatal(err)
	}
	waiting := second.create()
	second.idle()
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: "owner", Text: "awaiting instructions"})
	b.end(turn)
	second.start(waiting, "coordinator")
}

func TestACPWakeOnCoordinatorReturnFromDoneAndIntermediate(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	c1 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "first"})
	b.end(coord)

	d1 := b.start(r, c1)
	b.act(r, c1, c1, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, c1, c1, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
	b.end(d1)

	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", c1, "move", RequestInput{State: "testing", ExpectedVersion: 3, Reason: "stage c1 in testing"})
	c2 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "second"})
	b.end(coord)

	d2 := b.start(r, c2)
	b.act(r, c2, c2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, c2, c2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
	b.end(d2)

	// Moving c2 to done while c1 is in testing must still wake coordinator.
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", c2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "accepted c2"})
	b.end(coord)

	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", c1, "move", RequestInput{State: "done", ExpectedVersion: 4, Reason: "accepted c1"})
	b.end(coord)

	// Returning c1 from done -> development without a message must wake c1.
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", c1, "move", RequestInput{State: "development", ExpectedVersion: 5, Reason: "finding on final check"})
	b.end(coord)

	d1 = b.start(r, c1)
	b.act(r, c1, c1, "move", RequestInput{State: "review", ExpectedVersion: 6, Revision: strings.Repeat("3", 40)})
	b.end(d1)

	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", c1, "move", RequestInput{State: "done", ExpectedVersion: 7, Reason: "verified resubmission"})
	b.act(r, "coordinator", "", "close", RequestInput{
		Revision:     strings.Repeat("3", 40),
		Verification: "all cards verified",
		Summary:      "all cards closed",
		CardVersions: []string{c1 + "@8", c2 + "@4"},
	})
	b.end(coord)
	b.idle()
}

func assertConsultationMutateFails(t *testing.T, b workBoard, target RequestTarget, in RequestInput, label string) {
	t.Helper()
	if _, err := b.MutateRequest(t.Context(), target, uuid.NewV4().String(), in); err == nil {
		t.Fatalf("expected %s to fail", label)
	}
}

func assertConsultationCardState(t *testing.T, b workBoard, reqID, actor, cardID, wantTitle, wantConsultation string, wantVersion int64) {
	t.Helper()
	rawCard, err := b.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: actor, RequestID: reqID, CardID: cardID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	card := rawCard.(domain.RequestCard)
	if card.State != "planned" || card.Title != wantTitle || card.Consultation != wantConsultation || card.Version != wantVersion {
		t.Fatalf("unexpected card state: %+v", card)
	}
}

func TestACPPlanningConsultationLifecycleRecoveryAndGuards(t *testing.T) {
	b := board(t)
	r := b.create()

	// Turn 1: coordinator starts request and creates a card held for consultation.
	// Creating a consultation card alone does NOT wake the developer or count as a handoff.
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	c1 := b.act(r, "coordinator", "", "add-card", RequestInput{
		Title:        "Initial: direct in-place write",
		Consultation: true,
	})
	assertConsultationCardState(t, b, r, domain.Coordinator, c1, "Initial: direct in-place write", domain.CardConsultationPending, 1)
	// Premature approval before any channel exchange must fail without altering card version, transitions, or wake.
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "no exchange yet",
	}, "approve-card before channel question/reply")
	assertConsultationCardState(t, b, r, domain.Coordinator, c1, "Initial: direct in-place write", domain.CardConsultationPending, 1)
	// Overview must not mark an un-addressed pending consultation card as queued.
	ov, err := b.Overview(t.Context(), OverviewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.QueuedRequests) != 0 {
		t.Fatalf("expected no queued requests while coordinator holds active slot, got %+v", ov.QueuedRequests)
	}

	// Coordinator sends an addressed consultation message (goal, constraints, hypothesis, risk question).
	b.act(r, "coordinator", "", "message", RequestInput{
		Recipient: c1,
		Text:      "Goal/constraints/hypothesis: direct write. Question: any persistence risks or needed stages?",
	})
	// Same-turn approval right after question (without developer reply) must fail with conflict.
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "same turn without reply",
	}, "same-turn approve-card without developer reply")
	assertConsultationCardState(t, b, r, domain.Coordinator, c1, "Initial: direct in-place write", domain.CardConsultationPending, 1)
	b.end(coord)

	// Restart before developer consultation turn must keep consultation pending and developer ready via directed message.
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Turn 2: developer runs in consultation turn. Core rejects move->development and developer/owner approve-card.
	dev := b.start(r, c1)
	assertConsultationMutateFails(t, b, RequestTarget{Action: "move", Actor: c1, RequestID: r, CardID: c1}, RequestInput{
		State: "development", ExpectedVersion: 1,
	}, "planned->development while consultation is pending")
	for _, actor := range []string{c1, domain.RequestOwner} {
		assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: actor, RequestID: r, CardID: c1}, RequestInput{
			ExpectedVersion: 1, Reason: "unauthorized approval",
		}, actor+" approve-card")
	}
	// Developer replies via channel without moving card or committing code.
	b.act(r, c1, "", "message", RequestInput{
		Recipient: domain.Coordinator,
		Text:      "Risk found: add prerequisite schema card and switch to atomic rename.",
	})
	// While developer's consultation turn is still active (phase='running'), even a coordinator
	// credential cannot approve the card and allow development in the same turn.
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "premature approval during active developer turn",
	}, "approve-card during active developer consultation turn")
	assertConsultationMutateFails(t, b, RequestTarget{Action: "move", Actor: c1, RequestID: r, CardID: c1}, RequestInput{
		State: "development", ExpectedVersion: 1,
	}, "planned->development after rejected mid-turn approval")
	b.end(dev)

	// Restart after developer reply must wake only coordinator (never re-claim developer prematurely).
	if err := b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Turn 3: coordinator inspects reply, adds prerequisite card c0, validates approve-card guards,
	// updates c1 title & depends_on=[c0], and approves c1 for development.
	coord = b.start(r, "coordinator")
	c0 := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Prerequisite: atomic helper"})
	cDep := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Follow-up after c1", DependsOn: []string{c1}})
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "   ",
	}, "blank reason")
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "self dep", DependsOn: []string{c1},
	}, "self-dependency")
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c0}, RequestInput{
		ExpectedVersion: 1, Reason: "not consulted",
	}, "approve-card on non-consulted card")
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 1, Reason: "cycle", DependsOn: []string{cDep},
	}, "circular dependency")

	b.act(r, "coordinator", c1, "approve-card", RequestInput{
		ExpectedVersion: 1,
		Title:           "Revised: atomic rename using helper",
		DependsOn:       []string{c0},
		Reason:          "Incorporated developer risk finding: split prerequisite helper and switched to atomic rename",
	})
	assertConsultationMutateFails(t, b, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: r, CardID: c1}, RequestInput{
		ExpectedVersion: 2, Reason: "duplicate approval",
	}, "re-approval of resolved card")
	b.end(coord)

	// Because c1 now depends on c0, c0 must be claimed first (c1 stays waiting on dependency).
	completeCard := func(cardID string, startVer int64, rev string) {
		d := b.start(r, cardID)
		b.act(r, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: startVer})
		b.act(r, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: startVer + 1, Revision: rev})
		b.end(d)
		c := b.start(r, "coordinator")
		b.act(r, "coordinator", cardID, "move", RequestInput{State: "done", ExpectedVersion: startVer + 2, Reason: "verified"})
		b.end(c)
	}
	completeCard(c0, 1, strings.Repeat("1", 40))

	// Once c0 is done, c1 automatically wakes for development at version 2 with resolved consultation.
	assertConsultationCardState(t, b, r, c1, c1, "Revised: atomic rename using helper", domain.CardConsultationResolved, 2)
	completeCard(c1, 2, strings.Repeat("2", 40))
	completeCard(cDep, 1, strings.Repeat("3", 40))

	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", "", "close", RequestInput{
		Revision:     strings.Repeat("3", 40),
		Verification: "all cards verified",
		Summary:      "Completed planned consultation workflow",
		CardVersions: []string{c0 + "@4", c1 + "@5", cDep + "@4"},
	})
	b.end(coord)
	b.idle()

	// Verify RequestMetrics reports zero rework returns and zero owner help.
	rm, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: time.Now().UTC()}})
	if err != nil {
		t.Fatal(err)
	}
	if rm.Quality.ReworkReturns != 0 || rm.Autonomy.OwnerDecisionsAsked != 0 ||
		rm.Autonomy.CompletedWithoutRecordedOwnerHelp == nil || !*rm.Autonomy.CompletedWithoutRecordedOwnerHelp {
		t.Fatalf("unexpected request metrics: quality=%+v autonomy=%+v", rm.Quality, rm.Autonomy)
	}
}

func TestACPDoneDirectCardWakesCoordinatorForUnaddressedPendingConsultation(t *testing.T) {
	// Subcase A: direct card finishes while only an unaddressed pending consultation card remains ->
	// coordinator MUST wake (without waking the pending developer) and coordinatorDoneWoke must agree.
	b := board(t)
	r1 := b.create()
	coord := b.start(r1, "coordinator")
	b.act(r1, "coordinator", "", "start", RequestInput{})
	cDirect := b.act(r1, "coordinator", "", "add-card", RequestInput{Title: "Direct card"})
	cPending := b.act(r1, "coordinator", "", "add-card", RequestInput{Title: "Pending consult", Consultation: true})
	b.end(coord)

	d := b.start(r1, cDirect)
	b.act(r1, cDirect, cDirect, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r1, cDirect, cDirect, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("1", 40)})
	b.end(d)

	coord = b.start(r1, "coordinator")
	b.act(r1, "coordinator", cDirect, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "direct done"})
	b.end(coord)

	// Verify RequestMetrics sees coordinator queued (coordinatorDoneWoke == true) and NOT cPending.
	rm, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r1, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm.Live.Queued) != 1 || rm.Live.Queued[0].Participant != domain.Coordinator || rm.Live.Queued[0].QueuedSince == nil {
		t.Fatalf("expected coordinator queued with QueuedSince after direct card done, got %+v", rm.Live.Queued)
	}
	// Scheduler must claim coordinator, NOT cPending.
	next := b.start(r1, "coordinator")
	b.act(r1, "coordinator", "", "message", RequestInput{Recipient: cPending, Text: "now consulting pending card"})
	b.end(next)

	// Subcase B: direct card finishes while the remaining pending card ALREADY has a directed consultation wake ->
	// coordinator must NOT be woken prematurely and only the addressed developer is claimed.
	b2 := board(t)
	r2 := b2.create()
	coord2 := b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "start", RequestInput{})
	cDirect2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "Direct 2"})
	cPending2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "Addressed pending 2", Consultation: true})
	b2.end(coord2)

	d2 := b2.start(r2, cDirect2)
	b2.act(r2, cDirect2, cDirect2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b2.act(r2, cDirect2, cDirect2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("2", 40)})
	b2.end(d2)

	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: cPending2, Text: "consult question already sent"})
	b2.act(r2, "coordinator", cDirect2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "direct 2 done"})
	b2.end(coord2)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != cPending2 || rm2.Live.Queued[0].QueueReason != "directed_message" {
		t.Fatalf("expected only addressed pending card queued (no duplicate coordinator wake), got %+v", rm2.Live.Queued)
	}
	// Scheduler must claim cPending2 directly, not coordinator.
	dev2 := b2.start(r2, cPending2)
	b2.act(r2, cPending2, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "advice"})
	b2.end(dev2)
}

func TestACPPendingConsultationIdleNotQueuedInOverviewAndMetrics(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	cPending := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "Held pending", Consultation: true})
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "holding pending card"})
	b.end(coord)

	// Seed an idle, non-directed assignment for cPending with wake > consumed and no unfinished dependencies.
	if _, err := b.db.ExecContext(t.Context(),
		`INSERT INTO acp_assignments(request_id,participant,wake,consumed,directed,phase) VALUES(?,?,1,0,0,'idle')
		 ON CONFLICT(request_id,participant) DO UPDATE SET wake=1,consumed=0,directed=0,phase='idle'`,
		r, cPending); err != nil {
		t.Fatal(err)
	}
	// Scheduler must NOT claim cPending.
	b.idle()
	// Overview must show the in_progress request with OpenRequests[].Queued == nil and no QueuedRequests.
	ov, err := b.Overview(t.Context(), OverviewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ov.QueuedRequests) != 0 {
		t.Fatalf("expected no queued requests for non-directed pending consultation card, got %+v", ov.QueuedRequests)
	}
	found := false
	for _, openReq := range ov.OpenRequests {
		if openReq.ID == r {
			found = true
			if openReq.Queued != nil {
				t.Fatalf("expected OpenRequests[].Queued == nil for non-directed pending consultation card, got %+v", openReq.Queued)
			}
		}
	}
	if !found {
		t.Fatalf("expected in_progress request %s in Overview.OpenRequests", r)
	}
	// RequestMetrics must also report no queued items.
	rm, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm.Live.Queued) != 0 {
		t.Fatalf("expected no queued assignments in RequestMetrics for non-directed pending consultation card, got %+v", rm.Live.Queued)
	}
}
