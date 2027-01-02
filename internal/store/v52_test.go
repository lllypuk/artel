package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

type seededV51Stop struct {
	stopID  string
	revID   string
	priorID string
}

func seedSimulatedV51Database(t *testing.T, dbPath, reqID, cardID string) seededV51Stop {
	t.Helper()
	ctx := t.Context()
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	v51StopID := uuid.NewV4().String()
	v51RevID := uuid.NewV4().String()
	v51PriorID := uuid.NewV4().String()
	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	kV1, _ := domain.ComputeFindingCauseKeyV1("internal/legacy.go", "Legacy v1 authz guard missing")
	f1JSON, _ := json.Marshal([]domain.TechOpFinding{{
		Severity: "major", File: "internal/legacy.go", Line: 10,
		Title: "Legacy v1 authz guard missing", Message: "missing check",
	}})
	f2JSON, _ := json.Marshal([]domain.TechOpFinding{{
		Severity: "major", File: "internal/legacy.go", Line: 22,
		Title: "Legacy v1 authz guard missing", Message: "still missing check",
	}})
	matchedJSON, _ := json.Marshal([]domain.CardReviewRepeatFindingMatch{{
		FindingID:      v51RevID + ":f1",
		PriorFindingID: v51PriorID + ":f1",
		File:           "internal/legacy.go",
		Title:          "Legacy v1 authz guard missing",
		CauseKey:       kV1,
	}})
	causeKeysJSON, _ := json.Marshal([]string{kV1})
	if _, err := rawDB.ExecContext(ctx, `
		DROP TABLE IF EXISTS card_rework_cause_links;
		DROP TABLE IF EXISTS card_review_repeat_stops;
		`+v51Schema+`
	`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("prepare v51 schema: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO request_tech_ops(
			id,request_id,card_id,card_version,revision,kind,attempt_no,profile_name,profile_version,
			claim,status,budget_consumed,summary,findings_json,error_code,created_at,started_at,finished_at,updated_at
		) VALUES
			(?,?,?,2,?,'candidate_review',1,'hybrid','1','','failed',1,'v1 failed',?,'review_failed','2027-01-01T00:00:00Z','2027-01-01T00:00:00Z','2027-01-01T00:00:01Z','2027-01-01T00:00:01Z'),
			(?,?,?,4,?,'candidate_review',2,'hybrid','1','','failed',1,'v2 failed',?,'review_failed','2027-01-01T00:01:00Z','2027-01-01T00:01:00Z','2027-01-01T00:01:01Z','2027-01-01T00:01:01Z')
	`,
		v51PriorID, reqID, cardID, sha1, string(f1JSON),
		v51RevID, reqID, cardID, sha2, string(f2JSON),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v51 candidate_review ops: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO card_review_repeat_stops(
			stop_id,request_id,card_id,review_id,prior_review_id,
			result_version,prior_result_version,head_revision,state,fingerprint_version,
			cause_keys_json,cause_summary,matched_findings_json,verified_controls_json,
			gating_count,findings_truncated,next_step,block_event_id,created_at,
			cleared_at,cleared_by,clear_reason
		) VALUES(?,?,?,?,?,2,1,?,'active','v1',?,'legacy v1 stop',?,'[]',1,0,'owner_review_repeat_stop','','2027-01-01T00:01:02Z','','','')
	`,
		v51StopID, reqID, cardID, v51RevID, v51PriorID, sha2, string(causeKeysJSON), string(matchedJSON),
	); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed v51 repeat stop: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `PRAGMA user_version=51`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("set user_version=51: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	return seededV51Stop{stopID: v51StopID, revID: v51RevID, priorID: v51PriorID}
}

func assertV52BrokenDDLRollback(t *testing.T, dbPath string) {
	t.Helper()
	ctx := t.Context()
	origDDL := v52Schema
	v52Schema = origDDL + "\nTHIS IS BROKEN V52 DDL;"
	if bad, openErr := Open(ctx, dbPath); openErr == nil {
		_ = bad.Close()
		v52Schema = origDDL
		t.Fatal("expected broken v52 DDL to fail")
	}
	v52Schema = origDDL

	rawCheck, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawCheck.Close() }()
	var rolledBackVer int
	if err := rawCheck.QueryRowContext(ctx, "PRAGMA user_version").Scan(&rolledBackVer); err != nil || rolledBackVer != 51 {
		t.Fatalf("broken v52 did not roll back cleanly to 51: ver=%d err=%v", rolledBackVer, err)
	}
}

func assertV51HistoricalReviewLineagePreserved(t *testing.T, upgraded *Store, reqID, cardID string, seeded seededV51Stop) {
	t.Helper()
	rvVal, err := upgraded.ReadRequest(t.Context(), RequestTarget{
		Action: "card-review", Actor: domain.RequestOwner, RequestID: reqID, CardID: cardID, ReviewID: seeded.revID,
	}, RequestQuery{})
	if err != nil {
		t.Fatalf("historical v51 card-review GET failed after v52 upgrade: %v", err)
	}
	rv := rvVal.(domain.CardReview)
	if len(rv.Findings) != 1 || rv.Findings[0].Lineage != domain.FindingLineageRepeated ||
		rv.Findings[0].PriorReviewID != seeded.priorID || rv.Findings[0].PriorFindingID != seeded.priorID+":f1" {
		t.Fatalf("historical v51 candidate repeat-stop lost lineage=repeated on v52 read: %+v", rv.Findings)
	}
	if len(rv.CauseGroups) != 1 || rv.CauseGroups[0].Lineage != domain.FindingLineageRepeated ||
		!slices.Contains(rv.CauseGroups[0].PriorFindingIDs, seeded.priorID+":f1") {
		t.Fatalf("historical v51 candidate repeat-stop CauseGroups out of sync with Findings: %+v", rv.CauseGroups)
	}
}

func assertV52UpgradedAndFailClosed(t *testing.T, dbPath, reqID, cardID string, seeded seededV51Stop) {
	t.Helper()
	ctx := t.Context()
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v51->v52: %v", err)
	}
	var ver int
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	tx, err := upgraded.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loadActiveCardReviewRepeatStopTx(ctx, tx, cardID)
	_ = tx.Rollback()
	if err != nil || loaded == nil || loaded.StopID != seeded.stopID || loaded.FingerprintVersion != "v1" || loaded.ClearStrategy != "" {
		t.Fatalf("pre-v52 repeat-stop row failed to survive v52 upgrade: loaded=%+v err=%v", loaded, err)
	}
	assertV51HistoricalReviewLineagePreserved(t, upgraded, reqID, cardID, seeded)
	if _, err := upgraded.db.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM after v52: %v", err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen v52: %v", err)
	}
	if _, err := reopened.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		_ = reopened.Close()
		t.Fatal(err)
	}
	_ = reopened.Close()
	if future, openErr := Open(ctx, dbPath); openErr == nil {
		_ = future.Close()
		t.Fatalf("expected Open to fail closed on schemaVersion+1 (%d)", schemaVersion+1)
	}
}

// Observable failure: upgrading an existing v51 SQLite database containing a
// pre-v52 v1 candidate_review repeat-stop must succeed cleanly without DROP
// TABLE on historical tables, preserve historical lineage=repeated on actual
// single-review GET reads, roll back atomically on broken DDL, survive VACUUM,
// and fail closed on schemaVersion+1.
func TestV51ToV52MigrationAtomicRollbackPreservesV51RepeatStopAndFailClosed(t *testing.T) {
	restore := DisableFreshTemplateForTest()
	defer restore()

	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v52-migrate.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open fresh db: %v", err)
	}
	proj := mustCreateRevmuxProject(t, s, "v52-proj")
	req := createStartedTaskResultRequestWithPolicy(t, s, proj.ID, "V51 repeat stop preserved across v52", domain.RequestReviewPolicyMVP)
	card := mustAddTaskResultCard(t, s, req.ID, "V51 Card", nil, nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	seeded := seedSimulatedV51Database(t, dbPath, req.ID, card.ID)
	assertV52BrokenDDLRollback(t, dbPath)
	assertV52UpgradedAndFailClosed(t, dbPath, req.ID, card.ID, seeded)
}
