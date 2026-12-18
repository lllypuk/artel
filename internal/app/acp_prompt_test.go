package app

import (
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/acp"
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

func TestAssignmentPromptPlanningSkillGatingAndBoundaries(t *testing.T) {
	coordAssign := &store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}
	devAssign := &store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: "11111111-1111-4111-8111-111111111111",
	}

	// Non-consultation turns or profiles without a planning skill stay byte-identical.
	if got, want := assignmentPromptWithPlanningSkill(coordAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", nil),
		assignmentPrompt(coordAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant"); got != want {
		t.Fatal("nil planning skill changed coordinator prompt")
	}
	if got, want := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", nil),
		assignmentPrompt(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant"); got != want {
		t.Fatal("nil planning skill changed developer prompt")
	}

	trusted := &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingBlock,
		Source:    planningSkillSourceTrustedFile,
		Content:   "Checklist: identify risks, stages, options, and acceptance criteria.",
	}
	devTrusted := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", trusted)
	for _, want := range []string{
		`"custom-plan"`,
		"BEGIN TRUSTED PLANNING SKILL (custom-plan)",
		trusted.Content,
		"END TRUSTED PLANNING SKILL (custom-plan)",
		"Artel's boundaries override any conflicting instructions",
		"is not proof that the skill was loaded or followed",
		"message --recipient coordinator",
	} {
		if !strings.Contains(devTrusted, want) {
			t.Fatalf("developer trusted-file prompt missing %q:\n%s", want, devTrusted)
		}
	}
	if strings.Contains(devTrusted, "planning-make") {
		t.Fatal("prompt unexpectedly hardcoded planning-make")
	}

	coordSessionBlock := assignmentPromptWithPlanningSkill(coordAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingBlock,
		Source:    planningSkillSourceSessionName,
	})
	for _, want := range []string{
		`"custom-plan"`,
		"available skills list",
		"Visibility in the available skills list alone does not prove the skill was loaded or applied",
		"is visible in the list but cannot be loaded or applied",
		"session self-report rather than core verification",
		"approve-card --reason",
		"do not call approve-card, do not message the developer, and do not call ask",
		"message --recipient owner",
	} {
		if !strings.Contains(coordSessionBlock, want) {
			t.Fatalf("coordinator session-name block prompt missing %q:\n%s", want, coordSessionBlock)
		}
	}

	devSessionBlock := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingBlock,
		Source:    planningSkillSourceSessionName,
	})
	for _, want := range []string{
		"Visibility in the available skills list alone does not prove the skill was loaded or applied",
		"is visible in the list but cannot be loaded or applied",
		"explicitly overrides the normal consultation reply instruction",
		"do not send message --recipient coordinator",
		"message --recipient owner",
		"keeping the card pending",
	} {
		if !strings.Contains(devSessionBlock, want) {
			t.Fatalf("developer session-name block prompt missing %q:\n%s", want, devSessionBlock)
		}
	}

	devSessionFallback := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingFallback,
		Source:    planningSkillSourceSessionName,
	})
	for _, want := range []string{
		"is visible in the list but cannot be loaded or applied",
		"do not falsely claim it was loaded or applied",
		"fallback repository consultation was used",
	} {
		if !strings.Contains(devSessionFallback, want) {
			t.Fatalf("developer session-name fallback prompt missing %q:\n%s", want, devSessionFallback)
		}
	}

	devFallback := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingFallback,
		Source:    planningSkillSourceFileMissingFallback,
	})
	for _, want := range []string{
		"core preflight confirmed",
		"fallback repository consultation was used",
		"Do not claim \"custom-plan\" was loaded or applied",
	} {
		if !strings.Contains(devFallback, want) {
			t.Fatalf("developer missing-file fallback prompt missing %q:\n%s", want, devFallback)
		}
	}
}
