package store

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestExternalClosureDoesNotMaterializeLateCallbacks(t *testing.T) {
	b := board(t)
	reqID, in := prepareExternalClosure(t, b)
	b.act(reqID, domain.Coordinator, "", "ask", RequestInput{
		Question: "Continue the original plan?", Options: []string{"yes", "no"}, Recommendation: "no", Scope: "request",
	})
	if _, err := b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in); err != nil {
		t.Fatal(err)
	}

	mustPutCallbackBinding(t, b.Store, reqID, uuid.NewV4().String(), nil)
	page, err := b.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID})
	if err != nil || len(page.Callbacks) != 0 {
		t.Fatalf("late binding materialized callbacks for externally closed request: %+v, %v", page, err)
	}
}

func TestCloseExternalRequestArchiveGuardAndReceiptReplay(t *testing.T) {
	t.Run("fresh closure conflicts", func(t *testing.T) {
		b := board(t)
		reqID, in := prepareExternalClosure(t, b)
		b.sql("UPDATE projects SET archived=1 WHERE id=?", b.project)
		receiptCount := countRows(t, b.Store, "mutation_receipts")

		_, err := b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in)
		assertDomainErrorCode(t, err, "conflict")
		if got := countRows(t, b.Store, "mutation_receipts"); got != receiptCount {
			t.Fatalf("rejected closure changed receipt count from %d to %d", receiptCount, got)
		}
		events, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
		if err != nil || len(events.Events) != 1 || events.Events[0].Kind != domain.RequestEventWorkBlocked {
			t.Fatalf("rejected closure changed events: %+v, %v", events, err)
		}
		out, err := b.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
		req, ok := out.(domain.Request)
		if err != nil || !ok || req.State != "in_progress" || req.ExternalClosure != nil {
			t.Fatalf("rejected closure changed the request: %+v, %v", out, err)
		}
	})

	t.Run("committed receipt still replays", func(t *testing.T) {
		b := board(t)
		reqID, in := prepareExternalClosure(t, b)
		key := uuid.NewV4().String()
		first, err := b.CloseExternalRequest(t.Context(), reqID, key, in)
		if err != nil {
			t.Fatal(err)
		}
		b.sql("UPDATE projects SET archived=1 WHERE id=?", b.project)

		in.Reason = " \t" + in.Reason + "\n"
		replay, err := b.CloseExternalRequest(t.Context(), reqID, key, in)
		if err != nil || first.Status != replay.Status || !bytes.Equal(first.Body, replay.Body) {
			t.Fatalf("archived request did not replay the committed receipt: %+v, %v", replay, err)
		}
		events, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
		if err != nil || len(events.Events) != 2 || events.Events[1].Kind != domain.RequestEventClosedExternal {
			t.Fatalf("replay changed events: %+v, %v", events, err)
		}
	})
}

func TestCloseExternalRequestFencesOwnerWake(t *testing.T) {
	for _, first := range []string{"wake", "close", "simultaneous"} {
		t.Run(first+"_first", func(t *testing.T) {
			b := board(t)
			reqID, in := prepareExternalClosure(t, b)
			wake := func() error {
				_, err := b.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID},
					uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "Resume work"})
				return err
			}
			closeRequest := func() error {
				_, err := b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in)
				return err
			}
			switch first {
			case "wake":
				if err := wake(); err != nil {
					t.Fatal(err)
				}
				assertDomainErrorCode(t, closeRequest(), "conflict")
				b.start(reqID, domain.Coordinator)
			case "close":
				if err := closeRequest(); err != nil {
					t.Fatal(err)
				}
				assertDomainErrorCode(t, wake(), "conflict")
				b.idle()
			case "simultaneous":
				runExternalClosureWakeRace(t, closeRequest, wake)
			}
		})
	}
}

func TestCloseExternalRequestRejectsSupersededBlock(t *testing.T) {
	b := board(t)
	reqID, in := prepareExternalClosure(t, b)
	b.act(reqID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "Resume work"})
	claim := b.start(reqID, domain.Coordinator)
	if err := b.FinishACP(t.Context(), claim, "blocked again"); err != nil {
		t.Fatal(err)
	}
	events, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	latest := events.Events[len(events.Events)-1]
	if latest.Kind != domain.RequestEventWorkBlocked || latest.EventID == in.BlockEventID {
		t.Fatalf("expected a new block event, got %+v", events.Events)
	}
	_, err = b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in)
	assertDomainErrorCode(t, err, "conflict")
	in.BlockEventID = latest.EventID
	if _, err := b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in); err != nil {
		t.Fatalf("closure against current block: %v", err)
	}
}

func runExternalClosureWakeRace(t *testing.T, closeRequest, wake func() error) {
	t.Helper()
	start := make(chan struct{})
	closed, woke := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		closed <- closeRequest()
	}()
	go func() {
		<-start
		woke <- wake()
	}()
	close(start)
	closeErr, wakeErr := <-closed, <-woke
	switch {
	case closeErr == nil:
		assertDomainErrorCode(t, wakeErr, "conflict")
	case wakeErr == nil:
		assertDomainErrorCode(t, closeErr, "conflict")
	default:
		t.Fatalf("neither concurrent transition committed: close=%v, wake=%v", closeErr, wakeErr)
	}
}

func TestCloseExternalRequestRejectsConcurrentExecutorStates(t *testing.T) {
	for _, phase := range []string{"setup", "running", "pending_review", "running_review"} {
		t.Run(phase, func(t *testing.T) {
			b := board(t)
			reqID, in := prepareExternalClosure(t, b)
			if phase == "setup" || phase == "running" {
				if _, err := b.db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,phase)
 VALUES(?,?,?) ON CONFLICT(request_id,participant) DO UPDATE SET phase=excluded.phase`,
					reqID, "another-participant", phase); err != nil {
					t.Fatal(err)
				}
			} else {
				seedReviewForExternalClosure(t, b, reqID, strings.TrimSuffix(phase, "_review"))
			}
			_, err := b.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in)
			assertDomainErrorCode(t, err, "conflict")
			events, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
			if err != nil || len(events.Events) != 1 || events.Events[0].Kind != domain.RequestEventWorkBlocked {
				t.Fatalf("rejected closure changed events: %+v, %v", events, err)
			}
		})
	}
}

func TestExternalClosureMigratesEventHistoryAndEndsWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "migration.sqlite")
	original, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	project, _ := seed(t, original)
	b := workBoard{t, original, project.ID}
	now := time.Now().UTC().Add(time.Minute)
	b.acpClock = func() time.Time { return now }
	reqID, in := prepareExternalClosure(t, b)
	b.act(reqID, domain.Coordinator, "", "ask", RequestInput{
		Question: "Continue the original plan?", Options: []string{"yes", "no"}, Recommendation: "no", Scope: "request",
	})
	before, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the old constraint and reserve a sequence above the last event.
	legacySchema := strings.Replace(requestEventsSchema, ",'request_closed_external'", "", 1)
	const high = 200
	if _, err := b.db.ExecContext(t.Context(), `
ALTER TABLE request_events RENAME TO events_fixture;
DROP INDEX request_events_request_seq;
DROP INDEX request_events_project_seq;
`+legacySchema+`
INSERT INTO request_events SELECT * FROM events_fixture;
DROP TABLE events_fixture;
UPDATE sqlite_sequence SET seq=? WHERE name='request_events';
DROP TABLE legacy_request_epic_keys;
PRAGMA user_version=28;`, high); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	s.acpClock = func() time.Time { return now.Add(time.Minute) }
	if _, err := s.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), in); err != nil {
		t.Fatal(err)
	}
	after, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID, InstanceID: before.InstanceID})
	if err != nil || len(after.Events) != len(before.Events)+1 || !reflect.DeepEqual(after.Events[:len(before.Events)], before.Events) ||
		after.NextAfter != high+1 || after.Events[len(before.Events)].Kind != domain.RequestEventClosedExternal {
		t.Fatalf("event history after migration: %+v, %v", after, err)
	}
	assertExternalClosureSettlesMetrics(t, s, reqID, now.Add(time.Hour))
}

func assertExternalClosureSettlesMetrics(t *testing.T, s *Store, reqID string, asOf time.Time) {
	t.Helper()
	metrics, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil || metrics.Flow.State != domain.RequestClosedExternal || metrics.Flow.CompletedAt != nil ||
		metrics.Live.Counts.BlockedAssignments != 0 || metrics.Live.Counts.OpenCards.Total != 0 ||
		metrics.Live.Counts.WaitingForOwnerDecisions != 0 || metrics.Autonomy.OwnerDecisionsAsked != 1 ||
		metrics.Autonomy.OwnerDecisionsAnswered != 0 || metrics.Autonomy.OwnerDecisionsOpenAtEnd != 0 ||
		metrics.Waits.BlockedMS != time.Minute.Milliseconds() || metrics.Autonomy.CompletedWithoutRecordedOwnerHelp != nil {
		t.Fatalf("metrics after closure: flow=%+v live=%+v waits=%+v err=%v", metrics.Flow, metrics.Live, metrics.Waits, err)
	}
}

func prepareExternalClosure(t *testing.T, b workBoard) (string, CloseExternalRequestInput) {
	t.Helper()
	reqID := seedBlockedRequestForExternalCompletion(t, b)
	events, err := b.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil || len(events.Events) != 1 || events.Events[0].Kind != domain.RequestEventWorkBlocked {
		t.Fatalf("blocked fixture has events %+v, %v", events, err)
	}
	revision := strings.Repeat("a", 40)
	if _, err := b.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: revision}); err != nil {
		t.Fatal(err)
	}
	return reqID, CloseExternalRequestInput{Reason: "Resolved externally", Revision: revision, BlockEventID: events.Events[0].EventID}
}

func seedReviewForExternalClosure(t *testing.T, b workBoard, reqID, state string) {
	t.Helper()
	if _, err := b.db.ExecContext(t.Context(), `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record)
 VALUES(?,?,1,1,'test','test','hybrid',?,'','','[]','test','{}')`, uuid.NewV4().String(), reqID, state); err != nil {
		t.Fatal(err)
	}
}
