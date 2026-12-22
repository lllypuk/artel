package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
	"golang.org/x/sys/unix"
)

func TestServeRefusesNonlocal(t *testing.T) {
	var out, diagnostic bytes.Buffer
	if serveTest(t, t.Context(), []string{"--listen", "0.0.0.0:7331"}, &out, &diagnostic) != 1 || out.Len() != 0 {
		t.Fatal("nonlocal bind accepted")
	}
	if serveTest(t, t.Context(), []string{"--bad"}, &out, &diagnostic) != 2 {
		t.Fatal("bad flags accepted")
	}
}

func TestBindFailure(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	base := t.TempDir()
	args := []string{"--listen", listener.Addr().String(), "--data-dir", filepath.Join(base, "data"), "--token-file", filepath.Join(base, "private", "token")}
	var out, diagnostic bytes.Buffer
	if serveTest(t, t.Context(), args, &out, &diagnostic) != 1 || out.Len() != 0 || strings.Contains(diagnostic.String(), base) {
		t.Fatal("occupied bind did not fail safely")
	}
	assertAbsent(t, filepath.Join(base, "data"))
	assertAbsent(t, filepath.Join(base, "private", "token"))
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected startup side effect at %s: %v", filepath.Base(path), err)
	}
}

func assertUnlocked(t *testing.T, data string) {
	t.Helper()
	lock, err := local.Acquire(data)
	if err != nil {
		t.Fatal("shutdown retained lock", err)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertDaemonResponse(t *testing.T, ctx context.Context, address, path, token string, status int) {
	t.Helper()
	if err := local.ListenAddress(address); err != nil {
		t.Fatal(err)
	}
	client := localtest.Daemon(t, "https://"+address).HTTPClient(time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// #nosec G704 -- Test-owned ephemeral loopback listener; address validated above.
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != status || token != "" && strings.Contains(string(body), token) {
		t.Fatal("invalid daemon response")
	}
}

func databaseIdentity(t *testing.T, data string) string {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(data, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, readErr := db.Snapshot(t.Context())
	closeErr := db.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("database read/close: %v %v", readErr, closeErr)
	}
	return snapshot.InstanceID
}

func TestDaemonLifecycle(t *testing.T) {
	base := t.TempDir()
	binary := filepath.Join(base, "arteld")
	buildTestDaemon(t, binary, base)
	t.Run("concurrent starts", func(t *testing.T) {
		checkConcurrentDaemonStarts(t, binary)
	})
	data := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	args := []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath}
	env := []string{"HOME=" + base, "XDG_DATA_HOME=" + filepath.Join(base, "xdg-data")}
	ownerDir := local.OwnerDirectory(base)
	var previous local.DaemonRecord
	var token string
	for iteration := range 3 {
		d := startTestDaemon(t, binary, args, env)
		record, err := local.ReadDaemonRecord(ownerDir)
		if err != nil || record.Endpoint != "https://"+d.address {
			t.Fatalf("discovery unavailable at readiness: %v", err)
		}
		current, err := local.ReadToken(tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		if iteration == 0 {
			token = current
		} else if token != current || previous.DatabaseInstanceID != record.DatabaseInstanceID ||
			previous.CertificateSHA256 == record.CertificateSHA256 {
			t.Fatal("restart changed durable identity or reused an instance certificate")
		}
		previous = record
		assertDaemonResponse(t, t.Context(), d.address, "/healthz", "", 200)
		assertDaemonResponse(t, t.Context(), d.address, "/v1/snapshot", token, 200)
		if secondLock, lockErr := local.Acquire(data); lockErr == nil {
			_ = secondLock.Close()
			t.Fatal("serving daemon did not keep its database directory locked")
		}
		cycleTestDaemon(t, d, ownerDir, iteration, token, base)
		if databaseIdentity(t, data) != record.DatabaseInstanceID {
			t.Fatal("discovery database identity differs from SQLite")
		}
		assertUnlocked(t, data)
	}
	// Invalid existing credentials are never overwritten.
	if err := os.WriteFile(tokenPath, []byte("invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, diagnostic bytes.Buffer
	if serveTest(t, t.Context(), args, &out, &diagnostic) != 1 || strings.Contains(diagnostic.String(), base) {
		t.Fatal("bad credential accepted or private path printed")
	}
}

func cycleTestDaemon(t *testing.T, d startedTestDaemon, ownerDir string, iteration int, token, base string) {
	t.Helper()
	switch iteration {
	case 0:
		if err := d.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		var status *exec.ExitError
		if err := d.cmd.Wait(); !errors.As(err, &status) || status.ExitCode() != -1 {
			t.Fatalf("expected hard shutdown: %v", err)
		}
		// Discovery survives a hard stop, but corrupt contents must not be trusted.
		path := filepath.Join(ownerDir, "instance.json")
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := local.ReadDaemonRecord(ownerDir); err == nil {
			t.Fatal("corrupt discovery accepted")
		}
	case 1:
		lock := filepath.Join(ownerDir, "owner.lock")
		if err := os.Rename(lock, lock+".displaced"); err != nil {
			t.Fatal(err)
		}
		var status *exec.ExitError
		if err := d.cmd.Wait(); !errors.As(err, &status) || status.ExitCode() != 1 ||
			!strings.Contains(d.diagnostic.String(), "daemon lifetime lock lost") {
			t.Fatalf("daemon did not stop on lock loss: %v", err)
		}
	default:
		stopTestDaemon(t, d, token, base)
	}
	d.cancel()
	if strings.Contains(d.diagnostic.String(), token) || strings.Contains(d.readyLine, token) {
		t.Fatal("credential in diagnostics")
	}
}

type startedTestDaemon struct {
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	address    string
	readyLine  string
	diagnostic *bytes.Buffer
}

func startTestDaemon(t *testing.T, binary string, args, env []string) startedTestDaemon {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	// #nosec G204 -- Executes test-built daemon with private paths and ephemeral port only.
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	if err = cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("daemon startup: %v (stderr: %q)", err, diagnostic.String())
	}
	address := strings.TrimSpace(strings.TrimPrefix(line, "arteld: listening "))
	localtest.RegisterDirectory(t, "https://"+address, local.OwnerDirectory(filepath.Dir(binary)))
	return startedTestDaemon{
		cmd:        cmd,
		cancel:     cancel,
		address:    address,
		readyLine:  line,
		diagnostic: &diagnostic,
	}
}

func stopTestDaemon(t *testing.T, d startedTestDaemon, token, base string) {
	t.Helper()
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := d.cmd.Wait(); err != nil {
		t.Fatalf("daemon shutdown: %v (stderr: %q)", err, d.diagnostic.String())
	}
	d.cancel()
	if strings.Contains(d.diagnostic.String(), token) || strings.Contains(d.diagnostic.String(), base) {
		t.Fatalf("sensitive material in diagnostics: %q", d.diagnostic.String())
	}
}

func fetchDaemonJSON[T any](t *testing.T, ctx context.Context, address, path, token string) T {
	t.Helper()
	if err := local.ListenAddress(address); err != nil {
		t.Fatal(err)
	}
	client := localtest.Daemon(t, "https://"+address).HTTPClient(2 * time.Second)
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	// #nosec G704 -- Test-owned ephemeral loopback listener; address validated above.
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != 200 {
		t.Fatalf("GET %s failed: status=%d err=%v body=%s", path, resp.StatusCode, readErr, body)
	}
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode %s: %v (%s)", path, err, body)
	}
	return out
}

func waitForLineCount(t *testing.T, path string, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		// #nosec G304 -- Test-owned temporary workspace path.
		data, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			if strings.TrimSpace(string(data)) != "" && len(lines) == want {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d lines in %s", want, path)
}

func assertLineCount(t *testing.T, path string, want int) {
	t.Helper()
	// #nosec G304 -- Test-owned temporary workspace path.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	lines := strings.Split(trimmed, "\n")
	if trimmed == "" || len(lines) != want {
		t.Fatalf("expected %d lines in %s, got %q", want, path, string(data))
	}
}

func tryACPLock(t *testing.T, data string) (acquired bool, closeFn func()) {
	t.Helper()
	// #nosec G304 -- Test-owned private data directory.
	file, err := os.OpenFile(filepath.Join(data, "acp.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G115 -- Valid open file descriptor.
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		_ = file.Close()
		return false, func() {}
	}
	if err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	return true, func() {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func assertACPLockState(t *testing.T, data string, wantHeld bool) {
	t.Helper()
	acquired, release := tryACPLock(t, data)
	release()
	if wantHeld && acquired {
		t.Fatal("expected acp.lock to be held")
	}
	if !wantHeld && !acquired {
		t.Fatal("expected acp.lock to be released")
	}
}

type restartTestEnv struct {
	base        string
	tmpDir      string
	data        string
	tokenPath   string
	workspace   string
	acpCfgPath  string
	arteldBin   string
	projectID   string
	requestID   string
	grantsDir   string
	daemonEnv   []string
	workerFree  []string
	withWorkers []string
}

func initRestartGitRepo(t *testing.T, base, workspace string) {
	t.Helper()
	gitEnv := []string{"HOME=" + base, "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	runGit := func(args ...string) {
		t.Helper()
		// #nosec G204 -- Fixed local git setup in test-owned workspace.
		c := exec.CommandContext(t.Context(), "git", append([]string{"-C", workspace}, args...)...)
		c.Env = gitEnv
		if out, gitErr := c.CombinedOutput(); gitErr != nil {
			t.Fatalf("git %v: %v %s", args, gitErr, out)
		}
	}
	runGit("init", "-q")
	if writeErr := os.WriteFile(filepath.Join(workspace, "base.txt"), []byte("base\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	runGit("add", "base.txt")
	runGit("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "base")
}

func setupRestartTestEnv(t *testing.T) restartTestEnv {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := filepath.Join(base, "tmp")
	data := filepath.Join(base, "data")
	tokenPath := filepath.Join(base, "private", "owner.token")
	workspace := filepath.Join(base, "workspace")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	for _, dir := range []string{tmpDir, workspace, coordHome, devHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	initRestartGitRepo(t, base, workspace)
	lock, err := local.Acquire(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	arteldBin := filepath.Join(base, "arteld")
	artelctlBin := filepath.Join(base, "artelctl")
	buildTestDaemon(t, arteldBin, base)
	// #nosec G204 -- Builds only this repository's CLI into a test-owned path.
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", artelctlBin, "../artelctl").CombinedOutput(); err != nil {
		t.Fatalf("build artelctl: %v %s", err, out)
	}

	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "internal", "acp", "testdata", "agent.py"))
	if err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(t.Context(), filepath.Join(data, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	projName := "Pilot"
	projRes, err := app.New(db).Execute(t.Context(), uuid.NewV4().String(), "POST", "/projects", app.Command{
		Action:   app.CreateProject,
		Name:     &projName,
		RootPath: &workspace,
	})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	reqRes, err := db.MutateRequest(t.Context(), store.RequestTarget{
		Actor:  domain.RequestOwner,
		Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID,
		Goal:      "verify worker-free restart reconciliation",
	})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	instanceID, err := db.RequestInstance(t.Context())
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cfg := acp.Config{
		Artelctl:           artelctlBin,
		TurnTimeoutSeconds: 60,
		Projects: map[string]acp.Project{
			proj.ID: {
				Coordinator: acp.Profile{
					Command: []string{python, script, "hang"},
					Home:    coordHome,
					Model:   "gpt-6.2-astra",
					Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
				},
				Developer: acp.Profile{
					Command: []string{python, script, "hang"},
					Home:    devHome,
					Model:   "gemini-pro-orchestrator-neon",
				},
			},
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	acpCfgPath := filepath.Join(base, "private", "acp.json")
	if err := local.WritePrivateFile(acpCfgPath, cfgBytes, false); err != nil {
		t.Fatal(err)
	}

	grantKey := sha256.Sum256([]byte(data + "\x00" + instanceID))
	grantsDir := filepath.Join(tmpDir, fmt.Sprintf("artel-acp-%x", grantKey[:16]))
	workerFree := []string{"--listen", "127.0.0.1:0", "--data-dir", data, "--token-file", tokenPath}
	withWorkers := append(append([]string{}, workerFree...), "--acp-config", acpCfgPath)
	return restartTestEnv{
		base:        base,
		tmpDir:      tmpDir,
		data:        data,
		tokenPath:   tokenPath,
		workspace:   workspace,
		acpCfgPath:  acpCfgPath,
		arteldBin:   arteldBin,
		projectID:   proj.ID,
		requestID:   req.ID,
		grantsDir:   grantsDir,
		daemonEnv:   []string{"HOME=" + base, "TMPDIR=" + tmpDir, "PATH=/usr/local/bin:/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"},
		workerFree:  workerFree,
		withWorkers: withWorkers,
	}
}

func assertReconciledBlocker(t *testing.T, live store.LiveMetrics, wantRunning, wantBlocked int) {
	t.Helper()
	if live.Counts.RunningAssignments != wantRunning || len(live.Running) != wantRunning {
		t.Fatalf("unexpected running state: %+v", live)
	}
	if live.Counts.BlockedAssignments != wantBlocked || len(live.Blocked) != wantBlocked {
		t.Fatalf("unexpected blocked state: %+v", live)
	}
	if wantBlocked == 1 {
		b := live.Blocked[0].Blocker
		if b.Kind != "daemon_restart" || b.Outcome == nil || *b.Outcome != "interrupted" ||
			b.FailureKind == nil || *b.FailureKind != "daemon_restart" ||
			b.TurnPhase == nil || *b.TurnPhase != "running" {
			t.Fatalf("unexpected restart blocker: %+v", b)
		}
	}
}

func assertReconciledReport(t *testing.T, rep store.RequestMetricsReport, wantRunning, wantBlocked int) {
	t.Helper()
	assertReconciledBlocker(t, rep.Live, wantRunning, wantBlocked)
	e := rep.Effort.Total
	if e.OpenTurns != 0 || e.UnknownDurationTurns != 1 || e.KnownDurationTurns != 0 ||
		e.TotalMS != nil || e.WallClockActiveMS != nil || e.PromptMS != nil ||
		e.PromptUnknownTurns != 1 || e.SetupMS == nil {
		t.Fatalf("unexpected reconciled effort: %+v", e)
	}
	if rep.Reliability.DaemonRestartInterruptions != 1 || rep.Reliability.BlockedTurns != 1 || rep.Reliability.OpenTurns != 0 {
		t.Fatalf("unexpected reliability after restart: %+v", rep.Reliability)
	}
}

func verifyCleanupFenceBlocksWorkerFreeStart(t *testing.T, env restartTestEnv) {
	t.Helper()
	cleanupLock, err := acp.AcquireCleanupLock(t.Context(), env.data)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Test-owned temporary request worktree path.
	pidRaw, err := os.ReadFile(filepath.Join(env.data+".worktrees", env.requestID, "fixture-adapter-pid"))
	if err != nil {
		_ = cleanupLock.Close()
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || pid <= 0 {
		_ = cleanupLock.Close()
		t.Fatalf("invalid adapter pid %q: %v", string(pidRaw), err)
	}
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid))); !errors.Is(err, os.ErrNotExist) {
		_ = cleanupLock.Close()
		t.Fatalf("adapter pid %d still exists after cleanup lock acquired: %v", pid, err)
	}

	shortCtx, cancelShort := context.WithTimeout(t.Context(), 300*time.Millisecond)
	var outB, diagB bytes.Buffer
	codeB := serveTest(t, shortCtx, env.workerFree, &outB, &diagB)
	cancelShort()
	if codeB != 1 || outB.Len() != 0 || diagB.String() != "arteld: ACP process cleanup still pending\n" || strings.Contains(diagB.String(), env.base) {
		_ = cleanupLock.Close()
		t.Fatalf("expected cleanup fence failure, got code=%d out=%q diag=%q", codeB, outB.String(), diagB.String())
	}
	dbB, err := store.Open(t.Context(), filepath.Join(env.data, "artel.sqlite"))
	if err != nil {
		_ = cleanupLock.Close()
		t.Fatal(err)
	}
	turnsB, err := dbB.ListACPTurns(t.Context(), store.ACPTurnFilter{RequestID: env.requestID})
	closeErrB := dbB.Close()
	if err != nil || closeErrB != nil || len(turnsB) != 1 || turnsB[0].Status != "open" || turnsB[0].Phase != "running" {
		_ = cleanupLock.Close()
		t.Fatalf("turn should remain open while cleanup lock is held: %+v err=%v close=%v", turnsB, err, closeErrB)
	}
	if err := os.RemoveAll(env.grantsDir); err != nil {
		_ = cleanupLock.Close()
		t.Fatal(err)
	}
	if err := cleanupLock.Close(); err != nil {
		t.Fatal(err)
	}
}

func verifyWorkerFreeRestartAndStats(t *testing.T, env restartTestEnv, token, turnsFile string) {
	t.Helper()
	d2 := startTestDaemon(t, env.arteldBin, env.workerFree, env.daemonEnv)
	reqRep2 := fetchDaemonJSON[store.RequestMetricsReport](t, t.Context(), d2.address, "/v1/stats/requests/"+env.requestID, token)
	assertReconciledReport(t, reqRep2, 0, 1)
	projRep2 := fetchDaemonJSON[store.ProjectMetricsReport](t, t.Context(), d2.address, "/v1/stats/projects/"+env.projectID, token)
	if projRep2.Live.Counts.RunningAssignments != 0 || projRep2.Live.Counts.BlockedAssignments != 1 ||
		projRep2.Effort.Total.TotalMS != nil || projRep2.Effort.Total.UnknownDurationTurns != 1 ||
		projRep2.Reliability.DaemonRestartInterruptions != 1 {
		t.Fatalf("unexpected project metrics after worker-free restart: live=%+v effort=%+v rel=%+v", projRep2.Live, projRep2.Effort.Total, projRep2.Reliability)
	}
	assertACPLockState(t, env.data, false)
	if _, err := os.Stat(env.grantsDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker-free startup touched grant directory %s: %v", env.grantsDir, err)
	}
	time.Sleep(120 * time.Millisecond)
	reqRep2Later := fetchDaemonJSON[store.RequestMetricsReport](t, t.Context(), d2.address, "/v1/stats/requests/"+env.requestID, token)
	if reqRep2Later.Effort.Total.TotalMS != nil || reqRep2Later.Effort.Total.WallClockActiveMS != nil ||
		reqRep2Later.Effort.Total.PromptMS != nil || *reqRep2Later.Effort.Total.SetupMS != *reqRep2.Effort.Total.SetupMS {
		t.Fatalf("effort drifted across downtime on worker-free daemon: before=%+v after=%+v", reqRep2.Effort.Total, reqRep2Later.Effort.Total)
	}
	assertLineCount(t, turnsFile, 1)
	stopTestDaemon(t, d2, token, env.base)
}

func verifyWorkersPreventReexecution(t *testing.T, env restartTestEnv, token, turnsFile string) {
	t.Helper()
	d3 := startTestDaemon(t, env.arteldBin, env.withWorkers, env.daemonEnv)
	assertACPLockState(t, env.data, true)
	time.Sleep(600 * time.Millisecond)
	assertLineCount(t, turnsFile, 1)
	reqRep3 := fetchDaemonJSON[store.RequestMetricsReport](t, t.Context(), d3.address, "/v1/stats/requests/"+env.requestID, token)
	assertReconciledReport(t, reqRep3, 0, 1)
	stopTestDaemon(t, d3, token, env.base)
	assertUnlocked(t, env.data)
	assertACPLockState(t, env.data, false)
}

func verifyBindFailureReleasesLocks(t *testing.T, env restartTestEnv) {
	t.Helper()
	occupied, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	var outE, diagE bytes.Buffer
	argsE := []string{"--listen", occupied.Addr().String(), "--data-dir", env.data, "--token-file", env.tokenPath, "--acp-config", env.acpCfgPath}
	if codeE := serveTest(t, t.Context(), argsE, &outE, &diagE); codeE != 1 || outE.Len() != 0 || strings.Contains(diagE.String(), env.base) {
		t.Fatalf("occupied bind with acp-config did not fail safely: code=%d out=%q diag=%q", codeE, outE.String(), diagE.String())
	}
	assertUnlocked(t, env.data)
	assertACPLockState(t, env.data, false)
}

func TestWorkerFreeRestartReconcilesOpenACPTurn(t *testing.T) {
	env := setupRestartTestEnv(t)
	turnsFile := filepath.Join(env.data+".worktrees", env.requestID, "fixture-turns")

	// Phase A: Run daemon with ACP workers and kill it while coordinator prompt is running.
	d1 := startTestDaemon(t, env.arteldBin, env.withWorkers, env.daemonEnv)
	token, err := local.ReadToken(env.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	waitForLineCount(t, turnsFile, 1)
	liveRep := fetchDaemonJSON[store.RequestMetricsReport](t, t.Context(), d1.address, "/v1/stats/requests/"+env.requestID, token)
	if liveRep.Live.Counts.RunningAssignments != 1 || len(liveRep.Live.Running) != 1 ||
		liveRep.Live.Running[0].TurnPhase != "running" || liveRep.Effort.Total.OpenTurns != 1 {
		t.Fatalf("expected running open turn before SIGKILL, got live=%+v effort=%+v", liveRep.Live, liveRep.Effort.Total)
	}
	if err := d1.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := d1.cmd.Wait(); err == nil {
		t.Fatal("expected SIGKILL wait error")
	}
	d1.cancel()

	// Phase B: Hold acp.lock after supervisor reaps adapter; verify worker-free startup refuses to bypass cleanup lock.
	verifyCleanupFenceBlocksWorkerFreeStart(t, env)

	// Phase C: Restart WITHOUT --acp-config; startup reconciles before serving stats and does not hold acp.lock or touch grant dirs.
	verifyWorkerFreeRestartAndStats(t, env, token, turnsFile)

	// Phase D: Restart WITH --acp-config; acp.lock stays held while running, blocked assignment does not re-execute, and locks release on SIGTERM.
	verifyWorkersPreventReexecution(t, env, token, turnsFile)

	// Phase E: Listener bind failure with --acp-config still releases both daemon.lock and acp.lock.
	verifyBindFailureReleasesLocks(t, env)

	if _, err := os.Stat(filepath.Join(env.workspace, "fixture-turns")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registered workspace received fixture-turns: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.workspace, "fixture-adapter-pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registered workspace received fixture-adapter-pid: %v", err)
	}
}

func seedPendingReviewRequest(t *testing.T, db *store.Store, root string) (projectID, requestID string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	projName := "proj-" + uuid.NewV4().String()[:6]
	mode := domain.ReviewModeRevmux
	projRes, err := app.New(db).Execute(t.Context(), uuid.NewV4().String(), "POST", "/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &root, ReviewMode: &mode,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	reqRes, err := db.MutateRequest(t.Context(), store.RequestTarget{
		Actor: domain.RequestOwner, Action: "create",
	}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: proj.ID, Goal: "reconcile pending reviews",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "start",
	}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.PinRequestWorkspace(t.Context(), store.RequestWorkspace{
		RequestID: req.ID, ProjectRoot: root, RepoCommonDir: filepath.Join(root, ".git"),
		BaseRevision: baseSHA, Branch: store.RequestWorkspaceBranchPrefix + req.ID, WorktreePath: filepath.Join(t.TempDir(), "wt"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.MarkRequestWorkspaceReady(t.Context(), req.ID, store.RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: filepath.Join(root, ".git", "worktrees", req.ID), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	addRes, err := db.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "add-card",
	}, uuid.NewV4().String(), store.RequestInput{Title: "Card"})
	if err != nil || json.Unmarshal(addRes.Body, &card) != nil {
		t.Fatalf("add-card failed: %v", err)
	}
	for _, move := range []struct {
		actor string
		in    store.RequestInput
	}{
		{card.ID, store.RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headSHA}},
		{domain.Coordinator, store.RequestInput{State: "done", ExpectedVersion: 3, Reason: "checked"}},
	} {
		if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: req.ID, Actor: move.actor, CardID: card.ID, Action: "move",
		}, uuid.NewV4().String(), move.in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: req.ID, Actor: domain.Coordinator, Action: "request-review",
	}, uuid.NewV4().String(), store.RequestInput{Revision: headSHA, Verification: "v1"}); err != nil {
		t.Fatal(err)
	}
	return proj.ID, req.ID
}

func TestStartupReconcilesUnservicedPendingReviews(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	unservicedProj, unservicedReq := seedPendingReviewRequest(t, db, filepath.Join(base, "repo-unserviced"))
	servicedProj, servicedReq := seedPendingReviewRequest(t, db, filepath.Join(base, "repo-serviced"))

	lock, err := reconcileStartupACP(t.Context(), dataDir, db, true, map[string]bool{servicedProj: true}, map[string]bool{servicedProj: true})
	if err != nil || lock == nil {
		t.Fatalf("reconcileStartupACP partial failed: lock=%v err=%v", lock, err)
	}
	_ = lock.Close()

	histU, err := db.ListRequestReviews(t.Context(), unservicedReq)
	if err != nil || len(histU) != 1 || histU[0].State != domain.RequestReviewError {
		t.Fatalf("expected unserviced project %s pending review error, got %+v %v", unservicedProj, histU, err)
	}
	histS, err := db.ListRequestReviews(t.Context(), servicedReq)
	if err != nil || len(histS) != 1 || histS[0].State != domain.RequestReviewPending {
		t.Fatalf("expected serviced project pending review preserved, got %+v %v", histS, err)
	}
	if _, err := db.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: unservicedReq, Actor: domain.Coordinator, Action: "close",
	}, uuid.NewV4().String(), store.RequestInput{Revision: strings.Repeat("b", 40), Verification: "v1", Summary: "s1"}); err == nil {
		t.Fatal("expected close blocked after unserviced pending reconciliation")
	}

	// Restarting without --acp-config (nil serviced map) reconciles remaining pending review too.
	lock, err = reconcileStartupACP(t.Context(), dataDir, db, false, nil, nil)
	if err != nil || lock != nil {
		t.Fatalf("reconcileStartupACP nil failed: lock=%v err=%v", lock, err)
	}
	histS, err = db.ListRequestReviews(t.Context(), servicedReq)
	if err != nil || len(histS) != 1 || histS[0].State != domain.RequestReviewError {
		t.Fatalf("expected worker-free startup to error remaining pending review, got %+v %v", histS, err)
	}
}

func seedQueuedEpicResearch(t *testing.T, db *store.Store, rootPath string) (projectID, goalID string) {
	t.Helper()
	projRes, err := db.Apply(t.Context(), store.Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects", Hash: rootPath}, func(snap *store.Snapshot) (store.Result, *store.Event, error) {
		p := domain.Project{
			ID:           uuid.NewV4().String(),
			Name:         filepath.Base(rootPath),
			RootPath:     rootPath,
			ReviewMode:   domain.ReviewModeCoordinator,
			Version:      1,
			QueueVersion: 1,
		}
		snap.Projects = append(snap.Projects, p)
		snap.Queues[p.ID] = []string{}
		body, _ := json.Marshal(p)
		return store.Result{Status: 201, Body: body}, &store.Event{Action: "project.create", ProjectID: p.ID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []store.Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	goalRes, err := db.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: proj.ID, Brief: "Startup reconcile research",
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: proj.ID, ExpectedVersion: 0, ProjectRoot: rootPath, RepoCommonDir: filepath.Join(rootPath, ".git"), BaseSHA: strings.Repeat("a", 40),
		Binding: store.EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("a", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	return proj.ID, goal.ID
}

// TestStartupReconcilesUnservicedEpicResearchSeparatelyFromReviews verifies
// that reconcileStartupACP reconciles queued research against configured
// coordinator projects (not revmux review projects), preserving coordinator-
// only projects while failing unconfigured projects and ACP-disabled restarts.
func TestStartupReconcilesUnservicedEpicResearchSeparatelyFromReviews(t *testing.T) {
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	coordOnlyProj, coordOnlyGoal := seedQueuedEpicResearch(t, db, filepath.Join(base, "repo-coord-only"))
	missingProj, missingGoal := seedQueuedEpicResearch(t, db, filepath.Join(base, "repo-missing"))

	// Reviews map is empty, coordinators map contains coordOnlyProj:
	// coordOnlyProj must stay queued while missingProj fails with coordinator_profile_not_configured.
	lock, err := reconcileStartupACP(t.Context(), dataDir, db, true, map[string]bool{}, map[string]bool{coordOnlyProj: true})
	if err != nil || lock == nil {
		t.Fatalf("reconcileStartupACP coordinator-only failed: lock=%v err=%v", lock, err)
	}
	_ = lock.Close()

	vCoord, err := db.ReadEpicGoal(t.Context(), coordOnlyProj, coordOnlyGoal)
	if err != nil || vCoord.Research == nil || vCoord.Research.State != domain.EpicResearchQueued {
		t.Fatalf("expected coordinator-only project research preserved, got %+v err=%v", vCoord.Research, err)
	}
	vMissing, err := db.ReadEpicGoal(t.Context(), missingProj, missingGoal)
	if err != nil || vMissing.Research == nil || vMissing.Research.State != domain.EpicResearchFailed || vMissing.Research.ReasonCode != "coordinator_profile_not_configured" {
		t.Fatalf("expected missing coordinator project research failed, got %+v err=%v", vMissing.Research, err)
	}

	// Restart without --acp-config (nil maps) fails remaining queued research with acp_not_configured.
	lock, err = reconcileStartupACP(t.Context(), dataDir, db, false, nil, nil)
	if err != nil || lock != nil {
		t.Fatalf("reconcileStartupACP nil failed: lock=%v err=%v", lock, err)
	}
	vCoord, err = db.ReadEpicGoal(t.Context(), coordOnlyProj, coordOnlyGoal)
	if err != nil || vCoord.Research == nil || vCoord.Research.State != domain.EpicResearchFailed || vCoord.Research.ReasonCode != "acp_not_configured" {
		t.Fatalf("expected ACP-disabled startup to fail queued research, got %+v err=%v", vCoord.Research, err)
	}
}

func startInProcessDaemon(t *testing.T, args []string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	pr, pw := io.Pipe()
	var errBuf bytes.Buffer
	done := make(chan int, 1)
	scope := newTestScope(t)
	go func() {
		code := serveInScope(ctx, args, pw, &errBuf, scope, nil)
		_ = pw.Close()
		done <- code
	}()
	scanner := bufio.NewScanner(pr)
	if !scanner.Scan() {
		cancel()
		code := <-done
		t.Fatalf("daemon did not report listening address (code=%d stderr=%s)", code, errBuf.String())
	}
	line := strings.TrimSpace(scanner.Text())
	addr, ok := strings.CutPrefix(line, "arteld: listening ")
	if !ok || addr == "" {
		cancel()
		<-done
		t.Fatalf("unexpected daemon startup line: %q", line)
	}
	stop := func() {
		cancel()
		_ = pr.Close()
		if code := <-done; code != 0 {
			t.Fatalf("daemon exited with code %d: %s", code, errBuf.String())
		}
	}
	localtest.RegisterDirectory(t, "https://"+addr, local.OwnerDirectory(scope.lockBase))
	return addr, stop
}

func daemonJSON(t *testing.T, method, addr, path, token, idempotencyKey, body string, wantStatus int) []byte {
	t.Helper()
	if err := local.ListenAddress(addr); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, "https://"+addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
		req.Header.Set("Content-Type", "application/json")
	}
	client := localtest.Daemon(t, "https://"+addr).HTTPClient(5 * time.Second)
	// #nosec G704 -- Test-owned ephemeral loopback daemon listener validated above.
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: got %d want %d: %s", method, path, resp.StatusCode, wantStatus, string(data))
	}
	return data
}

func initDaemonTestRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		// #nosec G204 -- Fixed git binary on test-owned temp directory.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + repoDir,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Artel Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Artel Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")
}

func writeDaemonTestACPConfig(t *testing.T, base, projectID, marker string) (acpCfgPath, toolsDir string) {
	t.Helper()
	toolsDir = filepath.Join(base, "tools")
	coordHome := filepath.Join(base, "coord-home")
	devHome := filepath.Join(base, "dev-home")
	for _, d := range []string{toolsDir, coordHome, devHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExec := func(name string) string {
		p := filepath.Join(toolsDir, name)
		// #nosec G306 -- Test-owned executable script fixture.
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho ran >> '"+marker+"'\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	acpCfg := acp.Config{
		Artelctl:           writeExec("artelctl"),
		TurnTimeoutSeconds: 600,
		Projects: map[string]acp.Project{
			projectID: {
				Coordinator: acp.Profile{Command: []string{writeExec("coord-adapter")}, Home: coordHome, Model: "secret-coord-model"},
				Developer:   acp.Profile{Command: []string{writeExec("dev-adapter")}, Home: devHome, Model: "secret-dev-model"},
			},
		},
	}
	cfgBytes, err := json.Marshal(acpCfg)
	if err != nil {
		t.Fatal(err)
	}
	acpCfgPath = filepath.Join(base, "private", "acp.json")
	if err := local.WritePrivateFile(acpCfgPath, cfgBytes, false); err != nil {
		t.Fatal(err)
	}
	return acpCfgPath, toolsDir
}

func TestServeProjectReadinessWiring(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(base, "data")
	tokenFile := filepath.Join(base, "private", "owner.token")
	repoDir := filepath.Join(base, "repo")
	initDaemonTestRepo(t, repoDir)

	// 1. First start without --acp-config: register project, list via /v1/projects,
	// verify readiness reports acp_config_loaded=false and ready=false.
	addr, stop := startInProcessDaemon(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile})
	token, err := local.ReadToken(tokenFile)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	createBody, _ := json.Marshal(map[string]any{"name": "PilotRepo", "root_path": repoDir, "review_mode": "coordinator"})
	created := daemonJSON(t, http.MethodPost, addr, "/v1/projects", token, uuid.NewV4().String(), string(createBody), http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(created, &proj); err != nil {
		stop()
		t.Fatal(err)
	}

	listBody := daemonJSON(t, http.MethodGet, addr, "/v1/projects", token, "", "", http.StatusOK)
	var list struct {
		Items []app.ProjectSummary `json:"items"`
	}
	if err := json.Unmarshal(listBody, &list); err != nil || len(list.Items) != 1 || list.Items[0].ID != proj.ID {
		stop()
		t.Fatalf("unexpected /v1/projects response: %s %v", string(listBody), err)
	}

	readinessBody := daemonJSON(t, http.MethodGet, addr, "/v1/projects/"+proj.ID+"/readiness", token, "", "", http.StatusOK)
	var rep app.ProjectReadinessReport
	if err := json.Unmarshal(readinessBody, &rep); err != nil {
		stop()
		t.Fatal(err)
	}
	if rep.Ready || rep.Configured.ACPConfigLoaded || rep.Checks.Workspace.Status != app.CheckPass {
		stop()
		t.Fatalf("unexpected first-start readiness: %+v", rep)
	}
	stop()

	// 2. Write private --acp-config and restart daemon: readiness now reports ready=true
	// without executing any configured adapter or artelctl.
	marker := filepath.Join(base, "executed.marker")
	acpCfgPath, toolsDir := writeDaemonTestACPConfig(t, base, proj.ID, marker)
	addr2, stop2 := startInProcessDaemon(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile, "--acp-config", acpCfgPath})
	defer stop2()

	readinessBody2 := daemonJSON(t, http.MethodGet, addr2, "/v1/projects/"+proj.ID+"/readiness", token, "", "", http.StatusOK)
	var rep2 app.ProjectReadinessReport
	if err := json.Unmarshal(readinessBody2, &rep2); err != nil {
		t.Fatal(err)
	}
	if !rep2.Ready || !rep2.Configured.ACPConfigLoaded || !rep2.Configured.ACPProjectConfigured ||
		rep2.Checks.ACP.Status != app.CheckPass || rep2.Checks.Review.Status != app.CheckNotRequired {
		t.Fatalf("expected ready=true after restart with --acp-config, got %+v", rep2)
	}
	if strings.Contains(string(readinessBody2), "secret-coord-model") || strings.Contains(string(readinessBody2), toolsDir) {
		t.Fatalf("daemon readiness leaked private config details: %s", string(readinessBody2))
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("daemon readiness executed a configured binary")
	}
}

// Observable failure: Production arteld fails to wire DeliveryGroupService in
// local-only mode, loses grouping policy/groups across daemon restart, or fails
// to fail-closed on external delivery without a target.
func TestServeDeliveryGroupsLocalOnlyWiringAndRestart(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(base, "data")
	tokenFile := filepath.Join(base, "private", "owner.token")
	repoDir := filepath.Join(base, "repo")
	initDaemonTestRepo(t, repoDir)
	// #nosec G204 -- Fixed git binary on test-owned temp directory.
	if out, err := exec.CommandContext(t.Context(), "git", "-C", repoDir, "branch", "-M", "main").CombinedOutput(); err != nil {
		t.Fatalf("rename default branch to main: %v %s", err, out)
	}

	addr, stop := startInProcessDaemon(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile})
	token, err := local.ReadToken(tokenFile)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	createBody, _ := json.Marshal(map[string]any{"name": "GroupDaemonRepo", "root_path": repoDir, "review_mode": "coordinator"})
	created := daemonJSON(t, http.MethodPost, addr, "/v1/projects", token, uuid.NewV4().String(), string(createBody), http.StatusCreated)
	var proj domain.Project
	if err := json.Unmarshal(created, &proj); err != nil {
		stop()
		t.Fatal(err)
	}

	// Update grouping policy and create a delivery group with one request.
	daemonJSON(t, http.MethodPut, addr, "/v1/projects/"+proj.ID+"/delivery-grouping-policy", token, uuid.NewV4().String(),
		`{"expected_version":0,"default_mode":"auto","allowed_modes":["auto","separate_prs"]}`, http.StatusOK)
	reqBody := daemonJSON(t, http.MethodPost, addr, "/acp/v1/requests", token, uuid.NewV4().String(),
		`{"project_id":"`+proj.ID+`","goal":"Local group check"}`, http.StatusOK)
	var req domain.Request
	if err := json.Unmarshal(reqBody, &req); err != nil {
		stop()
		t.Fatal(err)
	}
	grpBody := daemonJSON(t, http.MethodPost, addr, "/acp/v1/projects/"+proj.ID+"/delivery-groups", token, uuid.NewV4().String(),
		`{"selection_kind":"goal","goal":"Verify daemon wiring","requested_mode":"separate_prs","members":[{"request_id":"`+req.ID+`"}]}`, http.StatusOK)
	var grp domain.DeliveryGroupDetail
	if err := json.Unmarshal(grpBody, &grp); err != nil {
		stop()
		t.Fatal(err)
	}
	stop()

	// Restart real daemon and confirm durable policy, live Git group show, and fail-closed local-only mode.
	addr2, stop2 := startInProcessDaemon(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--token-file", tokenFile})
	defer stop2()

	polRaw := daemonJSON(t, http.MethodGet, addr2, "/v1/projects/"+proj.ID+"/delivery-grouping-policy", token, "", "", http.StatusOK)
	var pol domain.ProjectDeliveryGroupingPolicy
	if err := json.Unmarshal(polRaw, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Version != 1 || pol.RuntimeExternalDeliveryEnabled || pol.RuntimeDeliveryScope != domain.RuntimeDeliveryScopeLocal {
		t.Fatalf("unexpected persisted grouping policy after restart: %+v", pol)
	}
	showRaw := daemonJSON(t, http.MethodGet, addr2, "/acp/v1/delivery-groups/"+grp.Group.ID, token, "", "", http.StatusOK)
	var show domain.DeliveryGroupDetail
	if err := json.Unmarshal(showRaw, &show); err != nil {
		t.Fatal(err)
	}
	if show.Git == nil || !show.Git.Healthy || show.Git.LiveTargetHead == "" {
		t.Fatalf("expected live git status after daemon restart, got %+v", show.Git)
	}
	// Production daemon must fail closed on external delivery even when group exists.
	daemonJSON(t, http.MethodPost, addr2, "/acp/v1/delivery-groups/"+grp.Group.ID+"/reconcile", token, uuid.NewV4().String(), `{}`, http.StatusConflict)
}

func TestServeRejectsInvalidDeliveryChecksConfig(t *testing.T) {
	// Observable failure: arteld starts with an invalid delivery_checks block
	// (unknown default check name or timeout > 60s) or leaks configured names/paths
	// in its startup error diagnostic.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewV4().String()
	raw := `{"artelctl":"/test/artelctl","projects":{"` + id + `":{` +
		`"coordinator":{"command":["/test/adapter"],"home":"/test/coord-home","model":"m"},` +
		`"developer":{"command":["/test/adapter"],"home":"/test/dev-home","model":"m"},` +
		`"delivery_checks":{"default":"missing-check","timeout_seconds":30,"checks":{"smoke":{"command":["/srv/private/check.sh"]}}}` +
		`}}}`
	cfgPath := filepath.Join(base, "private", "acp.json")
	if err := local.WritePrivateFile(cfgPath, []byte(raw), false); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := serveTest(t, t.Context(), []string{
		"--listen", "127.0.0.1:0",
		"--data-dir", filepath.Join(base, "data"),
		"--token-file", filepath.Join(base, "private", "owner.token"),
		"--acp-config", cfgPath,
	}, &out, &errBuf)
	if code != 1 || out.Len() != 0 {
		t.Fatalf("expected startup failure (code 1, empty stdout), got code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}
	for _, secret := range []string{"missing-check", "/srv/private/check.sh", "smoke"} {
		if strings.Contains(errBuf.String(), secret) {
			t.Fatalf("startup diagnostic leaked %q: %s", secret, errBuf.String())
		}
	}
}
