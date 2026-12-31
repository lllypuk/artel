package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestResultsV4UpgradePreservesDomainAndRollsBackFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v4.sqlite")
	before, events, receipts := populatedV1(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	beforeLegacy := legacyTaskQueueDump(t, db)
	for _, migration := range []string{observerSchema, deliverySchema, questionsSchema} {
		if _, err := db.ExecContext(t.Context(), migration); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	original := resultsSchema
	resultsSchema = original + "\nTHIS IS AN INJECTED RESULTS UPGRADE ERROR;"
	s, err := Open(t.Context(), path)
	resultsSchema = original
	if err == nil {
		_ = s.Close()
		t.Fatal("bad results migration succeeded")
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := &Store{db: db}
	after, err := old.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	afterEvents, err := old.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	afterLegacy := legacyTaskQueueDump(t, db)
	var version, tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('task_results','current_task_results','task_reviews')").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if version != 4 || tables != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(events, afterEvents) || string(receipts) != string(receiptDump(t, old)) || string(beforeLegacy) != string(afterLegacy) {
		t.Fatal("partial results migration committed")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertResultsV4Recovery(t, path, before, beforeLegacy)
}

func assertResultsV4Recovery(t *testing.T, path string, before Snapshot, beforeLegacy []byte) {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	migrated, err := s.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(before, migrated) {
		t.Fatalf("v4 domain changed: %v", err)
	}
	if afterLegacy := legacyTaskQueueDump(t, s.db); string(beforeLegacy) != string(afterLegacy) {
		t.Fatalf("legacy tasks/queue mutated on upgrade:\nbefore=%s\nafter=%s", beforeLegacy, afterLegacy)
	}
	var version int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version=%d err=%v", version, err)
	}
	var redundant int
	if err := s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT count(*) FROM pragma_table_info('task_results') WHERE name='seq') +
		(SELECT count(*) FROM pragma_table_info('task_reviews') WHERE name='seq') +
		(SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('task_results_task','task_reviews_result'))`).Scan(&redundant); err != nil || redundant != 0 {
		t.Fatalf("redundant result ordering state=%d err=%v", redundant, err)
	}
}

func TestCurrentReviewIndexUpgradesV5(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	p, _ := seed(t, s)
	taskID := uuid.NewV4().String()
	resultID := uuid.NewV4().String()
	reviewID := uuid.NewV4().String()
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO tasks(id,project_id,state,record) VALUES(?,?,'backlog','{}')", taskID, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO task_results(id,task_id,repo,base_sha,head_sha,record) VALUES(?,?,'/repo',?,?,'{}')", resultID, taskID, strings.Repeat("a", 40), strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO current_task_results(task_id,result_id) VALUES(?,?)", taskID, resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "INSERT INTO task_reviews(id,task_id,result_id,repo,revmux_task,run,payload_hash,record) VALUES(?,?,?,'/repo','t','r1','h1','{}')", reviewID, taskID, resultID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP INDEX task_reviews_current_candidate; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=5;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	var version int
	if err := reopened.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version=%d err=%v", version, err)
	}
	rows, err := reopened.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT id FROM task_reviews
		WHERE task_id=? AND result_id=? AND rowid>? ORDER BY rowid LIMIT ?`, taskID, resultID, 0, 21)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plans []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	if err := rows.Err(); err != nil || len(plans) != 1 || !strings.Contains(plans[0], "USING INDEX task_reviews_current_candidate") {
		t.Fatalf("expected ordered candidate index search, got %v: %v", plans, err)
	}
	var gotReviewID string
	if err := reopened.db.QueryRowContext(t.Context(), "SELECT id FROM task_reviews WHERE task_id=? AND result_id=?", taskID, resultID).Scan(&gotReviewID); err != nil || gotReviewID != reviewID {
		t.Fatalf("expected preserved legacy task_reviews row %s, got %s err=%v", reviewID, gotReviewID, err)
	}
}

func TestFailedMigrationRollsBackDDL(t *testing.T) {
	restoreTemplate := DisableFreshTemplateForTest()
	defer restoreTemplate()
	path := filepath.Join(t.TempDir(), "migration.sqlite")
	original := schema
	schema = original + "\nTHIS IS AN INJECTED MIGRATION ERROR;"
	// No parallel tests: schema is embedded immutable production input. Restore it
	// immediately after Open, including on any unexpected result.
	s, err := Open(t.Context(), path)
	schema = original
	if err == nil {
		_ = s.Close()
		t.Fatal("invalid migration succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var count, version, application int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "PRAGMA application_id").Scan(&application); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if count != 0 || version != 0 || application != 0 {
		t.Fatalf("partial migration: tables=%d version=%d app=%d", count, version, application)
	}
	recovered, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if err := recovered.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestEpicChannelMigrationFromV25 verifies upgrading a v25 database preserves
// existing requests and installs historical epic channel tables through v35.
func TestEpicChannelMigrationFromV25(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v25.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "proj-v25")
	existing := mustCreateWorkRequest(t, s, p.ID, "Legacy request")
	if _, err := s.db.ExecContext(t.Context(), `DROP TABLE epic_channel_reads; DROP TABLE epic_channel_messages; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=25;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade from v25 failed: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d want %d err=%v", ver, schemaVersion, err)
	}
	shown, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: existing.ID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	gotReq, ok := shown.(domain.Request)
	if !ok || gotReq.ID != existing.ID {
		t.Fatalf("unexpected legacy request after upgrade: %+v", shown)
	}
}

func downgradeV28ToV27(t *testing.T, s *Store) {
	t.Helper()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS legacy_request_epic_keys",
		"DROP TABLE IF EXISTS epic_research_attempts",
		"DROP TABLE IF EXISTS background_operations",
		"DROP TABLE epic_goal_requests",
		"DROP TABLE epic_goal_decisions",
		"DROP TABLE epic_goal_versions",
		"DROP TABLE epic_goals",
		"ALTER TABLE acp_assignments DROP COLUMN approved_goal_id",
		"ALTER TABLE acp_assignments DROP COLUMN approved_goal_version",
		"ALTER TABLE acp_turns DROP COLUMN approved_goal_id",
		"ALTER TABLE acp_turns DROP COLUMN approved_goal_version",
		"ALTER TABLE request_cards DROP COLUMN submitted_goal_id",
		"ALTER TABLE request_cards DROP COLUMN submitted_goal_version",
		"ALTER TABLE request_reviews DROP COLUMN approved_goal_id",
		"ALTER TABLE request_reviews DROP COLUMN approved_goal_version",
		"PRAGMA user_version=27",
	} {
		if _, err := s.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("downgrade to v27 (%s): %v", stmt, err)
		}
	}
}

func TestEpicGoalsV27UpgradePreservesRequestsAndRollsBackFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v27.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	reqID := createStoreRequest(t, s, p.ID, "Existing v27 request")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddMigrationCard(t, s, reqID, "Existing card")
	downgradeV28ToV27(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Inject DDL failure into v28 migration and verify atomic rollback.
	original := epicGoalsSchema
	epicGoalsSchema = original + "\nTHIS IS AN INJECTED V28 MIGRATION ERROR;"
	bad, err := Open(t.Context(), path)
	epicGoalsSchema = original
	if err == nil {
		_ = bad.Close()
		t.Fatal("bad v28 migration succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version, epicTables, reqCount int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('epic_goals','epic_goal_versions','epic_goal_decisions','epic_goal_requests')").Scan(&epicTables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM work_requests WHERE id=?", reqID).Scan(&reqCount); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if version != 27 || epicTables != 0 || reqCount != 1 {
		t.Fatalf("partial v28 migration committed: version=%d epicTables=%d reqCount=%d", version, epicTables, reqCount)
	}

	// Clean upgrade preserves existing request/card and ordinary v3 behavior.
	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected schema v%d, got %d err=%v", schemaVersion, version, err)
	}
	if _, err := upgraded.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: card.ID, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), RequestInput{
		State: "development", ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("existing v27 request must keep working after upgrade: %v", err)
	}
}

func downgradeV30ToV29(t *testing.T, s *Store) {
	t.Helper()
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS legacy_request_epic_keys",
		"DROP TABLE epic_research_attempts",
		"DROP TABLE background_operations",
		"PRAGMA user_version=29",
	} {
		if _, err := s.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("downgrade to v29 (%s): %v", stmt, err)
		}
	}
}

type v29SeedData struct {
	project      domain.Project
	reqID        string
	legacyGoalID string
	managedID    string
}

func seedV29GoalsDatabase(t *testing.T, path string) v29SeedData {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	reqID := createStoreRequest(t, s, p.ID, "Existing v29 request")
	now := "2026-12-20T00:00:00Z"
	legacyGoalID := uuid.NewV4().String()
	managedID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	mustExecStore(t, s, `INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)`,
		legacyGoalID, p.ID, "legacy-v29", now, `{"id":"`+legacyGoalID+`","project_id":"`+p.ID+`","epic_key":"legacy-v29","created_at":"`+now+`"}`)
	mustExecStore(t, s, `INSERT INTO epic_goal_versions(goal_id,version,created_by,created_at,record) VALUES(?,1,'owner',?,?)`,
		legacyGoalID, now, `{"goal_id":"`+legacyGoalID+`","version":1,"goal":"Unlinked v29 proposal"}`)
	mustExecStore(t, s, `INSERT INTO epic_goal_decisions(id,goal_id,goal_version,decision,actor,created_at,record) VALUES(?,?,1,'changes_requested','owner',?,?)`,
		decID, legacyGoalID, now, `{"id":"`+decID+`","goal_id":"`+legacyGoalID+`","project_id":"`+p.ID+`","goal_version":1,"decision":"changes_requested","actor":"owner","created_at":"`+now+`"}`)
	mustExecStore(t, s, `INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)`,
		managedID, p.ID, "upgrade-v30", now, `{"id":"`+managedID+`","project_id":"`+p.ID+`","epic_key":"upgrade-v30","brief":"Upgrade-safe brief","created_at":"`+now+`"}`)
	downgradeV30ToV29(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return v29SeedData{
		project:      p,
		reqID:        reqID,
		legacyGoalID: legacyGoalID,
		managedID:    managedID,
	}
}

func assertV30RollbackState(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version, newTables, goalsCount, decCount int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('background_operations','epic_research_attempts')").Scan(&newTables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM epic_goals").Scan(&goalsCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM epic_goal_decisions").Scan(&decCount); err != nil {
		t.Fatal(err)
	}
	if version != 29 || newTables != 0 || goalsCount != 2 || decCount != 1 {
		t.Fatalf("partial v30 migration committed: version=%d newTables=%d goals=%d decisions=%d", version, newTables, goalsCount, decCount)
	}
}

// TestEpicResearchV29UpgradePreservesManualGoalsAndRollsBackFailure verifies
// that a broken v30 DDL rolls back atomically without harming v29 unlinked
// goals, decisions, or requests, and that a clean v29 -> v35 upgrade preserves them.
func TestEpicResearchV29UpgradePreservesManualGoalsAndRollsBackFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v29.sqlite")
	seeded := seedV29GoalsDatabase(t, path)

	original := epicResearchSchema
	epicResearchSchema = original + "\nTHIS IS AN INJECTED V30 MIGRATION ERROR;"
	bad, err := Open(t.Context(), path)
	epicResearchSchema = original
	if err == nil {
		_ = bad.Close()
		t.Fatal("bad v30 migration succeeded")
	}
	assertV30RollbackState(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected schema v%d, got %d err=%v", schemaVersion, version, err)
	}
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_goals WHERE id=?", seeded.legacyGoalID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_goals WHERE id=?", seeded.managedID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_goal_decisions WHERE goal_id=?", seeded.legacyGoalID, 1)
	if _, err := upgraded.ReadRequest(t.Context(), RequestTarget{RequestID: seeded.reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{}); err != nil {
		t.Fatalf("v29 request unreadable after upgrade: %v", err)
	}
}

func TestReservedV34FreshUpgradeAndExistingDataPreserved(t *testing.T) {
	t.Run("fresh-database", testFreshDatabaseReachesV35)
	t.Run("v33-upgrade-preserves-bindings", testV33UpgradeReachesV35)
	t.Run("v33-corrupt-schema-rolls-back-user-version", testV33CorruptSchemaRollsBackUserVersion)
	t.Run("existing-v34-preserves-foreign-table-and-domain-data", testExistingV34PreservesData)
}

func testFreshDatabaseReachesV35(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected user_version=%d, got %d err=%v", schemaVersion, version, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen fresh v35 database: %v", err)
	}
	defer func() { _ = reopened.Close() }()
}

func testV33UpgradeReachesV35(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v33.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	binding := domain.ProjectACPBinding{
		ProjectID:             p.ID,
		CanonicalRoot:         p.RootPath,
		RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: strings.Repeat("a", 64)},
		Developer:             domain.ProfileRef{Name: "dev", Version: strings.Repeat("b", 64)},
		MaxConcurrentRequests: 2,
	}
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: "h-v33"}, binding); err != nil {
		t.Fatal(err)
	}
	beforeSnap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipts := receiptDump(t, s)
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE legacy_request_epic_keys; PRAGMA user_version=33;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade v33->v35: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected user_version=%d after v33 upgrade, got %d err=%v", schemaVersion, version, err)
	}
	afterSnap, err := upgraded.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("v33->v35 changed snapshot: err=%v", err)
	}
	if string(beforeReceipts) != string(receiptDump(t, upgraded)) {
		t.Fatal("v33->v35 altered mutation receipts")
	}
	gotBinding, found, err := upgraded.ProjectACPBinding(t.Context(), p.ID)
	if err != nil || !found || gotBinding.Coordinator.Name != "coord" || gotBinding.MaxConcurrentRequests != 2 {
		t.Fatalf("v33->v35 lost project binding: found=%v binding=%+v err=%v", found, gotBinding, err)
	}
}

func testV33CorruptSchemaRollsBackUserVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v33-corrupt.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	// Dropping task_reviews fails the schema verification that runs AFTER
	// migrateReservedV34 and migrateLegacyEpicRemoval inside commitAfterSchemaCheck,
	// proving PRAGMA user_version rolls back with the common migration transaction.
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE task_reviews; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=33;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), path); err == nil {
		_ = bad.Close()
		t.Fatal("corrupt v33 database unexpectedly opened")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 33 {
		t.Fatalf("expected rolled-back user_version=33, got %d err=%v", version, err)
	}
}

func testExistingV34PreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing-v34.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	reqID := createStoreRequest(t, s, p.ID, "Existing v34 request")
	if _, err := s.db.ExecContext(t.Context(), `
		CREATE TABLE legacy_marker (id TEXT PRIMARY KEY, marker TEXT NOT NULL);
		INSERT INTO legacy_marker(id, marker) VALUES('m1', 'keep-v34');
		DROP TABLE legacy_request_epic_keys;
		PRAGMA user_version=34;
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade existing v34 database: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	var version int
	if err := reopened.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected user_version=%d, got %d err=%v", schemaVersion, version, err)
	}
	var marker string
	if err := reopened.db.QueryRowContext(t.Context(), "SELECT marker FROM legacy_marker WHERE id='m1'").Scan(&marker); err != nil || marker != "keep-v34" {
		t.Fatalf("extra v34 table altered or dropped: marker=%q err=%v", marker, err)
	}
	if _, err := reopened.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{}); err != nil {
		t.Fatalf("existing v34 request unreadable: %v", err)
	}
	if nextReq := createStoreRequest(t, reopened, p.ID, "New request on v35"); nextReq == "" {
		t.Fatal("failed to create new request on upgraded v35 database")
	}
	assertV35CorruptAndFutureRejected(t)
}

func assertV35CorruptAndFutureRejected(t *testing.T) {
	t.Helper()
	corruptPath := filepath.Join(t.TempDir(), "corrupt-v35.sqlite")
	cs, err := Open(t.Context(), corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.db.ExecContext(t.Context(), "DROP TABLE project_acp_bindings; PRAGMA user_version=35;"); err != nil {
		t.Fatal(err)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), corruptPath); err == nil {
		_ = bad.Close()
		t.Fatal("corrupt v35 database missing project_acp_bindings opened")
	}

	futureVersion := schemaVersion + 1
	futurePath := filepath.Join(t.TempDir(), fmt.Sprintf("future-v%d.sqlite", futureVersion))
	fs, err := Open(t.Context(), futurePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.db.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version=%d;", futureVersion)); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), futurePath); err == nil || !strings.Contains(err.Error(), "unsupported database schema version") {
		if bad != nil {
			_ = bad.Close()
		}
		t.Fatalf("expected unsupported schema version error for v%d, got %v", futureVersion, err)
	}
}

type v34Fixture struct {
	path      string
	projectID string
	reqID     string
	rootPath  string
}

func createV34Fixture(t *testing.T, name string) v34Fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, name)
	req := mustCreateWorkRequest(t, s, p.ID, "Legacy fixture request")
	mustExecStore(t, s, `DROP TABLE legacy_request_epic_keys; PRAGMA user_version=34;`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return v34Fixture{path: path, projectID: p.ID, reqID: req.ID, rootPath: p.RootPath}
}

func execSQLOnPath(t *testing.T, path, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), stmt, args...); err != nil {
		t.Fatalf("exec %q: %v", stmt, err)
	}
}

func seedLegacyEpicGoalRow(t *testing.T, path, projectID string) string {
	t.Helper()
	goalID := uuid.NewV4().String()
	now := "2026-12-20T00:00:00Z"
	execSQLOnPath(t, path, `INSERT INTO epic_goals(id,project_id,epic_key,created_at,record) VALUES(?,?,?,?,?)`,
		goalID, projectID, "epic-legacy", now, `{"id":"`+goalID+`","project_id":"`+projectID+`","epic_key":"epic-legacy","created_at":"`+now+`"}`)
	execSQLOnPath(t, path, `INSERT INTO epic_goal_versions(goal_id,version,created_by,created_at,record) VALUES(?,1,'owner',?,?)`,
		goalID, now, `{"goal_id":"`+goalID+`","version":1,"goal":"Legacy goal"}`)
	return goalID
}

func assertV34UnmodifiedAfterFailedOpen(t *testing.T, path string, wantArchiveCount, wantReceiptCount int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var version, archiveExists, receipts int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('legacy_request_epic_keys','legacy_request_epic_keys_project_key')").Scan(&archiveExists); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM mutation_receipts").Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if version != 34 || archiveExists != wantArchiveCount || receipts != wantReceiptCount {
		t.Fatalf("failed v34->v35 open mutated database: version=%d archiveExists=%d receipts=%d (want 34, %d, %d)",
			version, archiveExists, receipts, wantArchiveCount, wantReceiptCount)
	}
}

func countArchiveObjects(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('legacy_request_epic_keys','legacy_request_epic_keys_project_key')").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func countTableRows(t *testing.T, path, table string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const acpTurnsEmptyViewCols = `'' AS claim_id,'' AS project_id,'' AS request_id,'' AS participant,'' AS role,NULL AS card_id,` +
	`'closed' AS status,'running' AS phase,'' AS claimed_at,NULL AS prompt_started_at,NULL AS ended_at,NULL AS reconciled_at,` +
	`NULL AS duration_ms,NULL AS setup_ms,NULL AS prompt_ms,NULL AS outcome,NULL AS failure_kind,NULL AS stop_reason,` +
	`0 AS handed_off,0 AS blocked,NULL AS unblocked_at,NULL AS session_reused,NULL AS adapter,NULL AS adapter_version,` +
	`NULL AS profile_key,NULL AS configured_model,NULL AS configured_level_id,NULL AS configured_level_value,` +
	`NULL AS usage_model_calls,NULL AS usage_input_tokens,NULL AS usage_output_tokens,NULL AS usage_cached_read_tokens,` +
	`NULL AS usage_cached_write_tokens,NULL AS usage_thought_tokens,NULL AS usage_total_tokens,` +
	`NULL AS usage_cost_amount,NULL AS usage_cost_currency,NULL AS recovery_mode,NULL AS approved_goal_id,NULL AS approved_goal_version,` +
	`NULL AS activity_kind,NULL AS activity_status,NULL AS activity_observed_at`

const epicResearchAttemptsEmptyViewCols = `'' AS operation_id,'' AS goal_id,'' AS project_id,0 AS expected_version,'' AS decision_id,` +
	`'' AS repo_common_dir,'' AS base_sha,NULL AS produced_version,0 AS active,'' AS research_mode,'' AS profile_fingerprint`

func insertLegacyACPTurnWithGoalBinding(t *testing.T, path, projectID, reqID, now string) {
	t.Helper()
	execSQLOnPath(t, path, `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,status,phase,claimed_at,ended_at,outcome,approved_goal_id,approved_goal_version
) VALUES(?,?,?,'coordinator','coordinator','closed','running',?,?,'completed',?,1)`,
		uuid.NewV4().String(), projectID, reqID, now, now, uuid.NewV4().String())
}

func insertLegacyEpicResearchAttemptRow(t *testing.T, path, projectID, rootPath, now string, active int) {
	t.Helper()
	goalID := seedLegacyEpicGoalRow(t, path, projectID)
	opID := uuid.NewV4().String()
	state := "succeeded"
	if active == 1 {
		state = "queued"
	}
	execSQLOnPath(t, path, `INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at)
 VALUES(?,'epic_research',?,?,?,'','',0,?,?)`, opID, projectID, rootPath, state, now, now)
	execSQLOnPath(t, path, `INSERT INTO epic_research_attempts(operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,produced_version,active,research_mode,profile_fingerprint)
 VALUES(?,?,?,0,'',?,?,NULL,?,'','')`, opID, goalID, projectID, filepath.Join(rootPath, ".git"), strings.Repeat("a", 40), active)
}

func replaceTableWithEmptyView(t *testing.T, path, table, selectCols string) {
	t.Helper()
	execSQLOnPath(t, path, "PRAGMA foreign_keys=OFF; DROP TABLE "+table+"; CREATE VIEW "+table+" AS SELECT "+selectCols+" WHERE 0;")
}

const (
	requestPlanVersionsMissingRecordDDL = `CREATE TABLE request_plan_versions (request_id TEXT NOT NULL, version INTEGER NOT NULL, author TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY (request_id, version))`
	workRequestsMissingRecordDDL        = `CREATE TABLE work_requests (id TEXT PRIMARY KEY NOT NULL, project_id TEXT NOT NULL, started_at TEXT, review_required INTEGER NOT NULL DEFAULT 0)`
	requestCardsMissingRecordDDL        = `CREATE TABLE request_cards (id TEXT PRIMARY KEY NOT NULL, request_id TEXT NOT NULL, created_at TEXT, submitted_goal_id TEXT, submitted_goal_version INTEGER)`
	requestReviewsMissingCardsJSONDDL   = `CREATE TABLE request_reviews (id TEXT PRIMARY KEY NOT NULL, request_id TEXT NOT NULL, round INTEGER NOT NULL, cycle INTEGER NOT NULL, revmux_task TEXT NOT NULL, revmux_run TEXT NOT NULL, profile TEXT NOT NULL, state TEXT NOT NULL, base_revision TEXT NOT NULL, head_revision TEXT NOT NULL, verification TEXT NOT NULL, retry_of TEXT NOT NULL DEFAULT '', claim TEXT NOT NULL DEFAULT '', record TEXT NOT NULL, approved_goal_id TEXT, approved_goal_version INTEGER)`
	legacyArchiveMissingEpicKeyDDL      = `CREATE TABLE legacy_request_epic_keys (request_id TEXT PRIMARY KEY, project_id TEXT NOT NULL)`
)

func replaceTableDefinition(t *testing.T, path, table, createStmt string) {
	t.Helper()
	execSQLOnPath(t, path, "PRAGMA foreign_keys=OFF; DROP TABLE "+table+"; "+createStmt+";")
}

// Observable failure: upgrading a v34 database with legacy epic goal links,
// epic research rows, epic_work requests, completed linked results, dangling
// bindings on turns/cards/reviews/plans, pre-existing archive objects, or
// damaged/view-substituted epic schema could silently release previously gated
// work into the live queue, allow stale linked results into delivery, or lose
// legacy channel memberships.
func TestV34ToV35RejectsIncompatibleLegacyEpicDataFailClosed(t *testing.T) {
	now := "2026-12-20T00:00:00Z"
	sampleEpicWork := `{"goal_id":"` + uuid.NewV4().String() + `","version":1,"goal":"Legacy","boundaries":["local"],"criteria":[{"id":"c1","description":"d","required":true}],"item":{"key":"item-1","title":"Item 1"}}`
	sampleSHA := strings.Repeat("a", 40)

	cases := []struct {
		name   string
		mutate func(t *testing.T, f v34Fixture)
	}{
		{
			name: "early_link_without_epic_work",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				execSQLOnPath(t, f.path, `INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)`,
					f.reqID, goalID, f.projectID, now)
			},
		},
		{
			name: "paused_linked_work",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.state','in_progress','$.epic_work',json(?)) WHERE id=?`,
					sampleEpicWork, f.reqID)
				execSQLOnPath(t, f.path, `INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)`,
					f.reqID, goalID, f.projectID, now)
			},
		},
		{
			name: "completed_linked_result",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				resultJSON := `{"epic_goal_version":1,"cards":[],"revision":"` + sampleSHA + `","verification":"ok","summary":"done","author":"coordinator","created_at":"` + now + `"}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.state','done','$.epic_work',json(?),'$.result',json(?)) WHERE id=?`,
					sampleEpicWork, resultJSON, f.reqID)
				execSQLOnPath(t, f.path, `INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)`,
					f.reqID, goalID, f.projectID, now)
			},
		},
		{
			name: "lone_epic_work_without_link",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.epic_work',json(?)) WHERE id=?`,
					sampleEpicWork, f.reqID)
			},
		},
		{
			name: "lone_result_epic_goal_version",
			mutate: func(t *testing.T, f v34Fixture) {
				resultJSON := `{"epic_goal_version":1,"cards":[],"revision":"` + sampleSHA + `","verification":"ok","summary":"done","author":"coordinator","created_at":"` + now + `"}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.state','done','$.result',json(?)) WHERE id=?`,
					resultJSON, f.reqID)
			},
		},
		{
			name: "dangling_assignment_goal_binding",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `UPDATE acp_assignments SET approved_goal_id=?, approved_goal_version=1 WHERE request_id=?`,
					uuid.NewV4().String(), f.reqID)
			},
		},
		{
			name: "dangling_acp_turn_goal_binding",
			mutate: func(t *testing.T, f v34Fixture) {
				insertLegacyACPTurnWithGoalBinding(t, f.path, f.projectID, f.reqID, now)
			},
		},
		{
			name: "dangling_request_card_goal_binding",
			mutate: func(t *testing.T, f v34Fixture) {
				cardID := uuid.NewV4().String()
				execSQLOnPath(t, f.path, `INSERT INTO request_cards(id,request_id,record,created_at,submitted_goal_id,submitted_goal_version)
 VALUES(?,?,'{}',?,?,1)`, cardID, f.reqID, now, uuid.NewV4().String())
			},
		},
		{
			name: "dangling_request_review_goal_binding",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record,approved_goal_id,approved_goal_version
) VALUES(?,?,1,1,'t1','r1','hybrid','passed',?,?,?,'ok','{}',?,1)`,
					uuid.NewV4().String(), f.reqID, sampleSHA, sampleSHA, `[]`, uuid.NewV4().String())
			},
		},
		{
			name: "request_plan_version_with_epic_goal_version",
			mutate: func(t *testing.T, f v34Fixture) {
				planRec := `{"epic_goal_version":1,"request_id":"` + f.reqID + `","version":1,"text":"Plan","cards":[],"author":"coordinator","created_at":"` + now + `"}`
				execSQLOnPath(t, f.path, `INSERT INTO request_plan_versions(request_id,version,author,created_at,record) VALUES(?,1,'coordinator',?,?)`,
					f.reqID, now, planRec)
			},
		},
		{
			name: "corrupted_non_object_request_plan_version_record",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO request_plan_versions(request_id,version,author,created_at,record) VALUES(?,1,'coordinator',?,'[]')`,
					f.reqID, now)
			},
		},
		{
			name: "legacy_goal_version_requests_snapshot_after_link_loss",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				links := `[{"goal_id":"` + goalID + `","project_id":"` + f.projectID + `","request_id":"` + f.reqID + `","delivery_item_key":"item-1","linked_at":"` + now + `"}]`
				execSQLOnPath(t, f.path, `UPDATE epic_goal_versions SET record=json_set(record,'$.requests',json(?)) WHERE goal_id=? AND version=1`,
					links, goalID)
			},
		},
		{
			name: "legacy_goal_decision_requests_snapshot_after_link_loss",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				decID := uuid.NewV4().String()
				decRec := `{"id":"` + decID + `","goal_id":"` + goalID + `","project_id":"` + f.projectID + `","goal_version":1,"decision":"approved","actor":"owner","created_at":"` + now + `","requests":[{"goal_id":"` + goalID + `","project_id":"` + f.projectID + `","request_id":"` + f.reqID + `","delivery_item_key":"item-1","linked_at":"` + now + `"}]}`
				execSQLOnPath(t, f.path, `INSERT INTO epic_goal_decisions(id,goal_id,goal_version,decision,actor,created_at,record) VALUES(?,?,1,'approved','owner',?,?)`,
					decID, goalID, now, decRec)
			},
		},
		{
			name: "corrupted_non_object_epic_goal_version_record",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				execSQLOnPath(t, f.path, `UPDATE epic_goal_versions SET record='[]' WHERE goal_id=? AND version=1`, goalID)
			},
		},
		{
			name: "legacy_completed_epic_research_attempt_row",
			mutate: func(t *testing.T, f v34Fixture) {
				insertLegacyEpicResearchAttemptRow(t, f.path, f.projectID, f.rootPath, now, 0)
			},
		},
		{
			name: "legacy_background_operation_epic_research_only",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at)
 VALUES(?,'epic_research',?,?,'failed','','old',0,?,?)`, uuid.NewV4().String(), f.projectID, f.rootPath, now, now)
			},
		},
		{
			name: "preexisting_legacy_archive_table",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.epic_key','epic-real') WHERE id=?`, f.reqID)
				execSQLOnPath(t, f.path, `CREATE TABLE legacy_request_epic_keys(request_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, epic_key TEXT NOT NULL);
INSERT INTO legacy_request_epic_keys(request_id,project_id,epic_key) VALUES(?,?,'epic-stale');`, f.reqID, f.projectID)
			},
		},
		{
			name: "preexisting_legacy_archive_view",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `CREATE VIEW legacy_request_epic_keys AS SELECT '' AS request_id,'' AS project_id,'' AS epic_key WHERE 0`)
			},
		},
		{
			name: "preexisting_legacy_archive_index",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `CREATE INDEX legacy_request_epic_keys_project_key ON work_requests(project_id)`)
			},
		},
		{
			name: "corrupted_schema_dropped_epic_goal_requests",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `DROP TABLE epic_goal_requests`)
			},
		},
		{
			name: "corrupted_schema_dropped_epic_channel_messages",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `DROP TABLE epic_channel_messages`)
			},
		},
		{
			name: "corrupted_schema_dropped_epic_research_attempts",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `DROP TABLE epic_research_attempts`)
			},
		},
		{
			name: "corrupted_schema_dropped_request_plan_versions",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE request_plan_versions;`)
			},
		},
		{
			name: "corrupted_schema_dropped_work_requests",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE work_requests;`)
			},
		},
		{
			name: "corrupted_schema_dropped_acp_turns",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE acp_turns;`)
			},
		},
		{
			name: "corrupted_schema_dropped_request_cards",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE request_cards;`)
			},
		},
		{
			name: "corrupted_schema_dropped_request_reviews",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE request_reviews;`)
			},
		},
		{
			name: "corrupted_schema_dropped_acp_assignments",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF; DROP TABLE acp_assignments;`)
			},
		},
		{
			name: "corrupted_schema_missing_request_plan_versions_record",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableDefinition(t, f.path, "request_plan_versions", requestPlanVersionsMissingRecordDDL)
			},
		},
		{
			name: "corrupted_schema_missing_work_requests_record",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableDefinition(t, f.path, "work_requests", workRequestsMissingRecordDDL)
			},
		},
		{
			name: "corrupted_schema_missing_request_cards_record",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableDefinition(t, f.path, "request_cards", requestCardsMissingRecordDDL)
			},
		},
		{
			name: "corrupted_schema_missing_request_reviews_cards_json",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableDefinition(t, f.path, "request_reviews", requestReviewsMissingCardsJSONDDL)
			},
		},
		{
			name: "corrupted_schema_view_for_epic_goal_requests",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableWithEmptyView(t, f.path, "epic_goal_requests", `'' AS request_id,'' AS goal_id,'' AS project_id,'' AS delivery_item_key,'' AS linked_at`)
			},
		},
		{
			name: "corrupted_schema_view_for_acp_turns",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableWithEmptyView(t, f.path, "acp_turns", acpTurnsEmptyViewCols)
			},
		},
		{
			name: "corrupted_schema_view_for_request_plan_versions",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableWithEmptyView(t, f.path, "request_plan_versions", `'' AS request_id,1 AS version,'coordinator' AS author,'' AS created_at,'{}' AS record`)
			},
		},
		{
			name: "corrupted_schema_view_for_epic_goal_versions",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableWithEmptyView(t, f.path, "epic_goal_versions", `'' AS goal_id,1 AS version,'owner' AS created_by,'' AS created_at,'{}' AS record`)
			},
		},
		{
			name: "corrupted_schema_view_for_epic_research_attempts",
			mutate: func(t *testing.T, f v34Fixture) {
				replaceTableWithEmptyView(t, f.path, "epic_research_attempts", epicResearchAttemptsEmptyViewCols)
			},
		},
		{
			name: "corrupted_non_json_work_request_record",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `PRAGMA foreign_keys=OFF;
CREATE TABLE work_requests_corrupt(id TEXT PRIMARY KEY, project_id TEXT NOT NULL, record TEXT NOT NULL, started_at TEXT, review_required INTEGER NOT NULL DEFAULT 0);
INSERT INTO work_requests_corrupt(id,project_id,record,started_at,review_required) SELECT id,project_id,'{corrupt',started_at,review_required FROM work_requests;
DROP TABLE work_requests;
ALTER TABLE work_requests_corrupt RENAME TO work_requests;`)
			},
		},
		{
			name: "corrupted_non_text_epic_key",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=json_set(record,'$.epic_key',12345) WHERE id=?`, f.reqID)
			},
		},
		{
			name: "corrupted_array_request_card_record",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,'[]',?)`,
					uuid.NewV4().String(), f.reqID, now)
			},
		},
		{
			name: "corrupted_non_object_request_review_record",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record
) VALUES(?,?,1,1,'t1','r1','hybrid','passed',?,?,?,'ok','[]')`,
					uuid.NewV4().String(), f.reqID, sampleSHA, sampleSHA, `[]`)
			},
		},
		{
			name: "corrupted_non_array_request_review_cards_json",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record
) VALUES(?,?,1,1,'t1','r1','hybrid','passed',?,?,?,'ok','{}')`,
					uuid.NewV4().String(), f.reqID, sampleSHA, sampleSHA, `{}`)
			},
		},
		{
			name: "corrupted_non_object_epic_channel_message_record",
			mutate: func(t *testing.T, f v34Fixture) {
				execSQLOnPath(t, f.path, `INSERT INTO epic_channel_messages(
 project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record
) VALUES(?,'epic-1',1,?,?,'coordinator','coordinator',?,'[]')`,
					f.projectID, uuid.NewV4().String(), f.reqID, now)
			},
		},
		{
			name: "duplicate_json_key_epic_goal_version_requests",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				dupRec := `{"goal_id":"` + goalID + `","version":1,"requests":[],"requests":[{"request_id":"` + f.reqID + `"}]}`
				execSQLOnPath(t, f.path, `UPDATE epic_goal_versions SET record=? WHERE goal_id=? AND version=1`, dupRec, goalID)
			},
		},
		{
			name: "duplicate_json_key_work_request_result",
			mutate: func(t *testing.T, f v34Fixture) {
				dupRec := `{"id":"` + f.reqID + `","project_id":"` + f.projectID + `","goal":"dup","state":"done","result":null,"result":{"epic_goal_version":1}}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=? WHERE id=?`, dupRec, f.reqID)
			},
		},
		{
			name: "duplicate_json_key_work_request_epic_work",
			mutate: func(t *testing.T, f v34Fixture) {
				dupRec := `{"id":"` + f.reqID + `","project_id":"` + f.projectID + `","goal":"dup","state":"todo","epic_work":null,"epic_work":` + sampleEpicWork + `}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=? WHERE id=?`, dupRec, f.reqID)
			},
		},
		{
			name: "duplicate_json_key_work_request_epic_key",
			mutate: func(t *testing.T, f v34Fixture) {
				dupRec := `{"id":"` + f.reqID + `","project_id":"` + f.projectID + `","goal":"dup","state":"todo","epic_key":"safe","epic_key":123}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=? WHERE id=?`, dupRec, f.reqID)
			},
		},
		{
			name: "duplicate_json_key_request_plan_version_epic_goal_version",
			mutate: func(t *testing.T, f v34Fixture) {
				dupRec := `{"request_id":"` + f.reqID + `","version":1,"text":"Plan","cards":[],"author":"coordinator","created_at":"` + now + `","epic_goal_version":null,"epic_goal_version":1}`
				execSQLOnPath(t, f.path, `INSERT INTO request_plan_versions(request_id,version,author,created_at,record) VALUES(?,1,'coordinator',?,?)`,
					f.reqID, now, dupRec)
			},
		},
		{
			name: "duplicate_json_key_nested_work_request_result",
			mutate: func(t *testing.T, f v34Fixture) {
				dupRec := `{"id":"` + f.reqID + `","project_id":"` + f.projectID + `","goal":"dup","state":"done","result":{"revision":"` + sampleSHA + `","revision":"` + sampleSHA + `"}}`
				execSQLOnPath(t, f.path, `UPDATE work_requests SET record=? WHERE id=?`, dupRec, f.reqID)
			},
		},
		{
			name: "duplicate_json_key_epic_goal_decision_requests",
			mutate: func(t *testing.T, f v34Fixture) {
				goalID := seedLegacyEpicGoalRow(t, f.path, f.projectID)
				decID := uuid.NewV4().String()
				dupRec := `{"id":"` + decID + `","goal_id":"` + goalID + `","goal_version":1,"decision":"approved","actor":"owner","created_at":"` + now + `","requests":[],"requests":[{"request_id":"` + f.reqID + `"}]}`
				execSQLOnPath(t, f.path, `INSERT INTO epic_goal_decisions(id,goal_id,goal_version,decision,actor,created_at,record) VALUES(?,?,1,'approved','owner',?,?)`,
					decID, goalID, now, dupRec)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := createV34Fixture(t, tc.name)
			tc.mutate(t, f)
			archiveBefore := countArchiveObjects(t, f.path)
			receiptsBefore := countTableRows(t, f.path, "mutation_receipts")

			s, err := Open(t.Context(), f.path)
			if err == nil {
				_ = s.Close()
				t.Fatalf("%s: expected fail-closed error, but Open succeeded", tc.name)
			}
			if !errors.Is(err, ErrIncompatibleLegacyEpicData) {
				t.Fatalf("%s: expected ErrIncompatibleLegacyEpicData, got %v", tc.name, err)
			}
			assertV34UnmodifiedAfterFailedOpen(t, f.path, archiveBefore, receiptsBefore)
		})
	}
}

// Observable failure: a v35 database tampered with after upgrade could bypass
// the compatibility gate if the check only ran when version < 35 or omitted
// acp_turns / request_plan_versions / epic_research_attempts / historical views.
func TestV35ReopenRejectsTamperedLegacyEpicData(t *testing.T) {
	now := "2026-12-20T00:00:00Z"
	cases := []struct {
		name   string
		tamper func(t *testing.T, path, projectID, rootPath, reqID string)
	}{
		{
			name: "epic_goal_requests_row",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				goalID := seedLegacyEpicGoalRow(t, path, projectID)
				execSQLOnPath(t, path, `INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)`,
					reqID, goalID, projectID, now)
			},
		},
		{
			name: "epic_research_attempts_row",
			tamper: func(t *testing.T, path, projectID, rootPath, _ string) {
				insertLegacyEpicResearchAttemptRow(t, path, projectID, rootPath, now, 0)
			},
		},
		{
			name: "background_operation_epic_research_row",
			tamper: func(t *testing.T, path, projectID, rootPath, _ string) {
				execSQLOnPath(t, path, `INSERT INTO background_operations(id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at)
 VALUES(?,'epic_research',?,?,'queued','','',0,?,?)`, uuid.NewV4().String(), projectID, rootPath, now, now)
			},
		},
		{
			name: "dangling_acp_turn_goal_binding",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				insertLegacyACPTurnWithGoalBinding(t, path, projectID, reqID, now)
			},
		},
		{
			name: "request_plan_version_with_epic_goal_version",
			tamper: func(t *testing.T, path, _, _, reqID string) {
				planRec := `{"epic_goal_version":1,"request_id":"` + reqID + `","version":1,"text":"Plan","cards":[],"author":"coordinator","created_at":"` + now + `"}`
				execSQLOnPath(t, path, `INSERT INTO request_plan_versions(request_id,version,author,created_at,record) VALUES(?,1,'coordinator',?,?)`,
					reqID, now, planRec)
			},
		},
		{
			name: "view_for_acp_turns",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableWithEmptyView(t, path, "acp_turns", acpTurnsEmptyViewCols)
			},
		},
		{
			name: "view_for_request_plan_versions",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableWithEmptyView(t, path, "request_plan_versions", `'' AS request_id,1 AS version,'coordinator' AS author,'' AS created_at,'{}' AS record`)
			},
		},
		{
			name: "view_for_epic_goal_versions",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableWithEmptyView(t, path, "epic_goal_versions", `'' AS goal_id,1 AS version,'owner' AS created_by,'' AS created_at,'{}' AS record`)
			},
		},
		{
			name: "view_for_epic_research_attempts",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableWithEmptyView(t, path, "epic_research_attempts", epicResearchAttemptsEmptyViewCols)
			},
		},
		{
			name: "dropped_request_plan_versions",
			tamper: func(t *testing.T, path, _, _, _ string) {
				execSQLOnPath(t, path, `PRAGMA foreign_keys=OFF; DROP TABLE request_plan_versions;`)
			},
		},
		{
			name: "dropped_work_requests",
			tamper: func(t *testing.T, path, _, _, _ string) {
				execSQLOnPath(t, path, `PRAGMA foreign_keys=OFF; DROP TABLE work_requests;`)
			},
		},
		{
			name: "dropped_acp_turns",
			tamper: func(t *testing.T, path, _, _, _ string) {
				execSQLOnPath(t, path, `PRAGMA foreign_keys=OFF; DROP TABLE acp_turns;`)
			},
		},
		{
			name: "missing_request_plan_versions_record",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableDefinition(t, path, "request_plan_versions", requestPlanVersionsMissingRecordDDL)
			},
		},
		{
			name: "missing_work_requests_record",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableDefinition(t, path, "work_requests", workRequestsMissingRecordDDL)
			},
		},
		{
			name: "missing_request_cards_record",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableDefinition(t, path, "request_cards", requestCardsMissingRecordDDL)
			},
		},
		{
			name: "missing_request_reviews_cards_json",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableDefinition(t, path, "request_reviews", requestReviewsMissingCardsJSONDDL)
			},
		},
		{
			name: "missing_legacy_request_epic_keys_epic_key",
			tamper: func(t *testing.T, path, _, _, _ string) {
				replaceTableDefinition(t, path, "legacy_request_epic_keys", legacyArchiveMissingEpicKeyDDL)
			},
		},
		{
			name: "array_request_card_record",
			tamper: func(t *testing.T, path, _, _, reqID string) {
				execSQLOnPath(t, path, `INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,'[]',?)`,
					uuid.NewV4().String(), reqID, now)
			},
		},
		{
			name: "non_object_request_review_record",
			tamper: func(t *testing.T, path, _, _, reqID string) {
				sha := strings.Repeat("a", 40)
				execSQLOnPath(t, path, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record
) VALUES(?,?,1,1,'t1','r1','hybrid','passed',?,?,?,'ok','[]')`,
					uuid.NewV4().String(), reqID, sha, sha, `[]`)
			},
		},
		{
			name: "non_array_request_review_cards_json",
			tamper: func(t *testing.T, path, _, _, reqID string) {
				sha := strings.Repeat("a", 40)
				execSQLOnPath(t, path, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record
) VALUES(?,?,1,1,'t1','r1','hybrid','passed',?,?,?,'ok','{}')`,
					uuid.NewV4().String(), reqID, sha, sha, `{}`)
			},
		},
		{
			name: "non_object_epic_channel_message_record",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				execSQLOnPath(t, path, `INSERT INTO epic_channel_messages(
 project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record
) VALUES(?,'epic-1',1,?,?,'coordinator','coordinator',?,'[]')`,
					projectID, uuid.NewV4().String(), reqID, now)
			},
		},
		{
			name: "duplicate_json_key_epic_goal_version_requests",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				goalID := seedLegacyEpicGoalRow(t, path, projectID)
				dupRec := `{"goal_id":"` + goalID + `","version":1,"requests":[],"requests":[{"request_id":"` + reqID + `"}]}`
				execSQLOnPath(t, path, `UPDATE epic_goal_versions SET record=? WHERE goal_id=? AND version=1`, dupRec, goalID)
			},
		},
		{
			name: "duplicate_json_key_work_request_result",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				dupRec := `{"id":"` + reqID + `","project_id":"` + projectID + `","goal":"dup","state":"done","result":null,"result":{"epic_goal_version":1}}`
				execSQLOnPath(t, path, `UPDATE work_requests SET record=? WHERE id=?`, dupRec, reqID)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), tc.name+".sqlite")
			s, err := Open(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			p := mustCreateProject(t, s, "tamper-proj")
			req := mustCreateWorkRequest(t, s, p.ID, "Tamper target")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}

			tc.tamper(t, path, p.ID, p.RootPath, req.ID)

			reopened, err := Open(t.Context(), path)
			if err == nil {
				_ = reopened.Close()
				t.Fatalf("%s: expected tampered v35 DB to fail closed on reopen", tc.name)
			}
			if !errors.Is(err, ErrIncompatibleLegacyEpicData) {
				t.Fatalf("%s: expected ErrIncompatibleLegacyEpicData, got %v", tc.name, err)
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var version int
			if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
				t.Fatalf("%s: expected unchanged user_version=%d, got %d err=%v", tc.name, schemaVersion, version, err)
			}
		})
	}
}

func assertLegacyArchivedKey(t *testing.T, s *Store, requestID, wantProjectID, wantEpicKey string) {
	t.Helper()
	var gotProjectID, gotEpicKey string
	err := s.db.QueryRowContext(t.Context(), "SELECT project_id, epic_key FROM legacy_request_epic_keys WHERE request_id=?", requestID).Scan(&gotProjectID, &gotEpicKey)
	if err != nil {
		t.Fatalf("legacy_request_epic_keys(%s): %v", requestID, err)
	}
	if gotProjectID != wantProjectID || gotEpicKey != wantEpicKey {
		t.Fatalf("legacy_request_epic_keys(%s) = (%q,%q), want (%q,%q)", requestID, gotProjectID, gotEpicKey, wantProjectID, wantEpicKey)
	}
}

func mustExecStore(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func assertFreshV35DB(t *testing.T) {
	t.Helper()
	freshPath := filepath.Join(t.TempDir(), "fresh.sqlite")
	fresh, err := Open(t.Context(), freshPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	var ver, archiveCount int
	if err := fresh.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("fresh DB version=%d want %d err=%v", ver, schemaVersion, err)
	}
	if err := fresh.db.QueryRowContext(t.Context(), "SELECT count(*) FROM legacy_request_epic_keys").Scan(&archiveCount); err != nil || archiveCount != 0 {
		t.Fatalf("fresh DB archive count=%d err=%v", archiveCount, err)
	}
}

func assertStoreRowCount(t *testing.T, s *Store, query string, arg any, want int) {
	t.Helper()
	var got int
	if err := s.db.QueryRowContext(t.Context(), query, arg).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d want %d err=%v", query, got, want, err)
	}
}

func mustAddMigrationCard(t *testing.T, s *Store, reqID, title string) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: title})
	if err != nil {
		t.Fatal(err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func seedEligibleV34DB(t *testing.T, path string) (projectID, reqEpicKeyID, reqPlainID, cardID, reviewID, unlinkedGoalID string, receiptsBefore int) {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "eligible-proj")
	reqEpicKey := mustCreateWorkRequest(t, s, p.ID, "Channel-key request")
	reqPlain := mustCreateWorkRequest(t, s, p.ID, "Plain request")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqEpicKey.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddMigrationCard(t, s, reqEpicKey.ID, "Preserved card")
	reviewID = uuid.NewV4().String()
	now := "2026-12-20T00:00:00Z"
	shaA, shaB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	mustExecStore(t, s, `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record
) VALUES(?,?,1,1,'t1','r1','hybrid','failed',?,?,?,'ok','{}')`, reviewID, reqEpicKey.ID, shaA, shaB, `[]`)
	mustExecStore(t, s, `INSERT INTO request_plan_versions(request_id,version,author,created_at,record)
 VALUES(?,1,'coordinator',?,?)`, reqEpicKey.ID, now, `{"request_id":"`+reqEpicKey.ID+`","version":1,"text":"Clean plan","cards":[],"author":"coordinator","created_at":"`+now+`"}`)
	mustExecStore(t, s, `UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant='coordinator'`, reqEpicKey.ID)
	mustExecStore(t, s, `UPDATE work_requests SET record=json_set(record,'$.epic_key','epic-15') WHERE id=?`, reqEpicKey.ID)
	mustExecStore(t, s, `INSERT INTO epic_channel_messages(project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record)
 VALUES(?,'epic-15',1,?,?,'coordinator','coordinator',?,'{}')`, p.ID, uuid.NewV4().String(), reqEpicKey.ID, now)
	mustExecStore(t, s, `INSERT INTO epic_channel_reads(request_id,participant,project_id,epic_key,last_read_seq,updated_at)
 VALUES(?,'coordinator',?,'epic-15',1,?)`, reqEpicKey.ID, p.ID, now)
	mustExecStore(t, s, `DROP TABLE legacy_request_epic_keys; PRAGMA user_version=34;`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Add an unlinked epic goal proposal and unlinked decision (zero rows in epic_goal_requests).
	unlinkedGoalID = seedLegacyEpicGoalRow(t, path, p.ID)
	decID := uuid.NewV4().String()
	execSQLOnPath(t, path, `INSERT INTO epic_goal_decisions(id,goal_id,goal_version,decision,actor,created_at,record) VALUES(?,?,1,'deferred','owner',?,?)`,
		decID, unlinkedGoalID, now, `{"id":"`+decID+`","goal_id":"`+unlinkedGoalID+`","project_id":"`+p.ID+`","goal_version":1,"decision":"deferred","actor":"owner","created_at":"`+now+`"}`)
	return p.ID, reqEpicKey.ID, reqPlain.ID, card.ID, reviewID, unlinkedGoalID, countTableRows(t, path, "mutation_receipts")
}

// Observable failure: upgrading an ordinary v34 database with unlinked epic_key
// channel records, unlinked proposals, cards, reviews, receipts, or blocked
// assignments could falsely reject an eligible DB, drop legacy history, leak
// epic_key into current WorkRequest representations, or populate the archive for
// brand-new requests.
func TestV34ToV35UpgradesEligibleDBAndPreservesLegacyData(t *testing.T) {
	assertFreshV35DB(t)

	path := filepath.Join(t.TempDir(), "eligible-v34.sqlite")
	projectID, reqEpicKeyID, reqPlainID, cardID, reviewID, unlinkedGoalID, receiptsBefore := seedEligibleV34DB(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("eligible v34 upgrade failed: %v", err)
	}
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	assertLegacyArchivedKey(t, upgraded, reqEpicKeyID, projectID, "epic-15")
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM legacy_request_epic_keys WHERE 1=?", 1, 1)

	// Current public representation must not include epic_key or epic_work.
	shown, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqEpicKeyID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	shownJSON, err := json.Marshal(shown)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(shownJSON), "epic_key") || strings.Contains(string(shownJSON), "epic_work") {
		t.Fatalf("current WorkRequest representation leaked epic field: %s", shownJSON)
	}

	var phase string
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqEpicKeyID).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("blocked assignment not preserved: phase=%q err=%v", phase, err)
	}
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM request_cards WHERE id=?", cardID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM request_reviews WHERE id=?", reviewID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_channel_messages WHERE project_id=?", projectID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_channel_reads WHERE request_id=?", reqEpicKeyID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM epic_goals WHERE id=?", unlinkedGoalID, 1)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM mutation_receipts WHERE 1=?", 1, receiptsBefore)

	// New requests created after v35 never populate legacy_request_epic_keys.
	newReq := mustCreateWorkRequest(t, upgraded, projectID, "Post-v35 request")
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM legacy_request_epic_keys WHERE request_id=?", reqPlainID, 0)
	assertStoreRowCount(t, upgraded, "SELECT count(*) FROM legacy_request_epic_keys WHERE request_id=?", newReq.ID, 0)
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen v35 failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	assertLegacyArchivedKey(t, reopened, reqEpicKeyID, projectID, "epic-15")
}

type v34ReplayFixture struct {
	path              string
	projectID         string
	extProjectID      string
	reqStartCloseID   string
	reqReplayID       string
	reqExtID          string
	extIn             CloseExternalRequestInput
	startKeyReplay    string
	startTargetReplay RequestTarget
	v34ReceiptBody    []byte
}

const (
	v34ReplayRequestID = "11111111-1111-4111-8111-111111111111"
	// Fixed SHA-256 of pre-v35 requestMutation JSON for start on v34ReplayRequestID:
	// {"Target":{"Action":"start","Actor":"coordinator","RequestID":"11111111-1111-4111-8111-111111111111","CardID":"","DecisionID":"","ReviewID":""},"Input":{}}
	v34StartPayloadHash = "8902cb219c035e5cd6dc7fa6376e04abcad83767d7c2f5ba3d06169eb75e38b4"
)

func seedV34MutationsReplayFixture(t *testing.T) v34ReplayFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v34-mutations-replay.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "replay-proj")
	pExt := mustCreateProject(t, s, "replay-ext-proj")
	s.acpClock = func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) }

	reqStartClose := mustCreateWorkRequest(t, s, p.ID, "Start and close after v35")

	// Seed a raw v34 started request and its v34 start receipt using the fixed
	// pre-v35 payload hash literal (never deriving payload_hash via v35 code).
	now := "2026-12-20T12:00:00Z"
	v34ReceiptBody := []byte(`{"id":"` + v34ReplayRequestID + `","project_id":"` + p.ID + `","goal":"Started in v34 with receipt","epic_key":"epic-replay","state":"in_progress","coordinator":"coordinator","review_required":false,"workspace":null,"result":null,"created_at":"` + now + `"}`)
	startKeyReplay := uuid.NewV4().String()
	startTargetReplay := RequestTarget{RequestID: v34ReplayRequestID, Actor: domain.Coordinator, Action: "start"}
	mustExecStore(t, s, `INSERT INTO work_requests(id,project_id,record,started_at,review_required) VALUES(?,?,?,?,0)`,
		v34ReplayRequestID, p.ID, string(v34ReceiptBody), now)
	mustExecStore(t, s, `INSERT INTO acp_assignments(request_id,participant,wake,consumed) VALUES(?,'coordinator',1,1)`,
		v34ReplayRequestID)
	mustExecStore(t, s, `INSERT INTO acp_request_queue(request_id,project_id,workspace) VALUES(?,?,?)`,
		v34ReplayRequestID, p.ID, p.RootPath)
	mustExecStore(t, s, `INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'ACP','start',?,200,?)`,
		startKeyReplay, v34StartPayloadHash, v34ReceiptBody)

	reqExt, extIn := prepareExternalClosure(t, workBoard{t, s, pExt.ID})
	for id, key := range map[string]string{
		reqStartClose.ID: "epic-start-close",
		reqExt:           "epic-ext-close",
	} {
		mustExecStore(t, s, `UPDATE work_requests SET record=json_remove(json_set(record,'$.epic_key',?),'$.protocol_version') WHERE id=?`, key, id)
	}
	mustExecStore(t, s, `DROP TABLE legacy_request_epic_keys; PRAGMA user_version=34;`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return v34ReplayFixture{
		path: path, projectID: p.ID, extProjectID: pExt.ID,
		reqStartCloseID: reqStartClose.ID, reqReplayID: v34ReplayRequestID, reqExtID: reqExt,
		extIn: extIn, startKeyReplay: startKeyReplay, startTargetReplay: startTargetReplay,
		v34ReceiptBody: v34ReceiptBody,
	}
}

func mustStartAndCloseRequestV35(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start after v35 upgrade: %v", err)
	}
	card := mustAddMigrationCard(t, s, reqID, "Finish work")
	sha := strings.Repeat("c", 40)
	for _, step := range []struct {
		target RequestTarget
		in     RequestInput
	}{
		{RequestTarget{RequestID: reqID, Actor: card.ID, CardID: card.ID, Action: "move"}, RequestInput{State: "development", ExpectedVersion: 1}},
		{RequestTarget{RequestID: reqID, Actor: card.ID, CardID: card.ID, Action: "move"}, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha}},
		{RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: card.ID, Action: "move"}, RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"}},
		{RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, RequestInput{Revision: sha, Verification: "go test ./...", Summary: "Completed cleanly"}},
	} {
		if _, err := s.MutateRequest(t.Context(), step.target, uuid.NewV4().String(), step.in); err != nil {
			t.Fatalf("action %s: %v", step.target.Action, err)
		}
	}
}

func assertV34StartReceiptReplayStrict(t *testing.T, s *Store, f v34ReplayFixture) {
	t.Helper()
	replayed, err := s.MutateRequest(t.Context(), f.startTargetReplay, f.startKeyReplay, RequestInput{})
	if err != nil {
		t.Fatalf("replay of v34 start receipt failed: %v", err)
	}
	if replayed.Status != 200 || string(replayed.Body) != string(f.v34ReceiptBody) {
		t.Fatalf("v34 receipt replay was not byte-identical:\ngot  %s\nwant %s", replayed.Body, f.v34ReceiptBody)
	}
	plan, err := s.PrepareRequestMutationWithPolicy(t.Context(), f.startTargetReplay, f.startKeyReplay, RequestInput{}, nil)
	if err != nil || plan.Replay == nil || string(plan.Replay.Body) != string(f.v34ReceiptBody) {
		t.Fatalf("PrepareRequestMutationWithPolicy v34 replay mismatch: plan=%+v err=%v", plan, err)
	}
	// Hash mismatch on same key must still conflict.
	_, err = s.MutateRequest(t.Context(), RequestTarget{RequestID: f.reqReplayID, Actor: domain.Coordinator, Action: "message"}, f.startKeyReplay, RequestInput{
		Recipient: domain.RequestOwner, Text: "different payload",
	})
	assertDomainErrCode(t, err, "conflict")
	// Unauthorized actor / invalid claim must fail BEFORE replay.
	_, err = s.MutateRequest(t.Context(), RequestTarget{RequestID: f.reqReplayID, Actor: domain.RequestOwner, Action: "start"}, f.startKeyReplay, RequestInput{})
	assertDomainErrCode(t, err, "forbidden")
	_, err = s.MutateRequest(t.Context(), RequestTarget{RequestID: f.reqReplayID, Actor: domain.Coordinator, Action: "start", Claim: uuid.NewV4().String()}, f.startKeyReplay, RequestInput{})
	assertDomainErrCode(t, err, "unauthorized")
}

// Observable failure: subsequent full JSON rewrites of work_requests.record on
// start, close, or close-external would erase historical channel membership if
// not archived in v35; and replaying a v34 receipt containing epic_key for a
// still-valid input could re-execute, fail hash check, or strip epic_key.
func TestV35PreservesLegacyEpicKeyAcrossMutationsAndReplaysV34Receipt(t *testing.T) {
	f := seedV34MutationsReplayFixture(t)

	u, err := Open(t.Context(), f.path)
	if err != nil {
		t.Fatalf("upgrade v34->v35 failed: %v", err)
	}
	assertLegacyArchivedKey(t, u, f.reqStartCloseID, f.projectID, "epic-start-close")
	assertLegacyArchivedKey(t, u, f.reqReplayID, f.projectID, "epic-replay")
	assertLegacyArchivedKey(t, u, f.reqExtID, f.extProjectID, "epic-ext-close")

	// A. start -> close on reqStartClose rewrites work_requests.record without losing archived key.
	mustStartAndCloseRequestV35(t, u, f.reqStartCloseID)
	assertLegacyArchivedKey(t, u, f.reqStartCloseID, f.projectID, "epic-start-close")

	// B. close-external on reqExt rewrites work_requests.record without losing archived key.
	if _, err := u.CloseExternalRequest(t.Context(), f.reqExtID, uuid.NewV4().String(), f.extIn); err != nil {
		t.Fatalf("close-external after v35 upgrade: %v", err)
	}
	assertLegacyArchivedKey(t, u, f.reqExtID, f.extProjectID, "epic-ext-close")

	// C. Byte-identical replay of v34 receipt containing epic_key with strict hash/auth checks.
	assertV34StartReceiptReplayStrict(t, u, f)
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}

	// D. Reopen and confirm all archived keys and closed states survived.
	reopened, err := Open(t.Context(), f.path)
	if err != nil {
		t.Fatalf("reopen after mutations failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	assertLegacyArchivedKey(t, reopened, f.reqStartCloseID, f.projectID, "epic-start-close")
	assertLegacyArchivedKey(t, reopened, f.reqReplayID, f.projectID, "epic-replay")
	assertLegacyArchivedKey(t, reopened, f.reqExtID, f.extProjectID, "epic-ext-close")
	for id, wantState := range map[string]string{f.reqStartCloseID: "done", f.reqExtID: domain.RequestClosedExternal} {
		raw, err := reopened.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: id}, RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if got := raw.(domain.Request); got.State != wantState {
			t.Fatalf("request %s state=%q want %q", id, got.State, wantState)
		}
	}
}

func dumpTableNames(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func dumpSingleRecord(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var raw string
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&raw); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return raw
}

// Observable failure: upgrading v35 -> current schema or reopening could
// rewrite existing v35 request/card/transition records, break receipt replay,
// commit user_version on a failed migration, or bypass the v35 legacy-epic
// compatibility gate.
func TestReviewFlowV36MigrationAndCompatibilityGate(t *testing.T) {
	t.Run("fresh-and-reopen", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fresh-v36.sqlite")
		s, err := Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		var ver int
		if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
			t.Fatalf("fresh DB version=%d want %d err=%v", ver, schemaVersion, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(t.Context(), path)
		if err != nil {
			t.Fatalf("reopen current schema failed: %v", err)
		}
		defer func() { _ = reopened.Close() }()
		if err := reopened.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
			t.Fatalf("reopened DB version=%d want %d err=%v", ver, schemaVersion, err)
		}
	})

	t.Run("v35-upgrade-preserves-records-and-receipts-without-rewriting", testV35ToV36PreservesRecordsAndReceipts)
	t.Run("v35-failed-migration-rolls-back-version", testV35ToV36FailedMigrationRollsBack)
	t.Run("v35-upgrade-rejects-incompatible-legacy-epic-data", testV35ToV36RejectsIncompatibleLegacyEpicData)
}

type v35UpgradeSnapshot struct {
	reqID       string
	cardID      string
	tables      []string
	reqRecord   string
	cardRecord  string
	trRecord    string
	receipts    []byte
	startTarget RequestTarget
	startKey    string
	startBody   []byte
	moveTarget  RequestTarget
	moveKey     string
	moveIn      RequestInput
	moveBody    []byte
}

func seedV35UpgradeFixture(t *testing.T, path string) v35UpgradeSnapshot {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "v35-proj")
	req := mustCreateWorkRequest(t, s, p.ID, "Open v35 request")
	mustExecStore(t, s, `DELETE FROM flow_checks; DELETE FROM flow_attempts; DELETE FROM flow_units; DELETE FROM flow_project_calendars;
		UPDATE work_requests SET record=json_remove(record,'$.protocol_version','$.flow_unit_id') WHERE id=?`, req.ID)
	startKey := uuid.NewV4().String()
	startTarget := RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}
	startRes, err := s.MutateRequest(t.Context(), startTarget, startKey, RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	card := mustAddMigrationCard(t, s, req.ID, "Open v35 card")
	moveKey := uuid.NewV4().String()
	moveTarget := RequestTarget{RequestID: req.ID, Actor: card.ID, CardID: card.ID, Action: "move"}
	moveIn := RequestInput{State: "development", ExpectedVersion: 1}
	moveRes, err := s.MutateRequest(t.Context(), moveTarget, moveKey, moveIn)
	if err != nil {
		t.Fatal(err)
	}
	mustExecStore(t, s, "DROP TABLE flow_checks; DROP TABLE flow_attempts; DROP TABLE flow_units; DROP TABLE flow_project_calendars; PRAGMA user_version=35;")

	snap := v35UpgradeSnapshot{
		reqID:       req.ID,
		cardID:      card.ID,
		tables:      dumpTableNames(t, s.db),
		reqRecord:   dumpSingleRecord(t, s.db, "SELECT record FROM work_requests WHERE id=?", req.ID),
		cardRecord:  dumpSingleRecord(t, s.db, "SELECT record FROM request_cards WHERE id=?", card.ID),
		trRecord:    dumpSingleRecord(t, s.db, "SELECT record FROM request_transitions WHERE card_id=?", card.ID),
		receipts:    receiptDump(t, s),
		startTarget: startTarget,
		startKey:    startKey,
		startBody:   startRes.Body,
		moveTarget:  moveTarget,
		moveKey:     moveKey,
		moveIn:      moveIn,
		moveBody:    moveRes.Body,
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return snap
}

func testV35ToV36PreservesRecordsAndReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v35-upgrade.sqlite")
	snap := seedV35UpgradeFixture(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("v35->current upgrade failed: %v", err)
	}
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	wantTables := append(append([]string(nil), snap.tables...), "flow_attempts", "flow_checks", "flow_project_calendars", "flow_units")
	slices.Sort(wantTables)
	if gotTables := dumpTableNames(t, upgraded.db); !reflect.DeepEqual(wantTables, gotTables) {
		t.Fatalf("v35->current altered table set unexpectedly:\nwant=%v\ngot=%v", wantTables, gotTables)
	}
	if got := dumpSingleRecord(t, upgraded.db, "SELECT record FROM work_requests WHERE id=?", snap.reqID); got != snap.reqRecord {
		t.Fatalf("v35->v36 rewrote work_requests.record:\nbefore=%s\nafter=%s", snap.reqRecord, got)
	}
	if got := dumpSingleRecord(t, upgraded.db, "SELECT record FROM request_cards WHERE id=?", snap.cardID); got != snap.cardRecord {
		t.Fatalf("v35->v36 rewrote request_cards.record:\nbefore=%s\nafter=%s", snap.cardRecord, got)
	}
	if got := dumpSingleRecord(t, upgraded.db, "SELECT record FROM request_transitions WHERE card_id=?", snap.cardID); got != snap.trRecord {
		t.Fatalf("v35->v36 rewrote request_transitions.record:\nbefore=%s\nafter=%s", snap.trRecord, got)
	}
	if string(snap.receipts) != string(receiptDump(t, upgraded)) {
		t.Fatal("v35->v36 altered mutation receipts")
	}

	assertV35UpgradedReplaysAndLegacyWrites(t, upgraded, path, snap)
}

func assertV35UpgradedReplaysAndLegacyWrites(t *testing.T, upgraded *Store, path string, snap v35UpgradeSnapshot) {
	t.Helper()
	replayedStart, err := upgraded.MutateRequest(t.Context(), snap.startTarget, snap.startKey, RequestInput{})
	if err != nil || string(replayedStart.Body) != string(snap.startBody) {
		t.Fatalf("v35 start receipt replay failed: err=%v", err)
	}
	replayedMove, err := upgraded.MutateRequest(t.Context(), snap.moveTarget, snap.moveKey, snap.moveIn)
	if err != nil || string(replayedMove.Body) != string(snap.moveBody) {
		t.Fatalf("v35 move receipt replay failed: err=%v", err)
	}

	sha := strings.Repeat("a", 40)
	storeMutateCard(t, upgraded, snap.reqID, snap.cardID, snap.cardID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
	storeMutateCard(t, upgraded, snap.reqID, domain.Coordinator, snap.cardID, RequestInput{State: "done", ExpectedVersion: 3, Reason: "legacy finish"})
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen after v35->v36 failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	shown, err := reopened.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: snap.reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got := shown.(domain.Request); got.ID != snap.reqID || !got.IsLegacyProtocol() {
		t.Fatalf("unexpected reopened v35 request: %+v", got)
	}
}

func testV35ToV36FailedMigrationRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v35-rollback.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := mustCreateProject(t, s, "v35-rb")
	req := mustCreateWorkRequest(t, s, p.ID, "Rollback preserved request")
	// Dropping task_reviews fails verification AFTER migrateReviewFlowV36 inside
	// commitAfterSchemaCheck, proving user_version rolls back to 35 atomically.
	mustExecStore(t, s, "DROP TABLE task_reviews; PRAGMA user_version=35;")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), path); err == nil {
		_ = bad.Close()
		t.Fatal("corrupt v35->v36 upgrade unexpectedly succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ver, reqCount int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 35 {
		t.Fatalf("expected rolled-back user_version=35, got %d err=%v", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM work_requests WHERE id=?", req.ID).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Fatalf("expected preserved request row, got %d err=%v", reqCount, err)
	}
}

func testV35ToV36RejectsIncompatibleLegacyEpicData(t *testing.T) {
	now := "2026-12-20T00:00:00Z"
	cases := []struct {
		name   string
		tamper func(t *testing.T, path, projectID, rootPath, reqID string)
	}{
		{
			name: "v35_epic_goal_requests_row",
			tamper: func(t *testing.T, path, projectID, _, reqID string) {
				goalID := seedLegacyEpicGoalRow(t, path, projectID)
				execSQLOnPath(t, path, `INSERT INTO epic_goal_requests(request_id,goal_id,project_id,delivery_item_key,linked_at) VALUES(?,?,?,'item-1',?)`,
					reqID, goalID, projectID, now)
			},
		},
		{
			name: "v35_epic_research_attempt",
			tamper: func(t *testing.T, path, projectID, rootPath, _ string) {
				insertLegacyEpicResearchAttemptRow(t, path, projectID, rootPath, now, 0)
			},
		},
		{
			name: "v35_missing_legacy_archive_table",
			tamper: func(t *testing.T, path, _, _, _ string) {
				execSQLOnPath(t, path, "DROP TABLE legacy_request_epic_keys;")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), tc.name+".sqlite")
			s, err := Open(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			p := mustCreateProject(t, s, "v35-compat")
			req := mustCreateWorkRequest(t, s, p.ID, "Compat target")
			mustExecStore(t, s, "PRAGMA user_version=35;")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			tc.tamper(t, path, p.ID, p.RootPath, req.ID)

			bad, err := Open(t.Context(), path)
			if err == nil {
				_ = bad.Close()
				t.Fatalf("%s: expected v35->v36 upgrade to fail closed", tc.name)
			}
			if !errors.Is(err, ErrIncompatibleLegacyEpicData) {
				t.Fatalf("%s: expected ErrIncompatibleLegacyEpicData, got %v", tc.name, err)
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var ver int
			if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 35 {
				t.Fatalf("%s: expected unchanged user_version=35, got %d err=%v", tc.name, ver, err)
			}
		})
	}
}
