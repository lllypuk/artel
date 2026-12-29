package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"uuid"
)

const storeApplicationID = 1095914546

type freshTemplateState struct {
	mu      sync.Mutex
	enabled bool
	srcPath string
	srcHash string
	loaded  bool
	bytes   []byte
	err     error
}

var freshTemplate freshTemplateState

// EnableFreshTemplateForTest enables cloning a verified blank current-schema
// SQLite image for newly created (O_CREATE|O_EXCL, no sidecars) test databases.
// Production binaries never call this and keep running the full migration path.
func EnableFreshTemplateForTest(templatePath, expectedSHA256 string) {
	freshTemplate.mu.Lock()
	defer freshTemplate.mu.Unlock()
	normalizedHash := strings.ToLower(strings.TrimSpace(expectedSHA256))
	freshTemplate.enabled = true
	if freshTemplate.srcPath != templatePath || freshTemplate.srcHash != normalizedHash {
		freshTemplate.srcPath = templatePath
		freshTemplate.srcHash = normalizedHash
		freshTemplate.loaded = false
		freshTemplate.bytes = nil
		freshTemplate.err = nil
	}
}

// DisableFreshTemplateForTest temporarily suspends blank-template cloning
// without clearing cached template bytes, returning a restore closure.
// Intended only for parity and migration tests.
func DisableFreshTemplateForTest() func() {
	freshTemplate.mu.Lock()
	prevEnabled := freshTemplate.enabled
	prevPath := freshTemplate.srcPath
	prevHash := freshTemplate.srcHash
	prevLoaded := freshTemplate.loaded
	prevBytes := freshTemplate.bytes
	prevErr := freshTemplate.err
	freshTemplate.enabled = false
	freshTemplate.mu.Unlock()
	return func() {
		freshTemplate.mu.Lock()
		freshTemplate.enabled = prevEnabled
		freshTemplate.srcPath = prevPath
		freshTemplate.srcHash = prevHash
		freshTemplate.loaded = prevLoaded
		freshTemplate.bytes = prevBytes
		freshTemplate.err = prevErr
		freshTemplate.mu.Unlock()
	}
}

// OpenWithoutFreshTemplateForTest opens path while explicitly bypassing any
// test blank-database template cache.
func OpenWithoutFreshTemplateForTest(ctx context.Context, path string) (*Store, error) {
	return openSQLiteStore(ctx, path, nil, false)
}

func verifyPrivateParentDir(path string) error {
	parent := filepath.Dir(path)
	// #nosec G703 -- Checking private 0700 ownership of caller-provided test template directory before writing.
	info, err := os.Lstat(parent)
	if err != nil {
		return fmt.Errorf("stat blank template parent dir: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0700 {
		return errors.New("blank template parent directory must be private 0700")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return errors.New("blank template parent directory must be owned by current user")
	}
	return nil
}

// WriteBlankTemplateForTest creates a fresh database via the full uncached
// v0->current migration path, checkpoints and switches it to DELETE journal
// mode, verifies integrity and foreign keys, and publishes the 0600 template
// file to outPath via fail-if-exists link inside a private 0700 directory.
func WriteBlankTemplateForTest(ctx context.Context, outPath string) (string, error) {
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return "", err
	}
	if err := verifyPrivateParentDir(absOut); err != nil {
		return "", err
	}
	// #nosec G703 -- Checked parent dir is private 0700 UID-owned; preflight fail-if-exists check before build.
	if _, err := os.Lstat(absOut); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return "", errors.New("blank template destination already exists")
		}
		return "", err
	}
	data, err := buildFreshTemplateBytes(ctx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])

	tmp, err := os.CreateTemp(filepath.Dir(absOut), ".artel-blank-tpl-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath) // #nosec G703 -- Private temp file created by os.CreateTemp in this function.
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	// Fail-if-exists publish: os.Link refuses to overwrite any existing destination.
	// #nosec G703 -- Verified private 0700 UID-owned parent directory and fail-if-exists link.
	if err := os.Link(tmpPath, absOut); err != nil {
		return "", fmt.Errorf("publish blank template fail-if-exists: %w", err)
	}
	return digest, nil
}

func isFreshTemplateEnabled() bool {
	freshTemplate.mu.Lock()
	enabled := freshTemplate.enabled
	freshTemplate.mu.Unlock()
	return enabled
}

func populateFreshTemplateFile(ctx context.Context, absolute string) error {
	data, err := loadFreshTemplateBytes(ctx)
	if err != nil {
		return err
	}
	// #nosec G304 -- File was just created exclusively with O_CREATE|O_EXCL at mode 0600.
	f, err := os.OpenFile(absolute, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("write fresh database template: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write fresh database template: %w", err)
	}
	return f.Close()
}

func loadFreshTemplateBytes(ctx context.Context) ([]byte, error) {
	freshTemplate.mu.Lock()
	if freshTemplate.loaded {
		data, err := freshTemplate.bytes, freshTemplate.err
		freshTemplate.mu.Unlock()
		return data, err
	}
	srcPath := freshTemplate.srcPath
	srcHash := freshTemplate.srcHash
	freshTemplate.mu.Unlock()

	var data []byte
	var err error
	if srcPath != "" {
		data, err = readTrustedTemplateFile(ctx, srcPath, srcHash)
	} else {
		data, err = buildFreshTemplateBytes(ctx)
	}

	callerCanceled := ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	freshTemplate.mu.Lock()
	sameConfig := freshTemplate.srcPath == srcPath && freshTemplate.srcHash == srcHash
	if !freshTemplate.loaded && sameConfig && !callerCanceled {
		freshTemplate.bytes = data
		freshTemplate.err = err
		freshTemplate.loaded = true
	}
	if freshTemplate.loaded && sameConfig {
		outData, outErr := freshTemplate.bytes, freshTemplate.err
		freshTemplate.mu.Unlock()
		return outData, outErr
	}
	freshTemplate.mu.Unlock()
	return data, err
}

func readTrustedTemplateFile(ctx context.Context, path, expectedSHA256 string) ([]byte, error) {
	if expectedSHA256 == "" || len(expectedSHA256) != 64 {
		return nil, errors.New("blank database template missing sha256 pin")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("stat blank database template: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return nil, errors.New("unsafe blank database template permissions")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 || int(stat.Uid) != os.Getuid() {
		return nil, errors.New("unsafe blank database template ownership or links")
	}
	// #nosec G304 -- Path verified as UID-owned 0600 single-link regular file and pinned by SHA-256.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read blank database template: %w", err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != expectedSHA256 {
		return nil, errors.New("blank database template sha256 mismatch")
	}
	if err := verifyBlankTemplateImage(ctx, data); err != nil {
		return nil, err
	}
	return data, nil
}

func buildFreshTemplateBytes(ctx context.Context) ([]byte, error) {
	dir, err := os.MkdirTemp("", "artel-store-tpl-*")
	if err != nil {
		return nil, fmt.Errorf("create blank template dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	tplPath := filepath.Join(dir, "blank.sqlite")
	s, err := openSQLiteStore(ctx, tplPath, nil, false)
	if err != nil {
		return nil, fmt.Errorf("initialize blank template database: %w", err)
	}
	if err := finalizeBlankTemplateDB(ctx, s.db); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.Close(); err != nil {
		return nil, fmt.Errorf("close blank template database: %w", err)
	}
	// #nosec G304 -- Private temp directory created by os.MkdirTemp above.
	data, err := os.ReadFile(tplPath)
	if err != nil {
		return nil, fmt.Errorf("read blank template database: %w", err)
	}
	return data, nil
}

func finalizeBlankTemplateDB(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return fmt.Errorf("switch blank template to delete journal mode: %w", err)
	}
	if mode != "delete" {
		return fmt.Errorf("switch blank template to delete journal mode: got %q", mode)
	}
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return fmt.Errorf("blank template integrity_check: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("blank template integrity_check failed: %q", check)
	}
	fkRows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("blank template foreign_key_check: %w", err)
	}
	defer func() { _ = fkRows.Close() }()
	if fkRows.Next() {
		return errors.New("blank template failed foreign_key_check")
	}
	if err := fkRows.Err(); err != nil {
		return fmt.Errorf("blank template foreign_key_check rows: %w", err)
	}
	return nil
}

func verifyBlankTemplateImage(ctx context.Context, data []byte) error {
	dir, err := os.MkdirTemp("", "artel-store-tpl-verify-*")
	if err != nil {
		return fmt.Errorf("create blank template verify dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	verifyPath := filepath.Join(dir, "verify.sqlite")
	// #nosec G703 -- Private temp directory created by os.MkdirTemp immediately above.
	if err := os.WriteFile(verifyPath, data, 0600); err != nil {
		return fmt.Errorf("write blank template verify image: %w", err)
	}
	uri := url.URL{Scheme: "file", Path: verifyPath}
	query := uri.Query()
	query.Add("_pragma", "foreign_keys(1)")
	uri.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return fmt.Errorf("open blank template verify image: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	var ver, appID int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		return fmt.Errorf("read blank template user_version: %w", err)
	}
	if ver != schemaVersion {
		return fmt.Errorf("blank template user_version=%d want %d", ver, schemaVersion)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return fmt.Errorf("read blank template application_id: %w", err)
	}
	if appID != storeApplicationID {
		return fmt.Errorf("blank template application_id=%d want %d", appID, storeApplicationID)
	}
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return fmt.Errorf("read blank template integrity_check: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("blank template integrity_check=%q", check)
	}
	return nil
}

func (s *Store) initClonedFreshDB(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fresh template init: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var ver, appID int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		return fmt.Errorf("read cloned template user_version: %w", err)
	}
	if ver != schemaVersion {
		return fmt.Errorf("unexpected cloned template schema version %d", ver)
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return fmt.Errorf("read cloned template application_id: %w", err)
	}
	if appID != storeApplicationID {
		return errors.New("unrecognized cloned database application")
	}
	res, err := tx.ExecContext(ctx, "UPDATE metadata SET instance_id=? WHERE id=1", uuid.NewV4().String())
	if err != nil {
		return fmt.Errorf("rotate fresh database instance_id: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("read rotated fresh database rows affected: %w", err)
	}
	if affected != 1 {
		return fmt.Errorf("rotate fresh database instance_id affected %d rows, want 1", affected)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fresh template init: %w", err)
	}
	return nil
}
