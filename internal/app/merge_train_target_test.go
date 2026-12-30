package app

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func TestMergeTrainFinalReviewGoalPreservesFullContextAndRejectsOverflowOrEmptyPlanGoal(t *testing.T) {
	longPlanTail := "ACCEPTANCE_CRITERION_AT_BYTE_1850"
	longPlanGoal := strings.Repeat("p", 1850) + " " + longPlanTail
	longTaskTail := "FINAL_TASK_CRITERION_AT_BYTE_1100"
	longTaskGoal := strings.Repeat("t", 1100) + " " + longTaskTail
	sibs := make([]store.MergeTrainPlanTaskContext, 0, 4)
	for i := range 4 {
		sibs = append(sibs, store.MergeTrainPlanTaskContext{
			ItemID:           fmt.Sprintf("item-%d", i),
			InitialRequestID: fmt.Sprintf("orig-req-%d", i),
			RequestID:        fmt.Sprintf("fix-req-%d", i),
			MergedRevision:   strings.Repeat(fmt.Sprintf("%x", i+1), 40),
			Goal:             strings.Repeat("s", 350) + fmt.Sprintf(" SIBLING_FIX_%d", i),
			Requests: []store.MergeTrainPlanRequestContext{
				{RequestID: fmt.Sprintf("orig-req-%d", i), Goal: fmt.Sprintf("SIBLING_ORIG_%d", i)},
				{RequestID: fmt.Sprintf("fix-req-%d", i), Goal: strings.Repeat("s", 350) + fmt.Sprintf(" SIBLING_FIX_%d", i)},
			},
		})
	}
	req := MergeTrainReviewRequest{
		ItemID:           uuid.NewV4().String(),
		DeliveryGroupID:  uuid.NewV4().String(),
		FocusInteraction: true,
		PlanContext: &store.MergeTrainPlanReviewContext{
			PlanGoal:    longPlanGoal,
			CurrentGoal: longTaskGoal,
			CurrentRequests: []store.MergeTrainPlanRequestContext{
				{RequestID: "final-orig-req", Goal: "FINAL_ORIG_CRITERION"},
				{RequestID: "final-fix-req", Goal: longTaskGoal},
			},
			MergedTasks: sibs,
		},
	}
	goal, err := buildMergeTrainReviewGoal(req)
	if err != nil {
		t.Fatalf("buildMergeTrainReviewGoal unexpected error: %v", err)
	}
	for _, want := range []string{longPlanTail, "FINAL_ORIG_CRITERION", longTaskTail, "SIBLING_ORIG_0", "SIBLING_FIX_0", "SIBLING_ORIG_3", "SIBLING_FIX_3", sibs[3].MergedRevision} {
		if !strings.Contains(goal, want) {
			t.Fatalf("expected untruncated review goal to contain %q", want)
		}
	}

	// Oversized input must fail closed rather than silently truncating.
	oversized := req
	oversized.PlanContext = &store.MergeTrainPlanReviewContext{
		PlanGoal:    longPlanGoal,
		CurrentGoal: strings.Repeat("z", maxMergeTrainReviewGoalBytes+128),
		MergedTasks: sibs,
	}
	if _, err := buildMergeTrainReviewGoal(oversized); err == nil {
		t.Fatal("expected buildMergeTrainReviewGoal to reject input exceeding max size")
	}

	// Empty approved plan goal on a grouped final review must fail closed in both
	// buildMergeTrainReviewGoal and TrustedMergeTrainReviewRunner.RunMergeTrainReview.
	emptyPlanReq := req
	emptyPlanReq.PlanContext = &store.MergeTrainPlanReviewContext{
		PlanGoal:    "   \n\t ",
		CurrentGoal: "Final task only",
		MergedTasks: sibs,
	}
	if _, err := buildMergeTrainReviewGoal(emptyPlanReq); err == nil {
		t.Fatal("expected buildMergeTrainReviewGoal to reject empty grouped plan goal")
	}
	runner := NewTrustedMergeTrainReviewRunner(nil, nil, local.Paths{}, nil, nil)
	out, err := runner.RunMergeTrainReview(t.Context(), emptyPlanReq)
	if err != nil {
		t.Fatalf("expected structured fail-closed outcome, got err=%v", err)
	}
	if out.Passed || out.ReviewRef != "" {
		t.Fatalf("expected failed outcome without review_ref for empty plan goal, got %+v", out)
	}
}

func TestBuildRevmuxRunConfigAndProjectReviewMaxRoundsMap(t *testing.T) {
	cfg := &acp.ReviewConfig{
		Binary:             "/usr/local/bin/revmux",
		ConfigDir:          "/srv/revmux/cfg",
		Home:               "/srv/revmux/home",
		PathDirs:           []string{"/usr/local/bin"},
		TimeoutSeconds:     900,
		IdleTimeoutSeconds: 360,
		HardTimeoutSeconds: 800,
		MaxRounds:          1,
		AgyBin:             "/usr/local/bin/agy",
		CodexSandbox:       "read-only",
	}
	got := buildRevmuxRunConfig(cfg, 900*time.Second)
	if got.IdleTimeout != 360*time.Second || got.HardTimeout != 800*time.Second || got.Timeout != 900*time.Second || got.Binary != cfg.Binary {
		t.Fatalf("buildRevmuxRunConfig dropped timeout overrides: %+v", got)
	}
	projID := uuid.NewV4().String()
	snap := &ACPRuntimeSnapshot{
		Resolved: acp.ResolvedConfig{
			Config: acp.Config{
				Projects: map[string]acp.Project{
					projID: {Review: cfg},
				},
			},
		},
	}
	rounds := ProjectReviewMaxRoundsMap(snap)
	if rounds[projID] != 1 {
		t.Fatalf("ProjectReviewMaxRoundsMap = %+v, want %s:1", rounds, projID)
	}
}
