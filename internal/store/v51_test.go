package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestV51MigrationAdditiveTableRollbackAndUpgradeFromV50(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "v51-migrate.sqlite")

	s, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateRevmuxProject(t, s, "v51-proj")
	req := createStartedTaskResultRequest(t, s, proj.ID, "V50 existing request preserved across v51")
	card := mustAddTaskResultCard(t, s, req.ID, "Card 1", nil, nil)
	baseSHA := strings.Repeat("a", 40)
	pinReadyCardWorkspaceForTest(t, s, proj, req.ID, card.ID, baseSHA)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing v50 database by removing v51's additive table and setting user_version=50.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `DROP TABLE IF EXISTS card_review_repeat_stops; PRAGMA user_version=50;`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Broken v51 DDL must roll back atomically to v50.
	origDDL := v51Schema
	v51Schema = origDDL + "\nTHIS IS BROKEN V51 DDL;"
	if failed, err := OpenWithoutFreshTemplateForTest(ctx, dbPath); err == nil {
		_ = failed.Close()
		v51Schema = origDDL
		t.Fatal("expected broken v51 DDL to fail")
	}
	v51Schema = origDDL
	checkDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	if err := checkDB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 50 {
		_ = checkDB.Close()
		t.Fatalf("expected rollback to user_version=50, got %d err=%v", ver, err)
	}
	_ = checkDB.Close()

	// Clean upgrade v50 -> v51 preserves existing rows and installs card_review_repeat_stops.
	upgraded, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v50->v51: %v", err)
	}
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	if _, err := upgraded.ReadRequest(ctx, RequestTarget{Action: "card", Actor: domain.RequestOwner, RequestID: req.ID, CardID: card.ID}, RequestQuery{}); err != nil {
		t.Fatalf("existing v50 card lost after v51 upgrade: %v", err)
	}
	if _, err := upgraded.db.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM after v51: %v", err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen and verify fail-closed on schemaVersion+1.
	reopened, err := OpenWithoutFreshTemplateForTest(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen v51: %v", err)
	}
	if _, err := reopened.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	_ = reopened.Close()
	if future, err := OpenWithoutFreshTemplateForTest(ctx, dbPath); err == nil {
		_ = future.Close()
		t.Fatal("expected fail-closed error on future schema version")
	}
	_ = uuid.NewV4()
}
