package app

import (
	"context"
	"errors"
	"testing"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/store"
)

func TestReleasedACPClaimAtTurnDeadline(t *testing.T) {
	released := store.ErrACPNoLongerReady
	// Setup already released the claim. Its deadline elapsed during cleanup.
	reason, err := acpTurnFailure(released, released, context.DeadlineExceeded)
	if reason != "" || !errors.Is(err, released) {
		t.Fatalf("released claim would be finished again: %q, %v", reason, err)
	}
	_, err = acpTurnFailure(acp.ErrCleanupPending, released, context.DeadlineExceeded)
	if !errors.Is(err, acp.ErrCleanupPending) {
		t.Fatal("lost cleanup fence", err)
	}
}
