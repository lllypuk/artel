package store

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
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
	r, err := b.MutateRequest(b.Context(), RequestTarget{RequestID: request, Actor: actor, CardID: card, Action: action}, uuid.NewString(), in)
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
	if err = b.StartACPPrompt(b.Context(), a, uuid.NewString(), "test-profile"); err != nil {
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
	b.act(a, "coordinator", "", "message", RequestInput{Recipient: a1, Text: "please fix the scenario"})
	b.end(review)
	fix := b.start(a, a1) // Directed message to a submitted card.
	b.act(a, a1, a1, "move", RequestInput{State: "development", ExpectedVersion: 3})
	b.act(a, a1, a1, "move", RequestInput{State: "review", ExpectedVersion: 4, Revision: strings.Repeat("b", 40)})
	b.end(fix)
	review = b.start(a, "coordinator")
	b.act(a, "coordinator", a1, "move", RequestInput{State: "done", ExpectedVersion: 5, Reason: "checked revised scenario"})
	b.end(review)
	b.start(a, a2)
}

func TestACPRecoveryRequiresEvidenceOrExplicitOwnerInstruction(t *testing.T) {
	b := board(t)
	r := b.create()
	a, err := b.ClaimACP(t.Context(), b.project)
	if err != nil || a == nil {
		t.Fatal(a, err)
	}
	if err = b.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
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
	b.act(r, "coordinator", "", "close", RequestInput{Revision: strings.Repeat("d", 40), Verification: "checked"})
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
	_, err := b.MutateRequest(t.Context(), RequestTarget{RequestID: r, Actor: domain.RequestOwner, DecisionID: decision, Action: "answer"}, uuid.NewString(), RequestInput{Choice: "b"})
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
