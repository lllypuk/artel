package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func setupStatsCLIScenario(t *testing.T, h *cliResultHarness) (req domain.Request, card domain.RequestCard, coordGrantPath string) {
	t.Helper()
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--goal", "Stats CLI test")
	if err := json.Unmarshal([]byte(created), &req); err != nil {
		t.Fatal(err)
	}
	coordGrantPath = filepath.Join(h.home, "private", "coordinator.grant")
	h.call(t, 0, "requests", "credential", "--request", req.ID, "--participant", "coordinator", "--output", coordGrantPath)

	runCoord := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		full := append([]string{"requests"}, append(args, "--endpoint", h.endpoint, "--agent-file", coordGrantPath)...)
		if code := run(full, &stdout, &stderr); code != 0 {
			t.Fatalf("requests %v exit %d: %s", args, code, stderr.String())
		}
		return stdout.String()
	}
	runCoord("start")
	cardJSON := runCoord("add-card", "--title", "Stats target card")
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		t.Fatal(err)
	}
	devGrantPath := filepath.Join(h.home, "private", "developer.grant")
	h.call(t, 0, "requests", "credential", "--request", req.ID, "--participant", card.ID, "--output", devGrantPath)
	var devOut, devErr bytes.Buffer
	if code := run([]string{"requests", "move", "--endpoint", h.endpoint, "--agent-file", devGrantPath, "--card", card.ID, "--state", "development", "--expected-version", "1"}, &devOut, &devErr); code != 0 {
		t.Fatalf("developer move failed: %d: %s", code, devErr.String())
	}
	return req, card, coordGrantPath
}

func assertStatsCLISubcommands(t *testing.T, h *cliResultHarness, req domain.Request, card domain.RequestCard) {
	t.Helper()
	fromTS := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	toTS := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)

	projOut, projErr := h.call(t, 0, "stats", "project", "--project", h.project.ID, "--json")
	if projErr != "" {
		t.Fatalf("unexpected stderr: %s", projErr)
	}
	var projRep store.ProjectMetricsReport
	if err := json.Unmarshal([]byte(projOut), &projRep); err != nil {
		t.Fatalf("invalid project stats JSON: %v: %s", err, projOut)
	}
	if projRep.ProjectID != h.project.ID || projRep.Live.Counts.OpenRequests.InProgress != 1 || projRep.Live.Counts.OpenCards.Total != 1 {
		t.Fatalf("unexpected project report: %+v", projRep)
	}

	reqOut, _ := h.call(t, 0, "stats", "request", "--request", req.ID, "--from", fromTS, "--to", toTS)
	var reqRep store.RequestMetricsReport
	if err := json.Unmarshal([]byte(reqOut), &reqRep); err != nil {
		t.Fatalf("invalid request stats JSON: %v: %s", err, reqOut)
	}
	if reqRep.RequestID != req.ID || reqRep.Flow.State != "in_progress" || len(reqRep.Cards) != 1 {
		t.Fatalf("unexpected request report: %+v", reqRep)
	}

	taskOut, _ := h.call(t, 0, "stats", "task", "--card", card.ID)
	var taskRep store.CardMetricsReport
	if err := json.Unmarshal([]byte(taskOut), &taskRep); err != nil {
		t.Fatalf("invalid task stats JSON: %v: %s", err, taskOut)
	}
	if taskRep.CardID != card.ID || taskRep.Flow.State != "development" {
		t.Fatalf("unexpected task report: %+v", taskRep)
	}
	h.call(t, 0, "stats", "task", "--card", card.ID, "--request", req.ID, "--from", fromTS)

	agentsOut, _ := h.call(t, 0, "stats", "agents",
		"--project", h.project.ID, "--request", req.ID, "--card", card.ID,
		"--role", "developer", "--adapter", "agy", "--profile", "unknown",
		"--model", "gemini-pro-orchestrator-neon", "--from", fromTS, "--to", toTS, "--json",
	)
	var agentsRep store.AgentMetricsReport
	if err := json.Unmarshal([]byte(agentsOut), &agentsRep); err != nil {
		t.Fatalf("invalid agents stats JSON: %v: %s", err, agentsOut)
	}
	if agentsRep.Window.AsOf == "" || agentsRep.Groups == nil {
		t.Fatalf("unexpected agents report: %+v", agentsRep)
	}
}

func assertStatsCLIAuthDenied(t *testing.T, h *cliResultHarness, coordGrantPath string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	missingToken := filepath.Join(h.home, "private", "missing.token")
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", missingToken}, &outBuf, &errBuf); code != 1 {
		t.Fatalf("missing token exit=%d want 1 stderr=%s", code, errBuf.String())
	}

	outBuf.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", coordGrantPath}, &outBuf, &errBuf); code != 1 {
		t.Fatalf("grant JSON as token-file exit=%d want 1 stderr=%s", code, errBuf.String())
	}

	grantData, err := local.ReadPrivateFile(coordGrantPath)
	if err != nil {
		t.Fatal(err)
	}
	var grant app.RequestCredential
	if err := json.Unmarshal(grantData, &grant); err != nil {
		t.Fatal(err)
	}
	rawCoordTokenPath := filepath.Join(h.home, "private", "coord.token")
	if err := os.WriteFile(rawCoordTokenPath, []byte(grant.Token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
	errBuf.Reset()
	if code := run([]string{"stats", "agents", "--endpoint", h.endpoint, "--token-file", rawCoordTokenPath}, &outBuf, &errBuf); code != 1 || !strings.Contains(errBuf.String(), "HTTP 401") {
		t.Fatalf("assignment token exit=%d stderr=%s", code, errBuf.String())
	}
}

func TestStatsCLISubcommandsAndAuthBoundaries(t *testing.T) {
	h := newCLIResultHarness(t)
	req, card, coordGrantPath := setupStatsCLIScenario(t, h)
	// Ensure ARTEL_REQUEST_CREDENTIAL_FILE is ignored by stats (must still use owner --token-file).
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", coordGrantPath)
	assertStatsCLISubcommands(t, h, req, card)
	assertStatsCLIAuthDenied(t, h, coordGrantPath)
}

func TestStatsCLIHelpAndSyntaxValidation(t *testing.T) {
	for _, helpArgs := range [][]string{
		{"stats", "--help"},
		{"stats", "-h"},
		{"stats", "project", "--help"},
		{"stats", "request", "--help"},
		{"stats", "task", "--help"},
		{"stats", "agents", "--help"},
	} {
		var out, errOut bytes.Buffer
		if code := run(helpArgs, &out, &errOut); code != 0 || errOut.Len() != 0 {
			t.Fatalf("%v: exit=%d err=%s", helpArgs, code, errOut.String())
		}
		if len(helpArgs) >= 2 && (helpArgs[1] == "--help" || helpArgs[1] == "agents") {
			if !strings.Contains(out.String(), "--card") || !strings.Contains(out.String(), "--profile") {
				t.Fatalf("%v help missing --card/--profile notes:\n%s", helpArgs, out.String())
			}
		} else if len(helpArgs) >= 2 && helpArgs[1] == "task" {
			if !strings.Contains(out.String(), "--card") {
				t.Fatalf("%v help missing --card note:\n%s", helpArgs, out.String())
			}
		}
	}

	badID := "not-a-uuid"
	validID := uuid.NewV4().String()
	t1 := "2026-12-12T10:00:00Z"
	t0 := "2026-12-12T09:00:00Z"
	for _, badArgs := range [][]string{
		{"stats"},
		{"stats", "unknown"},
		{"stats", "project"},
		{"stats", "project", "--project", badID},
		{"stats", "project", "--project", validID, "--as-of", t1},
		{"stats", "project", "--project", validID, "--agent-file", "/tmp/x"},
		{"stats", "request"},
		{"stats", "request", "--request", badID},
		{"stats", "task"},
		{"stats", "task", "--task", validID},
		{"stats", "task", "--card", badID},
		{"stats", "task", "--card", validID, "--request", badID},
		{"stats", "agents", "--role", "owner"},
		{"stats", "agents", "--adapter", "claude"},
		{"stats", "agents", "--profile", ""},
		{"stats", "agents", "--model", ""},
		{"stats", "agents", "--from", ""},
		{"stats", "agents", "--from", "not-rfc3339"},
		{"stats", "agents", "--from", t1, "--to", t0},
		{"stats", "agents", "--from", t1, "--to", t1},
		{"stats", "agents", "--endpoint", "http://example.invalid:7331"},
		{"stats", "agents", "extra-arg"},
	} {
		var out, errOut bytes.Buffer
		if code := run(badArgs, &out, &errOut); code != 2 || out.Len() != 0 || errOut.Len() == 0 {
			t.Fatalf("%v: exit=%d out=%q err=%q", badArgs, code, out.String(), errOut.String())
		}
	}
}
