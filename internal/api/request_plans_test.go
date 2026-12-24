package api

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
)

func decodeRawErrorMap(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("unmarshal error body %s: %v", body, err)
	}
	return m
}

func assertHTTPPlanValidation(t *testing.T, f *workAPI, pathA string, c1ID string, grantA app.RequestCredential) {
	t.Helper()
	// Missing expected_version, null, negative, non-integer, and spoofed fields must fail 400.
	for _, badBody := range []map[string]any{
		{"text": "Missing expected_version", "card_ids": []string{c1ID}},
		{"expected_version": nil, "text": "Null expected_version", "card_ids": []string{c1ID}},
		{"expected_version": -1, "text": "Negative", "card_ids": []string{c1ID}},
		{"expected_version": 0.5, "text": "Float", "card_ids": []string{c1ID}},
		{"expected_version": 0, "text": "Spoof author", "card_ids": []string{c1ID}, "author": "owner"},
		{"expected_version": 0, "text": "Spoof version", "card_ids": []string{c1ID}, "version": 1},
		{"expected_version": 0, "text": "Removed epic field", "card_ids": []string{c1ID}, "expected_epic_version": 1},
		{"expected_version": 0, "text": "   ", "card_ids": []string{c1ID}},
		{"expected_version": 0, "text": "Empty cards", "card_ids": []string{}},
	} {
		f.call(grantA, "POST", pathA, uuid.NewV4().String(), badBody, 400)
	}
	// Query parameters on POST and invalid version query on GET must fail 400.
	f.call(grantA, "POST", pathA+"?version=1", uuid.NewV4().String(), map[string]any{
		"expected_version": 0, "text": "Query on POST", "card_ids": []string{c1ID},
	}, 400)
	for _, badQuery := range []string{"?version=0", "?version=-1", "?version=abc", "?unknown=1", "?version=1&version=2"} {
		f.call(grantA, "GET", pathA+badQuery, "", nil, 400)
	}
}

func assertHTTPPlanConflictZero(t *testing.T, f *workAPI, pathA, c1ID string, grantA app.RequestCredential) {
	t.Helper()
	body := f.call(grantA, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1,
		"text":             "Expected v1 before v0 exists",
		"card_ids":         []string{c1ID},
	}, 409)
	errMap := decodeRawErrorMap(t, body)
	ver, hasVer := errMap["current_version"]
	if errMap["code"] != "conflict" || !hasVer || ver != float64(0) {
		t.Fatalf("expected 409 with explicit current_version=0, got %s", body)
	}
}

func assertHTTPPlanAuthAndIsolation(
	t *testing.T,
	f *workAPI,
	reqA, reqB domain.Request,
	c1, cB domain.RequestCard,
	grantA, grantDevA app.RequestCredential,
) {
	t.Helper()
	pathA := "/acp/v1/requests/" + reqA.ID + "/plan"
	pathB := "/acp/v1/requests/" + reqB.ID + "/plan"

	// Developer and owner cannot write plans (403); owner can read (200).
	f.call(grantDevA, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "text": "Dev write", "card_ids": []string{c1.ID},
	}, 403)
	f.call(f.owner, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "text": "Owner write", "card_ids": []string{c1.ID},
	}, 403)
	ownerView := workDecode[domain.RequestPlanView](t, f.call(f.owner, "GET", pathA, "", nil, 200))
	if ownerView.Current == nil || ownerView.Current.Version != 1 {
		t.Fatalf("owner read failed: %+v", ownerView)
	}

	// Foreign request access with reqA grants fails 401.
	for _, foreignCaller := range []app.RequestCredential{grantA, grantDevA} {
		f.call(foreignCaller, "GET", pathB, "", nil, 401)
		f.call(foreignCaller, "POST", pathB, uuid.NewV4().String(), map[string]any{
			"expected_version": 0, "text": "Foreign write", "card_ids": []string{cB.ID},
		}, 401)
	}

	// Foreign card UUID inside reqA fails 404.
	f.call(grantA, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "text": "Foreign card", "card_ids": []string{cB.ID},
	}, 404)
}

func assertHTTPPlanV2DiffForReader(
	t *testing.T,
	f *workAPI,
	pathA string,
	c1, c2, c3 domain.RequestCard,
	reader app.RequestCredential,
	checkNoPrivateFields bool,
) {
	t.Helper()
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
	raw := f.call(reader, "GET", pathA, "", nil, 200)
	view := workDecode[domain.RequestPlanView](t, raw)
	if view.Current == nil || view.Previous == nil || view.Diff == nil ||
		view.Current.Version != 2 || view.Previous.Version != 1 || !reflect.DeepEqual(*view.Diff, wantDiff) {
		t.Fatalf("unexpected v2 plan view: %+v", view)
	}
	if checkNoPrivateFields {
		for _, secret := range []string{"Secret Card 1 Title", "Updated Secret Card 2", "Secret Card 3 Title", `"title"`, `"state"`, `"consultation"`} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("developer plan response leaked %q: %s", secret, raw)
			}
		}
	}
	v1View := workDecode[domain.RequestPlanView](t, f.call(reader, "GET", pathA+"?version=1", "", nil, 200))
	if v1View.Current == nil || v1View.Current.Version != 1 || v1View.Previous != nil || v1View.Diff != nil {
		t.Fatalf("unexpected v1 specific view: %+v", v1View)
	}
}

// Observable failure: without HTTP handlers and OpenAPI schemas for /plan,
// callers get 404, missing expected_version could silently default to 0,
// dropping Claim in the handler would bypass ended-claim checks, and
// current_version=0 on conflict would be stripped by omitempty or fail OpenAPI.
// Coverage gap: Stage A tests call store directly and do not pass through
// api.Protect, requestIdentity, decodeResultJSON, publicError, or checkContract.
func TestRequestPlanHTTPContractClaimsConflictsAndIsolation(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner-plan"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	p1, _, _ := gitEventProject(t, f.store)
	reqA := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": p1, "goal": "Plan HTTP test A",
	}, 200))
	reqB := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": p1, "goal": "Plan HTTP test B",
	}, 200))

	coordA1, grantA1 := claimRunningAPIGrant(t, &f, p1, reqA.ID, domain.Coordinator, "sess-plan-coord-1")
	coordB1, grantB1 := claimRunningAPIGrant(t, &f, p1, reqB.ID, domain.Coordinator, "sess-plan-b-1")
	f.call(grantA1, "POST", "/acp/v1/requests/"+reqA.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	f.call(grantB1, "POST", "/acp/v1/requests/"+reqB.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)

	c1 := workDecode[domain.RequestCard](t, f.call(grantA1, "POST", "/acp/v1/requests/"+reqA.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Secret Card 1 Title",
	}, 200))
	c2 := workDecode[domain.RequestCard](t, f.call(grantA1, "POST", "/acp/v1/requests/"+reqA.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Secret Card 2 Title", "depends_on": []string{c1.ID}, "consultation": true,
	}, 200))
	cB := workDecode[domain.RequestCard](t, f.call(grantB1, "POST", "/acp/v1/requests/"+reqB.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Foreign Card B",
	}, 200))
	if err := f.store.FinishACP(t.Context(), coordB1, ""); err != nil {
		t.Fatal(err)
	}

	pathA := "/acp/v1/requests/" + reqA.ID + "/plan"
	emptyView := workDecode[domain.RequestPlanView](t, f.call(grantA1, "GET", pathA, "", nil, 200))
	if emptyView.RequestID != reqA.ID || emptyView.Current != nil || emptyView.Previous != nil || emptyView.Diff != nil {
		t.Fatalf("unexpected empty plan view: %+v", emptyView)
	}

	assertHTTPPlanValidation(t, &f, pathA, c1.ID, grantA1)
	assertHTTPPlanConflictZero(t, &f, pathA, c1.ID, grantA1)

	key1 := uuid.NewV4().String()
	v1Body := map[string]any{
		"expected_version": 0,
		"text":             "Plan v1: c1 then c2.",
		"card_ids":         []string{c1.ID, c2.ID},
	}
	v1 := workDecode[domain.RequestPlanVersion](t, f.call(grantA1, "POST", pathA, key1, v1Body, 200))
	if v1.Version != 1 || v1.Author != domain.Coordinator || len(v1.Cards) != 2 {
		t.Fatalf("unexpected v1: %+v", v1)
	}

	// Saving v1 must not approve c2 or start development.
	c2After := workDecode[domain.RequestCard](t, f.call(grantA1, "GET", "/acp/v1/requests/"+reqA.ID+"/cards/"+c2.ID, "", nil, 200))
	if c2After.State != "planned" || c2After.Consultation != domain.CardConsultationPending || c2After.Version != 1 {
		t.Fatalf("save-plan mutated c2: %+v", c2After)
	}

	// Consult c2, finish coordA1, reopen DB to verify ended claim1 is rejected even on replay.
	f.call(grantA1, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": c2.ID, "text": "Check dependencies",
	}, 200)
	if err := f.store.FinishACP(t.Context(), coordA1, ""); err != nil {
		t.Fatal(err)
	}
	f.reopen()

	// Ended claim1 fails 401 on read and on key1 replay.
	f.call(grantA1, "GET", pathA, "", nil, 401)
	f.call(grantA1, "POST", pathA, key1, v1Body, 401)

	// Developer c2 replies in consultation turn, then coordinator gets a new session/claim.
	dev2Turn, grantDev2 := claimRunningAPIGrant(t, &f, p1, reqA.ID, c2.ID, "sess-dev2-1")
	f.call(grantDev2, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "c2 can be independent",
	}, 200)
	if err := f.store.FinishACP(t.Context(), dev2Turn, ""); err != nil {
		t.Fatal(err)
	}

	coordA2, grantA2 := claimRunningAPIGrant(t, &f, p1, reqA.ID, domain.Coordinator, "sess-plan-coord-2")
	// Replay key1 under new claim2 returns identical v1; mismatched payload returns 409 without current_version.
	assertHTTPPlanReplayAndStaticGrant(t, &f, reqA, pathA, key1, v1Body, v1, grantA2)

	staticDev1 := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqA.ID+"/credentials/"+c1.ID, "", nil, 200))
	assertHTTPPlanAuthAndIsolation(t, &f, reqA, reqB, c1, cB, grantA2, staticDev1)

	// Approve c2 clearing depends_on, add c3, save v2, verify stale 409 and post-restart session reads.
	c3 := saveHTTPPlanV2AndCheckStaleConflict(t, &f, reqA, pathA, c1, c2, grantA2)
	if err := f.store.FinishACP(t.Context(), coordA2, ""); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	assertHTTPPlanPostRestartRoles(t, &f, p1, reqA, pathA, c1, c2, c3)
}

func assertHTTPPlanReplayAndStaticGrant(
	t *testing.T,
	f *workAPI,
	reqA domain.Request,
	pathA, key1 string,
	v1Body map[string]any,
	v1 domain.RequestPlanVersion,
	grantA2 app.RequestCredential,
) {
	t.Helper()
	v1Replay := workDecode[domain.RequestPlanVersion](t, f.call(grantA2, "POST", pathA, key1, v1Body, 200))
	if !reflect.DeepEqual(v1Replay, v1) {
		t.Fatalf("replay mismatch:\ngot  %+v\nwant %+v", v1Replay, v1)
	}
	mismatchBody := f.call(grantA2, "POST", pathA, key1, map[string]any{
		"expected_version": 0, "text": "Different text", "card_ids": v1Body["card_ids"],
	}, 409)
	if _, hasVer := decodeRawErrorMap(t, mismatchBody)["current_version"]; hasVer {
		t.Fatalf("idempotency conflict must not include current_version: %s", mismatchBody)
	}
	staticCoordA := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqA.ID+"/credentials/coordinator", "", nil, 200))
	if staticView := workDecode[domain.RequestPlanView](t, f.call(staticCoordA, "GET", pathA, "", nil, 200)); staticView.Current == nil || staticView.Current.Version != 1 {
		t.Fatalf("static coordinator grant read failed: %+v", staticView)
	}
}

func saveHTTPPlanV2AndCheckStaleConflict(
	t *testing.T,
	f *workAPI,
	reqA domain.Request,
	pathA string,
	c1, c2 domain.RequestCard,
	grantA2 app.RequestCredential,
) domain.RequestCard {
	t.Helper()
	f.call(grantA2, "POST", "/acp/v1/requests/"+reqA.ID+"/cards/"+c2.ID+"/approve", uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "reason": "Decouple c2", "title": "Updated Secret Card 2", "depends_on": []string{},
	}, 200)
	c3 := workDecode[domain.RequestCard](t, f.call(grantA2, "POST", "/acp/v1/requests/"+reqA.ID+"/cards", uuid.NewV4().String(), map[string]any{
		"title": "Secret Card 3 Title", "depends_on": []string{c1.ID, c2.ID},
	}, 200))
	v2 := workDecode[domain.RequestPlanVersion](t, f.call(grantA2, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1,
		"text":             "Plan v2: c2 decoupled, c3 integrates.",
		"card_ids":         []string{c2.ID, c3.ID},
	}, 200))
	if v2.Version != 2 {
		t.Fatalf("unexpected v2: %+v", v2)
	}
	staleBody := f.call(grantA2, "POST", pathA, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "text": "Stale v2 write", "card_ids": []string{c2.ID},
	}, 409)
	staleErr := decodeRawErrorMap(t, staleBody)
	if staleErr["code"] != "conflict" || staleErr["current_version"] != float64(2) {
		t.Fatalf("expected 409 with current_version=2, got %s", staleBody)
	}
	return c3
}

func assertHTTPPlanPostRestartRoles(t *testing.T, f *workAPI, p1 string, reqA domain.Request, pathA string, c1, c2, c3 domain.RequestCard) {
	t.Helper()
	assertHTTPPlanV2DiffForReader(t, f, pathA, c1, c2, c3, f.owner, false)

	f.call(f.owner, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": domain.Coordinator, "text": "wake coord",
	}, 200)
	coordA3, grantCoord3 := claimRunningAPIGrant(t, f, p1, reqA.ID, domain.Coordinator, "sess-plan-coord-3")
	assertHTTPPlanV2DiffForReader(t, f, pathA, c1, c2, c3, grantCoord3, false)
	f.call(grantCoord3, "GET", pathA+"?version=3", "", nil, 404)
	f.call(grantCoord3, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{
		"recipient": c1.ID, "text": "check updated plan",
	}, 200)
	if err := f.store.FinishACP(t.Context(), coordA3, ""); err != nil {
		t.Fatal(err)
	}

	_, grantDev1 := claimRunningAPIGrant(t, f, p1, reqA.ID, c1.ID, "sess-plan-dev1-1")
	assertHTTPPlanV2DiffForReader(t, f, pathA, c1, c2, c3, grantDev1, true)
}
