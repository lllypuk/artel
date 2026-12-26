package app

import (
	"context"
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
)

func initAcceptanceCheckGitRepo(t *testing.T) (repoDir, sha string) {
	t.Helper()
	repoDir = filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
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
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "app.js"), []byte("console.log('ok');\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".gitattributes"), []byte("ignored_by_export.txt export-ignore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "ignored_by_export.txt"), []byte("tracked-despite-export-ignore\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.js", ".gitattributes", "ignored_by_export.txt")
	runGit("commit", "-m", "add app.js and export-ignore file")
	return repoDir, runGit("rev-parse", "HEAD")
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

	fin, err := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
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
		t.Fatalf("RunIsolatedAcceptanceCheck error: %v", err)
	}
	if fin.State != domain.AcceptanceCheckPassed || fin.ExitCode == nil || *fin.ExitCode != 0 {
		t.Fatalf("expected isolated check passed, got %+v", fin)
	}
	assertIsolatedAcceptanceNegativeCases(t, repoDir, sha, verifierDir)
}

func assertIsolatedAcceptanceNegativeCases(t *testing.T, repoDir, sha, verifierDir string) {
	t.Helper()
	// Non-zero exit produces failed with fixed structured summary (never echoes raw stderr secrets).
	failScript := filepath.Join(verifierDir, "fail.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'CANARY_SECRET_STDERR_999' >&2\nexit 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(failScript, 0o700); err != nil {
		t.Fatal(err)
	}
	finFail, err := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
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

	// Missing prlimit MUST fail closed as unavailable (never run unbounded).
	origPrlimit := lookupAcceptancePrlimitBin
	t.Cleanup(func() { lookupAcceptancePrlimitBin = origPrlimit })
	lookupAcceptancePrlimitBin = func() (string, error) { return "", errors.New("missing prlimit") }
	finNoLim, err := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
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
	if err != nil || finNoLim.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("missing prlimit must fail closed as unavailable, got %+v err=%v", finNoLim, err)
	}
	lookupAcceptancePrlimitBin = origPrlimit

	// Missing bwrap MUST fail closed as unavailable without host fallback!
	origLookup := lookupAcceptanceBwrapBin
	t.Cleanup(func() { lookupAcceptanceBwrapBin = origLookup })
	lookupAcceptanceBwrapBin = func() (string, error) { return "", errors.New("missing bwrap") }
	finUnavail, err := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
		RepoDir:       repoDir,
		RepoCommonDir: filepath.Join(repoDir, ".git"),
		Revision:      sha,
		CheckID:       "js_bundle",
		CheckKind:     domain.AcceptanceCheckKindArtifact,
		Profile:       "art",
		Command:       []string{failScript},
		Isolation:     acp.DeliveryCheckIsolationBwrap,
		Timeout:       10 * time.Second,
		Protected:     []string{repoDir, filepath.Join(repoDir, ".git")},
	})
	if err != nil || finUnavail.State != domain.AcceptanceCheckUnavailable {
		t.Fatalf("missing bwrap must fail closed as unavailable without host fallback, got %+v err=%v", finUnavail, err)
	}

	// Default external verifier mode works even when bwrap is absent, running on
	// a clean snapshot without .git and with a stripped token-free environment.
	extScript := filepath.Join(verifierDir, "ext.sh")
	if err := os.WriteFile(extScript, []byte("#!/bin/sh\ntest ! -e .git && test -f app.js && test -z \"$ARTEL_TOKEN_FILE\" && test -n \"$ARTEL_CHECK_TMPDB_DIR\" && echo 'external ok'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(extScript, 0o700); err != nil {
		t.Fatal(err)
	}
	finExt, err := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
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
	lookupAcceptanceBwrapBin = origLookup
	sleepScript := filepath.Join(verifierDir, "sleep.sh")
	if err := os.WriteFile(sleepScript, []byte("#!/bin/sh\nsleep 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture executable
	if err := os.Chmod(sleepScript, 0o700); err != nil {
		t.Fatal(err)
	}
	finTimeout, _ := RunIsolatedAcceptanceCheck(t.Context(), IsolatedAcceptanceCheckInput{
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
	_ = context.Background()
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
