package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func buildV14Database(t *testing.T, path string) Snapshot {
	t.Helper()
	before := buildV13Database(t, path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), requestEventsSchema); err != nil {
		t.Fatal(err)
	}
	return before
}

func mustPutBinding(t *testing.T, s *Store, reqID, sessionID string, expectedVer *int64) domain.NotificationBinding {
	t.Helper()
	res, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client:          domain.NotificationClientAgterm,
		SessionID:       sessionID,
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("PutNotificationBinding: %v", err)
	}
	var b domain.NotificationBinding
	if err := json.Unmarshal(res.Body, &b); err != nil {
		t.Fatal(err)
	}
	return b
}

func mustListNotifs(t *testing.T, s *Store, q NotificationQuery) NotificationPage {
	t.Helper()
	page, err := s.ListNotifications(t.Context(), q)
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	return page
}

func mustClaimNotif(t *testing.T, s *Store, n domain.RequestNotification, receiverID string) domain.NotificationClaimResult {
	t.Helper()
	res, err := s.ClaimNotification(t.Context(), n.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n.Version,
		BindingID:       n.BindingID,
		SessionID:       n.SessionID,
		ReceiverID:      receiverID,
	})
	if err != nil {
		t.Fatalf("ClaimNotification: %v", err)
	}
	var out domain.NotificationClaimResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustRecordAttempt(t *testing.T, s *Store, notifID, attemptID string, in RecordNotificationAttemptInput) domain.NotificationClaimResult {
	t.Helper()
	res, err := s.RecordNotificationAttempt(t.Context(), notifID, attemptID, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("RecordNotificationAttempt: %v", err)
	}
	var out domain.NotificationClaimResult
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustConfirmNotif(t *testing.T, s *Store, notifID string, expectedVer int64) domain.RequestNotification {
	t.Helper()
	res, err := s.ConfirmNotification(t.Context(), notifID, uuid.NewV4().String(), ConfirmNotificationInput{
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("ConfirmNotification: %v", err)
	}
	var out domain.RequestNotification
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustResolveNotif(t *testing.T, s *Store, notifID, action string, expectedVer int64) domain.RequestNotification {
	t.Helper()
	res, err := s.ResolveNotification(t.Context(), notifID, uuid.NewV4().String(), ResolveNotificationInput{
		Action:          action,
		ExpectedVersion: expectedVer,
	})
	if err != nil {
		t.Fatalf("ResolveNotification: %v", err)
	}
	var out domain.RequestNotification
	if err := json.Unmarshal(res.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func mustAskDecision(t *testing.T, b *reviewStoreBoard, reqID, marker string) domain.RequestDecision {
	t.Helper()
	res := b.mutate(reqID, domain.Coordinator, "", "ask", RequestInput{
		Question:       "SECRET_QUESTION_" + marker,
		Scope:          "SECRET_SCOPE_" + marker,
		Options:        []string{"SECRET_OPT_A_" + marker, "SECRET_OPT_B_" + marker},
		Recommendation: "SECRET_OPT_A_" + marker,
	})
	var dec domain.RequestDecision
	if err := json.Unmarshal(res.Body, &dec); err != nil {
		t.Fatal(err)
	}
	return dec
}

func mustAnswerDecision(t *testing.T, b *reviewStoreBoard, reqID string, dec domain.RequestDecision) {
	t.Helper()
	if _, err := b.s.MutateRequest(t.Context(), RequestTarget{
		RequestID:  reqID,
		Actor:      domain.RequestOwner,
		DecisionID: dec.ID,
		Action:     "answer",
	}, uuid.NewV4().String(), RequestInput{Choice: dec.Recommendation}); err != nil {
		t.Fatalf("answer failed: %v", err)
	}
}

func assertDomainErrorCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %q, got nil", wantCode)
	}
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != wantCode {
		t.Fatalf("got error %v, want code %q", err, wantCode)
	}
}

func assertSessionBlockedError(t *testing.T, err error, wantBlockingID string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected session-blocked conflict with %s, got nil", wantBlockingID)
	}
	var de *domain.Error
	if !errors.As(err, &de) {
		t.Fatalf("expected *domain.Error, got %T (%v)", err, err)
	}
	if de.Code != "conflict" || de.BlockingNotificationID != wantBlockingID || de.CurrentVersion != 0 || strings.TrimSpace(de.Message) == "" {
		t.Fatalf("unexpected session-blocked error %+v, want blocking_notification_id=%s", de, wantBlockingID)
	}
}

func assertConflictWithoutBlockingID(t *testing.T, err error) {
	t.Helper()
	assertDomainErrorCode(t, err, "conflict")
	var de *domain.Error
	if errors.As(err, &de) && de.BlockingNotificationID != "" {
		t.Fatalf("unexpected blocking_notification_id on generic conflict: %+v", de)
	}
}

func TestRequestNotificationsV14UpgradeAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v14.sqlite")
	before := buildV14Database(t, path)

	orig := requestNotificationsSchema
	requestNotificationsSchema = orig + "\nTHIS IS AN INJECTED NOTIFICATION MIGRATION ERROR;"
	s, err := Open(t.Context(), path)
	requestNotificationsSchema = orig
	if err == nil {
		_ = s.Close()
		t.Fatal("broken v15 migration succeeded")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version, tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != 14 {
		t.Fatalf("version=%d err=%v", version, err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('request_notification_bindings','request_notifications','request_notification_attempts')").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("partial notification tables left behind: %d err=%v", tables, err)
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
	if err != nil || len(after.Projects) != len(before.Projects) {
		t.Fatalf("unexpected migrated snapshot: %+v %v", after, err)
	}
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded version=%d want %d err=%v", version, schemaVersion, err)
	}
	page := mustListNotifs(t, upgraded, NotificationQuery{})
	if len(page.Notifications) != 0 || page.NextAfter != 0 || page.HasMore {
		t.Fatalf("unexpected initial notification page: %+v", page)
	}
}

func TestNotificationBindingLateMaterializationAndRebind(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeRevmux)
	req1 := b.startWithReadyWorkspace()

	decAnswered := mustAskDecision(t, b, req1, "1")
	mustAnswerDecision(t, b, req1, decAnswered)
	decOpen1 := mustAskDecision(t, b, req1, "2")

	sessA := uuid.NewV4().String()
	sessB := uuid.NewV4().String()
	sessC := uuid.NewV4().String()

	// Late bind creates binding v1 and materializes ONLY decOpen1, with privacy-safe fields.
	b1 := mustPutBinding(t, b.s, req1, sessA, nil)
	if b1.Version != 1 || b1.DeliveryMode != domain.NotificationModeNotifyOnly || b1.Status != domain.NotificationBindingActive {
		t.Fatalf("unexpected binding: %+v", b1)
	}
	// Repeated PUT for the same target is idempotent with zero duplicates.
	b1Again := mustPutBinding(t, b.s, req1, sessA, nil)
	if b1Again.ID != b1.ID || b1Again.Version != 1 {
		t.Fatalf("same-target PUT replaced binding: %+v vs %+v", b1Again, b1)
	}
	page1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1})
	if len(page1.Notifications) != 1 || page1.Notifications[0].DecisionID != decOpen1.ID || page1.Notifications[0].State != domain.NotificationStatePending {
		t.Fatalf("unexpected late materialized notifications: %+v", page1.Notifications)
	}
	raw, _ := json.Marshal(page1)
	if strings.Contains(string(raw), "SECRET_") {
		t.Fatalf("notification leaked question text: %s", raw)
	}

	// Claim and queue decOpen1 on sessA (confirmed_at remains nil).
	claimedA := mustClaimNotif(t, b.s, page1.Notifications[0], "rx-a")
	queuedA := mustRecordAttempt(t, b.s, claimedA.Notification.ID, claimedA.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	if queuedA.Notification.ConfirmedAt != nil || queuedA.Notification.QueuedAt == nil {
		t.Fatalf("queued notification must not confirm: %+v", queuedA.Notification)
	}

	// Changing target requires expected_version; queuedA on sessA is never redirected OR duplicated on sessB.
	_, err := b.s.PutNotificationBinding(t.Context(), req1, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: sessB,
	})
	assertDomainErrorCode(t, err, "conflict")
	v1 := int64(1)
	b2 := mustPutBinding(t, b.s, req1, sessB, &v1)
	if b2.Version != 2 {
		t.Fatalf("expected binding version 2, got %+v", b2)
	}
	page2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1})
	if len(page2.Notifications) != 1 || page2.Notifications[0].State != domain.NotificationStateQueued || page2.Notifications[0].SessionID != sessA {
		t.Fatalf("queued notification was duplicated or altered on rebind: %+v", page2.Notifications)
	}

	assertLateRebindAndRevokeDedupe(t, b, req1, sessB, sessC)
	assertCrossRebindRecoveryAndRetryHandoff(t, b)
	assertLateBindingACPBlocks(t, b)
	assertLateBindingReviewBlocksAndClosed(t, b)
}

func assertLateRebindAndRevokeDedupe(t *testing.T, b *reviewStoreBoard, req1, sessB, sessC string) {
	t.Helper()
	// Confirm decOpen2 on sessB, rebind to sessC, revoke & rebind -> confirmed decOpen2 never duplicates; unstarted decOpen3 materializes once.
	decOpen2 := mustAskDecision(t, b, req1, "3")
	pageB := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending})
	if len(pageB.Notifications) != 1 || pageB.Notifications[0].SessionID != sessB || pageB.Notifications[0].DecisionID != decOpen2.ID {
		t.Fatalf("expected new open decision on active sessB only: %+v", pageB.Notifications)
	}
	claimedB := mustClaimNotif(t, b.s, pageB.Notifications[0], "rx-b")
	mustRecordAttempt(t, b.s, claimedB.Notification.ID, claimedB.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptConfirmed})
	v2 := int64(2)
	b3 := mustPutBinding(t, b.s, req1, sessC, &v2)
	if activeC := mustListNotifs(t, b.s, NotificationQuery{BindingID: b3.ID, ActiveOnly: true}); len(activeC.Notifications) != 0 {
		t.Fatalf("confirmed notification duplicated on rebind to sessC: %+v", activeC.Notifications)
	}

	decOpen3 := mustAskDecision(t, b, req1, "4")
	pageC := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, ActiveOnly: true})
	if len(pageC.Notifications) != 1 || pageC.Notifications[0].SessionID != sessC || pageC.Notifications[0].DecisionID != decOpen3.ID {
		t.Fatalf("expected 1 active pending notification for decOpen3 on sessC, got %+v", pageC.Notifications)
	}
	// Revoke sessC while decOpen3 is pending, then rebind back to sessC -> single pending decOpen3, still 1 confirmed decOpen2.
	delRes, err := b.s.DeleteNotificationBinding(t.Context(), req1, uuid.NewV4().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var revoked domain.NotificationBinding
	if err := json.Unmarshal(delRes.Body, &revoked); err != nil || revoked.Status != domain.NotificationBindingRevoked {
		t.Fatalf("unexpected revoke response: %s %v", delRes.Body, err)
	}
	mustPutBinding(t, b.s, req1, sessC, nil)
	assertSessionDedupeCounts(t, b.s, req1, decOpen2.ID, decOpen3.ID)
	// Confirm decOpen3 then answer decOpen2 & decOpen3 so request remains clean for later assertions.
	pagePending := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending})
	c3 := mustClaimNotif(t, b.s, pagePending.Notifications[0], "rx-c")
	mustRecordAttempt(t, b.s, pagePending.Notifications[0].ID, c3.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptConfirmed})
	mustAnswerDecision(t, b, req1, decOpen2)
	mustAnswerDecision(t, b, req1, decOpen3)
}

func assertSessionDedupeCounts(t *testing.T, s *Store, reqID, dec2ID, dec3ID string) {
	t.Helper()
	all := mustListNotifs(t, s, NotificationQuery{RequestID: reqID})
	var countDec2Confirmed, countDec3Pending int
	for _, n := range all.Notifications {
		if n.DecisionID == dec2ID && n.State == domain.NotificationStateConfirmed {
			countDec2Confirmed++
		}
		if n.DecisionID == dec3ID && n.State == domain.NotificationStatePending {
			countDec3Pending++
		}
	}
	if countDec2Confirmed != 1 || countDec3Pending != 1 {
		t.Fatalf("unexpected dedupe counts dec2Confirmed=%d dec3Pending=%d in %+v", countDec2Confirmed, countDec3Pending, all.Notifications)
	}
}

func assertCrossRebindRecoveryAndRetryHandoff(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	assertUnknownDeleteRebindRecovery(t, b)
	assertRetryableFailureHandoffOnRebind(t, b)
	assertDismissedAndAnsweredRecoveryGuards(t, b)
}

func assertUnknownDeleteRebindRecovery(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	req := b.startWithReadyWorkspace()
	sessA := uuid.NewV4().String()
	sessB := uuid.NewV4().String()
	bA := mustPutBinding(t, b.s, req, sessA, nil)
	dec1 := mustAskDecision(t, b, req, "unk-rec-1")
	nA := mustListNotifs(t, b.s, NotificationQuery{RequestID: req, State: domain.NotificationStatePending}).Notifications[0]
	cA := mustClaimNotif(t, b.s, nA, "rx-a")
	unkA := mustRecordAttempt(t, b.s, nA.ID, cA.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout,
	})
	// Rebind A -> B while unknown: dec1 is NOT duplicated on B, while unstarted dec2 materializes on B.
	dec2 := mustAskDecision(t, b, req, "unk-rec-2")
	bB := mustPutBinding(t, b.s, req, sessB, &bA.Version)
	pageAfterRebind := mustListNotifs(t, b.s, NotificationQuery{BindingID: bB.ID, ActiveOnly: true})
	if len(pageAfterRebind.Notifications) != 1 || pageAfterRebind.Notifications[0].DecisionID != dec2.ID {
		t.Fatalf("unknown dec1 bypassed on rebind or dec2 missing: %+v", pageAfterRebind.Notifications)
	}
	mustAnswerDecision(t, b, req, dec2)

	// Delete binding -> resolve(pending) rejected 409 (no active binding, revoked binding never revived).
	if _, err := b.s.DeleteNotificationBinding(t.Context(), req, uuid.NewV4().String(), &bB.Version); err != nil {
		t.Fatal(err)
	}
	_, err := b.s.ResolveNotification(t.Context(), unkA.Notification.ID, uuid.NewV4().String(), ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: unkA.Notification.Version,
	})
	assertDomainErrorCode(t, err, "conflict")

	// PUT same sessA: old unknown row still blocks automatic creation on new binding until explicit resolve(pending).
	bNewA := mustPutBinding(t, b.s, req, sessA, nil)
	if pageNewA := mustListNotifs(t, b.s, NotificationQuery{BindingID: bNewA.ID, ActiveOnly: true}); len(pageNewA.Notifications) != 0 {
		t.Fatalf("old unknown dec1 bypassed after DELETE+PUT same sessA: %+v", pageNewA.Notifications)
	}
	resA := mustResolveNotif(t, b.s, unkA.Notification.ID, domain.NotificationResolvePending, unkA.Notification.Version)
	if resA.State != domain.NotificationStateSuperseded || resA.BindingID != bA.ID || resA.SessionID != sessA ||
		resA.SupersededReason != domain.NotificationSupersededBindingRevoked || resA.ReplacementNotificationID == "" {
		t.Fatalf("unexpected superseded notification after DELETE+PUT resolve(pending): %+v", resA)
	}
	detA, err := b.s.GetNotification(t.Context(), unkA.Notification.ID)
	if err != nil || len(detA.Attempts) != 1 || detA.Attempts[0].Resolution != domain.NotificationResolvePending || detA.Attempts[0].ResolvedAt == nil {
		t.Fatalf("unexpected attempt resolution metadata: %+v %v", detA, err)
	}
	assertCrossTargetUnknownResolvePending(t, b, req, dec1.ID, bNewA, sessA, sessB, resA.ReplacementNotificationID)
}

func assertCrossTargetUnknownResolvePending(t *testing.T, b *reviewStoreBoard, req, dec1ID string, bNewA domain.NotificationBinding, sessA, sessB, repAID string) {
	t.Helper()
	repA, err := b.s.GetNotification(t.Context(), repAID)
	if err != nil || repA.Notification.BindingID != bNewA.ID || repA.Notification.SessionID != sessA ||
		repA.Notification.State != domain.NotificationStatePending || repA.Notification.DecisionID != dec1ID {
		t.Fatalf("unexpected replacement notification on bNewA: %+v %v", repA, err)
	}
	// Repeat A -> unknown -> PUT B -> explicit resolve(pending) -> ONE pending on B with binding_changed.
	cNewA := mustClaimNotif(t, b.s, repA.Notification, "rx-a2")
	unkNewA := mustRecordAttempt(t, b.s, repA.Notification.ID, cNewA.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownInterrupted,
	})
	bFinalB := mustPutBinding(t, b.s, req, sessB, &bNewA.Version)
	resB := mustResolveNotif(t, b.s, unkNewA.Notification.ID, domain.NotificationResolvePending, unkNewA.Notification.Version)
	if resB.SupersededReason != domain.NotificationSupersededBindingChanged || resB.ReplacementNotificationID == "" {
		t.Fatalf("expected binding_changed + replacement on A->B resolve(pending): %+v", resB)
	}
	repB, err := b.s.GetNotification(t.Context(), resB.ReplacementNotificationID)
	if err != nil || repB.Notification.BindingID != bFinalB.ID || repB.Notification.SessionID != sessB || repB.Notification.State != domain.NotificationStatePending {
		t.Fatalf("unexpected replacement notification on sessB: %+v %v", repB, err)
	}
}

func assertRetryableFailureHandoffOnRebind(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	req := b.startWithReadyWorkspace()
	sessA := uuid.NewV4().String()
	sessB := uuid.NewV4().String()
	sessC := uuid.NewV4().String()
	bA := mustPutBinding(t, b.s, req, sessA, nil)
	dec := mustAskDecision(t, b, req, "deliv-handoff")
	nA := mustListNotifs(t, b.s, NotificationQuery{RequestID: req, State: domain.NotificationStatePending}).Notifications[0]

	// Start delivering on A, rebind A -> B (no parallel pending in B), then confirmed non-delivery -> supersedes A + creates pending in B.
	cA := mustClaimNotif(t, b.s, nA, "rx-a")
	bB := mustPutBinding(t, b.s, req, sessB, &bA.Version)
	if pageB := mustListNotifs(t, b.s, NotificationQuery{BindingID: bB.ID, ActiveOnly: true}); len(pageB.Notifications) != 0 {
		t.Fatalf("delivering on sessA bypassed into sessB: %+v", pageB.Notifications)
	}
	finA := mustRecordAttempt(t, b.s, nA.ID, cA.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionClosed,
	})
	if finA.Notification.State != domain.NotificationStateSuperseded || finA.Notification.SessionID != sessA ||
		finA.Notification.SupersededReason != domain.NotificationSupersededBindingChanged || finA.Notification.ReplacementNotificationID == "" {
		t.Fatalf("expected superseded handoff with replacement_notification_id: %+v", finA.Notification)
	}
	repB, err := b.s.GetNotification(t.Context(), finA.Notification.ReplacementNotificationID)
	if err != nil || repB.Notification.BindingID != bB.ID || repB.Notification.SessionID != sessB ||
		repB.Notification.State != domain.NotificationStatePending || repB.Notification.DecisionID != dec.ID {
		t.Fatalf("expected replacement pending on sessB: %+v %v", repB, err)
	}

	// Delivering on B -> DELETE binding (unbound) -> retryable_failure -> supersedes without replacement; subsequent PUT C creates 1 pending.
	cB := mustClaimNotif(t, b.s, repB.Notification, "rx-b")
	if _, err := b.s.DeleteNotificationBinding(t.Context(), req, uuid.NewV4().String(), &bB.Version); err != nil {
		t.Fatal(err)
	}
	finB := mustRecordAttempt(t, b.s, repB.Notification.ID, cB.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionUnavailable,
	})
	if finB.Notification.State != domain.NotificationStateSuperseded || finB.Notification.ReplacementNotificationID != "" {
		t.Fatalf("unbound retryable_failure must not create replacement: %+v", finB.Notification)
	}
	bC := mustPutBinding(t, b.s, req, sessC, nil)
	pageC := mustListNotifs(t, b.s, NotificationQuery{BindingID: bC.ID, ActiveOnly: true})
	if len(pageC.Notifications) != 1 || pageC.Notifications[0].DecisionID != dec.ID {
		t.Fatalf("expected 1 pending notification after unbound retryable_failure + PUT sessC: %+v", pageC.Notifications)
	}

	// Delivering on C -> rebind to A -> decision answered -> retryable_failure -> supersedes without replacement.
	cC := mustClaimNotif(t, b.s, pageC.Notifications[0], "rx-c")
	bFinalA := mustPutBinding(t, b.s, req, sessA, &bC.Version)
	mustAnswerDecision(t, b, req, dec)
	finC := mustRecordAttempt(t, b.s, pageC.Notifications[0].ID, cC.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	if finC.Notification.State != domain.NotificationStateSuperseded || finC.Notification.ReplacementNotificationID != "" {
		t.Fatalf("answered decision retryable_failure must not create replacement: %+v", finC.Notification)
	}
	if activeA := mustListNotifs(t, b.s, NotificationQuery{BindingID: bFinalA.ID, ActiveOnly: true}); len(activeA.Notifications) != 0 {
		t.Fatalf("answered decision materialized replacement on bFinalA: %+v", activeA.Notifications)
	}
}

func assertDismissedAndAnsweredRecoveryGuards(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	req := b.startWithReadyWorkspace()
	sessA := uuid.NewV4().String()
	sessB := uuid.NewV4().String()
	bA := mustPutBinding(t, b.s, req, sessA, nil)

	// Answered while unknown on revoked binding -> resolve(pending) 409; resolve(dismissed) records attempt resolution.
	decAns := mustAskDecision(t, b, req, "ans-unk-rebind")
	nAns := mustListNotifs(t, b.s, NotificationQuery{RequestID: req, State: domain.NotificationStatePending}).Notifications[0]
	cAns := mustClaimNotif(t, b.s, nAns, "rx")
	unkAns := mustRecordAttempt(t, b.s, nAns.ID, cAns.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptUnknown})
	bB := mustPutBinding(t, b.s, req, sessB, &bA.Version)
	mustAnswerDecision(t, b, req, decAns)
	_, err := b.s.ResolveNotification(t.Context(), nAns.ID, uuid.NewV4().String(), ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: unkAns.Notification.Version + 1,
	})
	assertDomainErrorCode(t, err, "conflict")
	disAns := mustResolveNotif(t, b.s, nAns.ID, domain.NotificationResolveDismissed, unkAns.Notification.Version+1)
	if disAns.State != domain.NotificationStateDismissed || disAns.SupersededAt == nil {
		t.Fatalf("expected dismissed with superseded_at preserved: %+v", disAns)
	}
	detAns, err := b.s.GetNotification(t.Context(), nAns.ID)
	if err != nil || detAns.Attempts[0].Resolution != domain.NotificationResolveDismissed || detAns.Attempts[0].ResolvedAt == nil {
		t.Fatalf("expected attempt resolution=dismissed: %+v %v", detAns, err)
	}

	// Open decision dismissed on B -> DELETE + PUT same B -> stays dismissed on B and never recreates.
	decDis := mustAskDecision(t, b, req, "open-dis-rebind")
	nDis := mustListNotifs(t, b.s, NotificationQuery{BindingID: bB.ID, State: domain.NotificationStatePending}).Notifications[0]
	cDis := mustClaimNotif(t, b.s, nDis, "rx")
	unkDis := mustRecordAttempt(t, b.s, nDis.ID, cDis.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptUnknown})
	disOpen := mustResolveNotif(t, b.s, nDis.ID, domain.NotificationResolveDismissed, unkDis.Notification.Version)
	if disOpen.State != domain.NotificationStateDismissed {
		t.Fatalf("expected dismissed: %+v", disOpen)
	}
	if _, err := b.s.DeleteNotificationBinding(t.Context(), req, uuid.NewV4().String(), &bB.Version); err != nil {
		t.Fatal(err)
	}
	bB2 := mustPutBinding(t, b.s, req, sessB, nil)
	if pageB2 := mustListNotifs(t, b.s, NotificationQuery{BindingID: bB2.ID}); len(pageB2.Notifications) != 0 {
		t.Fatalf("dismissed notification for %s recreated on PUT: %+v", decDis.ID, pageB2.Notifications)
	}
}

func assertLateBindingACPBlocks(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	// Cleared ACP block does NOT appear on late binding; subsequent active ACP block DOES appear.
	reqACP := b.startWithReadyWorkspace()
	a1, err := b.s.ClaimACP(t.Context(), b.projectID)
	if err != nil || a1 == nil {
		t.Fatal(err)
	}
	if err := b.s.FinishACP(t.Context(), a1, "setup error"); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqACP, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "unblock"})
	b1 := mustPutBinding(t, b.s, reqACP, uuid.NewV4().String(), nil)
	if page := mustListNotifs(t, b.s, NotificationQuery{BindingID: b1.ID}); len(page.Notifications) != 0 {
		t.Fatalf("cleared ACP block appeared on late bind: %+v", page.Notifications)
	}
	a2, err := b.s.ClaimACP(t.Context(), b.projectID)
	if err != nil || a2 == nil {
		t.Fatal(err)
	}
	if err := b.s.FinishACP(t.Context(), a2, "setup error 2"); err != nil {
		t.Fatal(err)
	}
	if page := mustListNotifs(t, b.s, NotificationQuery{BindingID: b1.ID}); len(page.Notifications) != 1 || page.Notifications[0].BlockSource != domain.RequestBlockSourceACP {
		t.Fatalf("expected active ACP block notification, got %+v", page.Notifications)
	}
}

func assertLateBindingReviewBlocksAndClosed(t *testing.T, b *reviewStoreBoard) {
	t.Helper()
	// Degraded review (below limit) + review error deduplication + cleared review + closed request.
	reqRev := b.startWithReadyWorkspace()
	var card domain.RequestCard
	if err := json.Unmarshal(b.mutate(reqRev, domain.Coordinator, "", "add-card", RequestInput{Title: "C"}).Body, &card); err != nil {
		t.Fatal(err)
	}
	b.mutate(reqRev, card.ID, card.ID, "move", RequestInput{State: "development", ExpectedVersion: 1})
	rev := strings.Repeat("e", 40)
	b.mutate(reqRev, card.ID, card.ID, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: rev})
	b.mutate(reqRev, domain.Coordinator, card.ID, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})

	// Degraded round (< maxRounds=3).
	rv1 := mustRequestReview(t, b, reqRev, rev, "ok", "", []string{card.ID + "@4"})
	exit0 := 0
	mustClaimAndFinishReview(t, b, 3, ReviewFinish{
		State: domain.RequestReviewDegraded, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 1, Degraded: []string{"peer"}},
	})
	bindRev := mustPutBinding(t, b.s, reqRev, uuid.NewV4().String(), nil)
	pageDeg := mustListNotifs(t, b.s, NotificationQuery{BindingID: bindRev.ID, ActiveOnly: true})
	if len(pageDeg.Notifications) != 1 || pageDeg.Notifications[0].BlockSource != domain.RequestBlockSourceReview || pageDeg.Notifications[0].ReviewID != rv1.ID || pageDeg.Notifications[0].ReviewState != "degraded" {
		t.Fatalf("expected degraded review notification, got %+v", pageDeg.Notifications)
	}

	// Next round supersedes degraded notification; error round emits ONE review block (no duplicate ACP block).
	rv2 := mustRequestReview(t, b, reqRev, rev, "retry", rv1.ID, nil)
	mustClaimAndFinishReview(t, b, 4, ReviewFinish{State: domain.RequestReviewError, StopReason: "tool failed"})
	pageErr := mustListNotifs(t, b.s, NotificationQuery{BindingID: bindRev.ID, ActiveOnly: true})
	if len(pageErr.Notifications) != 1 || pageErr.Notifications[0].ReviewID != rv2.ID || pageErr.Notifications[0].Participant != domain.Coordinator {
		t.Fatalf("expected single review error notification, got %+v", pageErr.Notifications)
	}
	bindErrLate := mustPutBinding(t, b.s, reqRev, uuid.NewV4().String(), &bindRev.Version)
	pageErrLate := mustListNotifs(t, b.s, NotificationQuery{BindingID: bindErrLate.ID, ActiveOnly: true})
	if len(pageErrLate.Notifications) != 1 || pageErrLate.Notifications[0].BlockSource != domain.RequestBlockSourceReview {
		t.Fatalf("late bind duplicated coordinator review block: %+v", pageErrLate.Notifications)
	}

	// Unblock coordinator, pass review, close request, then late-bind -> ONLY request_completed.
	b.mutate(reqRev, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "retry review"})
	if pageAfterUnblock := mustListNotifs(t, b.s, NotificationQuery{BindingID: bindErrLate.ID, ActiveOnly: true}); len(pageAfterUnblock.Notifications) != 0 {
		t.Fatalf("cleared review block remained active: %+v", pageAfterUnblock.Notifications)
	}
	mustRequestReview(t, b, reqRev, rev, "retry", rv2.ID, nil)
	mustClaimAndFinishReview(t, b, 5, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &exit0, GatePassed: true,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
	})
	b.mutate(reqRev, domain.Coordinator, "", "close", RequestInput{Revision: rev, Verification: "verified", Summary: "closed after review", CardVersions: []string{card.ID + "@4"}})

	bindClosedLate := mustPutBinding(t, b.s, reqRev, uuid.NewV4().String(), &bindErrLate.Version)
	pageClosed := mustListNotifs(t, b.s, NotificationQuery{BindingID: bindClosedLate.ID})
	if len(pageClosed.Notifications) != 1 || pageClosed.Notifications[0].Kind != domain.NotificationKindRequestCompleted || pageClosed.Notifications[0].Revision != rev {
		t.Fatalf("expected single request_completed notification on closed late bind, got %+v", pageClosed.Notifications)
	}
}

func TestNotificationDeliveryStateMachineRacesAndRecovery(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqID := b.startWithReadyWorkspace()
	sess1 := uuid.NewV4().String()
	sess2 := uuid.NewV4().String()
	bind := mustPutBinding(t, b.s, reqID, sess1, nil)

	dec1 := mustAskDecision(t, b, reqID, "race")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID}).Notifications[0]

	// Concurrent claims -> exactly 1 succeeds.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var successes int
	var conflicts int
	var claimed domain.NotificationClaimResult
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := b.s.ClaimNotification(t.Context(), n1.ID, uuid.NewV4().String(), ClaimNotificationInput{
				ExpectedVersion: n1.Version,
				BindingID:       bind.ID,
				SessionID:       sess1,
				ReceiverID:      []string{"rx-0", "rx-1"}[idx],
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				successes++
				_ = json.Unmarshal(res.Body, &claimed)
			} else {
				var de *domain.Error
				if errors.As(err, &de) && de.Code == "conflict" {
					conflicts++
				}
			}
		}(i)
	}
	wg.Wait()
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent claim results: successes=%d conflicts=%d", successes, conflicts)
	}

	// Retryable failure preserves wait and moves back to pending; queued does not confirm; ConfirmNotification sets confirmed_at once.
	retried := mustRecordAttempt(t, b.s, n1.ID, claimed.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	if retried.Notification.State != domain.NotificationStatePending || retried.Notification.LastFailureReason != domain.NotificationFailureSessionBusy {
		t.Fatalf("unexpected retryable_failure transition: %+v", retried.Notification)
	}
	claim2 := mustClaimNotif(t, b.s, retried.Notification, "rx-2")
	queued := mustRecordAttempt(t, b.s, n1.ID, claim2.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	if queued.Notification.ConfirmedAt != nil {
		t.Fatalf("queued must leave confirmed_at nil: %+v", queued.Notification)
	}
	confirmed := mustConfirmNotif(t, b.s, n1.ID, queued.Notification.Version)
	if confirmed.ConfirmedAt == nil || confirmed.ConfirmedBy != "explicit_confirm" {
		t.Fatalf("confirm failed: %+v", confirmed)
	}
	_, err := b.s.ConfirmNotification(t.Context(), n1.ID, uuid.NewV4().String(), ConfirmNotificationInput{ExpectedVersion: confirmed.Version})
	assertDomainErrorCode(t, err, "conflict")
	mustAnswerDecision(t, b, reqID, dec1)

	// Stale claim rejected when target changes between read and claim.
	dec2 := mustAskDecision(t, b, reqID, "target-race")
	staleN2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	mustPutBinding(t, b.s, reqID, sess2, &bind.Version)
	_, err = b.s.ClaimNotification(t.Context(), staleN2.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: staleN2.Version, BindingID: bind.ID, SessionID: sess1,
	})
	assertDomainErrorCode(t, err, "conflict")

	// Daemon restart recovery: delivering -> unknown (daemon_restart), stale attempt rejected, resolve(pending) re-enables.
	freshN2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	claimN2 := mustClaimNotif(t, b.s, freshN2, "rx-restart")
	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.RecordNotificationAttempt(t.Context(), freshN2.ID, claimN2.Attempt.ID, uuid.NewV4().String(), RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	assertDomainErrorCode(t, err, "conflict")
	detAfterRestart, err := b.s.GetNotification(t.Context(), freshN2.ID)
	if err != nil || detAfterRestart.Notification.State != domain.NotificationStateUnknown || detAfterRestart.Notification.UnknownReason != domain.NotificationUnknownDaemonRestart {
		t.Fatalf("unexpected restart state: %+v %v", detAfterRestart, err)
	}
	requeuedN2 := mustResolveNotif(t, b.s, freshN2.ID, domain.NotificationResolvePending, detAfterRestart.Notification.Version)

	// Live vanished receiver: delivering -> resolve(unknown), stale attempt rejected.
	claimN2Live := mustClaimNotif(t, b.s, requeuedN2, "rx-vanished")
	unkLive := mustResolveNotif(t, b.s, freshN2.ID, domain.NotificationResolveUnknown, claimN2Live.Notification.Version)
	if unkLive.UnknownReason != domain.NotificationUnknownAbandonedAttempt {
		t.Fatalf("expected abandoned_attempt, got %+v", unkLive)
	}
	_, err = b.s.RecordNotificationAttempt(t.Context(), freshN2.ID, claimN2Live.Attempt.ID, uuid.NewV4().String(), RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptConfirmed})
	assertDomainErrorCode(t, err, "conflict")
	// Requeue then answer while pending -> superseded, claim rejected.
	requeuedAgain := mustResolveNotif(t, b.s, freshN2.ID, domain.NotificationResolvePending, unkLive.Version)
	mustAnswerDecision(t, b, reqID, dec2)
	supDetail, err := b.s.GetNotification(t.Context(), requeuedAgain.ID)
	if err != nil || supDetail.Notification.State != domain.NotificationStateSuperseded || supDetail.Notification.SupersededAt == nil {
		t.Fatalf("expected superseded on answer while pending: %+v %v", supDetail, err)
	}
	_, err = b.s.ClaimNotification(t.Context(), supDetail.Notification.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: supDetail.Notification.Version, BindingID: supDetail.Notification.BindingID, SessionID: sess2,
	})
	assertDomainErrorCode(t, err, "conflict")

	assertObsolescenceAndIdempotency(t, b, reqID)
}

func assertObsolescenceAndIdempotency(t *testing.T, b *reviewStoreBoard, reqID string) {
	t.Helper()
	// Answer while delivering: queued outcome succeeds preserving superseded_at; retryable_failure moves straight to superseded (no retry).
	decA := mustAskDecision(t, b, reqID, "obs-queued")
	nA := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	cA := mustClaimNotif(t, b.s, nA, "rx")
	mustAnswerDecision(t, b, reqID, decA)
	finA := mustRecordAttempt(t, b.s, nA.ID, cA.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	if finA.Notification.State != domain.NotificationStateQueued || finA.Notification.SupersededAt == nil {
		t.Fatalf("expected queued with superseded_at preserved: %+v", finA.Notification)
	}

	decB := mustAskDecision(t, b, reqID, "obs-noretry")
	nB := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	cB := mustClaimNotif(t, b.s, nB, "rx")
	mustAnswerDecision(t, b, reqID, decB)
	finB := mustRecordAttempt(t, b.s, nB.ID, cB.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionUnavailable,
	})
	if finB.Notification.State != domain.NotificationStateSuperseded || finB.Notification.SupersededAt == nil {
		t.Fatalf("expected direct superseded on retryable_failure of answered decision: %+v", finB.Notification)
	}

	// Answer while unknown: resolve(pending) rejected 409; resolve(dismissed) allowed.
	decC := mustAskDecision(t, b, reqID, "obs-unknown")
	nC := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	cC := mustClaimNotif(t, b.s, nC, "rx")
	unkC := mustRecordAttempt(t, b.s, nC.ID, cC.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptUnknown})
	mustAnswerDecision(t, b, reqID, decC)
	detC, err := b.s.GetNotification(t.Context(), nC.ID)
	if err != nil || detC.Notification.State != domain.NotificationStateUnknown || detC.Notification.SupersededAt == nil {
		t.Fatalf("expected unknown with superseded_at: %+v %v", detC, err)
	}
	_, err = b.s.ResolveNotification(t.Context(), nC.ID, uuid.NewV4().String(), ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: detC.Notification.Version,
	})
	assertDomainErrorCode(t, err, "conflict")
	disC := mustResolveNotif(t, b.s, unkC.Notification.ID, domain.NotificationResolveDismissed, detC.Notification.Version)
	if disC.State != domain.NotificationStateDismissed || disC.SupersededAt == nil || disC.DismissedAt == nil {
		t.Fatalf("expected dismissed preserving superseded_at: %+v", disC)
	}

	// Idempotency replay & conflict check on PutNotificationBinding.
	idemKey := uuid.NewV4().String()
	sessReplay := uuid.NewV4().String()
	reqIdem := b.startWithReadyWorkspace()
	r1, err := b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientAgterm, SessionID: sessReplay})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientAgterm, SessionID: sessReplay})
	if err != nil || string(r1.Body) != string(r2.Body) {
		t.Fatalf("idempotency replay mismatch: %s vs %s err=%v", r1.Body, r2.Body, err)
	}
	_, err = b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String()})
	assertDomainErrorCode(t, err, "conflict")

	// ACP block cleared while delivering -> no retry on retryable_failure.
	aBlk, err := b.s.ClaimACP(t.Context(), b.projectID)
	if err != nil || aBlk == nil {
		t.Fatalf("ClaimACP: %+v %v", aBlk, err)
	}
	if err := b.s.FinishACP(t.Context(), aBlk, "block while delivering"); err != nil {
		t.Fatal(err)
	}
	nBlk := mustListNotifs(t, b.s, NotificationQuery{RequestID: aBlk.RequestID, Kind: domain.NotificationKindWorkBlocked, State: domain.NotificationStatePending}).Notifications[0]
	cBlk := mustClaimNotif(t, b.s, nBlk, "rx")
	b.mutate(aBlk.RequestID, domain.RequestOwner, "", "message", RequestInput{Recipient: domain.Coordinator, Text: "unblock"})
	finBlk := mustRecordAttempt(t, b.s, nBlk.ID, cBlk.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	if finBlk.Notification.State != domain.NotificationStateSuperseded || finBlk.Notification.SupersededAt == nil {
		t.Fatalf("cleared ACP block must not return to pending: %+v", finBlk.Notification)
	}
}

func TestDecisionDeliveryMetricsAndOwnerWaitPreserved(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	req1, req2 := seedDecisionDeliveryMetricsFixture(t, b, base)
	assertDecisionDeliveryMetricsResults(t, b, base, req1, req2)
}

func seedDecisionDeliveryMetricsFixture(t *testing.T, b *reviewStoreBoard, base time.Time) (req1, req2 string) {
	t.Helper()
	req1 = b.startWithReadyWorkspace()
	sess1 := uuid.NewV4().String()
	sess2 := uuid.NewV4().String()
	bind1 := mustPutBinding(t, b.s, req1, sess1, nil)
	ts := func(sec int) string {
		return base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano)
	}

	// D1: created t=0, retried -> unknown -> cross-rebind resolve(pending) -> sess2 confirmed t=10s, answered t=25s (counted once).
	d1 := mustAskDecision(t, b, req1, "m1")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1}).Notifications[0]
	c1a := mustClaimNotif(t, b.s, n1, "rx")
	retried := mustRecordAttempt(t, b.s, n1.ID, c1a.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	c1b := mustClaimNotif(t, b.s, retried.Notification, "rx")
	unk1 := mustRecordAttempt(t, b.s, n1.ID, c1b.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout,
	})
	mustPutBinding(t, b.s, req1, sess2, &bind1.Version)
	res1 := mustResolveNotif(t, b.s, n1.ID, domain.NotificationResolvePending, unk1.Notification.Version)
	rep1, err := b.s.GetNotification(t.Context(), res1.ReplacementNotificationID)
	if err != nil {
		t.Fatal(err)
	}
	c1c := mustClaimNotif(t, b.s, rep1.Notification, "rx")
	mustRecordAttempt(t, b.s, rep1.Notification.ID, c1c.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptConfirmed})
	mustAnswerDecision(t, b, req1, d1)
	setDecisionTimes(t, b.s, d1.ID, ts(0), ts(25))
	setAttemptTimes(t, b.s, c1a.Attempt.ID, ts(1), ts(2), "")
	setAttemptTimes(t, b.s, c1b.Attempt.ID, ts(3), ts(4), ts(6))
	setNotifLifecycleTimes(t, b.s, n1.ID, ts(0), ts(3), "", "", "", ts(6), "")
	setAttemptTimes(t, b.s, c1c.Attempt.ID, ts(8), ts(10), "")
	setNotifLifecycleTimes(t, b.s, rep1.Notification.ID, ts(6), ts(8), "", ts(10), "", "", "")

	// D2: queued t=35s, answered t=50s (never confirmed) -> queued_unconfirmed.
	d2 := mustAskDecision(t, b, req1, "m2")
	n2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0]
	c2 := mustClaimNotif(t, b.s, n2, "rx")
	mustRecordAttempt(t, b.s, n2.ID, c2.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustAnswerDecision(t, b, req1, d2)
	setDecisionTimes(t, b.s, d2.ID, ts(30), ts(50))
	setAttemptTimes(t, b.s, c2.Attempt.ID, ts(32), ts(35), "")
	setNotifTimes(t, b.s, n2.ID, ts(31), ts(32), ts(35), "", "")

	// D3: answered t=65s, late confirmation t=70s -> answered_before_confirmation (no negative duration).
	d3 := mustAskDecision(t, b, req1, "m3")
	n3 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0]
	c3 := mustClaimNotif(t, b.s, n3, "rx")
	q3 := mustRecordAttempt(t, b.s, n3.ID, c3.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustAnswerDecision(t, b, req1, d3)
	mustConfirmNotif(t, b.s, n3.ID, q3.Notification.Version+1)
	setDecisionTimes(t, b.s, d3.ID, ts(60), ts(65))
	setAttemptTimes(t, b.s, c3.Attempt.ID, ts(62), ts(63), "")
	setNotifTimes(t, b.s, n3.ID, ts(61), ts(62), ts(63), ts(70), "")

	// Second request (unbound): D4 created t=80s (still open).
	req2 = b.startWithReadyWorkspace()
	d4 := mustAskDecision(t, b, req2, "m4")
	setDecisionTimes(t, b.s, d4.ID, ts(80), "")
	return req1, req2
}

func assertDecisionDeliveryMetricsResults(t *testing.T, b *reviewStoreBoard, base time.Time, req1, req2 string) {
	t.Helper()
	asOf := base.Add(100 * time.Second)
	assertReq1DecisionDelivery(t, b.s, req1, asOf)
	assertReq2DecisionDelivery(t, b.s, req2, asOf)
	assertProjectDeliveryWindows(t, b.s, b.projectID, base, asOf)
}

func assertReq1DecisionDelivery(t *testing.T, s *Store, req1 string, asOf time.Time) {
	t.Helper()
	req1Rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: req1, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	dd := req1Rep.DecisionDelivery
	if dd.TotalDecisions != 3 || dd.ConfirmedDecisions != 1 || dd.UnconfirmedDecisions != 2 ||
		dd.QueuedUnconfirmed != 1 || dd.AnsweredBeforeConfirmation != 1 {
		t.Fatalf("unexpected req1 decision_delivery counts: %+v", dd)
	}
	if dd.TimeToConfirmation.KnownCount != 1 || dd.TimeToConfirmation.UnknownCount != 2 || *dd.TimeToConfirmation.TotalMS != 10000 {
		t.Fatalf("unexpected time_to_confirmation: %+v", dd.TimeToConfirmation)
	}
	if dd.ConfirmationToAnswer.KnownCount != 1 || dd.ConfirmationToAnswer.UnknownCount != 2 || *dd.ConfirmationToAnswer.TotalMS != 15000 {
		t.Fatalf("unexpected confirmation_to_answer: %+v", dd.ConfirmationToAnswer)
	}
	if req1Rep.Waits.OwnerDecisionWaitMS != 50000 {
		t.Fatalf("owner_decision_wait_ms changed: got %d want 50000", req1Rep.Waits.OwnerDecisionWaitMS)
	}
}

func assertReq2DecisionDelivery(t *testing.T, s *Store, req2 string, asOf time.Time) {
	t.Helper()
	req2Rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: req2, Period: MetricsPeriod{AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	dd := req2Rep.DecisionDelivery
	if dd.TotalDecisions != 1 || dd.Unbound != 1 ||
		dd.TimeToConfirmation.TotalMS != nil || dd.ConfirmationToAnswer.TotalMS != nil {
		t.Fatalf("unexpected req2 decision_delivery: %+v", dd)
	}
}

func assertProjectDeliveryWindows(t *testing.T, s *Store, projectID string, base, asOf time.Time) {
	t.Helper()
	t0 := base
	t1 := base.Add(30 * time.Second)
	t2 := base.Add(100 * time.Second)
	pW1, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projectID, Period: MetricsPeriod{From: &t0, To: &t1, AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	pW2, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projectID, Period: MetricsPeriod{From: &t1, To: &t2, AsOf: asOf}})
	if err != nil {
		t.Fatal(err)
	}
	if pW1.DecisionDelivery.TotalDecisions != 1 || pW1.DecisionDelivery.ConfirmedDecisions != 1 ||
		pW1.DecisionDelivery.TimeToConfirmation.KnownCount != 1 || *pW1.DecisionDelivery.TimeToConfirmation.TotalMS != 10000 ||
		pW2.DecisionDelivery.TotalDecisions != 3 || pW2.DecisionDelivery.ConfirmedDecisions != 0 ||
		pW2.DecisionDelivery.UnconfirmedDecisions != 3 || pW2.DecisionDelivery.QueuedUnconfirmed != 1 ||
		pW2.DecisionDelivery.AnsweredBeforeConfirmation != 1 || pW2.DecisionDelivery.Unbound != 1 ||
		pW2.DecisionDelivery.Pending != 0 || pW2.DecisionDelivery.UnknownOutcome != 0 ||
		pW2.DecisionDelivery.TimeToConfirmation.TotalMS != nil {
		t.Fatalf("unexpected adjacent project delivery windows: w1=%+v w2=%+v", pW1.DecisionDelivery, pW2.DecisionDelivery)
	}
}

func TestDecisionDeliveryHistoricalWindowBreakdown(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	req := b.startWithReadyWorkspace()
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	ts := func(sec int) string {
		return base.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano)
	}
	sess1 := uuid.NewV4().String()
	sess2 := uuid.NewV4().String()
	bind1 := mustPutBinding(t, b.s, req, sess1, nil)
	d := mustAskDecision(t, b, req, "hist")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req}).Notifications[0]

	// Attempt 1 (10s..20s -> unknown), resolved pending in-place at 30s.
	c1 := mustClaimNotif(t, b.s, n1, "rx-1")
	u1 := mustRecordAttempt(t, b.s, n1.ID, c1.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout,
	})
	p1 := mustResolveNotif(t, b.s, n1.ID, domain.NotificationResolvePending, u1.Notification.Version)
	// Attempt 2 (40s..50s -> unknown), rebind + resolved pending at 60s -> n2 created at 60s.
	c2 := mustClaimNotif(t, b.s, p1, "rx-2")
	u2 := mustRecordAttempt(t, b.s, n1.ID, c2.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownInterrupted,
	})
	mustPutBinding(t, b.s, req, sess2, &bind1.Version)
	res2 := mustResolveNotif(t, b.s, n1.ID, domain.NotificationResolvePending, u2.Notification.Version)
	// n2: attempt 3 (70s..80s -> queued), confirmed at 90s, decision answered at 100s.
	n2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req, ActiveOnly: true}).Notifications[0]
	c3 := mustClaimNotif(t, b.s, n2, "rx-3")
	q3 := mustRecordAttempt(t, b.s, n2.ID, c3.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustConfirmNotif(t, b.s, n2.ID, q3.Notification.Version)
	mustAnswerDecision(t, b, req, d)

	setDecisionTimes(t, b.s, d.ID, ts(0), ts(100))
	setAttemptTimes(t, b.s, c1.Attempt.ID, ts(10), ts(20), ts(30))
	setAttemptTimes(t, b.s, c2.Attempt.ID, ts(40), ts(50), ts(60))
	setNotifLifecycleTimes(t, b.s, n1.ID, ts(0), ts(40), "", "", "", ts(60), ts(60))
	setAttemptTimes(t, b.s, c3.Attempt.ID, ts(70), ts(80), "")
	setNotifLifecycleTimes(t, b.s, res2.ReplacementNotificationID, ts(60), ts(70), ts(80), ts(90), "", "", "")

	assertHistoricalBreakdownWindows(t, b.s, b.projectID, req, base)
}

func assertHistoricalBreakdownWindows(t *testing.T, s *Store, projectID, reqID string, base time.Time) {
	t.Helper()
	asOf := base.Add(200 * time.Second)
	cases := []struct {
		name      string
		cutSec    int
		confirmed int
		pending   int
		deliv     int
		unknown   int
		queued    int
		sup       int
		t2cMS     *int64
		c2aMS     *int64
	}{
		{name: "before_first_attempt", cutSec: 5, pending: 1},
		{name: "during_first_attempt", cutSec: 15, deliv: 1},
		{name: "after_first_unknown_before_resolve", cutSec: 25, unknown: 1},
		{name: "after_inplace_resolve_pending", cutSec: 35, pending: 1},
		{name: "during_second_attempt", cutSec: 45, deliv: 1},
		{name: "after_second_unknown_before_rebind_resolve", cutSec: 55, unknown: 1},
		{name: "after_rebind_resolve_pending", cutSec: 65, pending: 1},
		{name: "during_replacement_attempt", cutSec: 75, deliv: 1},
		{name: "after_queued_before_confirm", cutSec: 85, queued: 1},
		{name: "after_confirm_before_answer", cutSec: 95, confirmed: 1, t2cMS: int64Ptr(90000)},
		{name: "after_answer", cutSec: 105, confirmed: 1, t2cMS: int64Ptr(90000), c2aMS: int64Ptr(10000)},
	}
	for _, tc := range cases {
		to := base.Add(time.Duration(tc.cutSec) * time.Second)
		period := MetricsPeriod{From: &base, To: &to, AsOf: asOf}
		rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID, Period: period})
		if err != nil {
			t.Fatalf("%s RequestMetrics: %v", tc.name, err)
		}
		pRep, err := s.ProjectMetrics(t.Context(), ProjectMetricsQuery{ProjectID: projectID, Period: period})
		if err != nil {
			t.Fatalf("%s ProjectMetrics: %v", tc.name, err)
		}
		if !reflect.DeepEqual(rep.DecisionDelivery, pRep.DecisionDelivery) {
			t.Fatalf("%s project/request mismatch: req=%+v proj=%+v", tc.name, rep.DecisionDelivery, pRep.DecisionDelivery)
		}
		dd := rep.DecisionDelivery
		if dd.TotalDecisions != 1 || dd.ConfirmedDecisions != tc.confirmed || dd.Pending != tc.pending ||
			dd.Delivering != tc.deliv || dd.UnknownOutcome != tc.unknown || dd.QueuedUnconfirmed != tc.queued ||
			dd.DismissedOrSuperseded != tc.sup || !equalInt64Ptr(dd.TimeToConfirmation.TotalMS, tc.t2cMS) ||
			!equalInt64Ptr(dd.ConfirmationToAnswer.TotalMS, tc.c2aMS) {
			t.Fatalf("%s unexpected historical decision_delivery: %+v", tc.name, dd)
		}
	}
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func int64Ptr(v int64) *int64 {
	return &v
}

func setDecisionTimes(t *testing.T, s *Store, decisionID, createdAt, answeredAt string) {
	t.Helper()
	var raw []byte
	if err := s.db.QueryRowContext(t.Context(), "SELECT record FROM request_decisions WHERE id=?", decisionID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var d domain.RequestDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	d.CreatedAt = createdAt
	d.AnsweredAt = answeredAt
	updated, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE request_decisions SET record=? WHERE id=?", string(updated), decisionID); err != nil {
		t.Fatal(err)
	}
}

func setNotifTimes(t *testing.T, s *Store, notifID, createdAt, lastAttemptAt, queuedAt, confirmedAt, dismissedAt string) {
	t.Helper()
	setNotifLifecycleTimes(t, s, notifID, createdAt, lastAttemptAt, queuedAt, confirmedAt, dismissedAt, "", "")
}

func setNotifLifecycleTimes(t *testing.T, s *Store, notifID, createdAt, lastAttemptAt, queuedAt, confirmedAt, dismissedAt, supersededAt, resolvedAt string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE request_notifications
 SET created_at=?, last_attempt_at=?, queued_at=?, confirmed_at=?, dismissed_at=?, superseded_at=?, resolved_at=?
 WHERE id=?`,
		createdAt, nullable(lastAttemptAt), nullable(queuedAt), nullable(confirmedAt), nullable(dismissedAt), nullable(supersededAt), nullable(resolvedAt), notifID); err != nil {
		t.Fatal(err)
	}
}

func setAttemptTimes(t *testing.T, s *Store, attemptID, startedAt, finishedAt, resolvedAt string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE request_notification_attempts
 SET started_at=?, finished_at=?, resolved_at=?
 WHERE id=?`,
		startedAt, nullable(finishedAt), nullable(resolvedAt), attemptID); err != nil {
		t.Fatal(err)
	}
}

func TestGetNotificationPagePaginationAndZeroLimit(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqID := b.startWithReadyWorkspace()
	sessID := uuid.NewV4().String()
	mustPutBinding(t, b.s, reqID, sessID, nil)
	mustAskDecision(t, b, reqID, "Paginated attempts?")

	n := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID}).Notifications[0]
	for i := range 3 {
		c := mustClaimNotif(t, b.s, n, fmt.Sprintf("rx-%d", i+1))
		var res RecordNotificationAttemptInput
		if i < 2 {
			res = RecordNotificationAttemptInput{
				Outcome:       domain.NotificationAttemptRetryableFailure,
				FailureReason: domain.NotificationFailureSessionBusy,
			}
		} else {
			res = RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued}
		}
		updated := mustRecordAttempt(t, b.s, n.ID, c.Attempt.ID, res)
		n = updated.Notification
	}

	// attempts_limit=0 omits attempt rows while accurately reporting HasMoreAttempts.
	zeroPage, err := b.s.GetNotificationPage(t.Context(), n.ID, NotificationDetailQuery{
		AttemptsAfter:    0,
		AttemptsLimit:    0,
		HasAttemptsLimit: true,
	})
	if err != nil {
		t.Fatalf("GetNotificationPage limit=0 failed: %v", err)
	}
	if zeroPage.Attempts == nil || len(zeroPage.Attempts) != 0 || zeroPage.NextAttemptsAfter != 0 || !zeroPage.HasMoreAttempts {
		t.Fatalf("unexpected limit=0 page: %+v", zeroPage)
	}
	assertStoreNotificationPagesAndBounds(t, b.s, n.ID)
}

func assertStoreNotificationPagesAndBounds(t *testing.T, s *Store, notifID string) {
	t.Helper()
	zeroTail, err := s.GetNotificationPage(t.Context(), notifID, NotificationDetailQuery{
		AttemptsAfter:    3,
		AttemptsLimit:    0,
		HasAttemptsLimit: true,
	})
	if err != nil || len(zeroTail.Attempts) != 0 || zeroTail.NextAttemptsAfter != 3 || zeroTail.HasMoreAttempts {
		t.Fatalf("unexpected limit=0 tail page: %+v err=%v", zeroTail, err)
	}

	p1, err := s.GetNotificationPage(t.Context(), notifID, NotificationDetailQuery{AttemptsLimit: 2, HasAttemptsLimit: true})
	if err != nil || len(p1.Attempts) != 2 || p1.Attempts[0].AttemptNumber != 1 || p1.Attempts[1].AttemptNumber != 2 || p1.NextAttemptsAfter != 2 || !p1.HasMoreAttempts {
		t.Fatalf("unexpected page 1: %+v err=%v", p1, err)
	}
	p2, err := s.GetNotificationPage(t.Context(), notifID, NotificationDetailQuery{AttemptsAfter: p1.NextAttemptsAfter, AttemptsLimit: 2, HasAttemptsLimit: true})
	if err != nil || len(p2.Attempts) != 1 || p2.Attempts[0].AttemptNumber != 3 || p2.NextAttemptsAfter != 3 || p2.HasMoreAttempts {
		t.Fatalf("unexpected page 2: %+v err=%v", p2, err)
	}

	for _, bad := range []NotificationDetailQuery{
		{AttemptsAfter: -1},
		{AttemptsLimit: -1, HasAttemptsLimit: true},
		{AttemptsLimit: 501, HasAttemptsLimit: true},
	} {
		if _, err := s.GetNotificationPage(t.Context(), notifID, bad); err == nil {
			t.Fatalf("expected validation error for %+v", bad)
		}
	}
}

func TestDeleteNotificationBindingArchivedProject(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	reqID := b.startWithReadyWorkspace()
	sessID := uuid.NewV4().String()
	bind := mustPutBinding(t, b.s, reqID, sessID, nil)
	mustAskDecision(t, b, reqID, "arch-unbind")
	n := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID}).Notifications[0]

	archiveProject(t, b.s, b.projectID, true)

	_, err := b.s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(), ExpectedVersion: &bind.Version,
	})
	assertDomainErrorCode(t, err, "conflict")

	badVer := bind.Version + 1
	_, err = b.s.DeleteNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), &badVer)
	assertDomainErrorCode(t, err, "conflict")

	delKey := uuid.NewV4().String()
	res1, err := b.s.DeleteNotificationBinding(t.Context(), reqID, delKey, &bind.Version)
	if err != nil {
		t.Fatalf("DeleteNotificationBinding in archived project: %v", err)
	}
	res2, err := b.s.DeleteNotificationBinding(t.Context(), reqID, delKey, &bind.Version)
	if err != nil || string(res1.Body) != string(res2.Body) {
		t.Fatalf("archived delete replay mismatch: %s vs %s err=%v", res1.Body, res2.Body, err)
	}
	_, err = b.s.DeleteNotificationBinding(t.Context(), reqID, delKey, nil)
	assertDomainErrorCode(t, err, "conflict")

	var revoked domain.NotificationBinding
	if err := json.Unmarshal(res1.Body, &revoked); err != nil {
		t.Fatal(err)
	}
	if revoked.Status != domain.NotificationBindingRevoked || revoked.Version != 2 {
		t.Fatalf("unexpected revoked binding: %+v", revoked)
	}
	assertArchivedUnbindSupersedesPendingAndBlocksClaim(t, b.s, reqID, sessID, n)
}

func assertArchivedUnbindSupersedesPendingAndBlocksClaim(t *testing.T, s *Store, reqID, sessID string, n domain.RequestNotification) {
	t.Helper()
	det, err := s.GetNotification(t.Context(), n.ID)
	if err != nil || det.Notification.State != domain.NotificationStateSuperseded ||
		det.Notification.SupersededReason != domain.NotificationSupersededBindingRevoked {
		t.Fatalf("pending not superseded on archived unbind: %+v err=%v", det, err)
	}
	_, err = s.ClaimNotification(t.Context(), n.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n.Version, BindingID: n.BindingID, SessionID: sessID,
	})
	assertDomainErrorCode(t, err, "conflict")
	_, err = s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientAgterm, SessionID: uuid.NewV4().String(),
	})
	assertDomainErrorCode(t, err, "conflict")
}

func TestClaimNotificationSerializesSameSessionAcrossRequests(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sessShared := uuid.NewV4().String()
	sessOther := uuid.NewV4().String()
	req1 := b.startWithReadyWorkspace()
	mustPutBinding(t, b.s, req1, sessShared, nil)
	mustAskDecision(t, b, req1, "shared-1")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1}).Notifications[0]

	req2 := b.startWithReadyWorkspace()
	mustPutBinding(t, b.s, req2, sessShared, nil)
	mustAskDecision(t, b, req2, "shared-2")
	n2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req2}).Notifications[0]

	req3 := b.startWithReadyWorkspace()
	mustPutBinding(t, b.s, req3, sessOther, nil)
	mustAskDecision(t, b, req3, "other-1")
	n3 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req3}).Notifications[0]

	winner, loser := raceSharedSessionClaim(t, b.s, n1, n2, sessShared)
	assertNotifUntouchedPending(t, b.s, loser.ID)

	// Repeat sequential claim on loser while winner is still delivering -> 409 conflict with winner ID without mutating loser.
	_, err := b.s.ClaimNotification(t.Context(), loser.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: loser.Version, BindingID: loser.BindingID, SessionID: sessShared, ReceiverID: "rx-seq",
	})
	assertSessionBlockedError(t, err, winner.Notification.ID)
	assertNotifUntouchedPending(t, b.s, loser.ID)

	// Claiming already-delivering winner itself fails as generic conflict without blocking_notification_id.
	_, err = b.s.ClaimNotification(t.Context(), winner.Notification.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: winner.Notification.Version, BindingID: winner.Notification.BindingID, SessionID: sessShared, ReceiverID: "rx-self",
	})
	assertConflictWithoutBlockingID(t, err)

	// Different session proceeds concurrently with zero interference.
	cOther := mustClaimNotif(t, b.s, n3, "rx-other")
	mustRecordAttempt(t, b.s, n3.ID, cOther.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})

	// Finish winner -> loser becomes claimable with unchanged version=1.
	mustRecordAttempt(t, b.s, winner.Notification.ID, winner.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptQueued,
	})
	cLoser := mustClaimNotif(t, b.s, loser, "rx-loser")
	// Resolve delivering -> unknown also frees the session slot for subsequent claims.
	mustResolveNotif(t, b.s, loser.ID, domain.NotificationResolveUnknown, cLoser.Notification.Version)
	mustAskDecision(t, b, req1, "shared-next")
	nextShared := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0]
	cNext := mustClaimNotif(t, b.s, nextShared, "rx-next")
	mustRecordAttempt(t, b.s, nextShared.ID, cNext.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	mustClaimNotif(t, b.s, mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0], "rx-after-retry")
}

func raceSharedSessionClaim(t *testing.T, s *Store, n1, n2 domain.RequestNotification, sessID string) (domain.NotificationClaimResult, domain.RequestNotification) {
	t.Helper()
	type outcome struct {
		res domain.NotificationClaimResult
		n   domain.RequestNotification
		err error
	}
	inputs := []domain.RequestNotification{n1, n2}
	results := make([]outcome, 2)
	var wg sync.WaitGroup
	for i, target := range inputs {
		wg.Add(1)
		go func(idx int, item domain.RequestNotification) {
			defer wg.Done()
			res, err := s.ClaimNotification(t.Context(), item.ID, uuid.NewV4().String(), ClaimNotificationInput{
				ExpectedVersion: item.Version, BindingID: item.BindingID, SessionID: sessID, ReceiverID: fmt.Sprintf("rx-%d", idx),
			})
			var parsed domain.NotificationClaimResult
			if err == nil {
				_ = json.Unmarshal(res.Body, &parsed)
			}
			results[idx] = outcome{res: parsed, n: item, err: err}
		}(i, target)
	}
	wg.Wait()
	switch {
	case results[0].err == nil && results[1].err != nil:
		assertSessionBlockedError(t, results[1].err, results[0].res.Notification.ID)
		return results[0].res, results[1].n
	case results[1].err == nil && results[0].err != nil:
		assertSessionBlockedError(t, results[0].err, results[1].res.Notification.ID)
		return results[1].res, results[0].n
	default:
		t.Fatalf("expected 1 winner and 1 conflict: r0=%+v r1=%+v", results[0], results[1])
		return domain.NotificationClaimResult{}, domain.RequestNotification{}
	}
}

func assertNotifUntouchedPending(t *testing.T, s *Store, notifID string) {
	t.Helper()
	det, err := s.GetNotification(t.Context(), notifID)
	if err != nil {
		t.Fatal(err)
	}
	if det.Notification.State != domain.NotificationStatePending || det.Notification.Version != 1 ||
		det.Notification.AttemptCount != 0 || len(det.Attempts) != 0 {
		t.Fatalf("busy session mutated pending notification: %+v", det)
	}
}

func spawnBoundDecisionNotif(t *testing.T, b *reviewStoreBoard, sessID, marker string) (string, domain.RequestDecision, domain.RequestNotification) {
	t.Helper()
	reqID := b.startWithReadyWorkspace()
	mustPutBinding(t, b.s, reqID, sessID, nil)
	dec := mustAskDecision(t, b, reqID, marker)
	n := mustListNotifs(t, b.s, NotificationQuery{RequestID: reqID, State: domain.NotificationStatePending}).Notifications[0]
	return reqID, dec, n
}

func TestNotificationDaemonRestartHoldsSessionReservationUntilResolve(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sessShared := uuid.NewV4().String()
	sessOther := uuid.NewV4().String()

	reqA, decA, nA := spawnBoundDecisionNotif(t, b, sessShared, "restart-A")
	_, _, nB := spawnBoundDecisionNotif(t, b, sessShared, "restart-B")
	_, _, nC := spawnBoundDecisionNotif(t, b, sessOther, "restart-C")

	// Claim A (delivering) -> daemon restart reconciles A to unknown/daemon_restart.
	mustClaimNotif(t, b.s, nA, "rx-restart-a")
	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	detA, err := b.s.GetNotification(t.Context(), nA.ID)
	if err != nil || detA.Notification.State != domain.NotificationStateUnknown ||
		detA.Notification.UnknownReason != domain.NotificationUnknownDaemonRestart ||
		len(detA.Attempts) != 1 || detA.Attempts[0].State != domain.NotificationAttemptUnknown ||
		detA.Attempts[0].UnknownReason != domain.NotificationUnknownDaemonRestart {
		t.Fatalf("unexpected restart detail for A: %+v err=%v", detA, err)
	}

	// B on same session is blocked with blocking_notification_id=nA.ID without mutating B; C on another session proceeds.
	_, err = b.s.ClaimNotification(t.Context(), nB.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nB.Version, BindingID: nB.BindingID, SessionID: sessShared, ReceiverID: "rx-b",
	})
	assertSessionBlockedError(t, err, nA.ID)
	assertNotifUntouchedPending(t, b.s, nB.ID)

	cC := mustClaimNotif(t, b.s, nC, "rx-c")
	mustRecordAttempt(t, b.s, nC.ID, cC.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})

	// Answering decision A and revoking binding A leaves nA in unknown/daemon_restart and STILL holds sessShared.
	mustAnswerDecision(t, b, reqA, decA)
	bA, found, err := loadActiveBindingTxOrLookup(t, b.s, reqA)
	if err != nil || !found {
		t.Fatalf("load active binding: %+v err=%v", bA, err)
	}
	if _, err := b.s.DeleteNotificationBinding(t.Context(), reqA, uuid.NewV4().String(), &bA.Version); err != nil {
		t.Fatal(err)
	}
	detA, err = b.s.GetNotification(t.Context(), nA.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.s.ResolveNotification(t.Context(), nA.ID, uuid.NewV4().String(), ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: detA.Notification.Version,
	})
	assertConflictWithoutBlockingID(t, err)
	_, err = b.s.ClaimNotification(t.Context(), nB.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nB.Version, BindingID: nB.BindingID, SessionID: sessShared, ReceiverID: "rx-b-after-answer",
	})
	assertSessionBlockedError(t, err, nA.ID)
	assertNotifUntouchedPending(t, b.s, nB.ID)

	// Explicit owner resolve(dismissed) clears unknown_reason, preserves history, and frees sessShared for B.
	disA := mustResolveNotif(t, b.s, nA.ID, domain.NotificationResolveDismissed, detA.Notification.Version)
	if disA.SupersededAt == nil || disA.DismissedAt == nil || disA.UnknownReason != "" {
		t.Fatalf("expected dismissed with preserved superseded_at: %+v", disA)
	}
	detAAfter, err := b.s.GetNotification(t.Context(), nA.ID)
	if err != nil || len(detAAfter.Attempts) != 1 || detAAfter.Attempts[0].Resolution != domain.NotificationResolveDismissed || detAAfter.Attempts[0].ResolvedAt == nil {
		t.Fatalf("expected attempt resolution history on A: %+v err=%v", detAAfter, err)
	}
	cB := mustClaimNotif(t, b.s, nB, "rx-b-ok")
	mustRecordAttempt(t, b.s, nB.ID, cB.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})

	assertRestartReservationAcrossRebindAndPriorResolution(t, b, sessShared, sessOther)
}

func loadActiveBindingTxOrLookup(t *testing.T, s *Store, reqID string) (domain.NotificationBinding, bool, error) {
	t.Helper()
	b, err := s.GetNotificationBinding(t.Context(), reqID)
	if err != nil {
		return domain.NotificationBinding{}, false, err
	}
	return b, b.Status == domain.NotificationBindingActive, nil
}

func assertRestartReservationAcrossRebindAndPriorResolution(t *testing.T, b *reviewStoreBoard, sessShared, sessOther string) {
	t.Helper()
	// Active-source rebind while unknown(daemon_restart): B2 remains blocked until A2 is explicitly resolved to replacement.
	reqA2, _, nA2 := spawnBoundDecisionNotif(t, b, sessShared, "rebind-A2")
	_, _, nB2 := spawnBoundDecisionNotif(t, b, sessShared, "rebind-B2")
	mustClaimNotif(t, b.s, nA2, "rx-a2")
	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	bA2, _, err := loadActiveBindingTxOrLookup(t, b.s, reqA2)
	if err != nil {
		t.Fatal(err)
	}
	delRes, err := b.s.DeleteNotificationBinding(t.Context(), reqA2, uuid.NewV4().String(), &bA2.Version)
	if err != nil {
		t.Fatal(err)
	}
	var revokedB domain.NotificationBinding
	if err := json.Unmarshal(delRes.Body, &revokedB); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.ClaimNotification(t.Context(), nB2.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nB2.Version, BindingID: nB2.BindingID, SessionID: sessShared, ReceiverID: "rx-b2-revoked",
	})
	assertSessionBlockedError(t, err, nA2.ID)
	mustPutBinding(t, b.s, reqA2, sessOther, &revokedB.Version)
	_, err = b.s.ClaimNotification(t.Context(), nB2.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nB2.Version, BindingID: nB2.BindingID, SessionID: sessShared, ReceiverID: "rx-b2-rebound",
	})
	assertSessionBlockedError(t, err, nA2.ID)

	detA2, err := b.s.GetNotification(t.Context(), nA2.ID)
	if err != nil {
		t.Fatal(err)
	}
	resA2 := mustResolveNotif(t, b.s, nA2.ID, domain.NotificationResolvePending, detA2.Notification.Version)
	if resA2.ReplacementNotificationID == "" {
		t.Fatalf("expected replacement notification on rebind resolve: %+v", resA2)
	}
	cB2 := mustClaimNotif(t, b.s, nB2, "rx-b2-free")
	mustRecordAttempt(t, b.s, nB2.ID, cB2.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})

	// Second restart after an earlier resolved unknown(timeout): resolved_at != nil from attempt 1 must NOT bypass reservation.
	_, _, nRepeat := spawnBoundDecisionNotif(t, b, sessShared, "repeat-A")
	_, _, nPeer := spawnBoundDecisionNotif(t, b, sessShared, "repeat-B")
	c1 := mustClaimNotif(t, b.s, nRepeat, "rx-r1")
	unkTimeout := mustRecordAttempt(t, b.s, nRepeat.ID, c1.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout,
	})
	// Timeout unknown does NOT hold session reservation, then attempt 2 + restart DOES hold it even with non-nil resolved_at.
	cPeer := mustClaimNotif(t, b.s, nPeer, "rx-peer-during-timeout")
	mustRecordAttempt(t, b.s, nPeer.ID, cPeer.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	reqAgain := mustResolveNotif(t, b.s, nRepeat.ID, domain.NotificationResolvePending, unkTimeout.Notification.Version)
	mustClaimNotif(t, b.s, reqAgain, "rx-r2")
	if err := b.s.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	detRepeat, err := b.s.GetNotification(t.Context(), nRepeat.ID)
	if err != nil || detRepeat.Notification.ResolvedAt == nil || detRepeat.Notification.UnknownReason != domain.NotificationUnknownDaemonRestart {
		t.Fatalf("expected non-nil prior resolved_at + daemon_restart: %+v err=%v", detRepeat, err)
	}
	nPeerCur := mustListNotifs(t, b.s, NotificationQuery{RequestID: nPeer.RequestID, State: domain.NotificationStatePending}).Notifications[0]
	_, err = b.s.ClaimNotification(t.Context(), nPeerCur.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: nPeerCur.Version, BindingID: nPeerCur.BindingID, SessionID: sessShared, ReceiverID: "rx-peer-blocked",
	})
	assertSessionBlockedError(t, err, nRepeat.ID)
	mustResolveNotif(t, b.s, nRepeat.ID, domain.NotificationResolveDismissed, detRepeat.Notification.Version)
	cPeerFree := mustClaimNotif(t, b.s, nPeerCur, "rx-peer-free")
	mustRecordAttempt(t, b.s, nPeerCur.ID, cPeerFree.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
}

const legacyV15NotificationsDDL = `
CREATE TABLE request_notification_bindings (
 id TEXT PRIMARY KEY,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 client TEXT NOT NULL CHECK(client IN ('codex')),
 session_id TEXT NOT NULL,
 delivery_mode TEXT NOT NULL CHECK(delivery_mode IN ('notify_only')),
 status TEXT NOT NULL CHECK(status IN ('active','revoked')),
 version INTEGER NOT NULL CHECK(version >= 1),
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 revoked_at TEXT,
 UNIQUE(request_id, version)
);
CREATE UNIQUE INDEX request_notification_bindings_one_active ON request_notification_bindings(request_id) WHERE status='active';
CREATE INDEX request_notification_bindings_request_ver ON request_notification_bindings(request_id, version DESC);
CREATE TABLE request_notifications (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 id TEXT NOT NULL UNIQUE,
 request_id TEXT NOT NULL REFERENCES work_requests(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 binding_id TEXT NOT NULL REFERENCES request_notification_bindings(id),
 binding_version INTEGER NOT NULL CHECK(binding_version >= 1),
 client TEXT NOT NULL CHECK(client IN ('codex')),
 session_id TEXT NOT NULL,
 delivery_mode TEXT NOT NULL CHECK(delivery_mode IN ('notify_only')),
 kind TEXT NOT NULL CHECK(kind IN ('decision_requested','work_blocked','request_completed')),
 source_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','delivering','unknown','queued','confirmed','superseded','dismissed')),
 version INTEGER NOT NULL CHECK(version >= 1),
 attempt_count INTEGER NOT NULL DEFAULT 0 CHECK(attempt_count >= 0),
 active_attempt_id TEXT NOT NULL DEFAULT '',
 decision_id TEXT NOT NULL DEFAULT '',
 block_source TEXT NOT NULL DEFAULT '',
 participant TEXT NOT NULL DEFAULT '',
 review_id TEXT NOT NULL DEFAULT '',
 review_state TEXT NOT NULL DEFAULT '',
 revision TEXT NOT NULL DEFAULT '',
 event_id TEXT NOT NULL DEFAULT '',
 last_failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 confirmed_by TEXT NOT NULL DEFAULT '',
 resolution TEXT NOT NULL DEFAULT '',
 superseded_reason TEXT NOT NULL DEFAULT '',
 replacement_notification_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 updated_at TEXT NOT NULL,
 last_attempt_at TEXT,
 queued_at TEXT,
 confirmed_at TEXT,
 superseded_at TEXT,
 dismissed_at TEXT,
 resolved_at TEXT
);
CREATE UNIQUE INDEX request_notifications_dedupe_live ON request_notifications(request_id, kind, source_id) WHERE state IN ('pending','delivering','unknown','queued','confirmed','dismissed');
CREATE INDEX request_notifications_request_seq ON request_notifications(request_id, seq);
CREATE INDEX request_notifications_project_seq ON request_notifications(project_id, seq);
CREATE INDEX request_notifications_decision ON request_notifications(decision_id) WHERE decision_id != '';
CREATE INDEX request_notifications_binding_state ON request_notifications(binding_id, state);
CREATE UNIQUE INDEX request_notifications_one_session_reservation ON request_notifications(client, session_id) WHERE state='delivering' OR (state='unknown' AND unknown_reason='daemon_restart');
CREATE TABLE request_notification_attempts (
 id TEXT PRIMARY KEY,
 notification_id TEXT NOT NULL REFERENCES request_notifications(id),
 binding_id TEXT NOT NULL REFERENCES request_notification_bindings(id),
 session_id TEXT NOT NULL,
 attempt_number INTEGER NOT NULL CHECK(attempt_number >= 1),
 receiver_id TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL CHECK(state IN ('delivering','retryable_failure','unknown','queued','confirmed')),
 failure_reason TEXT NOT NULL DEFAULT '',
 unknown_reason TEXT NOT NULL DEFAULT '',
 started_at TEXT NOT NULL,
 finished_at TEXT,
 resolution TEXT NOT NULL DEFAULT '',
 resolved_at TEXT,
 UNIQUE(notification_id, attempt_number)
);
CREATE UNIQUE INDEX request_notification_attempts_one_delivering ON request_notification_attempts(notification_id) WHERE state='delivering';
CREATE INDEX request_notification_attempts_notification ON request_notification_attempts(notification_id, attempt_number);
PRAGMA user_version=15;
`

type v15LegacyFixture struct {
	projectID  string
	reqPending string
	reqUnknown string
	decPending string
	decUnknown string
	bindPend   string
	bindUnk    string
	notifPend  string
	notifUnk   string
	sessLegacy string
}

func buildV15LegacyCodexDatabase(t *testing.T, path string) v15LegacyFixture {
	t.Helper()
	before := buildV14Database(t, path)
	fx := v15LegacyFixture{
		projectID:  before.Projects[0].ID,
		reqPending: uuid.NewV4().String(),
		reqUnknown: uuid.NewV4().String(),
		decPending: uuid.NewV4().String(),
		decUnknown: uuid.NewV4().String(),
		bindPend:   uuid.NewV4().String(),
		bindUnk:    uuid.NewV4().String(),
		notifPend:  uuid.NewV4().String(),
		notifUnk:   uuid.NewV4().String(),
		sessLegacy: uuid.NewV4().String(),
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.ExecContext(t.Context(), legacyV15NotificationsDDL); err != nil {
		t.Fatal(err)
	}
	now := "2026-12-13T10:00:00Z"
	for _, item := range []struct{ reqID, decID, bindID, notifID, state, unkReason string }{
		{fx.reqPending, fx.decPending, fx.bindPend, fx.notifPend, "pending", ""},
		{fx.reqUnknown, fx.decUnknown, fx.bindUnk, fx.notifUnk, "unknown", "timeout"},
	} {
		reqRec, _ := json.Marshal(domain.Request{
			ID: item.reqID, ProjectID: fx.projectID, Goal: "Legacy v15", State: "in_progress",
			Coordinator: "coordinator", CreatedAt: now,
		})
		decRec, _ := json.Marshal(domain.RequestDecision{
			ID: item.decID, RequestID: item.reqID, Author: domain.Coordinator, Scope: "s",
			Question: "Legacy q?", Options: []string{"yes", "no"}, Recommendation: "yes", CreatedAt: now,
		})
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO work_requests(id,project_id,record,started_at) VALUES(?,?,?,?)`,
			item.reqID, fx.projectID, string(reqRec), now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
			item.decID, item.reqID, string(decRec)); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_notification_bindings(id,request_id,project_id,client,session_id,delivery_mode,status,version,created_at,updated_at,revoked_at)
 VALUES(?,?,?,'codex',?,'notify_only','active',1,?,?,NULL)`,
			item.bindID, item.reqID, fx.projectID, fx.sessLegacy, now, now); err != nil {
			t.Fatal(err)
		}
		attemptCount := 0
		if item.state == "unknown" {
			attemptCount = 1
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_notifications(id,request_id,project_id,binding_id,binding_version,client,session_id,delivery_mode,kind,source_id,state,version,attempt_count,decision_id,unknown_reason,created_at,updated_at)
 VALUES(?,?,?, ?,1,'codex',?,'notify_only','decision_requested',?,?,?,?,?,?,?,?)`,
			item.notifID, item.reqID, fx.projectID, item.bindID, fx.sessLegacy,
			"decision:"+item.decID, item.state, 1, attemptCount, item.decID, item.unkReason, now, now); err != nil {
			t.Fatal(err)
		}
		if item.state == "unknown" {
			if _, err := db.ExecContext(t.Context(),
				`INSERT INTO request_notification_attempts(id,notification_id,binding_id,session_id,attempt_number,receiver_id,state,unknown_reason,started_at,finished_at)
 VALUES(?,?,?,?,1,'rx-v15','unknown','timeout',?,?)`,
				uuid.NewV4().String(), item.notifID, item.bindID, fx.sessLegacy, now, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	return fx
}

func TestRequestNotificationsV15LegacyCodexMigrationAndRejection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v15.sqlite")
	fx := buildV15LegacyCodexDatabase(t, path)

	// Failed v16 migration rolls back atomically with foreign keys restored and no temp tables.
	orig := requestNotificationsSchema
	requestNotificationsSchema = orig + "\nTHIS IS AN INJECTED V16 MIGRATION ERROR;"
	bad, err := Open(t.Context(), path)
	requestNotificationsSchema = orig
	if err == nil {
		_ = bad.Close()
		t.Fatal("broken v16 migration succeeded")
	}

	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("Open v15 upgrade failed: %v", err)
	}
	defer func() { _ = s.Close() }()

	var version, fk int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version=%d want %d err=%v", version, schemaVersion, err)
	}
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys=%d want 1 err=%v", fk, err)
	}

	// Historical codex rows remain inspectable but PutNotificationBinding/ClaimNotification/new materialization reject codex.
	_, err = s.PutNotificationBinding(t.Context(), fx.reqPending, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "codex", SessionID: uuid.NewV4().String(), ExpectedVersion: new(int64),
	})
	assertDomainErrorCode(t, err, "invalid_request")

	// Asking a new decision on legacy codex binding must NOT materialize a new notification row.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{
		Action: "ask", Actor: domain.Coordinator, RequestID: fx.reqPending,
	}, uuid.NewV4().String(), RequestInput{
		Question: "Extra question", Scope: "API", Options: []string{"a", "b"}, Recommendation: "a",
	}); err != nil {
		t.Fatal(err)
	}
	pagePend := mustListNotifs(t, s, NotificationQuery{RequestID: fx.reqPending})
	if len(pagePend.Notifications) != 1 || pagePend.Notifications[0].ID != fx.notifPend {
		t.Fatalf("legacy codex binding materialized new notification: %+v", pagePend.Notifications)
	}

	// Claim on legacy codex pending notification is refused before attempt/reservation.
	_, err = s.ClaimNotification(t.Context(), fx.notifPend, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: 1, BindingID: fx.bindPend, SessionID: fx.sessLegacy,
	})
	assertDomainErrorCode(t, err, "conflict")

	// Unknown on active legacy codex binding cannot return to pending while client is codex.
	_, err = s.ResolveNotification(t.Context(), fx.notifUnk, uuid.NewV4().String(), ResolveNotificationInput{
		Action: domain.NotificationResolvePending, ExpectedVersion: 1,
	})
	assertDomainErrorCode(t, err, "conflict")

	// Rebinding both requests to agterm (with uppercase UUID) canonicalizes lowercase, supersedes legacy pending, and unlocks replacement/materialization.
	assertV15LegacyCodexRebindToAgterm(t, s, fx)
}

func assertV15LegacyCodexRebindToAgterm(t *testing.T, s *Store, fx v15LegacyFixture) {
	t.Helper()
	upperSess := strings.ToUpper(fx.sessLegacy)
	verOne := int64(1)
	bAgPend := mustPutBinding(t, s, fx.reqPending, upperSess, &verOne)
	if bAgPend.SessionID != fx.sessLegacy || bAgPend.Client != domain.NotificationClientAgterm {
		t.Fatalf("expected normalized agterm binding, got %+v", bAgPend)
	}
	agPendList := mustListNotifs(t, s, NotificationQuery{RequestID: fx.reqPending, State: domain.NotificationStatePending, ActiveOnly: true})
	if len(agPendList.Notifications) != 2 {
		t.Fatalf("expected 2 agterm pending notifications after rebind, got %+v", agPendList.Notifications)
	}
	for _, n := range agPendList.Notifications {
		if n.Seq <= 2 || n.Client != domain.NotificationClientAgterm || n.SessionID != fx.sessLegacy {
			t.Fatalf("unexpected sequence/client after v16 migration: %+v", n)
		}
	}

	mustPutBinding(t, s, fx.reqUnknown, upperSess, &verOne)
	rep := mustResolveNotif(t, s, fx.notifUnk, domain.NotificationResolvePending, 1)
	if rep.State != domain.NotificationStateSuperseded || rep.ReplacementNotificationID == "" {
		t.Fatalf("expected legacy unknown resolve replacement on agterm binding, got %+v", rep)
	}
	repDet, err := s.GetNotification(t.Context(), rep.ReplacementNotificationID)
	if err != nil || repDet.Notification.Client != domain.NotificationClientAgterm || repDet.Notification.SessionID != fx.sessLegacy {
		t.Fatalf("unexpected agterm replacement: %+v err=%v", repDet, err)
	}
}

func TestNotificationUppercaseUUIDNormalizationAndSerialization(t *testing.T) {
	b := newReviewStoreBoard(t, domain.ReviewModeCoordinator)
	sessLower := uuid.NewV4().String()
	sessUpper := strings.ToUpper(sessLower)

	req1 := b.startWithReadyWorkspace()
	b1 := mustPutBinding(t, b.s, req1, sessUpper, nil)
	if b1.SessionID != sessLower {
		t.Fatalf("binding session_id not normalized: got=%q want=%q", b1.SessionID, sessLower)
	}
	mustAskDecision(t, b, req1, "upper-1")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1}).Notifications[0]

	req2 := b.startWithReadyWorkspace()
	mustPutBinding(t, b.s, req2, sessLower, nil)
	mustAskDecision(t, b, req2, "lower-2")
	n2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req2}).Notifications[0]

	// Claim n1 passing uppercase SessionID succeeds cleanly and blocks n2 on same normalized session.
	c1, err := b.s.ClaimNotification(t.Context(), n1.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n1.Version, BindingID: b1.ID, SessionID: sessUpper, ReceiverID: "rx-upper",
	})
	if err != nil {
		t.Fatalf("ClaimNotification with uppercase session failed: %v", err)
	}
	var claimed domain.NotificationClaimResult
	if err := json.Unmarshal(c1.Body, &claimed); err != nil {
		t.Fatal(err)
	}
	_, err = b.s.ClaimNotification(t.Context(), n2.ID, uuid.NewV4().String(), ClaimNotificationInput{
		ExpectedVersion: n2.Version, BindingID: n2.BindingID, SessionID: sessLower,
	})
	assertSessionBlockedError(t, err, claimed.Notification.ID)

	for _, badSess := range []string{"active", sessLower[:8], strings.ReplaceAll(sessLower, "-", ""), uuid.Nil().String()} {
		_, err := b.s.PutNotificationBinding(t.Context(), req1, uuid.NewV4().String(), PutNotificationBindingInput{
			Client: domain.NotificationClientAgterm, SessionID: badSess, ExpectedVersion: &b1.Version,
		})
		assertDomainErrorCode(t, err, "invalid_request")
	}
}
