package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestV50MigrationPreservesV49RowsImmutabilityFKsAndRollback(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v50-migrate.sqlite")
	now := time.Now().UTC().Format(time.RFC3339Nano)

	proj, req, cardID, groupID, evID := seedDowngradedV49DBForV50Test(t, dbPath, now)

	// Broken v50 DDL must roll back atomically to v49 without partial tables.
	assertBrokenV50RollsBackToV49(t, dbPath)

	// Injected FK violation during v49 -> v50 upgrade must roll back BEFORE commit, keeping user_version=49.
	assertV50ForeignKeyViolationRollsBackToV49(t, dbPath)

	// Clean v49 -> v50 upgrade must preserve legacy delivery_groups rows byte-for-byte
	// (guarding legacy_delivery_migrations.go < 49), flow_units/flow_attempts FKs,
	// request_events sequence high-water mark, and review_flow_v1 records.
	upgraded, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v49->v50: %v", err)
	}
	assertV50UpgradedState(t, upgraded, proj.ID, req.ID, cardID, groupID, evID, now)

	// Reopen + VACUUM must stay clean at schemaVersion.
	if _, err := upgraded.db.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM after v50: %v", err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen v50: %v", err)
	}

	// Future schemaVersion+1 must fail closed.
	if _, err := reopened.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = reopened.Close()
	if future, err := OpenWithoutFreshTemplateForTest(ctx, dbPath); err == nil {
		_ = future.Close()
		t.Fatal("expected fail-closed error on future schema version")
	}
}

func seedDowngradedV49DBForV50Test(t *testing.T, dbPath, now string) (proj domain.Project, req domain.Request, cardID, groupID, evID string) {
	t.Helper()
	ctx := t.Context()
	s, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj = mustCreateProject(t, s, "v50-proj")
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "Existing review_flow_v1 request before v50 upgrade", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "start", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.Coordinator, Action: "add-card", RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "legacy rf card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	cardID = card.ID

	// Seed a historical delivery_groups row with intentionally empty source_project_root
	// and review_required=0 to prove v49->v50 does NOT rerun legacy delivery_groups backfill.
	groupID = uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_groups(
 id,project_id,selection_kind,goal_id,goal,requested_mode,target_branch,source_project_root,source_repo_common_dir,
 decision_state,resolved_strategy,decision_source,decision_agent_label,decision_explanation,decided_at,version,created_at,updated_at
) VALUES(?,?,'request_list','','legacy group','single_pr','main','','','fixed','','','','','',1,?,?)`,
		groupID, proj.ID, now, now); err != nil {
		t.Fatalf("seed delivery_groups: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO delivery_group_members(group_id,request_id,position,depends_on_json,review_required)
 VALUES(?,?,1,'[]',0)`, groupID, req.ID); err != nil {
		t.Fatalf("seed delivery_group_members: %v", err)
	}

	evID = uuid.NewV4().String()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(9,?,?,?,?,?,'{"block_source":"acp","participant":"coordinator"}')`,
		evID, req.ID, proj.ID, domain.RequestEventWorkBlocked, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name='request_events';
 INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', 40);`); err != nil {
		t.Fatal(err)
	}

	// Downgrade DB cleanly back to exact v49 schema.
	if _, err := s.db.ExecContext(ctx, `PRAGMA foreign_keys=OFF; PRAGMA legacy_alter_table=ON;`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `
DROP TRIGGER IF EXISTS card_results_no_update;
DROP TRIGGER IF EXISTS card_results_no_delete;
DROP TABLE IF EXISTS card_delivery_attempts;
DROP TABLE IF EXISTS card_deliveries;
DROP TABLE IF EXISTS card_acceptance_runs;
DROP TABLE IF EXISTS card_review_repeat_stops;
DROP TABLE IF EXISTS card_review_pauses;
DROP TABLE IF EXISTS card_review_grants;
DROP TABLE IF EXISTS card_reviews;
DROP TABLE IF EXISTS card_result_state;
DROP TABLE IF EXISTS card_results;
DROP TABLE IF EXISTS card_workspaces;
ALTER TABLE projects DROP COLUMN workspace_mode;
ALTER TABLE request_events RENAME TO request_events_tmp;
DROP INDEX IF EXISTS request_events_request_seq;
DROP INDEX IF EXISTS request_events_project_seq;
`+requestEventsV49Schema+`
INSERT INTO request_events(seq,event_id,request_id,project_id,kind,occurred_at,record)
 SELECT seq,event_id,request_id,project_id,kind,occurred_at,record FROM request_events_tmp ORDER BY seq;
DROP TABLE request_events_tmp;
DELETE FROM sqlite_sequence WHERE name='request_events';
INSERT INTO sqlite_sequence(name, seq) VALUES('request_events', 40);
ALTER TABLE flow_units RENAME TO flow_units_tmp;
DROP INDEX IF EXISTS flow_units_project_arrived;
DROP INDEX IF EXISTS flow_units_project_committed;
DROP INDEX IF EXISTS flow_units_project_delivered;
DROP INDEX IF EXISTS flow_units_project_outcome;
DROP INDEX IF EXISTS flow_units_current_request;
CREATE TABLE flow_units (
 id TEXT PRIMARY KEY NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id),
 boundary TEXT NOT NULL CHECK(boundary IN ('local_acceptance','target_branch')),
 target_branch TEXT NOT NULL DEFAULT '',
 arrived_at TEXT NOT NULL CHECK(length(arrived_at) > 0),
 committed_at TEXT,
 current_attempt_seq INTEGER NOT NULL CHECK(current_attempt_seq >= 1),
 current_request_id TEXT NOT NULL REFERENCES work_requests(id),
 outcome TEXT NOT NULL DEFAULT '' CHECK(outcome IN ('','delivered','cancelled')),
 delivery_source TEXT NOT NULL DEFAULT '' CHECK(delivery_source IN ('','local_close','owner_confirm_done','owner_confirm_external')),
 delivered_at TEXT,
 delivered_recorded_at TEXT,
 delivered_request_id TEXT REFERENCES work_requests(id),
 delivered_revision TEXT NOT NULL DEFAULT '',
 delivered_target_branch TEXT NOT NULL DEFAULT '',
 delivered_target_revision TEXT NOT NULL DEFAULT '',
 cancelled_at TEXT,
 cancelled_request_id TEXT REFERENCES work_requests(id),
 cancelled_reason TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL CHECK(length(created_at) > 0),
 updated_at TEXT NOT NULL CHECK(length(updated_at) > 0),
 CHECK((boundary = 'local_acceptance' AND target_branch = '') OR (boundary = 'target_branch' AND length(target_branch) > 0)),
 CHECK(
  (outcome = '' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '')
  OR (outcome = 'delivered' AND delivery_source != '' AND delivered_at IS NOT NULL AND delivered_recorded_at IS NOT NULL AND delivered_request_id IS NOT NULL AND length(delivered_revision) IN (40, 64) AND cancelled_at IS NULL AND cancelled_request_id IS NULL AND cancelled_reason = '' AND ((boundary = 'local_acceptance' AND delivered_target_branch = '' AND delivered_target_revision = '') OR (boundary = 'target_branch' AND delivered_target_branch = target_branch AND length(delivered_target_revision) IN (40, 64))))
  OR (outcome = 'cancelled' AND delivery_source = '' AND delivered_at IS NULL AND delivered_recorded_at IS NULL AND delivered_request_id IS NULL AND delivered_revision = '' AND delivered_target_branch = '' AND delivered_target_revision = '' AND cancelled_at IS NOT NULL AND cancelled_request_id IS NOT NULL AND length(cancelled_reason) > 0)
 )
);
CREATE INDEX flow_units_project_arrived ON flow_units(project_id, arrived_at, id);
CREATE INDEX flow_units_project_committed ON flow_units(project_id, committed_at, id);
CREATE INDEX flow_units_project_delivered ON flow_units(project_id, delivered_at, id);
CREATE INDEX flow_units_project_outcome ON flow_units(project_id, outcome, id);
CREATE UNIQUE INDEX flow_units_current_request ON flow_units(current_request_id);
INSERT INTO flow_units SELECT * FROM flow_units_tmp;
DROP TABLE flow_units_tmp;
PRAGMA user_version=49;`); err != nil {
		t.Fatalf("downgrade to v49: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return proj, req, cardID, groupID, evID
}

func assertBrokenV50RollsBackToV49(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	orig := v50Schema
	v50Schema = orig + "\nBROKEN V50 DDL;"
	broken, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	v50Schema = orig
	if err == nil {
		_ = broken.Close()
		t.Fatal("broken v50 migration succeeded")
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	var ver, tblCount int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 49 {
		t.Fatalf("rolled back version=%d want 49 (err=%v)", ver, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='card_results'").Scan(&tblCount); err != nil || tblCount != 0 {
		t.Fatalf("partial card_results left behind: %d (%v)", tblCount, err)
	}
}

func assertV50ForeignKeyViolationRollsBackToV49(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	fkPath := filepath.Join(t.TempDir(), "v50-fk-rollback.sqlite")
	// #nosec G304 -- reading temp SQLite fixture inside t.TempDir().
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G703 -- writing copy of temp SQLite fixture inside t.TempDir().
	if err := os.WriteFile(fkPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", fkPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `PRAGMA foreign_keys=OFF;
INSERT INTO flow_attempts(unit_id,attempt_seq,request_id,previous_request_id,linked_at)
 VALUES('00000000-0000-4000-8000-000000000099',1,'00000000-0000-4000-8000-000000000098',NULL,'2026-12-31T00:00:00Z');`); err != nil {
		_ = raw.Close()
		t.Fatalf("inject orphan flow_attempts row: %v", err)
	}
	_ = raw.Close()

	if bad, err := OpenWithoutFreshTemplateForTest(ctx, fkPath); err == nil {
		_ = bad.Close()
		t.Fatal("expected FK violation to fail v49->v50 migration")
	}
	check, err := sql.Open("sqlite", fkPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = check.Close() }()
	var ver int
	if err := check.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 49 {
		t.Fatalf("expected rolled-back user_version=49 after FK failure, got %d (err=%v)", ver, err)
	}
}

func assertV50CardResultsImmutability(t *testing.T, upgraded *Store, reqID, cardID, shaA, shaB, now string) {
	t.Helper()
	ctx := t.Context()
	resID := uuid.NewV4().String()
	if _, err := upgraded.db.ExecContext(ctx, `INSERT INTO card_results(
 id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,summary,evidence,dependencies_json,author,created_at
) VALUES(?,?,?,1,2,'git','local',?,?,?,'s','e','[]',?,?)`,
		resID, reqID, cardID, shaA, shaB, CardWorkspaceBranchPrefix+cardID, cardID, now); err != nil {
		t.Fatalf("insert card_results: %v", err)
	}
	if _, err := upgraded.db.ExecContext(ctx, `UPDATE card_results SET summary='tampered' WHERE id=?`, resID); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutable trigger error on UPDATE, got %v", err)
	}
	if _, err := upgraded.db.ExecContext(ctx, `DELETE FROM card_results WHERE id=?`, resID); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutable trigger error on DELETE, got %v", err)
	}
}

func assertV50RequestEventsSequence(t *testing.T, upgraded *Store, projectID, reqID, cardID, evID, shaB, now string) {
	t.Helper()
	ctx := t.Context()
	tx, err := upgraded.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := insertRequestEventTx(ctx, tx, domain.RequestEvent{
		EventID: uuid.NewV4().String(), Kind: domain.RequestEventCardResultAccepted,
		RequestID: reqID, ProjectID: projectID, OccurredAt: now,
		CardID: cardID, CardVersion: 3, ResultVersion: 1,
		DeliverableKind: domain.DeliverableKindGit, DeliveryTarget: domain.DeliveryTargetLocal,
		PublicationState: domain.CardPublicationStateNone, Revision: shaB,
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert card_result_accepted after v50 upgrade: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	evPage, err := upgraded.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil || len(evPage.Events) != 2 || evPage.Events[0].EventID != evID || evPage.Events[0].Seq != 9 ||
		evPage.Events[1].Seq != 41 || evPage.Events[1].Kind != domain.RequestEventCardResultAccepted || evPage.Events[1].ResultVersion != 1 {
		t.Fatalf("unexpected events after v50 upgrade: %+v err=%v", evPage, err)
	}
}

func assertV50UpgradedState(t *testing.T, upgraded *Store, projectID, reqID, cardID, groupID, evID, now string) {
	t.Helper()
	ctx := t.Context()
	var ver int
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d (err=%v)", ver, schemaVersion, err)
	}
	fkRows, err := upgraded.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("foreign_key_check failed after v50 upgrade")
	}
	_ = fkRows.Close()

	var flowAttemptsFKTarget string
	if err := upgraded.db.QueryRowContext(ctx, `SELECT "table" FROM pragma_foreign_key_list('flow_attempts') WHERE "from"='unit_id'`).Scan(&flowAttemptsFKTarget); err != nil || flowAttemptsFKTarget != "flow_units" {
		t.Fatalf("flow_attempts FK target=%q want flow_units (err=%v)", flowAttemptsFKTarget, err)
	}
	var srcRoot string
	if err := upgraded.db.QueryRowContext(ctx, `SELECT source_project_root FROM delivery_groups WHERE id=?`, groupID).Scan(&srcRoot); err != nil || srcRoot != "" {
		t.Fatalf("legacy delivery_groups row mutated on v49->v50 upgrade: source_project_root=%q err=%v", srcRoot, err)
	}
	shaA := strings.Repeat("a", 40)
	shaB := strings.Repeat("b", 40)
	assertV50CardResultsImmutability(t, upgraded, reqID, cardID, shaA, shaB, now)
	assertV50RequestEventsSequence(t, upgraded, projectID, reqID, cardID, evID, shaB, now)
}
