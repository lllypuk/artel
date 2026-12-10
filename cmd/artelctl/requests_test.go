package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lllypuk/artel/internal/domain"
)

func TestRequestsCLIThroughDaemon(t *testing.T) {
	h := newCLIResultHarness(t)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--goal", "Local change")
	var r domain.Request
	if err := json.Unmarshal([]byte(created), &r); err != nil || r.Goal != "Local change" {
		t.Fatal(created)
	}
	path := filepath.Join(h.home, "private", "coordinator.json")
	out, diag := h.call(t, 0, "requests", "credential", "--request", r.ID, "--participant", "coordinator", "--output", path)
	if strings.Contains(out+diag, "token") {
		t.Fatal("credential printed")
	}
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", path)
	var stdout, stderr bytes.Buffer
	runAgent := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		args = append(args, "--endpoint", h.endpoint)
		if code := run(append([]string{"requests"}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		return stdout.String()
	}
	runAgent("start")
	card := runAgent("add-card", "--title", "Implement")
	if !strings.Contains(card, "Implement") {
		t.Fatal(card)
	}
	key := uuid.NewString()
	args := []string{"message", "--recipient", "owner", "--text", "Review now", "--request-id", key}
	if first := runAgent(args...); first != runAgent(args...) {
		t.Fatal("CLI replay differs")
	}
	for _, pair := range [][2]string{{"show", "Local change"}, {"channel", "Review now"}, {"result", "null"}, {"cards", "Implement"}} {
		if got := runAgent(pair[0]); !strings.Contains(got, pair[1]) {
			t.Fatalf("%s: %s", pair[0], got)
		}
	}
}
