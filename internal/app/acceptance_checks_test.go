package app

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runAcceptanceTestGit(t *testing.T, repoDir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", repoDir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	// #nosec G204 -- isolated temp git repo
	cmd := exec.CommandContext(t.Context(), "git", full...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e.com",
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initAcceptanceCheckGitRepo(t *testing.T) (repoDir, sha string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "app.js"), []byte("console.log('ok');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("ignored_by_export.txt export-ignore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored_by_export.txt"), []byte("tracked-despite-export-ignore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "add", "app.js", ".gitattributes", "ignored_by_export.txt")
	runAcceptanceTestGit(t, repoDir, "commit", "-m", "add app.js and export-ignore file")
	return repoDir, runAcceptanceTestGit(t, repoDir, "rev-parse", "HEAD")
}

// Observable failure: a sandboxed verifier using --ro-bind / / or falling back
// to host execution could read host secrets outside $HOME/tmp/run, connect to
// host UNIX/loopback sockets or external internet, or mutate .git metadata.
func TestRunIsolatedAcceptanceCheckEnforcesEmptyRootAndNetworkIsolation(t *testing.T) {
	if _, err := findTrustedBwrapBinary(); err != nil {
		t.Skip("bwrap unavailable on host")
	}
	repoDir, sha := initAcceptanceCheckGitRepo(t)
	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "secret.token")
	if err := os.WriteFile(canaryFile, []byte("SECRET_CANARY_VALUE"), 0o600); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(canaryDir, "host.sock")
	unixLn, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unixLn.Close() })

	tcpLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcpLn.Close() })
	hostPort := tcpLn.Addr().(*net.TCPAddr).Port

	verifierDir := t.TempDir()
	verifierScript := filepath.Join(verifierDir, "verify.py")
	py := `#!/usr/bin/env python3
import os, pathlib, socket, sys

canary_file = sys.argv[1]
host_sock = sys.argv[2]
host_port = int(sys.argv[3])

# 1. Exact raw snapshot of pinned revision is present without .git (including export-ignore files!)
assert pathlib.Path("/work/app.js").read_text().strip() == "console.log('ok');"
assert pathlib.Path("/work/ignored_by_export.txt").read_text().strip() == "tracked-despite-export-ignore"
assert not pathlib.Path("/work/.git").exists(), ".git must not be exposed"

# 2. Private tmpdb is writable
db = pathlib.Path(os.environ["ARTEL_CHECK_TMPDB_DIR"]) / "state.db"
db.write_text("persisted")
assert db.read_text() == "persisted"

# 3. In-sandbox loopback works for temp DB/server/browser
srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
srv.bind(("127.0.0.1", 0))
srv.listen(1)
port = srv.getsockname()[1]
cli = socket.create_connection(("127.0.0.1", port), timeout=1)
cli.close()
srv.close()

# 4. Host canary file outside HOME/tmp/run is invisible
assert not os.path.exists(canary_file), "host canary file leaked into sandbox"

# 5. Host UNIX socket and Docker socket are invisible
assert not os.path.exists(host_sock), "host unix socket leaked into sandbox"
assert not os.path.exists("/var/run/docker.sock"), "docker socket leaked into sandbox"

# 6. Host loopback port is unreachable from isolated netns
s_host = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s_host.settimeout(0.5)
assert s_host.connect_ex(("127.0.0.1", host_port)) != 0, "host loopback reachable from sandbox"
s_host.close()

# 7. Zero external routes inside netns and RFC 5737 TEST-NET is unreachable
route_lines = [ln for ln in pathlib.Path("/proc/net/route").read_text().splitlines() if ln.strip()]
assert len(route_lines) == 1, f"unexpected routes in isolated netns: {route_lines}"
s_ext = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
s_ext.settimeout(0.5)
assert s_ext.connect_ex(("192.0.2.1", 80)) != 0, "external network reachable from sandbox"
s_ext.close()

print("isolated check verified")
`
	if err := os.WriteFile(verifierScript, []byte(py), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(verifierScript, 0o700); err != nil {
		t.Fatal(err)
	}

	fin, err := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "integ_db",
		CheckKind:     domain.AcceptanceCheckKindIntegration,
		Profile:       "integ",
		Command:       []string{verifierScript, canaryFile, sockPath, strconvItoa(hostPort)},
		Isolation:     acp.DeliveryCheckIsolationBwrap,
		Timeout:       15 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil {
		t.Fatalf("runIsolatedAcceptanceCheck error: %v", err)
	}
	if fin.State != domain.AcceptanceCheckPassed || fin.ExitCode == nil || *fin.ExitCode != 0 {
		t.Fatalf("expected isolated check passed, got %+v", fin)
	}
}

// Observable failure: external mode, fail-closed missing/broken wrappers, and
// privacy-safe structured summaries must be verified even on hosts without bwrap.
func TestRunIsolatedAcceptanceCheckExternalAndFailClosedWrappers(t *testing.T) {
	repoDir, sha := initAcceptanceCheckGitRepo(t)
	verifierDir := t.TempDir()

	// Non-zero exit produces failed with fixed structured summary (never echoes raw stderr secrets).
	failScript := writeExecScript(t, verifierDir, "fail.sh", "#!/bin/sh\necho 'CANARY_SECRET_STDERR_999' >&2\nexit 2\n")
	finFail, err := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "js_bundle",
		CheckKind:     domain.AcceptanceCheckKindArtifact,
		Profile:       "art",
		Command:       []string{failScript},
		Timeout:       10 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil || finFail.State != domain.AcceptanceCheckFailed || !strings.Contains(finFail.Summary, "failed with exit 2") || strings.Contains(finFail.Summary, "CANARY_SECRET_STDERR_999") {
		t.Fatalf("expected failed check with structured non-leaking summary, got %+v err=%v", finFail, err)
	}

	// Genuine verifier exit 126 MUST remain failed (not misclassified as exec failure).
	exit126Script := writeExecScript(t, verifierDir, "exit126.sh", "#!/bin/sh\nexit 126\n")
	fin126, err := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "js_bundle",
		CheckKind:     domain.AcceptanceCheckKindArtifact,
		Profile:       "art",
		Command:       []string{exit126Script},
		Timeout:       10 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil || fin126.State != domain.AcceptanceCheckFailed || fin126.ExitCode == nil || *fin126.ExitCode != 126 {
		t.Fatalf("genuine verifier exit 126 must stay failed, got %+v err=%v", fin126, err)
	}

	// Executable script whose interpreter is missing MUST fail execve and record unavailable (NOT failed).
	badInterpScript := writeExecScript(t, verifierDir, "bad-interp.sh", "#!/nonexistent/artel-missing-interp\necho hi\n")
	finBadInterp, err := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "js_bundle",
		CheckKind:     domain.AcceptanceCheckKindArtifact,
		Profile:       "art",
		Command:       []string{badInterpScript},
		Timeout:       10 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil || finBadInterp.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("missing interpreter execve failure must record unavailable (not failed), got %+v err=%v", finBadInterp, err)
	}

	// Missing prlimit MUST fail closed as unavailable (never run unbounded).
	assertBrokenWrapperFailures(t, repoDir, sha, verifierDir, failScript)

	// Default external verifier mode works even when bwrap is absent.
	origBwrap := lookupAcceptanceBwrapBin
	t.Cleanup(func() { lookupAcceptanceBwrapBin = origBwrap })
	lookupAcceptanceBwrapBin = func() (string, error) { return "", errors.New("missing bwrap") }
	extScript := writeExecScript(t, verifierDir, "ext.sh", "#!/bin/sh\ntest ! -e .git && test -f app.js && test -z \"$ARTEL_TOKEN_FILE\" && test -n \"$ARTEL_CHECK_TMPDB_DIR\" && echo 'external ok'\n")
	finExt, err := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "ext_integ",
		CheckKind:     domain.AcceptanceCheckKindIntegration,
		Profile:       "ext",
		Command:       []string{extScript},
		Timeout:       10 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil || finExt.State != domain.AcceptanceCheckPassed {
		t.Fatalf("external trusted verifier mode should succeed without bwrap, got %+v err=%v", finExt, err)
	}

	// Timeout reaps process tree cleanly and returns timed_out (never passed).
	lookupAcceptanceBwrapBin = origBwrap
	sleepScript := writeExecScript(t, verifierDir, "sleep.sh", "#!/bin/sh\nsleep 30\n")
	finTimeout, _ := runIsolatedAcceptanceCheck(t.Context(), isolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "browser_e2e",
		CheckKind:     domain.AcceptanceCheckKindBrowser,
		Profile:       "br",
		Command:       []string{sleepScript},
		Timeout:       1 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if finTimeout.State != domain.AcceptanceCheckTimedOut {
		t.Fatalf("expected timed_out, got %+v", finTimeout)
	}
}

func assertBrokenWrapperFailures(t *testing.T, repoDir, sha, verifierDir, failScript string) {
	t.Helper()
	origPrlimit := lookupAcceptancePrlimitBin
	origBwrap := lookupAcceptanceBwrapBin
	t.Cleanup(func() {
		lookupAcceptancePrlimitBin = origPrlimit
		lookupAcceptanceBwrapBin = origBwrap
	})
	in := isolatedAcceptanceCheckInput{
		RepoDir: repoDir, RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision: sha, CheckID: "js_bundle", CheckKind: domain.AcceptanceCheckKindArtifact,
		Profile: "art", Command: []string{failScript}, Timeout: 10 * time.Second,
		Protected: []string{repoDir, filepath.Join(repoDir, ".git")},
	}
	lookupAcceptancePrlimitBin = func() (string, error) { return "", errors.New("missing prlimit") }
	if fin, err := runIsolatedAcceptanceCheck(t.Context(), in); err != nil || fin.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("missing prlimit must fail closed as unavailable, got %+v err=%v", fin, err)
	}
	brokenPrlimit := writeExecScript(t, verifierDir, "broken-prlimit", "#!/bin/sh\nexit 1\n")
	lookupAcceptancePrlimitBin = func() (string, error) { return brokenPrlimit, nil }
	if fin, err := runIsolatedAcceptanceCheck(t.Context(), in); err != nil || fin.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("wrapper setup error in prlimit must record unavailable (not failed), got %+v err=%v", fin, err)
	}
	lookupAcceptancePrlimitBin = origPrlimit

	in.Isolation = acp.DeliveryCheckIsolationBwrap
	lookupAcceptanceBwrapBin = func() (string, error) { return "", errors.New("missing bwrap") }
	if fin, err := runIsolatedAcceptanceCheck(t.Context(), in); err != nil || fin.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("missing bwrap must fail closed as unavailable without host fallback, got %+v err=%v", fin, err)
	}
	brokenBwrap := writeExecScript(t, verifierDir, "broken-bwrap", "#!/bin/sh\nexit 1\n")
	lookupAcceptanceBwrapBin = func() (string, error) { return brokenBwrap, nil }
	if fin, err := runIsolatedAcceptanceCheck(t.Context(), in); err != nil || fin.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("wrapper setup error in bwrap must record unavailable (not failed), got %+v err=%v", fin, err)
	}
}

// Observable failure: a Git tree containing an intermediate symlink (`a -> .`)
// paired with `artifact -> a/a/../../outside` passes lexical filepath.Clean
// but resolves outside the snapshot root on the OS filesystem.
func TestSnapshotExportRejectsSymlinkGraphEscapeAndLoops(t *testing.T) {
	gitBin, err := resolveTrustedGitBinary()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		symlinks map[string]string
		wantErr  bool
	}{
		{
			name:     "intermediate_symlink_escape",
			symlinks: map[string]string{"a": ".", "artifact": "a/a/../../outside"},
			wantErr:  true,
		},
		{
			name:     "dangling_escape_after_symlink",
			symlinks: map[string]string{"sub/a": "..", "sub/dangling": "a/../outside-missing"},
			wantErr:  true,
		},
		{
			name:     "dangling_in_tree_target",
			symlinks: map[string]string{"dangling": "does-not-exist.txt"},
			wantErr:  true,
		},
		{
			name:     "non_directory_intermediate",
			symlinks: map[string]string{"bad_inter": "app.js/child"},
			wantErr:  true,
		},
		{
			name:     "trailing_slash_on_file",
			symlinks: map[string]string{"bad_slash": "app.js/"},
			wantErr:  true,
		},
		{
			name:     "trailing_dot_on_file",
			symlinks: map[string]string{"bad_dot": "app.js/."},
			wantErr:  true,
		},
		{
			name:     "symlink_to_file_with_trailing_slash",
			symlinks: map[string]string{"f": "app.js", "bad_link_slash": "f/"},
			wantErr:  true,
		},
		{
			name:     "symlink_loop",
			symlinks: map[string]string{"l1": "l2", "l2": "l1"},
			wantErr:  true,
		},
		{
			name:     "valid_internal_chain",
			symlinks: map[string]string{"sub/link1": "../app.js", "sub/link2": "link1"},
			wantErr:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, _ := initAcceptanceCheckGitRepo(t)
			for rel, target := range tc.symlinks {
				full := filepath.Join(repoDir, rel)
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, full); err != nil {
					t.Fatal(err)
				}
				runAcceptanceTestGit(t, repoDir, "add", rel)
			}
			runAcceptanceTestGit(t, repoDir, "commit", "-m", tc.name)
			sha := runAcceptanceTestGit(t, repoDir, "rev-parse", "HEAD")

			dest := t.TempDir()
			err := exportExactRevisionTreeSnapshot(t.Context(), gitBin, repoDir, sha, dest)
			if tc.wantErr && err == nil {
				t.Fatalf("case %s: expected snapshot export error, got nil", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("case %s: expected valid export, got %v", tc.name, err)
			}
		})
	}
	if _, _, err := validateTreeEntryPaths(t.TempDir(), []gitTreeEntry{
		{mode: "120000", kind: "blob", path: "a"},
		{mode: "100644", kind: "blob", path: "a/file.txt"},
	}); err == nil {
		t.Fatal("expected conflicting file/directory path rejection before writing to disk")
	}
}

// Observable failure: delivery-groups verify must fail closed when a shared
// delivery_checks profile requires isolation="bwrap" instead of executing it on host.
func TestDeliveryUnitVerifyRejectsBwrapIsolationProfile(t *testing.T) {
	verifierDir := t.TempDir()
	marker := filepath.Join(verifierDir, "ran-on-host")
	script := writeExecScript(t, verifierDir, "bwrap-only.sh", "#!/bin/sh\ntouch "+marker+"\nexit 0\n")
	projID := "11111111-1111-4111-8111-111111111111"
	cfg := acp.Config{
		Projects: map[string]acp.Project{
			projID: {
				DeliveryChecks: &acp.DeliveryChecksConfig{
					Default:        "bwrap_check",
					TimeoutSeconds: 10,
					Checks: map[string]acp.DeliveryCheck{
						"bwrap_check": {Command: []string{script}, Isolation: acp.DeliveryCheckIsolationBwrap},
					},
				},
			},
		},
	}
	runner := NewDeliveryUnitCheckRunnerFromACP(cfg)
	_, err := runner.RunNamedCheck(t.Context(), DeliveryUnitVerifyRequest{
		ProjectID:         projID,
		ProjectRoot:       t.TempDir(),
		Workdir:           t.TempDir(),
		AssembledRevision: "0123456789abcdef0123456789abcdef01234567",
	}, "bwrap_check")
	if err == nil || !strings.Contains(err.Error(), `isolation="bwrap"`) {
		t.Fatalf("expected conflict rejecting bwrap profile in delivery-groups verify, got %v", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("bwrap-designated verifier must never execute on host via delivery-groups verify")
	}
	// Static-project config drift dispatch guard: if a static profile changes
	// command/isolation after queuing, executeClaimedAcceptanceCheck must return
	// unavailable WITHOUT executing the replacement verifier.
	replacementMarker := filepath.Join(verifierDir, "replacement-ran")
	replacementScript := writeExecScript(t, verifierDir, "replacement.sh", "#!/bin/sh\ntouch "+replacementMarker+"\nexit 0\n")
	origDigest := acceptanceCheckConfigDigest(DeliveryUnitCheckSpec{Command: []string{script}, Isolation: acp.DeliveryCheckIsolationExternal}, 10*time.Second)
	snap := &ACPRuntimeSnapshot{
		DeliveryChecks: map[string]ProjectDeliveryChecks{
			projID: {
				Default: "art_js",
				Timeout: 10 * time.Second,
				Checks: map[string]DeliveryUnitCheckSpec{
					"art_js": {Command: []string{replacementScript}, Isolation: acp.DeliveryCheckIsolationExternal},
				},
			},
		},
	}
	workers := &ACPWorkers{}
	fin, dispatchErr := workers.executeClaimedAcceptanceCheck(t.Context(), snap, &store.ClaimedAcceptanceCheck{
		ProjectID: projID,
		Run: domain.AcceptanceCheckRun{
			ID:           "33333333-3333-4333-8333-333333333333",
			CheckID:      "js_bundle",
			Kind:         domain.AcceptanceCheckKindArtifact,
			Profile:      "art_js",
			Revision:     "0123456789abcdef0123456789abcdef01234567",
			ConfigDigest: origDigest,
		},
	}, nil, nil)
	if dispatchErr != nil || fin.State != domain.AcceptanceCheckUnavailable || !strings.Contains(fin.Summary, "configuration changed") {
		t.Fatalf("static-project config drift must dispatch unavailable without running replacement, got fin=%+v err=%v", fin, dispatchErr)
	}
	if _, statErr := os.Stat(replacementMarker); statErr == nil {
		t.Fatal("replacement verifier must never execute when ConfigDigest drifted")
	}
}

func writeExecScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
