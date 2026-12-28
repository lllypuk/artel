package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/local"
)

func TestMCPProbeModeRequiresExactNonceAndRejectsForeignTools(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- private 0700 temp directory for probe test
		t.Fatal(err)
	}
	nonce := strings.Repeat("a1", 32)
	probePath := filepath.Join(dir, "probe.json")
	ackPath := filepath.Join(dir, "ack.json")
	cfgRaw, err := json.Marshal(mcpSmokeProbeConfig{
		Marker:  mcpSmokeProbeMarker,
		Nonce:   nonce,
		AckFile: ackPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.WritePrivateFile(probePath, cfgRaw, false); err != nil {
		t.Fatal(err)
	}

	// Mutually exclusive with --endpoint / --agent-file.
	var outBuf, errBuf bytes.Buffer
	if rc := mcpCmd([]string{"--probe-file", probePath, "--endpoint", "https://127.0.0.1:7331"}, strings.NewReader(""), &outBuf, &errBuf); rc != 2 {
		t.Fatalf("expected exit 2 when combining --probe-file with --endpoint, got %d", rc)
	}

	// tools/list, foreign tool, wrong nonce, and whitespace-padded nonce must NOT write ack_file.
	badInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"` + strings.Repeat("b2", 32) + `"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":" ` + nonce + ` "}}}`,
	}, "\n") + "\n"
	outBuf.Reset()
	errBuf.Reset()
	if rc := mcpCmd([]string{"--probe-file", probePath}, strings.NewReader(badInput), &outBuf, &errBuf); rc != 0 {
		t.Fatalf("probe mode bad calls rc=%d err=%s", rc, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), `"protocolVersion":"2025-03-26"`) {
		t.Fatalf("expected negotiated protocolVersion 2025-03-26, got:\n%s", outBuf.String())
	}
	if _, statErr := os.Stat(ackPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no ack file after wrong/padded nonce or foreign tool, statErr=%v", statErr)
	}

	// Exact matching nonce writes private ack file once; a second ping is rejected (replace=false).
	goodAndRepeat := strings.Join([]string{
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"wrong","nonce":"` + nonce + `"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"` + nonce + `"},"_meta":{"progressToken":"tok-1"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"` + nonce + `"}}}`,
	}, "\n") + "\n"
	outBuf.Reset()
	errBuf.Reset()
	if rc := mcpCmd([]string{"--probe-file", probePath}, strings.NewReader(goodAndRepeat), &outBuf, &errBuf); rc != 0 {
		t.Fatalf("probe mode good call rc=%d err=%s", rc, errBuf.String())
	}
	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"isError":true`) || strings.Contains(lines[1], `"isError":true`) || !strings.Contains(lines[2], `"isError":true`) {
		t.Fatalf("expected dup-key rejected, _meta ping ok, repeat rejected, got:\n%s", outBuf.String())
	}
	ackRaw, err := local.ReadPrivateFile(ackPath)
	if err != nil {
		t.Fatalf("read ack file: %v", err)
	}
	var ack mcpSmokeAckRecord
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Marker != mcpSmokeAckMarker || ack.Nonce != nonce {
		t.Fatalf("unexpected ack record: %s err=%v", ackRaw, err)
	}

	// Trailing garbage in strict probe JSON decoder must fail.
	var tmp map[string]any
	if err := decodeStrictProbeJSON([]byte(`{"nonce":"x"} garbage`), &tmp); err == nil {
		t.Fatal("expected trailing garbage JSON to fail")
	}
}

func TestBuildPiACPCommandDoesNotScrapeEnvProxyAndValidatesExplicitProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://secretuser:secretpass@127.0.0.1:2080")
	t.Setenv("HTTPS_PROXY", "http://secretuser:secretpass@127.0.0.1:2080")
	env := &initEnvironment{dependencies: initDependenciesInfo{EnvBinaryOK: true}}

	// Without explicit opt-in proxy, ambient env proxy is NEVER copied into profile argv.
	noProxyCmd := buildPiACPCommand(env, "/opt/pi/openma-pi-acp", "/opt/pi/pkg", "/srv/home/.pi/agent", "/srv/home/.pi/sessions", "")
	joinedNoProxy := strings.Join(noProxyCmd, " ")
	if strings.Contains(joinedNoProxy, "PROXY") || strings.Contains(joinedNoProxy, "secretuser") {
		t.Fatalf("ambient proxy leaked into pi command: %q", joinedNoProxy)
	}
	for _, want := range []string{"--agent-dir /srv/home/.pi/agent", "--session-dir /srv/home/.pi/sessions", "--no-delegation"} {
		if !strings.Contains(joinedNoProxy, want) {
			t.Fatalf("expected %q in pi command %q", want, joinedNoProxy)
		}
	}

	// Explicit opt-in proxy accepts clean http/https host URL and rejects userinfo/query/fragment.
	for _, bad := range []string{
		"http://user:pass@127.0.0.1:2080",
		"http://127.0.0.1:2080?token=abc",
		"http://127.0.0.1:2080#frag",
		"socks5://127.0.0.1:1080",
	} {
		if _, err := validateExplicitPiProxyURL(bad); err == nil {
			t.Fatalf("expected invalid proxy URL %q to be rejected", bad)
		}
	}
	withProxyCmd := buildPiACPCommand(env, "/opt/pi/openma-pi-acp", "/opt/pi/pkg", "/srv/home/.pi/agent", "/srv/home/.pi/sessions", "http://127.0.0.1:2080")
	joinedWithProxy := strings.Join(withProxyCmd, " ")
	for _, want := range []string{"/usr/bin/env", "NODE_USE_ENV_PROXY=1", "HTTP_PROXY=http://127.0.0.1:2080", "HTTPS_PROXY=http://127.0.0.1:2080", "NO_PROXY=localhost,127.0.0.1,::1"} {
		if !strings.Contains(joinedWithProxy, want) {
			t.Fatalf("expected %q in explicit-proxy pi command %q", want, joinedWithProxy)
		}
	}
}
