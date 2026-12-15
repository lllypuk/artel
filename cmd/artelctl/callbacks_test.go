package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
)

func TestCallbacksCLIValidationAndUnsupportedCheckExit3(t *testing.T) {
	// Help works with exit 0.
	var out, errOut bytes.Buffer
	if code := run([]string{"callbacks", "--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "artelctl callbacks") {
		t.Fatalf("callbacks --help: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}

	// Reject agent-file, non-UUID conversation, unsupported bind client, missing cursor on receive.
	cases := [][]string{
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "agterm", "--conversation", uuid.NewV4().String()},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "codex", "--conversation", "latest"},
		{"callbacks", "bind", "--request", uuid.NewV4().String(), "--client", "codex", "--conversation", uuid.NewV4().String(), "--agent-file", "/tmp/grant"},
		{"callbacks", "receive", "--request", uuid.NewV4().String(), "--client", "codex", "--codex-socket", "/tmp/codex.sock"},
		{"callbacks", "ack", "--callback", uuid.NewV4().String()},
		{"callbacks", "confirm-reply", "--callback", uuid.NewV4().String()},
	}
	for _, args := range cases {
		out.Reset()
		errOut.Reset()
		if code := run(args, &out, &errOut); code != 2 {
			t.Fatalf("%v: got exit %d want 2 (out=%q err=%q)", args, code, out.String(), errOut.String())
		}
	}

	// `callbacks check` with unsupported client returns exit 3 and structured JSON diagnostic.
	out.Reset()
	errOut.Reset()
	code := run([]string{"callbacks", "check", "--client", "agterm", "--conversation", uuid.NewV4().String()}, &out, &errOut)
	if code != 3 || errOut.Len() != 0 {
		t.Fatalf("unsupported client check: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	var rep callbacks.CapabilityReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Supported || rep.Reason != domain.CallbackFailureUnsupportedClient {
		t.Fatalf("unexpected check report: %q err=%v", out.String(), err)
	}

	// `callbacks check` against missing codex socket returns exit 3 with client_unavailable.
	out.Reset()
	errOut.Reset()
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	code = run([]string{"callbacks", "check", "--client", "codex", "--codex-socket", missingSock, "--conversation", uuid.NewV4().String()}, &out, &errOut)
	if code != 3 || errOut.Len() != 0 {
		t.Fatalf("missing socket check: code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
	rep = callbacks.CapabilityReport{}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil || rep.Supported || rep.Reason != domain.CallbackFailureClientUnavailable {
		t.Fatalf("unexpected missing socket report: %q err=%v", out.String(), err)
	}

	// Pre-configured initiator CLI context via ARTEL_ENDPOINT / ARTEL_TOKEN_FILE:
	// non-loopback ARTEL_ENDPOINT is rejected with exit 2; explicit --endpoint overrides env.
	t.Setenv("ARTEL_ENDPOINT", "http://example.com:7331")
	out.Reset()
	errOut.Reset()
	if code := run([]string{"callbacks", "list"}, &out, &errOut); code != 2 {
		t.Fatalf("non-loopback ARTEL_ENDPOINT: got exit %d want 2 (err=%q)", code, errOut.String())
	}
	t.Setenv("ARTEL_ENDPOINT", "http://127.0.0.1:7331")
	t.Setenv("ARTEL_TOKEN_FILE", filepath.Join(t.TempDir(), "missing.token"))
	out.Reset()
	errOut.Reset()
	if code := run([]string{"callbacks", "list"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "owner credential unavailable or unsafe") {
		t.Fatalf("missing ARTEL_TOKEN_FILE: got exit %d err=%q", code, errOut.String())
	}
}
