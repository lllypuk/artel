package worktree

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeActivityFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func seedActivityRepo(t *testing.T) (*gitFixture, VerifiedWorkspace) {
	t.Helper()
	f := newGitFixture(t)
	writeActivityFile(t, f.repo, "base.txt", "initial\n")
	writeActivityFile(t, f.repo, "to_delete.txt", "bye\n")
	writeActivityFile(t, f.repo, ".gitignore", "*.ignored\n")
	f.git(f.repo, "add", "base.txt", "to_delete.txt", ".gitignore")
	f.git(f.repo, "commit", "-q", "-m", "initial")

	reqID := f.createRequest(f.project, "Observe files")
	verified, err := f.manager.Prepare(t.Context(), reqID, f.repo)
	if err != nil {
		t.Fatal(err)
	}
	return f, verified
}

func captureIndexFingerprint(t *testing.T, adminGitDir string) (data []byte, mtime time.Time, ino uint64) {
	t.Helper()
	idxPath := filepath.Join(adminGitDir, "index")
	info, err := os.Lstat(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Test reads its own temporary Git index file.
	raw, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("missing Stat_t for index")
	}
	return raw, info.ModTime(), st.Ino
}

func assertIndexUnchanged(t *testing.T, adminGitDir string, wantData []byte, wantMTime time.Time, wantIno uint64) {
	t.Helper()
	gotData, gotMTime, gotIno := captureIndexFingerprint(t, adminGitDir)
	if !bytes.Equal(gotData, wantData) || !gotMTime.Equal(wantMTime) || gotIno != wantIno {
		t.Fatalf("git index mutated during ObserveActivity: bytesEqual=%v mtime=%v->%v ino=%d->%d",
			bytes.Equal(gotData, wantData), wantMTime, gotMTime, wantIno, gotIno)
	}
}

func TestObserveActivityChangesRevertIgnoreAndIndexImmutability(t *testing.T) {
	f, verified := seedActivityRepo(t)
	wt := verified.Binding.WorktreePath
	ctx := t.Context()

	// Clean worktree at pinned base -> empty files, complete.
	idxBytes, idxMTime, idxIno := captureIndexFingerprint(t, verified.Binding.Identity.AdminGitDir)
	clean, err := f.manager.ObserveActivity(ctx, verified.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(clean.Files) != 0 || clean.Incomplete || clean.Truncated || clean.Hidden {
		t.Fatalf("expected empty clean activity, got %+v", clean)
	}
	assertIndexUnchanged(t, verified.Binding.Identity.AdminGitDir, idxBytes, idxMTime, idxIno)

	// 1. Committed change + 2. Staged change + 3. Unstaged edit + 4. Untracked non-ignored + 5. Ignored + 6. Deleted tracked.
	writeActivityFile(t, wt, "committed.go", "package p\n")
	f.git(wt, "add", "committed.go")
	f.git(wt, "commit", "-q", "-m", "add committed")
	writeActivityFile(t, wt, "staged.go", "package p\n")
	f.git(wt, "add", "staged.go")
	// Modify base.txt on disk (unstaged) and also create untracked + ignored + deleted tracked.
	writeActivityFile(t, wt, "base.txt", "modified on disk\n")
	writeActivityFile(t, wt, "untracked.go", "package p\n")
	writeActivityFile(t, wt, "skip.ignored", "ignored content\n")
	if err := os.Remove(filepath.Join(wt, "to_delete.txt")); err != nil {
		t.Fatal(err)
	}

	idxBytes, idxMTime, idxIno = captureIndexFingerprint(t, verified.Binding.Identity.AdminGitDir)
	act, err := f.manager.ObserveActivity(ctx, verified.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"base.txt", "committed.go", "staged.go", "to_delete.txt", "untracked.go"}
	if !slices.Equal(act.Files, want) || act.Incomplete || act.Truncated || act.Hidden {
		t.Fatalf("files=%v (incomplete=%v), want %v", act.Files, act.Incomplete, want)
	}
	assertIndexUnchanged(t, verified.Binding.Identity.AdminGitDir, idxBytes, idxMTime, idxIno)
	// Confirm worktree file content was untouched.
	// #nosec G304 -- Test reads its own temporary file.
	if raw, err := os.ReadFile(filepath.Join(wt, "base.txt")); err != nil || string(raw) != "modified on disk\n" {
		t.Fatalf("worktree file altered: %q %v", raw, err)
	}

	// Revert all changes back to pinned base -> every path disappears.
	writeActivityFile(t, wt, "base.txt", "initial\n")
	f.git(wt, "reset", "-q", "--hard", verified.Binding.BaseRevision)
	if err := os.Remove(filepath.Join(wt, "untracked.go")); err != nil {
		t.Fatal(err)
	}
	reverted, err := f.manager.ObserveActivity(ctx, verified.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(reverted.Files) != 0 || reverted.Incomplete {
		t.Fatalf("expected reverted paths to disappear, got %+v", reverted)
	}
}

func TestObserveActivityFiltersSensitiveSpecialAndTruncates(t *testing.T) {
	// Unit checks for unsafe, sensitive, control, and bidi path filtering.
	unsafeCases := []string{
		"",
		"/etc/passwd",
		"../escape.go",
		"a/../b.go",
		`dir\file.go`,
		".git/config",
		"sub/.git/HEAD",
		".env",
		".env.local",
		"config/prod.env",
		"certs/server.key",
		"certs/tls.pem",
		"certs/auth.key.bak",
		"keys/id_rsa",
		"keys/id_ed25519.pub",
		"auth_token.txt",
		"accessToken.json",
		"app_secrets.yaml",
		"mysecret.txt",
		"db/credentials.json",
		"bad\nname.go",
		"esc\x1bname.go",
		"trojan\u202ego.txt",
		"bidi\u2066file.go",
	}
	for _, p := range unsafeCases {
		if isSafeActivityPath(p) {
			t.Fatalf("expected path %q to be rejected as unsafe/sensitive", p)
		}
	}
	for _, safe := range []string{"internal/tui/kanban.go", "cmd/arteld/main.go", "docs/tui.md", "tokenizer.go", "roles.go"} {
		if !isSafeActivityPath(safe) {
			t.Fatalf("expected normal path %q to be allowed", safe)
		}
	}

	// Hidden-only change in real worktree must still mark Incomplete=true, Hidden=true with empty Files.
	f, verified := seedActivityRepo(t)
	wt := verified.Binding.WorktreePath
	writeActivityFile(t, wt, ".env.local", "API_KEY=super-secret\n")
	writeActivityFile(t, wt, "bidi\u202e.txt", "trojan\n")
	actHidden, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(actHidden.Files) != 0 || !actHidden.Hidden || !actHidden.Incomplete || actHidden.Truncated {
		t.Fatalf("expected hidden-only snapshot to report Incomplete=true, Hidden=true with empty files, got %+v", actHidden)
	}

	// Path count truncation with MaxPaths=2 over 4 safe files.
	for _, name := range []string{"d.go", "a.go", "c.go", "b.go"} {
		writeActivityFile(t, wt, name, "package p\n")
	}
	actTrunc, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{MaxPaths: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(actTrunc.Files, []string{"a.go", "b.go"}) || !actTrunc.Truncated || !actTrunc.Hidden || !actTrunc.Incomplete {
		t.Fatalf("expected sorted truncated files [a.go b.go] with Truncated=true Hidden=true, got %+v", actTrunc)
	}
}

func TestObserveActivitySecurityHardeningAndDrift(t *testing.T) {
	t.Run("fsmonitor never runs and snapshot succeeds", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		marker := filepath.Join(t.TempDir(), "fsmonitor-ran")
		f.git(f.repo, "config", "core.fsmonitor", "touch "+marker)
		writeActivityFile(t, wt, "changed.go", "package p\n")

		act, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
		if err != nil {
			t.Fatalf("expected ObserveActivity to succeed with fsmonitor disabled, got %v", err)
		}
		if !slices.Equal(act.Files, []string{"changed.go"}) {
			t.Fatalf("unexpected files: %v", act.Files)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("fsmonitor marker was created: err=%v", err)
		}
	})

	t.Run("filter.clean never runs and fails closed", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		marker := filepath.Join(t.TempDir(), "filter-clean-ran")
		f.git(f.repo, "config", "filter.evil.clean", "touch "+marker)
		writeActivityFile(t, wt, ".gitattributes", "*.txt filter=evil\n")
		writeActivityFile(t, wt, "base.txt", "trigger clean\n")

		_, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
		if !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter, got %v", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("filter.clean marker was created: err=%v", statErr)
		}
	})

	t.Run("stream byte limit fails closed and never treats interruption as success", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		for i := range 20 {
			writeActivityFile(t, wt, "file_"+strings.Repeat("x", 20)+"_"+string(rune('a'+i))+".go", "package p\n")
		}
		_, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{MaxBytes: 32})
		if !errors.Is(err, ErrActivityOutputLimit) {
			t.Fatalf("expected ErrActivityOutputLimit, got %v", err)
		}
	})

	t.Run("concurrent commit retries cleanly to coherent head", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		writeActivityFile(t, wt, "first.go", "package p\n")
		var committedHead string
		act, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{
			AfterReadHook: func() {
				writeActivityFile(t, wt, "concurrent_commit.go", "package p\n")
				f.git(wt, "add", "concurrent_commit.go")
				f.git(wt, "commit", "-q", "-m", "concurrent commit")
				committedHead = f.git(wt, "rev-parse", "HEAD")
			},
		})
		if err != nil {
			t.Fatalf("expected concurrent commit to retry cleanly, got %v", err)
		}
		if act.HeadRevision != committedHead || !slices.Equal(act.Files, []string{"concurrent_commit.go", "first.go"}) {
			t.Fatalf("expected coherent post-commit snapshot at %s, got %+v", committedHead, act)
		}
	})

	t.Run("worktree replacement detected during read", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		_, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{
			AfterReadHook: func() {
				backup := wt + ".bak"
				if rErr := os.Rename(wt, backup); rErr != nil {
					t.Errorf("rename wt: %v", rErr)
					return
				}
				if mErr := os.Mkdir(wt, 0o700); mErr != nil {
					t.Errorf("mkdir fake wt: %v", mErr)
				}
			},
		})
		if !errors.Is(err, ErrWorkspaceReplaced) {
			t.Fatalf("expected ErrWorkspaceReplaced on tampered worktree, got %v", err)
		}
	})

	t.Run("canceled context fails closed", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := f.manager.ObserveActivity(ctx, verified.Binding, ActivityOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestObserveActivityEnvVariantsAndSubmoduleSafety(t *testing.T) {
	t.Run("env prefix variants hidden", func(t *testing.T) {
		f, verified := seedActivityRepo(t)
		wt := verified.Binding.WorktreePath
		for _, name := range []string{".envrc", ".env-backup", ".env~", "sub/.ENVRC"} {
			writeActivityFile(t, wt, name, "SECRET=1\n")
		}
		act, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(act.Files) != 0 || !act.Hidden || !act.Incomplete {
			t.Fatalf("expected all .env* variants hidden with incomplete=true, got %+v", act)
		}
	})

	t.Run("initialized submodule never executes nested filter and reports gitlink changes with incomplete", func(t *testing.T) {
		f := newGitFixture(t)
		subOrigin := t.TempDir()
		f.git(subOrigin, "init", "-q")
		writeActivityFile(t, subOrigin, "sub.txt", "v1\n")
		f.git(subOrigin, "add", "sub.txt")
		f.git(subOrigin, "commit", "-q", "-m", "sub v1")

		writeActivityFile(t, f.repo, "base.txt", "initial\n")
		f.git(f.repo, "add", "base.txt")
		f.git(f.repo, "commit", "-q", "-m", "base")
		f.git(f.repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subOrigin, "deps/sub")
		f.git(f.repo, "commit", "-q", "-m", "add submodule")

		reqID := f.createRequest(f.project, "Submodule safety")
		verified, err := f.manager.Prepare(t.Context(), reqID, f.repo)
		if err != nil {
			t.Fatal(err)
		}
		wt := verified.Binding.WorktreePath
		f.git(wt, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "-q")

		// Install a local filter.clean inside the submodule checkout with a marker file.
		marker := filepath.Join(t.TempDir(), "sub-filter-ran")
		subWT := filepath.Join(wt, "deps", "sub")
		f.git(subWT, "config", "filter.evil.clean", "sh -c 'echo ran >> \""+marker+"\"; cat'")
		writeActivityFile(t, subWT, ".gitattributes", "*.txt filter=evil\n")
		writeActivityFile(t, subWT, "sub.txt", "dirty inside submodule\n")

		// ObserveActivity must NOT enter the submodule or run filter.clean, and must mark Incomplete=true.
		act, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
		if err != nil {
			t.Fatalf("ObserveActivity with initialized submodule failed: %v", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("nested submodule filter.clean executed during ObserveActivity (marker err=%v)", statErr)
		}
		if !act.Incomplete {
			t.Fatalf("expected Incomplete=true when initialized submodule is present, got %+v", act)
		}

		// Commit a new revision inside the submodule and stage the gitlink update in parent -> gitlink path is visible.
		writeActivityFile(t, subOrigin, "sub.txt", "v2\n")
		f.git(subOrigin, "add", "sub.txt")
		f.git(subOrigin, "commit", "-q", "-m", "sub v2")
		f.git(subWT, "reset", "-q", "--hard")
		_ = os.Remove(filepath.Join(subWT, ".gitattributes"))
		f.git(subWT, "-c", "protocol.file.allow=always", "fetch", "-q", "origin")
		f.git(subWT, "checkout", "-q", "FETCH_HEAD")
		f.git(wt, "add", "deps/sub")

		act2, err := f.manager.ObserveActivity(t.Context(), verified.Binding, ActivityOptions{})
		if err != nil {
			t.Fatalf("ObserveActivity after gitlink bump failed: %v", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("nested submodule filter.clean executed after gitlink bump")
		}
		if !slices.Contains(act2.Files, "deps/sub") || !act2.Incomplete {
			t.Fatalf("expected gitlink path deps/sub with Incomplete=true, got %+v", act2)
		}
	})
}

// Observable failure: the handoff start and finish checks could accept a dirty
// or substituted worktree, miss staged-but-reverted changes, run Git filters or
// fsmonitor, update the index, recreate a lost worktree, or trust a HEAD that
// changed during the read.
func TestHandoffRecoveryCleanWorkspaceProof(t *testing.T) {
	f, base := seedActivityRepo(t)
	idxBytes, idxMTime, idxIno := captureIndexFingerprint(t, base.Binding.Identity.AdminGitDir)
	verified, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if verified.HeadRevision != base.HeadRevision || verified.BranchRevision != base.HeadRevision || verified.Binding.Branch != base.Binding.Branch {
		t.Fatalf("unexpected verified clean state: %+v", verified)
	}
	assertIndexUnchanged(t, base.Binding.Identity.AdminGitDir, idxBytes, idxMTime, idxIno)

	for _, tc := range cleanProofMutationCases() {
		t.Run(tc.name, func(t *testing.T) { assertHandoffCleanMutationCase(t, tc.mutate, tc.want) })
	}
	t.Run("ignored file does not dirty clean proof", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		writeActivityFile(t, base.Binding.WorktreePath, "skip.ignored", "ignored\n")
		if _, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{}); err != nil {
			t.Fatalf("ignored file must not block clean proof: %v", err)
		}
	})
	t.Run("committed clean change advances verified head", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		wt := base.Binding.WorktreePath
		writeActivityFile(t, wt, "committed.go", "package p\n")
		f.git(wt, "add", "committed.go")
		f.git(wt, "commit", "-q", "-m", "committed change")
		head := f.git(wt, "rev-parse", "HEAD")
		verified, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if verified.HeadRevision != head || verified.BranchRevision != head {
			t.Fatalf("verified head = %+v, want %s", verified, head)
		}
	})
}

type cleanProofMutationCase struct {
	name   string
	mutate func(t *testing.T, f *gitFixture, base VerifiedWorkspace)
	want   error
}

func cleanProofMutationCases() []cleanProofMutationCase {
	return []cleanProofMutationCase{
		{"unstaged edit", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			writeActivityFile(t, base.Binding.WorktreePath, "base.txt", "changed on disk\n")
		}, ErrWorktreeDirty},
		{"staged new file", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			writeActivityFile(t, base.Binding.WorktreePath, "staged.go", "package p\n")
			f.git(base.Binding.WorktreePath, "add", "staged.go")
		}, ErrWorktreeDirty},
		{"staged change reverted on disk", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			writeActivityFile(t, base.Binding.WorktreePath, "base.txt", "staged only\n")
			f.git(base.Binding.WorktreePath, "add", "base.txt")
			writeActivityFile(t, base.Binding.WorktreePath, "base.txt", "initial\n")
		}, ErrWorktreeDirty},
		{"unstaged tracked deletion", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			if err := os.Remove(filepath.Join(base.Binding.WorktreePath, "to_delete.txt")); err != nil {
				t.Fatal(err)
			}
		}, ErrWorktreeDirty},
		{"untracked non-ignored file", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			writeActivityFile(t, base.Binding.WorktreePath, "untracked.go", "package p\n")
		}, ErrWorktreeDirty},
		{"detached head branch mismatch", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			f.git(base.Binding.WorktreePath, "checkout", "-q", "--detach")
		}, ErrBranchMismatch},
		{"assume-unchanged edit", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			wt := base.Binding.WorktreePath
			f.git(wt, "update-index", "--assume-unchanged", "base.txt")
			writeActivityFile(t, wt, "base.txt", "hidden assume-unchanged edit\n")
		}, ErrWorkspaceAmbiguous},
		{"skip-worktree edit", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			wt := base.Binding.WorktreePath
			f.git(wt, "update-index", "--skip-worktree", "base.txt")
			writeActivityFile(t, wt, "base.txt", "hidden skip-worktree edit\n")
		}, ErrWorkspaceAmbiguous},
		{"core.ignorestat assume-unchanged edit", func(t *testing.T, f *gitFixture, base VerifiedWorkspace) {
			wt := base.Binding.WorktreePath
			f.git(wt, "config", "core.ignorestat", "true")
			f.git(wt, "update-index", "--really-refresh")
			writeActivityFile(t, wt, "base.txt", "hidden ignorestat edit\n")
		}, ErrWorkspaceAmbiguous},
	}
}

// Observable failure: an unreadable non-ignored directory can make Git warn on
// stderr, skip its untracked files, and still exit 0; ignoring stderr would let
// the clean-tree proof accept an incomplete untracked scan.
func TestHandoffRecoveryCleanProofRejectsGitStderrWarnings(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not deny root")
	}
	f, base := seedActivityRepo(t)
	clean, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wt := base.Binding.WorktreePath
	locked := filepath.Join(wt, "locked-dir")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	writeActivityFile(t, wt, "locked-dir/hidden-untracked.go", "package p\n")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// #nosec G302 -- Restore owner directory mode for TempDir cleanup.
		if err := os.Chmod(locked, 0o700); err != nil {
			t.Errorf("restore locked directory permissions: %v", err)
		}
	})

	// Best-effort activity snapshots keep discarding stderr.
	if _, err := f.manager.ObserveActivity(t.Context(), base.Binding, ActivityOptions{}); err != nil {
		t.Fatalf("ObserveActivity must keep best-effort behavior on unreadable directory: %v", err)
	}
	if _, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{}); !errors.Is(err, ErrWorkspaceAmbiguous) {
		t.Fatalf("VerifyCleanWorkspace error = %v, want ErrWorkspaceAmbiguous", err)
	}
	if err := clean.VerifyCleanTree(t.Context(), ActivityOptions{}); !errors.Is(err, ErrWorkspaceAmbiguous) {
		t.Fatalf("VerifyCleanTree error = %v, want ErrWorkspaceAmbiguous", err)
	}
}

func assertHandoffCleanMutationCase(t *testing.T, mutate func(t *testing.T, f *gitFixture, base VerifiedWorkspace), want error) {
	t.Helper()
	f, base := seedActivityRepo(t)
	mutate(t, f, base)
	idxBytes, idxMTime, idxIno := captureIndexFingerprint(t, base.Binding.Identity.AdminGitDir)
	_, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
	if !errors.Is(err, want) {
		t.Fatalf("VerifyCleanWorkspace error = %v, want %v", err, want)
	}
	assertIndexUnchanged(t, base.Binding.Identity.AdminGitDir, idxBytes, idxMTime, idxIno)
}

// Observable failure: security-relevant Git state (unsafe filters, fsmonitor,
// unavailable Git, mismatched binding) or concurrent drift could be accepted
// as a clean verified head or repaired during the read.
func TestHandoffRecoveryCleanWorkspaceSecurity(t *testing.T) {
	t.Run("unsafe filter rejected before running", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		wt := base.Binding.WorktreePath
		marker := filepath.Join(t.TempDir(), "filter-clean-ran")
		f.git(f.repo, "config", "filter.evil.clean", "touch "+marker)
		writeActivityFile(t, wt, ".gitattributes", "*.txt filter=evil\n")
		writeActivityFile(t, wt, "base.txt", "trigger clean\n")
		idxBytes, idxMTime, idxIno := captureIndexFingerprint(t, base.Binding.Identity.AdminGitDir)
		_, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
		if !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter, got %v", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("filter.clean marker was created: %v", statErr)
		}
		assertIndexUnchanged(t, base.Binding.Identity.AdminGitDir, idxBytes, idxMTime, idxIno)
	})
	t.Run("fsmonitor never runs", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		marker := filepath.Join(t.TempDir(), "fsmonitor-ran")
		f.git(f.repo, "config", "core.fsmonitor", "touch "+marker)
		if _, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{}); err != nil {
			t.Fatalf("clean proof with fsmonitor configured failed: %v", err)
		}
		if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("fsmonitor marker was created: %v", statErr)
		}
	})
	t.Run("unavailable git fails closed", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		t.Setenv("PATH", t.TempDir())
		if _, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{}); err == nil {
			t.Fatal("VerifyCleanWorkspace succeeded without available git")
		}
	})
	t.Run("binding mismatch fails closed", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		bad := base.Binding
		bad.ProjectRoot = t.TempDir()
		if _, err := f.manager.VerifyCleanWorkspace(t.Context(), bad, ActivityOptions{}); err == nil {
			t.Fatal("VerifyCleanWorkspace accepted a mismatched project binding")
		}
		if _, err := os.Stat(base.Binding.WorktreePath); err != nil {
			t.Fatalf("worktree was modified on binding mismatch: %v", err)
		}
	})
}

func TestHandoffRecoveryCleanWorkspaceDrift(t *testing.T) {
	t.Run("concurrent head change fails closed", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		wt := base.Binding.WorktreePath
		_, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{
			AfterReadHook: func() {
				writeActivityFile(t, wt, "concurrent.go", "package p\n")
				f.git(wt, "add", "concurrent.go")
				f.git(wt, "commit", "-q", "-m", "concurrent commit")
			},
		})
		if !errors.Is(err, ErrWorkspaceAmbiguous) {
			t.Fatalf("expected ErrWorkspaceAmbiguous on concurrent HEAD change, got %v", err)
		}
	})
	t.Run("tree-only change after read fails closed", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(t *testing.T, wt string)
		}{
			{"edited tracked file", func(t *testing.T, wt string) {
				writeActivityFile(t, wt, "base.txt", "changed after read\n")
			}},
			{"untracked non-ignored file", func(t *testing.T, wt string) {
				writeActivityFile(t, wt, "after-read.go", "package p\n")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, base := seedActivityRepo(t)
				wt := base.Binding.WorktreePath
				_, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{
					AfterReadHook: func() { tc.mutate(t, wt) },
				})
				if !errors.Is(err, ErrWorktreeDirty) {
					t.Fatalf("expected ErrWorktreeDirty after post-read tree change, got %v", err)
				}
			})
		}
	})
	t.Run("dirty worktree is never repaired or cleaned", func(t *testing.T) {
		f, base := seedActivityRepo(t)
		wt := base.Binding.WorktreePath
		writeActivityFile(t, wt, "base.txt", "keep my edit\n")
		writeActivityFile(t, wt, "keep.go", "package p\n")
		_, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
		if !errors.Is(err, ErrWorktreeDirty) {
			t.Fatalf("expected ErrWorktreeDirty, got %v", err)
		}
		raw, readErr := os.ReadFile(filepath.Join(wt, "base.txt")) // #nosec G304 -- Test temp worktree.
		if readErr != nil || string(raw) != "keep my edit\n" {
			t.Fatalf("worktree edit was altered: %q %v", raw, readErr)
		}
		if _, statErr := os.Stat(filepath.Join(wt, "keep.go")); statErr != nil {
			t.Fatalf("untracked file was removed: %v", statErr)
		}
	})
}

// Observable failure: a stale verified HEAD could be trusted after a new
// commit or dirty edit, ancestry checks could accept false or missing commits,
// or the finish recheck could skip HEAD verification.
func TestHandoffRecoveryVerifiedWorkspaceTreeAndAncestryChecks(t *testing.T) {
	f, base := seedActivityRepo(t)
	wt := base.Binding.WorktreePath
	verifiedBase, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	writeActivityFile(t, wt, "next.go", "package p\n")
	f.git(wt, "add", "next.go")
	f.git(wt, "commit", "-q", "-m", "next")
	nextHead := f.git(wt, "rev-parse", "HEAD")

	verifiedNext, err := f.manager.VerifyCleanWorkspace(t.Context(), base.Binding, ActivityOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if verifiedNext.HeadRevision != nextHead {
		t.Fatalf("verified head = %s, want %s", verifiedNext.HeadRevision, nextHead)
	}
	ok, err := verifiedNext.AncestorOfHead(t.Context(), verifiedBase.HeadRevision, ActivityOptions{})
	if err != nil || !ok {
		t.Fatalf("base must be ancestor of next: ok=%v err=%v", ok, err)
	}
	ok, err = verifiedBase.AncestorOfHead(t.Context(), nextHead, ActivityOptions{})
	if err != nil || ok {
		t.Fatalf("next must not be ancestor of base: ok=%v err=%v", ok, err)
	}
	if _, err := verifiedNext.AncestorOfHead(t.Context(), "not-a-sha", ActivityOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid ancestor error = %v, want ErrInvalidInput", err)
	}
	if _, err := verifiedNext.AncestorOfHead(t.Context(), strings.Repeat("f", 40), ActivityOptions{}); !errors.Is(err, ErrAncestryViolation) {
		t.Fatalf("missing ancestor error = %v, want ErrAncestryViolation", err)
	}

	if err := verifiedBase.VerifyCleanTree(t.Context(), ActivityOptions{}); !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("stale verified HEAD clean recheck = %v, want ErrBranchMismatch", err)
	}
	writeActivityFile(t, wt, "dirty.go", "package p\n")
	if err := verifiedNext.VerifyCleanTree(t.Context(), ActivityOptions{}); !errors.Is(err, ErrWorktreeDirty) {
		t.Fatalf("dirty tree under lock recheck = %v, want ErrWorktreeDirty", err)
	}
	if err := os.Remove(filepath.Join(wt, "dirty.go")); err != nil {
		t.Fatal(err)
	}
	if err := verifiedNext.VerifyCleanTree(t.Context(), ActivityOptions{}); err != nil {
		t.Fatalf("clean tree recheck after removing untracked file failed: %v", err)
	}
}
