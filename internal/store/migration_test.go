package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
	var version, tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('task_results','current_task_results','task_reviews')").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if version != 4 || tables != 0 || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(events, afterEvents) || string(receipts) != string(receiptDump(t, old)) {
		t.Fatal("partial results migration committed")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertResultsV4Recovery(t, path, before)
}

func assertResultsV4Recovery(t *testing.T, path string, before Snapshot) {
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
	_, task := seed(t, s)
	result := mustSubmitResult(t, s, task.ID, resultMutation("/v5-submit"), submitInput(resultRepoA, resultHeadA, ""))
	review := mustAttachReview(t, s, task.ID, result.ID, resultMutation("/v5-review"), reviewInput(result, "v5"))
	if _, err := s.db.ExecContext(t.Context(), "DROP INDEX task_reviews_current_candidate; PRAGMA user_version=5;"); err != nil {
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
		WHERE task_id=? AND result_id=? AND rowid>? ORDER BY rowid LIMIT ?`, task.ID, result.ID, 0, 21)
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
	page, err := reopened.CurrentTaskReviews(t.Context(), task.ID, "", 20)
	if err != nil {
		t.Fatal(err)
	}
	requireCurrentReviewPage(t, page, result.ID, review.ID, false)
}

func TestFailedMigrationRollsBackDDL(t *testing.T) {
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

func downgradeV28ToV27(t *testing.T, s *Store) {
	t.Helper()
	for _, stmt := range []string{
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
	card := mustAddStoreCard(t, s, reqID, "", "Existing card", nil)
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

	// Clean upgrade to v28 preserves existing request/card and ordinary v3 behavior.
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
		t.Fatalf("existing v27 request must keep working after v28 upgrade: %v", err)
	}
}

func downgradeV30ToV29(t *testing.T, s *Store) {
	t.Helper()
	for _, stmt := range []string{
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
	legacyGoalID string
	legacyDecKey string
	legacyDecRes Result
	managedGoal  domain.EpicGoal
	managedKey   string
	managedRes   Result
}

func seedV29GoalsDatabase(t *testing.T, path string) v29SeedData {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	legacyView := mustCreateEpicGoal(t, s, domain.RequestOwner, sampleEpicGoalInput(p.ID))
	legacyDecKey := uuid.NewV4().String()
	legacyDecRes, err := s.DecideEpicGoal(t.Context(), domain.RequestOwner, legacyView.Goal.ID, legacyDecKey, DecideEpicGoalInput{
		ProjectID: p.ID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "legacy comment",
	})
	if err != nil {
		t.Fatal(err)
	}
	managedKey := uuid.NewV4().String()
	managedRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, managedKey, RequestEpicGoalInput{
		ProjectID: p.ID, Brief: "Upgrade-safe managed brief", EpicKey: "upgrade-v30",
	})
	if err != nil {
		t.Fatal(err)
	}
	var managedGoal domain.EpicGoal
	if err := json.Unmarshal(managedRes.Body, &managedGoal); err != nil {
		t.Fatal(err)
	}
	downgradeV30ToV29(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return v29SeedData{
		project:      p,
		legacyGoalID: legacyView.Goal.ID,
		legacyDecKey: legacyDecKey,
		legacyDecRes: legacyDecRes,
		managedGoal:  managedGoal,
		managedKey:   managedKey,
		managedRes:   managedRes,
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

func assertV30UpgradedState(t *testing.T, upgraded *Store, d v29SeedData) {
	t.Helper()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected schema v%d, got %d err=%v", schemaVersion, version, err)
	}
	replayedLegacyDec, err := upgraded.DecideEpicGoal(t.Context(), domain.RequestOwner, d.legacyGoalID, d.legacyDecKey, DecideEpicGoalInput{
		ProjectID: d.project.ID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "legacy comment",
	})
	if err != nil || string(replayedLegacyDec.Body) != string(d.legacyDecRes.Body) {
		t.Fatalf("v29 decision receipt lost after v30 upgrade: err=%v body=%s", err, replayedLegacyDec.Body)
	}
	replayedManaged, err := upgraded.RequestEpicGoal(t.Context(), domain.RequestOwner, d.managedKey, RequestEpicGoalInput{
		ProjectID: d.project.ID, Brief: "Upgrade-safe managed brief", EpicKey: "upgrade-v30",
	})
	if err != nil || string(replayedManaged.Body) != string(d.managedRes.Body) {
		t.Fatalf("v29 managed goal receipt lost after v30 upgrade: err=%v body=%s", err, replayedManaged.Body)
	}
	gotLegacy, err := upgraded.ReadEpicGoal(t.Context(), d.project.ID, d.legacyGoalID)
	if err != nil || gotLegacy.Research != nil || len(gotLegacy.Decisions) != 1 || len(gotLegacy.Versions) != 1 {
		t.Fatalf("v29 legacy goal altered after v30 upgrade: %+v err=%v", gotLegacy, err)
	}
	gotManaged, err := upgraded.ReadEpicGoal(t.Context(), d.project.ID, d.managedGoal.ID)
	if err != nil || gotManaged.Research != nil || gotManaged.Goal.Brief != "Upgrade-safe managed brief" {
		t.Fatalf("v29 managed goal altered after v30 upgrade: %+v err=%v", gotManaged, err)
	}
	sha := strings.Repeat("a", 40)
	_, err = upgraded.EnqueueEpicResearch(t.Context(), domain.RequestOwner, d.legacyGoalID, uuid.NewV4().String(), EnqueueEpicResearchInput{
		ProjectID: d.project.ID, ExpectedVersion: 1, ProjectRoot: d.project.RootPath, RepoCommonDir: filepath.Join(d.project.RootPath, ".git"), BaseSHA: sha,
	})
	assertStoreErrCode(t, err, "conflict")
	enq, err := upgraded.EnqueueEpicResearch(t.Context(), domain.RequestOwner, d.managedGoal.ID, uuid.NewV4().String(), sampleResearchInput(d.project.ID, d.project.RootPath, sha, 0))
	if err != nil || enq.Status != 200 {
		t.Fatalf("enqueue on upgraded managed goal failed: status=%d err=%v", enq.Status, err)
	}
}

// TestEpicResearchV29UpgradePreservesManualGoalsAndRollsBackFailure verifies
// that a broken v30 DDL rolls back atomically without harming v29 manual goals,
// decisions, or receipts, and that a clean v29 -> v30 upgrade preserves them.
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
	assertV30UpgradedState(t, upgraded, seeded)
}

func TestEpicResearchV30QueuedAttemptMigratesWithoutNativeBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v30.sqlite")
	d := seedV29GoalsDatabase(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), epicResearchSchema); err != nil {
		t.Fatal(err)
	}
	attemptID := uuid.NewV4().String()
	now := "2026-01-01T00:00:00Z"
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO background_operations(id,kind,project_id,workspace,state,created_at,updated_at)
		VALUES(?,'epic_research',?,?,'queued',?,?)`, attemptID, d.project.ID, d.project.RootPath, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `
		INSERT INTO epic_research_attempts(operation_id,goal_id,project_id,expected_version,repo_common_dir,base_sha)
		VALUES(?,?,?,0,?,?)`, attemptID, d.managedGoal.ID, d.project.ID, filepath.Join(d.project.RootPath, ".git"), strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var mode, fp string
	if err := upgraded.db.QueryRowContext(t.Context(),
		`SELECT research_mode, profile_fingerprint FROM epic_research_attempts WHERE operation_id=?`,
		attemptID).Scan(&mode, &fp); err != nil {
		t.Fatal(err)
	}
	if mode != "" || fp != "" {
		t.Fatalf("legacy attempt acquired a new policy binding: mode=%q fp=%q", mode, fp)
	}
	work, err := upgraded.ClaimProjectWork(t.Context(), d.project.ID, ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true})
	if err != nil || work != nil {
		t.Fatalf("expected legacy v30 attempt to fail closed without claim, got work=%+v err=%v", work, err)
	}
	view, err := upgraded.ReadEpicGoal(t.Context(), d.project.ID, d.managedGoal.ID)
	if err != nil || view.Research == nil || view.Research.State != domain.EpicResearchFailed || view.Research.ReasonCode != "research_policy_changed" {
		t.Fatalf("expected legacy v30 attempt failed with research_policy_changed, got %+v err=%v", view.Research, err)
	}
}

func TestReservedV34FreshUpgradeAndExistingDataPreserved(t *testing.T) {
	t.Run("fresh-database", testFreshDatabaseReservesV34)
	t.Run("v33-upgrade-preserves-bindings", testV33UpgradeReservesV34)
	t.Run("v33-corrupt-schema-rolls-back-user-version", testV33CorruptSchemaRollsBackUserVersion)
	t.Run("existing-v34-preserves-foreign-table-and-domain-data", testExistingV34PreservesData)
}

func testFreshDatabaseReservesV34(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var version int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 34 {
		t.Fatalf("expected user_version=34, got %d err=%v", version, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen fresh v34 database: %v", err)
	}
	defer func() { _ = reopened.Close() }()
}

func testV33UpgradeReservesV34(t *testing.T) {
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
	if _, err := s.db.ExecContext(t.Context(), "PRAGMA user_version=33;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade v33->v34: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 34 {
		t.Fatalf("expected user_version=34 after v33 upgrade, got %d err=%v", version, err)
	}
	afterSnap, err := upgraded.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("v33->v34 changed snapshot: err=%v", err)
	}
	if string(beforeReceipts) != string(receiptDump(t, upgraded)) {
		t.Fatal("v33->v34 altered mutation receipts")
	}
	gotBinding, found, err := upgraded.ProjectACPBinding(t.Context(), p.ID)
	if err != nil || !found || gotBinding.Coordinator.Name != "coord" || gotBinding.MaxConcurrentRequests != 2 {
		t.Fatalf("v33->v34 lost project binding: found=%v binding=%+v err=%v", found, gotBinding, err)
	}
}

func testV33CorruptSchemaRollsBackUserVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v33-corrupt.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	// Dropping task_reviews fails the schema verification that runs AFTER
	// migrateReservedV34 inside commitAfterSchemaCheck, proving PRAGMA
	// user_version=34 rolls back with the common migration transaction.
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE task_reviews; PRAGMA user_version=33;"); err != nil {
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
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen existing v34 database: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	var version int
	if err := reopened.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 34 {
		t.Fatalf("expected user_version=34, got %d err=%v", version, err)
	}
	var marker string
	if err := reopened.db.QueryRowContext(t.Context(), "SELECT marker FROM legacy_marker WHERE id='m1'").Scan(&marker); err != nil || marker != "keep-v34" {
		t.Fatalf("extra v34 table altered or dropped: marker=%q err=%v", marker, err)
	}
	if _, err := reopened.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{}); err != nil {
		t.Fatalf("existing v34 request unreadable: %v", err)
	}
	if nextReq := createStoreRequest(t, reopened, p.ID, "New request on v34"); nextReq == "" {
		t.Fatal("failed to create new request on reopened v34 database")
	}
	assertV34CorruptAndFutureRejected(t)
}

func assertV34CorruptAndFutureRejected(t *testing.T) {
	t.Helper()
	corruptPath := filepath.Join(t.TempDir(), "corrupt-v34.sqlite")
	cs, err := Open(t.Context(), corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.db.ExecContext(t.Context(), "DROP TABLE project_acp_bindings;"); err != nil {
		t.Fatal(err)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), corruptPath); err == nil {
		_ = bad.Close()
		t.Fatal("corrupt v34 database missing project_acp_bindings opened")
	}

	futurePath := filepath.Join(t.TempDir(), "future-v35.sqlite")
	fs, err := Open(t.Context(), futurePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.db.ExecContext(t.Context(), "PRAGMA user_version=35;"); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(t.Context(), futurePath); err == nil || !strings.Contains(err.Error(), "unsupported database schema version") {
		if bad != nil {
			_ = bad.Close()
		}
		t.Fatalf("expected unsupported schema version error for v35, got %v", err)
	}
}
