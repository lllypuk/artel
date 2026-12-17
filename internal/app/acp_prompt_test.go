package app

import (
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestCoordinatorAssignmentPromptIncludesSummaryGuidance(t *testing.T) {
	a := &store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}
	prompt := assignmentPrompt(a, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	for _, want := range []string{
		"--summary",
		"without --summary",
		"8192 UTF-8 bytes",
		"owner's language",
		"what changed relative to the original goal",
		"how to use the result",
		"what was verified",
		"what limitations remain",
		"what action (if any) is required from the owner",
		"Do not duplicate the exact local revision SHA",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("coordinator prompt missing %q:\n%s", want, prompt)
		}
	}
}

// TestAssignmentPromptWiresRoleAutonomyGuidance verifies that the shared ACP
// prompt includes each role's autonomy guidance block in the matching role and
// omits the other role's block without asserting literal wording. This only
// checks prompt assembly in the core; live model adherence is observed
// separately on real adapter runs.
func TestAssignmentPromptWiresRoleAutonomyGuidance(t *testing.T) {
	if strings.TrimSpace(coordinatorAutonomyGuidance) == "" || strings.TrimSpace(developerDirectExecutionGuidance) == "" {
		t.Fatal("role autonomy guidance blocks must be non-empty")
	}
	coord := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	dev := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: "11111111-1111-4111-8111-111111111111",
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")

	if !strings.Contains(coord, coordinatorAutonomyGuidance) {
		t.Fatal("coordinator prompt missing coordinator autonomy guidance block")
	}
	if strings.Contains(coord, developerDirectExecutionGuidance) {
		t.Fatal("coordinator prompt unexpectedly includes developer direct-execution block")
	}
	if !strings.Contains(dev, developerDirectExecutionGuidance) {
		t.Fatal("developer prompt missing developer direct-execution guidance block")
	}
	if strings.Contains(dev, coordinatorAutonomyGuidance) {
		t.Fatal("developer prompt unexpectedly includes coordinator autonomy block")
	}
}

func TestAssignmentPromptWiresPlanningConsultationGuidance(t *testing.T) {
	if strings.TrimSpace(coordinatorPlanningConsultationGuidance) == "" || strings.TrimSpace(developerPlanningConsultationGuidance) == "" {
		t.Fatal("planning consultation guidance blocks must be non-empty")
	}
	coord := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	dev := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: "11111111-1111-4111-8111-111111111111",
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")

	if !strings.Contains(coord, coordinatorPlanningConsultationGuidance) {
		t.Fatal("coordinator prompt missing planning consultation guidance block")
	}
	if strings.Contains(coord, developerPlanningConsultationGuidance) {
		t.Fatal("coordinator prompt unexpectedly includes developer consultation block")
	}
	if !strings.Contains(dev, developerPlanningConsultationGuidance) {
		t.Fatal("developer prompt missing planning consultation guidance block")
	}
	if strings.Contains(dev, coordinatorPlanningConsultationGuidance) {
		t.Fatal("developer prompt unexpectedly includes coordinator consultation block")
	}
}
