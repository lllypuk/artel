package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type v45ToV46Fixture struct {
	dbPath     string
	reqCoord1  string
	reqCoord2  string
	reqDirect  string
	cardA      string
	cardB      string
	cardSingle string
	cardDirect string
}

func seedV45FixtureWithGapsForV46Test(t *testing.T) v45ToV46Fixture {
	t.Helper()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v46-migrate.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateProject(t, s, "v46-proj")

	insertReq := func(goal, execMode string) string {
		id := uuid.NewV4().String()
		rec := domain.Request{
			ID: id, ProjectID: proj.ID, Goal: goal, State: "in_progress",
			ProtocolVersion: domain.RequestProtocolReviewFlow,
			ExecutionMode:   execMode, Coordinator: domain.Coordinator,
			CreatedAt: "2026-12-29T10:00:00Z",
		}
		raw, mErr := json.Marshal(rec)
		if mErr != nil {
			t.Fatal(mErr)
		}
		if _, eErr := s.db.ExecContext(ctx, `INSERT INTO work_requests(id,project_id,record,execution_mode) VALUES(?,?,?,?)`,
			id, proj.ID, string(raw), execMode); eErr != nil {
			t.Fatal(eErr)
		}
		return id
	}
	insertCard := func(reqID, title string) string {
		id := uuid.NewV4().String()
		rec := domain.RequestCard{
			ID: id, RequestID: reqID, Title: title, Developer: id,
			State: "development", Version: 1, DependsOn: []string{},
		}
		raw, mErr := json.Marshal(rec)
		if mErr != nil {
			t.Fatal(mErr)
		}
		if _, eErr := s.db.ExecContext(ctx, `INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)`,
			id, reqID, string(raw), "2026-12-29T10:01:00Z"); eErr != nil {
			t.Fatal(eErr)
		}
		return id
	}

	reqCoord1 := insertReq("Multi-card coord", domain.ExecutionModeCoordinator)
	reqCoord2 := insertReq("Single-card coord", domain.ExecutionModeCoordinator)
	reqDirect := insertReq("Direct task", domain.ExecutionModeDirect)
	cardA := insertCard(reqCoord1, "SD11")
	cardB := insertCard(reqCoord1, "SD12")
	cardSingle := insertCard(reqCoord2, "Solo card")
	cardDirect := insertCard(reqDirect, "Direct task")

	// Downgrade request_numbers back to exact v45 DDL with gaps (#1, #3, #4)
	// and higher historical sqlite_sequence=10.
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE request_numbers;
CREATE TABLE request_numbers (
 short_id INTEGER PRIMARY KEY AUTOINCREMENT,
 request_id TEXT NOT NULL UNIQUE REFERENCES work_requests(id)
);
INSERT INTO request_numbers(short_id, request_id) VALUES (1, ?), (3, ?), (4, ?);
DELETE FROM sqlite_sequence WHERE name='request_numbers';
INSERT INTO sqlite_sequence(name, seq) VALUES ('request_numbers', 10);
PRAGMA user_version=45;`, reqCoord1, reqCoord2, reqDirect); err != nil {
		t.Fatalf("seed v45 schema: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return v45ToV46Fixture{
		dbPath: dbPath, reqCoord1: reqCoord1, reqCoord2: reqCoord2, reqDirect: reqDirect,
		cardA: cardA, cardB: cardB, cardSingle: cardSingle, cardDirect: cardDirect,
	}
}

func assertV46BackfillAndSequence(t *testing.T, s *Store, f v45ToV46Fixture) {
	t.Helper()
	ctx := t.Context()
	for _, want := range []struct {
		shortID int64
		kind    string
		reqID   string
		reqNum  int64
		cardID  string
	}{
		{1, domain.RequestNumberKindRequest, f.reqCoord1, 1, ""},
		{3, domain.RequestNumberKindRequest, f.reqCoord2, 3, ""},
		{4, domain.RequestNumberKindRequest, f.reqDirect, 4, ""},
		{11, domain.RequestNumberKindCard, f.reqCoord1, 1, f.cardA},
		{12, domain.RequestNumberKindCard, f.reqCoord1, 1, f.cardB},
		{13, domain.RequestNumberKindCard, f.reqCoord2, 3, f.cardSingle},
	} {
		got, err := s.LookupRequestByNumber(ctx, want.shortID)
		if err != nil {
			t.Fatalf("LookupRequestByNumber(%d): %v", want.shortID, err)
		}
		if got.Kind != want.kind || got.RequestID != want.reqID || got.RequestShortID != want.reqNum || got.CardID != want.cardID {
			t.Fatalf("LookupRequestByNumber(%d)=%+v want kind=%s req=%s(#%d) card=%s",
				want.shortID, got, want.kind, want.reqID, want.reqNum, want.cardID)
		}
	}
	// Hidden 1:1 direct card MUST NOT receive a separate number.
	var directCount int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM request_numbers WHERE card_id=?`, f.cardDirect).Scan(&directCount); err != nil || directCount != 0 {
		t.Fatalf("direct card must not be numbered: count=%d err=%v", directCount, err)
	}
	// Card records must never persist short_id in JSON.
	for _, cid := range []string{f.cardA, f.cardB, f.cardSingle, f.cardDirect} {
		var raw string
		if err := s.db.QueryRowContext(ctx, `SELECT record FROM request_cards WHERE id=?`, cid).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, `"short_id"`) {
			t.Fatalf("request_cards.record persisted short_id for %s: %s", cid, raw)
		}
	}
	var seq int64
	if err := s.db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='request_numbers'`).Scan(&seq); err != nil || seq != 13 {
		t.Fatalf("sqlite_sequence(request_numbers)=%d want 13 err=%v", seq, err)
	}
}

func TestV46MigrationFromV45PreservesGapsBackfillsNonDirectCardsAndReopenVacuum(t *testing.T) {
	ctx := t.Context()
	f := seedV45FixtureWithGapsForV46Test(t)

	s, err := OpenWithoutFreshTemplateForTest(ctx, f.dbPath)
	if err != nil {
		t.Fatalf("upgrade v45->v46 failed: %v", err)
	}
	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded user_version=%d want %d err=%v", ver, schemaVersion, err)
	}
	assertV46ForeignKeysDeclaredAndEnforced(t, s)
	assertV46BackfillAndSequence(t, s, f)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertV46ReopenVacuumAndPostUpgrade(t, f.dbPath)
}

func assertV46ReopenVacuumAndPostUpgrade(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	// Reopen twice and VACUUM: sqlite_sequence MUST stay pinned at 13.
	for i := range 2 {
		reopened, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
		if err != nil {
			t.Fatalf("reopen %d: %v", i, err)
		}
		if i == 0 {
			if _, err := reopened.db.ExecContext(ctx, "VACUUM"); err != nil {
				t.Fatalf("VACUUM: %v", err)
			}
		}
		var seq int64
		if err := reopened.db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name='request_numbers'`).Scan(&seq); err != nil || seq != 13 {
			t.Fatalf("reopen %d drifted sqlite_sequence to %d want 13 err=%v", i, seq, err)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}

	// Next created request gets #14 and next coordinator card gets #15.
	s2, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	proj := mustCreateProject(t, s2, "v46-after")
	rRes, err := s2.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Post-upgrade request", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var nextReq domain.Request
	_ = json.Unmarshal(rRes.Body, &nextReq)
	if nextReq.ShortID != 14 {
		t.Fatalf("post-upgrade request short_id=%d want 14", nextReq.ShortID)
	}
	if _, err := s2.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: nextReq.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cRes, err := s2.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: nextReq.ID}, uuid.NewV4().String(), RequestInput{Title: "Post-upgrade card"})
	if err != nil {
		t.Fatal(err)
	}
	var nextCard domain.RequestCard
	_ = json.Unmarshal(cRes.Body, &nextCard)
	if nextCard.ShortID != 15 {
		t.Fatalf("post-upgrade card short_id=%d want 15", nextCard.ShortID)
	}

	// Future version schemaVersion+1 must fail closed.
	if _, err := s2.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
	if _, err := OpenWithoutFreshTemplateForTest(ctx, dbPath); err == nil {
		t.Fatalf("expected Open to reject future schema version %d", schemaVersion+1)
	}
}

func assertV46ForeignKeysDeclaredAndEnforced(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	fkRows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("PRAGMA foreign_key_check failed after v46 upgrade")
	}
	_ = fkRows.Close()

	listRows, err := s.db.QueryContext(ctx, `SELECT "table", "from", "to" FROM pragma_foreign_key_list('request_numbers')`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listRows.Close() }()
	var hasReqFK, hasCardFK bool
	for listRows.Next() {
		var tbl, fromCol, toCol string
		if err := listRows.Scan(&tbl, &fromCol, &toCol); err != nil {
			t.Fatal(err)
		}
		if tbl == "work_requests" && fromCol == "request_id" && toCol == "id" {
			hasReqFK = true
		}
		if tbl == "request_cards" && fromCol == "card_id" && toCol == "id" {
			hasCardFK = true
		}
	}
	if !hasReqFK || !hasCardFK {
		t.Fatalf("request_numbers missing expected foreign keys: req=%v card=%v", hasReqFK, hasCardFK)
	}
	// Orphan request_id and card_id inserts must be rejected by foreign keys.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_numbers(request_id) VALUES(?)`, uuid.NewV4().String()); err == nil {
		t.Fatal("expected FK rejection for orphan request_id")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_numbers(card_id) VALUES(?)`, uuid.NewV4().String()); err == nil {
		t.Fatal("expected FK rejection for orphan card_id")
	}
}

func TestV46MigrationEmptyRollbackAndCorruptedSchemaFailClosed(t *testing.T) {
	ctx := t.Context()

	// 1. Empty v45 DB upgrades cleanly without inserting bogus seq=0.
	emptyPath := filepath.Join(t.TempDir(), "v46-empty.sqlite")
	s, err := Open(ctx, emptyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE request_numbers;
CREATE TABLE request_numbers (
 short_id INTEGER PRIMARY KEY AUTOINCREMENT,
 request_id TEXT NOT NULL UNIQUE REFERENCES work_requests(id)
);
DELETE FROM sqlite_sequence WHERE name='request_numbers';
PRAGMA user_version=45;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := OpenWithoutFreshTemplateForTest(ctx, emptyPath)
	if err != nil {
		t.Fatalf("empty v45->v46 failed: %v", err)
	}
	var seqRows int
	if err := upgraded.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_sequence WHERE name='request_numbers'`).Scan(&seqRows); err != nil || seqRows != 0 {
		t.Fatalf("empty v46 DB should have 0 sqlite_sequence rows for request_numbers, got %d err=%v", seqRows, err)
	}
	proj := mustCreateProject(t, upgraded, "v46-empty-proj")
	res, err := upgraded.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "First after empty upgrade",
	})
	if err != nil {
		t.Fatal(err)
	}
	var r1 domain.Request
	_ = json.Unmarshal(res.Body, &r1)
	if r1.ShortID != 1 {
		t.Fatalf("first request after empty v45->v46 got #%d want #1", r1.ShortID)
	}
	_ = upgraded.Close()

	assertV46AtomicRollbackInsideMigration(t)
	assertCorruptedV46SchemaFailClosed(t)
}

func assertV46AtomicRollbackInsideMigration(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	// Valid v45 fixture that passes migrateV45 and rebuilds request_numbers inside
	// migrateV46, then overflows sqlite_sequence (MaxInt64) during v46 card backfill!
	f := seedV45FixtureWithGapsForV46Test(t)
	raw, err := Open(ctx, filepath.Join(t.TempDir(), "seed-overflow.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.db.ExecContext(ctx, `ATTACH DATABASE ? AS target`, f.dbPath); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.db.ExecContext(ctx, `UPDATE target.sqlite_sequence SET seq=9223372036854775807 WHERE name='request_numbers'`); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()

	if _, err := OpenWithoutFreshTemplateForTest(ctx, f.dbPath); err == nil {
		t.Fatal("expected v46 backfill overflow to fail and roll back migration")
	}
	probe, err := Open(ctx, filepath.Join(t.TempDir(), "probe.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probe.Close() }()
	if _, err := probe.db.ExecContext(ctx, `ATTACH DATABASE ? AS rolled`, f.dbPath); err != nil {
		t.Fatal(err)
	}
	var rolledVer, hasCardCol, stagingTbl, rowCount int
	var rolledSeq int64
	if err := probe.db.QueryRowContext(ctx, `PRAGMA rolled.user_version`).Scan(&rolledVer); err != nil || rolledVer != 45 {
		t.Fatalf("expected rolled-back user_version=45, got %d err=%v", rolledVer, err)
	}
	if err := probe.db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('request_numbers','rolled') WHERE name='card_id'`).Scan(&hasCardCol); err != nil || hasCardCol != 0 {
		t.Fatalf("expected original v45 request_numbers without card_id after rollback, got %d err=%v", hasCardCol, err)
	}
	if err := probe.db.QueryRowContext(ctx, `SELECT count(*) FROM rolled.sqlite_master WHERE type='table' AND name='request_numbers_v45'`).Scan(&stagingTbl); err != nil || stagingTbl != 0 {
		t.Fatalf("staging table request_numbers_v45 leaked after rollback: %d err=%v", stagingTbl, err)
	}
	if err := probe.db.QueryRowContext(ctx, `SELECT count(*) FROM rolled.request_numbers`).Scan(&rowCount); err != nil || rowCount != 3 {
		t.Fatalf("original v45 request_numbers rows altered by rollback: got %d want 3 err=%v", rowCount, err)
	}
	if err := probe.db.QueryRowContext(ctx, `SELECT seq FROM rolled.sqlite_sequence WHERE name='request_numbers'`).Scan(&rolledSeq); err != nil || rolledSeq != 9223372036854775807 {
		t.Fatalf("original sqlite_sequence altered by rollback: got %d err=%v", rolledSeq, err)
	}
}

func assertCorruptedV46SchemaFailClosed(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"missing_card_index", `DROP INDEX request_numbers_card_id_idx;`},
		{"non_unique_card_index", `DROP INDEX request_numbers_card_id_idx; CREATE INDEX request_numbers_card_id_idx ON request_numbers(card_id) WHERE card_id IS NOT NULL;`},
		{"non_partial_card_index", `DROP INDEX request_numbers_card_id_idx; CREATE UNIQUE INDEX request_numbers_card_id_idx ON request_numbers(card_id);`},
		{"missing_check_constraint", `DROP TABLE request_numbers; CREATE TABLE request_numbers(short_id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT REFERENCES work_requests(id), card_id TEXT REFERENCES request_cards(id)); CREATE UNIQUE INDEX request_numbers_request_id_idx ON request_numbers(request_id) WHERE request_id IS NOT NULL; CREATE UNIQUE INDEX request_numbers_card_id_idx ON request_numbers(card_id) WHERE card_id IS NOT NULL;`},
		{"wrong_check_constraint", `DROP TABLE request_numbers; CREATE TABLE request_numbers(short_id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT REFERENCES work_requests(id), card_id TEXT REFERENCES request_cards(id), CHECK(request_id IS NOT NULL)); CREATE UNIQUE INDEX request_numbers_request_id_idx ON request_numbers(request_id) WHERE request_id IS NOT NULL; CREATE UNIQUE INDEX request_numbers_card_id_idx ON request_numbers(card_id) WHERE card_id IS NOT NULL;`},
		{"missing_foreign_keys", `DROP TABLE request_numbers; CREATE TABLE request_numbers(short_id INTEGER PRIMARY KEY AUTOINCREMENT, request_id TEXT, card_id TEXT, CHECK((request_id IS NOT NULL AND card_id IS NULL) OR (request_id IS NULL AND card_id IS NOT NULL))); CREATE UNIQUE INDEX request_numbers_request_id_idx ON request_numbers(request_id) WHERE request_id IS NOT NULL; CREATE UNIQUE INDEX request_numbers_card_id_idx ON request_numbers(card_id) WHERE card_id IS NOT NULL;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), tc.name+".sqlite")
			sc, err := Open(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sc.db.ExecContext(ctx, tc.sql); err != nil {
				t.Fatal(err)
			}
			_ = sc.Close()
			if _, err := OpenWithoutFreshTemplateForTest(ctx, p); err == nil {
				t.Fatalf("%s: expected Open to reject corrupted v46 schema", tc.name)
			}
		})
	}
}

func TestV46DirectSkipUnifiedProjectionsReplayAndConcurrency(t *testing.T) {
	ctx := t.Context()
	s := openTestStoreV44(t)
	proj := mustCreateProject(t, s, "v46-live")
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	s.acpClock = func() time.Time { return now }

	// 1. Direct request gets #1; StartDirectRequest creates hidden card WITHOUT allocating #2!
	dirRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Direct goal", ExecutionMode: domain.ExecutionModeDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	var dirReq domain.Request
	_ = json.Unmarshal(dirRes.Body, &dirReq)
	if dirReq.ShortID != 1 {
		t.Fatalf("direct request short_id=%d want 1", dirReq.ShortID)
	}
	dirCard, started, err := s.StartDirectRequest(ctx, dirReq.ID)
	if err != nil || !started {
		t.Fatalf("StartDirectRequest: started=%v err=%v", started, err)
	}
	if dirCard.ShortID != 0 {
		t.Fatalf("direct hidden card must not allocate separate short_id, got %d", dirCard.ShortID)
	}

	// 2. Coordinator request gets #2 (proving direct did NOT burn #2).
	coordRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Team goal", ExecutionMode: domain.ExecutionModeCoordinator, ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var coordReq domain.Request
	_ = json.Unmarshal(coordRes.Body, &coordReq)
	if coordReq.ShortID != 2 {
		t.Fatalf("coordinator request short_id=%d want 2 (direct must not burn #2)", coordReq.ShortID)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: coordReq.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}

	// 3. Coordinator add-card allocates #3; idempotent replay returns #3 without allocating #4.
	c1Key := uuid.NewV4().String()
	c1Res, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: coordReq.ID}, c1Key, RequestInput{Title: "Card A"})
	if err != nil {
		t.Fatal(err)
	}
	var c1 domain.RequestCard
	_ = json.Unmarshal(c1Res.Body, &c1)
	if c1.ShortID != 3 {
		t.Fatalf("c1 short_id=%d want 3", c1.ShortID)
	}
	c1ReplayRes, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: coordReq.ID}, c1Key, RequestInput{Title: "Card A"})
	if err != nil {
		t.Fatal(err)
	}
	var c1Replay domain.RequestCard
	_ = json.Unmarshal(c1ReplayRes.Body, &c1Replay)
	if c1Replay.ShortID != 3 || c1Replay.ID != c1.ID {
		t.Fatalf("add-card replay mismatch: %+v vs %+v", c1Replay, c1)
	}

	c2Res, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: coordReq.ID}, uuid.NewV4().String(), RequestInput{
		Title: "Card B", DependsOn: []string{c1.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	var c2 domain.RequestCard
	_ = json.Unmarshal(c2Res.Body, &c2)
	if c2.ShortID != 4 {
		t.Fatalf("c2 short_id=%d want 4", c2.ShortID)
	}

	assertV46ReadAndKanbanProjections(t, s, proj.ID, dirReq, coordReq, c1, c2, now)
	assertV46ConcurrentCreateAndAddCard(t, s, proj.ID, coordReq.ID)
}

func assertV46ReadAndKanbanProjections(
	t *testing.T,
	s *Store,
	projID string,
	dirReq, coordReq domain.Request,
	c1, c2 domain.RequestCard,
	now time.Time,
) {
	t.Helper()
	ctx := t.Context()

	// Single card read & list cards read both return short_id.
	singleAny, err := s.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: coordReq.ID, CardID: c1.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if singleCard := singleAny.(domain.RequestCard); singleCard.ShortID != 3 {
		t.Fatalf("ReadRequest(card) short_id=%d want 3", singleCard.ShortID)
	}
	pageAny, err := s.ReadRequest(ctx, RequestTarget{Action: "cards", Actor: domain.RequestOwner, RequestID: coordReq.ID}, RequestQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	page := pageAny.(RequestPage)
	if len(page.Items) != 2 {
		t.Fatalf("cards page len=%d want 2", len(page.Items))
	}
	var gotCards []int64
	for _, raw := range page.Items {
		var c domain.RequestCard
		_ = json.Unmarshal(raw, &c)
		gotCards = append(gotCards, c.ShortID)
	}
	if !slices.Equal(gotCards, []int64{3, 4}) {
		t.Fatalf("ReadRequest(cards) short_ids=%v want [3 4]", gotCards)
	}
	assertV46KanbanAndLookup(t, s, projID, dirReq, coordReq, c1, c2, now)
}

func assertV46KanbanAndLookup(
	t *testing.T,
	s *Store,
	projID string,
	dirReq, coordReq domain.Request,
	c1, c2 domain.RequestCard,
	now time.Time,
) {
	t.Helper()
	ctx := t.Context()
	// Kanban projection: direct item has CardShortID=0/DisplayShortID=1; coordinator cards have CardShortID=3,4 and dep CardShortID=3.
	kb, err := s.KanbanTasks(ctx, KanbanTasksQuery{ProjectID: projID, Closed: ClosedFilterAll, Limit: 50, AsOf: now})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]KanbanTaskItem{}
	for _, it := range kb.Tasks {
		byID[it.ID] = it
		if it.RequestID == dirReq.ID && (it.CardShortID != 0 || it.RequestShortID != 1 || it.DisplayShortID() != 1) {
			t.Fatalf("direct kanban item=%+v want CardShortID=0 RequestShortID=1", it)
		}
	}
	k1 := byID["card:"+c1.ID]
	k2 := byID["card:"+c2.ID]
	if k1.CardShortID != 3 || k1.RequestShortID != 2 || k1.DisplayShortID() != 3 {
		t.Fatalf("kanban c1=%+v want card=3 req=2", k1)
	}
	if k2.CardShortID != 4 || k2.RequestShortID != 2 || k2.DisplayShortID() != 4 || len(k2.CardDependencies) != 1 || k2.CardDependencies[0].CardShortID != 3 {
		t.Fatalf("kanban c2=%+v want card=4 req=2 dep=3", k2)
	}
	assertV46CardLookup(t, s, coordReq, c1)
}

func assertV46CardLookup(t *testing.T, s *Store, coordReq domain.Request, c1 domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	// Live move of a numbered card MUST preserve short_id on the response while
	// NEVER persisting short_id inside request_cards.record JSON!
	moveRes, err := s.MutateRequest(ctx, RequestTarget{Action: "move", Actor: c1.ID, RequestID: coordReq.ID, CardID: c1.ID}, uuid.NewV4().String(), RequestInput{
		State: "development", ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("move numbered card: %v", err)
	}
	var moved domain.RequestCard
	if err := json.Unmarshal(moveRes.Body, &moved); err != nil || moved.ShortID != 3 || moved.State != "development" {
		t.Fatalf("move response must retain short_id=3: got %+v err=%v", moved, err)
	}
	var storedCardJSON string
	if err := s.db.QueryRowContext(ctx, `SELECT record FROM request_cards WHERE id=?`, c1.ID).Scan(&storedCardJSON); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedCardJSON, `"short_id"`) {
		t.Fatalf("request_cards.record persisted short_id after live move: %s", storedCardJSON)
	}
	// LookupRequestByNumber resolves card #3 with updated stage=development and parent #2.
	lkp, err := s.LookupRequestByNumber(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if lkp.Kind != domain.RequestNumberKindCard || lkp.ShortID != 3 || lkp.RequestShortID != 2 ||
		lkp.RequestID != coordReq.ID || lkp.CardID != c1.ID || lkp.CardTitle != "Card A" || lkp.CardStage != "development" || lkp.State != "in_progress" {
		t.Fatalf("unexpected card lookup: %+v", lkp)
	}
}

func assertV46ConcurrentCreateAndAddCard(t *testing.T, s *Store, projID, coordReqID string) {
	t.Helper()
	ctx := t.Context()
	const n = 6
	var wg sync.WaitGroup
	nums := make([]int64, n*2)
	errs := make([]error, n*2)
	for i := range n {
		wg.Add(2)
		go func(idx int) {
			defer wg.Done()
			res, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
				ProjectID: projID, Goal: fmt.Sprintf("concurrent req %d", idx),
			})
			if err != nil {
				errs[idx] = err
				return
			}
			var r domain.Request
			_ = json.Unmarshal(res.Body, &r)
			nums[idx] = r.ShortID
		}(i)
		go func(idx int) {
			defer wg.Done()
			res, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: coordReqID}, uuid.NewV4().String(), RequestInput{
				Title: fmt.Sprintf("concurrent card %d", idx),
			})
			if err != nil {
				errs[n+idx] = err
				return
			}
			var c domain.RequestCard
			_ = json.Unmarshal(res.Body, &c)
			nums[n+idx] = c.ShortID
		}(i)
	}
	wg.Wait()
	seen := map[int64]bool{}
	for i, num := range nums {
		if errs[i] != nil {
			t.Fatalf("concurrent op %d failed: %v", i, errs[i])
		}
		if num <= 4 || seen[num] {
			t.Fatalf("duplicate or non-monotonic short_id=%d in %v", num, nums)
		}
		seen[num] = true
	}
}
