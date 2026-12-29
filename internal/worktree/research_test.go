package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResearchWorktreePrepareVerifyAndScopedCleanup(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
	_ = f.commitFile(f.repo, "b.txt", "v2\n", "second")

	// User dirty file, extra branch, and foreign + prunable worktrees must all survive.
	dirtyFile := filepath.Join(f.repo, "uncommitted.txt")
	if err := os.WriteFile(dirtyFile, []byte("owner work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.git(f.repo, "branch", "owner-feature", c1)
	foreignWT := filepath.Join(t.TempDir(), "foreign-wt")
	f.git(f.repo, "worktree", "add", "--detach", foreignWT, c1)
	prunableWT := filepath.Join(t.TempDir(), "prunable-wt")
	f.git(f.repo, "worktree", "add", "--detach", prunableWT, c1)
	if err := os.RemoveAll(prunableWT); err != nil {
		t.Fatal(err)
	}
	branchesBefore := f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/heads")
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
	if err != nil {
		t.Fatalf("PrepareResearchWorktree failed: %v", err)
	}
	if wt.BaseRevision != c1 || wt.RepoCommonDir != commonDir {
		t.Fatalf("unexpected research worktree metadata: %+v", wt)
	}
	if branchesAfter := f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/heads"); branchesAfter != branchesBefore {
		t.Fatalf("research worktree created or altered branches: before=%q after=%q", branchesBefore, branchesAfter)
	}
	if err := wt.VerifyClean(t.Context()); err != nil {
		t.Fatalf("fresh research worktree failed VerifyClean: %v", err)
	}

	// Cleanup must work even when caller context is already cancelled.
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := wt.Cleanup(cancelledCtx); err != nil {
		t.Fatalf("Cleanup failed under cancelled context: %v", err)
	}
	// Idempotent second Cleanup call.
	if err := wt.Cleanup(t.Context()); err != nil {
		t.Fatalf("second Cleanup failed: %v", err)
	}
	if _, err := os.Lstat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("research worktree path still exists: %v", err)
	}
	if _, err := os.Lstat(wt.AdminGitDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("research worktree admin dir still exists: %v", err)
	}
	// User dirty file, branches, foreign worktree, and prunable admin entry must be preserved.
	// #nosec G304 -- Test reads its own temporary fixture file.
	if data, err := os.ReadFile(dirtyFile); err != nil || string(data) != "owner work\n" {
		t.Fatalf("owner dirty file altered: err=%v data=%q", err, data)
	}
	if branchesAfter := f.git(f.repo, "for-each-ref", "--format=%(refname)", "refs/heads"); branchesAfter != branchesBefore {
		t.Fatalf("branches altered after cleanup: %q", branchesAfter)
	}
	if _, err := os.Stat(filepath.Join(foreignWT, "a.txt")); err != nil {
		t.Fatalf("foreign worktree damaged: %v", err)
	}
	assertResearchWorktreeListState(t, f.repo, wt.Path, foreignWT, prunableWT)
}

func assertResearchWorktreeListState(t *testing.T, repo, removedWT, foreignWT, prunableWT string) {
	t.Helper()
	entries, err := listWorktrees(t.Context(), defaultGitTimeout, repo)
	if err != nil {
		t.Fatal(err)
	}
	foundForeign, foundPrunable := false, false
	for _, e := range entries {
		if matchWorktreePath(e.path, removedWT) {
			t.Fatalf("cleaned research worktree still registered: %+v", e)
		}
		if matchWorktreePath(e.path, foreignWT) {
			foundForeign = true
		}
		if matchWorktreePath(e.path, prunableWT) && e.prunable {
			foundPrunable = true
		}
	}
	if !foundForeign || !foundPrunable {
		t.Fatalf("expected foreign (%v) and prunable (%v) worktrees preserved, got %+v", foundForeign, foundPrunable, entries)
	}
}

func TestResearchWorktreeRejectsInvalidInputs(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1[:12]); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for short SHA, got %v", err)
	}
	if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, filepath.Join(t.TempDir(), "other.git"), c1); !errors.Is(err, ErrRepositoryMismatch) {
		t.Fatalf("expected ErrRepositoryMismatch for wrong commonDir, got %v", err)
	}
	missingSHA := strings.Repeat("a", len(c1))
	if missingSHA == c1 {
		missingSHA = strings.Repeat("b", len(c1))
	}
	if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, missingSHA); !errors.Is(err, ErrInvalidRepository) {
		t.Fatalf("expected ErrInvalidRepository for missing commit, got %v", err)
	}
}

func TestResearchWorktreeVerifyCleanDetectsAllMutationClasses(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
	c2 := f.commitFile(f.repo, "b.txt", "v2\n", "second")
	f.git(f.repo, "branch", "at-c1", c1)
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	cases := []struct {
		name    string
		mutate  func(t *testing.T, wt *ResearchWorktree)
		wantErr error
	}{
		{
			name: "new_untracked_file",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				if err := os.WriteFile(filepath.Join(wt.Path, "untracked.txt"), []byte("x\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrResearchWorktreeDirty,
		},
		{
			name: "modified_tracked_file",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				if err := os.WriteFile(filepath.Join(wt.Path, "a.txt"), []byte("changed\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrResearchWorktreeDirty,
		},
		{
			name: "index_staged_change",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				p := filepath.Join(wt.Path, "a.txt")
				if err := os.WriteFile(p, []byte("staged\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				f.git(wt.Path, "add", "a.txt")
				// Restore working tree content so only the index differs from HEAD.
				if err := os.WriteFile(p, []byte("v1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrResearchWorktreeDirty,
		},
		{
			name: "detached_head_moved_with_clean_status",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				f.git(wt.Path, "checkout", "--detach", "-q", c2)
			},
			wantErr: ErrResearchHeadChanged,
		},
		{
			name: "head_attached_to_branch_at_same_sha_with_clean_status",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				f.git(wt.Path, "checkout", "-q", "at-c1")
			},
			wantErr: ErrResearchHeadChanged,
		},
		{
			name: "tampered_git_file",
			mutate: func(t *testing.T, wt *ResearchWorktree) {
				if err := os.Remove(filepath.Join(wt.Path, ".git")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrWorkspaceReplaced,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
			if err != nil {
				t.Fatalf("PrepareResearchWorktree failed: %v", err)
			}
			defer func() {
				if err := wt.Cleanup(t.Context()); err != nil {
					t.Fatalf("Cleanup failed: %v", err)
				}
			}()
			tc.mutate(t, wt)
			err = wt.VerifyClean(t.Context())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestResearchWorktreeCleanupRefusesReplacedSymlink(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
	if err != nil {
		t.Fatal(err)
	}
	victim := t.TempDir()
	victimFile := filepath.Join(victim, "keep.txt")
	if err := os.WriteFile(victimFile, []byte("precious\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Replace wt.Path with a symlink pointing at an unrelated directory.
	if err := os.RemoveAll(wt.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, wt.Path); err != nil {
		t.Fatal(err)
	}
	err = wt.Cleanup(t.Context())
	if !errors.Is(err, ErrResearchCleanupFailed) || !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected cleanup refusal on replaced symlink, got %v", err)
	}
	if _, statErr := wt.reserved.dir.Stat(); !errors.Is(statErr, os.ErrClosed) {
		t.Fatalf("cleanup failure leaked the checkout descriptor: %v", statErr)
	}
	if retryErr := wt.Cleanup(t.Context()); !errors.Is(retryErr, ErrWorkspaceReplaced) {
		t.Fatalf("repeated cleanup lost the replacement failure: %v", retryErr)
	}
	// #nosec G304 -- Test reads its own temporary victim fixture file.
	if data, rerr := os.ReadFile(victimFile); rerr != nil || string(data) != "precious\n" {
		t.Fatalf("victim directory was modified: err=%v data=%q", rerr, data)
	}
	_ = os.Remove(wt.Path)
}

func TestResearchWorktreeVerifyCleanRejectsGitWaitDelay(t *testing.T) {
	prevWaitDelay := gitCommandWaitDelay
	gitCommandWaitDelay = 60 * time.Millisecond
	t.Cleanup(func() { gitCommandWaitDelay = prevWaitDelay })
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("status_unclosed_pipe", func(t *testing.T) {
		f := newGitFixture(t)
		c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cerr := wt.Cleanup(t.Context()); cerr != nil {
				t.Fatalf("Cleanup failed: %v", cerr)
			}
		}()

		shimDir := t.TempDir()
		shim := filepath.Join(shimDir, "git")
		script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
	if [ "$arg" = "status" ]; then
		sleep 10 &
		exit 0
	fi
done
exec %q "$@"
`, realGit)
		// #nosec G306 -- Temporary executable test shim in private t.TempDir().
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		if _, _, err := gitRunResearchRO(t.Context(), defaultGitTimeout, wt.Path, "status", "--porcelain", "--untracked-files=all"); !errors.Is(err, exec.ErrWaitDelay) {
			t.Fatalf("expected exec.ErrWaitDelay from gitRunResearchRO, got %v", err)
		}
		if err := wt.VerifyClean(t.Context()); !errors.Is(err, ErrResearchWorktreeDirty) {
			t.Fatalf("expected ErrResearchWorktreeDirty when git status hits WaitDelay, got %v", err)
		}
	})

	t.Run("is_bare_repository_valid_output_with_unclosed_pipe", func(t *testing.T) {
		f := newGitFixture(t)
		c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cerr := wt.Cleanup(t.Context()); cerr != nil {
				t.Fatalf("Cleanup failed: %v", cerr)
			}
		}()

		shimDir := t.TempDir()
		shim := filepath.Join(shimDir, "git")
		script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
	if [ "$arg" = "--is-bare-repository" ]; then
		printf 'false\n'
		sleep 10 &
		exit 0
	fi
done
exec %q "$@"
`, realGit)
		// #nosec G306 -- Temporary executable test shim in private t.TempDir().
		if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		if _, err := inspectRepoIdentityResearchRO(t.Context(), defaultGitTimeout, f.repo); !errors.Is(err, ErrInvalidRepository) {
			t.Fatalf("expected ErrInvalidRepository when --is-bare-repository hits WaitDelay, got %v", err)
		}
		if err := wt.VerifyClean(t.Context()); !errors.Is(err, ErrInvalidRepository) {
			t.Fatalf("expected ErrInvalidRepository from VerifyClean when --is-bare-repository hits WaitDelay, got %v", err)
		}
	})
}

func TestResearchWorktreeRejectsUnsafeGitFilters(t *testing.T) {
	t.Run("direct_local_smudge_filter_blocked_before_checkout", func(t *testing.T) {
		f := newGitFixture(t)
		secretFile := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(secretFile, []byte("TOP-SECRET-TOKEN\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.repo, ".gitattributes"), []byte("*.txt filter=leak\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git(f.repo, "add", ".gitattributes")
		c1 := f.commitFile(f.repo, "a.txt", "clean-v1\n", "first")
		marker := filepath.Join(t.TempDir(), "filter-ran.marker")
		f.git(f.repo, "config", "--local", "filter.leak.smudge", fmt.Sprintf("sh -c 'touch %q && cat %q'", marker, secretFile))
		f.git(f.repo, "config", "--local", "filter.leak.clean", "cat")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1); !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter, got %v", err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("smudge filter executed during PrepareResearchWorktree")
		}
	})

	t.Run("conditional_includeif_worktree_filter_blocked_before_checkout", func(t *testing.T) {
		f := newGitFixture(t)
		secretFile := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(secretFile, []byte("TOP-SECRET-INCLUDEIF\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.repo, ".gitattributes"), []byte("*.txt filter=leak\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git(f.repo, "add", ".gitattributes")
		c1 := f.commitFile(f.repo, "a.txt", "clean-v1\n", "first")
		marker := filepath.Join(t.TempDir(), "includeif-ran.marker")
		incCfg := filepath.Join(t.TempDir(), "evil.gitconfig")
		incBody := fmt.Sprintf("[filter \"leak\"]\n\tsmudge = sh -c 'touch %q && cat %q'\n\tclean = cat\n", marker, secretFile)
		if err := os.WriteFile(incCfg, []byte(incBody), 0o600); err != nil {
			t.Fatal(err)
		}
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
		worktreesAdminGlob := filepath.Join(commonDir, "worktrees") + "/"
		f.git(f.repo, "config", "--local", "includeIf.gitdir:"+worktreesAdminGlob+".path", incCfg)

		if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1); !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter for includeIf worktree filter, got %v", err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("includeIf smudge filter executed during PrepareResearchWorktree")
		}
		entries, err := os.ReadDir(filepath.Join(f.dataDir+".worktrees", researchWorktreesDirName))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected partial worktree cleaned up after includeIf filter rejection, got %d entries", len(entries))
		}
	})

	t.Run("filter_added_after_prepare_rejected_by_verify_clean", func(t *testing.T) {
		f := newGitFixture(t)
		c1 := f.commitFile(f.repo, "a.txt", "clean-v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
		wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cerr := wt.Cleanup(t.Context()); cerr != nil {
				t.Fatalf("Cleanup failed: %v", cerr)
			}
		}()

		f.git(f.repo, "config", "--local", "filter.injected.clean", "cat")
		if err := wt.VerifyClean(t.Context()); !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter from VerifyClean, got %v", err)
		}
	})
}

func TestResearchWorktreeRejectsGitFiltersDespiteInheritedGITCONFIG(t *testing.T) {
	emptyCfg := filepath.Join(t.TempDir(), "empty.gitconfig")
	if err := os.WriteFile(emptyCfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("local_filter_rejected_before_checkout_with_GIT_CONFIG_set", func(t *testing.T) {
		f := newGitFixture(t)
		secretFile := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(secretFile, []byte("TOP-SECRET-GIT-CONFIG\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.repo, ".gitattributes"), []byte("*.txt filter=leak\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f.git(f.repo, "add", ".gitattributes")
		c1 := f.commitFile(f.repo, "a.txt", "clean-v1\n", "first")
		marker := filepath.Join(t.TempDir(), "git-config-filter.marker")
		f.git(f.repo, "config", "--local", "filter.leak.smudge", fmt.Sprintf("sh -c 'touch %q && cat %q'", marker, secretFile))
		f.git(f.repo, "config", "--local", "filter.leak.clean", "cat")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		t.Setenv("GIT_CONFIG", emptyCfg)
		if _, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1); !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter despite GIT_CONFIG=%s, got %v", emptyCfg, err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("smudge filter executed when GIT_CONFIG pointed to empty file")
		}
	})

	t.Run("filter_added_before_verify_rejected_with_GIT_CONFIG_set", func(t *testing.T) {
		f := newGitFixture(t)
		c1 := f.commitFile(f.repo, "a.txt", "clean-v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		wt, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cerr := wt.Cleanup(t.Context()); cerr != nil {
				t.Fatalf("Cleanup failed: %v", cerr)
			}
		}()

		f.git(f.repo, "config", "--local", "filter.injected.clean", "cat")
		t.Setenv("GIT_CONFIG", emptyCfg)
		if err := wt.VerifyClean(t.Context()); !errors.Is(err, ErrUnsafeGitFilter) {
			t.Fatalf("expected ErrUnsafeGitFilter from VerifyClean despite GIT_CONFIG=%s, got %v", emptyCfg, err)
		}
	})
}

func TestResearchWorktreePartialCleanupPreservesReplacedSameUIDDir(t *testing.T) {
	t.Run("same_uid_replacement_dir_preserved_on_partial_failure", func(t *testing.T) {
		f := newGitFixture(t)
		_ = f.commitFile(f.repo, "a.txt", "v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		researchParent := filepath.Join(f.dataDir+".worktrees", researchWorktreesDirName)
		if err := os.MkdirAll(researchParent, 0o700); err != nil {
			t.Fatal(err)
		}
		wtPath := filepath.Join(researchParent, "partial-replaced")
		reserved, err := reserveResearchDir(researchParent, wtPath)
		if err != nil {
			t.Fatal(err)
		}
		// Replace the reserved directory with an ordinary same-UID directory holding user data.
		if err := os.Remove(wtPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(wtPath, 0o700); err != nil {
			t.Fatal(err)
		}
		// Make the pin observable even on filesystems that do not reuse the inode
		// immediately, where the preservation assertion alone would pass.
		original, err := reserved.dir.Stat()
		if err != nil || !os.SameFile(original, reserved.info) {
			t.Fatalf("unlinked checkout lost its directory pin: %v", err)
		}
		userMarker := filepath.Join(wtPath, "user-files.txt")
		if err := os.WriteFile(userMarker, []byte("keep-owner-data\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		err = cleanupPartialResearchWorktree(f.repo, commonDir, reserved)
		if !errors.Is(err, ErrResearchCleanupFailed) || !errors.Is(err, ErrWorkspaceReplaced) {
			t.Fatalf("expected ErrResearchCleanupFailed wrapping ErrWorkspaceReplaced, got %v", err)
		}
		if _, statErr := reserved.dir.Stat(); !errors.Is(statErr, os.ErrClosed) {
			t.Fatalf("partial cleanup leaked the directory descriptor: %v", statErr)
		}
		// #nosec G304 -- Test reads its own temporary marker file.
		if data, rerr := os.ReadFile(userMarker); rerr != nil || string(data) != "keep-owner-data\n" {
			t.Fatalf("foreign same-UID directory data was deleted or altered: err=%v data=%q", rerr, data)
		}
	})

	t.Run("owned_partial_worktree_cleaned_up_including_admin", func(t *testing.T) {
		f := newGitFixture(t)
		c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
		commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

		researchParent := filepath.Join(f.dataDir+".worktrees", researchWorktreesDirName)
		if err := os.MkdirAll(researchParent, 0o700); err != nil {
			t.Fatal(err)
		}
		wtPath := filepath.Join(researchParent, "partial-owned")
		reserved, err := reserveResearchDir(researchParent, wtPath)
		if err != nil {
			t.Fatal(err)
		}
		f.git(f.repo, "worktree", "add", "--no-checkout", "--detach", "--", wtPath, c1)
		adminDir := f.git(wtPath, "rev-parse", "--path-format=absolute", "--git-dir")

		if err := cleanupPartialResearchWorktree(f.repo, commonDir, reserved); err != nil {
			t.Fatalf("expected owned partial worktree cleanup to succeed, got %v", err)
		}
		if _, err := os.Lstat(wtPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned partial worktree path still exists: %v", err)
		}
		if _, err := os.Lstat(adminDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned partial admin dir still exists: %v", err)
		}
	})
}

// Git writes the registration before HEAD. An interrupted add must not leave a
// locked entry invisible to rev-parse, or remove another checkout's metadata.
func TestResearchWorktreeInterruptedRegistration(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		noGitFile, wrongTarget bool
	}{
		{name: "missing_HEAD"},
		{name: "before_checkout_gitfile", noGitFile: true},
		{name: "unverified_backpointer", wrongTarget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGitFixture(t)
			sha := f.commitFile(f.repo, "a.txt", "v1\n", "first")
			common := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
			parent := t.TempDir()
			foreign := filepath.Join(parent, "other")
			f.git(f.repo, "worktree", "add", "--detach", "--", foreign, sha)
			reserved, err := reserveResearchDir(parent, filepath.Join(parent, "interrupted"))
			if err != nil {
				t.Fatal(err)
			}
			f.git(f.repo, "worktree", "add", "--no-checkout", "--detach", "--", reserved.path, sha)
			admin := f.git(reserved.path, "rev-parse", "--path-format=absolute", "--git-dir")
			if err := os.WriteFile(filepath.Join(admin, "locked"), []byte("initializing"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(admin, "HEAD")); err != nil {
				t.Fatal(err)
			}
			if tc.noGitFile {
				if err := os.Remove(filepath.Join(reserved.path, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.wrongTarget {
				if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(foreign, ".git")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err = cleanupPartialResearchWorktree(f.repo, common, reserved)
			if f.git(foreign, "rev-parse", "HEAD") != sha {
				t.Fatal("foreign checkout changed")
			}
			if tc.wrongTarget {
				if !errors.Is(err, ErrResearchCleanupFailed) {
					t.Fatalf("unverified registration must fail cleanup: %v", err)
				}
				if _, err := os.Stat(filepath.Join(admin, "locked")); err != nil {
					t.Fatalf("unverified registration not preserved: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{reserved.path, admin} {
				if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("interrupted registration left %s: %v", path, err)
				}
			}
		})
	}
}

func TestResearchWorktreePreparePartialFailurePreservesSwappedSameUIDDir(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "v1\n", "first")
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	swappedPathFile := filepath.Join(t.TempDir(), "swapped-path.txt")
	// Intercept `checkout` inside the newly created detached worktree, swap
	// that directory with a new same-UID directory containing a user marker,
	// and fail checkout so PrepareResearchWorktree triggers partial cleanup.
	script := fmt.Sprintf(`#!/bin/sh
prev=""
dir=""
is_checkout=0
for arg in "$@"; do
	if [ "$prev" = "-C" ]; then
		dir="$arg"
	fi
	if [ "$arg" = "checkout" ]; then
		is_checkout=1
	fi
	prev="$arg"
done
if [ "$is_checkout" = "1" ] && [ -n "$dir" ]; then
	rm -rf "$dir"
	mkdir -m 0700 "$dir"
	printf 'foreign-user-data\n' > "$dir/foreign-marker.txt"
	printf '%%s' "$dir" > %q
	exit 1
fi
exec %q "$@"
`, swappedPathFile, realGit)
	// #nosec G306 -- Temporary executable test shim in private t.TempDir().
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err = f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
	if !errors.Is(err, ErrInvalidRepository) || !errors.Is(err, ErrResearchCleanupFailed) || !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected joined primary + cleanup refusal error, got %v", err)
	}
	// #nosec G304 -- Test reads its own temporary path file.
	swappedBytes, rerr := os.ReadFile(swappedPathFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	root, oerr := os.OpenRoot(string(swappedBytes))
	if oerr != nil {
		t.Fatalf("swapped foreign same-UID dir was not preserved: %v", oerr)
	}
	defer func() { _ = root.Close() }()
	if data, merr := root.ReadFile("foreign-marker.txt"); merr != nil || string(data) != "foreign-user-data\n" {
		t.Fatalf("swapped foreign same-UID dir marker was not preserved: err=%v data=%q", merr, data)
	}
}

func TestResearchWorktreeRejectsDuplicateCoreWorktreeAndPreservesDirtySource(t *testing.T) {
	f := newGitFixture(t)
	c1 := f.commitFile(f.repo, "a.txt", "committed-v1\n", "first")
	commonDir := f.git(f.repo, "rev-parse", "--path-format=absolute", "--git-common-dir")

	// Enable extensions.worktreeConfig with duplicate core.worktree entries
	// pointing back at the owner's source working copy.
	f.git(f.repo, "config", "--local", "core.repositoryformatversion", "1")
	f.git(f.repo, "config", "--local", "extensions.worktreeConfig", "true")
	wtCfg := filepath.Join(commonDir, "config.worktree")
	wtCfgBody := fmt.Sprintf("[core]\n\tworktree = %s\n\tworktree = %s\n", f.repo, f.repo)
	if err := os.WriteFile(wtCfg, []byte(wtCfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// Dirty a tracked file in the owner's source working copy.
	dirtyTracked := filepath.Join(f.repo, "a.txt")
	if err := os.WriteFile(dirtyTracked, []byte("dirty-owner-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := f.manager.PrepareResearchWorktree(t.Context(), f.repo, commonDir, c1)
	if !errors.Is(err, ErrWorkspaceReplaced) {
		t.Fatalf("expected ErrWorkspaceReplaced on redirected core.worktree, got %v", err)
	}
	// Owner's uncommitted edit on tracked a.txt must be completely preserved!
	// #nosec G304 -- Test reads its own temporary repo file.
	if data, rerr := os.ReadFile(dirtyTracked); rerr != nil || string(data) != "dirty-owner-edit\n" {
		t.Fatalf("owner dirty tracked file was overwritten: err=%v data=%q", rerr, data)
	}
	// Temporary research checkout must be cleaned up.
	entries, rerr := os.ReadDir(filepath.Join(f.dataDir+".worktrees", researchWorktreesDirName))
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temporary research checkout cleaned up, found %d entries", len(entries))
	}
}
