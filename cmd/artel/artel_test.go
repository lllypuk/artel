package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
	"github.com/lllypuk/artel/internal/version"
)

func initTempGitRepoForArtelTest(t *testing.T) (repoDir, headSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) string {
		// #nosec G204 -- test helper runs trusted git against t.TempDir().
		cmd := exec.CommandContext(t.Context(), gitBin, append([]string{"-C", repoDir}, args...)...)
		cmd.Env = []string{
			"PATH=" + local.TrustedSystemPATH,
			"HOME=" + t.TempDir(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@local",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@local",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "init")
	return repoDir, runGit("rev-parse", "HEAD")
}

func writePrivateOwnerToken(t *testing.T) (tokFile, secret string) {
	t.Helper()
	priv := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile = filepath.Join(priv, "owner.token")
	secret, err := local.InitToken(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	return tokFile, secret
}

func writeFakeArteldBin(t *testing.T) string {
	t.Helper()
	fakeBin := filepath.Join(t.TempDir(), "arteld")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- test fixture requires executable bit for fake arteld binary.
	if err := os.Chmod(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	return fakeBin
}

func TestArtelHelpVersionAndBadCommand(t *testing.T) {
	var errOut bytes.Buffer
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()

	tmpOut, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tmpOut.Close() }()

	if rc := runArtel([]string{"--version"}, pr, tmpOut, &errOut); rc != 0 {
		t.Fatalf("--version rc=%d err=%q", rc, errOut.String())
	}
	data, _ := os.ReadFile(tmpOut.Name())
	if strings.TrimSpace(string(data)) != "artel "+version.Release {
		t.Fatalf("--version=%q want %q", strings.TrimSpace(string(data)), "artel "+version.Release)
	}
	if rc := runArtel([]string{"unknown-subcmd"}, pr, tmpOut, &errOut); rc != 2 {
		t.Fatalf("unknown subcmd rc=%d want 2", rc)
	}
}

func TestArtelNoArgsUsesEmbeddedTUICLI(t *testing.T) {
	tokFile, _ := writePrivateOwnerToken(t)
	origOpen := openArtelTerminal
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() {
		openArtelTerminal = origOpen
		discoverArtelDaemon = origDiscover
	})

	calledEmbedded := false
	openArtelTerminal = func(_, _ *os.File) (tui.Screen, error) {
		calledEmbedded = true
		return nil, os.ErrInvalid
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()

	var errOut bytes.Buffer
	rc := runArtel([]string{"--token-file", tokFile}, pr, pw, &errOut)
	if rc != 1 || !calledEmbedded {
		t.Fatalf("expected embedded TUI entrypoint invocation, got rc=%d called=%v err=%q", rc, calledEmbedded, errOut.String())
	}
}

func TestArtelRun401AndDeclinedStartNeverLaunchDaemon(t *testing.T) {
	repoDir, _ := initTempGitRepoForArtelTest(t)
	tokFile, _ := writePrivateOwnerToken(t)
	fakeBin := writeFakeArteldBin(t)

	origDiscover := discoverArtelDaemon
	origStart := startLocalDaemonFn
	t.Cleanup(func() {
		discoverArtelDaemon = origDiscover
		startLocalDaemonFn = origStart
	})

	var starts atomic.Int32
	startLocalDaemonFn = func(_ []string, _ string) error {
		starts.Add(1)
		return nil
	}

	srv401 := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "unauthorized", "message": "bad token"})
	}))
	defer srv401.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv401.URL), nil
	}
	var out, errOut bytes.Buffer
	rc := runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "--arteld", fakeBin, "Fix bug"}, strings.NewReader("y\n"), &out, &errOut)
	if rc != 1 || starts.Load() != 0 || !strings.Contains(errOut.String(), "401") {
		t.Fatalf("401 must never start daemon: rc=%d starts=%d out=%q err=%q", rc, starts.Load(), out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	// Server returns 503/unexpected error on /healthz (not ErrDaemonDiscoveryNotFound / connection refused) -> NEVER offer/start daemon.
	srvTimeout := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": "timeout", "message": "gateway timeout"})
	}))
	defer srvTimeout.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srvTimeout.URL), nil
	}
	rc = runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "--arteld", fakeBin, "Fix bug"}, strings.NewReader("y\n"), &out, &errOut)
	if rc != 1 || starts.Load() != 0 || strings.Contains(out.String(), "[Y/n]") {
		t.Fatalf("timeout/504 must never offer or start daemon: rc=%d starts=%d out=%q err=%q", rc, starts.Load(), out.String(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return local.DaemonConnection{}, local.ErrDaemonDiscoveryNotFound
	}
	// 1. Missing acp.json beside token-file MUST NOT offer/start a manual-only daemon!
	rc = runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "--data-dir", t.TempDir(), "--arteld", fakeBin, "Fix bug"}, strings.NewReader("y\n"), &out, &errOut)
	if rc != 1 || starts.Load() != 0 || !strings.Contains(errOut.String(), "artelctl init --apply") {
		t.Fatalf("missing acp.json must direct to artelctl init --apply without starting daemon: rc=%d starts=%d out=%q err=%q", rc, starts.Load(), out.String(), errOut.String())
	}

	// 2. With acp.json present beside token-file, declining [Y/n] prints shell-quoted command and does not start.
	if err := os.WriteFile(filepath.Join(filepath.Dir(tokFile), "acp.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	rc = runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "--data-dir", t.TempDir(), "--arteld", fakeBin, "Fix bug"}, strings.NewReader("n\n"), &out, &errOut)
	if rc != 1 || starts.Load() != 0 || !strings.Contains(out.String(), fakeBin) || !strings.Contains(out.String(), "[Y/n]") {
		t.Fatalf("declined start must print command and not start: rc=%d starts=%d out=%q err=%q", rc, starts.Load(), out.String(), errOut.String())
	}
}

func TestArtelRunConfirmedLocalStartWhenStopped(t *testing.T) {
	repoDir, _ := initTempGitRepoForArtelTest(t)
	tokFile, _ := writePrivateOwnerToken(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(tokFile), "acp.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeBin := writeFakeArteldBin(t)

	origDiscover := discoverArtelDaemon
	origStart := startLocalDaemonFn
	t.Cleanup(func() {
		discoverArtelDaemon = origDiscover
		startLocalDaemonFn = origStart
	})

	projID := uuid.NewV4().String()
	srvReady := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []app.ProjectSummary{{ID: projID, Name: "demo", RootPath: repoDir}}})
		case r.URL.Path == "/v1/projects/"+projID+"/readiness":
			_ = json.NewEncoder(w).Encode(app.ProjectReadinessReport{
				Ready:      true,
				Project:    app.ProjectSummary{ID: projID, Name: "demo", RootPath: repoDir},
				Configured: app.ProjectConfiguredSummary{BindingSource: app.BindingSourceDurable, DeveloperProfileConfigured: true},
			})
		case r.URL.Path == "/acp/v1/requests" && r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(domain.Request{ID: uuid.NewV4().String(), ShortID: 42, ProjectID: projID, State: "todo"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srvReady.Close()

	var starts atomic.Int32
	var started atomic.Bool
	startLocalDaemonFn = func(cmd []string, _ string) error {
		starts.Add(1)
		started.Store(true)
		if len(cmd) < 3 || cmd[0] != "/usr/bin/env" || !strings.HasPrefix(cmd[1], "PATH=") {
			t.Errorf("untrusted start command: %v", cmd)
		}
		return nil
	}
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		if !started.Load() {
			return local.DaemonConnection{}, local.ErrDaemonDiscoveryNotFound
		}
		return localtest.Daemon(t, srvReady.URL), nil
	}
	var out, errOut bytes.Buffer
	rc := runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "--data-dir", t.TempDir(), "--arteld", fakeBin, "Fix bug"}, strings.NewReader("y\n"), &out, &errOut)
	if rc != 0 || starts.Load() != 1 || !strings.Contains(out.String(), "#42 Задача принята.") {
		t.Fatalf("confirmed start failed: rc=%d starts=%d out=%q err=%q", rc, starts.Load(), out.String(), errOut.String())
	}
}

type runFixtureServer struct {
	projID          string
	repoDir         string
	headSHA         string
	mu              sync.Mutex
	attached        bool
	keysSeen        map[string]string
	createCalls     atomic.Int32
	forceConflict   atomic.Bool
	lastStatusQuery string
}

func (f *runFixtureServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
			f.mu.Lock()
			isAtt := f.attached
			f.mu.Unlock()
			items := []app.ProjectSummary{}
			if isAtt {
				items = append(items, app.ProjectSummary{ID: f.projID, Name: "demo", RootPath: f.repoDir})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.URL.Path == "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(app.ACPProfileCatalogResponse{
				ACPConfigLoaded: true,
				Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-pi", Version: strings.Repeat("a", 64)}},
			})
		case r.URL.Path == "/v1/projects/attach" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.attached = true
			f.keysSeen["attach"] = r.Header.Get("Idempotency-Key")
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"project": app.ProjectSummary{ID: f.projID, Name: "demo", RootPath: f.repoDir}})
		case r.URL.Path == "/v1/projects/"+f.projID+"/smoke" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.keysSeen["smoke"] = r.Header.Get("Idempotency-Key")
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(domain.ProjectSmokeReport{
				ProjectID: f.projID, Role: "developer", OK: true, Diagnosis: domain.SmokeDiagnosisOK, Message: "smoke ok",
			})
		case r.URL.Path == "/v1/projects/"+f.projID+"/readiness":
			_ = json.NewEncoder(w).Encode(app.ProjectReadinessReport{
				Ready:      true,
				Project:    app.ProjectSummary{ID: f.projID, Name: "demo", RootPath: f.repoDir},
				Configured: app.ProjectConfiguredSummary{CoordinatorProfileConfigured: false, DeveloperProfileConfigured: true},
			})
		case r.URL.Path == "/acp/v1/requests" && r.Method == http.MethodPost:
			f.handleCreate(w, r)
		case strings.HasPrefix(r.URL.Path, "/v1/requests/by-number/"):
			f.handleByNumber(w, r)
		case r.URL.Path == "/v1/kanban/tasks":
			f.mu.Lock()
			f.lastStatusQuery = r.URL.RawQuery
			f.mu.Unlock()
			longCyrillic := "Очень длинная кириллическая цель задачи для проверки корректного усечения по ширине без разрыва UTF-8 байтов"
			reqID7 := uuid.NewV4().String()
			reqID10 := uuid.NewV4().String()
			reqID12 := uuid.NewV4().String()
			c1, c2, c3, cDir := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf: time.Now().UTC().Format(time.RFC3339Nano),
				Tasks: []store.KanbanTaskItem{
					{
						ID: "card:" + c1, Kind: "card", ProjectID: f.projID, ProjectName: "demo",
						RequestID: reqID7, RequestShortID: 7, RequestGoal: longCyrillic,
						RequestState: "in_progress", CardID: &c1, CardShortID: 8, Title: "SD11", BoardStage: "development",
					},
					{
						ID: "card:" + c2, Kind: "card", ProjectID: f.projID, ProjectName: "demo",
						RequestID: reqID7, RequestShortID: 7, RequestGoal: longCyrillic,
						RequestState: "in_progress", CardID: &c2, CardShortID: 9, Title: "SD12", BoardStage: "review",
					},
					{
						ID: "card:" + c3, Kind: "card", ProjectID: f.projID, ProjectName: "demo",
						RequestID: reqID10, RequestShortID: 10, RequestGoal: "Single coord task",
						RequestState: "in_progress", CardID: &c3, CardShortID: 11, Title: "Solo card", BoardStage: "development",
					},
					{
						ID: "card:" + cDir, Kind: "card", ProjectID: f.projID, ProjectName: "demo",
						RequestID: reqID12, RequestShortID: 12, RequestGoal: "Direct fix",
						ExecutionMode: domain.ExecutionModeDirect,
						RequestState:  "in_progress", CardID: &cDir, CardShortID: 0, Title: "Direct fix", BoardStage: "development",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func (f *runFixtureServer) handleByNumber(w http.ResponseWriter, r *http.Request) {
	num := strings.TrimPrefix(r.URL.Path, "/v1/requests/by-number/")
	fixtures := map[string]domain.RequestNumberLookup{
		"7": {
			ShortID: 7, Kind: domain.RequestNumberKindRequest, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), ProjectID: f.projID, State: "todo",
		},
		"8": {
			ShortID: 8, Kind: domain.RequestNumberKindCard, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), CardID: uuid.NewV4().String(),
			CardTitle: "SD11", CardStage: "development", ProjectID: f.projID, State: "in_progress",
		},
		"99": { // missing card_id
			ShortID: 99, Kind: domain.RequestNumberKindCard, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), ProjectID: f.projID, State: "in_progress",
		},
		"98": { // missing project_id
			ShortID: 98, Kind: domain.RequestNumberKindCard, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), CardID: uuid.NewV4().String(), State: "in_progress",
		},
		"97": { // missing state
			ShortID: 97, Kind: domain.RequestNumberKindCard, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), CardID: uuid.NewV4().String(), ProjectID: f.projID,
		},
		"96": { // card request_short_id == short_id
			ShortID: 96, Kind: domain.RequestNumberKindCard, RequestShortID: 96,
			RequestID: uuid.NewV4().String(), CardID: uuid.NewV4().String(), ProjectID: f.projID, State: "in_progress",
		},
		"95": { // legacy/request request_short_id != short_id
			ShortID: 95, RequestShortID: 7,
			RequestID: uuid.NewV4().String(), ProjectID: f.projID, State: "done",
		},
		"94": { // legacy response with card metadata
			ShortID: 94, RequestID: uuid.NewV4().String(), ProjectID: f.projID, State: "done", CardTitle: "Leaked",
		},
	}
	lookup, ok := fixtures[num]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(lookup)
}

func (f *runFixtureServer) handleCreate(w http.ResponseWriter, r *http.Request) {
	f.createCalls.Add(1)
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body["expected_head"] != f.headSHA || f.forceConflict.Load() {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(apiErrorBody{Code: "conflict", Message: "head drifted"})
		return
	}
	f.mu.Lock()
	f.keysSeen["create"] = r.Header.Get("Idempotency-Key")
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(domain.Request{ID: uuid.NewV4().String(), ShortID: 7, ProjectID: f.projID, State: "todo"})
}

func TestArtelRunAttachTeamGuardHeadConflictAndStatus(t *testing.T) {
	repoDir, headSHA := initTempGitRepoForArtelTest(t)
	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	fx := &runFixtureServer{projID: uuid.NewV4().String(), repoDir: repoDir, headSHA: headSHA, keysSeen: map[string]string{}}
	srv := localtest.NewServer(t, fx.handler())
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	var out, errOut bytes.Buffer
	// Pipe TWO affirmative answers ("y\ny\n") to prove single bufio.Reader does not lose the second prompt (smoke)!
	rc := runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "Add widget"}, strings.NewReader("y\ny\n"), &out, &errOut)
	if rc != 0 || !strings.Contains(out.String(), "#7 Задача принята.") {
		t.Fatalf("first run attach+smoke+create failed: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	if fx.keysSeen["attach"] == "" || fx.keysSeen["smoke"] == "" || fx.keysSeen["create"] == "" ||
		fx.keysSeen["attach"] == fx.keysSeen["create"] || fx.keysSeen["smoke"] == fx.keysSeen["create"] || fx.keysSeen["attach"] == fx.keysSeen["smoke"] {
		t.Fatalf("attach, smoke, and create must all run with distinct idempotency keys: %+v", fx.keysSeen)
	}

	out.Reset()
	errOut.Reset()
	beforeCalls := fx.createCalls.Load()
	rc = runTaskCmd([]string{"--team", "--root", repoDir, "--token-file", tokFile, "Team task"}, strings.NewReader(""), &out, &errOut)
	if rc != 1 || fx.createCalls.Load() != beforeCalls || !strings.Contains(errOut.String(), "координатора") {
		t.Fatalf("--team without coordinator must fail before POST: rc=%d calls=%d->%d err=%q", rc, beforeCalls, fx.createCalls.Load(), errOut.String())
	}

	out.Reset()
	errOut.Reset()
	fx.forceConflict.Store(true)
	rc = runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "Drift task"}, strings.NewReader(""), &out, &errOut)
	if rc != 1 || !strings.Contains(errOut.String(), "409") {
		t.Fatalf("expected 409 error, got rc=%d err=%q", rc, errOut.String())
	}
	fx.forceConflict.Store(false)

	assertArtelStatusAndRefLookup(t, fx, repoDir, tokFile)
}

func assertArtelStatusAndRefLookup(t *testing.T, fx *runFixtureServer, repoDir, tokFile string) {
	t.Helper()
	var out, errOut bytes.Buffer
	rc := statusCmd([]string{"--root", repoDir, "--closed", "7d", "--token-file", tokFile}, &out, &errOut)
	statusOut := out.String()
	if rc != 0 || !utf8.ValidString(statusOut) {
		t.Fatalf("status scoped failed: rc=%d validUTF8=%v out=%q err=%q", rc, utf8.ValidString(statusOut), statusOut, errOut.String())
	}
	for _, want := range []string{"задач: 3", "#7", "разработка/ревью (2к)", "#8", "SD11", "#9", "SD12", "#11", "Solo card", "#12"} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("status output missing %q:\n%s", want, statusOut)
		}
	}
	if strings.Count(statusOut, "Direct fix") != 1 ||
		!strings.Contains(fx.lastStatusQuery, "project_id="+fx.projID) || !strings.Contains(fx.lastStatusQuery, "closed=recent") {
		t.Fatalf("unexpected direct dedup or query: q=%q out=%q", fx.lastStatusQuery, statusOut)
	}
	out.Reset()
	rc = statusCmd([]string{"--all", "--token-file", tokFile}, &out, &errOut)
	if rc != 0 || strings.Contains(fx.lastStatusQuery, "project_id=") {
		t.Fatalf("status --all failed: rc=%d q=%q out=%q", rc, fx.lastStatusQuery, out.String())
	}

	out.Reset()
	errOut.Reset()
	// Explicit --root pointing to non-Git directory MUST fail closed (not silently fall back to all projects!).
	rc = statusCmd([]string{"--root", t.TempDir(), "--token-file", tokFile}, &out, &errOut)
	if rc != 1 || !strings.Contains(errOut.String(), "--root") {
		t.Fatalf("explicit invalid --root must fail closed: rc=%d out=%q err=%q", rc, out.String(), errOut.String())
	}
	assertArtelRefLookups(t, tokFile)
}

func assertArtelRefLookups(t *testing.T, tokFile string) {
	t.Helper()
	client, st, err := probeDaemon(t.Context(), "", tokFile)
	if err != nil || st != daemonReady {
		t.Fatalf("probeDaemon: st=%v err=%v", st, err)
	}
	defer client.close()
	lookup, err := client.resolveRequestRef(t.Context(), "#7")
	if err != nil || lookup.ShortID != 7 || lookup.Kind != domain.RequestNumberKindRequest {
		t.Fatalf("resolveRequestRef(#7)=%+v err=%v", lookup, err)
	}
	cardLookup, err := client.resolveRequestRef(t.Context(), "#8")
	if err != nil || cardLookup.ShortID != 8 || cardLookup.Kind != domain.RequestNumberKindCard || cardLookup.RequestShortID != 7 || cardLookup.CardID == "" {
		t.Fatalf("resolveRequestRef(#8)=%+v err=%v", cardLookup, err)
	}
	for _, badRef := range []string{"#99", "#98", "#97", "#96", "#95", "#94"} {
		if _, err := client.resolveRequestRef(t.Context(), badRef); err == nil {
			t.Fatalf("resolveRequestRef(%s) must reject malformed/contradictory lookup", badRef)
		}
	}
	// Verify retry rejects malformed card lookup (#98 missing project_id) BEFORE issuing any POST.
	var retryOut, retryErr bytes.Buffer
	if rc := retryCmd([]string{"98", "--agent", "dev", "--token-file", tokFile}, &retryOut, &retryErr); rc != 1 {
		t.Fatalf("retry on malformed card lookup #98 got rc=%d want 1 err=%q", rc, retryErr.String())
	}
}

func TestArtelRunFailedSmokeUnreadyTeamAndCreateRecoveryReplay(t *testing.T) {
	repoDir, headSHA := initTempGitRepoForArtelTest(t)
	tokFile, _ := writePrivateOwnerToken(t)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })

	projID := uuid.NewV4().String()
	var attached atomic.Bool
	var readyFlag atomic.Bool
	var coordCfg atomic.Bool
	var bindingSrc atomic.Value
	var receiptFound atomic.Bool
	var createCalls atomic.Int32
	var lastCreateKey atomic.Value
	readyFlag.Store(true)
	bindingSrc.Store(app.BindingSourceDurable)

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
			var items []app.ProjectSummary
			if attached.Load() {
				items = append(items, app.ProjectSummary{ID: projID, Name: "demo", RootPath: repoDir})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.URL.Path == "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(app.ACPProfileCatalogResponse{
				ACPConfigLoaded: true,
				Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-pi", Version: strings.Repeat("a", 64)}},
			})
		case r.URL.Path == "/v1/projects/attach" && r.Method == http.MethodPost:
			attached.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"project": app.ProjectSummary{ID: projID, Name: "demo", RootPath: repoDir}})
		case r.URL.Path == "/v1/projects/"+projID+"/readiness":
			_ = json.NewEncoder(w).Encode(app.ProjectReadinessReport{
				Ready:   readyFlag.Load(),
				Project: app.ProjectSummary{ID: projID, Name: "demo", RootPath: repoDir},
				Configured: app.ProjectConfiguredSummary{
					BindingSource:                bindingSrc.Load().(app.BindingSource),
					CoordinatorProfileConfigured: coordCfg.Load(),
					DeveloperProfileConfigured:   true,
				},
			})
		case strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/"):
			key := strings.TrimPrefix(r.URL.Path, "/acp/v1/receipts/")
			_ = json.NewEncoder(w).Encode(store.MutationReceiptStatus{
				Key: key, Found: receiptFound.Load(), Method: "ACP", Path: "create", Status: 200,
			})
		case r.URL.Path == "/v1/projects/"+projID+"/smoke" && r.Method == http.MethodPost:
			// HTTP 200 with OK=false MUST surface failure and stop when owner declines continuation!
			_ = json.NewEncoder(w).Encode(domain.ProjectSmokeReport{
				ProjectID: projID, Role: "developer", OK: false,
				Diagnosis: domain.SmokeDiagnosisAuthMissing, Message: "invalid api key", NextAction: "re-login",
			})
		case r.URL.Path == "/acp/v1/requests" && r.Method == http.MethodPost:
			createCalls.Add(1)
			lastCreateKey.Store(r.Header.Get("Idempotency-Key"))
			_ = json.NewEncoder(w).Encode(domain.Request{ID: uuid.NewV4().String(), ShortID: 99, ProjectID: projID, State: "todo"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}

	assertFailedSmokeUnreadyTeamAndReplay(t, repoDir, headSHA, tokFile, projID, &readyFlag, &coordCfg, &bindingSrc, &receiptFound, &createCalls, &lastCreateKey)
}

func assertFailedSmokeUnreadyTeamAndReplay(t *testing.T, repoDir, headSHA, tokFile, projID string, readyFlag, coordCfg *atomic.Bool, bindingSrc *atomic.Value, receiptFound *atomic.Bool, createCalls *atomic.Int32, lastCreateKey *atomic.Value) {
	t.Helper()
	// 1. HTTP 200 smoke OK=false + owner answers "n" to proceed -> stops BEFORE POST /acp/v1/requests!
	var out, errOut bytes.Buffer
	rc := runTaskCmd([]string{"--root", repoDir, "--token-file", tokFile, "Smoke fail task"}, strings.NewReader("y\ny\nn\n"), &out, &errOut)
	if rc != 1 || createCalls.Load() != 0 || !strings.Contains(errOut.String(), "invalid api key") {
		t.Fatalf("failed HTTP 200 smoke must stop on decline with 0 create POSTs: rc=%d creates=%d err=%q", rc, createCalls.Load(), errOut.String())
	}

	// 2. Team mode with CoordinatorProfileConfigured=true BUT Ready=false -> stops BEFORE POST!
	coordCfg.Store(true)
	readyFlag.Store(false)
	out.Reset()
	errOut.Reset()
	rc = runTaskCmd([]string{"--team", "--root", repoDir, "--token-file", tokFile, "Unready team task"}, strings.NewReader(""), &out, &errOut)
	if rc != 1 || createCalls.Load() != 0 || !strings.Contains(errOut.String(), "не готов") {
		t.Fatalf("team mode with ready=false must stop before POST: rc=%d creates=%d err=%q", rc, createCalls.Load(), errOut.String())
	}

	// 3. Recovery fast-path with --request-id + --project-id + --expected-head + --token-file works WITHOUT Git checkout!
	// Also verify --endpoint/--listen mismatch fails closed with exit 2.
	out.Reset()
	errOut.Reset()
	if rc := runTaskCmd([]string{"--endpoint", "https://127.0.0.1:8443", "--listen", "127.0.0.1:7331", "--token-file", tokFile, "Mismatch"}, strings.NewReader(""), &out, &errOut); rc != 2 {
		t.Fatalf("mismatched --endpoint/--listen must exit 2, got %d err=%q", rc, errOut.String())
	}
	// 3. Direct recovery with NO receipt and durable_invalid MUST fail closed (0 POSTs)!
	bindingSrc.Store(app.BindingSourceDurableInvalid)
	readyFlag.Store(false)
	receiptFound.Store(false)
	recKey := uuid.NewV4().String()
	out.Reset()
	errOut.Reset()
	rc = runTaskCmd([]string{"--request-id", recKey, "--project-id", projID, "--expected-head", headSHA, "--token-file", tokFile, "--", "Unready direct recovery"}, strings.NewReader(""), &out, &errOut)
	if rc != 1 || createCalls.Load() != 0 || !strings.Contains(errOut.String(), "durable_invalid") {
		t.Fatalf("direct recovery without receipt on durable_invalid must fail closed: rc=%d creates=%d err=%q", rc, createCalls.Load(), errOut.String())
	}

	// 4. Direct recovery WITH committed receipt replays independently of current readiness (and without Git checkout)!
	receiptFound.Store(true)
	out.Reset()
	errOut.Reset()
	rc = runTaskCmd([]string{"--request-id", recKey, "--project-id", projID, "--expected-head", headSHA, "--token-file", tokFile, "--", "Recovered goal"}, strings.NewReader(""), &out, &errOut)
	if rc != 0 || createCalls.Load() != 1 || lastCreateKey.Load() != recKey || !strings.Contains(out.String(), "#99") {
		t.Fatalf("recovery replay with committed receipt failed: rc=%d creates=%d key=%v out=%q err=%q", rc, createCalls.Load(), lastCreateKey.Load(), out.String(), errOut.String())
	}

	// 5. Verify printAttachRecoveryHint preserves --expected-project-version when attaching existing project.
	var hintBuf bytes.Buffer
	printAttachRecoveryHint(&hintBuf, recKey, app.AttachProjectRequest{
		ProjectID: projID, ExpectedProjectVersion: 4, RootPath: repoDir,
		Developer: app.AttachProfileSelection{Name: "dev-pi", Version: strings.Repeat("a", 64)},
	}, "", tokFile)
	if !strings.Contains(hintBuf.String(), "--expected-project-version 4") || !strings.Contains(hintBuf.String(), "--project "+shellQuote(projID)) {
		t.Fatalf("attach recovery hint missing --expected-project-version: %q", hintBuf.String())
	}
}
