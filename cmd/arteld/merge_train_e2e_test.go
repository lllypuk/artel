package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// Observable failure: a real arteld daemon restarted mid-lifecycle or driving
// artelctl merge-train over HTTP could lose queued merge train state, fail to
// execute local verification against the isolated checkout, mutate the owner's
// main branch/dirty files, or lose the Kanban merge_train summary across restarts.
func TestRealProcessMergeTrainLocalVerifyAndRestartRecovery(t *testing.T) {
	f := setupRealProcessCheckFixture(t)
	seeded := f.seedTwoCompletedRequestsProject("mt-e2e", domain.ReviewModeCoordinator, "a.txt", "b.txt")

	checkScript := writeProcessScript(t, f.base, "mt-check.sh", `set -eu; test -f a.txt`)
	acpCfg := f.writeACPConfig("acp-mt.json", map[string]*acp.DeliveryChecksConfig{
		seeded.id: {
			Default:        "smoke",
			TimeoutSeconds: 30,
			Checks: map[string]acp.DeliveryCheck{
				"smoke": {Command: []string{checkScript}},
			},
		},
	})

	endpoint, stop := f.startRealDaemon(acpCfg)
	itemID := enqueueMergeTrainCLI(t, f, endpoint, seeded.id, seeded.reqA)
	detail := waitForMergeTrainManualMerge(t, f, endpoint, itemID)
	assertMergeTrainOwnerRepoUntouched(t, seeded)

	// Stop and restart the real daemon; verify durable state survives cleanly
	// without duplicate attempts or lost Kanban summary.
	stop()

	endpoint2, stop2 := f.startRealDaemon(acpCfg)
	defer stop2()

	assertMergeTrainAfterRestart(t, f, endpoint2, seeded.id, seeded.reqA, itemID, detail.Item.CandidateGen)
}

func enqueueMergeTrainCLI(t *testing.T, f *realProcessCheckFixture, endpoint, projectID, requestID string) string {
	t.Helper()
	stdout, stderr, code := f.runCLI(endpoint,
		"merge-train", "enqueue",
		"--project", projectID,
		"--request", requestID,
		"--target-branch", "main",
	)
	if code != 0 {
		t.Fatalf("merge-train enqueue failed (code=%d): stdout=%s stderr=%s", code, stdout, stderr)
	}
	var enqResp struct {
		Item domain.MergeTrainItem `json:"item"`
	}
	if err := json.Unmarshal([]byte(stdout), &enqResp); err != nil {
		t.Fatalf("unmarshal enqueue output: %v\n%s", err, stdout)
	}
	if enqResp.Item.ID == "" {
		t.Fatalf("expected non-empty item id: %s", stdout)
	}
	return enqResp.Item.ID
}

func waitForMergeTrainManualMerge(t *testing.T, f *realProcessCheckFixture, endpoint, itemID string) domain.MergeTrainItemDetail {
	t.Helper()
	var detail domain.MergeTrainItemDetail
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, errOut, rc := f.runCLI(endpoint, "merge-train", "show", "--item", itemID)
		if rc != 0 {
			t.Fatalf("merge-train show failed (code=%d): stdout=%s stderr=%s", rc, out, errOut)
		}
		if err := json.Unmarshal([]byte(out), &detail); err != nil {
			t.Fatalf("unmarshal show output: %v\n%s", err, out)
		}
		if detail.Item.State == domain.MergeTrainStateAwaitingManualMerge {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if detail.Item.State != domain.MergeTrainStateAwaitingManualMerge {
		t.Fatalf("expected state=%s after local verification, got %+v", domain.MergeTrainStateAwaitingManualMerge, detail.Item)
	}
	if !detail.Item.ChecksPassed || detail.Item.RuntimeExternalDeliveryEnabled {
		t.Fatalf("expected ChecksPassed=true and RuntimeExternalDeliveryEnabled=false, got %+v", detail.Item)
	}
	if detail.Item.WaitReason != domain.MergeTrainReasonExternalDeliveryDisabled {
		t.Fatalf("expected wait_reason=%q, got %q", domain.MergeTrainReasonExternalDeliveryDisabled, detail.Item.WaitReason)
	}
	return detail
}

func assertMergeTrainOwnerRepoUntouched(t *testing.T, seeded seededProject) {
	t.Helper()
	if gotHead := runProcessGit(t, seeded.repoDir, "rev-parse", "refs/heads/main"); gotHead != seeded.baseRev {
		t.Fatalf("owner main moved from %s to %s", seeded.baseRev, gotHead)
	}
	dirtyBytes, err := os.ReadFile(seeded.dirtyFile)
	if err != nil || string(dirtyBytes) != seeded.dirtyValue {
		t.Fatalf("owner dirty file altered: err=%v content=%q", err, string(dirtyBytes))
	}
}

func assertMergeTrainAfterRestart(t *testing.T, f *realProcessCheckFixture, endpoint, projectID, reqID, itemID string, wantGen int64) {
	t.Helper()
	listOut, listErr, listCode := f.runCLI(endpoint, "merge-train", "list", "--project", projectID)
	if listCode != 0 {
		t.Fatalf("merge-train list after restart failed (%d): %s %s", listCode, listOut, listErr)
	}
	var queue domain.MergeTrainQueueView
	if err := json.Unmarshal([]byte(listOut), &queue); err != nil {
		t.Fatalf("unmarshal queue after restart: %v\n%s", err, listOut)
	}
	if len(queue.Items) != 1 || queue.Items[0].ID != itemID || queue.Items[0].State != domain.MergeTrainStateAwaitingManualMerge || queue.Items[0].CandidateGen != wantGen {
		t.Fatalf("unexpected queue after restart: %+v", queue.Items)
	}

	textOut, textErr, textCode := f.runCLI(endpoint, "merge-train", "show", "--item", itemID, "--format", "text")
	if textCode != 0 || !strings.Contains(textOut, "проверено локально") {
		t.Fatalf("unexpected text show output (code=%d err=%s):\n%s", textCode, textErr, textOut)
	}

	db, err := store.Open(t.Context(), f.dataDir+"/artel.sqlite")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	kanban, err := db.KanbanTasks(t.Context(), store.KanbanTasksQuery{ProjectID: projectID})
	if err != nil {
		t.Fatalf("KanbanTasks: %v", err)
	}
	for _, task := range kanban.Tasks {
		if task.RequestID == reqID && task.MergeTrain != nil && task.MergeTrain.ItemID == itemID {
			if task.MergeTrain.State != domain.MergeTrainStateAwaitingManualMerge {
				t.Fatalf("unexpected kanban merge_train state: %+v", task.MergeTrain)
			}
			return
		}
	}
	t.Fatalf("expected kanban task for %s to include merge_train summary", reqID)
}
