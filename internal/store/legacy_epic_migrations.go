package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrIncompatibleLegacyEpicData reports that a database contains legacy epic
// goal links, epic research records, epic_work requests, or damaged/unverifiable
// epic schema state and cannot be upgraded or opened safely without explicit
// owner intervention.
var ErrIncompatibleLegacyEpicData = errors.New("incompatible legacy epic data")

func migrateEpicChannel(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 26 {
		if _, err := tx.ExecContext(ctx, epicChannelSchema); err != nil {
			return fmt.Errorf("upgrade epic channel schema: %w", err)
		}
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT project_id,epic_key,seq,id,source_request_id,author,author_role,created_at,record FROM epic_channel_messages LIMIT 0",
		"SELECT request_id,participant,project_id,epic_key,last_read_seq,updated_at FROM epic_channel_reads LIMIT 0",
	}, "invalid epic channel schema"); err != nil {
		return fmt.Errorf("%w: %w", ErrIncompatibleLegacyEpicData, err)
	}
	return nil
}

func migrateEpicGoals(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 28 {
		cols := []struct {
			table, column, ddl string
		}{
			{"acp_assignments", "approved_goal_id", "ALTER TABLE acp_assignments ADD COLUMN approved_goal_id TEXT"},
			{"acp_assignments", "approved_goal_version", "ALTER TABLE acp_assignments ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
			{"acp_turns", "approved_goal_id", "ALTER TABLE acp_turns ADD COLUMN approved_goal_id TEXT"},
			{"acp_turns", "approved_goal_version", "ALTER TABLE acp_turns ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
			{"request_cards", "submitted_goal_id", "ALTER TABLE request_cards ADD COLUMN submitted_goal_id TEXT"},
			{"request_cards", "submitted_goal_version", "ALTER TABLE request_cards ADD COLUMN submitted_goal_version INTEGER CHECK(submitted_goal_version IS NULL OR submitted_goal_version >= 1)"},
			{"request_reviews", "approved_goal_id", "ALTER TABLE request_reviews ADD COLUMN approved_goal_id TEXT"},
			{"request_reviews", "approved_goal_version", "ALTER TABLE request_reviews ADD COLUMN approved_goal_version INTEGER CHECK(approved_goal_version IS NULL OR approved_goal_version >= 1)"},
		}
		for _, c := range cols {
			ok, err := hasColumn(ctx, tx, c.table, c.column)
			if err != nil {
				return fmt.Errorf("check epic goal column %s.%s: %w", c.table, c.column, err)
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, c.ddl); err != nil {
					return fmt.Errorf("add epic goal column %s.%s: %w", c.table, c.column, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, epicGoalsSchema); err != nil {
			return fmt.Errorf("upgrade epic goals schema: %w", err)
		}
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,epic_key,created_at,record FROM epic_goals LIMIT 0",
		"SELECT goal_id,version,created_by,created_at,record FROM epic_goal_versions LIMIT 0",
		"SELECT id,goal_id,goal_version,decision,actor,created_at,record FROM epic_goal_decisions LIMIT 0",
		"SELECT request_id,goal_id,project_id,delivery_item_key,linked_at FROM epic_goal_requests LIMIT 0",
		"SELECT request_id,participant,approved_goal_id,approved_goal_version FROM acp_assignments LIMIT 0",
		"SELECT claim_id,approved_goal_id,approved_goal_version FROM acp_turns LIMIT 0",
		"SELECT request_id,id,submitted_goal_id,submitted_goal_version FROM request_cards LIMIT 0",
		"SELECT id,approved_goal_id,approved_goal_version FROM request_reviews LIMIT 0",
	}, "invalid epic goals schema"); err != nil {
		return fmt.Errorf("%w: %w", ErrIncompatibleLegacyEpicData, err)
	}
	return nil
}

func migrateEpicResearch(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 30 {
		if _, err := tx.ExecContext(ctx, epicResearchSchema); err != nil {
			return fmt.Errorf("upgrade epic research schema: %w", err)
		}
	}
	if version < 31 {
		if err := migrateEpicResearchBinding(ctx, tx); err != nil {
			return fmt.Errorf("upgrade epic research policy binding: %w", err)
		}
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,kind,project_id,workspace,state,claim,reason_code,queue_turn,created_at,updated_at,started_at,finished_at FROM background_operations LIMIT 0",
		"SELECT operation_id,goal_id,project_id,expected_version,decision_id,repo_common_dir,base_sha,produced_version,active,research_mode,profile_fingerprint FROM epic_research_attempts LIMIT 0",
	}, "invalid epic research schema"); err != nil {
		return fmt.Errorf("%w: %w", ErrIncompatibleLegacyEpicData, err)
	}
	return nil
}

func migrateEpicResearchBinding(ctx context.Context, tx *sql.Tx) error {
	var columns int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('epic_research_attempts')
 WHERE name IN ('research_mode','profile_fingerprint')`).Scan(&columns); err != nil {
		return err
	}
	switch columns {
	case 0:
		if _, err := tx.ExecContext(ctx, `
ALTER TABLE epic_research_attempts ADD COLUMN research_mode TEXT NOT NULL DEFAULT '' CHECK(research_mode IN ('','native','landlock'));
ALTER TABLE epic_research_attempts ADD COLUMN profile_fingerprint TEXT NOT NULL DEFAULT '' CHECK(
 (research_mode = '' AND profile_fingerprint = '') OR
 (research_mode != '' AND length(profile_fingerprint) = 64 AND profile_fingerprint NOT GLOB '*[^0-9a-f]*')
);`); err != nil {
			return err
		}
	case 2:
	default:
		return fmt.Errorf("%w: incomplete epic research binding columns", ErrIncompatibleLegacyEpicData)
	}
	_, err := tx.ExecContext(ctx, "PRAGMA user_version=31")
	return err
}

// migrateLegacyEpicRemoval enforces the fail-closed v34->v35 compatibility gate
// inside the migration transaction before any recovery or scheduling can run,
// archives pre-existing unlinked (request_id, epic_key) channel memberships
// once on upgrade, and advances user_version to 35. It also re-verifies
// compatibility on every v35 open so no bypass path can skip the gate.
func migrateLegacyEpicRemoval(ctx context.Context, tx *sql.Tx, version int) error {
	if err := checkLegacyEpicCompatibilityTx(ctx, tx); err != nil {
		return err
	}
	if version < 35 {
		var preExistingArchive int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
 WHERE name IN ('legacy_request_epic_keys','legacy_request_epic_keys_project_key')`).Scan(&preExistingArchive); err != nil {
			return fmt.Errorf("%w: cannot verify legacy epic archive absence", ErrIncompatibleLegacyEpicData)
		}
		if preExistingArchive != 0 {
			return fmt.Errorf("%w: unexpected legacy epic archive object before v35 upgrade", ErrIncompatibleLegacyEpicData)
		}
		if _, err := tx.ExecContext(ctx, legacyEpicArchiveSchema); err != nil {
			return fmt.Errorf("upgrade legacy epic archive schema: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO legacy_request_epic_keys(request_id,project_id,epic_key)
 SELECT id,project_id,json_extract(record,'$.epic_key')
 FROM work_requests
 WHERE json_type(record,'$.epic_key')='text'
   AND json_extract(record,'$.epic_key')!=''`); err != nil {
			return fmt.Errorf("archive legacy request epic keys: %w", err)
		}
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version=35;"); err != nil {
			return fmt.Errorf("advance schema to v35: %w", err)
		}
	}
	return requireLegacyEpicArchiveSchemaTx(ctx, tx)
}

func requireLegacyEpicSchemaTx(ctx context.Context, tx *sql.Tx, version int) error {
	if err := requireLegacyEpicTablesTx(ctx, tx); err != nil {
		return err
	}
	if err := requireLegacyEpicColumnsTx(ctx, tx); err != nil {
		return err
	}
	if version >= 35 {
		if err := requireLegacyEpicArchiveSchemaTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func requireLegacyEpicTablesTx(ctx context.Context, tx *sql.Tx) error {
	// Require genuine tables (not views or missing tables) for all historical
	// epic, research, and execution tables before inspecting rows or running
	// v34+ historical schema probes.
	var tableCount int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master
 WHERE type='table' AND name IN (
  'work_requests','acp_assignments','acp_turns','request_cards','request_reviews','request_plan_versions',
  'epic_goals','epic_goal_versions','epic_goal_decisions','epic_goal_requests',
  'epic_channel_messages','epic_channel_reads',
  'background_operations','epic_research_attempts'
 )`).Scan(&tableCount); err != nil || tableCount != 14 {
		return fmt.Errorf("%w: damaged or unverifiable legacy epic schema", ErrIncompatibleLegacyEpicData)
	}
	return nil
}

func requireLegacyEpicColumnsTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,record FROM work_requests LIMIT 0",
		"SELECT approved_goal_id,approved_goal_version FROM acp_assignments LIMIT 0",
		"SELECT approved_goal_id,approved_goal_version FROM acp_turns LIMIT 0",
		"SELECT record,submitted_goal_id,submitted_goal_version FROM request_cards LIMIT 0",
		"SELECT record,cards_json,approved_goal_id,approved_goal_version FROM request_reviews LIMIT 0",
		"SELECT record FROM request_plan_versions LIMIT 0",
		"SELECT record FROM epic_goals LIMIT 0",
		"SELECT record FROM epic_goal_versions LIMIT 0",
		"SELECT record FROM epic_goal_decisions LIMIT 0",
		"SELECT request_id FROM epic_goal_requests LIMIT 0",
		"SELECT record FROM epic_channel_messages LIMIT 0",
		"SELECT request_id FROM epic_channel_reads LIMIT 0",
		"SELECT kind FROM background_operations LIMIT 0",
		"SELECT operation_id FROM epic_research_attempts LIMIT 0",
	}, "damaged or unverifiable legacy epic columns"); err != nil {
		return fmt.Errorf("%w: %w", ErrIncompatibleLegacyEpicData, err)
	}
	return nil
}

func requireLegacyEpicArchiveSchemaTx(ctx context.Context, tx *sql.Tx) error {
	var archiveTable int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='legacy_request_epic_keys'").Scan(&archiveTable); err != nil || archiveTable != 1 {
		return fmt.Errorf("%w: invalid legacy epic archive table", ErrIncompatibleLegacyEpicData)
	}
	if err := requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,project_id,epic_key FROM legacy_request_epic_keys LIMIT 0",
	}, "invalid legacy epic archive schema"); err != nil {
		return fmt.Errorf("%w: %w", ErrIncompatibleLegacyEpicData, err)
	}
	return nil
}

func checkLegacyEpicCompatibilityTx(ctx context.Context, tx *sql.Tx) error {
	if err := requireLegacyEpicTablesTx(ctx, tx); err != nil {
		return err
	}
	if err := requireLegacyEpicColumnsTx(ctx, tx); err != nil {
		return err
	}
	if err := checkLegacyEpicJSONRecordsTx(ctx, tx); err != nil {
		return err
	}
	return checkLegacyEpicLinksAndBindingsTx(ctx, tx)
}

func checkLegacyEpicJSONRecordsTx(ctx context.Context, tx *sql.Tx) error {
	if err := checkLegacyEpicJSONShapesTx(ctx, tx); err != nil {
		return err
	}
	return checkLegacyEpicDuplicateJSONKeysTx(ctx, tx)
}

func checkLegacyEpicJSONShapesTx(ctx context.Context, tx *sql.Tx) error {
	// Refuse damaged or wrong-shape JSON records rather than treating them as unlinked.
	var invalidWorkRequests bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM work_requests
 WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object'
)`).Scan(&invalidWorkRequests); err != nil {
		return fmt.Errorf("%w: cannot verify work_requests records", ErrIncompatibleLegacyEpicData)
	}
	if invalidWorkRequests {
		return fmt.Errorf("%w: damaged or unverifiable work_requests records", ErrIncompatibleLegacyEpicData)
	}

	var invalidWorkFields bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM work_requests
 WHERE (json_type(record,'$.epic_key') IS NOT NULL AND json_type(record,'$.epic_key')!='text')
    OR (json_type(record,'$.result') IS NOT NULL AND json_type(record,'$.result') NOT IN ('null','object'))
)`).Scan(&invalidWorkFields); err != nil {
		return fmt.Errorf("%w: cannot verify legacy work_requests fields", ErrIncompatibleLegacyEpicData)
	}
	if invalidWorkFields {
		return fmt.Errorf("%w: damaged or unverifiable epic fields in work_requests", ErrIncompatibleLegacyEpicData)
	}

	var invalidPlanRecords bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM request_plan_versions
 WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object'
)`).Scan(&invalidPlanRecords); err != nil {
		return fmt.Errorf("%w: cannot verify request_plan_versions records", ErrIncompatibleLegacyEpicData)
	}
	if invalidPlanRecords {
		return fmt.Errorf("%w: damaged or unverifiable request_plan_versions records", ErrIncompatibleLegacyEpicData)
	}

	var invalidCardReviewChannelRecords bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM request_cards WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')
 OR EXISTS(SELECT 1 FROM request_reviews WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')
 OR EXISTS(SELECT 1 FROM request_reviews WHERE cards_json IS NULL OR NOT json_valid(cards_json) OR json_type(cards_json)!='array')
 OR EXISTS(SELECT 1 FROM epic_channel_messages WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')`).Scan(&invalidCardReviewChannelRecords); err != nil {
		return fmt.Errorf("%w: cannot verify card, review, or legacy channel JSON records", ErrIncompatibleLegacyEpicData)
	}
	if invalidCardReviewChannelRecords {
		return fmt.Errorf("%w: damaged or unverifiable card, review, or legacy channel JSON records", ErrIncompatibleLegacyEpicData)
	}

	var invalidGoalRecords bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM epic_goals WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')
 OR EXISTS(SELECT 1 FROM epic_goal_versions WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')
 OR EXISTS(SELECT 1 FROM epic_goal_decisions WHERE record IS NULL OR NOT json_valid(record) OR json_type(record)!='object')`).Scan(&invalidGoalRecords); err != nil {
		return fmt.Errorf("%w: cannot verify legacy epic goal records", ErrIncompatibleLegacyEpicData)
	}
	if invalidGoalRecords {
		return fmt.Errorf("%w: damaged or unverifiable legacy epic goal records", ErrIncompatibleLegacyEpicData)
	}

	return nil
}

func checkLegacyEpicDuplicateJSONKeysTx(ctx context.Context, tx *sql.Tx) error {
	// Reject duplicate JSON object keys at any nesting level so SQLite
	// json_extract (first key wins) and Go encoding/json (last key wins) cannot
	// disagree and hide legacy epic bindings or fields.
	for _, col := range []struct {
		name  string
		query string
	}{
		{"work_requests.record", "SELECT record FROM work_requests"},
		{"request_plan_versions.record", "SELECT record FROM request_plan_versions"},
		{"epic_goals.record", "SELECT record FROM epic_goals"},
		{"epic_goal_versions.record", "SELECT record FROM epic_goal_versions"},
		{"epic_goal_decisions.record", "SELECT record FROM epic_goal_decisions"},
	} {
		if err := checkColumnNoDuplicateJSONKeysTx(ctx, tx, col.name, col.query); err != nil {
			return err
		}
	}
	return nil
}

func checkColumnNoDuplicateJSONKeysTx(ctx context.Context, tx *sql.Tx, name, query string) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("%w: cannot inspect %s JSON keys", ErrIncompatibleLegacyEpicData, name)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return fmt.Errorf("%w: cannot read %s JSON record", ErrIncompatibleLegacyEpicData, name)
		}
		if err := checkNoDuplicateJSONKeys(raw); err != nil {
			return fmt.Errorf("%w: invalid or duplicate JSON keys in %s", ErrIncompatibleLegacyEpicData, name)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%w: cannot finish inspecting %s JSON keys", ErrIncompatibleLegacyEpicData, name)
	}
	return nil
}

func checkNoDuplicateJSONKeys(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	if err := checkJSONValueNoDupKeys(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

func checkJSONValueNoDupKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return checkJSONObjectNoDupKeys(dec)
	case '[':
		return checkJSONArrayNoDupKeys(dec)
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func checkJSONObjectNoDupKeys(dec *json.Decoder) error {
	seen := make(map[string]struct{})
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate JSON key %q", key)
		}
		seen[key] = struct{}{}
		if err := checkJSONValueNoDupKeys(dec); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return err
	}
	if endTok != json.Delim('}') {
		return errors.New("expected closing JSON object brace")
	}
	return nil
}

func checkJSONArrayNoDupKeys(dec *json.Decoder) error {
	for dec.More() {
		if err := checkJSONValueNoDupKeys(dec); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return err
	}
	if endTok != json.Delim(']') {
		return errors.New("expected closing JSON array bracket")
	}
	return nil
}

func checkLegacyEpicLinksAndBindingsTx(ctx context.Context, tx *sql.Tx) error {
	// Any row in epic_goal_requests (open, paused, or completed), any row in
	// epic_research_attempts (including completed), any epic_research background
	// operation, or any recorded request binding in epic_goal_versions /
	// epic_goal_decisions blocks upgrade.
	var hasGoalLinks bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM epic_goal_requests)
 OR EXISTS(SELECT 1 FROM epic_research_attempts)
 OR EXISTS(SELECT 1 FROM background_operations WHERE kind='epic_research')
 OR EXISTS(
  SELECT 1 FROM epic_goal_versions
  WHERE json_type(record,'$.requests') IS NOT NULL
    AND (json_type(record,'$.requests')!='array' OR json_array_length(record,'$.requests')>0)
 )
 OR EXISTS(
  SELECT 1 FROM epic_goal_decisions
  WHERE json_type(record,'$.requests') IS NOT NULL
    AND (json_type(record,'$.requests')!='array' OR json_array_length(record,'$.requests')>0)
 )`).Scan(&hasGoalLinks); err != nil {
		return fmt.Errorf("%w: cannot verify legacy epic goal links or research records", ErrIncompatibleLegacyEpicData)
	}
	if hasGoalLinks {
		return fmt.Errorf("%w: database contains legacy epic goal links or epic research records; manual decision required before upgrading", ErrIncompatibleLegacyEpicData)
	}

	// Any request containing epic_work or result.epic_goal_version, or any plan
	// version containing epic_goal_version, blocks upgrade.
	var hasEpicWork bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(
  SELECT 1 FROM work_requests
  WHERE json_type(record,'$.epic_work') IS NOT NULL
     OR json_type(record,'$.result.epic_goal_version') IS NOT NULL
 )
 OR EXISTS(
  SELECT 1 FROM request_plan_versions
  WHERE json_type(record,'$.epic_goal_version') IS NOT NULL
 )`).Scan(&hasEpicWork); err != nil {
		return fmt.Errorf("%w: cannot verify legacy epic_work or plan goal version fields", ErrIncompatibleLegacyEpicData)
	}
	if hasEpicWork {
		return fmt.Errorf("%w: database contains legacy epic_work or epic_goal_version records; manual decision required before upgrading", ErrIncompatibleLegacyEpicData)
	}

	// Any dangling epic goal binding on assignments, turns, cards, or reviews blocks upgrade.
	var hasGoalBindings bool
	if err := tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM acp_assignments WHERE approved_goal_id IS NOT NULL OR approved_goal_version IS NOT NULL)
 OR EXISTS(SELECT 1 FROM acp_turns WHERE approved_goal_id IS NOT NULL OR approved_goal_version IS NOT NULL)
 OR EXISTS(SELECT 1 FROM request_cards WHERE submitted_goal_id IS NOT NULL OR submitted_goal_version IS NOT NULL)
 OR EXISTS(SELECT 1 FROM request_reviews WHERE approved_goal_id IS NOT NULL OR approved_goal_version IS NOT NULL)`).Scan(&hasGoalBindings); err != nil {
		return fmt.Errorf("%w: cannot verify legacy epic goal bindings", ErrIncompatibleLegacyEpicData)
	}
	if hasGoalBindings {
		return fmt.Errorf("%w: database contains legacy epic goal bindings; manual decision required before upgrading", ErrIncompatibleLegacyEpicData)
	}

	return nil
}
