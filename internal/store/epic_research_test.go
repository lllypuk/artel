package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func sampleResearchInput(projectID, rootPath, baseSHA string, expectedVersion int64) EnqueueEpicResearchInput {
	return EnqueueEpicResearchInput{
		ProjectID:       projectID,
		ExpectedVersion: expectedVersion,
		ProjectRoot:     rootPath,
		RepoCommonDir:   filepath.Join(rootPath, ".git"),
		BaseSHA:         baseSHA,
		Binding:         EpicResearchBinding{Mode: "native", Fingerprint: strings.Repeat("a", 64)},
	}
}

func mustEnqueueEpicResearch(t *testing.T, s *Store, goalID, key string, in EnqueueEpicResearchInput) (Result, domain.EpicResearchAttempt) {
	t.Helper()
	if key == "" {
		key = uuid.NewV4().String()
	}
	res, err := s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goalID, key, in)
	if err != nil {
		t.Fatalf("EnqueueEpicResearch: %v", err)
	}
	var attempt domain.EpicResearchAttempt
	if err := json.Unmarshal(res.Body, &attempt); err != nil {
		t.Fatalf("decode epic research attempt: %v", err)
	}
	return res, attempt
}

func assertNoWorkRequestPollution(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{"work_requests", "request_cards", "request_workspaces", "acp_assignments", "acp_request_queue"} {
		if got := countRows(t, s, table); got != 0 {
			t.Fatalf("enqueueing research created unexpected rows in %s: %d", table, got)
		}
	}
}

func assertPersistedResearchRows(t *testing.T, s *Store, attemptID, workspace, commonDir, baseSHA string) {
	t.Helper()
	var opKind, opWorkspace, opState, repoCommonDir, storedSHA string
	var active int
	if err := s.db.QueryRowContext(t.Context(),
		`SELECT o.kind, o.workspace, o.state, a.repo_common_dir, a.base_sha, a.active
 FROM background_operations o JOIN epic_research_attempts a ON a.operation_id = o.id
 WHERE o.id = ?`, attemptID).Scan(&opKind, &opWorkspace, &opState, &repoCommonDir, &storedSHA, &active); err != nil {
		t.Fatal(err)
	}
	if opKind != string(domain.BackgroundOperationEpicResearch) || opWorkspace != workspace ||
		opState != string(domain.BackgroundOperationQueued) || repoCommonDir != commonDir ||
		storedSHA != baseSHA || active != 1 {
		t.Fatalf("unexpected persisted rows: kind=%q ws=%q state=%q common=%q sha=%q active=%d",
			opKind, opWorkspace, opState, repoCommonDir, storedSHA, active)
	}
}

func assertNoHostPathLeak(t *testing.T, label string, body []byte, rootPath string) {
	t.Helper()
	if strings.Contains(string(body), rootPath) || strings.Contains(string(body), ".git") {
		t.Fatalf("host path leaked in %s: %s", label, body)
	}
}

func assertPaginatedResearchHistory(t *testing.T, s *Store, projectID, goalID, wantAttemptID, wantDecisionID string) {
	t.Helper()
	var versions []domain.EpicGoalVersion
	var decisions []domain.EpicGoalDecision
	after := ""
	for pages := 0; ; pages++ {
		page, err := s.ReadEpicGoalPage(t.Context(), projectID, goalID, after)
		if err != nil {
			t.Fatalf("ReadEpicGoalPage(%q): %v", after, err)
		}
		if page.Research == nil || page.Research.AttemptID != wantAttemptID || page.Research.State != domain.EpicResearchQueued {
			t.Fatalf("page %d missing latest research attempt: %+v", pages, page.Research)
		}
		versions = append(versions, page.Versions...)
		decisions = append(decisions, page.Decisions...)
		if page.NextAfter == "" {
			break
		}
		if pages > 10 {
			t.Fatal("epic history pagination did not terminate")
		}
		after = page.NextAfter
	}
	if len(versions) != 3 || len(decisions) != 1 || decisions[0].ID != wantDecisionID {
		t.Fatalf("paginated history mismatch: versions=%d decisions=%+v", len(versions), decisions)
	}
}

func assertReopenedResearchReplay(t *testing.T, reopened *Store, p domain.Project, goalID, ownerKey, sha2 string, firstRes Result, first domain.EpicResearchAttempt) {
	t.Helper()
	replayInput := sampleResearchInput(p.ID, p.RootPath, sha2, 0)
	replayInput.Binding = EpicResearchBinding{Mode: "native", Fingerprint: strings.Repeat("b", 64)}
	replayRes, err := reopened.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goalID, ownerKey, replayInput)
	if err != nil || replayRes.Status != firstRes.Status || !bytes.Equal(replayRes.Body, firstRes.Body) {
		t.Fatalf("replay after reopen/HEAD change did not return original receipt: status=%d err=%v body=%s", replayRes.Status, err, replayRes.Body)
	}
	if got := countRows(t, reopened, "background_operations"); got != 1 {
		t.Fatalf("replay created duplicate background_operations: %d", got)
	}
	_, err = reopened.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goalID, ownerKey, sampleResearchInput(p.ID, p.RootPath, sha2, 1))
	assertStoreErrCode(t, err, "conflict")

	view, err := reopened.ReadEpicGoal(t.Context(), p.ID, goalID)
	if err != nil || view.Research == nil || *view.Research != first {
		t.Fatalf("ReadEpicGoal missing expected research state: %+v err=%v", view, err)
	}
	viewJSON, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	assertNoHostPathLeak(t, "EpicGoalView", viewJSON, p.RootPath)
}

func assertResearchProposedAndPaginatedHistory(t *testing.T, reopened *Store, p domain.Project, goalID, firstAttemptID, sha2 string) {
	t.Helper()
	if _, err := reopened.db.ExecContext(t.Context(),
		`UPDATE background_operations SET state='succeeded', finished_at=updated_at WHERE id=?;
 UPDATE epic_research_attempts SET produced_version=1, active=0 WHERE operation_id=?;`,
		firstAttemptID, firstAttemptID); err != nil {
		t.Fatal(err)
	}
	proposedView, err := reopened.ReadEpicGoal(t.Context(), p.ID, goalID)
	if err != nil || proposedView.Research == nil || proposedView.Research.State != domain.EpicResearchProposed || proposedView.Research.ProducedVersion != 1 {
		t.Fatalf("succeeded background operation did not map to proposed: %+v err=%v", proposedView.Research, err)
	}
	prop := sampleEpicGoalInput(p.ID)
	prop.Criteria[0].Check = "deny old session"
	prop.Criteria[1].Check = "write audit row"
	for v := range int64(3) {
		mustReviseEpicGoal(t, reopened, domain.RequestOwner, goalID, ReviseEpicGoalVersionInput{
			ProjectID: p.ID, ExpectedVersion: v, Goal: prop.Goal + " " + strings.Repeat("x", 12000),
			Criteria: prop.Criteria, Boundaries: prop.Boundaries, DeliveryScope: prop.DeliveryScope,
		})
	}
	dec := mustDecideEpicGoal(t, reopened, domain.RequestOwner, goalID, "", DecideEpicGoalInput{
		ProjectID: p.ID, ExpectedVersion: 3, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "cover cache",
	})
	_, second := mustEnqueueEpicResearch(t, reopened, goalID, "", sampleResearchInput(p.ID, p.RootPath, sha2, 3))
	if second.ExpectedVersion != 3 || second.DecisionID != dec.ID || second.BaseSHA != sha2 {
		t.Fatalf("second attempt did not bind to changes_requested decision: %+v want dec=%q", second, dec.ID)
	}
	assertPaginatedResearchHistory(t, reopened, p.ID, goalID, second.AttemptID, dec.ID)
}

// TestEnqueueEpicResearchReceiptReplayAndGoalViewPersistence verifies:
//   - Owner command idempotency key and kernel attempt ID stay distinct.
//   - Replaying the same owner key after DB reopen and after HEAD moves returns
//     the original receipt and original pinned BaseSHA without creating a second
//     attempt or ordinary work_requests/cards.
//   - Reusing the same key with changed owner input fails with 409 conflict.
//   - Host paths never leak into the receipt JSON or EpicGoalView, while
//     EpicGoalView exposes research state and preserves history pagination.
func TestEnqueueEpicResearchReceiptReplayAndGoalViewPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epic_research.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	resGoal, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
		ProjectID: p.ID, Brief: "Investigate role revocation across live sessions", EpicKey: "role-revocation",
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(resGoal.Body, &goal); err != nil {
		t.Fatal(err)
	}

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	ownerKey := uuid.NewV4().String()
	in := sampleResearchInput(p.ID, p.RootPath, sha1, 0)
	firstRes, first := mustEnqueueEpicResearch(t, s, goal.ID, ownerKey, in)
	if first.AttemptID == "" || first.AttemptID == ownerKey {
		t.Fatalf("attempt_id must be a fresh kernel UUID distinct from owner key: attempt=%q key=%q", first.AttemptID, ownerKey)
	}
	if first.State != domain.EpicResearchQueued || first.ExpectedVersion != 0 || first.DecisionID != "" || first.BaseSHA != sha1 {
		t.Fatalf("unexpected initial research attempt: %+v", first)
	}
	assertNoHostPathLeak(t, "enqueue receipt", firstRes.Body, p.RootPath)
	assertNoWorkRequestPollution(t, s)
	assertPersistedResearchRows(t, s, first.AttemptID, p.RootPath, in.RepoCommonDir, sha1)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	assertReopenedResearchReplay(t, reopened, p, goal.ID, ownerKey, sha2, firstRes, first)
	assertResearchProposedAndPaginatedHistory(t, reopened, p, goal.ID, first.AttemptID, sha2)
}

// TestEnqueueEpicResearchEligibilityAndRejectionCases verifies that invalid,
// unauthorized, legacy non-brief, foreign, archived, stale-version, disallowed-
// decision, and post-unknown requests fail closed without inserting rows or
// receipts.
func TestEnqueueEpicResearchEligibilityAndRejectionCases(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	projectRoot := "/test-review"
	otherRoot := t.TempDir()
	otherProjectID := addStoreProject(t, b.s, otherRoot, domain.ReviewModeCoordinator)
	archivedRoot := t.TempDir()
	archivedProjectID := addStoreProject(t, b.s, archivedRoot, domain.ReviewModeCoordinator)
	archiveStoreProject(t, b.s, archivedProjectID)
	sha := strings.Repeat("a", 40)

	// 1. Legacy goal without brief must be rejected even after changes_requested.
	legacy := mustCreateEpicGoal(t, b.s, domain.RequestOwner, sampleEpicGoalInput(b.projectID))
	mustDecideEpicGoal(t, b.s, domain.RequestOwner, legacy.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "revise",
	})
	_, err := b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, legacy.Goal.ID, uuid.NewV4().String(),
		sampleResearchInput(b.projectID, projectRoot, sha, 1))
	assertStoreErrCode(t, err, "conflict")

	// 2. Managed goal with brief: verify invalid inputs, foreign project, archived project, and actor checks.
	managedID, propIn := newEpicBrief(t, b)
	for name, call := range map[string]struct {
		actor string
		goal  string
		key   string
		in    EnqueueEpicResearchInput
		code  string
	}{
		"non-owner coordinator": {domain.Coordinator, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 0), "forbidden"},
		"invalid key":           {domain.RequestOwner, managedID, "not-a-uuid", sampleResearchInput(b.projectID, projectRoot, sha, 0), "invalid_request"},
		"negative version":      {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, -1), "invalid_request"},
		"relative root":         {domain.RequestOwner, managedID, uuid.NewV4().String(), EnqueueEpicResearchInput{ProjectID: b.projectID, ExpectedVersion: 0, ProjectRoot: "rel/path", RepoCommonDir: "/abs/.git", BaseSHA: sha}, "invalid_request"},
		"substituted abs root":  {domain.RequestOwner, managedID, uuid.NewV4().String(), EnqueueEpicResearchInput{ProjectID: b.projectID, ExpectedVersion: 0, ProjectRoot: "/substituted/other-repo", RepoCommonDir: "/substituted/other-repo/.git", BaseSHA: sha}, "conflict"},
		"zero sha":              {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, strings.Repeat("0", 40), 0), "invalid_request"},
		"short sha":             {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, "abcdef", 0), "invalid_request"},
		"foreign project":       {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(otherProjectID, otherRoot, sha, 0), "forbidden"},
		"archived project":      {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(archivedProjectID, archivedRoot, sha, 0), "conflict"},
		"future version":        {domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 1), "conflict"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := b.s.EnqueueEpicResearch(t.Context(), call.actor, call.goal, call.key, call.in)
			assertStoreErrCode(t, err, call.code)
		})
	}

	// Non-owner must never replay a committed owner receipt.
	ownerKey := uuid.NewV4().String()
	_, firstAttempt := mustEnqueueEpicResearch(t, b.s, managedID, ownerKey, sampleResearchInput(b.projectID, projectRoot, sha, 0))
	_, err = b.s.EnqueueEpicResearch(t.Context(), domain.Coordinator, managedID, ownerKey, sampleResearchInput(b.projectID, projectRoot, sha, 0))
	assertStoreErrCode(t, err, "forbidden")

	// Second enqueue with a different key while active is rejected.
	_, err = b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 0))
	assertStoreErrCode(t, err, "conflict")

	// Unknown outcome on version 0 blocks blind re-enqueue on version 0.
	if _, err := b.s.db.ExecContext(t.Context(),
		`UPDATE background_operations SET state='unknown', reason_code='daemon_restart' WHERE id=?;
 UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;`,
		firstAttempt.AttemptID, firstAttempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, managedID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 0))
	assertStoreErrCode(t, err, "conflict")

	// Manual proposal advances version to 1; awaiting decision, deferred, rejected, approved must all reject research.
	for _, tc := range []struct {
		name     string
		decision domain.EpicGoalDecisionKind
	}{
		{"awaiting_decision", ""},
		{"deferred", domain.EpicGoalDecisionDeferred},
		{"rejected", domain.EpicGoalDecisionRejected},
		{"approved", domain.EpicGoalDecisionApproved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gID, pIn := newEpicBrief(t, b)
			mustReviseEpicGoal(t, b.s, domain.RequestOwner, gID, pIn)
			if tc.decision != "" {
				mustDecideEpicGoal(t, b.s, domain.RequestOwner, gID, "", DecideEpicGoalInput{
					ProjectID: b.projectID, ExpectedVersion: 1, Decision: tc.decision,
				})
			}
			// Stale version 0 also rejected.
			_, err := b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, gID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 0))
			assertStoreErrCode(t, err, "conflict")
			_, err = b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, gID, uuid.NewV4().String(), sampleResearchInput(b.projectID, projectRoot, sha, 1))
			assertStoreErrCode(t, err, "conflict")
		})
	}

	// Failed attempt releases active slot and allows an explicit new attempt with a new key;
	// unsupported background operation kinds are rejected.
	mustReviseEpicGoal(t, b.s, domain.RequestOwner, managedID, propIn)
	dec := mustDecideEpicGoal(t, b.s, domain.RequestOwner, managedID, "", DecideEpicGoalInput{
		ProjectID: b.projectID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "retry after failure",
	})
	_, failedAttempt := mustEnqueueEpicResearch(t, b.s, managedID, "", sampleResearchInput(b.projectID, projectRoot, sha, 1))
	if _, err := b.s.db.ExecContext(t.Context(),
		`UPDATE background_operations SET state='failed', reason_code='isolation_unavailable' WHERE id=?;
 UPDATE epic_research_attempts SET active=0 WHERE operation_id=?;`,
		failedAttempt.AttemptID, failedAttempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	_, retried := mustEnqueueEpicResearch(t, b.s, managedID, "", sampleResearchInput(b.projectID, projectRoot, sha, 1))
	if retried.AttemptID == failedAttempt.AttemptID || retried.DecisionID != dec.ID {
		t.Fatalf("explicit retry after failed attempt unexpected: %+v", retried)
	}

	tx, err := b.s.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	err = insertBackgroundOperationTx(t.Context(), tx, backgroundOperationInsert{
		ID: uuid.NewV4().String(), Kind: domain.BackgroundOperationKind("unsupported_kind"),
		ProjectID: b.projectID, Workspace: projectRoot, Now: "2026-12-20T00:00:00Z",
	})
	assertStoreErrCode(t, err, "invalid_request")
}

// TestEnqueueEpicResearchConcurrentDifferentKeys verifies that two concurrent
// owner enqueue calls with distinct idempotency keys cannot both create active
// research attempts for the same goal.
func TestEnqueueEpicResearchConcurrentDifferentKeys(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	goalID, _ := newEpicBrief(t, b)
	sha := strings.Repeat("c", 40)

	var wg sync.WaitGroup
	var errs [2]error
	start := make(chan struct{})
	for i := range 2 {
		wg.Go(func() {
			<-start
			_, errs[i] = b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goalID, uuid.NewV4().String(),
				sampleResearchInput(b.projectID, "/test-review", sha, 0))
		})
	}
	close(start)
	wg.Wait()

	if errs[0] == nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	assertStoreErrCode(t, errs[0], "conflict")
	if errs[1] != nil {
		t.Fatalf("expected exactly one concurrent enqueue to succeed, got errs=%v", errs)
	}
	if got := countRows(t, b.s, "background_operations"); got != 1 {
		t.Fatalf("expected 1 background_operations row, got %d", got)
	}
	if got := countRows(t, b.s, "epic_research_attempts"); got != 1 {
		t.Fatalf("expected 1 epic_research_attempts row, got %d", got)
	}
}

// TestEpicResearchRejectsLegacyModesAtEnqueueAndClaimWhileReadingHistory
// verifies that new enqueue rejects the removed landlock mode, historical
// completed landlock attempts remain readable, and queued legacy landlock or
// v30 empty-binding attempts fail closed on claim without blocking later work.
func TestEpicResearchRejectsLegacyModesAtEnqueueAndClaimWhileReadingHistory(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	projectRoot := "/test-review"
	sha := strings.Repeat("d", 40)

	// 1. New enqueue with removed landlock or empty mode is rejected.
	goalRejected, _ := newEpicBrief(t, b)
	for _, badMode := range []string{"landlock", "", "other"} {
		in := sampleResearchInput(b.projectID, projectRoot, sha, 0)
		in.Binding.Mode = badMode
		_, err := b.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, goalRejected, uuid.NewV4().String(), in)
		assertStoreErrCode(t, err, "invalid_request")
	}

	// 2. Historical succeeded landlock row in SQLite remains readable.
	goalHistory, _ := newEpicBrief(t, b)
	_, histAttempt := mustEnqueueEpicResearch(t, b.s, goalHistory, "", sampleResearchInput(b.projectID, projectRoot, sha, 0))
	if _, err := b.s.db.ExecContext(t.Context(),
		`UPDATE epic_research_attempts SET research_mode='landlock', active=0 WHERE operation_id=?;
 UPDATE background_operations SET state='succeeded', finished_at='2026-12-20T00:00:00Z' WHERE id=?;`,
		histAttempt.AttemptID, histAttempt.AttemptID); err != nil {
		t.Fatal(err)
	}
	histView, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalHistory)
	if err != nil || histView.Research == nil || histView.Research.AttemptID != histAttempt.AttemptID {
		t.Fatalf("expected historical landlock research row readable, got %+v err=%v", histView.Research, err)
	}

	// 3. Queued legacy landlock and v30 empty-binding rows fail closed at claim
	//    time and immediately allow a subsequent valid native attempt to be claimed.
	goalLandlock, _ := newEpicBrief(t, b)
	_, legacyLandlock := mustEnqueueEpicResearch(t, b.s, goalLandlock, "", sampleResearchInput(b.projectID, projectRoot, sha, 0))
	if _, err := b.s.db.ExecContext(t.Context(),
		`UPDATE epic_research_attempts SET research_mode='landlock' WHERE operation_id=?`,
		legacyLandlock.AttemptID); err != nil {
		t.Fatal(err)
	}

	goalV30, _ := newEpicBrief(t, b)
	_, legacyV30 := mustEnqueueEpicResearch(t, b.s, goalV30, "", sampleResearchInput(b.projectID, projectRoot, sha, 0))
	if _, err := b.s.db.ExecContext(t.Context(),
		`UPDATE epic_research_attempts SET research_mode='', profile_fingerprint='' WHERE operation_id=?`,
		legacyV30.AttemptID); err != nil {
		t.Fatal(err)
	}

	goalNative, _ := newEpicBrief(t, b)
	_, validNative := mustEnqueueEpicResearch(t, b.s, goalNative, "", sampleResearchInput(b.projectID, projectRoot, sha, 0))

	work, err := b.s.ClaimProjectWork(t.Context(), b.projectID, ProjectWorkClaimOptions{
		MaxConcurrent:   1,
		IncludeResearch: true,
	})
	if err != nil || work == nil || work.Research == nil || work.Research.AttemptID != validNative.AttemptID {
		t.Fatalf("expected ClaimProjectWork to skip legacy rows and claim native attempt %s, got %+v err=%v", validNative.AttemptID, work, err)
	}

	for name, goalID := range map[string]string{"landlock": goalLandlock, "v30": goalV30} {
		v, err := b.s.ReadEpicGoal(t.Context(), b.projectID, goalID)
		if err != nil || v.Research == nil || v.Research.State != domain.EpicResearchFailed || v.Research.ReasonCode != "research_policy_changed" {
			t.Fatalf("legacy %s attempt not failed closed: %+v err=%v", name, v.Research, err)
		}
	}
}
