package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func assertFinishTxRejectedAndRolledBack(
	t *testing.T,
	s *Store,
	opID string,
	kind domain.BackgroundOperationKind,
	fromState, toState domain.BackgroundOperationState,
	producedVersion *int64,
	wantMismatch bool,
) {
	t.Helper()
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = finishBackgroundOperationTx(t.Context(), tx, opID, kind, fromState, toState, "test_reason", "2026-12-20T01:00:00Z", producedVersion)
	if rollbackErr := tx.Rollback(); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err == nil {
		t.Fatalf("expected error for finish %s (%s %s->%s), got nil", opID, kind, fromState, toState)
	}
	if wantMismatch && !errors.Is(err, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected ErrBackgroundOperationStateMismatch, got %v", err)
	}
	if !wantMismatch && errors.Is(err, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("unexpected ErrBackgroundOperationStateMismatch masking error: %v", err)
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
// checks, kind/state guards, terminal-state validation, unmasked SQL errors,
// rollback on lost active attempt binding, and indexed MAX(queue_turn).
func TestBackgroundOperationTransitionGuardsAndRollback(t *testing.T) {
	s := openTest(t)
	root := t.TempDir()
	proj := addStoreProject(t, s, root, domain.ReviewModeCoordinator)
	sha := strings.Repeat("c", 40)

	// Seed an earlier valid setup attempt (lower rowid) so RecoverBackgroundOperations
	// updates it first and must roll that update back when a later attempt fails.
	gSibling := mustCreateManagedBrief(t, s, proj, "Sibling setup rolled back on recovery mismatch")
	_, attSibling := mustEnqueueEpicResearch(t, s, gSibling.ID, "", sampleResearchInput(proj, root, sha, 0))
	mustClaimResearchWork(t, s, proj, ProjectWorkClaimOptions{MaxConcurrent: 4, IncludeResearch: true}, gSibling.ID)

	// 1. Non-terminal target state and wrong kind/fromState are rejected without mutating rows.
	g1 := mustCreateManagedBrief(t, s, proj, "Stale finish and rollback")
	_, att1 := mustEnqueueEpicResearch(t, s, g1.ID, "", sampleResearchInput(proj, root, sha, 0))
	assertFinishTxRejectedAndRolledBack(t, s, att1.AttemptID, domain.BackgroundOperationEpicResearch,
		domain.BackgroundOperationQueued, domain.BackgroundOperationRunning, nil, false)
	assertFinishTxRejectedAndRolledBack(t, s, att1.AttemptID, domain.BackgroundOperationKind("other_kind"),
		domain.BackgroundOperationQueued, domain.BackgroundOperationFailed, nil, true)
	assertFinishTxRejectedAndRolledBack(t, s, att1.AttemptID, domain.BackgroundOperationEpicResearch,
		domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, nil, true)
	assertOpStateUnchanged(t, s, att1.AttemptID, "queued")

	// 2. Real SQL constraint errors (produced_version=0 violates CHECK >= 1) are not masked as mismatch.
	zeroVer := int64(0)
	assertFinishTxRejectedAndRolledBack(t, s, att1.AttemptID, domain.BackgroundOperationEpicResearch,
		domain.BackgroundOperationQueued, domain.BackgroundOperationSucceeded, &zeroVer, false)
	assertOpStateUnchanged(t, s, att1.AttemptID, "queued")

	// 3. Lost active epic_research_attempts binding fails finish and rolls back the entire transaction
	// (including the earlier attSibling update in RecoverBackgroundOperations).
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET state='running' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
		att1.AttemptID, att1.AttemptID); err != nil {
		t.Fatal(err)
	}
	assertFinishTxRejectedAndRolledBack(t, s, att1.AttemptID, domain.BackgroundOperationEpicResearch,
		domain.BackgroundOperationRunning, domain.BackgroundOperationFailed, nil, true)
	assertOpStateUnchanged(t, s, att1.AttemptID, "running")

	if err := s.RecoverBackgroundOperations(t.Context()); !errors.Is(err, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected RecoverBackgroundOperations mismatch, got %v", err)
	}
	assertOpStateUnchanged(t, s, att1.AttemptID, "running")
	assertOpStateUnchanged(t, s, attSibling.AttemptID, "setup")

	// 4. claimEpicResearchCandidateTx fails with mismatch on non-empty claim or inactive attempt binding.
	g2 := mustCreateManagedBrief(t, s, proj, "Corrupt queued claim")
	_, att2 := mustEnqueueEpicResearch(t, s, g2.ID, "", sampleResearchInput(proj, root, sha, 0))
	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET claim='stale-claim' WHERE id=?", att2.AttemptID); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, claimErr := claimEpicResearchCandidateTx(t.Context(), tx, att2.AttemptID, time.Now().UTC())
	_ = tx.Rollback()
	if !errors.Is(claimErr, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected mismatch on non-empty claim, got %v", claimErr)
	}
	assertOpStateUnchanged(t, s, att2.AttemptID, "queued")

	if _, err := s.db.ExecContext(t.Context(), "UPDATE background_operations SET claim='' WHERE id=?; UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;",
		att2.AttemptID, att2.AttemptID); err != nil {
		t.Fatal(err)
	}
	_, claimErr = s.ClaimProjectWork(t.Context(), proj, ProjectWorkClaimOptions{MaxConcurrent: 4, IncludeResearch: true})
	if !errors.Is(claimErr, ErrBackgroundOperationStateMismatch) {
		t.Fatalf("expected mismatch on inactive queued binding, got %v", claimErr)
	}
	assertOpStateUnchanged(t, s, att2.AttemptID, "queued")

	// 5. MAX(queue_turn) uses covering index background_operations_project_turn.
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
