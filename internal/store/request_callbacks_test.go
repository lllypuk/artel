package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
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
	// Simulate an existing v18 database before request_callbacks tables existed.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE request_callback_attempts",
		"DROP TABLE request_callbacks",
		"DROP TABLE request_callback_bindings",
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
