package app

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func TestACPActivityWriterCoalescesAndCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		writes := make(chan observedACPActivity, 4)
		observe := bufferACPActivity(ctx, func(ctx context.Context, sample observedACPActivity) {
			writes <- sample
			<-ctx.Done()
		})
		first := domain.ACPActivity{Kind: "read", Status: "pending"}
		observe(first)
		synctest.Wait()
		if len(writes) != 1 {
			t.Fatalf("first activity: %d writes", len(writes))
		}
		if got := <-writes; got.activity != first {
			t.Fatalf("first activity: %+v", got)
		}
		for range 2000 {
			observe(domain.ACPActivity{Kind: "execute", Status: "in_progress"})
		}
		last := domain.ACPActivity{Kind: "execute", Status: "completed"}
		observedAt := time.Now()
		observe(last)
		synctest.Wait()
		if len(writes) != 0 {
			t.Fatalf("burst bypassed the write limit: %d writes", len(writes))
		}
		time.Sleep(acpActivityWriteLimit + acpActivityInterval)
		synctest.Wait()
		if len(writes) != 1 {
			t.Fatalf("burst activity: %d writes", len(writes))
		}
		if got := <-writes; got.activity != last || !got.at.Equal(observedAt) {
			t.Fatalf("burst did not retain the last observation: %+v", got)
		}
		observe(domain.ACPActivity{Kind: "read", Status: "failed"})
		cancel()
		synctest.Wait()
		if len(writes) != 0 {
			t.Fatalf("cancel flushed pending activity: %d writes", len(writes))
		}
	})
}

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
