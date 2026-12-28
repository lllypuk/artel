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

	// tools/list, foreign tool, and wrong nonce must NOT write ack_file.
	badInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"artel_show","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"` + strings.Repeat("b2", 32) + `"}}}`,
	}, "\n") + "\n"
	outBuf.Reset()
	errBuf.Reset()
	if rc := mcpCmd([]string{"--probe-file", probePath}, strings.NewReader(badInput), &outBuf, &errBuf); rc != 0 {
		t.Fatalf("probe mode bad calls rc=%d err=%s", rc, errBuf.String())
	}
	if _, statErr := os.Stat(ackPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no ack file after wrong nonce/foreign tool, statErr=%v", statErr)
	}

	// Exact matching nonce writes private ack file with matching nonce.
	goodInput := `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"artel_smoke_ping","arguments":{"nonce":"` + nonce + `"}}}` + "\n"
	outBuf.Reset()
	errBuf.Reset()
	if rc := mcpCmd([]string{"--probe-file", probePath}, strings.NewReader(goodInput), &outBuf, &errBuf); rc != 0 {
		t.Fatalf("probe mode good call rc=%d err=%s", rc, errBuf.String())
	}
	ackRaw, err := local.ReadPrivateFile(ackPath)
	if err != nil {
		t.Fatalf("read ack file: %v", err)
	}
	var ack mcpSmokeAckRecord
	if err := json.Unmarshal(ackRaw, &ack); err != nil || ack.Marker != mcpSmokeAckMarker || ack.Nonce != nonce {
		t.Fatalf("unexpected ack record: %s err=%v", ackRaw, err)
	}
}

func TestBuildPiACPCommandUsesPrivateAgentDirAndExplicitProxyWhenConfigured(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:2080")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:2080")
	env := &initEnvironment{dependencies: initDependenciesInfo{EnvBinaryOK: true}}
	cmd := buildPiACPCommand(env, "/opt/pi/openma-pi-acp", "/opt/pi/pkg", "/srv/home/.pi/agent", "/srv/home/.pi/sessions")
	joined := strings.Join(cmd, " ")
	for _, want := range []string{
		"/usr/bin/env",
		"NODE_USE_ENV_PROXY=1",
		"HTTP_PROXY=http://127.0.0.1:2080",
		"HTTPS_PROXY=http://127.0.0.1:2080",
		"NO_PROXY=localhost,127.0.0.1,::1",
		"--agent-dir /srv/home/.pi/agent",
		"--session-dir /srv/home/.pi/sessions",
		"--pi-package-dir /opt/pi/pkg",
		"--no-delegation",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in pi command %q", want, joined)
		}
	}
}
