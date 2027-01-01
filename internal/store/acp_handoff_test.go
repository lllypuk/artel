package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	handoffTestBranch = "feature/no-handoff-recovery"
	handoffTestHeadA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	handoffTestHeadB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func handoffStringPtr(v string) *string { return &v }

func handoffNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func handoffCount(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), query, args...).Scan(&n))
	return n
}

func handoffExpectCount(t *testing.T, s *Store, want int, query string, args ...any) {
	t.Helper()
	got := handoffCount(t, s, query, args...)
	if got != want {
		t.Fatalf("count %q = %d, want %d", query, got, want)
	}
}

func handoffExpectSQLFail(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), query, args...); err == nil {
		t.Fatalf("query unexpectedly succeeded: %s", query)
	}
}

func handoffExpectUniqueFail(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	_, err := s.db.ExecContext(t.Context(), query, args...)
	if err == nil {
		t.Fatalf("query unexpectedly succeeded: %s", query)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unique constraint failed") {
		t.Fatalf("query failed for non-uniqueness reason: %v", err)
	}
}

func handoffDropV38(t *testing.T, s *Store) {
	t.Helper()
	mustExecStore(t, s, `DROP TABLE acp_claim_receipts;
		DROP TABLE acp_turn_starts;
		DROP TABLE acp_handoff_fact_messages;
		PRAGMA user_version=37;`)
}

func handoffPrepareDeveloperClaim(t *testing.T, s *Store, projectID string) (string, string, *ACPAssignment) {
	t.Helper()
	req := mustCreateWorkRequest(t, s, projectID, "handoff developer turn")
	b := workBoard{t, s, projectID}
	coord := b.start(req.ID, domain.Coordinator)
	b.act(req.ID, domain.Coordinator, "", "start", RequestInput{})
	cardID := b.act(req.ID, domain.Coordinator, "", "add-card", RequestInput{Title: "handoff card"})
	b.end(coord)
	claim, err := s.ClaimACP(t.Context(), projectID)
	if err != nil || claim == nil || claim.RequestID != req.ID || claim.Participant != cardID {
		t.Fatalf("claim developer failed: claim=%+v err=%v want request=%s card=%s", claim, err, req.ID, cardID)
	}
	return req.ID, cardID, claim
}

func handoffInsertChannelMessage(t *testing.T, s *Store, requestID, author, recipient, text string) int64 {
	t.Helper()
	id := uuid.NewV4().String()
	record := domain.ChannelMessage{
		ID:        id,
		RequestID: requestID,
		Author:    author,
		Recipient: recipient,
		Text:      text,
		CreatedAt: "2026-12-25T10:00:00Z",
	}
	raw, err := json.Marshal(record)
	handoffNoErr(t, err)
	res, err := s.db.ExecContext(t.Context(), "INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", string(raw), id, requestID)
	handoffNoErr(t, err)
	rowid, err := res.LastInsertId()
	handoffNoErr(t, err)
	return rowid
}

func handoffInsertReceipt(t *testing.T, s *Store, key string) {
	t.Helper()
	mustExecStore(t, s, `INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'ACP','fixture','hash',200,'{}')`, key)
}

type handoffV37Fixture struct {
	requestActive  string
	requestBlocked string
	activeClaim    string
	activeKey      string
	activeTarget   RequestTarget
	activeInput    RequestInput
	activeBody     []byte
	createKey      string
	createIn       RequestInput
	createBody     []byte
	receipts       []byte
}

func seedHandoffV37Fixture(t *testing.T, path string) handoffV37Fixture {
	t.Helper()
	s, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	pActive := mustCreateProject(t, s, "handoff-active")
	pBlocked := mustCreateProject(t, s, "handoff-blocked")

	createKey := uuid.NewV4().String()
	createIn := RequestInput{ProjectID: pActive.ID, Goal: "active v37 request", ProtocolVersion: domain.RequestProtocolReviewFlow}
	createRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, createKey, createIn)
	handoffNoErr(t, err)
	var reqActive domain.Request
	handoffNoErr(t, json.Unmarshal(createRes.Body, &reqActive))
	coordActive, err := s.ClaimACP(t.Context(), pActive.ID)
	handoffNoErr(t, err)
	if coordActive == nil {
		t.Fatal("missing active coordinator claim")
	}
	handoffNoErr(t, s.StartACPPrompt(t.Context(), coordActive, "sess-active", "profile-active"))
	_, err = s.MutateRequest(t.Context(), RequestTarget{RequestID: reqActive.ID, Actor: domain.Coordinator, Action: "start", Claim: coordActive.Claim}, uuid.NewV4().String(), RequestInput{})
	handoffNoErr(t, err)
	activeKey := uuid.NewV4().String()
	activeTarget := RequestTarget{RequestID: reqActive.ID, Actor: domain.Coordinator, Action: "add-card", Claim: coordActive.Claim}
	activeIn := RequestInput{Title: "old claimed card"}
	activeRes, err := s.MutateRequest(t.Context(), activeTarget, activeKey, activeIn)
	handoffNoErr(t, err)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", activeKey)

	blockedReq := mustCreateWorkRequest(t, s, pBlocked.ID, "blocked v37 request")
	coordBlocked, err := s.ClaimACP(t.Context(), pBlocked.ID)
	handoffNoErr(t, err)
	if coordBlocked == nil {
		t.Fatal("missing blocked coordinator claim")
	}
	handoffNoErr(t, s.StartACPPrompt(t.Context(), coordBlocked, "sess-blocked", "profile-blocked"))
	_, err = s.MutateRequest(t.Context(), RequestTarget{RequestID: blockedReq.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{})
	handoffNoErr(t, err)
	handoffNoErr(t, s.FinishACP(t.Context(), coordBlocked, ""))

	receipts := receiptDump(t, s)
	handoffNoErr(t, s.Close())
	raw, err := sql.Open("sqlite", path)
	handoffNoErr(t, err)
	for _, stmt := range []string{
		"DROP TABLE acp_claim_receipts",
		"DROP TABLE acp_turn_starts",
		"DROP TABLE acp_handoff_fact_messages",
		"PRAGMA user_version=37",
	} {
		_, err := raw.ExecContext(t.Context(), stmt)
		handoffNoErr(t, err)
	}
	handoffNoErr(t, raw.Close())
	return handoffV37Fixture{
		requestActive:  reqActive.ID,
		requestBlocked: blockedReq.ID,
		activeClaim:    coordActive.Claim,
		activeKey:      activeKey,
		activeTarget:   activeTarget,
		activeInput:    activeIn,
		activeBody:     activeRes.Body,
		createKey:      createKey,
		createIn:       createIn,
		createBody:     createRes.Body,
		receipts:       receipts,
	}
}

func assertHandoffV37Upgraded(t *testing.T, upgraded *Store, f handoffV37Fixture) {
	t.Helper()
	var ver int
	handoffNoErr(t, upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver))
	if ver != schemaVersion || schemaVersion < 38 {
		t.Fatalf("user_version=%d schemaVersion=%d (>= v38)", ver, schemaVersion)
	}
	for _, table := range []string{"acp_claim_receipts", "acp_turn_starts", "acp_handoff_fact_messages"} {
		handoffExpectCount(t, upgraded, 0, "SELECT count(*) FROM "+table)
	}
	if string(f.receipts) != string(receiptDump(t, upgraded)) {
		t.Fatal("v37->v38 altered historical mutation receipts")
	}
	handoffExpectCount(t, upgraded, 1, "SELECT count(*) FROM acp_assignments WHERE request_id=? AND participant='coordinator' AND phase='running' AND claim=?", f.requestActive, f.activeClaim)
	handoffExpectCount(t, upgraded, 1, "SELECT count(*) FROM acp_assignments WHERE request_id=? AND participant='coordinator' AND phase='blocked' AND claim=''", f.requestBlocked)
	replayedCreate, err := upgraded.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, f.createKey, f.createIn)
	handoffNoErr(t, err)
	if string(replayedCreate.Body) != string(f.createBody) {
		t.Fatal("old manual receipt replay body changed")
	}
	replayedActive, err := upgraded.MutateRequest(t.Context(), f.activeTarget, f.activeKey, f.activeInput)
	handoffNoErr(t, err)
	if string(replayedActive.Body) != string(f.activeBody) {
		t.Fatal("old claimed receipt replay body changed")
	}
	handoffExpectCount(t, upgraded, 0, "SELECT count(*) FROM acp_claim_receipts")
	handoffExpectCount(t, upgraded, 0, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", f.activeClaim)
	handoffExpectCount(t, upgraded, 0, "SELECT count(*) FROM acp_handoff_fact_messages")
}

// Observable failure: upgrading a v37 database with an active running turn,
// a blocked request and old receipts could backfill v38 links/snapshots, alter
// old receipts, or drop active/blocked assignment state.
func TestHandoffRecoveryV38UpgradeFromV37PreservesHistoricalRowsWithoutBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v37-handoff.sqlite")
	fixture := seedHandoffV37Fixture(t, path)
	upgraded, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	assertHandoffV37Upgraded(t, upgraded, fixture)
	handoffNoErr(t, upgraded.Close())
	reopened, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	defer func() { _ = reopened.Close() }()
	assertHandoffV37Upgraded(t, reopened, fixture)
}

func handoffSeedV37RollbackFixture(t *testing.T, path string) string {
	t.Helper()
	s, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	p := mustCreateProject(t, s, "v37-rb")
	req := mustCreateWorkRequest(t, s, p.ID, "preserve v37 request")
	handoffDropV38(t, s)
	handoffNoErr(t, s.Close())
	return req.ID
}

func handoffAssertRolledBackV37(t *testing.T, path, reqID string) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	handoffNoErr(t, err)
	defer func() { _ = raw.Close() }()
	var ver, reqCount, v38Tables int
	handoffNoErr(t, raw.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver))
	if ver != 37 {
		t.Fatalf("expected rolled-back user_version=37, got %d", ver)
	}
	handoffNoErr(t, raw.QueryRowContext(t.Context(), "SELECT count(*) FROM work_requests WHERE id=?", reqID).Scan(&reqCount))
	if reqCount != 1 {
		t.Fatalf("preserved request count=%d", reqCount)
	}
	handoffNoErr(t, raw.QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE name IN ('acp_claim_receipts','acp_turn_starts','acp_handoff_fact_messages')`).Scan(&v38Tables))
	if v38Tables != 0 {
		t.Fatalf("partial v38 tables=%d", v38Tables)
	}
}

func runHandoffV38FailedDDLRollback(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v37-rollback.sqlite")
	reqID := handoffSeedV37RollbackFixture(t, path)
	original := acpHandoffSchema
	acpHandoffSchema = original + "\nCREATE TABLE broken_handoff ("
	t.Cleanup(func() { acpHandoffSchema = original })
	bad, err := Open(t.Context(), path)
	if err == nil {
		_ = bad.Close()
		t.Fatal("broken v38 DDL unexpectedly opened")
	}
	handoffAssertRolledBackV37(t, path, reqID)
}

func runHandoffV38CorruptSchema(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v38-corrupt.sqlite")
	s, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	mustExecStore(t, s, "DROP TABLE acp_turn_starts;")
	handoffNoErr(t, s.Close())
	bad, err := Open(t.Context(), path)
	if err == nil {
		_ = bad.Close()
		t.Fatal("corrupt v38 schema missing acp_turn_starts opened")
	}
}

func runHandoffV38CorruptPrecreatedSchema(t *testing.T) {
	t.Helper()
	pathPre := filepath.Join(t.TempDir(), "v37-corrupt-precreated.sqlite")
	pre, err := Open(t.Context(), pathPre)
	handoffNoErr(t, err)
	handoffDropV38(t, pre)
	mustExecStore(t, pre, "CREATE TABLE acp_claim_receipts (wrong TEXT); PRAGMA user_version=37;")
	handoffNoErr(t, pre.Close())
	bad, err := Open(t.Context(), pathPre)
	if err == nil {
		_ = bad.Close()
		t.Fatal("pre-created corrupt v38 table unexpectedly accepted")
	}
	var ver int
	raw, err := sql.Open("sqlite", pathPre)
	handoffNoErr(t, err)
	defer func() { _ = raw.Close() }()
	handoffNoErr(t, raw.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver))
	if ver != 37 {
		t.Fatalf("corrupt v37 upgrade user_version=%d", ver)
	}
}

func runHandoffV38FutureVersion(t *testing.T) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v38-future.sqlite")
	s, err := Open(t.Context(), path)
	handoffNoErr(t, err)
	if schemaVersion < 38 {
		t.Fatalf("expected >= v38 schemaVersion, got %d", schemaVersion)
	}
	future := schemaVersion + 1
	mustExecStore(t, s, fmt.Sprintf("PRAGMA user_version=%d;", future))
	handoffNoErr(t, s.Close())
	_, err = Open(t.Context(), path)
	if err == nil || !strings.Contains(err.Error(), "unsupported database schema version") {
		t.Fatalf("future user_version=%d error=%v", future, err)
	}
}

// Observable failure: a broken or partial v38 DDL could advance user_version,
// leave half-created objects, or accept a corrupt schema at v37/v38.
func TestHandoffRecoveryV38DDLRollbackCorruptAndFutureSchema(t *testing.T) {
	t.Run("failed-v38-ddl-rolls-back", runHandoffV38FailedDDLRollback)
	t.Run("corrupt-v38-schema-rejected", runHandoffV38CorruptSchema)
	t.Run("precreated-corrupt-table-rejected", runHandoffV38CorruptPrecreatedSchema)
	t.Run("future-version-and-old-binary-barrier", runHandoffV38FutureVersion)
}

func seedHandoffLinkClaim(t *testing.T, s *Store, name string) (string, string, *ACPAssignment) {
	t.Helper()
	p := mustCreateProject(t, s, name)
	reqID, cardID, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffNoErr(t, s.StartACPPrompt(t.Context(), claim, "sess-"+name, "profile-"+name))
	return reqID, cardID, claim
}

// Observable failure: a claim-scoped mutation receipt could commit without its
// claim link.
func TestHandoffRecoveryClaimReceiptLinksSuccessfulMutation(t *testing.T) {
	s := openTest(t)
	reqID, cardID, claim := seedHandoffLinkClaim(t, s, "handoff-link")
	key := uuid.NewV4().String()
	target := RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim.Claim}
	_, err := s.MutateRequest(t.Context(), target, key, RequestInput{ExpectedVersion: 1, State: "development"})
	handoffNoErr(t, err)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=? AND request_id=? AND claim=? AND participant=?", key, reqID, claim.Claim, cardID)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=?", key)

	manualKey := uuid.NewV4().String()
	manualTarget := RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move"}
	_, err = s.MutateRequest(t.Context(), manualTarget, manualKey, RequestInput{ExpectedVersion: 2, State: "review", Revision: handoffTestHeadA})
	handoffNoErr(t, err)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=?", manualKey)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", manualKey)
}

// Observable failure: a rejected claim-scoped mutation could leave a receipt link.
func TestHandoffRecoveryClaimReceiptLinksRejectedMutation(t *testing.T) {
	s := openTest(t)
	reqID, cardID, claim := seedHandoffLinkClaim(t, s, "handoff-reject")
	key := uuid.NewV4().String()
	_, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim.Claim}, key, RequestInput{ExpectedVersion: 99, State: "development"})
	if err == nil {
		t.Fatal("expected stale-version mutation to fail")
	}
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM mutation_receipts WHERE key=?", key)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_claim_receipts")
	var state string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT json_extract(record,'$.state') FROM request_cards WHERE id=?", cardID).Scan(&state))
	if state != "planned" {
		t.Fatalf("rejected mutation changed card state=%q", state)
	}
}

func assertHandoffReplayKeepsLink(t *testing.T, s *Store, cardID, key, claimA string) {
	t.Helper()
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", key)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=? AND claim=?", key, claimA)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=?", key)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM request_transitions WHERE card_id=?", cardID)
	var version int
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT json_extract(record,'$.version') FROM request_cards WHERE id=?", cardID).Scan(&version))
	if version != 2 {
		t.Fatalf("replay changed card version=%d", version)
	}
}

// Observable failure: replaying a receipt with another claim could rewrite the
// link or repeat the mutation.
func TestHandoffRecoveryClaimReceiptLinksReplayOtherClaim(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-replay")
	reqID, cardID, claimA := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffNoErr(t, s.StartACPPrompt(t.Context(), claimA, "sess-a", "profile-a"))
	key := uuid.NewV4().String()
	in := RequestInput{ExpectedVersion: 1, State: "development"}
	resA, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claimA.Claim}, key, in)
	handoffNoErr(t, err)
	handoffNoErr(t, s.FinishACP(t.Context(), claimA, ""))
	b := workBoard{t, s, p.ID}
	b.act(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: cardID, Text: "continue with the same work"})
	claimB, err := s.ClaimACP(t.Context(), p.ID)
	handoffNoErr(t, err)
	if claimB == nil || claimB.Claim == claimA.Claim || claimB.Participant != cardID {
		t.Fatalf("second claim failed: claim=%+v", claimB)
	}
	handoffNoErr(t, s.StartACPPrompt(t.Context(), claimB, "sess-b", "profile-b"))
	resB, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claimB.Claim}, key, in)
	handoffNoErr(t, err)
	if string(resB.Body) != string(resA.Body) {
		t.Fatal("replay with another claim changed response body")
	}
	assertHandoffReplayKeepsLink(t, s, cardID, key, claimA.Claim)
}

// Observable failure: replaying a manual receipt with a claim could create a link.
func TestHandoffRecoveryClaimReceiptLinksManualReplay(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-manual-replay")
	reqID, cardID, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	manualKey := uuid.NewV4().String()
	in := RequestInput{ExpectedVersion: 1, State: "development"}
	resManual, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move"}, manualKey, in)
	handoffNoErr(t, err)
	handoffNoErr(t, s.StartACPPrompt(t.Context(), claim, "sess-manual-replay", "profile-manual-replay"))
	resReplay, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim.Claim}, manualKey, in)
	handoffNoErr(t, err)
	if string(resReplay.Body) != string(resManual.Body) {
		t.Fatal("manual receipt replay body changed")
	}
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", manualKey)
}

// Observable failure: a link insert failure could leave a committed receipt or mutation.
func TestHandoffRecoveryClaimReceiptLinksRollback(t *testing.T) {
	s := openTest(t)
	reqID, cardID, claim := seedHandoffLinkClaim(t, s, "handoff-link-rollback")
	mustExecStore(t, s, `CREATE TRIGGER fail_claim_link BEFORE INSERT ON acp_claim_receipts BEGIN SELECT RAISE(ABORT,'fault'); END;`)
	key := uuid.NewV4().String()
	target := RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim.Claim}
	_, err := s.MutateRequest(t.Context(), target, key, RequestInput{ExpectedVersion: 1, State: "development"})
	if err == nil {
		t.Fatal("link failure unexpectedly committed mutation")
	}
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM mutation_receipts WHERE key=?", key)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_claim_receipts")
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM request_transitions WHERE card_id=?", cardID)
	var state string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT json_extract(record,'$.state') FROM request_cards WHERE id=?", cardID).Scan(&state))
	if state != "planned" {
		t.Fatalf("link failure left card state=%q", state)
	}
	mustExecStore(t, s, "DROP TRIGGER fail_claim_link;")
	_, err = s.MutateRequest(t.Context(), target, key, RequestInput{ExpectedVersion: 1, State: "development"})
	handoffNoErr(t, err)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", key)
}

func handoffStartVerified(t *testing.T, s *Store, claim *ACPAssignment, session string) error {
	t.Helper()
	return s.StartACPPromptWithMeta(t.Context(), claim, session, "profile-"+session, ACPTurnStart{
		VerifiedBranch: handoffStringPtr(handoffTestBranch),
		VerifiedHead:   handoffStringPtr(handoffTestHeadA),
	})
}

// Observable failure: StartACPPromptWithMeta could omit or miscompute the
// owner channel insertion mark in the verified start snapshot.
func TestHandoffRecoveryTurnStartSnapshotVerifiedMark(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-snapshot")
	reqID, cardID, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffInsertChannelMessage(t, s, reqID, domain.RequestOwner, domain.Coordinator, "owner to coordinator")
	handoffInsertChannelMessage(t, s, reqID, domain.Coordinator, cardID, "coordinator to developer")
	handoffInsertChannelMessage(t, s, reqID, cardID, domain.RequestOwner, "developer to owner")
	firstMark := handoffInsertChannelMessage(t, s, reqID, domain.RequestOwner, cardID, "owner to developer 1")
	lastMark := handoffInsertChannelMessage(t, s, reqID, domain.RequestOwner, cardID, "owner to developer 2")
	if lastMark <= firstMark {
		t.Fatalf("unexpected rowids first=%d last=%d", firstMark, lastMark)
	}
	handoffNoErr(t, handoffStartVerified(t, s, claim, "sess-snap"))
	var gotReq, gotParticipant, gotBranch, gotHead, gotCreated string
	var gotMark sql.NullInt64
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), `SELECT request_id,participant,branch,start_head,owner_channel_mark,created_at
 FROM acp_turn_starts WHERE claim_id=?`, claim.Claim).Scan(&gotReq, &gotParticipant, &gotBranch, &gotHead, &gotMark, &gotCreated))
	if gotReq != reqID || gotParticipant != cardID || gotBranch != handoffTestBranch || gotHead != handoffTestHeadA || !gotMark.Valid || gotMark.Int64 != lastMark || gotCreated == "" {
		t.Fatalf("unexpected start snapshot: req=%q participant=%q branch=%q head=%q mark=%+v created=%q",
			gotReq, gotParticipant, gotBranch, gotHead, gotMark, gotCreated)
	}
	afterMark := handoffInsertChannelMessage(t, s, reqID, domain.RequestOwner, cardID, "owner after start")
	if afterMark <= lastMark {
		t.Fatalf("expected later owner message after mark, got %d <= %d", afterMark, lastMark)
	}
}

// Observable failure: absence of an owner addressed message could be recorded
// as a numeric mark instead of NULL.
func TestHandoffRecoveryTurnStartSnapshotAbsentMark(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-snapshot-absent")
	reqID, _, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffInsertChannelMessage(t, s, reqID, domain.RequestOwner, domain.Coordinator, "owner to coordinator only")
	handoffNoErr(t, handoffStartVerified(t, s, claim, "sess-absent"))
	var mark sql.NullInt64
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT owner_channel_mark FROM acp_turn_starts WHERE claim_id=?", claim.Claim).Scan(&mark))
	if mark.Valid {
		t.Fatalf("expected NULL owner_channel_mark, got %+v", mark)
	}
}

// Observable failure: existing callers without verification could be broken or
// could accidentally record a start snapshot.
func TestHandoffRecoveryTurnStartSnapshotOldCallerCompatible(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-snapshot-old")
	_, _, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffNoErr(t, s.StartACPPromptWithMeta(t.Context(), claim, "sess-old", "profile-old", ACPTurnStart{}))
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", claim.Claim)
	var phase, status string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=? AND claim=?", claim.RequestID, claim.Participant, claim.Claim).Scan(&phase))
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT status FROM acp_turns WHERE claim_id=?", claim.Claim).Scan(&status))
	if phase != "running" || status != "open" {
		t.Fatalf("unverified start phase=%q status=%q", phase, status)
	}
}

// Observable failure: partial or invalid caller verification could still
// record a snapshot or mutate the claim.
func TestHandoffRecoveryTurnStartSnapshotInvalidVerification(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-snapshot-invalid")
	_, _, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	cases := []ACPTurnStart{
		{VerifiedBranch: handoffStringPtr(handoffTestBranch)},
		{VerifiedHead: handoffStringPtr(handoffTestHeadA)},
		{VerifiedBranch: handoffStringPtr(handoffTestBranch), VerifiedHead: handoffStringPtr("short")},
		{VerifiedBranch: handoffStringPtr("-bad"), VerifiedHead: handoffStringPtr(handoffTestHeadA)},
	}
	for i, meta := range cases {
		err := s.StartACPPromptWithMeta(t.Context(), claim, "sess-invalid", "profile-invalid", meta)
		assertDomainErrCode(t, err, "invalid_request")
		handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", claim.Claim)
		var phase string
		handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=? AND claim=?", claim.RequestID, claim.Participant, claim.Claim).Scan(&phase))
		if phase != "setup" {
			t.Fatalf("case %d changed assignment phase=%q", i, phase)
		}
	}
	handoffNoErr(t, handoffStartVerified(t, s, claim, "sess-valid"))
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", claim.Claim)
}

// Observable failure: a snapshot insert failure could leave the assignment running.
func TestHandoffRecoveryTurnStartSnapshotRollback(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-snapshot-rollback")
	_, _, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	mustExecStore(t, s, `CREATE TRIGGER fail_turn_start_snapshot BEFORE INSERT ON acp_turn_starts BEGIN SELECT RAISE(ABORT,'fault'); END;`)
	if err := handoffStartVerified(t, s, claim, "sess-snap-rb"); err == nil {
		t.Fatal("snapshot failure unexpectedly committed start")
	}
	var phase, turnPhase, turnStatus string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=? AND claim=?", claim.RequestID, claim.Participant, claim.Claim).Scan(&phase))
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT phase,status FROM acp_turns WHERE claim_id=?", claim.Claim).Scan(&turnPhase, &turnStatus))
	if phase != "setup" || turnPhase != "setup" || turnStatus != "open" {
		t.Fatalf("rollback state assignment=%q turn=%q/%q", phase, turnPhase, turnStatus)
	}
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", claim.Claim)
	mustExecStore(t, s, "DROP TRIGGER fail_turn_start_snapshot;")
	handoffNoErr(t, handoffStartVerified(t, s, claim, "sess-snap-rb"))
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_turn_starts WHERE claim_id=?", claim.Claim)
}

type handoffConstraintFixture struct {
	s        *Store
	reqID    string
	cardID   string
	claim    *ACPAssignment
	message  string
	moveKey  string
	receipt2 string
	claim2   *ACPAssignment
	req2     string
	message2 string
}

func seedHandoffConstraintFixture(t *testing.T, s *Store) handoffConstraintFixture {
	t.Helper()
	p := mustCreateProject(t, s, "handoff-constraints")
	reqID, cardID, claim := handoffPrepareDeveloperClaim(t, s, p.ID)
	handoffNoErr(t, handoffStartVerified(t, s, claim, "sess-constraints"))
	moveKey := uuid.NewV4().String()
	_, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardID, CardID: cardID, Action: "move", Claim: claim.Claim}, moveKey, RequestInput{ExpectedVersion: 1, State: "development"})
	handoffNoErr(t, err)
	handoffInsertChannelMessage(t, s, reqID, cardID, domain.Coordinator, "fixture channel")
	var messageID string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT id FROM request_channel WHERE request_id=? ORDER BY rowid DESC LIMIT 1", reqID).Scan(&messageID))

	p2 := mustCreateProject(t, s, "handoff-constraints-2")
	req2 := mustCreateWorkRequest(t, s, p2.ID, "second handoff turn")
	coord2, err := s.ClaimACP(t.Context(), p2.ID)
	handoffNoErr(t, err)
	if coord2 == nil {
		t.Fatal("missing second coordinator claim")
	}
	handoffNoErr(t, handoffStartVerified(t, s, coord2, "sess-constraints-2"))
	handoffInsertChannelMessage(t, s, req2.ID, domain.Coordinator, domain.Coordinator, "second fixture channel")
	var message2ID string
	handoffNoErr(t, s.db.QueryRowContext(t.Context(), "SELECT id FROM request_channel WHERE request_id=? ORDER BY rowid DESC LIMIT 1", req2.ID).Scan(&message2ID))
	receipt2 := uuid.NewV4().String()
	handoffInsertReceipt(t, s, receipt2)
	return handoffConstraintFixture{s: s, reqID: reqID, cardID: cardID, claim: claim, message: messageID, moveKey: moveKey, receipt2: receipt2, claim2: coord2, req2: req2.ID, message2: message2ID}
}

func assertHandoffLinkConstraints(t *testing.T, f handoffConstraintFixture) {
	t.Helper()
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_claim_receipts(receipt_key,request_id,claim,participant) VALUES(?,?,?,?)`, f.moveKey, f.reqID, uuid.NewV4().String(), f.cardID)
	extraReceipt := uuid.NewV4().String()
	handoffInsertReceipt(t, f.s, extraReceipt)
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_claim_receipts(receipt_key,request_id,claim,participant) VALUES(?,?,?,?)`, extraReceipt, f.reqID, "", f.cardID)
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_claim_receipts(receipt_key,request_id,claim,participant) VALUES(?,?,?,?)`, extraReceipt, f.reqID, f.claim.Claim, uuid.NewV4().String())
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_claim_receipts(receipt_key,request_id,claim,participant) VALUES(?,?,?,?)`, uuid.NewV4().String(), f.reqID, f.claim.Claim, f.cardID)
}

func assertHandoffSnapshotConstraints(t *testing.T, f handoffConstraintFixture) {
	t.Helper()
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_turn_starts(claim_id,request_id,participant,branch,start_head,owner_channel_mark,created_at) VALUES(?,?,?,?,?,?,?)`, f.claim.Claim, f.reqID, f.cardID, "other", handoffTestHeadB, nil, "2026-12-25T10:00:00Z")
	handoffExpectSQLFail(t, f.s, "UPDATE acp_turn_starts SET start_head='short' WHERE claim_id=?", f.claim.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_turn_starts SET branch='' WHERE claim_id=?", f.claim.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_turn_starts SET owner_channel_mark=0 WHERE claim_id=?", f.claim.Claim)
	handoffExpectSQLFail(t, f.s, `INSERT INTO acp_turn_starts(claim_id,request_id,participant,branch,start_head,owner_channel_mark,created_at) VALUES(?,?,?,?,?,?,?)`, uuid.NewV4().String(), f.reqID, f.cardID, handoffTestBranch, handoffTestHeadB, nil, "2026-12-25T10:00:00Z")
}

func assertHandoffMarkerConstraints(t *testing.T, f handoffConstraintFixture) {
	t.Helper()
	_, err := f.s.db.ExecContext(t.Context(), `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`, f.claim.Claim, f.reqID, f.cardID, f.message, f.moveKey, handoffTestHeadA, handoffTestHeadB, "2026-12-25T10:00:00Z")
	handoffNoErr(t, err)
	extraMessageRow := handoffInsertChannelMessage(t, f.s, f.reqID, f.cardID, domain.Coordinator, "duplicate claim fixture")
	_ = extraMessageRow
	var extraMessageID string
	handoffNoErr(t, f.s.db.QueryRowContext(t.Context(), "SELECT id FROM request_channel WHERE request_id=? ORDER BY rowid DESC LIMIT 1", f.reqID).Scan(&extraMessageID))
	extraReceipt := uuid.NewV4().String()
	handoffInsertReceipt(t, f.s, extraReceipt)
	handoffExpectUniqueFail(t, f.s, `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`, f.claim.Claim, f.reqID, f.cardID, extraMessageID, extraReceipt, handoffTestHeadA, handoffTestHeadB, "2026-12-25T10:00:00Z")
	_, err = f.s.db.ExecContext(t.Context(), `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`, f.claim2.Claim, f.req2, domain.Coordinator, f.message2, f.receipt2, handoffTestHeadA, handoffTestHeadB, "2026-12-25T10:00:00Z")
	handoffNoErr(t, err)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_handoff_fact_messages SET message_id=? WHERE claim_id=?", f.message, f.claim2.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_handoff_fact_messages SET receipt_key=? WHERE claim_id=?", f.moveKey, f.claim2.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_handoff_fact_messages SET head_revision=start_head WHERE claim_id=?", f.claim2.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_handoff_fact_messages SET message_id=? WHERE claim_id=?", uuid.NewV4().String(), f.claim2.Claim)
	handoffExpectSQLFail(t, f.s, "UPDATE acp_handoff_fact_messages SET receipt_key=? WHERE claim_id=?", uuid.NewV4().String(), f.claim2.Claim)
}

// Observable failure: v38 tables could accept duplicate claim, receipt or
// message links, zero-length keys, equal start/result heads, or rows whose
// parent request, turn, assignment, receipt or channel message is missing.
func TestHandoffRecoveryV38UniquenessChecksAndForeignKeyLinks(t *testing.T) {
	s := openTest(t)
	f := seedHandoffConstraintFixture(t, s)
	assertHandoffLinkConstraints(t, f)
	assertHandoffSnapshotConstraints(t, f)
	assertHandoffMarkerConstraints(t, f)
}

func TestHandoffRecoveryV38SchemaMetadataRequirements(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate string
	}{
		{
			name: "non-unique claim index",
			mutate: `DROP INDEX acp_handoff_fact_messages_claim;
				CREATE INDEX acp_handoff_fact_messages_claim ON acp_handoff_fact_messages(claim_id);`,
		},
		{
			name: "unique index with wrong columns",
			mutate: `DROP INDEX acp_handoff_fact_messages_claim;
				CREATE UNIQUE INDEX acp_handoff_fact_messages_claim ON acp_handoff_fact_messages(request_id);`,
		},
		{
			name: "table without required foreign keys",
			mutate: `DROP TABLE acp_claim_receipts;
				CREATE TABLE acp_claim_receipts (
				 receipt_key TEXT NOT NULL,
				 request_id TEXT NOT NULL,
				 claim TEXT NOT NULL CHECK(length(claim) > 0),
				 participant TEXT NOT NULL CHECK(length(participant) > 0)
				);
				CREATE UNIQUE INDEX acp_claim_receipts_receipt ON acp_claim_receipts(receipt_key);
				CREATE INDEX acp_claim_receipts_claim ON acp_claim_receipts(request_id, claim, participant);`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "v38-metadata.sqlite")
			s, err := Open(t.Context(), path)
			handoffNoErr(t, err)
			handoffNoErr(t, s.Close())
			raw, err := sql.Open("sqlite", path)
			handoffNoErr(t, err)
			if _, err := raw.ExecContext(t.Context(), tc.mutate); err != nil {
				_ = raw.Close()
				t.Fatalf("tamper v38 schema: %v", err)
			}
			handoffNoErr(t, raw.Close())
			reopened, err := Open(t.Context(), path)
			if err == nil {
				_ = reopened.Close()
				t.Fatalf("tampered v38 schema (%s) unexpectedly opened", tc.name)
			}
			if !strings.Contains(err.Error(), "invalid ACP handoff v38 schema") {
				t.Fatalf("tampered schema error = %v, want invalid ACP handoff v38 schema", err)
			}
		})
	}
}

func TestHandoffRecoveryClaimReceiptLinksSaveRequestPlan(t *testing.T) {
	s := openTest(t)
	p := mustCreateProject(t, s, "handoff-plan-link")
	req := mustStartPlanRequest(t, s, p.ID, "handoff plan link")
	card := mustAddPlanCard(t, s, req.ID, "Plan card", nil, false)

	manualKey := uuid.NewV4().String()
	manualTarget := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID}
	manualInput := SaveRequestPlanInput{ExpectedVersion: 0, Text: "manual plan", CardIDs: []string{card.ID}}
	mustSaveRequestPlan(t, s, manualTarget, manualKey, manualInput)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=?", manualKey)
	handoffExpectCount(t, s, 0, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", manualKey)

	coord := mustClaimAndStartTarget(t, s, p.ID, req.ID, domain.Coordinator, "sess-plan-link")
	claimedTarget := RequestTarget{Actor: domain.Coordinator, RequestID: req.ID, Claim: coord.Claim}
	planKey := uuid.NewV4().String()
	planInput := SaveRequestPlanInput{ExpectedVersion: 1, Text: "claimed plan", CardIDs: []string{card.ID}}
	mustSaveRequestPlan(t, s, claimedTarget, planKey, planInput)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=? AND request_id=? AND claim=? AND participant=?",
		planKey, req.ID, coord.Claim, domain.Coordinator)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM mutation_receipts WHERE key=?", planKey)

	// Replaying the committed plan key returns the saved receipt without
	// creating another claim link or plan version.
	mustSaveRequestPlan(t, s, claimedTarget, planKey, planInput)
	handoffExpectCount(t, s, 1, "SELECT count(*) FROM acp_claim_receipts WHERE receipt_key=?", planKey)
	handoffExpectCount(t, s, 2, "SELECT count(*) FROM request_plan_versions WHERE request_id=?", req.ID)
}

func TestHandoffRecoveryReceiptKeyDeterministicCanonicalUUID(t *testing.T) {
	claim := uuid.NewV4().String()
	key := acpHandoffFactReceiptKey(claim, acpHandoffFactOperation)
	if key != acpHandoffFactReceiptKey(claim, acpHandoffFactOperation) {
		t.Fatal("handoff fact receipt key is not deterministic")
	}
	if !observerUUID(key) {
		t.Fatalf("handoff fact receipt key %q is not a canonical UUID", key)
	}
	if other := acpHandoffFactReceiptKey(uuid.NewV4().String(), acpHandoffFactOperation); other == key {
		t.Fatal("handoff fact receipt key ignores claim")
	}
	if other := acpHandoffFactReceiptKey(claim, "other_operation"); other == key {
		t.Fatal("handoff fact receipt key ignores operation kind")
	}
}
