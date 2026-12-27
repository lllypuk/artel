package app_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	_ "modernc.org/sqlite"
)

func enableReviewFlowInSQLite(t *testing.T, dbPath, reqID string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(),
		"UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?",
		domain.RequestProtocolReviewFlow, reqID); err != nil {
		t.Fatal(err)
	}
}

func commitWorktreeFile(t *testing.T, wtDir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wtDir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runActivityAppGit(t, wtDir, "add", name)
	runActivityAppGit(t, wtDir, "commit", "-q", "-m", msg)
	return runActivityAppGit(t, wtDir, "rev-parse", "HEAD")
}

func mustWorkspaceMove(t *testing.T, ws *app.RequestWorkspaces, reqID, actor, cardID string, in store.RequestInput) domain.RequestCard {
	t.Helper()
	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: actor, CardID: cardID, Action: "move",
	}, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("workspace move %s (%s/%s) failed: %v", cardID, in.State, in.ReviewAction, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func mustWorkspaceFailMove(t *testing.T, ws *app.RequestWorkspaces, reqID, actor, cardID string, in store.RequestInput, wantCode string) {
	t.Helper()
	_, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: actor, CardID: cardID, Action: "move",
	}, uuid.NewV4().String(), in)
	var dErr *domain.Error
	if err == nil || !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("expected %s error on %s (%s/%s), got %v", wantCode, cardID, in.State, in.ReviewAction, err)
	}
}

// Observable failure: planMoveAction and RequestWorkspaces.verifyMoveRevision
// could fail to enforce RequireTip=true on first submit/resubmit (including in
// testing stage), fail to allow RequireTip=false ancestry verification on
// accept/re-accept after a dependency fix advances the branch tip, allow
// coordinator SHA substitution, or duplicate transitions on replay.
func TestWorkspaceReviewFlowGitTipAndAncestryValidation(t *testing.T) {
	s, ws, _, _, reqID, wtDir := setupActivityAppEnv(t)
	enableReviewFlowInSQLite(t, filepath.Join(s.DataDir(), "artel.sqlite"), reqID)

	addCard := func(title string, deps ...string) domain.RequestCard {
		res, err := ws.MutateRequest(t.Context(), store.RequestTarget{
			RequestID: reqID, Actor: domain.Coordinator, Action: "add-card",
		}, uuid.NewV4().String(), store.RequestInput{Title: title, DependsOn: deps})
		if err != nil {
			t.Fatal(err)
		}
		var c domain.RequestCard
		if err := json.Unmarshal(res.Body, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}

	cardA := addCard("Card A")
	cardB := addCard("Card B", cardA.ID)

	// Commit A1 then an extra commit A1Tip so A1 is an ancestor, not tip.
	cardA = mustWorkspaceMove(t, ws, reqID, cardA.ID, cardA.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	shaA1 := commitWorktreeFile(t, wtDir, "a1.txt", "a1\n", "card A commit 1")
	shaA1Tip := commitWorktreeFile(t, wtDir, "a1-tip.txt", "a1-tip\n", "card A tip")

	// First submit enforces RequireTip=true: non-tip shaA1 fails, exact tip shaA1Tip succeeds.
	mustWorkspaceFailMove(t, ws, reqID, cardA.ID, cardA.ID, store.RequestInput{
		State: "review", ExpectedVersion: 2, Revision: shaA1,
	}, "conflict")
	cardA = mustWorkspaceMove(t, ws, reqID, cardA.ID, cardA.ID, store.RequestInput{
		State: "review", ExpectedVersion: 2, Revision: shaA1Tip,
	})

	// Coordinator cannot substitute SHA on accept.
	mustWorkspaceFailMove(t, ws, reqID, domain.Coordinator, cardA.ID, store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "swap sha", Revision: shaA1,
	}, "conflict")
	cardA = mustWorkspaceMove(t, ws, reqID, domain.Coordinator, cardA.ID, store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accept A1",
	})

	// B starts, commits shaB1, submits, and is accepted.
	cardB = mustWorkspaceMove(t, ws, reqID, cardB.ID, cardB.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	shaB1 := commitWorktreeFile(t, wtDir, "b1.txt", "b1\n", "card B commit 1")
	cardB = mustWorkspaceMove(t, ws, reqID, cardB.ID, cardB.ID, store.RequestInput{
		State: "review", ExpectedVersion: 2, Revision: shaB1,
	})
	cardB = mustWorkspaceMove(t, ws, reqID, domain.Coordinator, cardB.ID, store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accept B1",
	})

	// Advance A to testing, then rework A -> no new SHA needed, B invalidated with shaB1 preserved.
	cardA = mustWorkspaceMove(t, ws, reqID, domain.Coordinator, cardA.ID, store.RequestInput{
		State: "testing", ExpectedVersion: 4, Reason: "testing stage",
	})
	cardA = mustWorkspaceMove(t, ws, reqID, domain.Coordinator, cardA.ID, store.RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 5, Reason: "fix A in testing",
	})

	// A commits fix shaA2 on top of shaB1: branch is now base -> shaA1 -> shaA1Tip -> shaB1 -> shaA2.
	shaA2 := commitWorktreeFile(t, wtDir, "a2.txt", "a2\n", "card A rework commit")
	// Resubmit in testing enforces RequireTip=true: old non-tip shaA1Tip fails, tip shaA2 succeeds.
	mustWorkspaceFailMove(t, ws, reqID, cardA.ID, cardA.ID, store.RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 6, Revision: shaA1Tip,
	}, "conflict")
	cardA = mustWorkspaceMove(t, ws, reqID, cardA.ID, cardA.ID, store.RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 6, Revision: shaA2,
	})
	cardA = mustWorkspaceMove(t, ws, reqID, domain.Coordinator, cardA.ID, store.RequestInput{
		State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 7, Reason: "accept A2",
	})

	// Re-accept B on preserved shaB1 even though tip is now shaA2 (RequireTip=false, ancestry check passes!).
	rawB, err := s.ReadRequest(t.Context(), store.RequestTarget{
		RequestID: reqID, Actor: domain.RequestOwner, CardID: cardB.ID, Action: "card",
	}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	cardB = rawB.(domain.RequestCard)
	if cardB.ReviewStatus != domain.CardReviewStatusReverifyRequired || cardB.Revision != shaB1 {
		t.Fatalf("expected invalidated B with preserved shaB1, got %+v", cardB)
	}
	reacceptKey := uuid.NewV4().String()
	reacceptTarget := store.RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardB.ID, Action: "move"}
	reacceptIn := store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "re-verified B1 against A2",
	}
	firstRes, err := ws.MutateRequest(t.Context(), reacceptTarget, reacceptKey, reacceptIn)
	if err != nil {
		t.Fatalf("re-accept B on preserved non-tip ancestor shaB1 failed: %v", err)
	}
	replayRes, err := ws.MutateRequest(t.Context(), reacceptTarget, reacceptKey, reacceptIn)
	if err != nil || string(replayRes.Body) != string(firstRes.Body) {
		t.Fatalf("workspace re-accept idempotency replay mismatch: err=%v", err)
	}
	var reacceptedB domain.RequestCard
	if err := json.Unmarshal(firstRes.Body, &reacceptedB); err != nil {
		t.Fatal(err)
	}
	if !reacceptedB.HasValidAcceptance() || reacceptedB.Revision != shaB1 || reacceptedB.Acceptance.Dependencies[0].Revision != shaA2 {
		t.Fatalf("unexpected re-accepted B: %+v", reacceptedB)
	}

	// If a card's presented SHA is no longer an ancestor of the branch tip (e.g.
	// orphaned by reset), coordinator accept must fail closed.
	cardC := addCard("Card C orphan check")
	cardC = mustWorkspaceMove(t, ws, reqID, cardC.ID, cardC.ID, store.RequestInput{State: "development", ExpectedVersion: 1})
	shaCOrphan := commitWorktreeFile(t, wtDir, "c-orphan.txt", "c\n", "card C commit to orphan")
	cardC = mustWorkspaceMove(t, ws, reqID, cardC.ID, cardC.ID, store.RequestInput{
		State: "review", ExpectedVersion: 2, Revision: shaCOrphan,
	})
	// Reset branch back to shaA2 so shaCOrphan is no longer reachable from tip.
	runActivityAppGit(t, wtDir, "reset", "--hard", shaA2)
	mustWorkspaceFailMove(t, ws, reqID, domain.Coordinator, cardC.ID, store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accept orphaned commit",
	}, "conflict")
}
