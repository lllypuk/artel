package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestSwitchExecutorNeverClearsRevmuxOrAcceptanceCheckBlock(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj := mustCreateProject(t, s, "switch-gate-proj")
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: proj.ID, Goal: "external gate block preservation",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), RequestInput{Title: "card-1"}); err != nil {
		t.Fatal(err)
	}

	verA := strings.Repeat("a", 64)
	verB := strings.Repeat("b", 64)
	resolve := func(name, ver string) func() (SwitchExecutorResolvedProfile, error) {
		return func() (SwitchExecutorResolvedProfile, error) {
			return SwitchExecutorResolvedProfile{Name: name, Version: ver}, nil
		}
	}

	for _, src := range []string{domain.RequestBlockSourceReview, domain.RequestBlockSourceAcceptanceCheck} {
		// Place coordinator into phase='blocked' with a real work_blocked event from src.
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE acp_assignments SET phase='blocked', claim='' WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		ev := domain.RequestEvent{
			EventID:     uuid.NewV4().String(),
			Kind:        domain.RequestEventWorkBlocked,
			RequestID:   req.ID,
			ProjectID:   proj.ID,
			OccurredAt:  "2026-12-28T15:00:00Z",
			BlockSource: src,
			Participant: domain.Coordinator,
		}
		if src == domain.RequestBlockSourceReview {
			ev.ReviewID = uuid.NewV4().String()
			ev.ReviewState = string(domain.RequestReviewFailed)
		} else {
			ev.CheckRunID = uuid.NewV4().String()
			ev.CheckState = string(domain.AcceptanceCheckFailed)
		}
		if err := insertRequestEventTx(ctx, tx, ev); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// Switching coordinator MUST fail closed with 409 Conflict and keep phase='blocked'.
		_, err = s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
			Role: domain.ExecutorRoleCoordinator, Profile: "coord-alt", Version: verA,
		}, resolve("coord-alt", verA))
		var dErr *domain.Error
		if !errors.As(err, &dErr) || dErr.Code != "conflict" {
			t.Fatalf("src=%s coordinator switch: expected conflict, got %v", src, err)
		}

		// Switching developer MUST NOT unblock coordinator or resume the request!
		if _, err := s.SwitchRequestExecutor(ctx, RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
			Role: domain.ExecutorRoleDeveloper, Profile: "dev-alt", Version: verB,
		}, resolve("dev-alt", verB)); err != nil {
			t.Fatalf("src=%s developer switch: %v", src, err)
		}
		var phase string
		if err := s.db.QueryRowContext(ctx, `SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?`, req.ID, domain.Coordinator).Scan(&phase); err != nil || phase != "blocked" {
			t.Fatalf("src=%s coordinator phase=%q err=%v want blocked", src, phase, err)
		}
		if w, err := s.ClaimProjectWork(ctx, proj.ID, ProjectWorkClaimOptions{}); err != nil || w != nil {
			t.Fatalf("src=%s request resumed despite external gate block: work=%+v err=%v", src, w, err)
		}
	}
}
