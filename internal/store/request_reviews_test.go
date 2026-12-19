package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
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
		snap.Queues[p.ID] = []string{}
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
	b.startReadyRequest(req.ID, nil)
	return req.ID
}

func (b *reviewStoreBoard) startReadyRequest(id string, epicVersion *int64) {
	b.t.Helper()
	b.mutate(id, domain.Coordinator, "", "start", RequestInput{ExpectedEpicVersion: epicVersion})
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
	return b.addDoneCardForVersion(reqID, sha, nil)
}

func (b *reviewStoreBoard) addDoneCardForVersion(reqID, sha string, epicVersion *int64) domain.RequestCard {
	b.t.Helper()
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, "", "add-card", RequestInput{ExpectedEpicVersion: epicVersion, Title: "card"}).Body, &card); err != nil {
		b.t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{ExpectedEpicVersion: epicVersion, State: "development", ExpectedVersion: 1})
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{ExpectedEpicVersion: epicVersion, State: "review", ExpectedVersion: 2, Revision: sha})
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{ExpectedEpicVersion: epicVersion, State: "done", ExpectedVersion: 3, Reason: "checked"}).Body, &card); err != nil {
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
	b.mutateExpectErr(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version, Reason: "rework"}, "conflict")
	if a, err := b.s.ClaimACP(t.Context(), b.projectID); err != nil || a != nil {
		t.Fatalf("expected ClaimACP blocked while review running, got %+v %v", a, err)
	}
}

func (b *reviewStoreBoard) reworkAndAccept(reqID string, card domain.RequestCard, newSHA, reason string) domain.RequestCard {
	b.t.Helper()
	var moved domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "development", ExpectedVersion: card.Version, Reason: reason}).Body, &moved); err != nil {
		b.t.Fatal(err)
	}
	b.mutate(reqID, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: moved.Version, Revision: newSHA})
	if err := json.Unmarshal(b.mutate(reqID, domain.Coordinator, card.ID, "move", RequestInput{State: "done", ExpectedVersion: moved.Version + 1, Reason: "re-accepted"}).Body, &card); err != nil {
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
