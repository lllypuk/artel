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

	for role, prompt := range map[string]string{"coordinator": coord, "developer": dev} {
		for _, forbidden := range []string{"epic_key", "epic-channel", "epic-ack", "epic-publish", "epic-goals", "expected-epic-version", "epic_work"} {
			if strings.Contains(prompt, forbidden) {
				t.Fatalf("%s prompt unexpectedly contains removed epic instruction %q:\n%s", role, forbidden, prompt)
			}
		}
	}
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

// Observable failure: without role-specific plan guidance in the shared ACP
// prompt, coordinators would not know how to save or reconcile versioned plans
// with save-plan (including expected_version 0 and 409 conflicts) and
// developers would not know to inspect plan updates across session switches or
// that plans are read-only and do not approve pending cards.
// Coverage gap: existing prompt tests check autonomy, consultation, and
// planning skill blocks, but do not check shared plan guidance.
func TestAssignmentPromptWiresRequestPlanGuidance(t *testing.T) {
	if strings.TrimSpace(coordinatorRequestPlanGuidance) == "" || strings.TrimSpace(developerRequestPlanGuidance) == "" {
		t.Fatal("request plan guidance blocks must be non-empty")
	}
	coord := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: domain.Coordinator,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	dev := assignmentPrompt(&store.ACPAssignment{
		RequestID:   "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant: "11111111-1111-4111-8111-111111111111",
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")

	if !strings.Contains(coord, coordinatorRequestPlanGuidance) {
		t.Fatal("coordinator prompt missing request plan guidance block")
	}
	if strings.Contains(coord, developerRequestPlanGuidance) {
		t.Fatal("coordinator prompt unexpectedly includes developer plan guidance block")
	}
	assertPromptContainsAll(t, "coordinator plan guidance", coord, "requests plan", "plan --version", "save-plan --expected-version", "HTTP 409")

	if !strings.Contains(dev, developerRequestPlanGuidance) {
		t.Fatal("developer prompt missing request plan guidance block")
	}
	if strings.Contains(dev, coordinatorRequestPlanGuidance) {
		t.Fatal("developer prompt unexpectedly includes coordinator plan guidance block")
	}
	assertPromptContainsAll(t, "developer plan guidance", dev, "requests plan", "plan --version", "read-only")
	if strings.Contains(dev, "save-plan") {
		t.Fatalf("developer prompt unexpectedly mentions write command save-plan:\n%s", dev)
	}
}

func assertPromptContainsAll(t *testing.T, label, prompt string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(prompt, want) {
			t.Fatalf("%s missing %q:\n%s", label, want, prompt)
		}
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

	for _, roleCase := range []struct {
		label  string
		assign *store.ACPAssignment
		want   string
	}{
		{"developer", devAssign, "while keeping the card pending"},
		{"coordinator", coordAssign, "without approving the card or re-waking the developer"},
	} {
		for _, policy := range []string{acp.PlanningSkillMissingBlock, acp.PlanningSkillMissingFallback} {
			trusted := &planningSkillTurn{
				Name:      "custom-plan",
				OnMissing: policy,
				Source:    planningSkillSourceTrustedFile,
				Content:   "Checklist: identify risks, stages, options, and acceptance criteria.",
			}
			got := assignmentPromptWithPlanningSkill(roleCase.assign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", trusted)
			assertPromptContainsAll(t, roleCase.label+" trusted-file ("+policy+")", got,
				`"custom-plan"`,
				"BEGIN TRUSTED PLANNING SKILL (custom-plan)",
				trusted.Content,
				"END TRUSTED PLANNING SKILL (custom-plan)",
				"Artel's boundaries override any conflicting instructions",
				"is not proof that the skill was loaded or followed",
				"cannot be applied within Artel's consultation boundaries",
			)
			if policy == acp.PlanningSkillMissingBlock {
				assertPromptContainsAll(t, roleCase.label+" trusted-file (block)", got,
					"follow project policy block",
					"explicitly overrides normal consultation instructions",
					"do not send any message including owner or coordinator",
					"do not call ask, approve-card, move, or any other mutation",
					roleCase.want,
				)
			} else {
				assertPromptContainsAll(t, roleCase.label+" trusted-file (fallback)", got,
					"follow project policy fallback",
					"do not falsely claim \"custom-plan\" was loaded or applied",
					"fallback repository consultation was used",
				)
			}
			if strings.Contains(got, "planning-make") {
				t.Fatalf("%s prompt unexpectedly hardcoded planning-make", roleCase.label)
			}
		}
	}

	coordSessionBlock := assignmentPromptWithPlanningSkill(coordAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingBlock,
		Source:    planningSkillSourceSessionName,
	})
	assertPromptContainsAll(t, "coordinator session-name block", coordSessionBlock,
		`"custom-plan"`,
		"available skills list",
		"Visibility in the available skills list alone does not prove the skill was loaded or applied",
		"is visible in the list but cannot be loaded or applied",
		"session self-report rather than core verification",
		"approve-card --reason",
		"do not send any message including owner or coordinator",
		"do not call ask, approve-card, move, or any other mutation",
		"without approving the card or re-waking the developer",
	)

	devSessionBlock := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingBlock,
		Source:    planningSkillSourceSessionName,
	})
	assertPromptContainsAll(t, "developer session-name block", devSessionBlock,
		"Visibility in the available skills list alone does not prove the skill was loaded or applied",
		"is visible in the list but cannot be loaded or applied",
		"explicitly overrides normal consultation instructions",
		"do not send any message including owner or coordinator",
		"do not call ask, approve-card, move, or any other mutation",
		"while keeping the card pending",
	)

	devSessionFallback := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingFallback,
		Source:    planningSkillSourceSessionName,
	})
	assertPromptContainsAll(t, "developer session-name fallback", devSessionFallback,
		"is visible in the list but cannot be loaded or applied",
		"do not falsely claim \"custom-plan\" was loaded or applied",
		"fallback repository consultation was used",
	)

	devFallback := assignmentPromptWithPlanningSkill(devAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", &planningSkillTurn{
		Name:      "custom-plan",
		OnMissing: acp.PlanningSkillMissingFallback,
		Source:    planningSkillSourceFileMissingFallback,
	})
	assertPromptContainsAll(t, "developer missing-file fallback", devFallback,
		"core preflight confirmed",
		"fallback repository consultation was used",
		"Do not claim \"custom-plan\" was loaded or applied",
	)
}
