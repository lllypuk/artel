package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/lllypuk/artel/internal/domain"
)

func assertFinishTxRejectedAndRolledBack(
	t *testing.T,
	s *Store,
	opID string,
	kind domain.BackgroundOperationKind,
	fromState, toState domain.BackgroundOperationState,
	wantMismatch bool,
) {
	t.Helper()
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = finishBackgroundOperationTx(t.Context(), tx, opID, kind, fromState, toState, "test_reason", "2026-12-20T01:00:00Z")
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err == nil {
		t.Fatalf("expected error for finish %s (%s %s->%s), got nil", opID, kind, fromState, toState)
	}
	if wantMismatch && !errors.Is(err, errBackgroundOperationStateMismatch) {
		t.Fatalf("expected errBackgroundOperationStateMismatch, got %v", err)
	}
	if !wantMismatch && errors.Is(err, errBackgroundOperationStateMismatch) {
		t.Fatalf("unexpected errBackgroundOperationStateMismatch masking error: %v", err)
	}
}

func assertOpStateUnchanged(t *testing.T, s *Store, opID, wantState string) {
	t.Helper()
	var state string
	if err := s.db.QueryRowContext(t.Context(), "SELECT state FROM background_operations WHERE id=?", opID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != wantState {
		t.Fatalf("background_operations %s state=%q want %q", opID, state, wantState)
	}
}

// TestBackgroundOperationTransitionGuardsAndRollback verifies strict row-count
// checks, kind/state guards, terminal-state validation, and indexed MAX(queue_turn).
func TestBackgroundOperationTransitionGuardsAndRollback(t *testing.T) {
	s := openTest(t)
	root := t.TempDir()
	proj := addStoreProject(t, s, root, domain.ReviewModeCoordinator)

	opID := insertRawBackgroundOp(t, s, "custom_op", proj, root, "queued")

	// Non-terminal target state and wrong kind/fromState are rejected without mutating rows.
	assertFinishTxRejectedAndRolledBack(t, s, opID, domain.BackgroundOperationKind("custom_op"),
		domain.BackgroundOperationQueued, domain.BackgroundOperationRunning, false)
	assertFinishTxRejectedAndRolledBack(t, s, opID, domain.BackgroundOperationKind("other_kind"),
		domain.BackgroundOperationQueued, domain.BackgroundOperationFailed, true)
	assertFinishTxRejectedAndRolledBack(t, s, opID, domain.BackgroundOperationKind("custom_op"),
		domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, true)
	assertOpStateUnchanged(t, s, opID, "queued")

	// MAX(queue_turn) uses covering index background_operations_project_turn.
	var id, parent, notused int
	var detail string
	if err := s.db.QueryRowContext(t.Context(),
		"EXPLAIN QUERY PLAN SELECT max(queue_turn) FROM background_operations WHERE project_id=?", proj).
		Scan(&id, &parent, &notused, &detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "background_operations_project_turn") {
		t.Fatalf("expected MAX(queue_turn) to use background_operations_project_turn index, got %q", detail)
	}
}
