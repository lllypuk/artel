package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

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

func setupMixedProtocolPromptStore(t *testing.T) (*store.Store, string, string, string) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, "artel.sqlite")
	s, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	projRoot := t.TempDir()
	projName := "Mixed Queue"
	projRes, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &projRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}
	createReq := func(goal, protocol string) string {
		t.Helper()
		res, err := s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
			ProjectID: proj.ID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow,
		})
		if err != nil {
			t.Fatal(err)
		}
		var req domain.Request
		if err := json.Unmarshal(res.Body, &req); err != nil {
			t.Fatal(err)
		}
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rawDB.Close() }()
		if protocol == "" {
			if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?", req.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := rawDB.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?", protocol, req.ID); err != nil {
				t.Fatal(err)
			}
		}
		return req.ID
	}

	_ = createReq("Unknown protocol first", "future_v99")
	reqLeg := createReq("Legacy second", domain.RequestProtocolLegacy)
	reqRF := createReq("Review flow third", domain.RequestProtocolReviewFlow)
	return s, proj.ID, reqLeg, reqRF
}

func claimPromptTurnAndMutate(
	t *testing.T,
	s *store.Store,
	projID, wantReq, wantPart, wantProto, wantContains, wantNotContains string,
	body func(a *store.ACPAssignment),
) {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || w == nil || w.Assignment == nil {
		t.Fatalf("expected claim %s/%s, got %+v err=%v", wantReq, wantPart, w, err)
	}
	a := w.Assignment
	if a.RequestID != wantReq || a.Participant != wantPart || a.ProtocolVersion != wantProto {
		t.Fatalf("got claim (%s, %s, proto=%q), want (%s, %s, proto=%q)", a.RequestID, a.Participant, a.ProtocolVersion, wantReq, wantPart, wantProto)
	}
	prompt := assignmentPrompt(a, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	if !strings.Contains(prompt, wantContains) {
		t.Fatalf("prompt for %s/%s missing %q", wantReq, wantPart, wantContains)
	}
	if strings.Contains(prompt, wantNotContains) {
		t.Fatalf("prompt for %s/%s unexpectedly contains %q", wantReq, wantPart, wantNotContains)
	}
	if err := s.StartACPPrompt(t.Context(), a, uuid.NewV4().String(), "pk"); err != nil {
		t.Fatal(err)
	}
	body(a)
	if err := s.FinishACP(t.Context(), a, ""); err != nil {
		t.Fatal(err)
	}
}

func mustStartAndAddPromptCard(t *testing.T, s *store.Store, a *store.ACPAssignment, title string) domain.RequestCard {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: a.RequestID, Actor: domain.Coordinator, Action: "start", Claim: a.Claim}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}
	res, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: a.RequestID, Actor: domain.Coordinator, Action: "add-card", Claim: a.Claim}, uuid.NewV4().String(), store.RequestInput{Title: title})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func TestAssignmentPromptReviewFlowProtocolInstructionsAndMixedQueue(t *testing.T) {
	legCoord := assignmentPrompt(&store.ACPAssignment{
		RequestID: "981db2a6-dba2-46a9-9295-2d026907590e", Participant: domain.Coordinator, ProtocolVersion: domain.RequestProtocolLegacy,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	rfCoord := assignmentPrompt(&store.ACPAssignment{
		RequestID: "981db2a6-dba2-46a9-9295-2d026907590e", Participant: domain.Coordinator, ProtocolVersion: domain.RequestProtocolReviewFlow,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	legDev := assignmentPrompt(&store.ACPAssignment{
		RequestID: "981db2a6-dba2-46a9-9295-2d026907590e", Participant: "11111111-1111-4111-8111-111111111111", ProtocolVersion: domain.RequestProtocolLegacy,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")
	rfDev := assignmentPrompt(&store.ACPAssignment{
		RequestID: "981db2a6-dba2-46a9-9295-2d026907590e", Participant: "11111111-1111-4111-8111-111111111111", ProtocolVersion: domain.RequestProtocolReviewFlow,
	}, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant")

	if strings.Contains(legCoord, "--review-action") || strings.Contains(legDev, "--review-action") {
		t.Fatal("legacy prompts must not advertise --review-action")
	}
	assertPromptContainsAll(t, "legacy coordinator", legCoord, "move the submitted card to done", "Once all cards are done")
	assertPromptContainsAll(t, "legacy developer", legDev, "returned to development")
	assertPromptContainsAll(t, "review_flow coordinator", rfCoord,
		"--review-action accept", "--review-action rework", "reverify_required",
		"move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action accept --reason TEXT",
		"move --card CARD_ID --state CURRENT_STAGE --expected-version VERSION --review-action rework --reason TEXT",
		"when requesting rework on a card whose prerequisites are not yet accepted",
		"put the findings in the rework move's --reason and defer sending an addressed message to that dependency-blocked card until its prerequisites are accepted again",
		"If woken solely by a waiting acknowledgment from a dependency-blocked card while a prerequisite card can still run",
		"do not reply back to the blocked card and do not end the turn without a handoff",
		"direct your handoff message to the runnable prerequisite card",
		"send findings via message only to cards whose prerequisites are accepted",
		"Do not confuse intermediate review acceptance with approve-card", "Do not manually move cards to done", "atomically", "--summary",
	)
	if strings.Contains(rfCoord, "move --state ") {
		t.Fatalf("review_flow coordinator prompt contains move command omitting --card:\n%s", rfCoord)
	}
	assertPromptContainsAll(t, "review_flow developer", rfDev,
		"--review-action resubmit", "review_status", "rework_requested",
		"dependencies_ready", "unsatisfied_dependencies",
		"if dependencies_ready is false",
		"do not edit files, commit code, start development, or resubmit",
		"message --recipient coordinator --text TEXT",
		"acknowledging the findings/waiting state so the handoff is recorded",
		"acknowledging the findings and waiting state before ending the turn",
		"without editing files, committing code, or resubmitting",
		"do not confuse approve-card with review acceptance",
		"Do not attempt to move a card from a review stage back to development or to done", "atomically",
	)

	s, projID, reqLeg, reqRF := setupMixedProtocolPromptStore(t)
	var legCard, rfCard domain.RequestCard
	claimPromptTurnAndMutate(t, s, projID, reqLeg, domain.Coordinator, domain.RequestProtocolLegacy, "move the submitted card to done", "--review-action", func(a *store.ACPAssignment) {
		legCard = mustStartAndAddPromptCard(t, s, a, "L1")
	})
	claimPromptTurnAndMutate(t, s, projID, reqRF, domain.Coordinator, domain.RequestProtocolReviewFlow, "--review-action accept", "move the submitted card to done", func(a *store.ACPAssignment) {
		rfCard = mustStartAndAddPromptCard(t, s, a, "RF1")
	})
	claimPromptTurnAndMutate(t, s, projID, reqLeg, legCard.ID, domain.RequestProtocolLegacy, "returned to development", "--review-action", func(a *store.ACPAssignment) {
		if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqLeg, Actor: legCard.ID, Action: "message", Claim: a.Claim}, uuid.NewV4().String(), store.RequestInput{Recipient: domain.RequestOwner, Text: "done"}); err != nil {
			t.Fatal(err)
		}
	})
	claimPromptTurnAndMutate(t, s, projID, reqRF, rfCard.ID, domain.RequestProtocolReviewFlow, "--review-action resubmit", "returned to development", func(a *store.ACPAssignment) {
		if _, err := s.MutateRequest(t.Context(), store.RequestTarget{RequestID: reqRF, Actor: rfCard.ID, Action: "message", Claim: a.Claim}, uuid.NewV4().String(), store.RequestInput{Recipient: domain.RequestOwner, Text: "done"}); err != nil {
			t.Fatal(err)
		}
	})
	if w, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{MaxConcurrent: 1}); err != nil || w != nil {
		t.Fatalf("unknown-protocol request must never be claimed, got %+v err=%v", w, err)
	}
}

func TestCoordinatorPromptsIncludeTechOpsAndSafeCapabilitiesWithoutSecrets(t *testing.T) {
	coordAssign := &store.ACPAssignment{
		RequestID:       "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant:     domain.Coordinator,
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	}
	devAssign := &store.ACPAssignment{
		RequestID:       "981db2a6-dba2-46a9-9295-2d026907590e",
		Participant:     "11111111-1111-4111-8111-111111111111",
		ProtocolVersion: domain.RequestProtocolReviewFlow,
	}
	proj := &acp.Project{
		Review: &acp.ReviewConfig{Binary: "/secret/path/to/revmux", Home: "/secret/revmux-home"},
		DeliveryChecks: &acp.DeliveryChecksConfig{
			Default: "unit",
			Checks: map[string]acp.DeliveryCheck{
				"unit":     {Command: []string{"/secret/bin/go-test", "--secret-token=xyz"}},
				"chromium": {Command: []string{"/secret/bin/playwright"}},
			},
		},
	}

	cliPrompt := appendCoordinatorProjectTechOpsCapabilities(
		assignmentPromptWithPlanningSkill(coordAssign, "/bin/artelctl", "http://127.0.0.1:7331", "/tmp/grant", nil),
		coordAssign, proj, false,
	)
	assertPromptContainsAll(t, "coordinator CLI tech-ops", cliPrompt,
		"tech-ops list",
		"tech-ops run --card CARD_ID --expected-version VERSION --revision SHA --kind candidate_check [--profile NAME]",
		"tech-ops retry --op OP_ID",
		"Never route routine technical verification",
		"shares the request review round budget",
		"default=unit; all=chromium, unit; select via --profile NAME",
		"candidate_review available",
	)
	for _, forbidden := range []string{"/secret/bin/go-test", "--secret-token=xyz", "/secret/path/to/revmux", "/secret/revmux-home"} {
		if strings.Contains(cliPrompt, forbidden) {
			t.Fatalf("CLI prompt leaked private verifier detail %q:\n%s", forbidden, cliPrompt)
		}
	}

	mcpPrompt := appendCoordinatorProjectTechOpsCapabilities(
		assignmentMCPPromptWithPlanningSkill(coordAssign, nil),
		coordAssign, proj, true,
	)
	assertPromptContainsAll(t, "coordinator MCP tech-ops", mcpPrompt,
		"artel_tech_ops",
		"artel_run_tech_op",
		"artel_retry_tech_op",
		"Never route routine technical verification",
		"shares the request review round budget",
		"default=unit; all=chromium, unit; select via profile=NAME",
	)
	for _, forbidden := range []string{"/secret/bin/go-test", "--secret-token=xyz", "/secret/path/to/revmux"} {
		if strings.Contains(mcpPrompt, forbidden) {
			t.Fatalf("MCP prompt leaked private verifier detail %q:\n%s", forbidden, mcpPrompt)
		}
	}

	devPrompt := appendCoordinatorProjectTechOpsCapabilities(assignmentMCPPrompt(devAssign), devAssign, proj, true)
	if strings.Contains(devPrompt, "Configured project technical operations") {
		t.Fatalf("developer prompt unexpectedly received coordinator tech-ops capabilities:\n%s", devPrompt)
	}
}

func TestACPWorkersTurnProductionPromptsIncludeTechOpsAndSafeCapabilities(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sandbox  bool
		wantText []string
	}{
		{
			name:    "cli",
			sandbox: false,
			wantText: []string{
				"tech-ops list",
				"tech-ops run --card CARD_ID --expected-version VERSION --revision SHA --kind candidate_check [--profile NAME]",
				"default=unit; all=chromium, unit; select via --profile NAME",
				"candidate_review available",
			},
		},
		{
			name:    "mcp",
			sandbox: true,
			wantText: []string{
				"artel_tech_ops",
				"artel_run_tech_op",
				"default=unit; all=chromium, unit; select via profile=NAME",
				"candidate_review available",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupSandboxReadinessFixture(t)
			reqRes, err := fx.store.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
				ProjectID: fx.projectID, Goal: "Capture production coordinator prompt", ProtocolVersion: domain.RequestProtocolReviewFlow,
			})
			if err != nil {
				t.Fatal(err)
			}
			var req domain.Request
			if err := json.Unmarshal(reqRes.Body, &req); err != nil {
				t.Fatal(err)
			}
			claim, err := fx.store.ClaimACP(t.Context(), fx.projectID)
			if err != nil || claim == nil {
				t.Fatalf("claim failed: %+v err=%v", claim, err)
			}
			prof := acp.Profile{Command: []string{fx.agyBin, "acp"}, Home: fx.agentHome, Model: "gemini-4-neon"}
			if tc.sandbox {
				prof = acp.Profile{Command: acp.SandboxedAgyCommand(fx.agyBin), Home: fx.agentHome, Model: "gemini-4-neon", Options: acp.AgyAutoOptions()}
			}
			cfg := acp.Config{
				Artelctl: fx.artelctlBin,
				Projects: map[string]acp.Project{
					fx.projectID: {
						Coordinator: prof,
						Developer:   prof,
						Review:      &acp.ReviewConfig{Binary: "/secret/revmux-bin", Home: "/secret/revmux-home"},
						DeliveryChecks: &acp.DeliveryChecksConfig{
							Default: "unit",
							Checks: map[string]acp.DeliveryCheck{
								"unit":     {Command: []string{"/secret/go-test", "--secret-token=xyz"}},
								"chromium": {Command: []string{"/secret/playwright"}},
							},
						},
					},
				},
			}
			ws := NewRequestWorkspaces(fx.store, fx.paths.DataDir)
			workers := &ACPWorkers{
				Config:     cfg,
				Database:   fx.store,
				Paths:      fx.paths,
				OwnerToken: fx.ownerToken,
				Endpoint:   "https://127.0.0.1:7331",
				Workspaces: ws,
			}
			if err := prepareGrantDirectory(workers.grantDirectory(fx.instance)); err != nil {
				t.Fatal(err)
			}
			inspectRepo, _ := currentRepoInspector()
			repoInfo, err := inspectRepo(t.Context(), claim.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			snap := &ACPRuntimeSnapshot{Resolved: acp.ResolvedConfig{Config: cfg}}

			origRunACP := runACP
			t.Cleanup(func() { runACP = origRunACP })
			var captured acp.Turn
			runACP = func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
				captured = turn
				endTurn := "end_turn"
				return acp.TurnObservation{StopReason: &endTurn}, nil
			}
			_, _, _, _, turnErr := workers.turn(t.Context(), fx.instance, snap, claim, prof, repoInfo.CommonDir, nil, ws)
			if turnErr != nil {
				t.Fatalf("workers.turn failed: %v", turnErr)
			}
			promptText := captured.Prompt
			if tc.sandbox {
				promptText = captured.MCPPrompt
			}
			assertPromptContainsAll(t, "production "+tc.name, promptText, tc.wantText...)
			for _, forbidden := range []string{"/secret/revmux-bin", "/secret/revmux-home", "/secret/go-test", "--secret-token=xyz", "/secret/playwright"} {
				if strings.Contains(promptText, forbidden) {
					t.Fatalf("production %s prompt leaked private detail %q:\n%s", tc.name, forbidden, promptText)
				}
			}
		})
	}
}
