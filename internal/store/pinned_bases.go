package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// VerifiedCreateBase carries the live Git HEAD and canonical repository common
// directory resolved under the per-project workspace lock for a new request.
// It is passed through RequestCommitGuard (never mutated into client
// RequestInput) so idempotency receipt hashes depend solely on client input.
type VerifiedCreateBase struct {
	ProjectID     string
	ProjectRoot   string
	BaseRevision  string
	RepoCommonDir string
}

var v43SchemaQueries = []string{
	"SELECT request_id,base_revision,repo_common_dir,created_at FROM request_pinned_bases LIMIT 0",
	"SELECT idempotency_key,project_id,role,request_hash,state,status_code,result_json,started_at,finished_at FROM project_smoke_runs LIMIT 0",
	"SELECT id,request_id,card_id,card_version,claim,attempt_no,idempotency_key,summary,expected_tip,index_tree_oid,tree_oid,target_sha,status,failure_reason,created_at,updated_at FROM candidate_commit_intents LIMIT 0",
	"SELECT request_id,scope_kind,scope_value,profile_name,profile_version,attempt_no,updated_at FROM request_profile_overrides LIMIT 0",
	"SELECT profile_name,profile_version,attempt_no,start_head FROM acp_turns LIMIT 0",
}

func migrateV43(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 43 {
		for _, col := range []struct {
			name, ddl string
		}{
			{"profile_name", "ALTER TABLE acp_turns ADD COLUMN profile_name TEXT"},
			{"profile_version", "ALTER TABLE acp_turns ADD COLUMN profile_version TEXT"},
			{"attempt_no", "ALTER TABLE acp_turns ADD COLUMN attempt_no INTEGER NOT NULL DEFAULT 1 CHECK(attempt_no >= 1)"},
			{"start_head", "ALTER TABLE acp_turns ADD COLUMN start_head TEXT"},
		} {
			ok, err := hasColumn(ctx, tx, "acp_turns", col.name)
			if err != nil {
				return err
			}
			if !ok {
				if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
					return fmt.Errorf("upgrade acp_turns v43 column %s: %w", col.name, err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, v43Schema); err != nil {
			return fmt.Errorf("upgrade closed-loop foundation schema v43: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, v43SchemaQueries, "invalid closed-loop foundation v43 schema")
}

func persistRequestPinnedBaseTx(ctx context.Context, tx *sql.Tx, requestID, baseRevision, repoCommonDir, now string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO request_pinned_bases(request_id,base_revision,repo_common_dir,created_at)
 VALUES(?,?,?,?)`, requestID, baseRevision, repoCommonDir, now)
	return err
}

func loadRequestPinnedBaseTx(ctx context.Context, tx *sql.Tx, requestID string) (baseRev, repoCommonDir string, found bool, err error) {
	hasTableFlag, err := hasTable(ctx, tx, "request_pinned_bases")
	if err != nil || !hasTableFlag {
		return "", "", false, err
	}
	err = tx.QueryRowContext(ctx, `SELECT base_revision, repo_common_dir
 FROM request_pinned_bases WHERE request_id=?`, requestID).Scan(&baseRev, &repoCommonDir)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return baseRev, repoCommonDir, true, nil
}
