package api

import (
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func claimRunningAPIGrant(t *testing.T, f *workAPI, projectID, requestID, participant, session string) (*store.ACPAssignment, app.RequestCredential) {
	t.Helper()
	var held []*store.ACPAssignment
	var target *store.ACPAssignment
	for range 16 {
		work, err := f.store.ClaimProjectWork(t.Context(), projectID, store.ProjectWorkClaimOptions{MaxConcurrent: 16})
		if err != nil {
			t.Fatal(err)
		}
		if work == nil || work.Assignment == nil {
			break
		}
		if work.Assignment.RequestID == requestID && work.Assignment.Participant == participant {
			target = work.Assignment
			break
		}
		held = append(held, work.Assignment)
	}
	for _, other := range held {
		if err := f.store.ReleaseACPSetup(t.Context(), other, "profile-a", store.ACPTurnStart{}); err != nil {
			t.Fatal(err)
		}
	}
	if target == nil {
		t.Fatalf("could not claim (%s, %s) in project %s", requestID, participant, projectID)
	}
	if err := f.store.StartACPPrompt(t.Context(), target, session, "profile-a"); err != nil {
		t.Fatal(err)
	}
	instance, err := f.store.RequestInstance(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	grant := app.NewClaimCredential(f.owner.Token, instance, requestID, participant, target.Claim)
	return target, grant
}

func assertEpicAPISecurityRejections(t *testing.T, f *workAPI, p2 string, reqA, reqB, reqUnbound domain.Request, grantA, grantUnbound app.RequestCredential) {
	t.Helper()
	pathA := "/acp/v1/requests/" + reqA.ID + "/epic-channel"
	// Owner is denied (403) on publish, unread, history, and ack.
	f.call(f.owner, "POST", pathA, uuid.NewV4().String(), map[string]any{"text": "owner"}, 403)
	f.call(f.owner, "GET", pathA, "", nil, 403)
	f.call(f.owner, "GET", pathA+"?mode=history", "", nil, 403)
	f.call(f.owner, "POST", pathA+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 1}, 403)

	// Static non-claim grant (from /credentials/coordinator) is rejected (401).
	staticCoordA := workDecode[app.RequestCredential](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqA.ID+"/credentials/coordinator", "", nil, 200))
	f.call(staticCoordA, "POST", pathA, uuid.NewV4().String(), map[string]any{"text": "static"}, 401)
	f.call(staticCoordA, "GET", pathA, "", nil, 401)
	f.call(staticCoordA, "POST", pathA+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 1}, 401)

	// Spoofing server-derived fields in publish body is rejected (400).
	for _, spoof := range []map[string]any{
		{"text": "x", "author": "owner"},
		{"text": "x", "project_id": p2},
		{"text": "x", "epic_key": "epic-99"},
		{"text": "x", "source_request_id": reqB.ID},
		{"text": "x", "created_at": "2020-01-01T00:00:00Z"},
	} {
		f.call(grantA, "POST", pathA, uuid.NewV4().String(), spoof, 400)
	}

	// Unbound request is denied (403) even with an active running claim.
	pathUnbound := "/acp/v1/requests/" + reqUnbound.ID + "/epic-channel"
	f.call(grantUnbound, "POST", pathUnbound, uuid.NewV4().String(), map[string]any{"text": "no epic"}, 403)
	f.call(grantUnbound, "GET", pathUnbound, "", nil, 403)
	f.call(grantUnbound, "POST", pathUnbound+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 1}, 403)
}

func assertEpicAPIRestartAndReplay(t *testing.T, f *workAPI, p1 string, reqA, reqB domain.Request, cardB domain.RequestCard, coordA, devB *store.ACPAssignment, grantA, grantDevB app.RequestCredential, pubKey1 string, msg1 domain.EpicChannelMessage) {
	t.Helper()
	pathA := "/acp/v1/requests/" + reqA.ID + "/epic-channel"
	pathB := "/acp/v1/requests/" + reqB.ID + "/epic-channel"

	f.call(grantA, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{"recipient": "owner", "text": "done A"}, 200)
	f.call(grantDevB, "POST", "/acp/v1/requests/"+reqB.ID+"/channel", uuid.NewV4().String(), map[string]any{"recipient": "owner", "text": "done B"}, 200)
	if err := f.store.FinishACP(t.Context(), coordA, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishACP(t.Context(), devB, ""); err != nil {
		t.Fatal(err)
	}
	f.reopen()

	// Old claim1 rejected with 401 even when replaying pubKey1.
	f.call(grantA, "POST", pathA, pubKey1, map[string]any{"text": "Use v2 wire contract"}, 401)

	// Start fresh turns (new claims + new sessions) after restart.
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqA.ID+"/channel", uuid.NewV4().String(), map[string]any{"recipient": "coordinator", "text": "wake A"}, 200)
	f.call(f.owner, "POST", "/acp/v1/requests/"+reqB.ID+"/channel", uuid.NewV4().String(), map[string]any{"recipient": cardB.ID, "text": "wake devB"}, 200)
	_, grantA2 := claimRunningAPIGrant(t, f, p1, reqA.ID, domain.Coordinator, "sess-a2")
	_, grantDevB2 := claimRunningAPIGrant(t, f, p1, reqB.ID, cardB.ID, "sess-devb2")

	// Replay pubKey1 under new claim2 returns exact original msg1 without duplicating.
	replayed := workDecode[domain.EpicChannelMessage](t, f.call(grantA2, "POST", pathA, pubKey1, map[string]any{"text": "Use v2 wire contract"}, 200))
	if replayed != msg1 {
		t.Fatalf("replayed=%+v want %+v", replayed, msg1)
	}

	unreadAfterRestart := workDecode[domain.EpicChannelPage](t, f.call(grantDevB2, "GET", pathB, "", nil, 200))
	if unreadAfterRestart.ReadSeq != 1 || len(unreadAfterRestart.Items) != 1 || unreadAfterRestart.Items[0].Seq != 2 {
		t.Fatalf("unexpected unreadAfterRestart: %+v", unreadAfterRestart)
	}
	hist1 := workDecode[domain.EpicChannelPage](t, f.call(grantDevB2, "GET", pathB+"?mode=history&after=0&limit=1", "", nil, 200))
	if hist1.ReadSeq != 1 || len(hist1.Items) != 1 || hist1.Items[0].Seq != 1 || hist1.NextAfter != 1 {
		t.Fatalf("unexpected hist page 1: %+v", hist1)
	}
	hist2 := workDecode[domain.EpicChannelPage](t, f.call(grantDevB2, "GET", pathB+"?mode=history&after=1&limit=1", "", nil, 200))
	if len(hist2.Items) != 1 || hist2.Items[0].Seq != 2 || hist2.NextAfter != 0 {
		t.Fatalf("unexpected hist page 2: %+v", hist2)
	}

	// Archived project rejects publish and ack with 409.
	f.call(f.owner, "PATCH", "/v1/projects/"+p1, uuid.NewV4().String(), map[string]any{"archived": true, "expected_version": 1}, 200)
	f.call(grantA2, "POST", pathA, uuid.NewV4().String(), map[string]any{"text": "archived"}, 409)
	f.call(grantDevB2, "POST", pathB+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 2}, 409)
}

func assertCreateEpicKeyValidationAndReplay(t *testing.T, f *workAPI, p1 string) domain.Request {
	t.Helper()
	// Empty, null, and malformed epic_key must be rejected with 400 before mutation.
	for _, badBody := range []map[string]any{
		{"project_id": p1, "goal": "Invalid epic key", "epic_key": "Bad/Key"},
		{"project_id": p1, "goal": "Empty epic key", "epic_key": ""},
		{"project_id": p1, "goal": "Null epic key", "epic_key": nil},
	} {
		f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), badBody, 400)
	}
	// Creating with omitted epic_key succeeds and replays identically by key;
	// reusing the same key with explicit epic_key:"" must still fail 400 before replay.
	unboundKey := uuid.NewV4().String()
	unboundBody := map[string]string{"project_id": p1, "goal": "Unbound request"}
	unbound := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", unboundKey, unboundBody, 200))
	replayed := workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", unboundKey, unboundBody, 200))
	if unbound.EpicKey != "" || replayed.ID != unbound.ID || replayed.CreatedAt != unbound.CreatedAt {
		t.Fatalf("unexpected unbound create/replay: first=%+v replay=%+v", unbound, replayed)
	}
	f.call(f.owner, "POST", "/acp/v1/requests", unboundKey, map[string]string{
		"project_id": p1,
		"goal":       "Unbound request",
		"epic_key":   "",
	}, 400)
	if listed := workDecode[store.RequestPage](t, f.call(f.owner, "GET", "/acp/v1/requests?project_id="+p1, "", nil, 200)); len(listed.Items) != 1 {
		t.Fatalf("invalid epic_key calls created extra requests: %d", len(listed.Items))
	}
	return unbound
}

// TestEpicChannelHTTPContractIsolationAndSecurity validates every HTTP route
// against api/openapi.yaml (via workAPI.call -> checkContract) and exercises
// visible failures: spoofing, foreign source_request_id access, owner/static/stale
// credential misuse, cross-epic/cross-project isolation, and restart recovery.
func TestEpicChannelHTTPContractIsolationAndSecurity(t *testing.T) {
	f := workAPI{t: t, path: privateDBPath(t), owner: app.RequestCredential{Token: "test-owner-epic"}}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })

	p1, _, _ := gitEventProject(t, f.store)
	p2, _, _ := gitEventProject(t, f.store)

	reqUnbound := assertCreateEpicKeyValidationAndReplay(t, &f, p1)

	createReq := func(projectID, goal, epicKey string) domain.Request {
		t.Helper()
		payload := map[string]string{"project_id": projectID, "goal": goal}
		if epicKey != "" {
			payload["epic_key"] = epicKey
		}
		return workDecode[domain.Request](t, f.call(f.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), payload, 200))
	}

	reqA := createReq(p1, "Epic 15 request A", "epic-15")
	reqB := createReq(p1, "Epic 15 request B", "epic-15")
	reqOtherEpic := createReq(p1, "Other epic", "epic-99")
	reqOtherProj := createReq(p2, "Same epic in other project", "epic-15")

	if shownA := workDecode[domain.Request](t, f.call(f.owner, "GET", "/acp/v1/requests/"+reqA.ID, "", nil, 200)); shownA.EpicKey != "epic-15" {
		t.Fatalf("show did not expose epic_key: %+v", shownA)
	}

	coordA, grantA := claimRunningAPIGrant(t, &f, p1, reqA.ID, domain.Coordinator, "sess-a1")
	coordB, grantBCoord := claimRunningAPIGrant(t, &f, p1, reqB.ID, domain.Coordinator, "sess-b1")
	_, grantOtherEpic := claimRunningAPIGrant(t, &f, p1, reqOtherEpic.ID, domain.Coordinator, "sess-oe1")
	_, grantOtherProj := claimRunningAPIGrant(t, &f, p2, reqOtherProj.ID, domain.Coordinator, "sess-op1")
	_, grantUnbound := claimRunningAPIGrant(t, &f, p1, reqUnbound.ID, domain.Coordinator, "sess-u1")

	f.call(grantBCoord, "POST", "/acp/v1/requests/"+reqB.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	cardB := workDecode[domain.RequestCard](t, f.call(grantBCoord, "POST", "/acp/v1/requests/"+reqB.ID+"/cards", uuid.NewV4().String(), map[string]any{"title": "Dev B"}, 200))
	if err := f.store.FinishACP(t.Context(), coordB, ""); err != nil {
		t.Fatal(err)
	}
	devB, grantDevB := claimRunningAPIGrant(t, &f, p1, reqB.ID, cardB.ID, "sess-devb1")

	assertEpicAPISecurityRejections(t, &f, p2, reqA, reqB, reqUnbound, grantA, grantUnbound)

	pathA := "/acp/v1/requests/" + reqA.ID + "/epic-channel"
	pathB := "/acp/v1/requests/" + reqB.ID + "/epic-channel"

	pubKey1 := uuid.NewV4().String()
	msg1 := workDecode[domain.EpicChannelMessage](t, f.call(grantA, "POST", pathA, pubKey1, map[string]any{"text": "Use v2 wire contract"}, 200))
	if msg1.Seq != 1 || msg1.SourceRequestID != reqA.ID || msg1.Author != domain.Coordinator {
		t.Fatalf("unexpected msg1: %+v", msg1)
	}

	unreadB := workDecode[domain.EpicChannelPage](t, f.call(grantDevB, "GET", pathB, "", nil, 200))
	if unreadB.Mode != domain.EpicChannelModeUnread || unreadB.ReadSeq != 0 || len(unreadB.Items) != 1 || unreadB.Items[0].ID != msg1.ID {
		t.Fatalf("unexpected unreadB: %+v", unreadB)
	}
	for _, foreignPath := range []string{
		"/acp/v1/requests/" + msg1.SourceRequestID,
		"/acp/v1/requests/" + msg1.SourceRequestID + "/channel",
		"/acp/v1/requests/" + msg1.SourceRequestID + "/cards",
		"/acp/v1/requests/" + msg1.SourceRequestID + "/epic-channel",
	} {
		f.call(grantDevB, "GET", foreignPath, "", nil, 401)
	}

	for _, tc := range []struct {
		grant app.RequestCredential
		reqID string
	}{
		{grantOtherEpic, reqOtherEpic.ID},
		{grantOtherProj, reqOtherProj.ID},
	} {
		p := "/acp/v1/requests/" + tc.reqID + "/epic-channel"
		if empty := workDecode[domain.EpicChannelPage](t, f.call(tc.grant, "GET", p+"?mode=history", "", nil, 200)); len(empty.Items) != 0 {
			t.Fatalf("cross-scope leakage for %s: %+v", tc.reqID, empty)
		}
		f.call(tc.grant, "POST", p+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 1}, 409)
	}

	curB := workDecode[domain.EpicChannelCursor](t, f.call(grantDevB, "POST", pathB+"/ack", uuid.NewV4().String(), map[string]any{"through_seq": 1}, 200))
	if curB.LastReadSeq != 1 || curB.Participant != cardB.ID {
		t.Fatalf("unexpected cursor: %+v", curB)
	}
	msg2 := workDecode[domain.EpicChannelMessage](t, f.call(grantDevB, "POST", pathB, uuid.NewV4().String(), map[string]any{"text": "Schema v26 ready"}, 200))
	if msg2.Seq != 2 || msg2.Author != cardB.ID || msg2.AuthorRole != domain.EpicChannelAuthorRoleDeveloper {
		t.Fatalf("unexpected msg2: %+v", msg2)
	}

	assertEpicAPIRestartAndReplay(t, &f, p1, reqA, reqB, cardB, coordA, devB, grantA, grantDevB, pubKey1, msg1)
}
