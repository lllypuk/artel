package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustStartFlowCheck(t *testing.T, s *Store, unitID string, in StartFlowCheckInput) domain.FlowCheck {
	t.Helper()
	res, err := s.StartFlowCheck(t.Context(), unitID, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("start flow check failed: %v", err)
	}
	var c domain.FlowCheck
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// Observable failure: check attempts could collide on same SHA/new SHA, lose
// unfinished checks across reopen, spoof built-in revmux, or fail to record
// post-close CI in target_branch mode and late finish after delivery.
func TestFlowChecksLifecyclePersistenceAndBoundaries(t *testing.T) {
	base := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	now := base
	path := filepath.Join(t.TempDir(), "checks.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	s.SetACPClock(func() time.Time { return now })
	p := mustCreateProject(t, s, "checks-proj")

	baseSHA := strings.Repeat("0", 40)
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)

	r1, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "verify checks", FlowTargetBranch: "main"})
	now = base.Add(10 * time.Minute)

	// Two attempts on the same SHA, plus attempt 3 on a new SHA.
	c1 := mustStartFlowCheck(t, s, r1.FlowUnitID, StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha1,
	})
	// Identical repeat with a new key preserves ID and started_at.
	now = base.Add(12 * time.Minute)
	dupRes, err := s.StartFlowCheck(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha1,
	})
	if err != nil {
		t.Fatalf("identical check start repeat failed: %v", err)
	}
	var dupCheck domain.FlowCheck
	if err := json.Unmarshal(dupRes.Body, &dupCheck); err != nil || dupCheck.ID != c1.ID || dupCheck.StartedAt != c1.StartedAt {
		t.Fatalf("repeat altered check: want %+v got %+v err=%v", c1, dupCheck, err)
	}
	// Conflicting SHA on same (request, kind, attempt) returns 409.
	_, err = s.StartFlowCheck(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha2,
	})
	assertDomainCode(t, err, "conflict")

	// Attempt 2 same SHA + attempt 3 new SHA succeed; finish c1 and leave c2 open across reopen.
	now = base.Add(15 * time.Minute)
	if _, err := s.FinishFlowCheck(t.Context(), r1.FlowUnitID, c1.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomeFailed}); err != nil {
		t.Fatal(err)
	}
	// Conflicting second outcome rejected; identical repeat accepted.
	_, err = s.FinishFlowCheck(t.Context(), r1.FlowUnitID, c1.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomePassed})
	assertDomainCode(t, err, "conflict")
	if _, err := s.FinishFlowCheck(t.Context(), r1.FlowUnitID, c1.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomeFailed}); err != nil {
		t.Fatalf("identical finish repeat failed: %v", err)
	}

	c2 := mustStartFlowCheck(t, s, r1.FlowUnitID, StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 2, BaseRevision: baseSHA, HeadRevision: sha1,
	})
	now = base.Add(16 * time.Minute)
	c3 := mustStartFlowCheck(t, s, r1.FlowUnitID, StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindPreMR, Attempt: 3, BaseRevision: baseSHA, HeadRevision: sha2,
	})

	// Close & reopen DB: unfinished checks remain visible.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetACPClock(func() time.Time { return now })

	checks, err := s.FlowChecks(t.Context(), r1.FlowUnitID)
	if err != nil || len(checks) != 3 || checks[1].ID != c2.ID || checks[1].FinishedAt != nil || checks[2].ID != c3.ID {
		t.Fatalf("unfinished checks lost across reopen: %+v err=%v", checks, err)
	}
	assertFlowChecksPostCloseAndNegatives(t, s, p.ID, r1, c2.ID, baseSHA, sha2, &now, base)
}

func assertFlowChecksPostCloseAndNegatives(t *testing.T, s *Store, projectID string, r1 domain.Request, openCheckID, baseSHA, sha2 string, now *time.Time, base time.Time) {
	t.Helper()
	// Close r1 in target_branch mode; post-close CI start is permitted while unit awaits delivery.
	mustCompleteRequest(t, s, r1.ID, sha2, now, base.Add(20*time.Minute), base.Add(30*time.Minute))
	*now = base.Add(32 * time.Minute)
	ciCheck := mustStartFlowCheck(t, s, r1.FlowUnitID, StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindCI, Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha2,
	})
	*now = base.Add(40 * time.Minute)
	if _, err := s.ConfirmFlowDelivery(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), ConfirmFlowDeliveryInput{
		RequestID: r1.ID, Revision: sha2, DeliveredAt: base.Add(38 * time.Minute).Format(time.RFC3339Nano), TargetBranch: "main", TargetRevision: sha2,
	}); err != nil {
		t.Fatal(err)
	}

	// Starting a new check after terminal delivery is forbidden, but finishing an already started check succeeds.
	_, err := s.StartFlowCheck(t.Context(), r1.FlowUnitID, uuid.NewV4().String(), StartFlowCheckInput{
		RequestID: r1.ID, Kind: domain.FlowCheckKindCI, Attempt: 2, BaseRevision: baseSHA, HeadRevision: sha2,
	})
	assertDomainCode(t, err, "conflict")
	*now = base.Add(42 * time.Minute)
	if _, err := s.FinishFlowCheck(t.Context(), r1.FlowUnitID, ciCheck.ID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomePassed}); err != nil {
		t.Fatalf("late finish after terminal outcome failed: %v", err)
	}

	// Spoofing built-in revmux, invalid SHA, and foreign unit check finish all rejected.
	rOther, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: projectID, Goal: "other unit"})
	_, err = s.StartFlowCheck(t.Context(), rOther.FlowUnitID, uuid.NewV4().String(), StartFlowCheckInput{
		RequestID: rOther.ID, Kind: domain.FlowCheckKind("revmux"), Attempt: 1, BaseRevision: baseSHA, HeadRevision: sha2,
	})
	assertDomainCode(t, err, "invalid_request")
	_, err = s.StartFlowCheck(t.Context(), rOther.FlowUnitID, uuid.NewV4().String(), StartFlowCheckInput{
		RequestID: rOther.ID, Kind: domain.FlowCheckKindOther, Attempt: 1, BaseRevision: "badsha", HeadRevision: sha2,
	})
	assertDomainCode(t, err, "invalid_request")
	_, err = s.FinishFlowCheck(t.Context(), rOther.FlowUnitID, openCheckID, uuid.NewV4().String(), FinishFlowCheckInput{Outcome: domain.FlowCheckOutcomeUnknown})
	assertDomainCode(t, err, "not_found")
}

// Observable failure: responder_kind could be spoofed by non-owner participants,
// inferred from owner credentials when omitted, or fail to load alongside
// released_block, review started_at, and work_blocked events.
func TestFlowResponderKindAndMetricsLoaderEnrichment(t *testing.T) {
	base := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	now := base
	s, p := openFlowTestStore(t, &now)
	b := workBoard{t, s, p.ID}

	req, _, _ := mustCreateFlowRequest(t, s, RequestInput{ProjectID: p.ID, Goal: "responder check"})
	claim := b.start(req.ID, domain.Coordinator)
	b.act(req.ID, domain.Coordinator, "", "start", RequestInput{})
	decID := b.act(req.ID, domain.Coordinator, "", "ask", RequestInput{
		Question: "Pick strategy?", Scope: "request", Options: []string{"A", "B"}, Recommendation: "A",
	})

	// Non-owner participant attempting to set responder_kind is rejected 403.
	_, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.RequestOwner, Text: "spoof", ResponderKind: string(domain.ExternalAssistanceHuman),
	})
	assertDomainCode(t, err, "forbidden")

	// Owner answers decision with explicit initiator_agent responder_kind.
	now = base.Add(5 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.RequestOwner, DecisionID: decID, Action: "answer"}, uuid.NewV4().String(), RequestInput{
		Choice: "A", ResponderKind: string(domain.ExternalAssistanceInitiatorAgent),
	}); err != nil {
		t.Fatalf("owner answer with responder_kind failed: %v", err)
	}

	// Block coordinator turn, then release block with owner message declaring human responder_kind.
	now = base.Add(10 * time.Minute)
	if err := b.FinishACP(t.Context(), claim, "blocked for owner"); err != nil {
		t.Fatal(err)
	}
	now = base.Add(15 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "resume now", ResponderKind: string(domain.ExternalAssistanceHuman),
	}); err != nil {
		t.Fatalf("owner unblock message with responder_kind failed: %v", err)
	}
	// Owner message without responder_kind leaves it empty (never inferred as human).
	now = base.Add(16 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "plain follow-up",
	}); err != nil {
		t.Fatal(err)
	}

	tx, err := s.db.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ds, err := loadMetricsDataset(t.Context(), tx, p.ID, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.decisions[req.ID]) != 1 || ds.decisions[req.ID][0].ResponderKind != domain.ExternalAssistanceInitiatorAgent {
		t.Fatalf("expected initiator_agent decision responder_kind, got %+v", ds.decisions[req.ID])
	}
	var ownerMsgs []loadedMessage
	for _, m := range ds.messages[req.ID] {
		if m.Author == domain.RequestOwner {
			ownerMsgs = append(ownerMsgs, m)
		}
	}
	if len(ownerMsgs) != 2 || !ownerMsgs[0].ReleasedBlock || ownerMsgs[0].ResponderKind != domain.ExternalAssistanceHuman || ownerMsgs[1].ResponderKind != "" {
		t.Fatalf("unexpected loaded owner messages responder_kind/released_block: %+v", ownerMsgs)
	}
	if len(ds.blockEvents[req.ID]) != 1 || ds.blockEvents[req.ID][0].Participant != domain.Coordinator {
		t.Fatalf("expected 1 structured work_blocked event for coordinator, got %+v", ds.blockEvents[req.ID])
	}
}
