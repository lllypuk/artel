package local

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReadGitDirPointerValidTargets(t *testing.T) {
	base := t.TempDir()

	// 1. Valid relative gitdir pointer.
	relDir := filepath.Join(base, "rel")
	if err := os.MkdirAll(relDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relDir, ".git"), []byte("gitdir: ../real.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotRel, ok := ReadGitDirPointer(relDir)
	if !ok || gotRel != filepath.Join(base, "real.git") {
		t.Fatalf("expected resolved relative gitdir, got (%q, %v)", gotRel, ok)
	}

	// 2. Valid absolute gitdir pointer.
	absDir := filepath.Join(base, "abs")
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wantAbs := filepath.Join(base, "sep-git")
	if err := os.WriteFile(filepath.Join(absDir, ".git"), []byte("gitdir: "+wantAbs+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if gotAbs, ok := ReadGitDirPointer(absDir); !ok || gotAbs != wantAbs {
		t.Fatalf("expected absolute gitdir %q, got (%q, %v)", wantAbs, gotAbs, ok)
	}
}

func TestReadGitDirPointerRejectsSymlinkFIFOAndOversized(t *testing.T) {
	base := t.TempDir()
	wantAbs := filepath.Join(base, "sep-git")
	targetFile := filepath.Join(base, "pointer-src")
	if err := os.WriteFile(targetFile, []byte("gitdir: "+wantAbs+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink .git must be rejected (O_NOFOLLOW).
	symDir := filepath.Join(base, "sym")
	if err := os.MkdirAll(symDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetFile, filepath.Join(symDir, ".git")); err != nil {
		t.Fatal(err)
	}
	if got, ok := ReadGitDirPointer(symDir); ok || got != "" {
		t.Fatalf("symlink .git must be rejected, got (%q, %v)", got, ok)
	}

	// 2. FIFO .git must not block and must be rejected (O_NONBLOCK + IsRegular).
	fifoDir := filepath.Join(base, "fifo")
	if err := os.MkdirAll(fifoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoDir, ".git"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := ReadGitDirPointer(fifoDir); ok || got != "" {
		t.Fatalf("FIFO .git must be rejected without blocking, got (%q, %v)", got, ok)
	}

	// 3. Oversized .git pointer (> 4096 bytes) must be rejected.
	bigDir := filepath.Join(base, "big")
	if err := os.MkdirAll(bigDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oversized := "gitdir: " + wantAbs + "\n" + strings.Repeat("a", maxGitDirPointerBytes+16)
	if err := os.WriteFile(filepath.Join(bigDir, ".git"), []byte(oversized), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := ReadGitDirPointer(bigDir); ok || got != "" {
		t.Fatalf("oversized .git must be rejected, got (%q, %v)", got, ok)
	}
}
