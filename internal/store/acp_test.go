package store

import (
	"encoding/json"
	"errors"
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
	// Open owner decision keeps coordinator idle (not blocked) while never suppressing developer work.
	b.act(r, "coordinator", "", "ask", RequestInput{
		Question:       "Confirm scope before consulting?",
		Scope:          "planning",
		Options:        []string{"yes", "no"},
		Recommendation: "yes",
	})
	b.end(coord)

	var coordPhase string
	if err := b.db.QueryRowContext(t.Context(), `SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'`, r).Scan(&coordPhase); err != nil {
		t.Fatal(err)
	}
	if coordPhase != "idle" {
		t.Fatalf("expected coordinator phase idle (unblocked), got %q", coordPhase)
	}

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

func submitDirectCardToReview(b workBoard, r, cardID, rev string) {
	b.Helper()
	d := b.start(r, cardID)
	b.act(r, cardID, cardID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cardID, cardID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	b.end(d)
}

func claimNextParticipant(t *testing.T, b workBoard, wantReq, wantParticipant string) *ACPAssignment {
	t.Helper()
	work, err := b.ClaimProjectWork(t.Context(), b.project, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || work == nil || work.Assignment == nil {
		t.Fatalf("expected claimed work for %s/%s, got %+v err=%v", wantReq, wantParticipant, work, err)
	}
	a := work.Assignment
	if a.RequestID != wantReq || a.Participant != wantParticipant {
		t.Fatalf("claimed %s/%s, want %s/%s", a.RequestID, a.Participant, wantReq, wantParticipant)
	}
	if err := b.StartACPPrompt(t.Context(), a, uuid.NewV4().String(), "test-profile"); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestACPDoneFallbackWakeWithDependentFollowerAndSameTurnHandoffOrders(t *testing.T) {
	// Case 1 (bugs+impl-1): A (direct), B (unaddressed pending), C (planned depending on B).
	// After done A, C cannot start and B has no directed wake -> coordinator MUST wake via ClaimProjectWork & metrics.
	b1 := board(t)
	r1 := b1.create()
	coord := b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", "", "start", RequestInput{})
	cA1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "A1 direct"})
	cB1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "B1 pending", Consultation: true})
	b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "C1 depends on B1", DependsOn: []string{cB1}})
	b1.end(coord)

	submitDirectCardToReview(b1, r1, cA1, strings.Repeat("1", 40))
	coord = b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", cA1, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A1 done"})
	b1.end(coord)

	rm1, err := b1.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r1, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm1.Live.Queued) != 1 || rm1.Live.Queued[0].Participant != domain.Coordinator || rm1.Live.Queued[0].QueuedSince == nil {
		t.Fatalf("case 1: expected coordinator fallback wake with QueuedSince, got %+v", rm1.Live.Queued)
	}
	next1 := claimNextParticipant(t, b1, r1, domain.Coordinator)
	b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: cB1, Text: "consult B1 now"})
	b1.end(next1)

	// Case 2 (bugs+impl-1 contrast): A (direct), B (unaddressed pending), C (planned depending on A).
	// Finishing A unlocks C -> ClaimProjectWork MUST select C (no coordinator fallback wake).
	b2 := board(t)
	r2 := b2.create()
	coord2 := b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "start", RequestInput{})
	cA2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "A2 direct"})
	b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "B2 pending", Consultation: true})
	cC2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "C2 depends on A2", DependsOn: []string{cA2}})
	b2.end(coord2)

	submitDirectCardToReview(b2, r2, cA2, strings.Repeat("2", 40))
	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", cA2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A2 done unlocks C2"})
	b2.end(coord2)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != cC2 || rm2.Live.Queued[0].QueuedSince == nil {
		t.Fatalf("case 2: expected only unlocked C2 queued, got %+v", rm2.Live.Queued)
	}
	claimNextParticipant(t, b2, r2, cC2)

	// Case 3 (adversarial-2 reverse order): done A -> message B in the SAME coordinator turn.
	// ClaimProjectWork MUST select B (never prematurely waking coordinator ahead of B).
	b3 := board(t)
	r3 := b3.create()
	coord3 := b3.start(r3, "coordinator")
	b3.act(r3, "coordinator", "", "start", RequestInput{})
	cA3 := b3.act(r3, "coordinator", "", "add-card", RequestInput{Title: "A3 direct"})
	cB3 := b3.act(r3, "coordinator", "", "add-card", RequestInput{Title: "B3 pending", Consultation: true})
	b3.end(coord3)

	submitDirectCardToReview(b3, r3, cA3, strings.Repeat("3", 40))
	coord3 = b3.start(r3, "coordinator")
	b3.act(r3, "coordinator", cA3, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A3 done first"})
	b3.act(r3, "coordinator", "", "message", RequestInput{Recipient: cB3, Text: "consult B3 after done A3"})
	b3.end(coord3)

	rm3, err := b3.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r3, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm3.Live.Queued) != 1 || rm3.Live.Queued[0].Participant != cB3 || rm3.Live.Queued[0].QueueReason != "directed_message" {
		t.Fatalf("case 3: expected only directed B3 queued after done->message, got %+v", rm3.Live.Queued)
	}
	claimNextParticipant(t, b3, r3, cB3)

	// Case 4 (adversarial-2 new runnable card after done): done A -> add-card D in the SAME coordinator turn.
	// ClaimProjectWork MUST select D (no spurious coordinator fallback wake).
	b4 := board(t)
	r4 := b4.create()
	coord4 := b4.start(r4, "coordinator")
	b4.act(r4, "coordinator", "", "start", RequestInput{})
	cA4 := b4.act(r4, "coordinator", "", "add-card", RequestInput{Title: "A4 direct"})
	b4.act(r4, "coordinator", "", "add-card", RequestInput{Title: "B4 pending", Consultation: true})
	b4.end(coord4)

	submitDirectCardToReview(b4, r4, cA4, strings.Repeat("4", 40))
	coord4 = b4.start(r4, "coordinator")
	b4.act(r4, "coordinator", cA4, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A4 done"})
	cD4 := b4.act(r4, "coordinator", "", "add-card", RequestInput{Title: "D4 new runnable card"})
	b4.end(coord4)

	rm4, err := b4.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r4, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm4.Live.Queued) != 1 || rm4.Live.Queued[0].Participant != cD4 {
		t.Fatalf("case 4: expected only new runnable D4 queued after done->add-card, got %+v", rm4.Live.Queued)
	}
	claimNextParticipant(t, b4, r4, cD4)

	// Case 5 (crash recovery): daemon restarts after done A (handed_off=2) before FinishACP ->
	// RecoverACP reconciles to idle and applies fallback wake when only B (pending) + C (depends on B) remain.
	b5 := board(t)
	r5 := b5.create()
	coord5 := b5.start(r5, "coordinator")
	b5.act(r5, "coordinator", "", "start", RequestInput{})
	cA5 := b5.act(r5, "coordinator", "", "add-card", RequestInput{Title: "A5 direct"})
	cB5 := b5.act(r5, "coordinator", "", "add-card", RequestInput{Title: "B5 pending", Consultation: true})
	b5.act(r5, "coordinator", "", "add-card", RequestInput{Title: "C5 depends on B5", DependsOn: []string{cB5}})
	b5.end(coord5)

	submitDirectCardToReview(b5, r5, cA5, strings.Repeat("5", 40))
	_ = b5.start(r5, "coordinator")
	b5.act(r5, "coordinator", cA5, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A5 done before crash"})
	if err := b5.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	claimNextParticipant(t, b5, r5, domain.Coordinator)
}

func assertBlockedWithTurnOutcome(t *testing.T, b workBoard, reqID, participant, wantOutcome, wantFailureKind string) {
	t.Helper()
	var phase string
	if err := b.db.QueryRowContext(t.Context(),
		`SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, reqID, participant).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != "blocked" {
		t.Fatalf("expected %s phase=blocked, got %q", participant, phase)
	}
	var outcome, failureKind string
	var blocked bool
	if err := b.db.QueryRowContext(t.Context(),
		`SELECT outcome, failure_kind, blocked FROM acp_turns WHERE request_id=? AND participant=? ORDER BY rowid DESC LIMIT 1`,
		reqID, participant).Scan(&outcome, &failureKind, &blocked); err != nil {
		t.Fatal(err)
	}
	if !blocked || outcome != wantOutcome || failureKind != wantFailureKind {
		t.Fatalf("unexpected turn record: blocked=%v outcome=%q failure_kind=%q (want true, %q, %q)",
			blocked, outcome, failureKind, wantOutcome, wantFailureKind)
	}
	var eventCount int
	if err := b.db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM request_events WHERE request_id=? AND kind=? AND json_extract(record,'$.participant')=?`,
		reqID, domain.RequestEventWorkBlocked, participant).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected one work_blocked event for %s, got %d", participant, eventCount)
	}
}

func assertCardPendingWakePreserved(t *testing.T, b workBoard, reqID, cardID string) {
	t.Helper()
	var wake, consumed int
	if err := b.db.QueryRowContext(t.Context(),
		`SELECT wake, consumed FROM acp_assignments WHERE request_id=? AND participant=?`,
		reqID, cardID).Scan(&wake, &consumed); err != nil {
		t.Fatal(err)
	}
	if wake <= consumed {
		t.Fatalf("expected deferred work wake preserved for %s, got wake=%d consumed=%d", cardID, wake, consumed)
	}
}

func TestACPDoneLastCardThenAddConsultationInSameTurn(t *testing.T) {
	// Scenario 1 (adversarial-1): A is the ONLY card. In one coordinator turn:
	// move(A -> done), add-card B --consultation, message B.
	// Deferred all-done evaluation must NOT wake coordinator ahead of B.
	b1 := board(t)
	r1 := b1.create()
	coord := b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", "", "start", RequestInput{})
	cA := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "Sole card A"})
	b1.end(coord)

	submitDirectCardToReview(b1, r1, cA, strings.Repeat("a", 40))

	coord = b1.start(r1, "coordinator")
	b1.act(r1, "coordinator", cA, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A accepted"})
	cB := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "Follow-up B", Consultation: true})
	b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: cB, Text: "Please advise on B"})
	b1.end(coord)

	rm1, err := b1.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r1, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm1.Live.Queued) != 1 || rm1.Live.Queued[0].Participant != cB || rm1.Live.Queued[0].QueueReason != "directed_message" {
		t.Fatalf("expected only directed B queued (no spurious all-done coordinator wake), got %+v", rm1.Live.Queued)
	}
	devB := claimNextParticipant(t, b1, r1, cB)
	b1.act(r1, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "B plan"})
	b1.end(devB)

	// Contrast: true all-done (move sole card A -> done and end turn) still wakes coordinator.
	b2 := board(t)
	r2 := b2.create()
	coord2 := b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", "", "start", RequestInput{})
	cA2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "Sole card A2"})
	b2.end(coord2)

	submitDirectCardToReview(b2, r2, cA2, strings.Repeat("b", 40))

	coord2 = b2.start(r2, "coordinator")
	b2.act(r2, "coordinator", cA2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A2 accepted"})
	b2.end(coord2)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != domain.Coordinator || rm2.Live.Queued[0].QueuedSince == nil {
		t.Fatalf("contrast: expected coordinator all-done wake with QueuedSince, got %+v", rm2.Live.Queued)
	}
	claimNextParticipant(t, b2, r2, domain.Coordinator)
}

func TestACPConsultationDeveloperOwnerOnlyHandoff(t *testing.T) {
	b := board(t)
	r := b.create()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	card := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "Check migration", Consultation: true})
	b.act(r, domain.Coordinator, "", "message", RequestInput{Recipient: card, Text: "What are the risks?"})
	b.end(coord)

	// A new message during the turn must still give the developer another turn.
	dev := b.start(r, card)
	b.act(r, card, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "Checking the migration"})
	b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: card, Text: "Include rollback"})
	b.end(dev)

	// This time nobody can continue. Informing the owner did not wake the coordinator.
	dev = b.start(r, card)
	b.act(r, card, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "Rollback is possible"})
	b.end(dev)
	assertBlockedWithTurnOutcome(t, b, r, card, "stalled", "no_handoff")
	b.idle()

	b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: card, Text: "Send the plan to the coordinator"})
	dev = b.start(r, card)
	b.act(r, card, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Back up before migration"})
	b.end(dev)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, card, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "Include backup"})
	b.end(coord)
	b.start(r, card)
}

func TestACPConsultationStalledHandoffInitialDecomposition(t *testing.T) {
	// Case 1 (bugs+impl-1): initial decomposition creates B (unaddressed pending) + C (depends_on: [B])
	// and ends turn without addressing B -> coordinator blocks as stalled, C's wake is preserved,
	// and once owner unblocks and B finishes, C runs automatically.
	b := board(t)
	r := b.create()
	coord := b.start(r, "coordinator")
	b.act(r, "coordinator", "", "start", RequestInput{})
	cB := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "B unaddressed pending", Consultation: true})
	cC := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "C depends on B", DependsOn: []string{cB}})
	b.end(coord)

	assertBlockedWithTurnOutcome(t, b, r, domain.Coordinator, "stalled", "no_handoff")
	assertCardPendingWakePreserved(t, b, r, cC)
	b.idle()

	// Owner unblocks coordinator -> coordinator addresses B, consults, approves, B finishes, C runs.
	b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Please consult B now"})
	coord = claimNextParticipant(t, b, r, domain.Coordinator)
	b.act(r, "coordinator", "", "message", RequestInput{Recipient: cB, Text: "Consult on B"})
	b.end(coord)

	devB := claimNextParticipant(t, b, r, cB)
	b.act(r, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "B plan"})
	b.end(devB)

	coord = claimNextParticipant(t, b, r, domain.Coordinator)
	b.act(r, "coordinator", cB, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B plan approved"})
	b.end(coord)

	devB = claimNextParticipant(t, b, r, cB)
	b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 2})
	b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 3, Revision: strings.Repeat("c", 40)})
	b.end(devB)

	coord = claimNextParticipant(t, b, r, domain.Coordinator)
	b.act(r, "coordinator", cB, "move", RequestInput{State: "done", ExpectedVersion: 4, Reason: "B done"})
	b.end(coord)

	// Preserved deferred wake on C must now make C immediately claimable.
	claimNextParticipant(t, b, r, cC)

	// Interrupted-turn contrast: crash after add-card B (pending) + add-card C (depends on B)
	// must remain unknown/interrupted outcome, NOT stalled.
	bCrash := board(t)
	rCrash := bCrash.create()
	_ = bCrash.start(rCrash, "coordinator")
	bCrash.act(rCrash, "coordinator", "", "start", RequestInput{})
	cBCrash := bCrash.act(rCrash, "coordinator", "", "add-card", RequestInput{Title: "B crash", Consultation: true})
	bCrash.act(rCrash, "coordinator", "", "add-card", RequestInput{Title: "C crash", DependsOn: []string{cBCrash}})
	if err := bCrash.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertBlockedWithTurnOutcome(t, bCrash, rCrash, domain.Coordinator, "interrupted", "daemon_restart")
}

func TestACPConsultationStalledHandoffApproveCardOnPendingDep(t *testing.T) {
	// Case 2 (adversarial-2): consulted card C is approved with depends_on: [B] where B is an
	// unaddressed pending consultation card -> coordinator blocks as stalled and C's wake is preserved.
	setupConsultedCard := func(t *testing.T) (workBoard, string, string) {
		t.Helper()
		b := board(t)
		r := b.create()
		coord := b.start(r, "coordinator")
		b.act(r, "coordinator", "", "start", RequestInput{})
		cC := b.act(r, "coordinator", "", "add-card", RequestInput{Title: "C consulted", Consultation: true})
		b.act(r, "coordinator", "", "message", RequestInput{Recipient: cC, Text: "Consult on C"})
		b.end(coord)

		devC := claimNextParticipant(t, b, r, cC)
		b.act(r, cC, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "C plan ready"})
		b.end(devC)
		return b, r, cC
	}

	b1, r1, cC1 := setupConsultedCard(t)
	coord1 := claimNextParticipant(t, b1, r1, domain.Coordinator)
	cB1 := b1.act(r1, "coordinator", "", "add-card", RequestInput{Title: "B unaddressed pending", Consultation: true})
	b1.act(r1, "coordinator", cC1, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "C approved after B", DependsOn: []string{cB1}})
	b1.end(coord1)

	assertBlockedWithTurnOutcome(t, b1, r1, domain.Coordinator, "stalled", "no_handoff")
	assertCardPendingWakePreserved(t, b1, r1, cC1)
	b1.idle()

	// Contrast: if coordinator also addresses B in the same turn, handoff is runnable -> ClaimProjectWork claims B.
	b2, r2, cC2 := setupConsultedCard(t)
	coord2 := claimNextParticipant(t, b2, r2, domain.Coordinator)
	cB2 := b2.act(r2, "coordinator", "", "add-card", RequestInput{Title: "B addressed pending", Consultation: true})
	b2.act(r2, "coordinator", cC2, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "C approved after B", DependsOn: []string{cB2}})
	b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: cB2, Text: "Consult on B now"})
	b2.end(coord2)

	claimNextParticipant(t, b2, r2, cB2)
}

func setupWaitingDevAndConsultedCard(t *testing.T, withReviewCard bool) (b workBoard, reqID, cardA, cardB, cardD string) {
	t.Helper()
	b = board(t)
	reqID = b.create()
	coord := b.start(reqID, "coordinator")
	b.act(reqID, "coordinator", "", "start", RequestInput{})
	cardA = b.act(reqID, "coordinator", "", "add-card", RequestInput{Title: "A waiting for reply"})
	if withReviewCard {
		cardD = b.act(reqID, "coordinator", "", "add-card", RequestInput{Title: "D ready for review"})
	}
	b.end(coord)

	// A consumes its work wake and asks coordinator a question.
	devA := claimNextParticipant(t, b, reqID, cardA)
	b.act(reqID, cardA, cardA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(reqID, cardA, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Need clarification on A"})
	b.end(devA)

	// Coordinator consults B without replying to A yet.
	coord = claimNextParticipant(t, b, reqID, domain.Coordinator)
	cardB = b.act(reqID, "coordinator", "", "add-card", RequestInput{Title: "B last consultation", Consultation: true})
	b.act(reqID, "coordinator", "", "message", RequestInput{Recipient: cardB, Text: "Consult on B"})
	b.end(coord)

	devB := claimNextParticipant(t, b, reqID, cardB)
	b.act(reqID, cardB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "B should depend on A"})
	b.end(devB)

	if withReviewCard {
		// Consume coordinator wake from B's reply by letting D submit to review (D is runnable).
		coord = claimNextParticipant(t, b, reqID, domain.Coordinator)
		b.act(reqID, "coordinator", "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "waiting for D before approving B"})
		b.end(coord)
		submitDirectCardToReview(b, reqID, cardD, strings.Repeat("d", 40))
	}
	return b, reqID, cardA, cardB, cardD
}

func finishCardAAndVerifyBStarts(t *testing.T, b workBoard, reqID, cardA, cardB, rev string) {
	t.Helper()
	devA := claimNextParticipant(t, b, reqID, cardA)
	b.act(reqID, cardA, cardA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	b.end(devA)

	coord := claimNextParticipant(t, b, reqID, domain.Coordinator)
	b.act(reqID, "coordinator", cardA, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "A accepted"})
	b.end(coord)

	// Preserved deferred wake on B must automatically start B once A is done.
	claimNextParticipant(t, b, reqID, cardB)
}

func TestACPConsultationApproveLastPendingDependingOnWaitingDev(t *testing.T) {
	// Round 4 adversarial-1: A consumed its wake and asked coordinator; coordinator approves
	// the last consultation card B with depends_on=[A] WITHOUT replying to A ->
	// coordinator blocks (stalled/no_handoff + work_blocked), B's wake is preserved, and after
	// owner unblocks and A finishes, B starts automatically.
	b1, r1, cA1, cB1, _ := setupWaitingDevAndConsultedCard(t, false)
	coord1 := claimNextParticipant(t, b1, r1, domain.Coordinator)
	b1.act(r1, "coordinator", cB1, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B depends on A", DependsOn: []string{cA1}})
	b1.end(coord1)

	assertBlockedWithTurnOutcome(t, b1, r1, domain.Coordinator, "stalled", "no_handoff")
	assertCardPendingWakePreserved(t, b1, r1, cB1)
	b1.idle()

	b1.act(r1, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Please answer A"})
	coord1 = claimNextParticipant(t, b1, r1, domain.Coordinator)
	b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: cA1, Text: "Answer for A"})
	b1.end(coord1)
	finishCardAAndVerifyBStarts(t, b1, r1, cA1, cB1, strings.Repeat("e", 40))

	// Contrast: approving B with depends_on=[A] AND replying to A in the same turn is a valid handoff.
	b2, r2, cA2, cB2, _ := setupWaitingDevAndConsultedCard(t, false)
	coord2 := claimNextParticipant(t, b2, r2, domain.Coordinator)
	b2.act(r2, "coordinator", cB2, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B depends on A", DependsOn: []string{cA2}})
	b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: cA2, Text: "Answer for A in same turn"})
	b2.end(coord2)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != cA2 || rm2.Live.Queued[0].QueueReason != "directed_message" {
		t.Fatalf("contrast: expected only directed A queued, got %+v", rm2.Live.Queued)
	}
	finishCardAAndVerifyBStarts(t, b2, r2, cA2, cB2, strings.Repeat("f", 40))

	// Interrupted-turn contrast: RecoverACP after approve-card B --depends-on [A] stays interrupted/daemon_restart.
	b3, r3, cA3, cB3, _ := setupWaitingDevAndConsultedCard(t, false)
	_ = claimNextParticipant(t, b3, r3, domain.Coordinator)
	b3.act(r3, "coordinator", cB3, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B depends on A before crash", DependsOn: []string{cA3}})
	if err := b3.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertBlockedWithTurnOutcome(t, b3, r3, domain.Coordinator, "interrupted", "daemon_restart")
}

func TestACPConsultationApproveLastPendingWithDoneInSameTurn(t *testing.T) {
	// Round 4 handed_off=2 variant: D -> done and approve-card B --depends-on [A] in the same
	// coordinator turn without replying to waiting A -> coordinator wakes (no silent hang),
	// RequestMetrics reports coordinator queued with QueuedSince, and if coordinator still omits
	// replying to A on the follow-up turn it blocks as stalled (zero loop).
	b1, r1, cA1, cB1, cD1 := setupWaitingDevAndConsultedCard(t, true)
	coord1 := claimNextParticipant(t, b1, r1, domain.Coordinator)
	b1.act(r1, "coordinator", cD1, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "D accepted"})
	b1.act(r1, "coordinator", cB1, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B depends on A", DependsOn: []string{cA1}})
	b1.end(coord1)

	rm1, err := b1.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r1, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm1.Live.Queued) != 1 || rm1.Live.Queued[0].Participant != domain.Coordinator || rm1.Live.Queued[0].QueuedSince == nil {
		t.Fatalf("expected coordinator fallback wake with QueuedSince after done D + approve B(dep A), got %+v", rm1.Live.Queued)
	}
	coord1 = claimNextParticipant(t, b1, r1, domain.Coordinator)
	b1.act(r1, "coordinator", "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "still forgot to reply to A"})
	b1.end(coord1)

	assertBlockedWithTurnOutcome(t, b1, r1, domain.Coordinator, "stalled", "no_handoff")
	assertCardPendingWakePreserved(t, b1, r1, cB1)

	// Contrast: done D + approve-card B --depends-on [A] + message A in the same turn hands off directly to A.
	b2, r2, cA2, cB2, cD2 := setupWaitingDevAndConsultedCard(t, true)
	coord2 := claimNextParticipant(t, b2, r2, domain.Coordinator)
	b2.act(r2, "coordinator", cD2, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "D accepted"})
	b2.act(r2, "coordinator", cB2, "approve-card", RequestInput{ExpectedVersion: 1, Reason: "B depends on A", DependsOn: []string{cA2}})
	b2.act(r2, "coordinator", "", "message", RequestInput{Recipient: cA2, Text: "Answer for A alongside done D"})
	b2.end(coord2)

	rm2, err := b2.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r2, Period: MetricsPeriod{AsOf: time.Now().UTC().Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rm2.Live.Queued) != 1 || rm2.Live.Queued[0].Participant != cA2 || rm2.Live.Queued[0].QueueReason != "directed_message" {
		t.Fatalf("contrast: expected only directed A queued after done D + approve B + message A, got %+v", rm2.Live.Queued)
	}
	finishCardAAndVerifyBStarts(t, b2, r2, cA2, cB2, strings.Repeat("1", 40))
}

func TestClaimACPWithProfileAndPromptStartEpicGoalGating(t *testing.T) {
	b := board(t)
	req1, req2, view := createLinkedPair(t, b.Store, b.project)

	// Legacy ClaimACPWithProfile blocks unapproved linked requests (even when directed=1).
	b.act(req1, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "directed before approval"})
	a, err := b.ClaimACPWithProfile(t.Context(), b.project, nil)
	if err != nil || a != nil {
		t.Fatalf("expected nil claim before approval, got %+v err=%v", a, err)
	}

	// Approve v1 -> ClaimACPWithProfile claims req1 with goal v1 pinned.
	mustDecideEpicGoal(t, b.Store, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.project, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	c1, err := b.ClaimACPWithProfile(t.Context(), b.project, nil)
	if err != nil || c1 == nil || c1.RequestID != req1 || c1.ApprovedGoalVersion != 1 {
		t.Fatalf("expected req1 v1 claim, got %+v err=%v", c1, err)
	}
	if err := b.StartACPPromptWithMeta(t.Context(), c1, "sess-1", "prof-1", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	// Session switch on subsequent turn does not invalidate approved v1.
	b.act(req1, domain.Coordinator, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "v1 turn 1"})
	b.end(c1)

	// Claim req2 under v1, then revise to v2 AND approve v2 before StartACPPromptWithMeta:
	// the v1 setup claim MUST be rejected as ErrACPNoLongerReady (not allowed onto v2).
	c2, err := b.ClaimACPWithProfile(t.Context(), b.project, nil)
	if err != nil || c2 == nil || c2.RequestID != req2 || c2.ApprovedGoalVersion != 1 {
		t.Fatalf("expected req2 v1 claim, got %+v err=%v", c2, err)
	}
	mustReviseEpicGoal(t, b.Store, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       b.project,
		ExpectedVersion: 1,
		Goal:            "Revised v2 before prompt start",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v2", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   []domain.EpicGoalDeliveryItem{{Key: "feature-a", Title: "A", CriteriaIDs: []string{"auth-cache"}}},
	})
	mustDecideEpicGoal(t, b.Store, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.project, ExpectedVersion: 2, Decision: domain.EpicGoalDecisionApproved,
	})
	if err := b.StartACPPromptWithMeta(t.Context(), c2, "sess-2", "prof-2", ACPTurnStart{}); !errors.Is(err, ErrACPNoLongerReady) {
		t.Fatalf("expected ErrACPNoLongerReady for stale v1 setup claim after v2 approval, got %v", err)
	}
	if err := b.ReleaseACPSetup(t.Context(), c2, "prof-2", ACPTurnStart{}); err != nil {
		t.Fatalf("ReleaseACPSetup: %v", err)
	}

	// Setup failure on a stale setup claim releases cleanly via releaseACPSetup instead of blocking.
	c2v2, err := b.ClaimACPWithProfile(t.Context(), b.project, nil)
	if err != nil || c2v2 == nil || c2v2.ApprovedGoalVersion != 2 {
		t.Fatalf("expected fresh v2 claim after release, got %+v err=%v", c2v2, err)
	}
	mustReviseEpicGoal(t, b.Store, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       b.project,
		ExpectedVersion: 2,
		Goal:            "Revised v3 during setup",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v3", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   []domain.EpicGoalDeliveryItem{{Key: "feature-a", Title: "A", CriteriaIDs: []string{"auth-cache"}}},
	})
	mustDecideEpicGoal(t, b.Store, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.project, ExpectedVersion: 3, Decision: domain.EpicGoalDecisionApproved,
	})
	if err := b.FinishACPWithObservation(t.Context(), c2v2, "adapter spawn failed", ACPTurnFinish{FailureKind: "spawn"}); err != nil {
		t.Fatalf("FinishACPWithObservation on stale setup claim: %v", err)
	}
	var phase string
	if err := b.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", c2v2.RequestID, c2v2.Participant).Scan(&phase); err != nil || phase != "idle" {
		t.Fatalf("expected stale setup failure released to idle, got phase=%q err=%v", phase, err)
	}
}
