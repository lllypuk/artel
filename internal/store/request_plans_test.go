package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustCreateProject(t *testing.T, s *Store, name string) domain.Project {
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
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "project.create", ProjectID: p.ID, Timestamp: p.CreatedAt, Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustCreateWorkRequest(t *testing.T, s *Store, projectID, goal string) domain.Request {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:       projectID,
		Goal:            goal,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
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
				t.Fatalf("StartACPPrompt(%s): %v", work.Assignment.Participant, err)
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

func assertDomainErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var derr *domain.Error
	if !errors.As(err, &derr) || derr.Code != wantCode {
		t.Fatalf("got err=%v want domain.Error{Code:%q}", err, wantCode)
	}
}

func mustStartPlanRequest(t *testing.T, s *Store, projectID, goal string) domain.Request {
	t.Helper()
	req := mustCreateWorkRequest(t, s, projectID, goal)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{
		Action:    "start",
		Actor:     domain.Coordinator,
		RequestID: req.ID,
	}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	return req
}

func mustAddPlanCard(t *testing.T, s *Store, requestID, title string, dependsOn []string, consultation bool) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{
		Action:    "add-card",
		Actor:     domain.Coordinator,
		RequestID: requestID,
	}, uuid.NewV4().String(), RequestInput{
		Title:        title,
		DependsOn:    dependsOn,
		Consultation: consultation,
	})
	if err != nil {
		t.Fatalf("add-card %q: %v", title, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func mustMutatePlanRequest(t *testing.T, s *Store, target RequestTarget, in RequestInput) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), in); err != nil {
		t.Fatalf("MutateRequest(%s): %v", target.Action, err)
	}
}

func mustSaveRequestPlan(t *testing.T, s *Store, target RequestTarget, key string, in SaveRequestPlanInput) (Result, domain.RequestPlanVersion) {
	t.Helper()
	res, err := s.SaveRequestPlan(t.Context(), target, key, in)
	if err != nil {
		t.Fatalf("SaveRequestPlan(%+v): %v", in, err)
	}
	var plan domain.RequestPlanVersion
	if err := json.Unmarshal(res.Body, &plan); err != nil {
		t.Fatal(err)
	}
	return res, plan
}

func assertPlanVersionConflict(t *testing.T, err error, wantCurrent int64) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != wantCurrent {
		t.Fatalf("expected conflict with CurrentVersion=%d, got %+v", wantCurrent, err)
	}
}

func assertPlanViewMatchesV2(t *testing.T, s *Store, reader RequestTarget, wantV1Cards []domain.RequestPlanCard, wantDiff domain.RequestPlanDiff) {
	t.Helper()
	view, err := s.ReadRequestPlan(t.Context(), reader, 0)
	if err != nil {
		t.Fatalf("ReadRequestPlan(%s): %v", reader.Actor, err)
	}
	if view.Current == nil || view.Previous == nil || view.Diff == nil {
		t.Fatalf("incomplete plan view for %s: %+v", reader.Actor, view)
	}
	if view.Current.Version != 2 || view.Previous.Version != 1 {
		t.Fatalf("unexpected versions for %s: curr=%d prev=%d", reader.Actor, view.Current.Version, view.Previous.Version)
	}
	if !reflect.DeepEqual(view.Previous.Cards, wantV1Cards) {
		t.Fatalf("v1 snapshot mutated after card edits: got %+v want %+v", view.Previous.Cards, wantV1Cards)
	}
	if !reflect.DeepEqual(*view.Diff, wantDiff) {
		t.Fatalf("diff mismatch for %s:\ngot  %+v\nwant %+v", reader.Actor, *view.Diff, wantDiff)
	}
}

func assertPlanViewNoPrivateCardFields(t *testing.T, view domain.RequestPlanView, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range forbidden {
		if strings.Contains(string(raw), needle) {
			t.Fatalf("plan view leaked private card field %q in %s", needle, raw)
		}
	}
}

// Observable failure: after cards change (approve-card edits title/depends_on,
// move updates state/revision/version) or after daemon restart/session switch,
// participants could see mutated historical links, fail to compare versions, or
// observe private fields of other cards in the plan response.
// Coverage gap: no existing store test covers versioned request plan snapshots
// or developer field isolation across plan reads.
func TestRequestPlanVersioningImmutabilityAndDeveloperIsolation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plans.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "plan-proj")
	req := mustStartPlanRequest(t, s, p.ID, "Plan versioning goal")

	c1 := mustAddPlanCard(t, s, req.ID, "Secret Card 1 Title", nil, false)
	c2 := mustAddPlanCard(t, s, req.ID, "Secret Card 2 Title", []string{c1.ID}, true)

	coord := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID}
	dev1 := RequestTarget{Actor: c1.ID, RequestID: req.ID}
	dev2 := RequestTarget{Actor: c2.ID, RequestID: req.ID}
	owner := RequestTarget{Actor: domain.RequestOwner, RequestID: req.ID}

	emptyView, err := s.ReadRequestPlan(t.Context(), dev1, 0)
	if err != nil || emptyView.RequestID != req.ID || emptyView.Current != nil || emptyView.Previous != nil || emptyView.Diff != nil {
		t.Fatalf("unexpected empty plan view: %+v err=%v", emptyView, err)
	}

	_, v1 := mustSaveRequestPlan(t, s, coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Stage 1: card A then card B.",
		CardIDs:         []string{c1.ID, c2.ID},
	})
	wantV1Cards := []domain.RequestPlanCard{
		{CardID: c1.ID, DependsOn: []string{}},
		{CardID: c2.ID, DependsOn: []string{c1.ID}},
	}
	if v1.Version != 1 || v1.Author != domain.Coordinator || !reflect.DeepEqual(v1.Cards, wantV1Cards) {
		t.Fatalf("unexpected v1: %+v", v1)
	}

	// Mutate cards after v1: move c1 to review; consult & approve c2 clearing depends_on
	// and changing title; add c3 depending on c1 and c2.
	const rev1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mustMutatePlanRequest(t, s, RequestTarget{Action: "move", Actor: c1.ID, RequestID: req.ID, CardID: c1.ID}, RequestInput{State: "development", ExpectedVersion: 1})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "move", Actor: c1.ID, RequestID: req.ID, CardID: c1.ID}, RequestInput{State: "review", ExpectedVersion: 2, Revision: rev1})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "message", Actor: domain.Coordinator, RequestID: req.ID}, RequestInput{Recipient: c2.ID, Text: "Review plan"})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "message", Actor: c2.ID, RequestID: req.ID}, RequestInput{Recipient: domain.Coordinator, Text: "Can run independently"})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "approve-card", Actor: domain.Coordinator, RequestID: req.ID, CardID: c2.ID}, RequestInput{
		ExpectedVersion: 1,
		Reason:          "Decouple c2 from c1",
		Title:           "Updated Private Title 2",
		DependsOn:       []string{},
	})
	c3 := mustAddPlanCard(t, s, req.ID, "Secret Card 3 Title", []string{c2.ID, c1.ID}, false)

	_, v2 := mustSaveRequestPlan(t, s, coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1,
		Text:            "Stage 2: c2 independent, c3 integrates c1+c2.",
		CardIDs:         []string{c2.ID, c3.ID},
	})
	if v2.Version != 2 {
		t.Fatalf("expected v2, got %+v", v2)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	wantDiff := domain.RequestPlanDiff{
		FromVersion:    1,
		ToVersion:      2,
		TextChanged:    true,
		AddedCardIDs:   []string{c3.ID},
		RemovedCardIDs: []string{c1.ID},
		ChangedDependsOn: []domain.RequestPlanCardDepsChange{
			{CardID: c2.ID, Before: []string{c1.ID}, After: []string{}},
		},
	}
	for _, reader := range []RequestTarget{coord, dev1, dev2, owner} {
		assertPlanViewMatchesV2(t, s2, reader, wantV1Cards, wantDiff)
	}

	devView, err := s2.ReadRequestPlan(t.Context(), dev1, 0)
	if err != nil {
		t.Fatal(err)
	}
	assertPlanViewNoPrivateCardFields(t, devView,
		"Secret Card 1 Title", "Secret Card 2 Title", "Updated Private Title 2", "Secret Card 3 Title",
		rev1, `"title"`, `"state"`, `"consultation"`, `"revision"`, `"developer"`,
	)

	assertSpecificPlanReads(t, s2, coord, dev2)
}

func assertSpecificPlanReads(t *testing.T, s *Store, coord, dev RequestTarget) {
	t.Helper()
	v1View, err := s.ReadRequestPlan(t.Context(), dev, 1)
	if err != nil || v1View.Current == nil || v1View.Current.Version != 1 || v1View.Previous != nil || v1View.Diff != nil {
		t.Fatalf("unexpected v1 view: %+v err=%v", v1View, err)
	}
	v2View, err := s.ReadRequestPlan(t.Context(), coord, 2)
	if err != nil || v2View.Current == nil || v2View.Current.Version != 2 || v2View.Previous == nil || v2View.Previous.Version != 1 || v2View.Diff == nil {
		t.Fatalf("unexpected v2 view: %+v err=%v", v2View, err)
	}
	_, err = s.ReadRequestPlan(t.Context(), coord, 3)
	assertDomainErrCode(t, err, "not_found")
	_, err = s.ReadRequestPlan(t.Context(), coord, -1)
	assertDomainErrCode(t, err, "invalid_request")
}

// Observable failure: owner/developer writing a plan, spoofing target.Action to
// bypass checks, cross-request reads, inactive/ended ACP claims (including on
// replay), or linking a foreign/nonexistent card would break isolation and auth.
// Coverage gap: existing auth tests do not exercise SaveRequestPlan/ReadRequestPlan.
func TestRequestPlanAuthorizationClaimsActionPinningAndForeignCards(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "plan-auth")
	reqA := mustStartPlanRequest(t, s, p.ID, "Request A")
	reqB := mustStartPlanRequest(t, s, p.ID, "Request B")

	cardA := mustAddPlanCard(t, s, reqA.ID, "Card A", nil, false)
	cardB := mustAddPlanCard(t, s, reqB.ID, "Card B", nil, false)
	validInput := SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Agreed plan for A",
		CardIDs:         []string{cardA.ID},
	}

	assertPlanRoleAndActionIsolation(t, s, reqA.ID, cardA.ID, cardB.ID, validInput)
	assertPlanInputValidation(t, s, reqA.ID, cardA.ID, validInput)
	assertPlanClaimEnforcement(t, s, p.ID, reqA.ID, reqB.ID, validInput)
}

func assertPlanRoleAndActionIsolation(t *testing.T, s *Store, reqAID, cardAID, cardBID string, validInput SaveRequestPlanInput) {
	t.Helper()
	for _, spoof := range []RequestTarget{
		{Action: "create", Actor: domain.RequestOwner, RequestID: reqAID},
		{Action: "list", Actor: domain.RequestOwner, RequestID: reqAID},
		{Action: "show", Actor: cardAID, RequestID: reqAID},
		{Action: "add-card", Actor: cardBID, RequestID: reqAID},
	} {
		_, err := s.SaveRequestPlan(t.Context(), spoof, uuid.NewV4().String(), validInput)
		assertDomainErrCode(t, err, "forbidden")
	}

	for _, badReader := range []RequestTarget{
		{Action: "create", Actor: cardBID, RequestID: reqAID},
		{Action: "list", Actor: uuid.NewV4().String(), RequestID: reqAID},
		{Action: "show", Actor: "not-a-role", RequestID: reqAID},
	} {
		_, err := s.ReadRequestPlan(t.Context(), badReader, 0)
		assertDomainErrCode(t, err, "forbidden")
	}

	// Nonexistent request ID returns not_found for coordinator/owner.
	missingReqID := uuid.NewV4().String()
	_, err := s.SaveRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: missingReqID}, uuid.NewV4().String(), validInput)
	assertDomainErrCode(t, err, "not_found")
	_, err = s.ReadRequestPlan(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: missingReqID}, 0)
	assertDomainErrCode(t, err, "not_found")

	// Foreign card UUID (belongs to reqB) and nonexistent UUID are rejected with not_found.
	for _, badCardID := range []string{cardBID, uuid.NewV4().String()} {
		_, err := s.SaveRequestPlan(t.Context(), RequestTarget{
			Actor:     domain.Coordinator,
			RequestID: reqAID,
		}, uuid.NewV4().String(), SaveRequestPlanInput{
			ExpectedVersion: 0,
			Text:            "Bad link",
			CardIDs:         []string{badCardID},
		})
		assertDomainErrCode(t, err, "not_found")
	}
}

func assertPlanInputValidation(t *testing.T, s *Store, reqAID, cardAID string, validInput SaveRequestPlanInput) {
	t.Helper()
	coord := RequestTarget{Actor: domain.Coordinator, RequestID: reqAID}
	_, err := s.SaveRequestPlan(t.Context(), coord, "not-a-uuid", validInput)
	assertDomainErrCode(t, err, "invalid_request")

	tooMany := make([]string, domain.RequestPlanMaxCards+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewV4().String()
	}
	for _, badIn := range []SaveRequestPlanInput{
		{ExpectedVersion: -1, Text: "x", CardIDs: []string{cardAID}},
		{ExpectedVersion: 0, Text: "   ", CardIDs: []string{cardAID}},
		{ExpectedVersion: 0, Text: "a\x00b", CardIDs: []string{cardAID}},
		{ExpectedVersion: 0, Text: strings.Repeat("x", domain.RequestPlanMaxTextBytes+1), CardIDs: []string{cardAID}},
		{ExpectedVersion: 0, Text: "valid", CardIDs: nil},
		{ExpectedVersion: 0, Text: "valid", CardIDs: []string{}},
		{ExpectedVersion: 0, Text: "valid", CardIDs: []string{cardAID, cardAID}},
		{ExpectedVersion: 0, Text: "valid", CardIDs: []string{"bad-uuid"}},
		{ExpectedVersion: 0, Text: "too many cards", CardIDs: tooMany},
	} {
		_, err := s.SaveRequestPlan(t.Context(), coord, uuid.NewV4().String(), badIn)
		assertDomainErrCode(t, err, "invalid_request")
	}
}

func assertPlanClaimEnforcement(t *testing.T, s *Store, projectID, reqAID, reqBID string, validInput SaveRequestPlanInput) {
	t.Helper()
	work, err := s.ClaimProjectWork(t.Context(), projectID, ProjectWorkClaimOptions{MaxConcurrent: 8})
	if err != nil || work == nil || work.Assignment == nil || work.Assignment.RequestID != reqAID || work.Assignment.Participant != domain.Coordinator {
		t.Fatalf("unexpected claim: work=%+v err=%v", work, err)
	}
	coordClaim := work.Assignment
	claimedTarget := RequestTarget{Actor: domain.Coordinator, RequestID: reqAID, Claim: coordClaim.Claim}

	// Setup-phase claim is rejected before replay.
	_, err = s.SaveRequestPlan(t.Context(), claimedTarget, uuid.NewV4().String(), validInput)
	assertDomainErrCode(t, err, "unauthorized")
	_, err = s.ReadRequestPlan(t.Context(), claimedTarget, 0)
	assertDomainErrCode(t, err, "unauthorized")

	// Running claim succeeds on its own request, and cannot access reqB.
	if err := s.StartACPPrompt(t.Context(), coordClaim, "sess-1", "prof-1"); err != nil {
		t.Fatal(err)
	}
	saveKey := uuid.NewV4().String()
	mustSaveRequestPlan(t, s, claimedTarget, saveKey, validInput)
	if view, err := s.ReadRequestPlan(t.Context(), claimedTarget, 0); err != nil || view.Current == nil || view.Current.Version != 1 {
		t.Fatalf("running claim read failed: %+v err=%v", view, err)
	}
	_, err = s.ReadRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: reqBID, Claim: coordClaim.Claim}, 0)
	assertDomainErrCode(t, err, "unauthorized")

	// Ended claim is rejected on both read and idempotency replay.
	if err := s.FinishACP(t.Context(), coordClaim, "sess-1"); err != nil {
		t.Fatal(err)
	}
	_, err = s.ReadRequestPlan(t.Context(), claimedTarget, 0)
	assertDomainErrCode(t, err, "unauthorized")
	_, err = s.SaveRequestPlan(t.Context(), claimedTarget, saveKey, validInput)
	assertDomainErrCode(t, err, "unauthorized")
}

// Observable failure: a stale expected_version could overwrite a newer plan,
// retrying a committed mutation with the same key could fail with conflict
// instead of replaying the receipt, reusing a key with different payload could
// silently succeed, or a receipt write failure could commit an orphan version.
// Coverage gap: no existing test covers plan optimistic concurrency, replay, or
// receipt rollback atomicity.
func TestRequestPlanOptimisticConcurrencyReplayAndReceiptRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan-concurrency.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "plan-occ")
	req := mustStartPlanRequest(t, s, p.ID, "OCC goal")
	c1 := mustAddPlanCard(t, s, req.ID, "Card 1", nil, false)
	coord := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID}

	_, err = s.SaveRequestPlan(t.Context(), coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1,
		Text:            "Too early",
		CardIDs:         []string{c1.ID},
	})
	assertPlanVersionConflict(t, err, 0)

	if _, err := s.db.ExecContext(t.Context(), `CREATE TRIGGER fail_plan_receipt BEFORE INSERT ON mutation_receipts BEGIN SELECT RAISE(ABORT,'fault'); END`); err != nil {
		t.Fatal(err)
	}
	key1 := uuid.NewV4().String()
	in1 := SaveRequestPlanInput{ExpectedVersion: 0, Text: "Version 1", CardIDs: []string{c1.ID}}
	if _, err := s.SaveRequestPlan(t.Context(), coord, key1, in1); err == nil {
		t.Fatal("expected receipt failure to abort SaveRequestPlan")
	}
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_plan_versions WHERE request_id=?", req.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("plan row remained after receipt rollback: count=%d err=%v", count, err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TRIGGER fail_plan_receipt"); err != nil {
		t.Fatal(err)
	}

	res1, v1 := mustSaveRequestPlan(t, s, coord, key1, in1)
	if v1.Version != 1 {
		t.Fatalf("expected v1, got %+v", v1)
	}

	_, err = s.SaveRequestPlan(t.Context(), coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Stale overwrite",
		CardIDs:         []string{c1.ID},
	})
	assertPlanVersionConflict(t, err, 1)

	_, v2 := mustSaveRequestPlan(t, s, coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1,
		Text:            "Version 2",
		CardIDs:         []string{c1.ID},
	})
	if v2.Version != 2 {
		t.Fatalf("expected v2, got %+v", v2)
	}
	_, err = s.SaveRequestPlan(t.Context(), coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1,
		Text:            "Stale v2 overwrite",
		CardIDs:         []string{c1.ID},
	})
	assertPlanVersionConflict(t, err, 2)

	_, err = s.SaveRequestPlan(t.Context(), coord, key1, SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Mutated payload",
		CardIDs:         []string{c1.ID},
	})
	assertDomainErrCode(t, err, "conflict")

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()

	replayed, err := s2.SaveRequestPlan(t.Context(), coord, key1, in1)
	if err != nil {
		t.Fatalf("replay failed after restart: %v", err)
	}
	if replayed.Status != res1.Status || string(replayed.Body) != string(res1.Body) {
		t.Fatalf("replay mismatch:\ngot  %s\nwant %s", replayed.Body, res1.Body)
	}
	if err := s2.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_plan_versions WHERE request_id=?", req.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("replay created extra version: count=%d err=%v", count, err)
	}
}

type planACPRow struct {
	participant string
	wake        int
	directed    int
	handedOff   int
	phase       string
}

func snapshotPlanACP(t *testing.T, s *Store, requestID string) []planACPRow {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "SELECT participant,wake,directed,handed_off,phase FROM acp_assignments WHERE request_id=? ORDER BY participant", requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []planACPRow
	for rows.Next() {
		var r planACPRow
		if err := rows.Scan(&r.participant, &r.wake, &r.directed, &r.handedOff, &r.phase); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertVersionlessRequestLifecycle(t *testing.T, s *Store, projectID string) {
	t.Helper()
	noPlanReq := mustStartPlanRequest(t, s, projectID, "No plan needed")
	noPlanCard := mustAddPlanCard(t, s, noPlanReq.ID, "Direct work", nil, false)
	const sha = "cccccccccccccccccccccccccccccccccccccccc"
	mustMutatePlanRequest(t, s, RequestTarget{Action: "move", Actor: noPlanCard.ID, RequestID: noPlanReq.ID, CardID: noPlanCard.ID}, RequestInput{State: "development", ExpectedVersion: 1})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "move", Actor: noPlanCard.ID, RequestID: noPlanReq.ID, CardID: noPlanCard.ID}, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: noPlanReq.ID, CardID: noPlanCard.ID}, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "Verified"})
	mustMutatePlanRequest(t, s, RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: noPlanReq.ID}, RequestInput{
		Revision:     sha,
		Verification: "All checks passed",
		Summary:      "Closed without plan versions",
	})
	if view, err := s.ReadRequestPlan(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: noPlanReq.ID}, 0); err != nil || view.Current != nil {
		t.Fatalf("closed versionless read failed: %+v err=%v", view, err)
	}
	_, err := s.SaveRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: noPlanReq.ID}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "After close",
		CardIDs:         []string{noPlanCard.ID},
	})
	assertDomainErrCode(t, err, "conflict")
}

// Observable failure: saving a plan could accidentally approve consultation
// cards, emit transitions/events, wake or hand off ACP assignments, allow writes
// on todo/done/active-review requests, or break requests that never use plans.
// Coverage gap: no existing test checks SaveRequestPlan side-effect freedom or
// full lifecycle compatibility without plan versions.
func TestRequestPlanZeroACPSideEffectsAndVersionlessRequests(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "plan-side-effects")

	todoReq := mustCreateWorkRequest(t, s, p.ID, "Todo request")
	if view, err := s.ReadRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: todoReq.ID}, 0); err != nil || view.Current != nil {
		t.Fatalf("todo read failed: %+v err=%v", view, err)
	}
	_, err := s.SaveRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: todoReq.ID}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Too early",
		CardIDs:         []string{uuid.NewV4().String()},
	})
	assertDomainErrCode(t, err, "conflict")

	req := mustStartPlanRequest(t, s, p.ID, "Consulted request")
	card := mustAddPlanCard(t, s, req.ID, "Consulted card", nil, true)
	coordWork := mustClaimAndStartTarget(t, s, p.ID, req.ID, domain.Coordinator, "sess-coord")
	acpBefore := snapshotPlanACP(t, s, req.ID)

	mustSaveRequestPlan(t, s, RequestTarget{
		Actor:     domain.Coordinator,
		RequestID: req.ID,
		Claim:     coordWork.Claim,
	}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "Initial plan before approval",
		CardIDs:         []string{card.ID},
	})

	if acpAfter := snapshotPlanACP(t, s, req.ID); !reflect.DeepEqual(acpBefore, acpAfter) {
		t.Fatalf("SaveRequestPlan mutated acp_assignments:\nbefore %+v\nafter  %+v", acpBefore, acpAfter)
	}
	cardAny, err := s.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: domain.Coordinator, RequestID: req.ID, CardID: card.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	gotCard := cardAny.(domain.RequestCard)
	if gotCard.State != "planned" || gotCard.Consultation != domain.CardConsultationPending || gotCard.Version != 1 {
		t.Fatalf("SaveRequestPlan altered card state/consultation: %+v", gotCard)
	}
	var transitions, events int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_transitions WHERE request_id=?", req.ID).Scan(&transitions); err != nil || transitions != 0 {
		t.Fatalf("unexpected transitions=%d err=%v", transitions, err)
	}
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_events WHERE request_id=?", req.ID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("unexpected events=%d err=%v", events, err)
	}

	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO request_reviews(id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record)
 VALUES(?,?,1,1,'task-1','run-1','hybrid','pending','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','[]','verified','{}')`,
		uuid.NewV4().String(), req.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.SaveRequestPlan(t.Context(), RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, Claim: coordWork.Claim}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1,
		Text:            "Blocked by active review",
		CardIDs:         []string{card.ID},
	})
	assertDomainErrCode(t, err, "conflict")

	assertVersionlessRequestLifecycle(t, s, p.ID)
}

func TestSaveRequestPlanRejectsUnknownProtocolPreservingReplay(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "proj-plan-unk-proto")
	req := mustStartPlanRequest(t, s, p.ID, "Plan request")
	card := mustAddPlanCard(t, s, req.ID, "Card 1", nil, false)
	coord := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID}

	key1 := uuid.NewV4().String()
	in1 := SaveRequestPlanInput{ExpectedVersion: 0, Text: "v1 plan", CardIDs: []string{card.ID}}
	res1, _ := mustSaveRequestPlan(t, s, coord, key1, in1)

	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.protocol_version','review_flow_v2') WHERE id=?", req.ID); err != nil {
		t.Fatal(err)
	}

	// Existing receipt replay must still succeed.
	replay, err := s.SaveRequestPlan(t.Context(), coord, key1, in1)
	if err != nil {
		t.Fatalf("expected existing receipt replay to succeed on unknown protocol, got %v", err)
	}
	if replay.Status != res1.Status || string(replay.Body) != string(res1.Body) {
		t.Fatalf("replay mismatch: got (%d,%s) want (%d,%s)", replay.Status, replay.Body, res1.Status, res1.Body)
	}

	// New write must fail closed with conflict and persist no new version.
	_, err = s.SaveRequestPlan(t.Context(), coord, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 1, Text: "v2 blocked", CardIDs: []string{card.ID},
	})
	assertDomainErrCode(t, err, "conflict")
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_plan_versions WHERE request_id=?", req.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected plan version count to remain 1, got %d err=%v", count, err)
	}
}

// Observable failure: upgrading a v26 database could lose existing requests or
// fail to install request_plan_versions, and a broken v27 DDL could commit
// partial schema state instead of rolling back cleanly to v26.
// Coverage gap: existing migration tests stop at v26.
func TestRequestPlanMigrationFromV26AndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v26.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "proj-v26")
	existing := mustStartPlanRequest(t, s, p.ID, "Legacy v26 request")
	card := mustAddPlanCard(t, s, existing.ID, "Legacy card", nil, false)
	if _, err := s.db.ExecContext(t.Context(), `DROP TABLE request_plan_versions; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=26;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	original := requestPlansSchema
	requestPlansSchema = original + "\nTHIS IS AN INJECTED V27 PLAN MIGRATION ERROR;"
	failed, err := Open(t.Context(), path)
	requestPlansSchema = original
	if err == nil {
		_ = failed.Close()
		t.Fatal("bad v27 migration succeeded")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var ver, tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 26 {
		t.Fatalf("expected user_version=26 after rollback, got %d err=%v", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_plan_versions'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("expected no partial request_plan_versions table, got %d err=%v", tables, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade from v26 failed: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d want %d err=%v", ver, schemaVersion, err)
	}
	if view, err := upgraded.ReadRequestPlan(t.Context(), RequestTarget{Actor: domain.RequestOwner, RequestID: existing.ID}, 0); err != nil || view.Current != nil {
		t.Fatalf("legacy request empty plan read failed: %+v err=%v", view, err)
	}
	_, saved := mustSaveRequestPlan(t, upgraded, RequestTarget{Actor: domain.Coordinator, RequestID: existing.ID}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0,
		Text:            "First plan after v27 upgrade",
		CardIDs:         []string{card.ID},
	})
	if saved.Version != 1 {
		t.Fatalf("unexpected plan after upgrade: %+v", saved)
	}
}
