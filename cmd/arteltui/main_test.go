package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/local"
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
	if opts.endpoint != "http://127.0.0.1:19999" || opts.tokenFile != "/tmp/custom-owner.token" {
		t.Fatalf("env defaults not applied: %+v", opts)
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
