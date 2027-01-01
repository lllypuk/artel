package store

import (
	"encoding/json"
	"fmt"
	"slices"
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
	return b.act("", "owner", "", "create", RequestInput{ProjectID: b.project, Goal: "isolated local fixture", ProtocolVersion: domain.RequestProtocolReviewFlow})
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
	b.act(a, "coordinator", a1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "please fix the scenario"})
	b.end(review)
	fix = b.start(a, a1) // Coordinator rework wakes developer without an extra message.
	b.act(a, a1, a1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 4, Revision: strings.Repeat("b", 40)})
	b.end(fix)
	review = b.start(a, "coordinator")
	b.act(a, "coordinator", a1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "checked revised scenario"})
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
	b.act(r, "coordinator", id, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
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
	if err == nil || !strings.Contains(err.Error(), "unaccepted dependency") {
		t.Fatal("dependency guard", err)
	}
	b.act(r, dependent, "", "message", RequestInput{Recipient: a, Text: "the greeting file"})
	b.end(reply)
	first = b.start(r, a)
	b.act(r, a, a, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.Repeat("a", 40)})
	b.end(first)
	coord = b.start(r, "coordinator")
	b.act(r, "coordinator", a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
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
	b.act(r, "coordinator", one, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified first candidate"})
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
	b.act(r, "coordinator", two, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified candidate"})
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
	r := b.createLegacy()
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
		b.act(r, "coordinator", cardID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: startVer + 2, Reason: "verified"})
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
	b.act(r1, "coordinator", cDirect, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "direct done"})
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
	b2.act(r2, "coordinator", cDirect2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "direct 2 done"})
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
	b1.act(r1, "coordinator", cA1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A1 done"})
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
	b2.act(r2, "coordinator", cA2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A2 done unlocks C2"})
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
	b3.act(r3, "coordinator", cA3, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A3 done first"})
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
	b4.act(r4, "coordinator", cA4, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A4 done"})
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
	b5.act(r5, "coordinator", cA5, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A5 done before crash"})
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
	b1.act(r1, "coordinator", cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A accepted"})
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
	b2.act(r2, "coordinator", cA2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A2 accepted"})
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
	b.act(r, "coordinator", cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B done"})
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
	b.act(reqID, "coordinator", cardA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A accepted"})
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
	b1.act(r1, "coordinator", cD1, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "D accepted"})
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
	b2.act(r2, "coordinator", cD2, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "D accepted"})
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

func (b workBoard) createReviewFlow() string {
	b.Helper()
	return b.create()
}

func (b workBoard) createLegacy() string {
	b.Helper()
	reqID := b.create()
	if _, err := b.db.ExecContext(b.Context(), "UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?", reqID); err != nil {
		b.Fatal(err)
	}
	return reqID
}

func evalSQLDependenciesReady(t *testing.T, s *Store, reqID, cardID string) bool {
	t.Helper()
	var ready bool
	err := s.db.QueryRowContext(t.Context(), `SELECT `+dependenciesReady+`
 FROM request_cards c
 JOIN work_requests r ON r.id=c.request_id
 WHERE c.request_id=? AND c.id=?`, reqID, cardID).Scan(&ready)
	if err != nil {
		t.Fatalf("eval SQL dependenciesReady(%s): %v", cardID, err)
	}
	return ready
}

func evalGoDependenciesReady(t *testing.T, s *Store, reqID, cardID string) bool {
	t.Helper()
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	rt := requestTx{ctx: t.Context(), tx: tx, RequestTarget: RequestTarget{RequestID: reqID}}
	var rawReq []byte
	if err := tx.QueryRowContext(t.Context(), "SELECT record FROM work_requests WHERE id=?", reqID).Scan(&rawReq); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawReq, &rt.request); err != nil {
		t.Fatal(err)
	}
	c, err := rt.card(cardID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.request.UsesReviewFlow() {
		_, err = rt.requireDependenciesAccepted(c.DependsOn)
		return err == nil
	}
	return rt.requireDependenciesDone(c.DependsOn) == nil
}

func assertDepsReadyParity(t *testing.T, s *Store, reqID, cardID string, want bool, label string) {
	t.Helper()
	gotGo := evalGoDependenciesReady(t, s, reqID, cardID)
	gotSQL := evalSQLDependenciesReady(t, s, reqID, cardID)
	if gotGo != want || gotSQL != want {
		t.Fatalf("%s: depsReady mismatch go=%v sql=%v want=%v", label, gotGo, gotSQL, want)
	}
}

func TestReviewFlowDependenciesReadySQLMatchesGo(t *testing.T) {
	b := board(t)
	req := b.createReviewFlow()
	coord := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, "", "start", RequestInput{})
	cA := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	cA2 := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "A2"})
	cB := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA, cA2}})
	cC := b.act(req, domain.Coordinator, "", "add-card", RequestInput{Title: "C", DependsOn: []string{cB}})
	b.end(coord)

	shaA1 := strings.Repeat("1", 40)
	shaA2 := strings.Repeat("2", 40)
	shaB1 := strings.Repeat("3", 40)
	shaA3 := strings.Repeat("4", 40)

	assertDepsReadyParity(t, b.Store, req, cA, true, "no deps")
	assertDepsReadyParity(t, b.Store, req, cB, false, "planned deps")

	// Submit A (pending_review) -> still not accepted.
	b.act(req, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(req, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA1})
	assertDepsReadyParity(t, b.Store, req, cB, false, "A pending_review")

	// Accept A, A2 still planned -> diamond B still false.
	b.act(req, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A accepted"})
	assertDepsReadyParity(t, b.Store, req, cB, false, "diamond half-accepted")

	// Submit A2, advance to testing, accept A2 -> diamond B ready!
	b.act(req, cA2, cA2, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(req, cA2, cA2, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA2})
	b.act(req, domain.Coordinator, cA2, "move", RequestInput{State: "testing", ExpectedVersion: 3, Reason: "to testing"})
	b.act(req, domain.Coordinator, cA2, "move", RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "A2 accepted in testing"})
	assertDepsReadyParity(t, b.Store, req, cB, true, "diamond both accepted")

	// Submit and accept B -> C ready!
	b.act(req, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(req, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1})
	b.act(req, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "B accepted"})
	assertDepsReadyParity(t, b.Store, req, cC, true, "transitive A,A2->B->C accepted")

	// Snapshot B's accepted record before reworking A, to verify stale transitive pin detection.
	var staleBRecord string
	if err := b.db.QueryRowContext(t.Context(), "SELECT record FROM request_cards WHERE id=?", cB).Scan(&staleBRecord); err != nil {
		t.Fatal(err)
	}

	// Rework A -> B becomes reverify_required, C not ready.
	b.act(req, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix A"})
	assertDepsReadyParity(t, b.Store, req, cB, false, "A rework_requested")
	assertDepsReadyParity(t, b.Store, req, cC, false, "B reverify_required")

	// Inject stale B acceptance while A is still reworked -> transitive check MUST reject C in both Go and SQL.
	if _, err := b.db.ExecContext(t.Context(), "UPDATE request_cards SET record=? WHERE id=?", staleBRecord, cB); err != nil {
		t.Fatal(err)
	}
	assertDepsReadyParity(t, b.Store, req, cC, false, "stale accepted B with reworked A")

	// Resubmit & re-accept A with new revision/version while B still pins old A version/revision -> C MUST remain false!
	b.act(req, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: shaA3})
	b.act(req, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A re-accepted"})
	assertDepsReadyParity(t, b.Store, req, cC, false, "stale pin on B after A re-accepted")

	// Missing dependency card and cyclic dependency in DB both return false in Go and SQL.
	if _, err := b.db.ExecContext(t.Context(), "UPDATE request_cards SET record=json_set(record,'$.depends_on',json_array(?)) WHERE id=?", uuid.NewV4().String(), cC); err != nil {
		t.Fatal(err)
	}
	assertDepsReadyParity(t, b.Store, req, cC, false, "missing dependency")
	if _, err := b.db.ExecContext(t.Context(), "UPDATE request_cards SET record=json_set(record,'$.depends_on',json_array(?)) WHERE id=?", cC, cC); err != nil {
		t.Fatal(err)
	}
	assertDepsReadyParity(t, b.Store, req, cC, false, "self-cycle dependency")

	// Legacy contrast: only state=='done' satisfies legacy dependenciesReady.
	leg := b.createLegacy()
	cLeg := b.start(leg, domain.Coordinator)
	b.act(leg, domain.Coordinator, "", "start", RequestInput{})
	lA := b.act(leg, domain.Coordinator, "", "add-card", RequestInput{Title: "LA"})
	lB := b.act(leg, domain.Coordinator, "", "add-card", RequestInput{Title: "LB", DependsOn: []string{lA}})
	b.end(cLeg)
	assertDepsReadyParity(t, b.Store, leg, lB, false, "legacy dep planned")
	b.act(leg, lA, lA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(leg, lA, lA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA1})
	assertDepsReadyParity(t, b.Store, leg, lB, false, "legacy dep review")
	b.act(leg, domain.Coordinator, lA, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "done"})
	assertDepsReadyParity(t, b.Store, leg, lB, true, "legacy dep done")
}

// TestReviewFlowDependenciesReadyDenseDAGAndCycles verifies that the SQLite
// reviewFlowDependenciesReady CTE deduplicates reachable dependency nodes
// (avoiding exponential 2^N path enumeration on dense DAGs) while still
// rejecting self-cycles and 2-node/3-node cycles among otherwise valid
// accepted dependency rows.
func TestReviewFlowDependenciesReadyDenseDAGAndCycles(t *testing.T) {
	b := board(t)
	req := b.createReviewFlow()
	coord := b.start(req, domain.Coordinator)
	b.act(req, domain.Coordinator, "", "start", RequestInput{})

	// Build a dense 26-card DAG: card i depends on all cards 0..i-1.
	// With UNION ALL this would enumerate 2^25 - 1 = 33,554,431 paths.
	// Seed the 25 accepted prerequisite cards in one transaction to avoid 100
	// setup round-trips while keeping the exact 26-card dense DAG structure.
	const prereqCount = 25
	cardIDs := make([]string, 0, prereqCount+1)
	tx, err := b.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range prereqCount {
		id := uuid.NewV4().String()
		sha := fmt.Sprintf("%040x", i+1)
		deps := slices.Clone(cardIDs)
		pins := make([]domain.CardDependencyAcceptance, len(deps))
		for j, depID := range deps {
			pins[j] = domain.CardDependencyAcceptance{CardID: depID, Version: 4, Revision: fmt.Sprintf("%040x", j+1)}
		}
		card := domain.RequestCard{
			ID:           id,
			RequestID:    req,
			Title:        fmt.Sprintf("Dense-%02d", i),
			Developer:    id,
			DependsOn:    deps,
			State:        "review",
			ReviewStatus: domain.CardReviewStatusAccepted,
			ReviewRound:  1,
			Revision:     sha,
			Version:      4,
			Acceptance: &domain.CardAcceptance{
				Version:      4,
				Revision:     sha,
				Author:       domain.Coordinator,
				Reason:       "accepted",
				AcceptedAt:   "2026-12-24T12:00:00Z",
				Dependencies: pins,
			},
		}
		raw, err := json.Marshal(card)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)", id, req, string(raw), "2026-12-24T12:00:00Z"); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		cardIDs = append(cardIDs, id)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	target := b.act(req, domain.Coordinator, "", "add-card", RequestInput{
		Title:     fmt.Sprintf("Dense-%02d", prereqCount),
		DependsOn: slices.Clone(cardIDs),
	})
	b.end(coord)

	start := time.Now()
	assertDepsReadyParity(t, b.Store, req, target, true, "25-card dense DAG")
	// 15s allows for pure-Go SQLite under -race CPU contention (~2.6s) while
	// still failing immediately on an exponential 33.5M-path regression.
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("dense 25-card DAG readiness took too long: %v", elapsed)
	}

	// Cycle detection: synthesize accepted dependency rows with valid-looking
	// pins forming self-cycles, 2-node cycles, and 3-node cycles so only cycle
	// detection rejects them.
	makeAcceptedCycleCard := func(reqID, id string, deps []string, sha string) string {
		pins := make([]domain.CardDependencyAcceptance, len(deps))
		for i, depID := range deps {
			pins[i] = domain.CardDependencyAcceptance{CardID: depID, Version: 4, Revision: sha}
		}
		card := domain.RequestCard{
			ID:           id,
			RequestID:    reqID,
			Title:        "Cycle " + id[:8],
			Developer:    id,
			DependsOn:    deps,
			State:        "review",
			ReviewStatus: domain.CardReviewStatusAccepted,
			ReviewRound:  1,
			Revision:     sha,
			Version:      4,
			Acceptance: &domain.CardAcceptance{
				Version:      4,
				Revision:     sha,
				Author:       domain.Coordinator,
				Reason:       "synthetic accepted",
				AcceptedAt:   "2026-12-24T12:00:00Z",
				Dependencies: pins,
			},
		}
		raw, err := json.Marshal(card)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	insertCard := func(reqID, id, rec string) {
		if _, err := b.db.ExecContext(t.Context(), "INSERT OR REPLACE INTO request_cards(id,request_id,record) VALUES(?,?,?)", id, reqID, rec); err != nil {
			t.Fatal(err)
		}
	}

	sha := strings.Repeat("a", 40)
	cycReq := b.createReviewFlow()
	cCoord := b.start(cycReq, domain.Coordinator)
	b.act(cycReq, domain.Coordinator, "", "start", RequestInput{})
	nA := b.act(cycReq, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	nB := b.act(cycReq, domain.Coordinator, "", "add-card", RequestInput{Title: "B"})
	nD := b.act(cycReq, domain.Coordinator, "", "add-card", RequestInput{Title: "D"})
	nTarget := b.act(cycReq, domain.Coordinator, "", "add-card", RequestInput{Title: "Target", DependsOn: []string{nA}})
	b.end(cCoord)

	// 1) Self-cycle on dependency A (target -> A -> A).
	insertCard(cycReq, nA, makeAcceptedCycleCard(cycReq, nA, []string{nA}, sha))
	assertDepsReadyParity(t, b.Store, cycReq, nTarget, false, "dependency self-cycle")

	// 2) 2-node cycle in dependencies (target -> A <-> B).
	insertCard(cycReq, nA, makeAcceptedCycleCard(cycReq, nA, []string{nB}, sha))
	insertCard(cycReq, nB, makeAcceptedCycleCard(cycReq, nB, []string{nA}, sha))
	assertDepsReadyParity(t, b.Store, cycReq, nTarget, false, "2-node dependency cycle")

	// 3) 3-node cycle in dependencies (target -> A -> B -> D -> A).
	insertCard(cycReq, nA, makeAcceptedCycleCard(cycReq, nA, []string{nB}, sha))
	insertCard(cycReq, nB, makeAcceptedCycleCard(cycReq, nB, []string{nD}, sha))
	insertCard(cycReq, nD, makeAcceptedCycleCard(cycReq, nD, []string{nA}, sha))
	assertDepsReadyParity(t, b.Store, cycReq, nTarget, false, "3-node dependency cycle")

	// 4) Break the 3-node cycle (D has no deps) -> ready!
	insertCard(cycReq, nD, makeAcceptedCycleCard(cycReq, nD, nil, sha))
	assertDepsReadyParity(t, b.Store, cycReq, nTarget, true, "broken cycle is ready")
}

func assertWakeState(t *testing.T, s *Store, reqID, participant string, wantWake, wantConsumed int, wantDirected bool, wantPhase string) {
	t.Helper()
	var wake, consumed int
	var directed bool
	var phase string
	if err := s.db.QueryRowContext(t.Context(),
		"SELECT wake, consumed, directed, phase FROM acp_assignments WHERE request_id=? AND participant=?",
		reqID, participant).Scan(&wake, &consumed, &directed, &phase); err != nil {
		t.Fatal(err)
	}
	if wake != wantWake || consumed != wantConsumed || directed != wantDirected || phase != wantPhase {
		t.Fatalf("assignment(%s): got wake=%d consumed=%d directed=%v phase=%q, want %d %d %v %q",
			participant, wake, consumed, directed, phase, wantWake, wantConsumed, wantDirected, wantPhase)
	}
}

func TestACPReviewFlowReworkResubmitAcceptAndDependencyRestorationWakes(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)
	sha4 := strings.Repeat("d", 40)

	// Subcase 1: Claiming B after A is accepted; rework uses work-wake (not directed=1);
	// directed message while dep unaccepted preserves work-wake and does not unlock moves;
	// revoking A and re-accepting restores started B (wake == consumed) exactly once.
	b := board(t)
	r := b.createReviewFlow()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
	b.end(coord)

	// Developer A submits -> coordinator wakes (B cannot start while A is pending_review).
	devA := b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.end(devA)

	// Coordinator sends directed message to B while A is still unaccepted.
	coord = b.start(r, domain.Coordinator)
	msgKey := uuid.NewV4().String()
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.Coordinator, Action: "message", Claim: coord.Claim}, msgKey, RequestInput{Recipient: cB, Text: "prepare context"}); err != nil {
		t.Fatal(err)
	}
	// Duplicate message replay with same key must not double-wake or fail.
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.Coordinator, Action: "message", Claim: coord.Claim}, msgKey, RequestInput{Recipient: cB, Text: "prepare context"}); err != nil {
		t.Fatal(err)
	}
	b.end(coord)

	// Directed B runs, cannot move planned->development because A is unaccepted, and its pending work-wake (wake=1, consumed=0) is preserved.
	devB := b.start(r, cB)
	assertWakeState(t, b.Store, r, cB, 1, 0, false, "running")
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: cB, CardID: cB, Action: "move", Claim: devB.Claim}, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}); err == nil {
		t.Fatal("directed message must not unlock planned->development when dependency A is unaccepted")
	}
	b.act(r, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "waiting for A acceptance"})
	b.end(devB)
	assertWakeState(t, b.Store, r, cB, 1, 0, false, "idle")

	// Coordinator requests rework on A -> ordinary work-wake (directed=0), NOT directed=1!
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "fix edge case"})
	assertWakeState(t, b.Store, r, cA, 2, 1, false, "idle")
	b.end(coord)

	// Developer A resubmits in-stage -> coordinator wakes.
	devA = b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 4, Revision: sha2})
	b.end(devA)

	// Coordinator accepts A -> B is now unlocked and claimed directly (no spurious coordinator wake).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "A accepted"})
	b.end(coord)

	// B starts development (consuming its wake: wake=1, consumed=1) and pauses by asking coordinator.
	devB = b.start(r, cB)
	assertWakeState(t, b.Store, r, cB, 1, 1, false, "running")
	b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "clarifying A contract"})
	b.end(devB)
	assertWakeState(t, b.Store, r, cB, 1, 1, false, "idle")

	// Coordinator reworks A -> invalidates started B (B version 2 -> 3, still development, wake=1 == consumed=1).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 6, Reason: "adjust A API"})
	b.end(coord)
	assertWakeState(t, b.Store, r, cB, 1, 1, false, "idle")

	// A resubmits -> coordinator re-accepts A -> started B (wake==consumed) MUST get exactly one runnable wake (wake=2, consumed=1)!
	devA = b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 7, Revision: sha3})
	b.end(devA)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 8, Reason: "A re-accepted"})
	assertWakeState(t, b.Store, r, cB, 2, 1, false, "idle")
	b.end(coord)

	// B resumes ONCE, submits to review with updated version 3.
	devB = b.start(r, cB)
	assertWakeState(t, b.Store, r, cB, 2, 2, false, "running")
	b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 3, Revision: sha4})
	b.end(devB)

	// Coordinator accepts B (last candidate!) and ends turn -> coordinator wakes to close (no hang).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B accepted"})
	b.end(coord)

	// Coordinator wakes and closes with atomic done -> zero follow-up wake or loop.
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "close", RequestInput{
		Revision:     sha4,
		Verification: "all checks green",
		Summary:      "Completed A and B",
		CardVersions: []string{cA + "@9", cB + "@5"},
	})
	b.end(coord)
	b.idle()
}

func TestACPReviewFlowReworkPendingWakeNotDoubledAndSubmittedWaitsForCoordinator(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)

	// Subcase A: B has assigned rework (wake > consumed) while A is also reworked.
	// Re-accepting A must NOT double B's wake, and B runs exactly once.
	b := board(t)
	r := b.createReviewFlow()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
	b.end(coord)

	devA := b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.end(devA)

	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok"})
	b.end(coord)

	devB := b.start(r, cB)
	b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha2})
	b.end(devB)

	// Coordinator reworks both A and B in the same turn -> A is runnable, B is rework_requested with wake=2 > consumed=1 (deferred on A).
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework A"})
	b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework B"})
	assertWakeState(t, b.Store, r, cB, 2, 1, false, "idle")
	b.end(coord)

	// A resubmits -> coordinator re-accepts A -> B already has wake=2 > consumed=1, MUST stay wake=2 (NOT 3)!
	devA = b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha3})
	b.end(devA)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A ok 2"})
	assertWakeState(t, b.Store, r, cB, 2, 1, false, "idle")
	b.end(coord)

	// B runs once and resubmits; coordinator accepts B and adds another card C in the SAME turn -> C runs directly!
	devB = b.start(r, cB)
	b.act(r, cB, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha4})
	b.end(devB)

	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "B ok"})
	cC := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "C follow-up", DependsOn: []string{cB}})
	b.end(coord)
	devC := b.start(r, cC)
	b.act(r, cC, cC, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cC, cC, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha4})
	b.end(devC)

	// Subcase B: Submitted B (reverify_required) after A is reworked and re-accepted ->
	// developer B MUST NOT be woken; ONLY coordinator wakes to re-verify B!
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 7, Reason: "rework A again"})
	b.end(coord)
	// B is now reverify_required (version 7->8), C is reverify_required.
	devA = b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 8, Revision: sha1})
	b.end(devA)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 9, Reason: "A ok 3"})
	assertWakeState(t, b.Store, r, cB, 2, 2, false, "idle")
	b.end(coord)
	// Coordinator (NOT developer B!) is claimed next to re-verify B.
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 8, Reason: "B re-accepted without dummy commit"})
	b.act(r, domain.Coordinator, cC, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "C re-accepted"})
	b.act(r, domain.Coordinator, "", "close", RequestInput{
		Revision:     sha4,
		Verification: "re-verified all",
		Summary:      "All re-verified and closed",
		CardVersions: []string{cA + "@10", cB + "@9", cC + "@5"},
	})
	b.end(coord)
	b.idle()
}

func TestACPReviewFlowDirectedMessageDoesNotSuppressReverification(t *testing.T) {
	t.Run("message_before_accept", func(t *testing.T) { checkReverificationWake(t, false) })
	t.Run("accept_while_blocked", func(t *testing.T) { checkReverificationWake(t, true) })
}

func checkReverificationWake(t *testing.T, blocked bool) {
	t.Helper()
	b := board(t)
	r := b.createReviewFlow()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	a := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	dep := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{a}})
	b.end(coord)

	submitDirectCardToReview(b, r, a, strings.Repeat("a", 40))
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ready"})
	b.end(coord)
	submitDirectCardToReview(b, r, dep, strings.Repeat("b", 40))
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "fix A"})
	b.end(coord)
	dev := b.start(r, a)
	b.act(r, a, a, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: strings.Repeat("c", 40)})
	b.end(dev)

	coord = b.start(r, domain.Coordinator)
	accept := RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "fixed"}
	if blocked {
		b.act(r, domain.Coordinator, "", "message", RequestInput{Recipient: dep, Text: "question for B"})
		b.end(coord)
		b.end(b.start(r, dep)) // no handoff
		assertBlockedWithTurnOutcome(t, b, r, dep, "stalled", "no_handoff")
		// Manual re-acceptance must preserve the coordinator's work but
		// cannot release the developer's block or dispatch either role.
		b.act(r, domain.Coordinator, a, "move", accept)
		b.idle()
		waiting, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r})
		if err != nil || len(waiting.Live.Queued) != 0 || len(waiting.Live.Blocked) != 1 {
			t.Fatalf("expected blocked request without dispatchable work: %+v err=%v", waiting.Live, err)
		}
		b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: dep, Text: "resume B"})
	} else {
		b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: dep, Text: "question for B"})
		b.act(r, domain.Coordinator, a, "move", accept)
		b.end(coord)
	}
	report, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r})
	if err != nil {
		t.Fatal(err)
	}
	if item, ok := queuedItemFromList(report.Live.Queued, domain.Coordinator); !ok || item.QueuedSince == nil {
		t.Errorf("missing timed coordinator wake for B: %+v", report.Live.Queued)
	}
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, dep, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B still valid"})
	closeInput := RequestInput{
		Revision: strings.Repeat("c", 40), Verification: "passed", Summary: "done",
		CardVersions: []string{a + "@7", dep + "@5"},
	}
	// The coordinator may try to close immediately after accepting B.
	closeTarget := RequestTarget{RequestID: r, Actor: domain.Coordinator, Action: "close", Claim: coord.Claim}
	_, err = b.MutateRequest(t.Context(), closeTarget, uuid.NewV4().String(), closeInput)
	assertStoreErrCode(t, err, "conflict")
	b.end(coord)
	// The message still gets its own turn, not an implementation wake.
	dev = b.start(r, dep)
	b.act(r, dep, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "answer"})
	b.end(dev)
	report, err = b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: r})
	if err != nil {
		t.Fatal(err)
	}
	var replyEnd string
	if err := b.db.QueryRowContext(t.Context(), "SELECT ended_at FROM acp_turns WHERE claim_id=?", dev.Claim).Scan(&replyEnd); err != nil {
		t.Fatal(err)
	}
	if item, ok := queuedItemFromList(report.Live.Queued, domain.Coordinator); !ok || item.QueuedSince == nil || *item.QueuedSince != replyEnd {
		t.Fatalf("want coordinator queued at reply end %s, got %+v", replyEnd, item)
	}
	coord = b.start(r, domain.Coordinator)
	closeTarget.Claim = coord.Claim
	if _, err := b.MutateRequest(t.Context(), closeTarget, uuid.NewV4().String(), closeInput); err != nil {
		t.Fatal(err)
	}
	b.end(coord)
	b.idle()
}

func TestReviewFlowManualCloseDuringDeveloperReply(t *testing.T) {
	for _, phase := range []string{"manual", "setup", "running"} {
		t.Run(phase, func(t *testing.T) {
			b := board(t)
			r := b.createReviewFlow()
			rev := strings.Repeat("a", 40)
			b.act(r, domain.Coordinator, "", "start", RequestInput{})
			card := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
			b.act(r, card, card, "move", RequestInput{State: "development", ExpectedVersion: 1})
			b.act(r, card, card, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
			b.act(r, domain.RequestOwner, "", "message", RequestInput{Recipient: card, Text: "question"})
			accept := RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ready"}
			closeInput := RequestInput{Revision: rev, Verification: "passed", Summary: "done"}
			if phase == "manual" {
				// Manual messages do not consume ACP wake flags.
				b.act(r, card, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "answer"})
				b.act(r, domain.Coordinator, card, "move", accept)
				b.act(r, domain.Coordinator, "", "close", closeInput)
				return
			}
			coord := b.start(r, domain.Coordinator)
			b.act(r, domain.Coordinator, card, "move", accept)
			b.end(coord)
			dev, err := b.ClaimACP(t.Context(), b.project)
			if err != nil || dev == nil || dev.Participant != card {
				t.Fatalf("want developer, got %+v err=%v", dev, err)
			}
			if phase == "running" {
				if err := b.StartACPPrompt(t.Context(), dev, uuid.NewV4().String(), "test-profile"); err != nil {
					t.Fatal(err)
				}
			}
			_, err = b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), closeInput)
			assertStoreErrCode(t, err, "conflict")
		})
	}
}

func TestACPReviewFlowNegativeGuardsBlockedDependentAndNoAutoNoHandoffRecovery(t *testing.T) {
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)

	b := board(t)
	r := b.createReviewFlow()
	coord := b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, "", "start", RequestInput{})
	cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "A"})
	cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cA}})
	b.end(coord)

	// Stale/expired claim rejected; wrong actor rejected.
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.Coordinator, CardID: cA, Action: "move", Claim: coord.Claim}, uuid.NewV4().String(), RequestInput{
		State: "development", ExpectedVersion: 1,
	}); err == nil {
		t.Fatal("expired claim must be rejected")
	}
	if _, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: cB, CardID: cA, Action: "move"}, uuid.NewV4().String(), RequestInput{
		State: "development", ExpectedVersion: 1,
	}); err == nil {
		t.Fatal("wrong developer must be rejected")
	}

	// Accept A -> B starts development and ends turn with NO handoff -> B blocks as stalled/no_handoff (no automatic recovery).
	devA := b.start(r, cA)
	b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	b.end(devA)
	coord = b.start(r, domain.Coordinator)
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A ok"})
	b.end(coord)

	devB := b.start(r, cB)
	b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.end(devB) // No handoff!
	assertBlockedWithTurnOutcome(t, b, r, cB, "stalled", "no_handoff")
	b.idle()

	// Even if A is reworked and re-accepted via static coordinator credential while B is blocked,
	// dependency restoration MUST NEVER clear phase='blocked' or wake B without owner intervention!
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework A"})
	b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha2})
	b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "re-accept A"})
	assertWakeState(t, b.Store, r, cB, 1, 1, false, "blocked")
	b.idle()
}

// Observable failure: when a started review_flow_v1 developer whose work wake
// was already consumed (wake == consumed) runs a directed turn while its
// prerequisite awaits reacceptance, StartACPPromptWithMeta clears directed=0
// and leaves wake == consumed. If a manual coordinator accepts the last
// prerequisite before that directed turn finishes, an idle-only restoration
// skips the running assignment and the developer returns to idle with ready
// dependencies and no pending continuation, getting stuck permanently idle.
// Coverage gap: existing restoration tests only accept prerequisites while the
// dependent developer is idle or blocked, not during a running or setup turn.
func TestACPReviewFlowDependencyRestorationDuringRunningAndSetupDirectedTurn(t *testing.T) {
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)

	setupWaitingDependent := func(t *testing.T) (workBoard, string, string, string) {
		t.Helper()
		b := board(t)
		r := b.createReviewFlow()

		coord := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "start", RequestInput{})
		cA := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "card A"})
		cB := b.act(r, domain.Coordinator, "", "add-card", RequestInput{Title: "card B", DependsOn: []string{cA}})
		b.end(coord)

		// A submits and is accepted.
		devA := b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cA, cA, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
		b.end(devA)

		coord = b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "A accepted"})
		b.end(coord)

		// B starts development (consuming wake: wake=1, consumed=1) and pauses by messaging coordinator.
		devB := b.start(r, cB)
		b.act(r, cB, cB, "move", RequestInput{State: "development", ExpectedVersion: 1})
		b.act(r, cB, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "waiting on contract confirmation"})
		b.end(devB)
		assertWakeState(t, b.Store, r, cB, 1, 1, false, "idle")

		// Coordinator reworks A -> B's dependency becomes unready while B stays in development with wake==consumed.
		coord = b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "rework A"})
		b.end(coord)

		// A resubmits (awaiting review; B's dependency is still unready!).
		devA = b.start(r, cA)
		b.act(r, cA, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha2})
		b.end(devA)

		// Coordinator posts a directed message to B while A still awaits review (setting B directed=1).
		coord = b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "message", RequestInput{Recipient: cB, Text: "status check while A is reviewed"})
		b.end(coord)
		assertWakeState(t, b.Store, r, cB, 1, 1, true, "idle")
		return b, r, cA, cB
	}

	t.Run("running_directed_turn_restores_single_work_continuation_and_queue_timing", func(t *testing.T) {
		b, r, cA, cB := setupWaitingDependent(t)

		// B starts its directed turn while A is STILL unaccepted -> directed cleared to 0, wake==consumed==1, phase='running'.
		devB := b.start(r, cB)
		assertWakeState(t, b.Store, r, cB, 1, 1, false, "running")

		// Manual coordinator accepts A BEFORE B finishes its directed turn!
		b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A accepted manually"})
		assertWakeState(t, b.Store, r, cB, 2, 1, false, "running")
		acceptTime := time.Now().UTC()

		// B finishes its directed turn with an addressed reply -> returns to idle with wake=2, consumed=1!
		b.act(r, cB, "", "message", RequestInput{Recipient: domain.RequestOwner, Text: "ready as soon as A is accepted"})
		beforeEnd := time.Now().UTC()
		b.end(devB)
		afterEnd := time.Now().UTC()
		assertWakeState(t, b.Store, r, cB, 2, 1, false, "idle")

		// RequestMetrics must report B queued as ready_for_slot with queued_since at the directed turn end.
		rep, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
			RequestID: r,
			Period:    MetricsPeriod{AsOf: afterEnd.Add(time.Second)},
		})
		if err != nil {
			t.Fatal(err)
		}
		var foundQueued *LiveQueuedItem
		for i := range rep.Live.Queued {
			if rep.Live.Queued[i].Participant == cB {
				foundQueued = &rep.Live.Queued[i]
				break
			}
		}
		if foundQueued == nil || foundQueued.QueueReason != "ready_for_slot" || foundQueued.QueuedSince == nil {
			t.Fatalf("expected %s queued as ready_for_slot with known queued_since, got %+v", cB, rep.Live.Queued)
		}
		qs, err := time.Parse(time.RFC3339Nano, *foundQueued.QueuedSince)
		if err != nil || qs.Before(beforeEnd) || qs.After(afterEnd) || qs.Before(acceptTime) {
			t.Fatalf("expected queued_since within [%s, %s] (and >= accept %s), got %q (err=%v)",
				beforeEnd.Format(time.RFC3339Nano), afterEnd.Format(time.RFC3339Nano), acceptTime.Format(time.RFC3339Nano), *foundQueued.QueuedSince, err)
		}

		// B MUST be claimed once (not stuck idle!), consume its restored wake, submit to review, and not loop.
		devB2 := b.start(r, cB)
		assertWakeState(t, b.Store, r, cB, 2, 2, false, "running")
		b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 3, Revision: sha3})
		b.end(devB2)
		assertWakeState(t, b.Store, r, cB, 2, 2, false, "idle")

		// Coordinator wakes to review B's submission; after accepting B and closing, board goes idle.
		coord := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B accepted"})
		b.end(coord)
		coord = b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "close", RequestInput{
			Revision:     sha3,
			Verification: "all green",
			Summary:      "done",
			CardVersions: []string{cA + "@7", cB + "@5"},
		})
		b.end(coord)
		b.idle()
	})

	t.Run("setup_directed_turn_restores_and_consumes_on_prompt_start_without_extra_turn", func(t *testing.T) {
		b, r, cA, cB := setupWaitingDependent(t)

		// Claim B into phase='setup' (before prompt starts).
		a, err := b.ClaimACP(t.Context(), b.project)
		if err != nil || a == nil || a.Participant != cB {
			t.Fatalf("expected claim for %s, got a=%+v err=%v", cB, a, err)
		}
		assertWakeState(t, b.Store, r, cB, 1, 1, true, "setup")

		// Manual coordinator accepts A while B is in setup -> wake becomes 2, consumed=1,
		// and coordinator is NOT spuriously woken.
		var coordWakeBefore, coordConsumedBefore int
		if err := b.db.QueryRowContext(t.Context(),
			"SELECT wake,consumed FROM acp_assignments WHERE request_id=? AND participant='coordinator'", r).
			Scan(&coordWakeBefore, &coordConsumedBefore); err != nil {
			t.Fatal(err)
		}
		b.act(r, domain.Coordinator, cA, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 6, Reason: "A accepted during B setup"})
		assertWakeState(t, b.Store, r, cB, 2, 1, true, "setup")
		assertWakeState(t, b.Store, r, domain.Coordinator, coordWakeBefore, coordConsumedBefore, false, "idle")

		// StartACPPromptWithMeta runs with deps now ready -> consumes wake (wake=2, consumed=2, directed=0).
		if err := b.StartACPPrompt(t.Context(), a, "sess-b", "test-profile"); err != nil {
			t.Fatal(err)
		}
		assertWakeState(t, b.Store, r, cB, 2, 2, false, "running")

		// B executes its work turn and submits to review -> no spurious extra wake!
		b.act(r, cB, cB, "move", RequestInput{State: "review", ExpectedVersion: 3, Revision: sha3})
		b.end(a)
		assertWakeState(t, b.Store, r, cB, 2, 2, false, "idle")

		// Coordinator reviews B, accepts, closes -> idle.
		coord := b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, cB, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B accepted"})
		b.end(coord)
		coord = b.start(r, domain.Coordinator)
		b.act(r, domain.Coordinator, "", "close", RequestInput{
			Revision:     sha3,
			Verification: "all green",
			Summary:      "done",
			CardVersions: []string{cA + "@7", cB + "@5"},
		})
		b.end(coord)
		b.idle()
	})
}
