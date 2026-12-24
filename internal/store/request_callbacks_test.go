package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func mustMutateCallbackRequest[T any](t *testing.T, s *Store, target RequestTarget, in RequestInput) T {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("MutateRequest(%s): %v", target.Action, err)
	}
	var out T
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustPutCallbackBinding(t *testing.T, s *Store, reqID, convID string, expectedVer *int64) domain.CallbackBinding {
	t.Helper()
	res, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client:          domain.CallbackClientCodex,
		ConversationID:  convID,
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("PutCallbackBinding: %v", err)
	}
	var b domain.CallbackBinding
	if err := json.Unmarshal(res.Body, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func mustClaimCallback(t *testing.T, s *Store, c domain.RequestCallback, receiverID string) domain.CallbackClaimResult {
	t.Helper()
	res, err := s.ClaimCallback(t.Context(), c.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: c.Version,
		BindingID:       c.BindingID,
		ConversationID:  c.ConversationID,
		ReceiverID:      receiverID,
	})
	if err != nil {
		t.Fatalf("ClaimCallback: %v", err)
	}
	var out domain.CallbackClaimResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustRecordCallbackAttempt(t *testing.T, s *Store, cbID, attemptID string, in RecordCallbackAttemptInput) domain.CallbackClaimResult {
	t.Helper()
	res, err := s.RecordCallbackAttempt(t.Context(), cbID, attemptID, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("RecordCallbackAttempt: %v", err)
	}
	var out domain.CallbackClaimResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRequestCallbacksV18UpgradePreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v18.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	proj, _ := seed(t, s)
	req := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Preserve v18 data",
	})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate v18, before either half of the v19 migration existed.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE request_callback_attempts",
		"DROP TABLE request_callbacks",
		"DROP TABLE request_callback_bindings",
		"DROP TABLE request_delivery_attempts",
		"DROP TABLE request_deliveries",
		"DROP TABLE request_delivery_policies",
		"DROP TABLE project_delivery_policies",
		"DROP TABLE legacy_request_epic_keys",
		"PRAGMA user_version=18",
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade v18 -> v19: %v", err)
	}
	defer func() { _ = upgraded.Close() }()

	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d want %d err=%v", ver, schemaVersion, err)
	}
	b := mustPutCallbackBinding(t, upgraded, req.ID, uuid.NewV4().String(), nil)
	if b.Status != domain.CallbackBindingActive || b.Version != 1 {
		t.Fatalf("unexpected binding after upgrade: %+v", b)
	}
}

func assertInvalidCallbackBinds(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client:         "agterm",
		ConversationID: uuid.NewV4().String(),
	}); err == nil {
		t.Fatal("expected agterm to be rejected as callback client")
	}
	for _, bad := range []string{"latest", "active", "12345", uuid.Nil().String(), ""} {
		if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
			Client:         domain.CallbackClientCodex,
			ConversationID: bad,
		}); err == nil {
			t.Fatalf("expected invalid conversation_id %q to fail", bad)
		}
	}
}

func assertCallbackTimingComplete(t *testing.T, s *Store, cbID string) {
	t.Helper()
	detail, err := s.GetCallbackPage(t.Context(), cbID, CallbackDetailQuery{})
	if err != nil {
		t.Fatalf("GetCallbackPage: %v", err)
	}
	tm := detail.Timing
	if len(detail.Attempts) != 1 || tm.EventToSavedMs == nil || tm.EventToAcceptedMs == nil ||
		tm.EventToProcessingMs == nil || tm.EventToRepliedMs == nil ||
		tm.AcceptedToProcessMs == nil || tm.ProcessToRepliedMs == nil ||
		tm.AcceptedToRepliedMs == nil {
		t.Fatalf("unexpected detail/timing: %+v", detail)
	}
}

func assertAckAndConfirmReply(t *testing.T, s *Store, accepted domain.RequestCallback) {
	t.Helper()
	// Stage 2: Explicit initiator ack (accepted -> processing) with idempotent replay on lost response.
	ackKey := uuid.NewV4().String()
	ackIn := AckCallbackInput{ExpectedVersion: accepted.Version}
	ackRes, err := s.AckCallbackProcessing(t.Context(), accepted.ID, ackKey, ackIn)
	if err != nil {
		t.Fatalf("AckCallbackProcessing: %v", err)
	}
	ackReplay, err := s.AckCallbackProcessing(t.Context(), accepted.ID, ackKey, ackIn)
	if err != nil || !reflect.DeepEqual(ackRes, ackReplay) {
		t.Fatalf("ack replay mismatch: err=%v", err)
	}
	var processing domain.RequestCallback
	if err := json.Unmarshal(ackRes.Body, &processing); err != nil {
		t.Fatal(err)
	}
	if processing.State != domain.CallbackStateProcessing || processing.ProcessingConfirmedAt == nil || processing.RepliedAt != nil {
		t.Fatalf("expected processing state without replied_at: %+v", processing)
	}
	if _, err := s.AckCallbackProcessing(t.Context(), accepted.ID, uuid.NewV4().String(), AckCallbackInput{ExpectedVersion: processing.Version}); err == nil {
		t.Fatal("expected second ack with new key to conflict")
	}

	// Stage 3: Explicit initiator confirm-reply (processing -> replied) with idempotent replay.
	repKey := uuid.NewV4().String()
	repIn := ConfirmCallbackReplyInput{ExpectedVersion: processing.Version}
	repRes, err := s.ConfirmCallbackReply(t.Context(), accepted.ID, repKey, repIn)
	if err != nil {
		t.Fatalf("ConfirmCallbackReply: %v", err)
	}
	repReplay, err := s.ConfirmCallbackReply(t.Context(), accepted.ID, repKey, repIn)
	if err != nil || !reflect.DeepEqual(repRes, repReplay) {
		t.Fatalf("confirm-reply replay mismatch: err=%v", err)
	}
	var replied domain.RequestCallback
	if err := json.Unmarshal(repRes.Body, &replied); err != nil {
		t.Fatal(err)
	}
	if replied.State != domain.CallbackStateReplied || replied.RepliedAt == nil {
		t.Fatalf("expected replied state with replied_at: %+v", replied)
	}
	if _, err := s.ConfirmCallbackReply(t.Context(), accepted.ID, uuid.NewV4().String(), ConfirmCallbackReplyInput{ExpectedVersion: replied.Version}); err == nil {
		t.Fatal("expected duplicate confirm-reply to fail")
	}
}

func TestRequestCallbacksMilestonesTimingAndDuplicateProtection(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "callbacks.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	req := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Decision callback milestones",
	})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{})

	assertInvalidCallbackBinds(t, s, req.ID)

	convID := uuid.NewV4().String()
	binding := mustPutCallbackBinding(t, s, req.ID, convID, nil)

	dec := mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{
		Question:       "Choose format",
		Scope:          "cli",
		Options:        []string{"json", "text"},
		Recommendation: "json",
	})

	page, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(page.Callbacks) != 1 {
		t.Fatalf("expected 1 callback, got %+v err=%v", page, err)
	}
	cb := page.Callbacks[0]
	if cb.Kind != domain.CallbackKindDecisionRequested || cb.DecisionID != dec.ID || cb.EventID == "" || cb.EventSeq < 1 || cb.EventCreatedAt == "" {
		t.Fatalf("unexpected callback metadata: %+v", cb)
	}
	if cb.AcceptedAt != nil || cb.ProcessingConfirmedAt != nil || cb.RepliedAt != nil {
		t.Fatalf("pending callback must not have milestone timestamps: %+v", cb)
	}

	// Stage 1: Claim -> Dispatch -> Accepted (proves client accepted only, NOT processing or reply).
	claimed := mustClaimCallback(t, s, cb, "recv-1")
	accepted := mustRecordCallbackAttempt(t, s, cb.ID, claimed.Attempt.ID, RecordCallbackAttemptInput{
		Outcome:   domain.CallbackAttemptAccepted,
		ClientRef: "turn_01abc",
	})
	if accepted.Callback.State != domain.CallbackStateAccepted || accepted.Callback.AcceptedAt == nil || accepted.Callback.ClientRef != "turn_01abc" {
		t.Fatalf("expected accepted state with accepted_at and client_ref: %+v", accepted.Callback)
	}
	if accepted.Callback.ProcessingConfirmedAt != nil || accepted.Callback.RepliedAt != nil {
		t.Fatalf("accepted must NOT populate processing or replied timestamps: %+v", accepted.Callback)
	}

	assertAckAndConfirmReply(t, s, accepted.Callback)
	assertCallbackTimingComplete(t, s, cb.ID)

	// Rebinding to the same conversation after replied does NOT duplicate the callback.
	same := mustPutCallbackBinding(t, s, req.ID, convID, &binding.Version)
	if same.ID != binding.ID {
		t.Fatalf("expected idempotent same-target bind")
	}
	all, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req.ID})
	if err != nil || len(all.Callbacks) != 1 {
		t.Fatalf("expected no duplicate callback, got %d err=%v", len(all.Callbacks), err)
	}
}

func TestRequestCallbacksRecoveryReservationAndLateBinding(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "recover.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	req1 := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Request 1",
	})
	req2 := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Request 2",
	})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: req1.ID, Actor: domain.Coordinator}, RequestInput{})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: req2.ID, Actor: domain.Coordinator}, RequestInput{})

	// Late bind on req1 after ask materializes open decision once.
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req1.ID, Actor: domain.Coordinator}, RequestInput{
		Question:       "Late bind choice",
		Scope:          "api",
		Options:        []string{"a", "b"},
		Recommendation: "a",
	})
	convID := uuid.NewV4().String()
	b1 := mustPutCallbackBinding(t, s, req1.ID, convID, nil)
	mustPutCallbackBinding(t, s, req2.ID, convID, nil)
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req2.ID, Actor: domain.Coordinator}, RequestInput{
		Question:       "Second request choice",
		Scope:          "api",
		Options:        []string{"x", "y"},
		Recommendation: "x",
	})

	p1, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req1.ID, ActiveOnly: true})
	if err != nil || len(p1.Callbacks) != 1 {
		t.Fatalf("req1 callbacks: %+v err=%v", p1, err)
	}
	p2, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req2.ID, ActiveOnly: true})
	if err != nil || len(p2.Callbacks) != 1 {
		t.Fatalf("req2 callbacks: %+v err=%v", p2, err)
	}

	// Claim req1 -> dispatching -> simulate daemon crash via RecoverCallbacks.
	mustClaimCallback(t, s, p1.Callbacks[0], "recv-crash")
	if err := s.RecoverCallbacks(t.Context()); err != nil {
		t.Fatalf("RecoverCallbacks: %v", err)
	}
	d1, err := s.GetCallbackPage(t.Context(), p1.Callbacks[0].ID, CallbackDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if d1.Callback.State != domain.CallbackStateUnknown || d1.Callback.UnknownReason != domain.CallbackUnknownDaemonRestart {
		t.Fatalf("expected unknown/daemon_restart, got %+v", d1.Callback)
	}

	// Conversation reservation blocks req2 claim with BlockingCallbackID until req1 is resolved.
	_, err = s.ClaimCallback(t.Context(), p2.Callbacks[0].ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: p2.Callbacks[0].Version,
		BindingID:       p2.Callbacks[0].BindingID,
		ConversationID:  p2.Callbacks[0].ConversationID,
	})
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.BlockingCallbackID != d1.Callback.ID {
		t.Fatalf("expected reservation conflict pointing to %s, got %v", d1.Callback.ID, err)
	}

	// Rebind req1 to a new conversation and resolve unknown -> pending creates a single replacement.
	newConv := uuid.NewV4().String()
	mustPutCallbackBinding(t, s, req1.ID, newConv, &b1.Version)
	res, err := s.ResolveCallback(t.Context(), d1.Callback.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action:          domain.CallbackResolvePending,
		ExpectedVersion: d1.Callback.Version,
	})
	if err != nil {
		t.Fatalf("ResolveCallback pending on rebound target: %v", err)
	}
	var resolved domain.RequestCallback
	if err := json.Unmarshal(res.Body, &resolved); err != nil {
		t.Fatal(err)
	}
	if resolved.State != domain.CallbackStateSuperseded || resolved.ReplacementCallbackID == "" {
		t.Fatalf("expected superseded with replacement_callback_id, got %+v", resolved)
	}
	// Reservation released -> req2 can now claim cleanly.
	mustClaimCallback(t, s, p2.Callbacks[0], "recv-ok")
}

func TestRequestCallbacksRejectFreshAckAfterObsoleteWhilePreservingReplay(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "ack-obsolete.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	req := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Obsolete ack guard",
	})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{})
	mustPutCallbackBinding(t, s, req.ID, uuid.NewV4().String(), nil)

	// Case A: fresh ack AFTER decision is answered MUST fail with 409 conflict even with current version.
	dec1 := mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{
		Question: "Q1", Scope: "cli", Options: []string{"a", "b"}, Recommendation: "a",
	})
	p1, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(p1.Callbacks) != 1 {
		t.Fatalf("list callbacks: %+v err=%v", p1, err)
	}
	cl1 := mustClaimCallback(t, s, p1.Callbacks[0], "recv-1")
	mustRecordCallbackAttempt(t, s, p1.Callbacks[0].ID, cl1.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-1",
	})
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{
		Action: "answer", RequestID: req.ID, DecisionID: dec1.ID, Actor: domain.RequestOwner,
	}, RequestInput{Choice: "a"})

	d1, err := s.GetCallbackPage(t.Context(), p1.Callbacks[0].ID, CallbackDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if d1.Callback.SupersededAt == nil {
		t.Fatalf("expected superseded_at after decision answered: %+v", d1.Callback)
	}
	_, err = s.AckCallbackProcessing(t.Context(), d1.Callback.ID, uuid.NewV4().String(), AckCallbackInput{
		ExpectedVersion: d1.Callback.Version,
	})
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("expected conflict for fresh ack after decision answered, got %v", err)
	}

	// Case B: idempotent replay of an ALREADY committed ack still succeeds even after decision is answered.
	dec2 := mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{
		Question: "Q2", Scope: "cli", Options: []string{"x", "y"}, Recommendation: "x",
	})
	p2, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: req.ID, ActiveOnly: true})
	if err != nil || len(p2.Callbacks) != 1 {
		t.Fatalf("list active callbacks: %+v err=%v", p2, err)
	}
	cl2 := mustClaimCallback(t, s, p2.Callbacks[0], "recv-2")
	acc2 := mustRecordCallbackAttempt(t, s, p2.Callbacks[0].ID, cl2.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-2",
	})
	ackKey := uuid.NewV4().String()
	ackIn := AckCallbackInput{ExpectedVersion: acc2.Callback.Version}
	firstAck, err := s.AckCallbackProcessing(t.Context(), acc2.Callback.ID, ackKey, ackIn)
	if err != nil {
		t.Fatalf("initial ack failed: %v", err)
	}
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{
		Action: "answer", RequestID: req.ID, DecisionID: dec2.ID, Actor: domain.RequestOwner,
	}, RequestInput{Choice: "x"})

	replayedAck, err := s.AckCallbackProcessing(t.Context(), acc2.Callback.ID, ackKey, ackIn)
	if err != nil || !reflect.DeepEqual(firstAck, replayedAck) {
		t.Fatalf("expected idempotent replay of committed ack after answer, got err=%v", err)
	}
}

func assertStoreConflict(t *testing.T, label string, err error) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("%s: expected conflict, got %v", label, err)
	}
}

func mustSingleActiveCallback(t *testing.T, s *Store, reqID string) domain.RequestCallback {
	t.Helper()
	p, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(p.Callbacks) != 1 {
		t.Fatalf("expected 1 active callback, got %+v err=%v", p, err)
	}
	return p.Callbacks[0]
}

func TestRequestCallbacksBindingChangeGuardsDispatchingUnackedAndProcessing(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "binding-guards.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	proj, _ := seed(t, s)
	req := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: proj.ID,
		Goal:      "Binding change guards",
	})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{})

	convA := uuid.NewV4().String()
	convB := uuid.NewV4().String()
	convC := uuid.NewV4().String()
	convD := uuid.NewV4().String()
	b1 := mustPutCallbackBinding(t, s, req.ID, convA, nil)

	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: req.ID, Actor: domain.Coordinator}, RequestInput{
		Question: "Choose target", Scope: "cli", Options: []string{"a", "b"}, Recommendation: "a",
	})
	cb1 := mustSingleActiveCallback(t, s, req.ID)
	cl1 := mustClaimCallback(t, s, cb1, "recv-1")

	// 1. While dispatching, BOTH unbind and target replacement MUST fail with 409 conflict!
	_, err = s.DeleteCallbackBinding(t.Context(), req.ID, uuid.NewV4().String(), &b1.Version)
	assertStoreConflict(t, "unbind while dispatching", err)
	_, err = s.PutCallbackBinding(t.Context(), req.ID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: convB, ExpectedVersion: &b1.Version,
	})
	assertStoreConflict(t, "replace binding while dispatching", err)
	// Same-target idempotent PutCallbackBinding still succeeds without revoking.
	mustPutCallbackBinding(t, s, req.ID, convA, &b1.Version)

	// 2. Finish attempt as accepted (NO ack yet), then replace b1 -> b2:
	// cb1 becomes superseded (binding_changed, linked to cb2), old fresh ack fails with 409,
	// and active decision is materialized on b2 without being blocked by dedupe index.
	acc1 := mustRecordCallbackAttempt(t, s, cb1.ID, cl1.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-a",
	})
	b2 := mustPutCallbackBinding(t, s, req.ID, convB, &b1.Version)
	d1, err := s.GetCallbackPage(t.Context(), cb1.ID, CallbackDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	cb2 := mustSingleActiveCallback(t, s, req.ID)
	if cb2.BindingID != b2.ID || cb2.ConversationID != convB || cb2.State != domain.CallbackStatePending {
		t.Fatalf("expected pending replacement on b2, got %+v", cb2)
	}
	if d1.Callback.State != domain.CallbackStateSuperseded || d1.Callback.SupersededReason != domain.CallbackSupersededBindingChanged || d1.Callback.ReplacementCallbackID != cb2.ID || d1.Callback.AcceptedAt == nil {
		t.Fatalf("expected superseded accepted cb1 linked to cb2 with accepted_at preserved, got %+v", d1.Callback)
	}
	_, err = s.AckCallbackProcessing(t.Context(), cb1.ID, uuid.NewV4().String(), AckCallbackInput{ExpectedVersion: acc1.Callback.Version})
	assertStoreConflict(t, "fresh ack on old superseded cb1 (old ver)", err)
	_, err = s.AckCallbackProcessing(t.Context(), cb1.ID, uuid.NewV4().String(), AckCallbackInput{ExpectedVersion: d1.Callback.Version})
	assertStoreConflict(t, "fresh ack on old superseded cb1 (current ver)", err)

	// 3. Unbind while unacked accepted -> superseded (binding_revoked) -> later rebind materializes cleanly.
	cl2 := mustClaimCallback(t, s, cb2, "recv-2")
	mustRecordCallbackAttempt(t, s, cb2.ID, cl2.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-b",
	})
	if _, err := s.DeleteCallbackBinding(t.Context(), req.ID, uuid.NewV4().String(), &b2.Version); err != nil {
		t.Fatalf("DeleteCallbackBinding on accepted: %v", err)
	}
	b3 := mustPutCallbackBinding(t, s, req.ID, convC, nil)
	cb3 := mustSingleActiveCallback(t, s, req.ID)
	if cb3.BindingID != b3.ID || cb3.ConversationID != convC {
		t.Fatalf("expected rematerialized cb3 on b3, got %+v", cb3)
	}

	// 4. Already-processing callback: replacing binding MUST NOT duplicate on b4,
	// committed ack replay MUST still return 200, and confirm-reply MUST succeed.
	b4 := assertProcessingBindingChangeAndReplay(t, s, req.ID, b3, cb3, convD)
	// 5. Unknown callback on revoked binding resolved to accepted -> fresh ack STILL rejected (binding revoked),
	// AND unknown callback is NEVER auto-materialized on rebind.
	assertUnknownBindingChangeAndRevokedAckGuard(t, s, req.ID, b4)
}

func assertProcessingBindingChangeAndReplay(t *testing.T, s *Store, reqID string, b3 domain.CallbackBinding, cb3 domain.RequestCallback, convD string) domain.CallbackBinding {
	t.Helper()
	cl3 := mustClaimCallback(t, s, cb3, "recv-3")
	acc3 := mustRecordCallbackAttempt(t, s, cb3.ID, cl3.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "turn-c",
	})
	ackKey3 := uuid.NewV4().String()
	ackIn3 := AckCallbackInput{ExpectedVersion: acc3.Callback.Version}
	firstAck3, err := s.AckCallbackProcessing(t.Context(), cb3.ID, ackKey3, ackIn3)
	if err != nil {
		t.Fatalf("ack cb3: %v", err)
	}
	var proc3 domain.RequestCallback
	if err := json.Unmarshal(firstAck3.Body, &proc3); err != nil {
		t.Fatal(err)
	}
	b4 := mustPutCallbackBinding(t, s, reqID, convD, &b3.Version)
	p4, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, BindingID: b4.ID})
	if err != nil || len(p4.Callbacks) != 0 {
		t.Fatalf("expected 0 duplicate callbacks on b4 for already-processing event, got %+v err=%v", p4, err)
	}
	replayAck3, err := s.AckCallbackProcessing(t.Context(), cb3.ID, ackKey3, ackIn3)
	if err != nil || !reflect.DeepEqual(firstAck3, replayAck3) {
		t.Fatalf("expected committed ack replay on revoked binding to succeed, err=%v", err)
	}
	if _, err := s.ConfirmCallbackReply(t.Context(), cb3.ID, uuid.NewV4().String(), ConfirmCallbackReplyInput{ExpectedVersion: proc3.Version}); err != nil {
		t.Fatalf("confirm-reply after processing on revoked binding: %v", err)
	}
	return b4
}

func assertUnknownBindingChangeAndRevokedAckGuard(t *testing.T, s *Store, reqID string, b4 domain.CallbackBinding) {
	t.Helper()
	decUnk := mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: reqID, Actor: domain.Coordinator}, RequestInput{
		Question: "Unknown guard", Scope: "cli", Options: []string{"1", "2"}, Recommendation: "1",
	})
	cb4 := mustSingleActiveCallback(t, s, reqID)
	cl4 := mustClaimCallback(t, s, cb4, "recv-4")
	unk4 := mustRecordCallbackAttempt(t, s, cb4.ID, cl4.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptUnknown, UnknownReason: domain.CallbackUnknownTransportDisconnected,
	})
	convE := uuid.NewV4().String()
	b5 := mustPutCallbackBinding(t, s, reqID, convE, &b4.Version)
	// Unknown callback MUST NOT auto-materialize on b5 before explicit owner resolution.
	p5, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, BindingID: b5.ID})
	if err != nil || len(p5.Callbacks) != 0 {
		t.Fatalf("unknown callback must NOT auto-materialize on b5, got %+v err=%v", p5, err)
	}
	// Resolve unknown -> accepted on a revoked binding MUST fail with 409 without leaving unknown!
	_, err = s.ResolveCallback(t.Context(), cb4.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action: domain.CallbackResolveAccepted, ExpectedVersion: unk4.Callback.Version,
	})
	assertStoreConflict(t, "resolve unknown->accepted on revoked binding", err)
	stillUnk, err := s.GetCallbackPage(t.Context(), cb4.ID, CallbackDetailQuery{})
	if err != nil || stillUnk.Callback.State != domain.CallbackStateUnknown || stillUnk.Callback.Version != unk4.Callback.Version {
		t.Fatalf("expected cb4 to remain unknown after rejected resolve accepted, got %+v err=%v", stillUnk.Callback, err)
	}
	// Explicit owner resolve unknown -> pending now cleanly supersedes cb4 and creates ONE replacement on b5!
	resolveKey := uuid.NewV4().String()
	resolveIn := ResolveCallbackInput{Action: domain.CallbackResolvePending, ExpectedVersion: unk4.Callback.Version}
	resPending, err := s.ResolveCallback(t.Context(), cb4.ID, resolveKey, resolveIn)
	if err != nil {
		t.Fatalf("resolve unknown->pending after rejected accepted: %v", err)
	}
	// Idempotent replay of resolve unknown->pending returns exact saved receipt.
	resReplay, err := s.ResolveCallback(t.Context(), cb4.ID, resolveKey, resolveIn)
	if err != nil || !reflect.DeepEqual(resPending, resReplay) {
		t.Fatalf("expected idempotent resolve pending replay, err=%v", err)
	}
	var resolvedOld domain.RequestCallback
	if err := json.Unmarshal(resPending.Body, &resolvedOld); err != nil {
		t.Fatal(err)
	}
	if resolvedOld.State != domain.CallbackStateSuperseded || resolvedOld.ReplacementCallbackID == "" {
		t.Fatalf("expected superseded cb4 with replacement on b5, got %+v", resolvedOld)
	}
	// Fresh ack on old cb4 stays rejected (409), while replacement cb5 on b5 can complete normally.
	_, err = s.AckCallbackProcessing(t.Context(), cb4.ID, uuid.NewV4().String(), AckCallbackInput{ExpectedVersion: resolvedOld.Version})
	assertStoreConflict(t, "fresh ack on superseded old unknown cb4", err)
	cb5 := mustSingleActiveCallback(t, s, reqID)
	if cb5.ID != resolvedOld.ReplacementCallbackID || cb5.BindingID != b5.ID || cb5.ConversationID != convE {
		t.Fatalf("expected replacement cb5 on b5, got %+v", cb5)
	}
	// Also verify resolve unknown -> accepted fails with 409 when source becomes obsolete even on active binding!
	cl5 := mustClaimCallback(t, s, cb5, "recv-5")
	unk5 := mustRecordCallbackAttempt(t, s, cb5.ID, cl5.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptUnknown, UnknownReason: domain.CallbackUnknownAmbiguousResponse,
	})
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{
		Action: "answer", RequestID: reqID, DecisionID: decUnk.ID, Actor: domain.RequestOwner,
	}, RequestInput{Choice: "1"})
	d5, err := s.GetCallbackPage(t.Context(), cb5.ID, CallbackDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.ResolveCallback(t.Context(), cb5.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action: domain.CallbackResolveAccepted, ExpectedVersion: d5.Callback.Version,
	})
	assertStoreConflict(t, "resolve unknown->accepted on obsolete answered decision", err)
	// Still stays unknown (can cleanly resolve to dismissed).
	if d5.Callback.State != domain.CallbackStateUnknown || unk5.Callback.State != domain.CallbackStateUnknown {
		t.Fatalf("expected cb5 unknown before dismiss, got %+v", d5.Callback)
	}
	if _, err := s.ResolveCallback(t.Context(), cb5.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action: domain.CallbackResolveDismissed, ExpectedVersion: d5.Callback.Version,
	}); err != nil {
		t.Fatalf("resolve obsolete unknown -> dismissed: %v", err)
	}
}

func testRoomAddressNormalizer(raw string) (string, bool) {
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "room:") {
		return "", false
	}
	slug := strings.TrimPrefix(lower, "room:")
	if len(slug) == 0 || len(slug) > 64 {
		return "", false
	}
	for i := range len(slug) {
		c := slug[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return "", false
		}
	}
	return "room:" + slug, true
}

func mustMultiClientTestRegistry(t *testing.T) *domain.CallbackClientRegistry {
	t.Helper()
	reg, err := domain.DefaultCallbackClientRegistry().With(
		domain.CallbackClientSpec{
			Name:                    "testchat",
			NormalizeConversationID: testRoomAddressNormalizer,
		},
		domain.CallbackClientSpec{
			Name: "altclient",
			NormalizeConversationID: func(raw string) (string, bool) {
				lower := strings.ToLower(raw)
				if !domain.ValidCallbackConversationID(lower) {
					return "", false
				}
				return lower, true
			},
		},
	)
	if err != nil {
		t.Fatalf("build test callback registry: %v", err)
	}
	return reg
}

func mustPutCallbackBindingForClient(t *testing.T, s *Store, reqID, client, convID string, expectedVer *int64) domain.CallbackBinding {
	t.Helper()
	res, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client:          client,
		ConversationID:  convID,
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("PutCallbackBinding(%s, %s): %v", client, convID, err)
	}
	var b domain.CallbackBinding
	if err := json.Unmarshal(res.Body, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func mustStartCallbackRequest(t *testing.T, s *Store, projID, goal string) string {
	t.Helper()
	r := mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "create", Actor: domain.RequestOwner}, RequestInput{
		ProjectID: projID, Goal: goal,
	})
	mustMutateCallbackRequest[domain.Request](t, s, RequestTarget{Action: "start", RequestID: r.ID, Actor: domain.Coordinator}, RequestInput{})
	return r.ID
}

func assertStoreNonUUIDRoomLifecycle(t *testing.T, s *Store, reqRoom string) {
	t.Helper()
	// Production default registry rejects unregistered testchat/claude/agy.
	for _, unreg := range []string{"testchat", "claude", "agy", "agterm"} {
		if _, err := s.PutCallbackBinding(t.Context(), reqRoom, uuid.NewV4().String(), PutCallbackBindingInput{
			Client: unreg, ConversationID: "room:alpha-42",
		}); err == nil {
			t.Fatalf("default production registry must reject client %q", unreg)
		}
	}
	// Enable test-only multi-client registry on this store instance.
	s.SetCallbackClients(mustMultiClientTestRegistry(t))

	if _, err := s.PutCallbackBinding(t.Context(), reqRoom, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: "room:alpha-42",
	}); err == nil {
		t.Fatal("codex must still reject non-UUID room address")
	}
	if _, err := s.PutCallbackBinding(t.Context(), reqRoom, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: "testchat", ConversationID: uuid.NewV4().String(),
	}); err == nil {
		t.Fatal("testchat must reject UUID not matching room:<slug>")
	}
	for _, badRaw := range []string{"room:\u212a", " room:alpha-42 ", "room:" + strings.Repeat("a", 252)} {
		if _, err := s.PutCallbackBinding(t.Context(), reqRoom, uuid.NewV4().String(), PutCallbackBindingInput{
			Client: "testchat", ConversationID: badRaw,
		}); err == nil {
			t.Fatalf("PutCallbackBinding(testchat) must reject unsafe raw input %q", badRaw)
		}
	}
	bRoom := mustPutCallbackBindingForClient(t, s, reqRoom, "testchat", "ROOM:Alpha-42", nil)
	if bRoom.Client != "testchat" || bRoom.ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected normalized binding: %+v", bRoom)
	}
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: reqRoom, Actor: domain.Coordinator}, RequestInput{
		Question: "Pick format", Scope: "api", Options: []string{"a", "b"}, Recommendation: "a",
	})
	cbRoom := mustSingleActiveCallback(t, s, reqRoom)
	if cbRoom.Client != "testchat" || cbRoom.ConversationID != "room:alpha-42" {
		t.Fatalf("unexpected materialized callback: %+v", cbRoom)
	}
	if _, err := s.ClaimCallback(t.Context(), cbRoom.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cbRoom.Version, BindingID: cbRoom.BindingID, ConversationID: "room:\u212a", ReceiverID: "testchat-recv",
	}); err == nil {
		t.Fatal("ClaimCallback(testchat) must reject non-ASCII U+212A raw input")
	}
	claimKey := uuid.NewV4().String()
	claimRes, err := s.ClaimCallback(t.Context(), cbRoom.ID, claimKey, ClaimCallbackInput{
		ExpectedVersion: cbRoom.Version, BindingID: cbRoom.BindingID, ConversationID: "ROOM:Alpha-42", ReceiverID: "testchat-recv",
	})
	if err != nil {
		t.Fatalf("ClaimCallback with unnormalized room address: %v", err)
	}
	claimReplay, err := s.ClaimCallback(t.Context(), cbRoom.ID, claimKey, ClaimCallbackInput{
		ExpectedVersion: cbRoom.Version, BindingID: cbRoom.BindingID, ConversationID: "room:alpha-42", ReceiverID: "testchat-recv",
	})
	if err != nil || !reflect.DeepEqual(claimRes, claimReplay) {
		t.Fatalf("expected idempotent claim replay across normalized form, err=%v", err)
	}
	var claimedRoom domain.CallbackClaimResult
	if err := json.Unmarshal(claimRes.Body, &claimedRoom); err != nil {
		t.Fatal(err)
	}
	accRoom := mustRecordCallbackAttempt(t, s, cbRoom.ID, claimedRoom.Attempt.ID, RecordCallbackAttemptInput{
		Outcome: domain.CallbackAttemptAccepted, ClientRef: "msg-42",
	})
	assertAckAndConfirmReply(t, s, accRoom.Callback)
	assertCallbackTimingComplete(t, s, cbRoom.ID)
}

func assertStoreBlockingConflict(t *testing.T, err error, wantBlockingID string) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.BlockingCallbackID != wantBlockingID {
		t.Fatalf("expected conflict blocked by %s, got %v", wantBlockingID, err)
	}
}

func assertStoreCrossClientIsolation(t *testing.T, s *Store, projID string) (string, string, domain.RequestCallback) {
	t.Helper()
	sharedAddr := uuid.NewV4().String()
	reqCodex1 := mustStartCallbackRequest(t, s, projID, "Codex req 1")
	reqCodex2 := mustStartCallbackRequest(t, s, projID, "Codex req 2")
	reqAlt := mustStartCallbackRequest(t, s, projID, "AltClient same-address req")
	mustPutCallbackBindingForClient(t, s, reqCodex1, domain.CallbackClientCodex, sharedAddr, nil)
	mustPutCallbackBindingForClient(t, s, reqCodex2, domain.CallbackClientCodex, sharedAddr, nil)
	mustPutCallbackBindingForClient(t, s, reqAlt, "altclient", sharedAddr, nil)
	for _, rID := range []string{reqCodex1, reqCodex2, reqAlt} {
		mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: rID, Actor: domain.Coordinator}, RequestInput{
			Question: "Isolate", Scope: "cb", Options: []string{"yes", "no"}, Recommendation: "yes",
		})
	}
	cbCodex1 := mustSingleActiveCallback(t, s, reqCodex1)
	cbCodex2 := mustSingleActiveCallback(t, s, reqCodex2)
	cbAlt := mustSingleActiveCallback(t, s, reqAlt)

	mustClaimCallback(t, s, cbCodex1, "codex-recv-1")
	_, err := s.ClaimCallback(t.Context(), cbCodex2.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cbCodex2.Version, BindingID: cbCodex2.BindingID, ConversationID: cbCodex2.ConversationID,
	})
	assertStoreBlockingConflict(t, err, cbCodex1.ID)
	claimedAlt := mustClaimCallback(t, s, cbAlt, "alt-recv-1")
	if claimedAlt.Callback.Client != "altclient" || claimedAlt.Callback.ConversationID != sharedAddr {
		t.Fatalf("altclient claim on shared address failed: %+v", claimedAlt.Callback)
	}

	if err := s.RecoverCallbacks(t.Context()); err != nil {
		t.Fatalf("RecoverCallbacks: %v", err)
	}
	altAfterRec, err := s.GetCallbackPage(t.Context(), cbAlt.ID, CallbackDetailQuery{})
	if err != nil || altAfterRec.Callback.State != domain.CallbackStateUnknown || altAfterRec.Callback.UnknownReason != domain.CallbackUnknownDaemonRestart {
		t.Fatalf("expected altclient daemon_restart unknown, got %+v err=%v", altAfterRec.Callback, err)
	}
	resAlt, err := s.ResolveCallback(t.Context(), cbAlt.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action: domain.CallbackResolvePending, ExpectedVersion: altAfterRec.Callback.Version,
	})
	if err != nil {
		t.Fatalf("resolve altclient daemon_restart -> pending: %v", err)
	}
	var altPending domain.RequestCallback
	if err := json.Unmarshal(resAlt.Body, &altPending); err != nil {
		t.Fatal(err)
	}
	mustClaimCallback(t, s, altPending, "alt-recv-2")
	_, err = s.ClaimCallback(t.Context(), cbCodex2.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cbCodex2.Version, BindingID: cbCodex2.BindingID, ConversationID: cbCodex2.ConversationID,
	})
	assertStoreBlockingConflict(t, err, cbCodex1.ID)
	return reqCodex1, sharedAddr, cbCodex1
}

func assertStoreCrossClientRebindAndRevert(t *testing.T, s *Store, reqRoom, reqCodex1, sharedAddr string, cbCodex1 domain.RequestCallback) {
	t.Helper()
	codex1Rec, err := s.GetCallbackPage(t.Context(), cbCodex1.ID, CallbackDetailQuery{})
	if err != nil {
		t.Fatal(err)
	}
	bCodex1, err := s.GetCallbackBinding(t.Context(), reqCodex1)
	if err != nil {
		t.Fatal(err)
	}
	bSwitched := mustPutCallbackBindingForClient(t, s, reqCodex1, "altclient", sharedAddr, &bCodex1.Version)
	resSwitch, err := s.ResolveCallback(t.Context(), cbCodex1.ID, uuid.NewV4().String(), ResolveCallbackInput{
		Action: domain.CallbackResolvePending, ExpectedVersion: codex1Rec.Callback.Version,
	})
	if err != nil {
		t.Fatalf("resolve unknown->pending across client switch on same address: %v", err)
	}
	var switchedOld domain.RequestCallback
	if err := json.Unmarshal(resSwitch.Body, &switchedOld); err != nil {
		t.Fatal(err)
	}
	if switchedOld.State != domain.CallbackStateSuperseded || switchedOld.SupersededReason != domain.CallbackSupersededBindingChanged || switchedOld.ReplacementCallbackID == "" {
		t.Fatalf("expected binding_changed supersession with replacement, got %+v", switchedOld)
	}
	repSwitch, err := s.GetCallbackPage(t.Context(), switchedOld.ReplacementCallbackID, CallbackDetailQuery{})
	if err != nil || repSwitch.Callback.Client != "altclient" || repSwitch.Callback.BindingID != bSwitched.ID {
		t.Fatalf("unexpected switched replacement callback: %+v err=%v", repSwitch.Callback, err)
	}

	s.SetCallbackClients(nil)
	_, err = s.ClaimCallback(t.Context(), repSwitch.Callback.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: repSwitch.Callback.Version, BindingID: repSwitch.Callback.BindingID, ConversationID: repSwitch.Callback.ConversationID,
	})
	assertStoreConflict(t, "claim unregistered client after reverting to default registry", err)
	beforePage, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqRoom})
	if err != nil {
		t.Fatal(err)
	}
	mustMutateCallbackRequest[domain.RequestDecision](t, s, RequestTarget{Action: "ask", RequestID: reqRoom, Actor: domain.Coordinator}, RequestInput{
		Question: "Unregistered client skip", Scope: "api", Options: []string{"x", "y"}, Recommendation: "x",
	})
	afterPage, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqRoom})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterPage.Callbacks) != len(beforePage.Callbacks) {
		t.Fatalf("unregistered binding must not materialize callbacks: before=%d after=%d", len(beforePage.Callbacks), len(afterPage.Callbacks))
	}
}

func TestRequestCallbacksMultiClientNonUUIDAndCrossClientIsolation(t *testing.T) {
	// Visible failure: a second registered client with a non-UUID address is rejected
	// during bind/materialize/claim/recovery, or two clients sharing the exact same
	// conversation address collide on global reservation or misclassify client switches.
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "multi-callbacks.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	proj, _ := seed(t, s)

	reqRoom := mustStartCallbackRequest(t, s, proj.ID, "Non-UUID testchat lifecycle")
	assertStoreNonUUIDRoomLifecycle(t, s, reqRoom)
	reqCodex1, sharedAddr, cbCodex1 := assertStoreCrossClientIsolation(t, s, proj.ID)
	assertStoreCrossClientRebindAndRevert(t, s, reqRoom, reqCodex1, sharedAddr, cbCodex1)
}
