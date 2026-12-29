package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"uuid"
)

func init() {
	EnableFreshTemplateForTest(
		os.Getenv("ARTEL_TEST_BLANK_DB"),
		os.Getenv("ARTEL_TEST_BLANK_DB_SHA256"),
	)
}

// TestWriteBlankTemplateForRunner is invoked by scripts/run-go-tests once per
// run (when ARTEL_GENERATE_BLANK_DB is set) to produce a verified blank schema
// template in the runner's private temporary directory.
func TestWriteBlankTemplateForRunner(t *testing.T) {
	outPath := strings.TrimSpace(os.Getenv("ARTEL_GENERATE_BLANK_DB"))
	if outPath == "" {
		return
	}
	digest, err := WriteBlankTemplateForTest(t.Context(), outPath)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("ARTEL_BLANK_DB_SHA256=%s\n", digest)
}

func dumpSchemaMaster(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT type, name, tbl_name, coalesce(sql, '')
		FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%'
		ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var kind, name, tbl, ddl string
		if err := rows.Scan(&kind, &name, &tbl, &ddl); err != nil {
			t.Fatal(err)
		}
		out = append(out, kind+"|"+name+"|"+tbl+"|"+ddl)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func dumpTableCounts(t *testing.T, db *sql.DB) map[string]int {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `
		SELECT name FROM sqlite_master
		WHERE type='table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int, len(tables))
	for _, tbl := range tables {
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM "`+tbl+`"`).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		counts[tbl] = n
	}
	return counts
}

func assertDBPragmasAndIntegrity(t *testing.T, s *Store, dbPath string) {
	t.Helper()
	for _, pair := range []struct {
		name string
		want int
	}{
		{"foreign_keys", 1},
		{"busy_timeout", 5000},
		{"synchronous", 2},
		{"user_version", schemaVersion},
		{"application_id", storeApplicationID},
	} {
		var got int
		if err := s.db.QueryRowContext(t.Context(), "PRAGMA "+pair.name).Scan(&got); err != nil {
			t.Fatalf("PRAGMA %s: %v", pair.name, err)
		}
		if got != pair.want {
			t.Fatalf("PRAGMA %s=%d want %d", pair.name, got, pair.want)
		}
	}
	var mode string
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode=%q err=%v", mode, err)
	}
	var check string
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check=%q err=%v", check, err)
	}
	fkRows, err := s.db.QueryContext(t.Context(), "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fkRows.Close() }()
	if fkRows.Next() {
		t.Fatal("foreign_key_check returned violation")
	}
	info, err := os.Lstat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		t.Fatalf("unexpected db file mode: %v", info.Mode())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		t.Fatalf("expected single-link database file, got %+v", info.Sys())
	}
}

func mustSnapshotInstanceID(t *testing.T, s *Store) string {
	t.Helper()
	snap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := uuid.Parse(snap.InstanceID); err != nil {
		t.Fatalf("invalid instance_id %q: %v", snap.InstanceID, err)
	}
	return snap.InstanceID
}

func assertClonedIsolationAndReopen(t *testing.T, dir, tplPath string, cloneA *Store, cloneAPath, idA string, cloneB *Store) {
	t.Helper()
	seed(t, cloneA)
	snapBAfter, err := cloneB.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(snapBAfter.Projects) != 0 {
		t.Fatalf("clone B observed writes from clone A: %+v", snapBAfter.Projects)
	}
	if err := cloneA.Close(); err != nil {
		t.Fatal(err)
	}
	reopenedA, err := Open(t.Context(), cloneAPath)
	if err != nil {
		t.Fatalf("reopen clone A failed: %v", err)
	}
	defer func() { _ = reopenedA.Close() }()
	snapAReopened, err := reopenedA.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snapAReopened.InstanceID != idA || len(snapAReopened.Projects) != 1 {
		t.Fatalf("reopened clone A lost identity or state: got %+v want id=%s", snapAReopened, idA)
	}

	// Pre-existing empty file must bypass template cloning (O_EXCL sees ErrExist) and run real migration.
	preexisting := filepath.Join(dir, "preexisting-empty.sqlite")
	if err := os.WriteFile(preexisting, nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Even with a broken template pin, a pre-existing file must not consult the template.
	EnableFreshTemplateForTest(tplPath, strings.Repeat("f", 64))
	preStore, err := Open(context.Background(), preexisting)
	if err != nil {
		t.Fatalf("pre-existing empty file unexpectedly consulted template: %v", err)
	}
	defer func() { _ = preStore.Close() }()
	assertDBPragmasAndIntegrity(t, preStore, preexisting)
}

func TestFreshDatabaseTemplateMatchesFullMigration(t *testing.T) {
	dir := t.TempDir()
	fullPath := filepath.Join(dir, "full.sqlite")
	fullStore, err := OpenWithoutFreshTemplateForTest(t.Context(), fullPath)
	if err != nil {
		t.Fatalf("full uncached open failed: %v", err)
	}
	defer func() { _ = fullStore.Close() }()
	assertDBPragmasAndIntegrity(t, fullStore, fullPath)

	privDir := filepath.Join(dir, "priv")
	if err := os.Mkdir(privDir, 0700); err != nil {
		t.Fatal(err)
	}
	tplPath := filepath.Join(privDir, "blank.sqlite")
	digest, err := WriteBlankTemplateForTest(t.Context(), tplPath)
	if err != nil {
		t.Fatalf("WriteBlankTemplateForTest failed: %v", err)
	}
	// Writing to an already-existing sentinel path must fail closed without overwriting.
	sentinelPath := filepath.Join(privDir, "sentinel.sqlite")
	if err := os.WriteFile(sentinelPath, []byte("keep-sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBlankTemplateForTest(t.Context(), sentinelPath); err == nil {
		t.Fatal("expected WriteBlankTemplateForTest to refuse existing destination")
	}
	// #nosec G304 -- Reading test-owned sentinel inside t.TempDir().
	if raw, err := os.ReadFile(sentinelPath); err != nil || string(raw) != "keep-sentinel" {
		t.Fatalf("sentinel file altered: err=%v raw=%q", err, string(raw))
	}
	// Non-0700 parent directory must also be refused fail-closed.
	openDir := filepath.Join(dir, "open-dir")
	// #nosec G301,G302 -- Negative test intentionally creates a group-readable 0750 directory to verify refusal.
	if err := os.Mkdir(openDir, 0750); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Ensure 0750 mode regardless of process umask for negative refusal check.
	if err := os.Chmod(openDir, 0750); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteBlankTemplateForTest(t.Context(), filepath.Join(openDir, "bad.sqlite")); err == nil {
		t.Fatal("expected WriteBlankTemplateForTest to refuse non-0700 parent dir")
	}
	restore := DisableFreshTemplateForTest()
	defer restore()

	EnableFreshTemplateForTest(tplPath, strings.Repeat("0", 64))
	tamperedPath := filepath.Join(dir, "tampered.sqlite")
	if _, err := Open(t.Context(), tamperedPath); err == nil {
		t.Fatal("expected sha256 mismatch to fail closed")
	}
	if _, err := os.Lstat(tamperedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed template population left behind %s: %v", tamperedPath, err)
	}
	if _, err := Open(t.Context(), tamperedPath); err == nil {
		t.Fatal("retry on failed template path must still fail closed instead of migrating empty file")
	}

	EnableFreshTemplateForTest(tplPath, digest)
	cloneAPath := filepath.Join(dir, "clone-a.sqlite")
	cloneA, err := Open(t.Context(), cloneAPath)
	if err != nil {
		t.Fatalf("cloned open A failed: %v", err)
	}
	assertDBPragmasAndIntegrity(t, cloneA, cloneAPath)

	cloneBPath := filepath.Join(dir, "clone-b.sqlite")
	cloneB, err := Open(t.Context(), cloneBPath)
	if err != nil {
		t.Fatalf("cloned open B failed: %v", err)
	}
	defer func() { _ = cloneB.Close() }()
	assertDBPragmasAndIntegrity(t, cloneB, cloneBPath)

	if !reflect.DeepEqual(dumpSchemaMaster(t, fullStore.db), dumpSchemaMaster(t, cloneA.db)) {
		t.Fatal("cloned template sqlite_master diverged from full v0->current migration")
	}
	if !reflect.DeepEqual(dumpTableCounts(t, fullStore.db), dumpTableCounts(t, cloneA.db)) {
		t.Fatal("cloned template table row counts diverged from full migration")
	}

	idFull := mustSnapshotInstanceID(t, fullStore)
	idA := mustSnapshotInstanceID(t, cloneA)
	idB := mustSnapshotInstanceID(t, cloneB)
	if idA == idB || idA == idFull {
		t.Fatalf("cloned databases reused instance_id: full=%s a=%s b=%s", idFull, idA, idB)
	}
	assertClonedIsolationAndReopen(t, dir, tplPath, cloneA, cloneAPath, idA, cloneB)
}
