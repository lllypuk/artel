package main

import (
	"bytes"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func strPtr(s string) *string { return &s }

func TestStatusStopReasonDiagnosticsClassification(t *testing.T) {
	reqTechOp := uuid.NewV4().String()
	reqReview := uuid.NewV4().String()
	reqChecks := uuid.NewV4().String()
	reqOwnerQ := uuid.NewV4().String()
	reqACPDev := uuid.NewV4().String()
	reqAmbig := uuid.NewV4().String()
	cardTech := uuid.NewV4().String()
	cardDev := uuid.NewV4().String()

	report := store.KanbanTasksReport{
		Tasks: []store.KanbanTaskItem{
			{
				// Tech-op unavailable recorded with BlockSource=acp on coordinator:
				// must point to tech-ops list, NEVER artel retry --agent!
				ID: "card:" + cardTech, Kind: "card", ProjectName: "demo",
				RequestID: reqTechOp, RequestShortID: 30, RequestGoal: "Check timeout",
				CardID: &cardTech, CardShortID: 31, Title: "Card A", BoardStage: "testing",
				RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "assignment_blocked",
				},
				ActiveTechOp: &domain.KanbanTechOpSummary{
					ID: uuid.NewV4().String(), Kind: domain.TechOpKindCandidateCheck,
					Status: domain.TechOpStatusUnavailable, ErrorCode: "check_timed_out",
				},
			},
			{
				ID: "req:" + reqReview, Kind: "request", ProjectName: "demo",
				RequestID: reqReview, RequestShortID: 32, RequestGoal: "Revmux failed",
				BoardStage: "review", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceReview, BlockerKind: "review_degraded",
				},
			},
			{
				ID: "req:" + reqChecks, Kind: "request", ProjectName: "demo",
				RequestID: reqChecks, RequestShortID: 33, RequestGoal: "Acceptance failed",
				BoardStage: "testing", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceAcceptanceCheck, BlockerKind: "acceptance_check_failed",
				},
			},
			{
				ID: "req:" + reqOwnerQ, Kind: "request", ProjectName: "demo",
				RequestID: reqOwnerQ, RequestShortID: 34, RequestGoal: "Need decision",
				BoardStage: "waiting", OpenQuestions: 1,
			},
			{
				// Unambiguous developer ACP block on card #36 -> artel retry #36 --agent <профиль>
				ID: "card:" + cardDev, Kind: "card", ProjectName: "demo",
				RequestID: reqACPDev, RequestShortID: 35, RequestGoal: "Adapter timeout",
				CardID: &cardDev, CardShortID: 36, Title: "Card Dev", BoardStage: "development",
				RequestBlocked: true,
				Blocked: &store.KanbanBlocker{
					Participant: cardDev, Role: "developer", CardID: &cardDev, CardShortID: 36,
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "turn_timeout",
					FailureKind: strPtr("timeout"), Outcome: strPtr("timed_out"), TurnPhase: strPtr("running"),
				},
				RequestBlocker: &store.KanbanBlocker{
					Participant: cardDev, Role: "developer", CardID: &cardDev, CardShortID: 36,
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "turn_timeout",
					FailureKind: strPtr("timeout"), Outcome: strPtr("timed_out"), TurnPhase: strPtr("running"),
				},
			},
			{
				// Ambiguous assignment_blocked without turn failure -> read-only show, NEVER retry --agent
				ID: "req:" + reqAmbig, Kind: "request", ProjectName: "demo",
				RequestID: reqAmbig, RequestShortID: 37, RequestGoal: "Ambiguous block",
				BoardStage: "waiting", RequestBlocked: true,
				RequestBlocker: &store.KanbanBlocker{
					Participant: domain.Coordinator, Role: "coordinator",
					BlockSource: domain.RequestBlockSourceACP, BlockerKind: "assignment_blocked",
				},
			},
		},
	}

	var out bytes.Buffer
	if code := printStatusText(&out, report, "все проекты", store.ClosedFilterRecent); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	text := out.String()
	for _, want := range []string{
		"проверка кандидата (unavailable, check_timed_out)",
		"artelctl requests tech-ops list --request " + reqTechOp,
		"финальное ревью (review_degraded)",
		"artelctl requests reviews --request " + reqReview,
		"приёмочные проверки (acceptance_check_failed)",
		"artelctl requests checks --request " + reqChecks,
		"открытый вопрос (1)",
		"artelctl requests decisions --request " + reqOwnerQ,
		"artel retry 36 --agent <профиль>",
		"artelctl requests show --request " + reqAmbig,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("status output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "artel retry #") {
		t.Fatalf("status retry suggestion must not include shell comment prefix #: %s", text)
	}
	// Ensure tech-op and ambiguous blocks NEVER suggest artel retry --agent.
	for _, line := range strings.Split(text, "\n") {
		if (strings.Contains(line, reqTechOp) || strings.Contains(line, reqAmbig)) && strings.Contains(line, "artel retry") {
			t.Fatalf("non-ACP or ambiguous block must not suggest artel retry: %s", line)
		}
	}
}
