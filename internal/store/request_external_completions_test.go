package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func decodeExternalCompletion(t *testing.T, body []byte) domain.ExternalCompletion {
	t.Helper()
	var rec domain.ExternalCompletion
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("decode external completion: %v (%s)", err, string(body))
	}
	return rec
}

func assertBrokenV23Rollback(t *testing.T, path string) {
	t.Helper()
	orig := requestExternalCompletionsSchema
	requestExternalCompletionsSchema = orig + "\nTHIS IS AN INJECTED V23 ERROR;"
	bad, err := Open(t.Context(), path)
	requestExternalCompletionsSchema = orig
	if err == nil {
		_ = bad.Close()
		t.Fatal("broken v23 migration succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ver, hasTable int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != 22 {
		t.Fatalf("rolled back version=%d err=%v, want 22", ver, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_external_completions'").Scan(&hasTable); err != nil || hasTable != 0 {
		t.Fatalf("partial table left behind: count=%d err=%v", hasTable, err)
	}
}

func TestRequestExternalCompletionMigrationV22ToV23(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v22.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	b := workBoard{t, s, p.ID}
	reqID := b.create()
	claim := b.start(reqID, domain.Coordinator)
	b.act(reqID, domain.Coordinator, "", "start", RequestInput{})
	if err := s.FinishACP(t.Context(), claim, "revmux limit exhausted"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE request_external_completions; DROP TABLE legacy_request_epic_keys; PRAGMA user_version=22;"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	assertBrokenV23Rollback(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upgraded.Close() }()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", ver, schemaVersion, err)
	}
	rep, err := upgraded.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	if rep.ExternalCompletion != nil || rep.Live.Counts.BlockedAssignments != 1 || rep.Flow.State != "in_progress" {
		t.Fatalf("existing blocked request altered by v23 migration: ext=%+v live=%+v flow=%+v", rep.ExternalCompletion, rep.Live.Counts, rep.Flow)
	}
}

func seedBlockedRequestForExternalCompletion(t *testing.T, b workBoard) string {
	t.Helper()
	reqID := b.create()
	claim := b.start(reqID, domain.Coordinator)
	b.act(reqID, domain.Coordinator, "", "start", RequestInput{})
	b.act(reqID, domain.Coordinator, "", "add-card", RequestInput{Title: "Blocked card"})
	if err := b.FinishACP(t.Context(), claim, "manual follow-up needed"); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func assertExternalCompletionValidationErrors(t *testing.T, s *Store, reqID, sha1 string) {
	t.Helper()
	_, err := s.RecordExternalCompletion(t.Context(), "not-a-uuid", uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1})
	assertDomainErrorCode(t, err, "invalid_request")
	_, err = s.RecordExternalCompletion(t.Context(), reqID, "not-a-uuid", RecordExternalCompletionInput{Revision: sha1})
	assertDomainErrorCode(t, err, "invalid_request")
	for _, badRev := range []string{"", "abc1234", strings.Repeat("A", 40), strings.Repeat("z", 40), strings.Repeat("a", 41)} {
		_, err = s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: badRev})
		assertDomainErrorCode(t, err, "invalid_request")
	}
	for _, badSrc := range []string{"", "owner", "bot", "HUMAN"} {
		_, err = s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{
			Revision:         sha1,
			AssistanceSource: strPtr(badSrc),
		})
		assertDomainErrorCode(t, err, "invalid_request")
	}
	_, err = s.RecordExternalCompletion(t.Context(), uuid.NewV4().String(), uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1})
	assertDomainErrorCode(t, err, "not_found")
}

func mustCountRequestSideEffects(t *testing.T, s *Store, reqID string) (events, channel int) {
	t.Helper()
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_events WHERE request_id=?", reqID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel WHERE request_id=?", reqID).Scan(&channel); err != nil {
		t.Fatal(err)
	}
	return events, channel
}

func assertExternalCompletionRecordFields(t *testing.T, rec domain.ExternalCompletion, reqID, rev string, src domain.ExternalAssistanceSource, recordedAt string) {
	t.Helper()
	want := domain.ExternalCompletion{
		RequestID: reqID,
		Claimed: domain.ExternalCompletionClaimed{
			Revision:         rev,
			AssistanceSource: src,
		},
		Observed: domain.ExternalCompletionObserved{
			RecordedAt:           recordedAt,
			RecordedByCredential: domain.RequestOwner,
		},
	}
	if !reflect.DeepEqual(rec, want) {
		t.Fatalf("external completion mismatch:\ngot:  %+v\nwant: %+v", rec, want)
	}
}

func assertExternalCompletionReplayAndConflicts(t *testing.T, s *Store, reqID, firstKey, sha1, sha1Other string, firstRes Result, firstRec domain.ExternalCompletion) {
	t.Helper()
	replayRes, err := s.RecordExternalCompletion(t.Context(), reqID, firstKey, RecordExternalCompletionInput{Revision: sha1})
	if err != nil || replayRes.Status != http.StatusCreated || string(replayRes.Body) != string(firstRes.Body) {
		t.Fatalf("same-key replay mismatch: status=%d err=%v body=%s", replayRes.Status, err, string(replayRes.Body))
	}
	_, err = s.RecordExternalCompletion(t.Context(), reqID, firstKey, RecordExternalCompletionInput{Revision: sha1Other})
	assertDomainErrorCode(t, err, "conflict")

	repeatRes, err := s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision:         sha1,
		AssistanceSource: strPtr(string(domain.ExternalAssistanceUnknown)),
	})
	if err != nil || repeatRes.Status != http.StatusOK {
		t.Fatalf("identical repeat failed: status=%d err=%v", repeatRes.Status, err)
	}
	if got := decodeExternalCompletion(t, repeatRes.Body); !reflect.DeepEqual(got, firstRec) {
		t.Fatalf("identical repeat changed record:\ngot:  %+v\nwant: %+v", got, firstRec)
	}

	_, err = s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1Other})
	assertDomainErrorCode(t, err, "conflict")
	_, err = s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision:         sha1,
		AssistanceSource: strPtr(string(domain.ExternalAssistanceHuman)),
	})
	assertDomainErrorCode(t, err, "conflict")

	var rowCount int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_external_completions WHERE request_id=?", reqID).Scan(&rowCount); err != nil || rowCount != 1 {
		t.Fatalf("expected 1 external completion row, got count=%d err=%v", rowCount, err)
	}
}

func assertExternalCompletionNonInterference(t *testing.T, b workBoard, reqID string, rec domain.ExternalCompletion, recordedTime, asOf time.Time, baseReq RequestMetricsReport, baseProj ProjectMetricsReport, baseEvents, baseChannel int) {
	t.Helper()
	afterReq, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	if afterReq.ExternalCompletion == nil || !reflect.DeepEqual(*afterReq.ExternalCompletion, rec) {
		t.Fatalf("RequestMetrics external_completion=%+v, want %+v", afterReq.ExternalCompletion, rec)
	}
	afterWithoutExt := afterReq
	afterWithoutExt.ExternalCompletion = nil
	if !reflect.DeepEqual(afterWithoutExt, baseReq) {
		t.Fatalf("RequestMetrics changed existing fields:\nbefore: %+v\nafter:  %+v", baseReq, afterWithoutExt)
	}

	afterProj, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(afterProj, baseProj) {
		t.Fatalf("ProjectMetrics changed:\nbefore: %+v\nafter:  %+v", baseProj, afterProj)
	}

	histBefore, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{
		RequestID: reqID,
		Period:    MetricsPeriod{To: &recordedTime, AsOf: asOf},
	})
	if err != nil || histBefore.ExternalCompletion != nil {
		t.Fatalf("historical window ending at recorded_at leaked external_completion: %+v err=%v", histBefore.ExternalCompletion, err)
	}

	afterEvents, afterChannel := mustCountRequestSideEffects(t, b.Store, reqID)
	if afterEvents != baseEvents || afterChannel != baseChannel {
		t.Fatalf("side effects written: events %d->%d channel %d->%d", baseEvents, afterEvents, baseChannel, afterChannel)
	}
	var coordPhase string
	if err := b.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID, domain.Coordinator).Scan(&coordPhase); err != nil || coordPhase != "blocked" {
		t.Fatalf("coordinator phase=%q err=%v, want blocked", coordPhase, err)
	}
	b.idle()
}

func TestRequestExternalCompletionRecordRepeatConflictAndMetricsInvariants(t *testing.T) {
	b := board(t)
	now := time.Now().UTC().Add(time.Minute)
	b.acpClock = func() time.Time { return now }

	reqID := seedBlockedRequestForExternalCompletion(t, b)
	sha1 := strings.Repeat("a", 40)
	sha1Other := strings.Repeat("b", 40)
	sha256 := strings.Repeat("c", 64)

	assertExternalCompletionValidationErrors(t, b.Store, reqID, sha1)

	asOfCheck := now.Add(10 * time.Minute)
	baseReqMetrics, err := b.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: asOfCheck}})
	if err != nil {
		t.Fatal(err)
	}
	baseProjMetrics, err := b.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: b.project, Period: MetricsPeriod{AsOf: asOfCheck}})
	if err != nil {
		t.Fatal(err)
	}
	if baseReqMetrics.ExternalCompletion != nil || baseReqMetrics.Live.Counts.BlockedAssignments != 1 || baseReqMetrics.Flow.State != "in_progress" {
		t.Fatalf("unexpected baseline blocked state: ext=%+v live=%+v flow=%+v", baseReqMetrics.ExternalCompletion, baseReqMetrics.Live.Counts, baseReqMetrics.Flow)
	}
	baseEvents, baseChannel := mustCountRequestSideEffects(t, b.Store, reqID)

	recordedTime := now.Add(time.Minute)
	now = recordedTime
	firstKey := uuid.NewV4().String()
	res1, err := b.RecordExternalCompletion(t.Context(), reqID, firstKey, RecordExternalCompletionInput{Revision: sha1})
	if err != nil || res1.Status != http.StatusCreated {
		t.Fatalf("first write failed: status=%d err=%v", res1.Status, err)
	}
	rec1 := decodeExternalCompletion(t, res1.Body)
	assertExternalCompletionRecordFields(t, rec1, reqID, sha1, domain.ExternalAssistanceUnknown, recordedTime.Format(time.RFC3339Nano))

	now = recordedTime.Add(5 * time.Minute)
	assertExternalCompletionReplayAndConflicts(t, b.Store, reqID, firstKey, sha1, sha1Other, res1, rec1)
	assertExternalCompletionNonInterference(t, b, reqID, rec1, recordedTime, asOfCheck, baseReqMetrics, baseProjMetrics, baseEvents, baseChannel)

	req2 := b.create()
	res2, err := b.RecordExternalCompletion(t.Context(), req2, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision:         sha256,
		AssistanceSource: strPtr(string(domain.ExternalAssistanceInitiatorAgent)),
	})
	if err != nil || res2.Status != http.StatusCreated {
		t.Fatalf("req2 record failed: status=%d err=%v", res2.Status, err)
	}
	assertExternalCompletionRecordFields(t, decodeExternalCompletion(t, res2.Body), req2, sha256, domain.ExternalAssistanceInitiatorAgent, now.Format(time.RFC3339Nano))

	req3 := b.create()
	res3, err := b.RecordExternalCompletion(t.Context(), req3, uuid.NewV4().String(), RecordExternalCompletionInput{
		Revision:         sha1Other,
		AssistanceSource: strPtr(string(domain.ExternalAssistanceHuman)),
	})
	if err != nil || res3.Status != http.StatusCreated {
		t.Fatalf("req3 record failed: status=%d err=%v", res3.Status, err)
	}
	assertExternalCompletionRecordFields(t, decodeExternalCompletion(t, res3.Body), req3, sha1Other, domain.ExternalAssistanceHuman, now.Format(time.RFC3339Nano))
}

func TestRecordExternalCompletionRejectsUnknownProtocolPreservingReplay(t *testing.T) {
	b := board(t)
	sha1 := strings.Repeat("a", 40)

	// 1) Request with already-recorded completion preserves receipt replay after protocol change.
	reqReplay := b.create()
	key1 := uuid.NewV4().String()
	res1, err := b.RecordExternalCompletion(t.Context(), reqReplay, key1, RecordExternalCompletionInput{Revision: sha1})
	if err != nil || res1.Status != http.StatusCreated {
		t.Fatalf("seed external completion: status=%d err=%v", res1.Status, err)
	}
	setStoreRequestProtocol(t, b.Store, reqReplay, "review_flow_v2")
	replay, err := b.RecordExternalCompletion(t.Context(), reqReplay, key1, RecordExternalCompletionInput{Revision: sha1})
	if err != nil || replay.Status != res1.Status || string(replay.Body) != string(res1.Body) {
		t.Fatalf("expected receipt replay on unknown protocol, got status=%d body=%s err=%v", replay.Status, replay.Body, err)
	}
	// A new idempotency key on the unsupported-protocol request must fail closed with 409.
	if _, err := b.RecordExternalCompletion(t.Context(), reqReplay, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1}); err == nil {
		t.Fatal("expected conflict for new key on unknown protocol request")
	} else {
		var derr *domain.Error
		if !errors.As(err, &derr) || derr.Code != "conflict" {
			t.Fatalf("expected conflict error, got %v", err)
		}
	}

	// 2) Fresh unsupported-protocol request rejects new external completion and persists nothing.
	reqFresh := b.create()
	setStoreRequestProtocol(t, b.Store, reqFresh, "review_flow_v2")
	_, err = b.RecordExternalCompletion(t.Context(), reqFresh, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1})
	var derr *domain.Error
	if !errors.As(err, &derr) || derr.Code != "conflict" {
		t.Fatalf("expected conflict for unknown protocol fresh request, got %v", err)
	}
	var count int
	if err := b.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_external_completions WHERE request_id=?", reqFresh).Scan(&count); err != nil || count != 0 {
		t.Fatalf("expected 0 external completions recorded, got %d err=%v", count, err)
	}
}
