package store

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func zeroIntPtr() *int { v := 0; return &v }
func oneIntPtr() *int  { v := 1; return &v }

func openMetricsReviewBoard(t *testing.T, path string) *reviewStoreBoard {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p := domain.Project{
		ID: uuid.NewV4().String(), RootPath: "/test-review", Name: "metrics-proj",
		ReviewMode: domain.ReviewModeRevmux, Version: 1, QueueVersion: 1,
	}
	_, err = s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		snap.Queues[p.ID] = []string{}
		return Result{Status: 201, Body: []byte(`{}`)}, &Event{Action: "seed", ProjectID: p.ID, Timestamp: "2026-12-15T00:00:00Z", Changes: []Change{}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return &reviewStoreBoard{t: t, s: s, projectID: p.ID, baseSHA: strings.Repeat("0", 40)}
}

func assertReviewMetricsRecord(t *testing.T, rec domain.RequestReviewMetricsRecord, wantID string, wantRound, wantCycle int, wantHead string, wantStatus domain.RequestReviewTelemetryStatus, wantSource domain.RequestReviewTelemetrySource, wantDur, wantTok *int64) {
	t.Helper()
	if rec.ReviewID != wantID || rec.Round != wantRound || rec.Cycle != wantCycle || rec.HeadRevision != wantHead {
		t.Fatalf("unexpected identity: got %+v want id=%s round=%d cycle=%d head=%s", rec, wantID, wantRound, wantCycle, wantHead)
	}
	if rec.Telemetry.Status != wantStatus || rec.Telemetry.Source != wantSource {
		t.Fatalf("unexpected telemetry status/source: got %s/%s want %s/%s (%+v)", rec.Telemetry.Status, rec.Telemetry.Source, wantStatus, wantSource, rec.Telemetry)
	}
	assertNullInt64Eq(t, "duration_ms", rec.Telemetry.DurationMS, wantDur)
	assertNullInt64Eq(t, "tokens", rec.Telemetry.Tokens, wantTok)
}

func assertNullInt64Eq(t *testing.T, name string, got, want *int64) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("%s = %d, want nil", name, *got)
		}
		return
	}
	if got == nil || *got != *want {
		t.Fatalf("%s = %v, want %d", name, got, *want)
	}
}

var overviewV21Indexes = []string{
	"work_requests_open_row", "work_requests_open_project", "work_requests_in_progress_row",
	"work_requests_done_row", "request_decisions_open", "acp_assignments_active_phase",
}

func assertOverviewIndexes(t *testing.T, db *sql.DB, want bool) {
	t.Helper()
	for _, name := range overviewV21Indexes {
		var exists bool
		err := db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name=?)", name).Scan(&exists)
		if err != nil || exists != want {
			t.Fatalf("index %s present=%t, want %t, err=%v", name, exists, want, err)
		}
	}
}

func assertBrokenV21Rollback(t *testing.T, path string) {
	t.Helper()
	orig := requestReviewMetricsSchema
	requestReviewMetricsSchema = orig + "\nTHIS IS AN INJECTED V21 ERROR;"
	bad, err := Open(t.Context(), path)
	requestReviewMetricsSchema = orig
	if err == nil {
		_ = bad.Close()
		t.Fatal("broken v21 migration succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ver, hasMetrics int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 20 {
		t.Fatalf("version=%d err=%v, want 20", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_review_metrics'").Scan(&hasMetrics); err != nil || hasMetrics != 0 {
		t.Fatalf("partial request_review_metrics table left behind: count=%d err=%v", hasMetrics, err)
	}
	assertOverviewIndexes(t, db, false)
}

func TestRequestReviewMetricsMigrationV20ToV21AndLegacyUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v20.sqlite")
	b := openMetricsReviewBoard(t, path)
	reqID := b.startWithReadyWorkspace()
	sha1 := strings.Repeat("1", 40)
	card := b.addDoneCard(reqID, sha1)
	legacyRV := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	c1 := mustClaimReview(t, b.s, b.projectID, 3)
	mustFinishReview(t, b.s, c1, ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    oneIntPtr(),
		GatingCount: 1,
		Sources:     cleanSources(),
		Findings:    []domain.RequestReviewFinding{{ID: "f1", Severity: "major", Title: "legacy finding"}},
	}, 3)
	for _, name := range overviewV21Indexes {
		if _, err := b.s.db.ExecContext(t.Context(), "DROP INDEX "+name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.s.db.ExecContext(t.Context(), "DROP TABLE request_review_metrics; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=20;"); err != nil {
		t.Fatal(err)
	}
	if err := b.s.Close(); err != nil {
		t.Fatal(err)
	}

	assertBrokenV21Rollback(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	assertOverviewIndexes(t, upgraded.db, true)
	recs, err := upgraded.ListRequestReviewMetrics(t.Context(), reqID)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ListRequestReviewMetrics: recs=%+v err=%v", recs, err)
	}
	assertReviewMetricsRecord(t, recs[0], legacyRV.ID, 1, 1, sha1, domain.RequestReviewTelemetryUnknown, domain.RequestReviewTelemetrySourceNone, nil, nil)
	if recs[0].Telemetry.RecordedAt != nil {
		t.Fatalf("expected nil recorded_at for legacy row, got %+v", recs[0].Telemetry)
	}

	b.s = upgraded
	sha2 := strings.Repeat("2", 40)
	b.reworkAndAccept(reqID, card, sha2, "fix")
	r2 := decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v2"}))
	c2 := mustClaimReview(t, upgraded, b.projectID, 3)
	mustFinishReview(t, upgraded, c2, ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   zeroIntPtr(),
		GatePassed: true,
		Sources:    cleanSources(),
		Telemetry: &domain.RequestReviewTelemetry{
			Status:     domain.RequestReviewTelemetryComplete,
			Source:     domain.RequestReviewTelemetrySourceReportAndManifest,
			DurationMS: int64Ptr(4500),
			Tokens:     int64Ptr(19000),
		},
	}, 3)
	recs, err = upgraded.ListRequestReviewMetrics(t.Context(), reqID)
	if err != nil || len(recs) != 2 {
		t.Fatalf("expected 2 rounds after upgrade, got %+v %v", recs, err)
	}
	assertReviewMetricsRecord(t, recs[0], legacyRV.ID, 1, 1, sha1, domain.RequestReviewTelemetryUnknown, domain.RequestReviewTelemetrySourceNone, nil, nil)
	assertReviewMetricsRecord(t, recs[1], r2.ID, 2, 1, sha2, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReportAndManifest, int64Ptr(4500), int64Ptr(19000))
}

func assertReviewsWireUntouched(t *testing.T, s *Store, reqID string) {
	t.Helper()
	rawReviews, err := s.ReadRequest(t.Context(), RequestTarget{Action: "reviews", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	page := rawReviews.(RequestPage)
	for _, item := range page.Items {
		var obj map[string]any
		if err := json.Unmarshal(item, &obj); err != nil {
			t.Fatal(err)
		}
		if _, has := obj["telemetry"]; has {
			t.Fatalf("request_reviews wire record must not expose telemetry field: %s", item)
		}
	}
}

func seedFourReviewTelemetryRounds(t *testing.T, b *reviewStoreBoard, reqID string) (r1, r2, r3, r4 domain.RequestReview) {
	t.Helper()
	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)
	card := b.addDoneCard(reqID, sha1)

	r1 = decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "v1"}))
	pendingRec, err := b.s.RequestReviewMetrics(t.Context(), reqID, r1.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertReviewMetricsRecord(t, pendingRec, r1.ID, 1, 1, sha1, domain.RequestReviewTelemetryUnknown, domain.RequestReviewTelemetrySourceNone, nil, nil)
	c1 := mustClaimReview(t, b.s, b.projectID, 5)
	finish1 := ReviewFinish{
		State:       domain.RequestReviewFailed,
		ExitCode:    oneIntPtr(),
		GatingCount: 1,
		Sources:     cleanSources(),
		Findings:    []domain.RequestReviewFinding{{ID: "f1", Severity: "major", Title: "defect"}},
		Telemetry: &domain.RequestReviewTelemetry{
			Status:           domain.RequestReviewTelemetryComplete,
			Source:           domain.RequestReviewTelemetrySourceReport,
			DurationMS:       int64Ptr(1500),
			Tokens:           int64Ptr(0),
			RevmuxStartedAt:  strPtr("2026-12-15T10:00:00Z"),
			RevmuxFinishedAt: strPtr("2026-12-15T10:00:01.5Z"),
		},
	}
	mustFinishReview(t, b.s, c1, finish1, 5)
	if _, err := b.s.FinishReview(t.Context(), c1, finish1, 5); err != ErrReviewClaimMismatch {
		t.Fatalf("expected ErrReviewClaimMismatch on replay, got %v", err)
	}

	card = b.reworkAndAccept(reqID, card, sha2, "fix1")
	r2 = decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v2"}))
	c2 := mustClaimReview(t, b.s, b.projectID, 5)
	mustFinishReview(t, b.s, c2, ReviewFinish{
		State:    domain.RequestReviewDegraded,
		ExitCode: zeroIntPtr(),
		Sources:  &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"adversarial"}},
		Telemetry: &domain.RequestReviewTelemetry{
			Status:     domain.RequestReviewTelemetryComplete,
			Source:     domain.RequestReviewTelemetrySourceManifest,
			DurationMS: int64Ptr(2200),
			Tokens:     int64Ptr(9000),
		},
	}, 5)

	r3 = decodeReview(t, b.mutate(reqID, domain.Coordinator, "", "request-review", RequestInput{Revision: sha2, Verification: "v2", RetryOf: r2.ID}))
	c3 := mustClaimReview(t, b.s, b.projectID, 5)
	mustFinishReview(t, b.s, c3, ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   zeroIntPtr(),
		GatePassed: true,
		Sources:    cleanSources(),
		Telemetry: &domain.RequestReviewTelemetry{
			Status:     domain.RequestReviewTelemetryPartial,
			Source:     domain.RequestReviewTelemetrySourceReport,
			DurationMS: int64Ptr(3300),
			Tokens:     nil,
		},
	}, 5)

	b.reworkAndAccept(reqID, card, sha3, "polish")
	res4, err := b.s.MutateRequestVerified(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "request-review"}, uuid.NewV4().String(), RequestInput{Revision: sha3, Verification: "v3"}, &RequestCommitGuard{ReviewPolicy: &ReviewPolicy{MaxRounds: 5}})
	if err != nil {
		t.Fatalf("request-review round 4 failed: %v", err)
	}
	r4 = decodeReview(t, res4)
	c4 := mustClaimReview(t, b.s, b.projectID, 5)
	done4 := mustFinishReview(t, b.s, c4, ReviewFinish{
		State:      domain.RequestReviewPassed,
		ExitCode:   zeroIntPtr(),
		GatePassed: true,
		Sources:    cleanSources(),
		Telemetry: &domain.RequestReviewTelemetry{
			Status:     domain.RequestReviewTelemetryComplete,
			Source:     domain.RequestReviewTelemetrySourceManifest,
			DurationMS: int64Ptr(4000),
			Tokens:     int64Ptr(-10),
		},
	}, 5)
	if done4.State != domain.RequestReviewPassed || !done4.GatePassed {
		t.Fatalf("corrupt telemetry changed verdict: %+v", done4)
	}
	return r1, r2, r3, r4
}

func TestRequestReviewMetricsZeroPartialCorruptRestartAndNoDuplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.sqlite")
	b := openMetricsReviewBoard(t, path)
	reqID := b.startWithReadyWorkspace()
	r1, r2, r3, r4 := seedFourReviewTelemetryRounds(t, b, reqID)

	reqInterrupted := b.startWithReadyWorkspace()
	sha1 := strings.Repeat("a", 40)
	b.addDoneCard(reqInterrupted, sha1)
	rInt := decodeReview(t, b.mutate(reqInterrupted, domain.Coordinator, "", "request-review", RequestInput{Revision: sha1, Verification: "vi"}))
	_ = mustClaimReview(t, b.s, b.projectID, 5)
	if err := b.s.RecoverReviews(t.Context()); err != nil {
		t.Fatal(err)
	}

	assertReviewsWireUntouched(t, b.s, reqID)
	if err := b.s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	var rowCount int
	if err := reopened.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_review_metrics WHERE request_id=?", reqID).Scan(&rowCount); err != nil || rowCount != 4 {
		t.Fatalf("expected 4 metric rows without duplicates, got count=%d err=%v", rowCount, err)
	}
	recs, err := reopened.ListRequestReviewMetrics(t.Context(), reqID)
	if err != nil || len(recs) != 4 {
		t.Fatalf("ListRequestReviewMetrics after restart: %+v %v", recs, err)
	}
	assertReviewMetricsRecord(t, recs[0], r1.ID, 1, 1, r1.HeadRevision, domain.RequestReviewTelemetryComplete, domain.RequestReviewTelemetrySourceReport, int64Ptr(1500), int64Ptr(0))
	assertReviewMetricsRecord(t, recs[1], r2.ID, 2, 1, r2.HeadRevision, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceManifest, int64Ptr(2200), int64Ptr(9000))
	assertReviewMetricsRecord(t, recs[2], r3.ID, 3, 1, r3.HeadRevision, domain.RequestReviewTelemetryPartial, domain.RequestReviewTelemetrySourceReport, int64Ptr(3300), nil)
	assertReviewMetricsRecord(t, recs[3], r4.ID, 4, 2, r4.HeadRevision, domain.RequestReviewTelemetryUnavailable, domain.RequestReviewTelemetrySourceNone, nil, nil)

	intRec, err := reopened.RequestReviewMetrics(t.Context(), reqInterrupted, rInt.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertReviewMetricsRecord(t, intRec, rInt.ID, 1, 1, sha1, domain.RequestReviewTelemetryUnknown, domain.RequestReviewTelemetrySourceNone, nil, nil)

	if _, err := reopened.ListRequestReviewMetrics(t.Context(), "not-a-uuid"); err == nil {
		t.Fatal("expected invalid UUID error")
	}
	if _, err := reopened.ListRequestReviewMetrics(t.Context(), uuid.NewV4().String()); err == nil {
		t.Fatal("expected not_found error for missing request")
	}
}
