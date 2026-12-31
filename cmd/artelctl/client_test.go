package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
)

type cliResultHarness struct {
	root      string
	home      string
	endpoint  string
	tokenPath string
	project   domain.Project
}

func newCLIResultHarness(t *testing.T) *cliResultHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	root := t.TempDir()
	binary := filepath.Join(root, "arteld")
	if !reuseCachedTestBinary("arteld", binary, root) {
		// #nosec G204 -- Builds the daemon from this source into a test-private path.
		build := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X github.com/lllypuk/artel/internal/local.ownerLockBase="+root+" -X main.legacyAddress=127.0.0.1:0", "-o", binary, "../arteld")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build daemon: %v: %s", err, output)
		}
	}
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "private", "owner.token")
	// #nosec G204 -- Executes only the test-built daemon with an ephemeral loopback listener.
	daemon := exec.CommandContext(ctx, binary, "--listen", "127.0.0.1:0", "--data-dir", filepath.Join(root, "data"), "--token-file", tokenPath)
	daemon.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "config"), "XDG_DATA_HOME="+filepath.Join(home, "data"))
	stdout, err := daemon.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	daemon.Stderr = &stderr
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() {
		t.Fatalf("daemon did not announce its address: %s", stderr.String())
	}
	address := strings.TrimPrefix(scanner.Text(), "arteld: listening ")
	localtest.RegisterDirectory(t, "https://"+address, local.OwnerDirectory(root))
	h := &cliResultHarness{root: root, home: home, endpoint: "https://" + address, tokenPath: tokenPath}
	projectRoot := filepath.Join(root, "project")
	if err := os.Mkdir(projectRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	projectBody, err := json.Marshal(map[string]string{"name": "Fictional results", "root_path": projectRoot})
	if err != nil {
		t.Fatal(err)
	}
	h.ownerRequest(t, http.MethodPost, "/v1/projects", uuid.NewV4().String(), projectBody, http.StatusCreated, &h.project)
	return h
}

func (h *cliResultHarness) ownerRequest(t *testing.T, method, path, key string, body []byte, want int, target any) []byte {
	t.Helper()
	token, err := local.ReadToken(h.tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.endpoint+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	// #nosec G704 -- Destination is this test's ephemeral loopback daemon.
	response, err := localtest.Daemon(t, h.endpoint).HTTPClient(5 * time.Second).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1024*1024))
	if err != nil || response.StatusCode != want {
		t.Fatalf("%s %s status=%d body=%s err=%v", method, path, response.StatusCode, data, err)
	}
	if target != nil && json.Unmarshal(data, target) != nil {
		t.Fatalf("invalid response: %s", data)
	}
	return data
}

func (h *cliResultHarness) call(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	args = append(args, "--endpoint", h.endpoint, "--token-file", h.tokenPath)
	var out, diagnostic bytes.Buffer
	if code := run(args, &out, &diagnostic); code != want {
		t.Fatalf("exit=%d want=%d stderr=%s", code, want, diagnostic.String())
	}
	return out.String(), diagnostic.String()
}
