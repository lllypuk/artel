package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func buildV12Database(t *testing.T, path string) Snapshot {
	t.Helper()
	before, _, _ := populatedV1(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	upgrades := []string{
		observerSchema,
		deliverySchema,
		questionsSchema,
		resultsSchema,
		currentReviewsSchema,
		requestsSchema,
		acpSchema,
		`CREATE TABLE IF NOT EXISTS acp_request_queue (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id), project_id TEXT NOT NULL REFERENCES projects(id),
 workspace TEXT NOT NULL, last_turn INTEGER NOT NULL DEFAULT 0, served INTEGER NOT NULL DEFAULT 0
);`,
		acpTurnsSchema,
		"ALTER TABLE work_requests ADD COLUMN started_at TEXT;",
		"ALTER TABLE request_cards ADD COLUMN created_at TEXT;",
		"ALTER TABLE request_channel ADD COLUMN released_block INTEGER NOT NULL DEFAULT 0 CHECK(released_block IN (0,1));",
		metricsSchema,
		requestWorkspacesSchema,
	}
	for _, ddl := range upgrades {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	return before
}

func TestRequestReviewsMigrationV12ToV13AndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v12.sqlite")
	before := buildV12Database(t, path)
	preDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	beforeLegacy := legacyTaskQueueDump(t, preDB)
	if err := preDB.Close(); err != nil {
		t.Fatal(err)
	}

	orig := requestReviewsSchema
	requestReviewsSchema = orig + "\nTHIS IS AN INJECTED REVIEW UPGRADE ERROR;"
	s, err := Open(t.Context(), path)
	requestReviewsSchema = orig
	if err == nil {
		_ = s.Close()
		t.Fatal("broken v13 migration succeeded")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version, hasTable int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 12 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_reviews'").Scan(&hasTable); err != nil || hasTable != 0 {
		t.Fatalf("partial request_reviews table left behind: count=%d err=%v", hasTable, err)
	}
	if afterRollback := legacyTaskQueueDump(t, db); string(beforeLegacy) != string(afterRollback) {
		t.Fatalf("legacy tasks/queue mutated on rollback:\nbefore=%s\nafter=%s", beforeLegacy, afterRollback)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	after, err := upgraded.Snapshot(t.Context())
	if err != nil || len(after.Projects) != len(before.Projects) || after.Projects[0].EffectiveReviewMode() != domain.ReviewModeCoordinator {
		t.Fatalf("unexpected migrated snapshot: %+v %v", after, err)
	}
	if afterUpgrade := legacyTaskQueueDump(t, upgraded.db); string(beforeLegacy) != string(afterUpgrade) {
		t.Fatalf("legacy tasks/queue mutated on upgrade:\nbefore=%s\nafter=%s", beforeLegacy, afterUpgrade)
	}
	mode, err := upgraded.ProjectReviewMode(t.Context(), before.Projects[0].ID)
	if err != nil || mode != domain.ReviewModeCoordinator {
		t.Fatalf("ProjectReviewMode = %q, %v", mode, err)
	}
}

type reviewStoreBoard struct {
	t         *testing.T
	s         *Store
	projectID string
	baseSHA   string
}

func newReviewStoreBoard(t *testing.T, mode domain.ReviewMode) *reviewStoreBoard {
	t.Helper()
	s := openTest(t)
	p := domain.Project{
		ID:           uuid.NewV4().String(),
		RootPath:     "/test-review",
		Name:         "review-project",
		ReviewMode:   mode,
		Version:      1,
		QueueVersion: 1,
	}
	_, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		return Result{Status: 201, Body: []byte(`{}`)}, &Event{Action: "seed", ProjectID: p.ID, Timestamp: "2026-12-13T00:00:00Z", Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return &reviewStoreBoard{
		t:         t,
		s:         s,
		projectID: p.ID,
		baseSHA:   strings.Repeat("0", 40),
	}
}

func (b *reviewStoreBoard) setProjectReviewMode(mode domain.ReviewMode) {
	b.t.Helper()
	_, err := b.s.Apply(b.t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects[0].ReviewMode = mode
		snap.Projects[0].Version++
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "project.edit", ProjectID: b.projectID, Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Changes: []Change{}}, nil
	})
	if err != nil {
		b.t.Fatal(err)
	}
}

func (b *reviewStoreBoard) mutate(reqID, actor, cardID, action string, in RequestInput) Result {
	b.t.Helper()
	if action == "create" && in.ProtocolVersion == "" && in.ExecutionMode != domain.ExecutionModeDirect {
		in.ProtocolVersion = domain.RequestProtocolReviewFlow
	}
	res, err := b.s.MutateRequest(b.t.Context(), RequestTarget{RequestID: reqID, Actor: actor, CardID: cardID, Action: action}, uuid.NewV4().String(), in)
	if err != nil {
		b.t.Fatalf("%s failed: %v", action, err)
	}
	return res
}

func (b *reviewStoreBoard) mutateExpectErr(reqID, actor, cardID, action string, in RequestInput, wantCode string) {
	b.t.Helper()
	_, err := b.s.MutateRequest(b.t.Context(), RequestTarget{RequestID: reqID, Actor: actor, CardID: cardID, Action: action}, uuid.NewV4().String(), in)
	assertStoreErrCode(b.t, err, wantCode)
}

func (b *reviewStoreBoard) startWithReadyWorkspace() string {
	b.t.Helper()
	res := b.mutate("", domain.RequestOwner, "", "create", RequestInput{ProjectID: b.projectID, Goal: "ship epic 2b"})
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		b.t.Fatal(err)
	}
	b.startReadyRequest(req.ID)
	return req.ID
}

func (b *reviewStoreBoard) startReadyRequest(id string) {
	b.t.Helper()
	b.mutate(id, domain.Coordinator, "", "start", RequestInput{})
	if _, _, err := b.s.PinRequestWorkspace(b.t.Context(), RequestWorkspace{
		RequestID:     id,
		ProjectRoot:   "/test-review",
		RepoCommonDir: "/test-review/.git",
		BaseRevision:  b.baseSHA,
		Branch:        RequestWorkspaceBranchPrefix + id,
		WorktreePath:  "/tmp/wt-" + id,
	}); err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.s.MarkRequestWorkspaceReady(b.t.Context(), id, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "3",
		AdminGitDir: "/test-review/.git/worktrees/" + id, AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *reviewStoreBoard) addDoneCard(reqID, sha string) domain.RequestCard {
	b.t.Helper()
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "card"}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "checked"}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	return card
}

func decodeReview(t *testing.T, res Result) domain.RequestReview {
	t.Helper()
	var rv domain.RequestReview
	if err := json.Unmarshal(res.Body, &rv); err != nil {
		t.Fatal(err)
	}
	return rv
}

func cleanSources() *domain.RequestReviewSources {
	return &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}}
}

func TestRequestReviewModeLatchesAndEnforcesClose(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	req, err := b.s.RequestReviewRequired(t.Context(), reqID)
	if err != nil || !req {
		t.Fatalf("expected review required=true on start, got %v %v", req, err)
	}
	sha := strings.Repeat("a", 40)
	b.addDoneCard(reqID, sha)
	// Downgrading project mode after start must NOT waive mandatory review.
	b.setProjectReviewMode(domain.ReviewModeCoordinator)
	req, err = b.s.RequestReviewRequired(t.Context(), reqID)
	if err != nil || !req {
		t.Fatalf("expected latched review required=true after downgrade, got %v %v", req, err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha, Verification: "verified", Summary: "s"}, "conflict")

	// Request started under coordinator becomes mandatory if project upgrades to revmux.
	b2 := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	req2 := b2.startWithReadyWorkspace()
	b2.addDoneCard(req2, sha)
	if req, err := b2.s.RequestReviewRequired(t.Context(), req2); err != nil || req {
		t.Fatalf("expected review required=false initially, got %v %v", req, err)
	}
	b2.setProjectReviewMode(domain.ReviewModeRevmux)
	b2.mutateExpectErr(req2, domain.Coordinator, "", "close", RequestInput{Revision: sha, Verification: "verified", Summary: "s"}, "conflict")
}

func TestRequestReviewAuthorizationAndActiveGuards(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	sha := strings.Repeat("b", 40)
	card := b.addDoneCard(reqID, sha)

	b.mutateExpectErr(reqID, domain.RequestOwner, "", "request-review", RequestInput{Revision: sha, Verification: "v"}, "forbidden")
	b.mutateExpectErr(reqID, card.ID, "", "request-review", RequestInput{Revision: sha, Verification: "v"}, "forbidden")

	rv := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v"}))
	if rv.State != domain.RequestReviewPending || rv.Profile != DefaultReviewInitialProfile || rv.Round != 1 {
		t.Fatalf("unexpected queued review: %+v", rv)
	}

	// Owner and coordinator can read review records; developer is forbidden.
	if _, err := b.s.ReadRequest(t.Context(), RequestTarget{Action: "reviews", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.s.ReadRequest(t.Context(), RequestTarget{Action: "review", Actor: domain.Coordinator, RequestID: reqID, ReviewID: rv.ID}, RequestQuery{}); err != nil {
		t.Fatal(err)
	}
	_, err := b.s.ReadRequest(t.Context(), RequestTarget{Action: "reviews", Actor: card.ID, RequestID: reqID}, RequestQuery{})
	assertStoreErrCode(t, err, "forbidden")

	// Pending review blocks add-card, move, close, duplicate request-review, and ACP turns.
	b.mutateExpectErr(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "new"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version, Reason: "rework"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha, Verification: "v", Summary: "s"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v"}, "conflict")
	if a, err := b.s.ClaimACP(t.Context(), b.projectID); err != nil || a != nil {
		t.Fatalf("expected ClaimACP blocked while review pending, got %+v %v", a, err)
	}

	// Slot exclusion: running ACP turn delays ClaimReview; running review delays ClaimACP.
	if _, err := b.s.db.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,phase,claim) VALUES(?,'owner-sim','running','c1')", reqID); err != nil {
		t.Fatal(err)
	}
	if claimed, err := b.s.ClaimReview(t.Context(), b.projectID, 3); err != nil || claimed != nil {
		t.Fatalf("expected ClaimReview blocked while ACP turn running, got %+v %v", claimed, err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), "DELETE FROM acp_assignments WHERE participant='owner-sim'"); err != nil {
		t.Fatal(err)
	}
	claimed, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
	if err != nil || claimed == nil || claimed.Review.ID != rv.ID {
		t.Fatalf("expected ClaimReview to claim %s, got %+v %v", rv.ID, claimed, err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "rework"}, "conflict")
	if a, err := b.s.ClaimACP(t.Context(), b.projectID); err != nil || a != nil {
		t.Fatalf("expected ClaimACP blocked while review running, got %+v %v", a, err)
	}
}

func (b *reviewStoreBoard) reworkAndAccept(reqID string, card domain.RequestCard, newSHA, reason string) domain.RequestCard {
	b.t.Helper()
	var moved domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: reason}).Body, &moved); err != nil {
		b.t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: moved.Version, Revision: newSHA})
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: moved.Version + 1, Reason: "re-accepted"}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	return card
}

func TestRequestReviewDegradedAndBlockedRetries(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	sha1 := strings.Repeat("c", 40)
	b.addDoneCard(reqID, sha1)

	// Round 1 idempotency replay.
	key1 := uuid.NewV4().String()
	res1, err := b.s.MutateRequest(b.t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, key1, RequestInput{Revision: sha1, Verification: "v1"})
	if err != nil {
		b.t.Fatal(err)
	}
	resReplay, err := b.s.MutateRequest(b.t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, key1, RequestInput{Revision: sha1, Verification: "v1"})
	if err != nil || string(res1.Body) != string(resReplay.Body) {
		t.Fatalf("expected idempotent replay, err=%v", err)
	}
	r1 := decodeReview(t, res1)

	// Round 1 finishes degraded: owner notified, coordinator unblocked & woken, close rejected.
	c1, err := b.s.ClaimReview(t.Context(), b.projectID, 5)
	if err != nil || c1 == nil {
		t.Fatal(c1, err)
	}
	zero := 0
	if _, err := b.s.FinishReview(t.Context(), c1, ReviewFinish{
		State:    domain.RequestReviewDegraded,
		ExitCode: &zero,
		Sources:  &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"adversarial"}},
	}, 5); err != nil {
		t.Fatal(err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s1"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}, "conflict")

	// Explicit retry_of succeeds without owner intervention and keeps initial profile.
	r2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1", RetryOf: r1.ID}))
	if r2.Round != 2 || r2.Profile != DefaultReviewInitialProfile || r2.RevmuxRun != "02-retry" {
		t.Fatalf("unexpected retry review: %+v", r2)
	}

	// Round 2 finishes error -> coordinator blocked until owner message, then explicit retry passes.
	c2, err := b.s.ClaimReview(t.Context(), b.projectID, 5)
	if err != nil || c2 == nil {
		t.Fatal(c2, err)
	}
	if _, err := b.s.FinishReview(t.Context(), c2, ReviewFinish{State: domain.RequestReviewError, StopReason: "tool failed"}, 5); err != nil {
		t.Fatal(err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1", RetryOf: r2.ID}, "conflict")
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry approved"})
	r3 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1", RetryOf: r2.ID}))
	c3, err := b.s.ClaimReview(t.Context(), b.projectID, 5)
	if err != nil || c3 == nil || c3.Review.ID != r3.ID {
		t.Fatal(c3, err)
	}
	if _, err := b.s.FinishReview(t.Context(), c3, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 5); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s1"})
}

func mustClaimReview(t *testing.T, s *Store, projectID string, maxRounds int) *ClaimedReview {
	t.Helper()
	claimed, err := s.ClaimReview(t.Context(), projectID, maxRounds)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimReview: claimed=%+v err=%v", claimed, err)
	}
	return claimed
}

func mustFinishReview(t *testing.T, s *Store, claimed *ClaimedReview, finish ReviewFinish, maxRounds int) domain.RequestReview {
	t.Helper()
	done, err := s.FinishReview(t.Context(), claimed, finish, maxRounds)
	if err != nil {
		t.Fatalf("FinishReview: %v", err)
	}
	return done
}

func TestRequestReviewReworkReopenCycleAndLimits(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	sha1 := strings.Repeat("c", 40)
	card := b.addDoneCard(reqID, sha1)

	r1 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	c1 := mustClaimReview(t, b.s, b.projectID, 3)
	one := 1
	mustFinishReview(t, b.s, c1, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &one,
		GatingCount: 1,
		Sources:     cleanSources(),
		Findings:    []domain.RequestReviewFinding{{ID: "f1", Severity: "major", Title: "defect"}},
	}, 3)
	// retry_of cannot bypass blocking findings.
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1", RetryOf: r1.ID}, "conflict")

	// Rework card -> Round 2 uses hybrid-final (02-after-fix, cycle 1) and passes.
	sha2 := strings.Repeat("d", 40)
	card = b.reworkAndAccept(reqID, card, sha2, "fix major")
	r2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v2"}))
	if r2.Round != 2 || r2.Cycle != 1 || r2.Profile != DefaultReviewConfirmProfile || r2.RevmuxRun != "02-after-fix" {
		t.Fatalf("unexpected confirm review: %+v", r2)
	}
	c2 := mustClaimReview(t, b.s, b.projectID, 3)
	zero := 0
	mustFinishReview(t, b.s, c2, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)

	// Post-pass reopen done -> development EVEN WITH SAME SHA invalidates confirmation & bumps Cycle.
	b.reworkAndAccept(reqID, card, sha2, "reopen")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha2, Verification: "v2", Summary: "s2"}, "conflict")

	// Round 3 (default maxRounds=3): Cycle 2 (new --task), confirm profile, TaskMaxRounds = 3 - 2 = 1.
	r3 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v3"}))
	if r3.Round != 3 || r3.Cycle != 2 || r3.RevmuxTask != "artel-"+reqID+"-c2" || r3.Profile != DefaultReviewConfirmProfile {
		t.Fatalf("unexpected cycle-2 review: %+v", r3)
	}
	c3 := mustClaimReview(t, b.s, b.projectID, 3)
	if c3.TaskMaxRounds != 1 {
		t.Fatalf("expected TaskMaxRounds=1 on round 3, got %+v", c3)
	}
	finished := mustFinishReview(t, b.s, c3, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &one,
		GatingCount: 1,
		Sources:     cleanSources(),
		Findings:    []domain.RequestReviewFinding{{ID: "f2", Severity: "major", Title: "still broken"}},
	}, 3)
	if !strings.Contains(finished.StopReason, "limit (3)") {
		t.Fatalf("expected round limit stop reason, got %+v", finished)
	}
	var phase string
	if err := b.s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("expected coordinator blocked at round limit, got %q %v", phase, err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v3"}, "conflict")
}

func TestRequestReviewRestartRecovery(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqA := b.startWithReadyWorkspace()
	b.addDoneCard(reqA, strings.Repeat("e", 40))
	b.mutate(reqA, domain.Coordinator, "", "request-review", RequestInput{Revision: strings.Repeat("e", 40), Verification: "vA"})
	claimedA, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
	if err != nil || claimedA == nil {
		t.Fatal(claimedA, err)
	}

	reqB := b.startWithReadyWorkspace()
	b.addDoneCard(reqB, strings.Repeat("f", 40))
	b.mutate(reqB, domain.Coordinator, "", "request-review", RequestInput{Revision: strings.Repeat("f", 40), Verification: "vB"})

	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	histA, err := b.s.ListRequestReviews(t.Context(), reqA)
	if err != nil || len(histA) != 1 || histA[0].State != domain.RequestReviewInterrupted {
		t.Fatalf("expected reqA review interrupted on restart, got %+v %v", histA, err)
	}
	var phaseA string
	if err := b.s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqA).Scan(&phaseA); err != nil || phaseA != "blocked" {
		t.Fatalf("expected reqA coordinator blocked, got %q %v", phaseA, err)
	}
	histB, err := b.s.ListRequestReviews(t.Context(), reqB)
	if err != nil || len(histB) != 1 || histB[0].State != domain.RequestReviewPending {
		t.Fatalf("expected reqB pending review preserved, got %+v %v", histB, err)
	}
	// reqA is blocked, so ClaimReview skips reqA and claims reqB!
	claimedB, err := b.s.ClaimReview(t.Context(), b.projectID, 3)
	if err != nil || claimedB == nil || claimedB.Review.RequestID != reqB {
		t.Fatalf("expected ClaimReview to claim pending reqB after recovery, got %+v %v", claimedB, err)
	}
}

func TestRequestReviewBlocksSameSHARetryAfterBlockingFindings(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startWithReadyWorkspace()
	sha1 := strings.Repeat("c", 40)
	card := b.addDoneCard(reqID, sha1)

	r1 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	c1 := mustClaimReview(t, b.s, b.projectID, 3)
	one := 1
	mustFinishReview(t, b.s, c1, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &one,
		GatingCount: 1,
		Sources:     cleanSources(),
		Findings:    []domain.RequestReviewFinding{{ID: "f1", Severity: "major", Title: "blocking"}},
	}, 3)

	// Reopening card and re-accepting the exact same SHA bumps card version (sameTarget=false)
	// but MUST NOT bypass blocking findings on the unchanged revision range.
	card = b.reworkAndAccept(reqID, card, sha1, "re-submit unchanged tip")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2", RetryOf: r1.ID}, "conflict")

	// A genuine new revision commits rework and passes confirm review.
	sha2 := strings.Repeat("d", 40)
	b.reworkAndAccept(reqID, card, sha2, "real fix commit")
	r2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v3"}))
	if r2.Profile != DefaultReviewConfirmProfile {
		t.Fatalf("expected confirm profile after failed round, got %+v", r2)
	}
	c2 := mustClaimReview(t, b.s, b.projectID, 3)
	zero := 0
	mustFinishReview(t, b.s, c2, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)
	b.mutate(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha2, Verification: "v3", Summary: "s3"})

	// Degraded round still requires explicit retry_of even if card versions bump on same SHA.
	reqDeg := b.startWithReadyWorkspace()
	cardDeg := b.addDoneCard(reqDeg, sha1)
	rDeg := decodeReview(t, b.mutate(reqDeg, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	cDeg := mustClaimReview(t, b.s, b.projectID, 3)
	mustFinishReview(t, b.s, cDeg, ReviewFinish{
		State:   domain.RequestReviewDegraded,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"adversarial"}},
	}, 3)
	b.reworkAndAccept(reqDeg, cardDeg, sha1, "bump version only")
	b.mutateExpectErr(reqDeg, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2"}, "conflict")
	decodeReview(t, b.mutate(reqDeg, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2", RetryOf: rDeg.ID}))
}

func TestRequestReviewUnavailablePolicyAndStartupReconcile(t *testing.T) {
	b1 := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	req1 := b1.startWithReadyWorkspace()
	sha1 := strings.Repeat("a", 40)
	b1.addDoneCard(req1, sha1)

	b2 := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	req2 := b2.startWithReadyWorkspace()
	sha2 := strings.Repeat("b", 40)
	b2.addDoneCard(req2, sha2)

	// Record one receipt via Prepare + Mutate, then verify Unavailable policy
	// preserves authorization and receipt replay while blocking new request-review.
	replayKey := uuid.NewV4().String()
	committed, err := b1.s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "request-review"}, replayKey, RequestInput{Revision: sha1, Verification: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	unavail := &ReviewPolicy{Unavailable: true}
	if _, err := b1.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: req1, Actor: domain.RequestOwner, Action: "request-review"}, uuid.NewV4().String(), RequestInput{Revision: sha1, Verification: "v1"}, unavail); err == nil {
		t.Fatal("expected unauthorized owner rejected before unavailable policy check")
	}
	plan, err := b1.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "request-review"}, replayKey, RequestInput{Revision: sha1, Verification: "v1"}, unavail)
	if err != nil || plan.Replay == nil || string(plan.Replay.Body) != string(committed.Body) {
		t.Fatalf("expected existing receipt replay with Unavailable policy, got plan=%+v err=%v", plan, err)
	}
	if _, err := b1.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: req2, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{Revision: sha2, Verification: "v2"}, unavail); err == nil {
		t.Fatal("expected new request-review rejected when policy is Unavailable")
	}

	// Seed pending review on b1 (req1); also check separate pending review reconciliation.
	b1.mutateExpectErr(req1, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s1"}, "conflict")
	if err := b1.s.ReconcileUnservicedReviews(t.Context(), map[string]bool{b2.projectID: true}); err != nil {
		t.Fatal(err)
	}
	hist1, err := b1.s.ListRequestReviews(t.Context(), req1)
	if err != nil || len(hist1) != 1 || hist1[0].State != domain.RequestReviewError {
		t.Fatalf("expected unserviced pending review reconciled to error, got %+v %v", hist1, err)
	}
	var phase string
	if err := b1.s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", req1).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("expected coordinator blocked after unserviced reconcile, got %q %v", phase, err)
	}
	b1.mutateExpectErr(req1, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s1"}, "conflict")
}

func (b *reviewStoreBoard) startReviewFlowWithReadyWorkspace() string {
	b.t.Helper()
	res := b.mutate("", domain.RequestOwner, "", "create", RequestInput{ProjectID: b.projectID, Goal: "ship review_flow_v1"})
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		b.t.Fatal(err)
	}
	if _, err := b.s.db.ExecContext(b.t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, req.ID); err != nil {
		b.t.Fatal(err)
	}
	b.startReadyRequest(req.ID)
	return req.ID
}

func (b *reviewStoreBoard) addAcceptedReviewFlowCard(reqID, title, sha string, deps ...string) domain.RequestCard {
	b.t.Helper()
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: title, DependsOn: deps}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted " + title,
	}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	return card
}

func (b *reviewStoreBoard) reworkResubmitAcceptReviewFlowCard(reqID string, c domain.RequestCard, sha, reason string) domain.RequestCard {
	b.t.Helper()
	var out domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, c.ID, "move", RequestInput{
		State: c.State, ReviewAction: domain.CardReviewActionRework, ExpectedVersion: c.Version, Reason: reason,
	}).Body, &out); err != nil {
		b.t.Fatal(err)
	}
	if err := json.Unmarshal(b.mutate(reqID, c.ID, c.ID, "move", RequestInput{
		State: out.State, ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: out.Version, Revision: sha,
	}).Body, &out); err != nil {
		b.t.Fatal(err)
	}
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, c.ID, "move", RequestInput{
		State: out.State, ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: out.Version, Reason: "re-accepted " + reason,
	}).Body, &out); err != nil {
		b.t.Fatal(err)
	}
	return out
}

func cardVersionTokens(cards ...domain.RequestCard) []string {
	out := make([]string, len(cards))
	for i, c := range cards {
		out[i] = fmt.Sprintf("%s@%d", c.ID, c.Version)
	}
	return out
}

func sortedVerifiedCards(cards ...domain.RequestCard) []domain.VerifiedCard {
	out := make([]domain.VerifiedCard, len(cards))
	for i, c := range cards {
		out[i] = domain.VerifiedCard{CardID: c.ID, Version: c.Version, Revision: c.Revision}
	}
	slices.SortFunc(out, func(a, b domain.VerifiedCard) int { return strings.Compare(a.CardID, b.CardID) })
	return out
}

func assertNoDoneCardsOrCloseEvents(t *testing.T, s *Store, reqID string, cardIDs ...string) {
	t.Helper()
	for _, id := range cardIDs {
		c := readStoreCard(t, s, reqID, id)
		if c.State == "done" {
			t.Fatalf("card %s became done before close: %+v", id, c)
		}
	}
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range page.Events {
		if ev.Kind == domain.RequestEventCardDone || ev.Kind == domain.RequestEventRequestCompleted {
			t.Fatalf("unexpected completion event before close: %+v", ev)
		}
	}
}

func assertReviewFlowClosedCardsAndEvents(
	t *testing.T,
	s *Store,
	reqID string,
	closedReq domain.Request,
	preClose []domain.VerifiedCard,
	wantFromStates map[string]string,
	wantSummary string,
) {
	t.Helper()
	if closedReq.State != "done" || closedReq.Result == nil || !slices.Equal(closedReq.Result.Cards, preClose) {
		t.Fatalf("closed request result.cards mismatch: got %+v want %+v", closedReq.Result, preClose)
	}
	finalByID := assertReviewFlowClosedCards(t, s, reqID, preClose, wantFromStates, wantSummary)
	assertReviewFlowCloseEventOrder(t, s, reqID, preClose, finalByID)
}

func assertReviewFlowClosedCards(
	t *testing.T,
	s *Store,
	reqID string,
	preClose []domain.VerifiedCard,
	wantFromStates map[string]string,
	wantSummary string,
) map[string]domain.RequestCard {
	t.Helper()
	finalByID := make(map[string]domain.RequestCard, len(preClose))
	for _, vc := range preClose {
		c := readStoreCard(t, s, reqID, vc.CardID)
		if c.State != "done" || c.Version != vc.Version+1 || c.Revision != vc.Revision {
			t.Fatalf("post-close card %s mismatch: got %+v pre=%+v", vc.CardID, c, vc)
		}
		trs := readStoreTransitions(t, s, reqID, vc.CardID)
		last := trs[len(trs)-1]
		if last.Action != domain.CardTransitionActionCloseDone || last.From != wantFromStates[vc.CardID] ||
			last.To != "done" || last.Version != c.Version || last.Revision != c.Revision ||
			last.Author != domain.Coordinator || last.Reason != wantSummary {
			t.Fatalf("unexpected close_done transition for %s: %+v", vc.CardID, last)
		}
		finalByID[vc.CardID] = c
	}
	return finalByID
}

func assertReviewFlowCloseEventOrder(
	t *testing.T,
	s *Store,
	reqID string,
	preClose []domain.VerifiedCard,
	finalByID map[string]domain.RequestCard,
) {
	t.Helper()
	page, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	var doneSeqs []int64
	var completedSeq int64
	seenDone := map[string]int{}
	completedCount := 0
	for _, ev := range page.Events {
		switch ev.Kind {
		case domain.RequestEventCardDone:
			seenDone[ev.CardID]++
			doneSeqs = append(doneSeqs, ev.Seq)
			wantCard := finalByID[ev.CardID]
			if ev.CardVersion != wantCard.Version || ev.Revision != wantCard.Revision {
				t.Fatalf("card_done event mismatch: got %+v want version=%d rev=%s", ev, wantCard.Version, wantCard.Revision)
			}
		case domain.RequestEventRequestCompleted:
			completedCount++
			completedSeq = ev.Seq
		}
	}
	if len(doneSeqs) != len(preClose) || completedCount != 1 {
		t.Fatalf("expected %d card_done and 1 request_completed, got events=%+v", len(preClose), page.Events)
	}
	for _, vc := range preClose {
		if seenDone[vc.CardID] != 1 {
			t.Fatalf("expected exactly one card_done for %s, got %d", vc.CardID, seenDone[vc.CardID])
		}
	}
	for _, seq := range doneSeqs {
		if seq >= completedSeq {
			t.Fatalf("card_done seq %d must precede request_completed seq %d", seq, completedSeq)
		}
	}
}

func runReviewFlowRevmuxRound(t *testing.T, b *reviewStoreBoard, reqID, headRev, verif string, cardVers []string, finish ReviewFinish) domain.RequestReview {
	t.Helper()
	rv := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: headRev, Verification: verif, CardVersions: cardVers,
	}))
	claimed := mustClaimReview(t, b.s, b.projectID, 3)
	if claimed.Review.ID != rv.ID || len(claimed.CardTitles) != len(cardVers) {
		t.Fatalf("unexpected claimed review: %+v", claimed)
	}
	return mustFinishReview(t, b.s, claimed, finish, 3)
}

// Observable failure: review_flow_v1 requests must accept two failing revmux
// rounds + one passing round with unfinished cards until close, then atomically
// persist pre-close Result.Cards, advance cards to done, emit card_done before
// request_completed without extra card wakes, and replay idempotently.
func TestReviewFlowTwoFailedRoundsPassAtomicCloseAndReplay(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	shaA1, shaA2, shaA3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	shaB1, head1, head2, head3 := strings.Repeat("4", 40), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)

	cardA := b.addAcceptedReviewFlowCard(reqID, "Card A", shaA1)
	cardB := b.addAcceptedReviewFlowCard(reqID, "Card B", shaB1, cardA.ID)
	assertNoDoneCardsOrCloseEvents(t, b.s, reqID, cardA.ID, cardB.ID)

	one, zero := 1, 0
	// Round 1 fails -> rework A (invalidates B) -> resubmit/accept A -> re-accept B.
	runReviewFlowRevmuxRound(t, b, reqID, head1, "round 1 verify", cardVersionTokens(cardA, cardB), ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &one, GatingCount: 1, Sources: cleanSources(),
		Findings: []domain.RequestReviewFinding{{ID: "f1", Severity: "major", Title: "fix A"}},
	})
	assertNoDoneCardsOrCloseEvents(t, b.s, reqID, cardA.ID, cardB.ID)
	cardA = b.reworkResubmitAcceptReviewFlowCard(reqID, cardA, shaA2, "round 1 finding")
	cardB = readStoreCard(t, b.s, reqID, cardB.ID)
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, cardB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "B valid after r1",
	}).Body, &cardB); err != nil {
		t.Fatal(err)
	}

	// Round 2 fails -> rework A -> resubmit/accept A -> re-accept B.
	runReviewFlowRevmuxRound(t, b, reqID, head2, "round 2 verify", cardVersionTokens(cardA, cardB), ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &one, GatingCount: 1, Sources: cleanSources(),
		Findings: []domain.RequestReviewFinding{{ID: "f2", Severity: "major", Title: "fix A again"}},
	})
	assertNoDoneCardsOrCloseEvents(t, b.s, reqID, cardA.ID, cardB.ID)
	cardA = b.reworkResubmitAcceptReviewFlowCard(reqID, cardA, shaA3, "round 2 finding")
	cardB = readStoreCard(t, b.s, reqID, cardB.ID)
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, cardB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "B valid after r2",
	}).Body, &cardB); err != nil {
		t.Fatal(err)
	}

	// Round 3 passes -> cards still remain unfinished until close.
	rv3 := runReviewFlowRevmuxRound(t, b, reqID, head3, "round 3 verify", cardVersionTokens(cardA, cardB), ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources(),
	})
	assertNoDoneCardsOrCloseEvents(t, b.s, reqID, cardA.ID, cardB.ID)

	preClose := sortedVerifiedCards(cardA, cardB)
	if !slices.Equal(rv3.Cards, preClose) {
		t.Fatalf("passed review cards mismatch: got %+v want %+v", rv3.Cards, preClose)
	}

	// Record card ACP assignment wakes before close to prove close adds no card wakes.
	wakesBefore := map[string]int{}
	for _, id := range []string{cardA.ID, cardB.ID} {
		var w int
		_ = b.s.db.QueryRowContext(t.Context(), "SELECT coalesce((SELECT wake FROM acp_assignments WHERE request_id=? AND participant=?),0)", reqID, id).Scan(&w)
		wakesBefore[id] = w
	}

	closeKey := uuid.NewV4().String()
	closeTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}
	closeIn := RequestInput{Revision: head3, Verification: "round 3 verify", Summary: "closed after 3 rounds", CardVersions: cardVersionTokens(cardA, cardB)}
	plan, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), closeTarget, closeKey, closeIn, nil)
	if err != nil || !slices.Equal(plan.CloseCards, preClose) {
		t.Fatalf("planCloseAction mismatch: plan=%+v err=%v", plan, err)
	}
	res, err := b.s.MutateRequestVerified(t.Context(), closeTarget, closeKey, closeIn, &RequestCommitGuard{ExpectedCloseCards: plan.CloseCards})
	if err != nil {
		t.Fatalf("close failed: %v", err)
	}
	var closedReq domain.Request
	if err := json.Unmarshal(res.Body, &closedReq); err != nil {
		t.Fatal(err)
	}
	assertReviewFlowClosedCardsAndEvents(t, b.s, reqID, closedReq, preClose, map[string]string{cardA.ID: "review", cardB.ID: "review"}, "closed after 3 rounds")
	for _, id := range []string{cardA.ID, cardB.ID} {
		var w int
		_ = b.s.db.QueryRowContext(t.Context(), "SELECT coalesce((SELECT wake FROM acp_assignments WHERE request_id=? AND participant=?),0)", reqID, id).Scan(&w)
		if w != wakesBefore[id] {
			t.Fatalf("close must not wake card %s: before=%d after=%d", id, wakesBefore[id], w)
		}
	}

	// Idempotency replay after dropped response returns exact receipt without duplicating transitions/events.
	trsA := len(readStoreTransitions(t, b.s, reqID, cardA.ID))
	trsB := len(readStoreTransitions(t, b.s, reqID, cardB.ID))
	replayPlan, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), closeTarget, closeKey, closeIn, nil)
	if err != nil || replayPlan.Replay == nil || string(replayPlan.Replay.Body) != string(res.Body) {
		t.Fatalf("prepare replay mismatch: plan=%+v err=%v", replayPlan, err)
	}
	replayRes, err := b.s.MutateRequestVerified(t.Context(), closeTarget, closeKey, closeIn, &RequestCommitGuard{ExpectedCloseCards: plan.CloseCards})
	if err != nil || string(replayRes.Body) != string(res.Body) {
		t.Fatalf("commit replay mismatch: res=%+v err=%v", replayRes, err)
	}
	if len(readStoreTransitions(t, b.s, reqID, cardA.ID)) != trsA || len(readStoreTransitions(t, b.s, reqID, cardB.ID)) != trsB {
		t.Fatalf("close replay duplicated transitions")
	}
	assertReviewFlowClosedCardsAndEvents(t, b.s, reqID, closedReq, preClose, map[string]string{cardA.ID: "review", cardB.ID: "review"}, "closed after 3 rounds")
}

func assertBlockedCloseRejectedBothPhases(t *testing.T, b *reviewStoreBoard, reqID, headRev, summary string, preClose []domain.VerifiedCard, cardVers []string, blockParticipant string) {
	t.Helper()
	target := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"} // static coordinator credentials (Claim=="")
	in := RequestInput{Revision: headRev, Verification: "verified", Summary: summary, CardVersions: cardVers}

	// 1. Blocked before prepare -> planCloseAction rejects.
	if _, err := b.s.db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,wake,phase) VALUES(?,?,0,'blocked')
 ON CONFLICT(request_id,participant) DO UPDATE SET phase='blocked'`, reqID, blockParticipant); err != nil {
		t.Fatal(err)
	}
	_, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), target, uuid.NewV4().String(), in, nil)
	assertStoreErrCode(t, err, "conflict")

	// 2. Unblocked during prepare, then blocked between prepare and commit -> close rejects.
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: blockParticipant, Text: "unblock before prepare"})
	key := uuid.NewV4().String()
	plan, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), target, key, in, nil)
	if err != nil || !slices.Equal(plan.CloseCards, preClose) {
		t.Fatalf("prepare failed after unblock: plan=%+v err=%v", plan, err)
	}
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?", reqID, blockParticipant); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.MutateRequestVerified(t.Context(), target, key, in, &RequestCommitGuard{ExpectedCloseCards: plan.CloseCards})
	assertStoreErrCode(t, err, "conflict")
	for _, vc := range preClose {
		assertNoDoneCardsOrCloseEvents(t, b.s, reqID, vc.CardID)
	}

	// 3. Unblock and close cleanly.
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: blockParticipant, Text: "unblock for close"})
	res, err := b.s.MutateRequestVerified(t.Context(), target, key, in, &RequestCommitGuard{ExpectedCloseCards: plan.CloseCards})
	if err != nil {
		t.Fatalf("close after unblock failed: %v", err)
	}
	var closed domain.Request
	if err := json.Unmarshal(res.Body, &closed); err != nil {
		t.Fatal(err)
	}
	if closed.State != "done" || closed.Result == nil || !slices.Equal(closed.Result.Cards, preClose) {
		t.Fatalf("unexpected closed request: %+v", closed)
	}
}

// Observable failure: coordinator-only close without revmux, blocked close in
// both review modes (including block between prepare and commit with static
// credentials), legacy protocol preservation, and unknown protocol fail-closed.
func TestReviewFlowCoordinatorModeBlockedCloseLegacyAndUnknownProtocol(t *testing.T) {
	// 1. Coordinator-only mode (including card advanced to testing) + blocked close.
	bCoord := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqCoord := bCoord.startReviewFlowWithReadyWorkspace()
	sha1 := strings.Repeat("5", 40)
	card := bCoord.addAcceptedReviewFlowCard(reqCoord, "Coord card", sha1)
	if err := json.Unmarshal(bCoord.mutate(reqCoord, domain.Coordinator, card.ID, "move", RequestInput{
		State: "testing", ExpectedVersion: card.Version, Reason: "to testing",
	}).Body, &card); err != nil {
		t.Fatal(err)
	}
	preCoord := sortedVerifiedCards(card)
	assertBlockedCloseRejectedBothPhases(t, bCoord, reqCoord, sha1, "coord close", preCoord, nil, card.ID)
	resRead, err := bCoord.s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.Coordinator, RequestID: reqCoord}, RequestQuery{})
	if err != nil {
		t.Fatalf("read closed coord request: %v", err)
	}
	closedCoord, ok := resRead.(domain.Request)
	if !ok {
		t.Fatalf("unexpected ReadRequest result type: %T", resRead)
	}
	assertReviewFlowClosedCardsAndEvents(t, bCoord.s, reqCoord, closedCoord, preCoord, map[string]string{card.ID: "testing"}, "coord close")

	// 2. Revmux mode with passing review + coordinator blocked between prepare and commit.
	bRev := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqRev := bRev.startReviewFlowWithReadyWorkspace()
	sha2 := strings.Repeat("6", 40)
	cardRev := bRev.addAcceptedReviewFlowCard(reqRev, "Rev card", sha2)
	zero := 0
	runReviewFlowRevmuxRound(t, bRev, reqRev, sha2, "verified", cardVersionTokens(cardRev), ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources(),
	})
	assertBlockedCloseRejectedBothPhases(t, bRev, reqRev, sha2, "revmux close", sortedVerifiedCards(cardRev), nil, domain.Coordinator)

	// 3. Legacy request keeps exact all-done rules and does NOT bump versions on close.
	reqLeg := bCoord.startWithReadyWorkspace()
	setStoreRequestProtocol(t, bCoord.s, reqLeg, domain.RequestProtocolLegacy)
	var legCard domain.RequestCard
	if err := json.Unmarshal(bCoord.mutate(reqLeg, domain.Coordinator, "", "add-card", RequestInput{Title: "legacy"}).Body, &legCard); err != nil {
		t.Fatal(err)
	}
	bCoord.mutate(reqLeg, legCard.ID, legCard.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	bCoord.mutate(reqLeg, legCard.ID, legCard.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	bCoord.mutateExpectErr(reqLeg, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v", Summary: "s"}, "conflict")
	if err := json.Unmarshal(bCoord.mutate(reqLeg, domain.Coordinator, legCard.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "legacy done"}).Body, &legCard); err != nil {
		t.Fatal(err)
	}
	bCoord.mutate(reqLeg, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v", Summary: "legacy close"})
	if after := readStoreCard(t, bCoord.s, reqLeg, legCard.ID); after.Version != 4 {
		t.Fatalf("legacy close must not bump card version: got %d want 4", after.Version)
	}

	// 4. Unknown protocol version fails closed across prepare, mutate, ClaimReview, FinishReview.
	reqUnk := bRev.startReviewFlowWithReadyWorkspace()
	bRev.addAcceptedReviewFlowCard(reqUnk, "Unk card", sha2)
	rvUnk := decodeReview(t, bRev.mutate(reqUnk, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v"}))
	if _, err := bRev.s.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version','review_flow_v99') WHERE id=?`, reqUnk); err != nil {
		t.Fatal(err)
	}
	_, err = bRev.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: reqUnk, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{Revision: sha2, Verification: "v", Summary: "s"}, nil)
	assertStoreErrCode(t, err, "conflict")
	bRev.mutateExpectErr(reqUnk, domain.Coordinator, "", "close", RequestInput{Revision: sha2, Verification: "v", Summary: "s"}, "conflict")
	// Unknown-protocol pending reviews are excluded by ClaimReview SQL so they
	// are never claimed and never block or error neighboring requests.
	claimedUnk, err := bRev.s.ClaimReview(t.Context(), bRev.projectID, 3)
	if err != nil || claimedUnk != nil {
		t.Fatalf("unknown-protocol pending review must not be claimed, got %+v err=%v", claimedUnk, err)
	}
	// Verify unknown-protocol pending review row was NOT mutated by ClaimReview.
	histUnk, err := bRev.s.ListRequestReviews(t.Context(), reqUnk)
	if err != nil || len(histUnk) != 1 || histUnk[0].ID != rvUnk.ID || histUnk[0].State != domain.RequestReviewPending {
		t.Fatalf("unknown-protocol review must remain unmutated pending, got %+v err=%v", histUnk, err)
	}
	// Unknown protocol also fails closed on FinishReview without mutating the running row.
	if _, err := bRev.s.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, reqUnk); err != nil {
		t.Fatal(err)
	}
	cUnk := mustClaimReview(t, bRev.s, bRev.projectID, 3)
	if _, err := bRev.s.db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version','review_flow_v99') WHERE id=?`, reqUnk); err != nil {
		t.Fatal(err)
	}
	_, err = bRev.s.FinishReview(t.Context(), cUnk, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)
	assertStoreErrCode(t, err, "conflict")
	histUnk, err = bRev.s.ListRequestReviews(t.Context(), reqUnk)
	if err != nil || len(histUnk) != 1 || histUnk[0].State != domain.RequestReviewRunning {
		t.Fatalf("unknown-protocol running review must remain unmutated, got %+v err=%v", histUnk, err)
	}
}

func assertReviewFlowLateVerdictAndDecisionGuards(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	// Late passed verdict when card or base changed while review running, plus unresolved decision.
	reqID := b.startReviewFlowWithReadyWorkspace()
	sha1, sha2 := strings.Repeat("7", 40), strings.Repeat("8", 40)
	card := b.addAcceptedReviewFlowCard(reqID, "Card late", sha1)

	rv1 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	// Active pending review blocks close, request-review, move, add-card.
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "extra"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "blocked"}, "conflict")

	c1 := mustClaimReview(t, b.s, b.projectID, 3)
	// Running review also blocks close; mutate card acceptance behind the scenes -> FinishReview(passed) rejected to error!
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v1", Summary: "s"}, "conflict")
	if _, err := b.s.db.ExecContext(t.Context(), `UPDATE request_cards SET record=json_set(record,'$.review_status','reverify_required','$.acceptance',NULL) WHERE id=?`, card.ID); err != nil {
		t.Fatal(err)
	}
	zero := 0
	fin1 := mustFinishReview(t, b.s, c1, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)
	if fin1.State != domain.RequestReviewError || fin1.GatePassed {
		t.Fatalf("expected late passed verdict invalidated to error, got %+v", fin1)
	}
	// Late duplicate FinishReview with old claim returns ErrReviewClaimMismatch.
	if _, err := b.s.FinishReview(t.Context(), c1, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3); !errors.Is(err, ErrReviewClaimMismatch) {
		t.Fatalf("expected ErrReviewClaimMismatch on stale claim, got %v", err)
	}

	// Restore acceptance, unblock coordinator, run degraded round (round 2).
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "resume after error"})
	card = readStoreCard(t, b.s, reqID, card.ID)
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version, Reason: "re-accepted",
	}).Body, &card); err != nil {
		t.Fatal(err)
	}
	rv2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2", RetryOf: rv1.ID}))
	c2 := mustClaimReview(t, b.s, b.projectID, 3)
	fin2 := mustFinishReview(t, b.s, c2, ReviewFinish{
		State:   domain.RequestReviewDegraded,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"adversarial"}},
	}, 3)
	if fin2.State != domain.RequestReviewDegraded {
		t.Fatalf("expected degraded state, got %+v", fin2)
	}
	// Degraded cannot close and cannot retry without retry_of.
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v2", Summary: "s"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2"}, "conflict")

	// Unresolved owner decision blocks both request-review and close.
	var dec domain.RequestDecision
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "ask", RequestInput{
		Question: "Pick?", Scope: "scope", Options: []string{"A", "B"}, Recommendation: "A",
	}).Body, &dec); err != nil {
		t.Fatal(err)
	}
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v2", RetryOf: rv2.ID}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v2", Summary: "s"}, "conflict")
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, DecisionID: dec.ID, Action: "answer"}, uuid.NewV4().String(), RequestInput{Choice: "A"}); err != nil {
		t.Fatal(err)
	}

	// Round 3 passes (reaching maxRounds=3), then head changes -> close rejected AND round limit blocks round 4; all 3 prior verdicts preserved.
	rv3 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v3", RetryOf: rv2.ID}))
	c3 := mustClaimReview(t, b.s, b.projectID, 3)
	mustFinishReview(t, b.s, c3, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)
	card = b.reworkResubmitAcceptReviewFlowCard(reqID, card, sha2, "post-pass change")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha2, Verification: "v3", Summary: "stale pass"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: sha1, Verification: "v3", Summary: "old sha"}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v4"}, "conflict")

	hist, err := b.s.ListRequestReviews(t.Context(), reqID)
	if err != nil || len(hist) != 3 || hist[0].ID != rv1.ID || hist[0].State != domain.RequestReviewError ||
		hist[1].ID != rv2.ID || hist[1].State != domain.RequestReviewDegraded ||
		hist[2].ID != rv3.ID || hist[2].State != domain.RequestReviewPassed {
		t.Fatalf("previous review verdicts must remain preserved: got %+v err=%v", hist, err)
	}
}

// Observable failure: unaccepted/invalidated dependent card B, card version
// drift between prepare and commit (ExpectedCloseCards), active review, late
// passed verdict after card/base/head change, degraded, round limit, and
// unresolved owner decision must all be rejected while preserving history.
func TestReviewFlowFailuresValidationAndHistoryPreservation(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	shaA1, shaA2, shaB1, head1 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40), strings.Repeat("9", 40)

	cardA := b.addAcceptedReviewFlowCard(reqID, "A", shaA1)
	var cardB domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "B", DependsOn: []string{cardA.ID}}).Body, &cardB); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqID, cardB.ID, cardB.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	if err := json.Unmarshal(b.mutate(reqID, cardB.ID, cardB.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1}).Body, &cardB); err != nil {
		t.Fatal(err)
	}

	// Unaccepted B rejected for both request-review and close (prepare and commit).
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: head1, Verification: "v", CardVersions: cardVersionTokens(cardA, cardB)}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: head1, Verification: "v", Summary: "s", CardVersions: cardVersionTokens(cardA, cardB)}, "conflict")

	// Accept B, then rework/resubmit/accept A -> B is invalidated (reverify_required) -> rejected for both.
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, cardB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "accept B",
	}).Body, &cardB); err != nil {
		t.Fatal(err)
	}
	cardA = b.reworkResubmitAcceptReviewFlowCard(reqID, cardA, shaA2, "rework A")
	cardB = readStoreCard(t, b.s, reqID, cardB.ID)
	if cardB.ReviewStatus != domain.CardReviewStatusReverifyRequired {
		t.Fatalf("expected B reverify_required, got %+v", cardB)
	}
	_, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{Revision: head1, Verification: "v", CardVersions: cardVersionTokens(cardA, cardB)}, nil)
	assertStoreErrCode(t, err, "conflict")
	_, err = b.s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{Revision: head1, Verification: "v", Summary: "s", CardVersions: cardVersionTokens(cardA, cardB)}, nil)
	assertStoreErrCode(t, err, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: head1, Verification: "v", CardVersions: cardVersionTokens(cardA, cardB)}, "conflict")
	b.mutateExpectErr(reqID, domain.Coordinator, "", "close", RequestInput{Revision: head1, Verification: "v", Summary: "s", CardVersions: cardVersionTokens(cardA, cardB)}, "conflict")

	// Re-accept B, prepare request-review, then bump cardA version before commit -> ExpectedCloseCards rejects.
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, cardB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "re-accept B",
	}).Body, &cardB); err != nil {
		t.Fatal(err)
	}
	rvKey := uuid.NewV4().String()
	rvTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}
	rvIn := RequestInput{Revision: head1, Verification: "v", CardVersions: cardVersionTokens(cardA, cardB)}
	rvPlan, err := b.s.PrepareRequestMutationWithPolicy(t.Context(), rvTarget, rvKey, rvIn, nil)
	if err != nil {
		t.Fatalf("prepare request-review: %v", err)
	}
	cardA = b.reworkResubmitAcceptReviewFlowCard(reqID, cardA, shaA1, "drift A")
	cardB = readStoreCard(t, b.s, reqID, cardB.ID)
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, cardB.ID, "move", RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "re-accept B after drift",
	}).Body, &cardB); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.MutateRequestVerified(t.Context(), rvTarget, rvKey, RequestInput{
		Revision: head1, Verification: "v", CardVersions: cardVersionTokens(cardA, cardB),
	}, &RequestCommitGuard{ExpectedCloseCards: rvPlan.CloseCards})
	assertStoreErrCode(t, err, "conflict")

	// Card version drift between planCloseAction and commit rejected by ExpectedCloseCards (coordinator mode).
	bCoord := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqDrift := bCoord.startReviewFlowWithReadyWorkspace()
	cDrift := bCoord.addAcceptedReviewFlowCard(reqDrift, "Drift", shaA1)
	closeKey := uuid.NewV4().String()
	closeTarget := RequestTarget{RequestID: reqDrift, Actor: domain.Coordinator, Action: "close"}
	closePlan, err := bCoord.s.PrepareRequestMutationWithPolicy(t.Context(), closeTarget, closeKey, RequestInput{Revision: shaA1, Verification: "v", Summary: "s"}, nil)
	if err != nil {
		t.Fatalf("prepare close: %v", err)
	}
	bCoord.reworkResubmitAcceptReviewFlowCard(reqDrift, cDrift, shaA1, "version bump")
	_, err = bCoord.s.MutateRequestVerified(t.Context(), closeTarget, closeKey, RequestInput{Revision: shaA1, Verification: "v", Summary: "s"}, &RequestCommitGuard{ExpectedCloseCards: closePlan.CloseCards})
	assertStoreErrCode(t, err, "conflict")

	// Workspace base change during running review rejects late passed verdict.
	reqBase := b.startReviewFlowWithReadyWorkspace()
	b.addAcceptedReviewFlowCard(reqBase, "Base card", shaA1)
	b.mutate(reqBase, domain.Coordinator, "", "request-review", RequestInput{Revision: shaA1, Verification: "v"})
	cBase := mustClaimReview(t, b.s, b.projectID, 3)
	if _, err := b.s.db.ExecContext(t.Context(), "UPDATE request_workspaces SET base_revision=? WHERE request_id=?", strings.Repeat("f", 40), reqBase); err != nil {
		t.Fatal(err)
	}
	zero := 0
	finBase := mustFinishReview(t, b.s, cBase, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)
	if finBase.State != domain.RequestReviewError || finBase.GatePassed {
		t.Fatalf("expected base-changed passed review rejected to error, got %+v", finBase)
	}

	// Pending review whose card acceptance became stale before ClaimReview is stopped with error (not claimed).
	reqStale := b.startReviewFlowWithReadyWorkspace()
	cStale := b.addAcceptedReviewFlowCard(reqStale, "Stale card", shaA1)
	b.mutate(reqStale, domain.Coordinator, "", "request-review", RequestInput{Revision: shaA1, Verification: "v"})
	if _, err := b.s.db.ExecContext(t.Context(), `UPDATE request_cards SET record=json_set(record,'$.review_status','reverify_required','$.acceptance',NULL) WHERE id=?`, cStale.ID); err != nil {
		t.Fatal(err)
	}
	if claimedStale, err := b.s.ClaimReview(t.Context(), b.projectID, 3); err != nil || claimedStale != nil {
		t.Fatalf("expected stale pending review_flow_v1 review stopped, got claimed=%+v err=%v", claimedStale, err)
	}
	staleHist, err := b.s.ListRequestReviews(t.Context(), reqStale)
	if err != nil || len(staleHist) != 1 || staleHist[0].State != domain.RequestReviewError {
		t.Fatalf("expected stale pending review marked error, got %+v err=%v", staleHist, err)
	}

	assertReviewFlowLateVerdictAndDecisionGuards(t, b)
}

func assertReviewRowStateAndClaim(t *testing.T, s *Store, reviewID, wantState, wantClaim string) {
	t.Helper()
	var state, claim string
	if err := s.db.QueryRowContext(t.Context(), "SELECT state, claim FROM request_reviews WHERE id=?", reviewID).Scan(&state, &claim); err != nil {
		t.Fatal(err)
	}
	if state != wantState || claim != wantClaim {
		t.Fatalf("request_reviews(%s) = (state=%q, claim=%q), want (%q, %q)", reviewID, state, claim, wantState, wantClaim)
	}
}

func assertCoordAssignmentPhase(t *testing.T, s *Store, reqID, wantPhase string) {
	t.Helper()
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant='coordinator'", reqID).Scan(&phase); err != nil {
		t.Fatal(err)
	}
	if phase != wantPhase {
		t.Fatalf("coordinator phase for %s = %q, want %q", reqID, phase, wantPhase)
	}
}

func assertNoReviewMetricsForReview(t *testing.T, s *Store, reviewID string) {
	t.Helper()
	var count int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_review_metrics WHERE review_id=?", reviewID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("expected 0 review metric rows for untouched review %s, got %d", reviewID, count)
	}
}

// Observable failure: startup ReconcileUnservicedReviews and RecoverReviews
// previously lacked a supported-protocol filter, so an unknown-protocol request
// with a pending or running review could be mutated to error/interrupted, block
// its coordinator, and emit work_blocked events on daemon restart; leaving an
// unknown-protocol running review unmutated could also occupy the project's
// single execution slot and starve supported-protocol sibling requests.
func TestStartupReviewRecoveryAndReconciliationSkipUnknownProtocol(t *testing.T) {
	sha := strings.Repeat("5", 40)

	t.Run("reconcile_unserviced_pending_reviews", func(t *testing.T) {
		b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
		reqUnk := b.startReviewFlowWithReadyWorkspace()
		b.addAcceptedReviewFlowCard(reqUnk, "Unk pending", sha)
		rvUnk := decodeReview(t, b.mutate(reqUnk, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v-unk"}))
		setStoreRequestProtocol(t, b.s, reqUnk, "review_flow_v99")

		reqSup := b.startReviewFlowWithReadyWorkspace()
		b.addAcceptedReviewFlowCard(reqSup, "Sup pending", sha)
		rvSup := decodeReview(t, b.mutate(reqSup, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v-sup"}))

		if err := b.s.ReconcileUnservicedReviews(t.Context(), map[string]bool{}); err != nil {
			t.Fatal(err)
		}

		assertReviewRowStateAndClaim(t, b.s, rvUnk.ID, string(domain.RequestReviewPending), "")
		assertCoordAssignmentPhase(t, b.s, reqUnk, "idle")
		assertNoReviewMetricsForReview(t, b.s, rvUnk.ID)
		if n := countWorkBlockedEvents(t, b.s, reqUnk); n != 0 {
			t.Fatalf("unknown-protocol request must emit 0 work_blocked events, got %d", n)
		}
		if notices := arteldBlockNotices(t, b.s, reqUnk); len(notices) != 0 {
			t.Fatalf("unknown-protocol request must have 0 owner notices, got %v", notices)
		}

		assertReviewRowStateAndClaim(t, b.s, rvSup.ID, string(domain.RequestReviewError), "")
		assertCoordAssignmentPhase(t, b.s, reqSup, "blocked")
		if n := countWorkBlockedEvents(t, b.s, reqSup); n != 1 {
			t.Fatalf("supported-protocol sibling must emit 1 work_blocked event, got %d", n)
		}
	})

	t.Run("recover_running_reviews_and_scheduler_isolation", func(t *testing.T) {
		b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
		reqUnk := b.startReviewFlowWithReadyWorkspace()
		b.addAcceptedReviewFlowCard(reqUnk, "Unk running", sha)
		rvUnk := decodeReview(t, b.mutate(reqUnk, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v-unk"}))
		claimedUnk := mustClaimReview(t, b.s, b.projectID, 3)
		setStoreRequestProtocol(t, b.s, reqUnk, "review_flow_v99")

		reqSupRun := b.startReviewFlowWithReadyWorkspace()
		b.addAcceptedReviewFlowCard(reqSupRun, "Sup running", sha)
		rvSupRun := decodeReview(t, b.mutate(reqSupRun, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v-sup"}))
		_ = mustClaimReview(t, b.s, b.projectID, 3)

		reqSupPend := b.startReviewFlowWithReadyWorkspace()
		b.addAcceptedReviewFlowCard(reqSupPend, "Sup ready pending", sha)
		rvSupPend := decodeReview(t, b.mutate(reqSupPend, domain.Coordinator, "", "request-review", RequestInput{Revision: sha, Verification: "v-ready"}))

		if err := b.s.RecoverReviews(t.Context()); err != nil {
			t.Fatal(err)
		}

		// Unknown-protocol running review stays untouched.
		assertReviewRowStateAndClaim(t, b.s, rvUnk.ID, string(domain.RequestReviewRunning), claimedUnk.Claim)
		assertCoordAssignmentPhase(t, b.s, reqUnk, "idle")
		if n := countWorkBlockedEvents(t, b.s, reqUnk); n != 0 {
			t.Fatalf("unknown-protocol running review must emit 0 work_blocked events, got %d", n)
		}
		if notices := arteldBlockNotices(t, b.s, reqUnk); len(notices) != 0 {
			t.Fatalf("unknown-protocol running review must have 0 owner notices, got %v", notices)
		}

		// Supported-protocol running review recovers normally.
		assertReviewRowStateAndClaim(t, b.s, rvSupRun.ID, string(domain.RequestReviewInterrupted), "")
		assertCoordAssignmentPhase(t, b.s, reqSupRun, "blocked")
		if n := countWorkBlockedEvents(t, b.s, reqSupRun); n != 1 {
			t.Fatalf("supported-protocol running review must emit 1 work_blocked event, got %d", n)
		}

		// Scheduler isolation: untouched unknown-protocol running review must not
		// consume the single project slot or starve supported-protocol siblings.
		work, err := b.s.ClaimProjectWork(t.Context(), b.projectID, ProjectWorkClaimOptions{MaxConcurrent: 1, ReviewMaxRounds: 3})
		if err != nil || work == nil || work.Review == nil || work.Review.Review.ID != rvSupPend.ID {
			t.Fatalf("ClaimProjectWork must claim supported pending review despite unknown-protocol running review, got %+v err=%v", work, err)
		}
		zero := 0
		mustFinishReview(t, b.s, work.Review, ReviewFinish{State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, Sources: cleanSources()}, 3)

		// ClaimACP must also remain unblocked by the untouched unknown-protocol running review.
		a, err := b.s.ClaimACP(t.Context(), b.projectID)
		if err != nil || a == nil || a.RequestID != reqSupPend || a.Participant != domain.Coordinator {
			t.Fatalf("ClaimACP must claim supported coordinator despite unknown-protocol running review, got %+v err=%v", a, err)
		}
	})
}

func TestReviewDiagnosticPersistenceCloseBlockedAndNoDuplicateRetry(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	head1 := strings.Repeat("a", 40)
	card := b.addAcceptedReviewFlowCard(reqID, "Feature", head1)
	cardVer := fmt.Sprintf("%s@%d", card.ID, card.Version)

	// Round 1: synthesis failed after 4/4 finders at idle=120s.
	rv1 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: head1, Verification: "tests ok", CardVersions: []string{cardVer},
	}))
	claimed1 := mustClaimReview(t, b.s, b.projectID, 3)
	exit2 := 2
	synDiag := &domain.RequestReviewDiagnostic{
		Category:   domain.RequestReviewDiagnosticSynthesisFailed,
		Stage:      "synthesis",
		ReasonCode: "idle_timeout",
		AppliedLimits: &domain.RequestReviewAppliedLimits{
			TimeoutSeconds:     900,
			IdleTimeoutSeconds: 120,
			IdleTimeoutSource:  "default",
			HardTimeoutSeconds: 1200,
			HardTimeoutSource:  "default",
			MaxRounds:          3,
		},
		NextStep: "adjust_limits_and_retry",
	}
	fin1 := mustFinishReview(t, b.s, claimed1, ReviewFinish{
		State:      domain.RequestReviewError,
		ExitCode:   &exit2,
		GatePassed: false,
		Sources:    &domain.RequestReviewSources{Expected: 4, Reported: 4, Degraded: []string{}},
		Diagnostic: synDiag,
		StopReason: "revmux synthesis failed (idle_timeout; find sources 4/4; limits: idle=120s[default]; next: adjust_limits_and_retry)",
	}, 3)
	if fin1.Diagnostic == nil || fin1.Diagnostic.Category != domain.RequestReviewDiagnosticSynthesisFailed || fin1.Diagnostic.AppliedLimits.IdleTimeoutSeconds != 120 {
		t.Fatalf("diagnostic not persisted on finish: %+v", fin1)
	}

	// Mandatory review must NEVER be bypassed even though 4/4 finders succeeded!
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: head1, Verification: "tests ok", Summary: "attempt bypass", CardVersions: []string{cardVer},
	}); err == nil {
		t.Fatal("close succeeded despite synthesis_failed review")
	}

	// Owner resumes coordinator, coordinator requests ONE explicit --retry-of rv1.
	b.mutate(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "raised idle-timeout to 6m; retry once"})
	rv2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: head1, Verification: "tests ok", RetryOf: rv1.ID, CardVersions: []string{cardVer},
	}))

	// Concurrent duplicate request-review while rv2 is pending MUST be rejected.
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{
		Revision: head1, Verification: "tests ok", RetryOf: rv1.ID, CardVersions: []string{cardVer},
	}); err == nil {
		t.Fatal("duplicate request-review succeeded while round 2 was pending")
	}

	// Round 2 finishes with code_findings (gating_count=1) -> same-head retry MUST be rejected.
	claimed2 := mustClaimReview(t, b.s, b.projectID, 3)
	exit1 := 1
	fin2 := mustFinishReview(t, b.s, claimed2, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    &exit1,
		GatePassed:  false,
		GatingCount: 1,
		Sources:     cleanSources(),
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticCodeFindings,
			Stage:      "gate",
			ReasonCode: "gating_findings",
			NextStep:   "rework_and_new_revision",
		},
	}, 3)
	if fin2.Diagnostic == nil || fin2.Diagnostic.Category != domain.RequestReviewDiagnosticCodeFindings || fin2.Diagnostic.NextStep != "rework_and_new_revision" {
		t.Fatalf("unexpected round 2 diagnostic: %+v", fin2)
	}
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{
		Revision: head1, Verification: "tests ok", RetryOf: rv2.ID, CardVersions: []string{cardVer},
	}); err == nil {
		t.Fatal("same-head retry succeeded after code_findings review")
	}

	// Round 3 on new revision hits degraded at maxRounds=3 -> diagnostic next_step becomes review_round_limit_reached.
	assertRound3DegradedLimitAndSynthesisMetrics(t, b, reqID, card)
}

func assertRound3DegradedLimitAndSynthesisMetrics(t *testing.T, b *reviewStoreBoard, reqID string, card domain.RequestCard) {
	t.Helper()
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: card.Version, Reason: "fix finding"})
	head2 := strings.Repeat("b", 40)
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: card.Version + 1, Revision: head2})
	b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: card.Version + 2, Reason: "fixed"})
	cardVer2 := fmt.Sprintf("%s@%d", card.ID, card.Version+3)
	_ = decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{
		Revision: head2, Verification: "retested", CardVersions: []string{cardVer2},
	}))
	claimed3 := mustClaimReview(t, b.s, b.projectID, 3)
	exit0 := 0
	fin3 := mustFinishReview(t, b.s, claimed3, ReviewFinish{
		State:      domain.RequestReviewDegraded,
		ExitCode:   &exit0,
		GatePassed: false,
		Sources:    &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"bugs+impl"}},
		Diagnostic: &domain.RequestReviewDiagnostic{
			Category:   domain.RequestReviewDiagnosticIncompleteRoster,
			Stage:      "find",
			ReasonCode: "idle_timeout",
			AppliedLimits: &domain.RequestReviewAppliedLimits{
				TimeoutSeconds:     900,
				IdleTimeoutSeconds: 360,
				IdleTimeoutSource:  "flag",
			},
			NextStep: "adjust_limits_and_retry",
		},
		StopReason: "revmux incomplete roster in find (idle_timeout; sources 1/2, degraded: bugs+impl; limits: idle=360s[flag]; next: adjust_limits_and_retry)",
	}, 3)
	if fin3.Diagnostic == nil || fin3.Diagnostic.Category != domain.RequestReviewDiagnosticIncompleteRoster || fin3.Diagnostic.NextStep != "review_round_limit_reached" || fin3.Diagnostic.AppliedLimits.MaxRounds != 3 {
		t.Fatalf("expected round-limit next_step update on round 3 degraded diagnostic, got %+v", fin3.Diagnostic)
	}
	if !strings.Contains(fin3.StopReason, "review round limit (3) reached") || !strings.Contains(fin3.StopReason, "next: review_round_limit_reached") || strings.Contains(fin3.StopReason, "adjust_limits_and_retry") {
		t.Fatalf("final-round StopReason must record round exhaustion and clear stale retry advice, got %q", fin3.StopReason)
	}
	if !reviewRoundLimitReached(fin3, domain.Coordinator) || classifyReviewBlockCause(fin3, true) != domain.BlockCauseReviewRoundLimitDegraded {
		t.Fatalf("block classifier must recognize round exhaustion from diagnostic/reason: %+v", fin3)
	}
	if got := inferPreRetryTechOpStatus(metricsDataset{}, techOpMetricRow{errorCode: "review_synthesis_failed"}); got != domain.TechOpStatusFailed {
		t.Fatalf("inferPreRetryTechOpStatus(review_synthesis_failed) = %q, want %q", got, domain.TechOpStatusFailed)
	}
	listed := mustListRequestReviews(t, b.s, reqID)
	if len(listed) != 3 || listed[0].Diagnostic.Category != domain.RequestReviewDiagnosticSynthesisFailed || listed[1].Diagnostic.Category != domain.RequestReviewDiagnosticCodeFindings || listed[2].Diagnostic.Category != domain.RequestReviewDiagnosticIncompleteRoster {
		t.Fatalf("persisted review diagnostics mismatch across 3 rounds: %+v", listed)
	}
}

func seedReviewWithMaxRounds(t *testing.T, head, title string, maxRounds int) (*reviewStoreBoard, string) {
	t.Helper()
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	reqID := b.startReviewFlowWithReadyWorkspace()
	card := b.addAcceptedReviewFlowCard(reqID, title, head)
	cardVer := fmt.Sprintf("%s@%d", card.ID, card.Version)
	guard := &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: maxRounds}}
	if _, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{
		Revision: head, Verification: "ok", CardVersions: []string{cardVer},
	}, guard); err != nil {
		t.Fatal(err)
	}
	return b, reqID
}

func assertStartupReconciledReview(t *testing.T, rv domain.RequestReview, wantState domain.RequestReviewState, wantNextStep string, wantMaxRounds int, wantLimitPhrase bool) {
	t.Helper()
	if rv.State != wantState || rv.Diagnostic == nil || rv.Diagnostic.NextStep != wantNextStep ||
		rv.Diagnostic.AppliedLimits == nil || rv.Diagnostic.AppliedLimits.MaxRounds != wantMaxRounds {
		t.Fatalf("unexpected startup reconciled review: %+v (diag=%+v)", rv, rv.Diagnostic)
	}
	if wantLimitPhrase && !strings.Contains(rv.StopReason, fmt.Sprintf("review round limit (%d) reached", wantMaxRounds)) {
		t.Fatalf("expected round limit phrase in StopReason, got %q", rv.StopReason)
	}
}

func TestStartupReviewReconciliationHonorsRoundBudget(t *testing.T) {
	t.Run("interrupted_at_max_rounds_1", func(t *testing.T) {
		b, reqID := seedReviewWithMaxRounds(t, strings.Repeat("d", 40), "Only round", 1)
		if _, err := b.s.ClaimReview(t.Context(), b.projectID, 1); err != nil {
			t.Fatal(err)
		}
		if err := b.s.RecoverReviews(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertStartupReconciledReview(t, mustListRequestReviews(t, b.s, reqID)[0], domain.RequestReviewInterrupted, "review_round_limit_reached", 1, true)
	})

	t.Run("unserviced_at_max_rounds_1", func(t *testing.T) {
		b, reqID := seedReviewWithMaxRounds(t, strings.Repeat("e", 40), "Unserviced", 1)
		if err := b.s.ReconcileUnservicedReviews(t.Context(), map[string]bool{}); err != nil {
			t.Fatal(err)
		}
		assertStartupReconciledReview(t, mustListRequestReviews(t, b.s, reqID)[0], domain.RequestReviewError, "review_round_limit_reached", 1, true)
	})

	t.Run("live_config_raise_allows_retry", func(t *testing.T) {
		b, reqID := seedReviewWithMaxRounds(t, strings.Repeat("f", 40), "Raised cap", 1)
		if _, err := b.s.ClaimReview(t.Context(), b.projectID, 1); err != nil {
			t.Fatal(err)
		}
		if err := b.s.RecoverReviewsWithMaxRounds(t.Context(), map[string]int{b.projectID: 3}); err != nil {
			t.Fatal(err)
		}
		assertStartupReconciledReview(t, mustListRequestReviews(t, b.s, reqID)[0], domain.RequestReviewInterrupted, "inspect_and_retry", 3, false)
	})

	t.Run("stale_claim_at_max_rounds_1", func(t *testing.T) {
		b, reqID := seedReviewWithMaxRounds(t, strings.Repeat("1", 40), "Stale final round", 1)
		b.mutate(reqID, domain.Coordinator, "", "ask", RequestInput{
			Question: "Hold?", Scope: "review", Options: []string{"yes", "no"}, Recommendation: "yes",
		})
		if claimed, err := b.s.ClaimReview(t.Context(), b.projectID, 1); err != nil || claimed != nil {
			t.Fatalf("expected stale pre-execution stop on final round, got %+v err=%v", claimed, err)
		}
		rv := mustListRequestReviews(t, b.s, reqID)[0]
		assertStartupReconciledReview(t, rv, domain.RequestReviewError, "review_round_limit_reached", 1, true)
		if !reviewRoundLimitReached(rv, domain.Coordinator) {
			t.Fatalf("reviewRoundLimitReached must be true for stale final round: %+v", rv)
		}
	})
}
