package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/local"
)

type startupCandidate struct {
	cmd        *exec.Cmd
	firstLine  *bufio.Reader
	diagnostic bytes.Buffer
	data       string
	token      string
}

func launchStartupCandidate(t *testing.T, ctx context.Context, binary, address string) *startupCandidate {
	t.Helper()
	dir := t.TempDir()
	candidate := &startupCandidate{data: filepath.Join(dir, "data"), token: filepath.Join(dir, "config", "owner.token")}
	// #nosec G204 -- Test daemon and paths are private to the test.
	cmd := exec.CommandContext(ctx, binary, "--listen", address, "--data-dir", candidate.data, "--token-file", candidate.token)
	cmd.Env = []string{"HOME=" + dir, "XDG_DATA_HOME=" + filepath.Join(dir, "xdg"), "XDG_CONFIG_HOME=" + filepath.Join(dir, "config")}
	cmd.Stderr = &candidate.diagnostic
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	candidate.cmd = cmd
	candidate.firstLine = bufio.NewReader(pipe)
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return candidate
}

func checkConcurrentDaemonStarts(t *testing.T, binary string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	port := openTestListener(t)
	address := port.Addr().String()
	if err := port.Close(); err != nil {
		t.Fatal(err)
	}
	candidates := []*startupCandidate{
		launchStartupCandidate(t, ctx, binary, address),
		launchStartupCandidate(t, ctx, binary, "127.0.0.1:0"),
	}
	var winner *startupCandidate
	for _, candidate := range candidates {
		line, _ := candidate.firstLine.ReadString('\n')
		if strings.HasPrefix(line, "arteld: listening ") {
			if winner != nil {
				t.Fatal("two daemons reached readiness in the same owner scope")
			}
			winner = candidate
			continue
		}
		var exit *exec.ExitError
		if err := candidate.cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			!strings.Contains(candidate.diagnostic.String(), "owner lock held") {
			t.Fatalf("expected owner lock conflict: %v (%s)", err, &candidate.diagnostic)
		}
		assertAbsent(t, candidate.data)
		assertAbsent(t, candidate.token)
	}
	if winner == nil {
		t.Fatal("neither daemon reached readiness")
	}
	if err := winner.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := winner.cmd.Wait(); err != nil {
		t.Fatalf("stop winning daemon: %v", err)
	}
}

func openTestListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func TestKnownLegacyConflictLeavesStateUntouched(t *testing.T) {
	t.Run("data lock", func(t *testing.T) {
		legacy := filepath.Join(t.TempDir(), "legacy")
		lock, err := local.Acquire(legacy)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		scope := newTestScope(t)
		scope.legacyDirs = []string{legacy}
		assertLegacyStartupRejected(t, scope, "legacy data directory is locked")
	})
	t.Run("listening address", func(t *testing.T) {
		scope := newTestScope(t)
		scope.legacyAddress = openTestListener(t).Addr().String()
		assertLegacyStartupRejected(t, scope, "legacy API address is occupied")
	})
}

func assertLegacyStartupRejected(t *testing.T, scope daemonScope, diagnostic string) {
	t.Helper()
	base := t.TempDir()
	data, token := filepath.Join(base, "data"), filepath.Join(base, "private", "token")
	var out, errOut bytes.Buffer
	args := []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", token}
	if serveInScope(t.Context(), args, &out, &errOut, scope, nil) != 1 ||
		out.Len() != 0 || !strings.Contains(errOut.String(), diagnostic) {
		t.Fatalf("unexpected legacy conflict result: %s %s", &out, &errOut)
	}
	assertAbsent(t, data)
	assertAbsent(t, token)
}

func TestStartupRejectsTokenCollisionWithOwnerControlFiles(t *testing.T) {
	for _, tc := range []struct {
		name        string
		target      string
		preexisting bool
	}{
		{name: "absent instance.json", target: "instance.json", preexisting: false},
		{name: "preexisting instance.json token", target: "instance.json", preexisting: true},
		{name: "absent owner.lock", target: "owner.lock", preexisting: false},
		{name: "preexisting owner.lock token", target: "owner.lock", preexisting: true},
		{name: "owner directory itself", target: "", preexisting: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := newTestScope(t)
			ownerDir := local.OwnerDirectory(scope.lockBase)
			tokenPath := ownerDir
			if tc.target != "" {
				tokenPath = filepath.Join(ownerDir, tc.target)
			}
			var wantBytes []byte
			if tc.preexisting {
				if err := os.MkdirAll(ownerDir, 0o700); err != nil {
					t.Fatal(err)
				}
				wantBytes = []byte(strings.Repeat("a", 64) + "\n")
				if err := os.WriteFile(tokenPath, wantBytes, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			base := t.TempDir()
			dataDir := filepath.Join(base, "data")
			var out, errOut bytes.Buffer
			code := serveInScope(t.Context(), []string{
				"--listen", "127.0.0.1:0",
				"--data-dir", dataDir,
				"--token-file", tokenPath,
			}, &out, &errOut, scope, nil)
			if code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "token file conflicts with daemon discovery or lock path") {
				t.Fatalf("unexpected collision result: code=%d out=%q err=%q", code, out.String(), errOut.String())
			}
			assertAbsent(t, dataDir)
			if tc.preexisting {
				// #nosec G304 -- Test-owned temporary path created above.
				got, err := os.ReadFile(tokenPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, wantBytes) {
					t.Fatalf("existing token file was modified: got=%q want=%q", got, wantBytes)
				}
				if tc.target == "instance.json" {
					assertAbsent(t, filepath.Join(ownerDir, "owner.lock"))
				}
			} else {
				assertAbsent(t, ownerDir)
			}
		})
	}
}

func TestHTTPAdmissionRejectsDisplacedLockWithoutMonitorTick(t *testing.T) {
	for _, lockName := range []string{"owner.lock", "daemon.lock"} {
		t.Run(lockName, func(t *testing.T) {
			root := t.TempDir()
			ownerDir := local.OwnerDirectory(root)
			dataDir := filepath.Join(root, "data")
			ownerLock, err := local.AcquireOwner(ownerDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ownerLock.Close() })
			dataLock, err := local.Acquire(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dataLock.Close() })

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			// Deliberately use checkDaemonLocks directly without watchDaemonLocks so
			// no 100ms monitor ticker runs during the test.
			check := checkDaemonLocks(ctx, cancel, []*local.Lock{ownerLock, dataLock})

			listener := openTestListener(t)
			addr := listener.Addr().String()
			dbID := uuid.NewV4().String()
			record, tlsCfg, err := local.NewDaemonTLS(addr, dbID)
			if err != nil {
				t.Fatal(err)
			}
			if err := local.PublishDaemonRecord(ownerDir, ownerLock, record); err != nil {
				t.Fatal(err)
			}
			token := strings.Repeat("b", 64)
			var writes atomic.Int64
			inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writes.Add(1)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			})
			srv := &http.Server{
				Handler:           guardAdmission(check, api.Protect(token, addr, inner, record)),
				ReadHeaderTimeout: time.Second,
				ErrorLog:          log.New(io.Discard, "", 0),
			}
			stopped := make(chan error, 1)
			go func() { stopped <- srv.Serve(tls.NewListener(listener, tlsCfg)) }()
			t.Cleanup(func() {
				_ = srv.Close()
				if err := <-stopped; !errors.Is(err, http.ErrServerClosed) {
					t.Errorf("stop TLS server: %v", err)
				}
			})

			conn, err := local.DiscoverDaemonIn("", ownerDir)
			if err != nil {
				t.Fatal(err)
			}
			client := conn.HTTPClient(2 * time.Second)
			defer client.CloseIdleConnections()

			sendPost := func() (int, string) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, conn.Endpoint()+"/v1/write", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				// #nosec G704 -- Ephemeral loopback listener verified by DiscoverDaemonIn.
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					t.Fatal(readErr)
				}
				return resp.StatusCode, string(body)
			}

			if status, body := sendPost(); status != http.StatusOK || writes.Load() != 1 {
				t.Fatalf("expected admitted POST before displacement, got status=%d body=%q writes=%d", status, body, writes.Load())
			}

			lockPath := filepath.Join(ownerDir, "owner.lock")
			if lockName == "daemon.lock" {
				lockPath = filepath.Join(dataDir, "daemon.lock")
			}
			if err := os.Rename(lockPath, lockPath+".displaced"); err != nil {
				t.Fatal(err)
			}

			status, body := sendPost()
			if status != http.StatusServiceUnavailable || !strings.Contains(body, "daemon_unavailable") {
				t.Fatalf("expected immediate 503 daemon_unavailable after displacing %s, got status=%d body=%q", lockName, status, body)
			}
			if writes.Load() != 1 {
				t.Fatalf("write handler executed after displacing %s: writes=%d", lockName, writes.Load())
			}
			if !errors.Is(context.Cause(ctx), errDaemonLockLost) {
				t.Fatalf("expected context cause errDaemonLockLost, got %v", context.Cause(ctx))
			}
		})
	}
}

func TestStartupWithExplicitAbsolutePathsWithoutHomeOrRelativeXDG(t *testing.T) {
	t.Run("knownLegacyDirectories handles unset HOME and relative XDG", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_DATA_HOME", "")
		if dirs := knownLegacyDirectories(); len(dirs) != 0 {
			t.Fatalf("expected no legacy dirs without HOME/XDG, got %v", dirs)
		}
		t.Setenv("XDG_DATA_HOME", "relative/xdg")
		if dirs := knownLegacyDirectories(); len(dirs) != 0 {
			t.Fatalf("expected relative XDG_DATA_HOME to be ignored, got %v", dirs)
		}
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
		dirs := knownLegacyDirectories()
		want := []string{local.DefaultDataDir(home)}
		if !slices.Equal(dirs, want) {
			t.Fatalf("expected deduplicated legacy dirs %v, got %v", want, dirs)
		}
	})

	t.Run("serveInScope starts with explicit absolute paths", func(t *testing.T) {
		t.Setenv("HOME", "")
		t.Setenv("XDG_DATA_HOME", "relative/xdg")
		base := t.TempDir()
		scope := daemonScope{lockBase: filepath.Join(base, "scope")}
		dataDir := filepath.Join(base, "data")
		tokenFile := filepath.Join(base, "private", "owner.token")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pr, pw := io.Pipe()
		var errOut bytes.Buffer
		done := make(chan int, 1)
		go func() {
			defer func() { _ = pw.Close() }()
			done <- serveInScope(ctx, []string{
				"--listen", "127.0.0.1:0",
				"--data-dir", dataDir,
				"--token-file", tokenFile,
			}, pw, &errOut, scope, nil)
		}()

		line, err := bufio.NewReader(pr).ReadString('\n')
		_ = pr.Close()
		cancel()
		code := <-done
		if err != nil || !strings.HasPrefix(line, "arteld: listening ") || code != 0 {
			t.Fatalf("daemon did not start cleanly without HOME / with relative XDG: code=%d line=%q err=%v stderr=%q", code, line, err, errOut.String())
		}
	})
}
