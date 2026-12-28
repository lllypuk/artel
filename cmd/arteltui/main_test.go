package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

// TestCLIValidationAndEnvDefaults protects exit codes and ARTEL_ENDPOINT /
// ARTEL_TOKEN_FILE env defaults.
func TestCLIValidationAndEnvDefaults(t *testing.T) {
	var out bytes.Buffer

	if _, handled, code, _ := parseArgs([]string{"--help"}, &out); !handled || code != 0 || !strings.Contains(out.String(), "arteltui") {
		t.Fatalf("expected --help exit 0, got handled=%v code=%d out=%q", handled, code, out.String())
	}
	out.Reset()
	if _, handled, code, _ := parseArgs([]string{"--version"}, &out); !handled || code != 0 || !strings.Contains(out.String(), "arteltui ") {
		t.Fatalf("expected --version exit 0, got handled=%v code=%d out=%q", handled, code, out.String())
	}

	for _, bad := range [][]string{
		{"--endpoint", "http://example.com:80"},
		{"--refresh", "10ms"},
		{"--unknown"},
	} {
		if _, _, code, _ := parseArgs(bad, &out); code != 2 {
			t.Fatalf("args %v must exit 2, got %d", bad, code)
		}
	}

	t.Setenv("ARTEL_ENDPOINT", "http://127.0.0.1:19999")
	t.Setenv("ARTEL_TOKEN_FILE", "/tmp/custom-owner.token")
	opts, handled, code, errMsg := parseArgs(nil, &out)
	if handled || code != 0 || errMsg != "" {
		t.Fatalf("env defaults failed: handled=%v code=%d err=%q", handled, code, errMsg)
	}
	if opts.endpoint != "http://127.0.0.1:19999" || opts.tokenFile != "/tmp/custom-owner.token" || opts.write {
		t.Fatalf("env defaults not applied (write must default false): %+v", opts)
	}
	optsWrite, handled, code, errMsg := parseArgs([]string{"--write"}, &out)
	if handled || code != 0 || errMsg != "" || !optsWrite.write {
		t.Fatalf("--write flag not parsed: opts=%+v handled=%v code=%d err=%q", optsWrite, handled, code, errMsg)
	}
}

// TestCLITokenAndNonTTYSafety verifies missing token and non-TTY invocation fail
// cleanly with exit 1 without leaking credentials.
func TestCLITokenAndNonTTYSafety(t *testing.T) {
	var errOut bytes.Buffer
	tmpDir := t.TempDir()
	missing := filepath.Join(tmpDir, "missing.token")
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()

	if rc := run([]string{"--endpoint", "http://127.0.0.1:19999", "--token-file", missing}, pr, pw, &errOut); rc != 1 {
		t.Fatalf("missing token must exit 1, got %d (stderr=%q)", rc, errOut.String())
	}

	privDir := filepath.Join(tmpDir, "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(privDir, "owner.token")
	secret, err := local.InitToken(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	errOut.Reset()
	if rc := run([]string{"--endpoint", "http://127.0.0.1:19999", "--token-file", tokFile}, pr, pw, &errOut); rc != 1 {
		t.Fatalf("non-TTY must exit 1, got %d (stderr=%q)", rc, errOut.String())
	}
	if !strings.Contains(errOut.String(), "TTY") {
		t.Fatalf("expected Russian TTY error message, got %q", errOut.String())
	}
	if strings.Contains(errOut.String(), secret) {
		t.Fatal("secret token leaked to stderr")
	}
}

type orderRecordingScreen struct {
	events *[]string
}

func (s *orderRecordingScreen) Size() (int, int) { return 80, 24 }

func (s *orderRecordingScreen) WriteFrame(string) error { return nil }

func (s *orderRecordingScreen) Restore() error {
	*s.events = append(*s.events, "restore")
	return nil
}

type orderRecordingWriter struct {
	events *[]string
	buf    bytes.Buffer
}

func (w *orderRecordingWriter) Write(p []byte) (int, error) {
	*w.events = append(*w.events, "stderr")
	return w.buf.Write(p)
}

func TestStartupErrorPrintedAfterTerminalRestore(t *testing.T) {
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(privDir, "owner.token")
	if _, err := local.InitToken(tokFile); err != nil {
		t.Fatal(err)
	}

	var events []string
	prevOpen := openTUITerminal
	prevDiscover := discoverTUIDaemon
	openTUITerminal = func(_, _ *os.File) (tui.Screen, error) {
		return &orderRecordingScreen{events: &events}, nil
	}
	discoverTUIDaemon = func(string) (local.DaemonConnection, error) {
		return local.DaemonConnection{}, errors.New("daemon discovery unavailable")
	}
	t.Cleanup(func() {
		openTUITerminal = prevOpen
		discoverTUIDaemon = prevDiscover
	})

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()

	errOut := &orderRecordingWriter{events: &events}
	rc := run([]string{"--token-file", tokFile}, pr, pw, errOut)
	if rc != 1 {
		t.Fatalf("expected exit 1 on discovery error, got %d", rc)
	}
	if !strings.Contains(errOut.buf.String(), "daemon discovery unavailable") {
		t.Fatalf("expected discovery error on stderr, got %q", errOut.buf.String())
	}
	if len(events) < 2 || !slices.Equal(events[:2], []string{"restore", "stderr"}) {
		t.Fatalf("terminal must be restored before printing startup error, got order %v", events)
	}
}

type captureScreen struct {
	mu     sync.Mutex
	frames []string
	notify chan struct{}
}

func (s *captureScreen) Size() (int, int) { return 120, 30 }

func (s *captureScreen) WriteFrame(frame string) error {
	s.mu.Lock()
	s.frames = append(s.frames, frame)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *captureScreen) Restore() error { return nil }

func (s *captureScreen) firstFrame() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 {
		return "", false
	}
	return s.frames[0], true
}

func (s *captureScreen) hasSubstr(want string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.frames) - 1; i >= 0; i-- {
		if strings.Contains(s.frames[i], want) {
			return true
		}
	}
	return false
}

func TestCLIStartsOnKanbanBoard(t *testing.T) {
	privDir := filepath.Join(t.TempDir(), "priv")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(privDir, "owner.token")
	if _, err := local.InitToken(tokFile); err != nil {
		t.Fatal(err)
	}

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/overview":
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf:           time.Now().UTC().Format(time.RFC3339Nano),
				Projects:       []store.OverviewProject{},
				OpenRequests:   []store.OverviewOpenRequest{},
				QueuedRequests: []store.OverviewOpenRequest{},
				DoneRequests:   []store.OverviewDoneRequest{},
				OpenQuestions:  []store.OverviewQuestion{},
				Blockers:       []store.OverviewBlocker{},
			})
		case "/v1/projects":
			_ = json.NewEncoder(w).Encode([]domain.Project{})
		case "/v1/kanban/tasks":
			_ = json.NewEncoder(w).Encode(store.KanbanTasksReport{
				AsOf: time.Now().UTC().Format(time.RFC3339Nano),
			})
		case "/acp/v1/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	scr := &captureScreen{notify: make(chan struct{}, 32)}
	prevOpen := openTUITerminal
	prevDiscover := discoverTUIDaemon
	openTUITerminal = func(_, _ *os.File) (tui.Screen, error) { return scr, nil }
	discoverTUIDaemon = func(string) (local.DaemonConnection, error) {
		return localtest.Daemon(t, srv.URL), nil
	}
	t.Cleanup(func() {
		openTUITerminal = prevOpen
		discoverTUIDaemon = prevDiscover
	})

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close(); _ = pw.Close() }()

	var errOut bytes.Buffer
	rcCh := make(chan int, 1)
	go func() {
		rcCh <- run([]string{"--token-file", tokFile, "--refresh", "200ms"}, pr, os.Stdout, &errOut)
	}()

	stopAndJoin := func() int {
		_, _ = pw.Write([]byte("q"))
		_ = pw.Close()
		select {
		case rc := <-rcCh:
			return rc
		case <-time.After(3 * time.Second):
			t.Fatal("arteltui did not exit after 'q'")
			return -1
		}
	}

	deadline := time.After(3 * time.Second)
	for !scr.hasSubstr("КАНБАН ЗАДАЧ") {
		select {
		case <-scr.notify:
		case <-deadline:
			_ = stopAndJoin()
			t.Fatalf("arteltui did not start on Kanban board (stderr=%q)", errOut.String())
		}
	}
	first, ok := scr.firstFrame()
	if !ok || !strings.Contains(first, "КАНБАН ЗАДАЧ") || strings.Contains(first, "ВНИМАНИЕ ПО ВСЕМ ПРОЕКТАМ") {
		_ = stopAndJoin()
		t.Fatalf("first rendered frame must be Kanban directly, not overview:\n%s", first)
	}
	if rc := stopAndJoin(); rc != 0 {
		t.Fatalf("expected clean exit 0, got %d (stderr=%q)", rc, errOut.String())
	}
}
