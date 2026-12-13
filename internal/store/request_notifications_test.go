package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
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
		Client:          domain.NotificationClientCodex,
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

	// Changing target requires expected_version; queuedA on sessA is never redirected, and sessB receives pending decOpen1.
	_, err := b.s.PutNotificationBinding(t.Context(), req1, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: domain.NotificationClientCodex, SessionID: sessB,
	})
	assertDomainErrorCode(t, err, "conflict")
	v1 := int64(1)
	b2 := mustPutBinding(t, b.s, req1, sessB, &v1)
	if b2.Version != 2 {
		t.Fatalf("expected binding version 2, got %+v", b2)
	}
	page2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1})
	if len(page2.Notifications) != 2 || page2.Notifications[0].State != domain.NotificationStateQueued || page2.Notifications[0].SessionID != sessA ||
		page2.Notifications[1].SessionID != sessB || page2.Notifications[1].State != domain.NotificationStatePending {
		t.Fatalf("unexpected notifications after rebind: %+v", page2.Notifications)
	}

	assertLateRebindAndRevokeDedupe(t, b, req1, decOpen1, sessA, sessB, sessC)
	assertLateBindingACPBlocks(t, b)
	assertLateBindingReviewBlocksAndClosed(t, b)
}

func assertLateRebindAndRevokeDedupe(t *testing.T, b *reviewStoreBoard, req1 string, decOpen1 domain.RequestDecision, sessA, sessB, sessC string) {
	t.Helper()
	// Put sessB decOpen1 into unknown, ask decOpen2 (pending), then rebind to sessC -> pending becomes superseded, unknown stays unknown.
	page2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1})
	claimedB := mustClaimNotif(t, b.s, page2.Notifications[1], "rx-b")
	unkB := mustRecordAttempt(t, b.s, claimedB.Notification.ID, claimedB.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptUnknown, UnknownReason: domain.NotificationUnknownTimeout,
	})
	decOpen2 := mustAskDecision(t, b, req1, "3")
	v2 := int64(2)
	mustPutBinding(t, b.s, req1, sessC, &v2)
	detailB, err := b.s.GetNotification(t.Context(), unkB.Notification.ID)
	if err != nil || detailB.Notification.State != domain.NotificationStateUnknown || detailB.Notification.SessionID != sessB {
		t.Fatalf("unknown notification redirected on rebind: %+v %v", detailB, err)
	}
	pageC := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, ActiveOnly: true})
	if len(pageC.Notifications) != 2 || pageC.Notifications[0].SessionID != sessC || pageC.Notifications[1].SessionID != sessC {
		t.Fatalf("expected 2 active pending notifications for sessC, got %+v", pageC.Notifications)
	}
	// Revoke sessC binding while decOpen1 is queued and decOpen2 is pending, then rebind back to sessC:
	// queued decOpen1 must NOT duplicate; un-attempted decOpen2 materializes once.
	c1 := mustClaimNotif(t, b.s, pageC.Notifications[0], "rx-c")
	mustRecordAttempt(t, b.s, c1.Notification.ID, c1.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	delRes, err := b.s.DeleteNotificationBinding(t.Context(), req1, uuid.NewV4().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var revoked domain.NotificationBinding
	if err := json.Unmarshal(delRes.Body, &revoked); err != nil || revoked.Status != domain.NotificationBindingRevoked {
		t.Fatalf("unexpected revoke response: %s %v", delRes.Body, err)
	}
	mustPutBinding(t, b.s, req1, sessC, nil)
	assertSessionCDedupeCounts(t, b.s, req1, sessC, decOpen1.ID, decOpen2.ID)
}

func assertSessionCDedupeCounts(t *testing.T, s *Store, reqID, sessC, dec1ID, dec2ID string) {
	t.Helper()
	sessCPage := mustListNotifs(t, s, NotificationQuery{RequestID: reqID})
	var countDec1, countDec2Pending int
	for _, n := range sessCPage.Notifications {
		if n.SessionID != sessC {
			continue
		}
		if n.DecisionID == dec1ID && n.State == domain.NotificationStateQueued {
			countDec1++
		}
		if n.DecisionID == dec2ID && n.State == domain.NotificationStatePending {
			countDec2Pending++
		}
	}
	if countDec1 != 1 || countDec2Pending != 1 {
		t.Fatalf("unexpected rebind dedupe counts dec1=%d dec2=%d in %+v", countDec1, countDec2Pending, sessCPage.Notifications)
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
	b.mutate(reqRev, domain.Coordinator, card.ID, "move", RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"})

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
	b.mutate(reqRev, domain.Coordinator, "", "close", RequestInput{Revision: rev, Verification: "verified", CardVersions: []string{card.ID + "@4"}})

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
	r1, err := b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientCodex, SessionID: sessReplay})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientCodex, SessionID: sessReplay})
	if err != nil || string(r1.Body) != string(r2.Body) {
		t.Fatalf("idempotency replay mismatch: %s vs %s err=%v", r1.Body, r2.Body, err)
	}
	_, err = b.s.PutNotificationBinding(t.Context(), reqIdem, idemKey, PutNotificationBindingInput{Client: domain.NotificationClientCodex, SessionID: uuid.NewV4().String()})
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

	// D1: created t=0, retried, confirmed t=10s, answered t=25s (plus second queued binding -> counted once).
	d1 := mustAskDecision(t, b, req1, "m1")
	n1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1}).Notifications[0]
	c1a := mustClaimNotif(t, b.s, n1, "rx")
	retried := mustRecordAttempt(t, b.s, n1.ID, c1a.Attempt.ID, RecordNotificationAttemptInput{
		Outcome: domain.NotificationAttemptRetryableFailure, FailureReason: domain.NotificationFailureSessionBusy,
	})
	c1b := mustClaimNotif(t, b.s, retried.Notification, "rx")
	mustRecordAttempt(t, b.s, n1.ID, c1b.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptConfirmed})
	mustPutBinding(t, b.s, req1, sess2, &bind1.Version)
	pageD1 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending})
	c1c := mustClaimNotif(t, b.s, pageD1.Notifications[0], "rx")
	mustRecordAttempt(t, b.s, pageD1.Notifications[0].ID, c1c.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustAnswerDecision(t, b, req1, d1)
	setDecisionTimes(t, b.s, d1.ID, ts(0), ts(25))
	setNotifTimes(t, b.s, n1.ID, ts(1), ts(5), "", ts(10), "")
	setNotifTimes(t, b.s, pageD1.Notifications[0].ID, ts(12), ts(13), ts(14), "", "")

	// D2: queued t=35s, answered t=50s (never confirmed) -> queued_unconfirmed.
	d2 := mustAskDecision(t, b, req1, "m2")
	n2 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0]
	c2 := mustClaimNotif(t, b.s, n2, "rx")
	mustRecordAttempt(t, b.s, n2.ID, c2.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustAnswerDecision(t, b, req1, d2)
	setDecisionTimes(t, b.s, d2.ID, ts(30), ts(50))
	setNotifTimes(t, b.s, n2.ID, ts(31), ts(32), ts(35), "", "")

	// D3: answered t=65s, late confirmation t=70s -> answered_before_confirmation (no negative duration).
	d3 := mustAskDecision(t, b, req1, "m3")
	n3 := mustListNotifs(t, b.s, NotificationQuery{RequestID: req1, State: domain.NotificationStatePending}).Notifications[0]
	c3 := mustClaimNotif(t, b.s, n3, "rx")
	q3 := mustRecordAttempt(t, b.s, n3.ID, c3.Attempt.ID, RecordNotificationAttemptInput{Outcome: domain.NotificationAttemptQueued})
	mustAnswerDecision(t, b, req1, d3)
	mustConfirmNotif(t, b.s, n3.ID, q3.Notification.Version+1)
	setDecisionTimes(t, b.s, d3.ID, ts(60), ts(65))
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
		pW2.DecisionDelivery.TotalDecisions != 3 || pW2.DecisionDelivery.ConfirmedDecisions != 0 ||
		pW2.DecisionDelivery.TimeToConfirmation.TotalMS != nil {
		t.Fatalf("unexpected adjacent project delivery windows: w1=%+v w2=%+v", pW1.DecisionDelivery, pW2.DecisionDelivery)
	}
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
	if _, err := s.db.ExecContext(t.Context(),
		`UPDATE request_notifications
 SET created_at=?, last_attempt_at=?, queued_at=?, confirmed_at=?, dismissed_at=?
 WHERE id=?`,
		createdAt, nullable(lastAttemptAt), nullable(queuedAt), nullable(confirmedAt), nullable(dismissedAt), notifID); err != nil {
		t.Fatal(err)
	}
}
