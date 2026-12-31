package main

import (
	"bytes"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/local"
)

func TestDiagnostics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "owner.token")
	token, err := local.InitToken(path)
	if err != nil {
		t.Fatal(err)
	}
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case "/v1/snapshot":
			if r.Header.Get("Authorization") != "Bearer "+token {
				t.Error("missing credential")
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(501)
			_, _ = w.Write([]byte(token)) // Server error bodies must never be echoed.
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"status", "--json", "--endpoint", server.URL}, 0},
		{[]string{"snapshot", "--json", "--endpoint", server.URL, "--token-file", path}, 1},
		{[]string{"snapshot", "--json", "--endpoint", server.URL, "--token-file", filepath.Join(t.TempDir(), "missing")}, 1},
		{[]string{"status", "--json", "--endpoint", "http://example.com:7331"}, 2},
		{[]string{"status", "--json", "--endpoint", "http://127.0.0.1:7331/?secret"}, 2},
		{[]string{"status", "--json", "extra"}, 2},
	} {
		var out, diagnostic bytes.Buffer
		if code := run(tc.args, &out, &diagnostic); code != tc.code {
			t.Fatalf("got %d expected %d", code, tc.code)
		}
		if strings.Contains(out.String()+diagnostic.String(), token) || strings.Contains(diagnostic.String(), path) {
			t.Fatal("secret or path echoed")
		}
	}
}

func TestDiagnosticBadResponses(t *testing.T) {
	for _, mode := range []string{"json", "redirect", "large", "empty", "array"} {
		t.Run(mode, func(t *testing.T) {
			server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch mode {
				case "empty":
					_, _ = w.Write([]byte(`{}`))
				case "array":
					_, _ = w.Write([]byte(`[]`))
				case "json":
					_, _ = w.Write([]byte("not JSON"))
				case "redirect":
					w.Header().Set("Location", "http://example.com")
					w.WriteHeader(302)
				case "large":
					_, _ = w.Write([]byte(strings.Repeat(" ", 32*1024*1024+1)))
				}
			}))
			defer server.Close()
			var out, diagnostic bytes.Buffer
			if run([]string{"status", "--json", "--endpoint", server.URL}, &out, &diagnostic) != 1 || out.Len() != 0 {
				t.Fatal("invalid response accepted")
			}
		})
	}
}

func TestExplicitEmptyEndpointRejectedAndOmittedUsesDiscovery(t *testing.T) {
	tokenPath := filepath.Join(t.TempDir(), "private", "owner.token")
	if _, err := local.InitToken(tokenPath); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewV4().String()

	var discoverCalls atomic.Int64
	var lastEndpoint string
	server := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	prevDiscover := discoverDaemon
	discoverDaemon = func(endpoint string) (local.DaemonConnection, error) {
		discoverCalls.Add(1)
		lastEndpoint = endpoint
		if endpoint == "" {
			return localtest.Daemon(t, server.URL), nil
		}
		return localtest.Discover(endpoint)
	}
	t.Cleanup(func() { discoverDaemon = prevDiscover })

	t.Setenv("ARTEL_ENDPOINT", server.URL)
	cases := [][]string{
		{"status", "--json", "--endpoint", ""},
		{"snapshot", "--json", "--endpoint", ""},
		{"requests", "create", "--endpoint", "", "--token-file", tokenPath, "--project", id, "--goal", "test"},
		{"projects", "list", "--endpoint", "", "--token-file", tokenPath},
		{"projects", "delivery-policy", "show", "--endpoint", "", "--token-file", tokenPath, "--project", id},
		{"flow", "confirm", "--endpoint", "", "--token-file", tokenPath, "--unit", id, "--request", id, "--revision", strings.Repeat("a", 40), "--delivered-at", "2026-12-31T00:00:00Z"},
		{"notifications", "list", "--endpoint", "", "--token-file", tokenPath, "--request", id},
		{"callbacks", "list", "--endpoint", "", "--token-file", tokenPath, "--request", id},
		{"block-reactions", "list", "--endpoint", "", "--token-file", tokenPath, "--request", id},
		{"stats", "project", "--endpoint", "", "--token-file", tokenPath, "--project", id},
	}
	for _, args := range cases {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 {
			t.Fatalf("%v: expected exit 2, got %d (out=%q err=%q)", args, code, out.String(), errOut.String())
		}
		if strings.Contains(errOut.String(), "expected --help") {
			t.Fatalf("%v: rejected as unknown command instead of empty --endpoint: %q", args, errOut.String())
		}
	}
	if discoverCalls.Load() != 0 {
		t.Fatalf("explicit empty --endpoint triggered %d discovery calls", discoverCalls.Load())
	}

	// Omitting --endpoint (with no ARTEL_ENDPOINT) must use daemon discovery.
	t.Setenv("ARTEL_ENDPOINT", "")
	var out, errOut bytes.Buffer
	if code := run([]string{"status", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("omitted --endpoint failed discovery: code=%d err=%q", code, errOut.String())
	}
	if discoverCalls.Load() != 1 || lastEndpoint != "" {
		t.Fatalf("expected single discovery call with empty endpoint, got calls=%d endpoint=%q", discoverCalls.Load(), lastEndpoint)
	}
}
