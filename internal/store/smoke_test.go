package store

import (
	"errors"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestProjectSmokeReservationReplayConcurrencyAndRestartRecovery(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "artel.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	proj := mustCreateProject(t, s, "smoke-proj")

	key1 := uuid.NewV4().String()
	res, err := s.ReserveProjectSmokeRun(ctx, key1, proj.ID, "developer")
	if err != nil || res.Replay != nil {
		t.Fatalf("first reserve=(%v,%v), want fresh reservation", res, err)
	}

	// Concurrent second POST for same (project, role) with different key -> 409 conflict.
	_, err = s.ReserveProjectSmokeRun(ctx, uuid.NewV4().String(), proj.ID, "developer")
	var dErr *domain.Error
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict on concurrent active smoke, got %v", err)
	}

	// Duplicate POST with same key while still in_progress -> 409 conflict.
	_, err = s.ReserveProjectSmokeRun(ctx, key1, proj.ID, "developer")
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict on same key while in_progress, got %v", err)
	}

	// Complete run -> replay with same key returns stored response without new slot.
	body := []byte(`{"ok":true,"diagnosis":"ok"}`)
	if err := s.CompleteProjectSmokeRun(ctx, key1, 200, body); err != nil {
		t.Fatalf("complete smoke: %v", err)
	}
	replay, err := s.ReserveProjectSmokeRun(ctx, key1, proj.ID, "developer")
	if err != nil || replay.Replay == nil || replay.Replay.Status != 200 || string(replay.Replay.Body) != string(body) {
		t.Fatalf("expected completed replay, got %+v err=%v", replay, err)
	}

	// Reusing completed key for different role -> 409 payload conflict.
	_, err = s.ReserveProjectSmokeRun(ctx, key1, proj.ID, "coordinator")
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict on reused key with different role, got %v", err)
	}

	// Simulate daemon crash while key2 is in_progress -> RecoverProjectSmokeRuns marks unknown -> replay MUST fail closed (never re-launch!).
	key2 := uuid.NewV4().String()
	if _, err := s.ReserveProjectSmokeRun(ctx, key2, proj.ID, "developer"); err != nil {
		t.Fatalf("reserve key2: %v", err)
	}
	if err := s.RecoverProjectSmokeRuns(ctx); err != nil {
		t.Fatalf("recover smoke runs: %v", err)
	}
	_, err = s.ReserveProjectSmokeRun(ctx, key2, proj.ID, "developer")
	if !errors.As(err, &dErr) || dErr.Code != "conflict" {
		t.Fatalf("expected conflict (unknown outcome) after crash recovery, got %v", err)
	}

	// New key3 after recovery succeeds cleanly because unknown row is no longer in_progress.
	if _, err := s.ReserveProjectSmokeRun(ctx, uuid.NewV4().String(), proj.ID, "developer"); err != nil {
		t.Fatalf("reserve fresh key after recovery: %v", err)
	}
	_ = s.Close()
}
