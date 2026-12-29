package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/version"
)

func TestArteldHelpAndVersionBeforeResolveAndListen(t *testing.T) {
	// Point HOME/XDG to invalid relative paths to prove --help/--version never touch local.Resolve, SQLite, or sockets.
	t.Setenv("HOME", "relative/not-a-home")
	t.Setenv("XDG_DATA_HOME", "relative/data")
	t.Setenv("XDG_CONFIG_HOME", "relative/cfg")

	for _, args := range [][]string{{"--help"}, {"-h"}} {
		var out, errOut bytes.Buffer
		code := serveInScope(t.Context(), args, &out, &errOut, daemonScope{}, nil)
		if code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "Usage: arteld") || !strings.Contains(out.String(), "--acp-config") {
			t.Fatalf("args=%v: got code=%d out=%q err=%q", args, code, out.String(), errOut.String())
		}
	}

	var vOut, vErr bytes.Buffer
	code := serveInScope(t.Context(), []string{"--version"}, &vOut, &vErr, daemonScope{}, nil)
	wantVer := "arteld " + version.Release + "\n"
	if code != 0 || vErr.Len() != 0 || vOut.String() != wantVer {
		t.Fatalf("--version: got code=%d out=%q err=%q, want %q", code, vOut.String(), vErr.String(), wantVer)
	}

	for _, bad := range [][]string{
		{"--unknown-flag"},
		{"positional"},
		{"--version", "--listen", "127.0.0.1:7331"},
		{"--version=false"},
		{"--version", "--version=false"},
		{"--help", "garbage"},
		{"--help", "--unknown"},
		{"-h", "--data-dir", "/tmp/x"},
		{"--help", "--help"},
	} {
		var out, errOut bytes.Buffer
		_, handled, code := parseDaemonOptions(bad, &out, &errOut)
		if !handled || code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("bad args=%v: got handled=%v code=%d out=%q err=%q, want handled=true exit 2 on stderr", bad, handled, code, out.String(), errOut.String())
		}
	}
}
