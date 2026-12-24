package local

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"uuid"
)

func setPrivateFileHooksForTest(t *testing.T, before func(tmpPath, dstPath string), after func(tmpPath, dstPath string) error) {
	t.Helper()
	privateFileHooksMu.Lock()
	prevBefore, prevAfter := beforePrivatePublishHook, afterPrivatePublishHook
	beforePrivatePublishHook, afterPrivatePublishHook = before, after
	privateFileHooksMu.Unlock()
	t.Cleanup(func() {
		privateFileHooksMu.Lock()
		beforePrivatePublishHook, afterPrivatePublishHook = prevBefore, prevAfter
		privateFileHooksMu.Unlock()
	})
}

func assertSingleLinkPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", filepath.Base(path), err)
	}
	if err := privateInfo(info, false); err != nil {
		t.Fatalf("unsafe private file %s: %v", filepath.Base(path), err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink != 1 {
		t.Fatalf("expected single link for %s, got stat=%v ok=%v", filepath.Base(path), stat, ok)
	}
}

func assertNoPrivateTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".artel-") {
			t.Fatalf("unexpected leftover temp file %q", entry.Name())
		}
	}
}

func newTestDaemonRecord(t *testing.T, address, dbID string) DaemonRecord {
	t.Helper()
	record, _, err := NewDaemonTLS(address, dbID)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func assertDaemonRecordUnsafeRejected(t *testing.T, ownerDir string, lock *Lock, record DaemonRecord, kind string) {
	t.Helper()
	if _, err := ReadDaemonRecord(ownerDir); err == nil {
		t.Fatalf("ReadDaemonRecord accepted %s instance.json", kind)
	}
	if err := PublishDaemonRecord(ownerDir, lock, record); err == nil {
		t.Fatalf("PublishDaemonRecord accepted %s instance.json", kind)
	}
}

func TestPublishDaemonRecordInitialAtomicNoExtraLinkAndInterruptRecovery(t *testing.T) {
	ownerDir := OwnerDirectory(t.TempDir())
	lock, err := AcquireOwner(ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	dbID := uuid.NewV4().String()
	record1 := newTestDaemonRecord(t, "127.0.0.1:17331", dbID)
	record2 := newTestDaemonRecord(t, "127.0.0.1:17332", dbID)

	errInterrupted := errors.New("simulated stop after atomic publish before defer/sync")
	hookCalled := false
	setPrivateFileHooksForTest(t, nil, func(tmpPath, dstPath string) error {
		hookCalled = true
		// Check directly after the atomic publish syscall, before deferred
		// cleanup or directory sync. Under os.Link, Nlink would be 2 and
		// tmpPath would still exist here.
		assertSingleLinkPrivateFile(t, dstPath)
		if _, statErr := os.Lstat(tmpPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("temp file %q still present immediately after publish: %v", filepath.Base(tmpPath), statErr)
		}
		assertNoPrivateTempFiles(t, ownerDir)
		return errInterrupted
	})

	if err = PublishDaemonRecord(ownerDir, lock, record1); !errors.Is(err, errInterrupted) {
		t.Fatalf("expected simulated interruption error, got %v", err)
	}
	if !hookCalled {
		t.Fatal("after-publish hook did not run")
	}

	// Clear interruption hook and verify immediate recovery: both clients and the
	// next daemon startup must accept and replace instance.json without Nlink failure.
	setPrivateFileHooksForTest(t, nil, nil)
	got, err := ReadDaemonRecord(ownerDir)
	if err != nil || got != record1 {
		t.Fatalf("ReadDaemonRecord after interruption: got=%+v want=%+v err=%v", got, record1, err)
	}
	if err = PublishDaemonRecord(ownerDir, lock, record2); err != nil {
		t.Fatalf("PublishDaemonRecord recovery after interruption failed: %v", err)
	}
	got, err = ReadDaemonRecord(ownerDir)
	if err != nil || got != record2 {
		t.Fatalf("ReadDaemonRecord after recovery publish: got=%+v want=%+v err=%v", got, record2, err)
	}
	assertSingleLinkPrivateFile(t, filepath.Join(ownerDir, daemonRecordName))
	assertNoPrivateTempFiles(t, ownerDir)
}

func TestPublishDaemonRecordRejectsUnsafeExistingPaths(t *testing.T) {
	ownerDir := OwnerDirectory(t.TempDir())
	lock, err := AcquireOwner(ownerDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.Close() })

	record := newTestDaemonRecord(t, "127.0.0.1:17333", uuid.NewV4().String())
	if err = PublishDaemonRecord(ownerDir, lock, record); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(ownerDir, daemonRecordName)

	extraLink := filepath.Join(ownerDir, "extra.json")
	if err = os.Link(recordPath, extraLink); err != nil {
		t.Fatal(err)
	}
	assertDaemonRecordUnsafeRejected(t, ownerDir, lock, record, "multi-link")
	if err = os.Remove(extraLink); err != nil {
		t.Fatal(err)
	}

	chmodFixture(t, recordPath, 0o644)
	assertDaemonRecordUnsafeRejected(t, ownerDir, lock, record, "0644")

	if err = os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(ownerDir, "decoy.json")
	if err = os.WriteFile(decoy, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(decoy, recordPath); err != nil {
		t.Fatal(err)
	}
	assertDaemonRecordUnsafeRejected(t, ownerDir, lock, record, "symlink")
}

func TestWritePrivateFilePostLstatRegularFileRace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	dst := filepath.Join(dir, "artifact.json")
	existing := []byte("existing-artifact\n")
	var observedTmp string
	setPrivateFileHooksForTest(t, func(tmpPath, dstPath string) {
		observedTmp = tmpPath
		if err := os.WriteFile(dstPath, existing, 0o600); err != nil {
			t.Errorf("inject racing file: %v", err)
		}
	}, nil)

	if err := WritePrivateFile(dst, []byte("new-artifact\n"), false); err == nil {
		t.Fatal("WritePrivateFile overwrote destination created after Lstat")
	}
	if observedTmp == "" {
		t.Fatal("before-publish hook did not run")
	}
	if _, err := os.Lstat(observedTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed race left temp file behind: %v", err)
	}
	got, err := ReadSingleLinkPrivateFile(dst)
	if err != nil || !bytes.Equal(got, existing) {
		t.Fatalf("racing destination modified: got=%q want=%q err=%v", got, existing, err)
	}
	assertNoPrivateTempFiles(t, dir)
}

func TestWritePrivateFilePostLstatDanglingSymlinkRace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	dst := filepath.Join(dir, "policy.toml")
	danglingTarget := filepath.Join(dir, "never-created")
	var observedTmp string
	setPrivateFileHooksForTest(t, func(tmpPath, dstPath string) {
		observedTmp = tmpPath
		if err := os.Symlink(danglingTarget, dstPath); err != nil {
			t.Errorf("inject racing symlink: %v", err)
		}
	}, nil)

	if err := WritePrivateFile(dst, []byte("policy\n"), false); err == nil {
		t.Fatal("WritePrivateFile overwrote symlink created after Lstat")
	}
	if observedTmp == "" {
		t.Fatal("before-publish hook did not run")
	}
	if _, err := os.Lstat(observedTmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed symlink race left temp file behind: %v", err)
	}
	linkTarget, err := os.Readlink(dst)
	if err != nil || linkTarget != danglingTarget {
		t.Fatalf("racing symlink altered: target=%q err=%v", linkTarget, err)
	}
	if _, err := os.Lstat(danglingTarget); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlink target unexpectedly created: %v", err)
	}
	assertNoPrivateTempFiles(t, dir)
}

func TestWritePrivateFileSingleLinkImmediateAndReplace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	dst := filepath.Join(dir, "policy.toml")
	initial := []byte("v1\n")
	updated := []byte("v2\n")

	checked := 0
	var expected []byte
	setPrivateFileHooksForTest(t, nil, func(tmpPath, dstPath string) error {
		checked++
		assertSingleLinkPrivateFile(t, dstPath)
		if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp file still present before defer: %v", err)
		}
		got, err := ReadSingleLinkPrivateFile(dstPath)
		if err != nil || !bytes.Equal(got, expected) {
			t.Fatalf("immediate post-publish read: got=%q want=%q err=%v", got, expected, err)
		}
		return nil
	})

	expected = initial
	if err := WritePrivateFile(dst, initial, false); err != nil {
		t.Fatalf("initial WritePrivateFile: %v", err)
	}
	if err := WritePrivateFile(dst, updated, false); err == nil {
		t.Fatal("WritePrivateFile(replace=false) overwrote existing file")
	}
	expected = updated
	if err := WritePrivateFile(dst, updated, true); err != nil {
		t.Fatalf("replace WritePrivateFile: %v", err)
	}
	if checked != 2 {
		t.Fatalf("expected 2 post-publish hook checks, got %d", checked)
	}
	assertNoPrivateTempFiles(t, dir)
}

func TestWritePrivateFileConcurrentInitialPublication(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "priv")
	dst := filepath.Join(dir, "grant.json")
	const workers = 8
	start := make(chan struct{})
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = WritePrivateFile(dst, fmt.Appendf(nil, "worker-%d\n", idx), false)
		}(i)
	}
	close(start)
	wg.Wait()

	wins, winnerIdx := 0, -1
	for i, err := range errs {
		if err == nil {
			wins++
			winnerIdx = i
		}
	}
	if wins != 1 {
		t.Fatalf("expected exactly 1 winner, got %d (errs=%v)", wins, errs)
	}
	assertSingleLinkPrivateFile(t, dst)
	assertNoPrivateTempFiles(t, dir)
	got, err := ReadSingleLinkPrivateFile(dst)
	want := fmt.Sprintf("worker-%d\n", winnerIdx)
	if err != nil || string(got) != want {
		t.Fatalf("winner content mismatch: got=%q want=%q err=%v", got, want, err)
	}
}

func TestWritePrivateFileRejectsUnsafePaths(t *testing.T) {
	base := t.TempDir()
	unsafeDir := filepath.Join(base, "unsafe")
	if err := os.Mkdir(unsafeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	chmodFixture(t, unsafeDir, 0o755)
	privDir := filepath.Join(base, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(base, "linkdir")
	if err := os.Symlink(privDir, linkDir); err != nil {
		t.Fatal(err)
	}
	realFile := filepath.Join(privDir, "real")
	if err := os.WriteFile(realFile, []byte("real\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(privDir, "linkfile")
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{
		"relative.json",
		privDir + "/./unclean.json",
		filepath.Join(unsafeDir, "a.json"),
		filepath.Join(linkDir, "b.json"),
		linkFile,
	} {
		if err := WritePrivateFile(bad, []byte("x\n"), false); err == nil {
			t.Fatalf("WritePrivateFile(replace=false) accepted %q", bad)
		}
		if err := WritePrivateFile(bad, []byte("x\n"), true); err == nil {
			t.Fatalf("WritePrivateFile(replace=true) accepted %q", bad)
		}
	}
}
