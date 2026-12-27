package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// Observable failure: artelctl flow and stats flow commands could reject valid
// flags, allow participant credentials on owner-only mutations, fail to warn
// on accounting-only cancel, or lose idempotent retry with --request-id.
func TestFlowAndStatsFlowCLICommands(t *testing.T) {
	h := newCLIResultHarness(t)
	initCLIGitRepo(t, h.project.RootPath)
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")

	// Help text checks.
	for _, helpArgs := range [][]string{
		{"flow", "--help"},
		{"flow", "confirm", "--help"},
		{"flow", "cancel", "--help"},
		{"flow", "check-start", "--help"},
		{"flow", "check-finish", "--help"},
		{"stats", "flow", "--help"},
	} {
		var out, errOut bytes.Buffer
		if code := run(helpArgs, &out, &errOut); code != 0 || out.Len() == 0 {
			t.Fatalf("help %v failed: code=%d stderr=%s", helpArgs, code, errOut.String())
		}
	}

	// Create target-branch request with explicit timezone.
	created, _ := h.call(t, 0, "requests", "create", "--project", h.project.ID, "--goal", "CLI flow test", "--flow-target", "main", "--flow-timezone", "UTC")
	var req domain.Request
	if err := json.Unmarshal([]byte(created), &req); err != nil || req.FlowUnitID == "" {
		t.Fatalf("expected created request with flow_unit_id, got %s err=%v", created, err)
	}

	// Owner-only guard rejects ARTEL_REQUEST_CREDENTIAL_FILE on flow commands.
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "/tmp/fake-grant")
	h.call(t, 2, "flow", "cancel", "--unit", req.FlowUnitID, "--request", req.ID, "--reason", "blocked by env")
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")

	// Start and finish an external check with explicit idempotency --request-id replay.
	baseSHA := strings.Repeat("a", 40)
	headSHA := strings.Repeat("b", 40)
	checkKey := uuid.NewV4().String()
	chkOut1, _ := h.call(t, 0, "flow", "check-start", "--unit", req.FlowUnitID, "--request", req.ID,
		"--kind", "pre_mr", "--attempt", "1", "--base-revision", baseSHA, "--head-revision", headSHA, "--request-id", checkKey)
	chkOut2, _ := h.call(t, 0, "flow", "check-start", "--unit", req.FlowUnitID, "--request", req.ID,
		"--kind", "pre_mr", "--attempt", "1", "--base-revision", baseSHA, "--head-revision", headSHA, "--request-id", checkKey)
	if chkOut1 != chkOut2 {
		t.Fatalf("idempotent check-start replay mismatch:\n1=%s\n2=%s", chkOut1, chkOut2)
	}
	var chk domain.FlowCheck
	if err := json.Unmarshal([]byte(chkOut1), &chk); err != nil {
		t.Fatal(err)
	}
	h.call(t, 0, "flow", "check-finish", "--unit", req.FlowUnitID, "--check", chk.ID, "--outcome", "passed")

	// Query stats flow summary and unit history.
	statsOut, _ := h.call(t, 0, "stats", "flow", "--project", h.project.ID, "--unit", req.FlowUnitID)
	var rep store.ProjectFlowMetricsReport
	if err := json.Unmarshal([]byte(statsOut), &rep); err != nil {
		t.Fatalf("decode stats flow failed: %v: %s", err, statsOut)
	}
	if rep.ProjectID != h.project.ID || rep.SnapshotID == "" || rep.Unit == nil || len(rep.Unit.Attempts[0].ExternalChecks) != 1 {
		t.Fatalf("unexpected stats flow output: %+v", rep)
	}

	// Cancel flow accounting and verify stale_snapshot error on old snapshot_id.
	cancelOut, _ := h.call(t, 0, "flow", "cancel", "--unit", req.FlowUnitID, "--request", req.ID, "--reason", "drop accounting")
	var cancelResp domain.FlowCancelResult
	if err := json.Unmarshal([]byte(cancelOut), &cancelResp); err != nil || !cancelResp.RequestStillOpen || cancelResp.AccountingOnlyNote == "" {
		t.Fatalf("unexpected flow cancel output: %s err=%v", cancelOut, err)
	}
	_, staleErr := h.call(t, 1, "stats", "flow", "--project", h.project.ID, "--snapshot", rep.SnapshotID, "--list", "wip")
	if !strings.Contains(staleErr, "stale_snapshot") {
		t.Fatalf("expected stale_snapshot error, got %q", staleErr)
	}
}
