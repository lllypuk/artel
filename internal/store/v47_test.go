package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedV46EventFixtureForV47Test(t *testing.T) (dbPath, projectID, reqID, eventID string) {
	t.Helper()
	ctx := t.Context()
	dbPath = filepath.Join(t.TempDir(), "v47-migrate.sqlite")
	s, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	proj := mustCreateProject(t, s, "v47-proj")
	projectID = proj.ID
	reqRes, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{ProjectID: projectID, Goal: "Migrate v46 to v47"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	reqID = req.ID
	if _, err := s.MutateRequest(ctx, RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	a, err := s.ClaimACP(ctx, projectID)
	if err != nil || a == nil {
		t.Fatalf("ClaimACP: %+v %v", a, err)
	}
	if err := s.FinishACP(ctx, a, "stalled before upgrade"); err != nil {
		t.Fatal(err)
	}
	page, err := s.RequestEvents(ctx, RequestEventQuery{RequestID: reqID})
	if err != nil || len(page.Events) != 1 || page.Events[0].Kind != domain.RequestEventWorkBlocked {
		t.Fatalf("unexpected pre-downgrade events: %+v %v", page, err)
	}
	eventID = page.Events[0].EventID

	// Downgrade to exact v46 state (no request_review_grants, no request_event_deliveries table, and no request_reviews.max_rounds column).
	if _, err := s.db.ExecContext(ctx, `
DROP TABLE IF EXISTS request_review_grants;
DROP TABLE request_event_deliveries;
ALTER TABLE request_reviews DROP COLUMN max_rounds;
PRAGMA user_version=46;`); err != nil {
		t.Fatalf("downgrade to v46: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dbPath, projectID, reqID, eventID
}

func TestV47MigrationUpgradeRollbackAndFutureVersion(t *testing.T) {
	ctx := t.Context()
	dbPath, projectID, reqID, eventID := seedV46EventFixtureForV47Test(t)

	// Broken v47 DDL must roll back cleanly to user_version=46 with no partial table.
	orig := v47Schema
	v47Schema = orig + "\nTHIS IS AN INJECTED V47 MIGRATION ERROR;"
	broken, err := Open(ctx, dbPath)
	v47Schema = orig
	if err == nil {
		_ = broken.Close()
		t.Fatal("broken v47 migration succeeded")
	}
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver, tableCount int
	if err := raw.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != 46 {
		t.Fatalf("rolled back version=%d want 46 (err=%v)", ver, err)
	}
	if err := raw.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='request_event_deliveries'").Scan(&tableCount); err != nil || tableCount != 0 {
		t.Fatalf("partial request_event_deliveries left behind: %d (%v)", tableCount, err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	// Clean v46 -> v47 upgrade preserves existing events and passes foreign_key_check.
	upgraded, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("upgrade v46->v47: %v", err)
	}
	if err := upgraded.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("upgraded version=%d want %d (err=%v)", ver, schemaVersion, err)
	}
	fkRows, err := upgraded.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		t.Fatal(err)
	}
	if fkRows.Next() {
		t.Fatal("foreign_key_check failed after v47 upgrade")
	}
	_ = fkRows.Close()

	delPage, err := upgraded.ListRequestEventDeliveries(ctx, RequestEventDeliveryQuery{
		Consumer:  "leadmes",
		ProjectID: projectID,
		RequestID: reqID,
		Kinds:     []string{domain.RequestEventWorkBlocked},
		State:     domain.EventDeliveryStateUnconfirmed,
	})
	if err != nil || len(delPage.Deliveries) != 1 || delPage.Deliveries[0].EventID != eventID || delPage.Deliveries[0].DeliveryState != domain.EventDeliveryStateUnconfirmed {
		t.Fatalf("unexpected upgraded deliveries: %+v (%v)", delPage, err)
	}

	// Bump to future schemaVersion+1 -> Open must fail closed.
	if _, err := upgraded.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}
	if future, err := Open(ctx, dbPath); err == nil {
		_ = future.Close()
		t.Fatal("expected fail-closed error on future schema version")
	}
}

func emitACPWorkBlocked(t *testing.T, s *Store, projectID, reason string) {
	t.Helper()
	a, err := s.ClaimACP(t.Context(), projectID)
	if err != nil || a == nil {
		t.Fatalf("ClaimACP(%s): %+v %v", projectID, a, err)
	}
	if err := s.FinishACP(t.Context(), a, reason); err != nil {
		t.Fatalf("FinishACP(%s): %v", projectID, err)
	}
}

func assertConfirmEventDeliveryErrorsAndIdempotency(t *testing.T, s *Store, instanceID, eventID string) {
	t.Helper()
	ctx := t.Context()
	// Wrong instance_id fails closed with reset_required.
	_, err := s.ConfirmRequestEventDelivery(ctx, eventID, uuid.NewV4().String(), ConfirmEventDeliveryInput{
		Consumer: "leadmes", InstanceID: uuid.NewV4().String(),
	})
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "reset_required" {
		t.Fatalf("expected reset_required, got %v", err)
	}

	// First confirmation -> confirmed with timestamp, lag, ref, already_confirmed=false.
	resA1, err := s.ConfirmRequestEventDelivery(ctx, eventID, uuid.NewV4().String(), ConfirmEventDeliveryInput{
		Consumer: "leadmes", InstanceID: instanceID, DeliveryRef: "tg:chat1:msg101",
	})
	if err != nil {
		t.Fatal(err)
	}
	var confA1 domain.EventDeliveryConfirmation
	if err := json.Unmarshal(resA1.Body, &confA1); err != nil {
		t.Fatal(err)
	}
	if confA1.AlreadyConfirmed || confA1.Delivery.DeliveryState != domain.EventDeliveryStateConfirmed ||
		confA1.Delivery.ConfirmedAt == nil || confA1.Delivery.DeliveryLagMs == nil || confA1.Delivery.DeliveryRef != "tg:chat1:msg101" {
		t.Fatalf("unexpected first confirmation: %+v", confA1)
	}

	// Duplicate confirmation with new idempotency key preserves original confirmed_at.
	resA1Dup, err := s.ConfirmRequestEventDelivery(ctx, eventID, uuid.NewV4().String(), ConfirmEventDeliveryInput{
		Consumer: "leadmes", InstanceID: instanceID, DeliveryRef: "tg:chat1:msg101",
	})
	if err != nil {
		t.Fatal(err)
	}
	var confA1Dup domain.EventDeliveryConfirmation
	if err := json.Unmarshal(resA1Dup.Body, &confA1Dup); err != nil {
		t.Fatal(err)
	}
	if !confA1Dup.AlreadyConfirmed || *confA1Dup.Delivery.ConfirmedAt != *confA1.Delivery.ConfirmedAt {
		t.Fatalf("duplicate confirmation did not preserve timestamp: %+v vs %+v", confA1Dup, confA1)
	}

	// Conflicting delivery_ref fails with conflict.
	_, err = s.ConfirmRequestEventDelivery(ctx, eventID, uuid.NewV4().String(), ConfirmEventDeliveryInput{
		Consumer: "leadmes", InstanceID: instanceID, DeliveryRef: "tg:chat1:msg999",
	})
	if !errors.As(err, &domErr) || domErr.Code != "conflict" {
		t.Fatalf("expected conflict on mismatched delivery_ref, got %v", err)
	}
}

func startV47TestRequest(t *testing.T, s *Store, projectID, goal string) string {
	t.Helper()
	ctx := t.Context()
	res, err := s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{ProjectID: projectID, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(ctx, RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func TestRequestEventDeliveriesParallelProjectsReblockAndConfirmation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "deliveries.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	projA := mustCreateProject(t, s, "radzu")
	projB := mustCreateProject(t, s, "inspect")
	reqA := startV47TestRequest(t, s, projA.ID, "Radzu #87")
	reqB := startV47TestRequest(t, s, projB.ID, "Inspect #88")

	emitACPWorkBlocked(t, s, projA.ID, "radzu stall 1")
	emitACPWorkBlocked(t, s, projB.ID, "inspect stall 1")

	unconf, err := s.ListRequestEventDeliveries(ctx, RequestEventDeliveryQuery{
		Consumer: "leadmes", Kinds: []string{domain.RequestEventWorkBlocked}, State: domain.EventDeliveryStateUnconfirmed,
	})
	if err != nil || len(unconf.Deliveries) != 2 || unconf.Deliveries[0].ProjectID != projA.ID || unconf.Deliveries[1].ProjectID != projB.ID {
		t.Fatalf("expected 2 parallel project unconfirmed blocks in seq order, got %+v (%v)", unconf, err)
	}
	evA1, evB1 := unconf.Deliveries[0], unconf.Deliveries[1]
	if evA1.DeliveryKey != domain.RequestEventDeliveryKey(unconf.InstanceID, evA1.EventID) || evA1.ConfirmedAt != nil || evA1.DeliveryLagMs != nil {
		t.Fatalf("unexpected initial unconfirmed record: %+v", evA1)
	}

	assertConfirmEventDeliveryErrorsAndIdempotency(t, s, unconf.InstanceID, evA1.EventID)

	// Independent consumer still sees both events unconfirmed.
	otherUnconf, err := s.ListRequestEventDeliveries(ctx, RequestEventDeliveryQuery{
		Consumer: "secondary-notifier", Kinds: []string{domain.RequestEventWorkBlocked}, State: domain.EventDeliveryStateUnconfirmed,
	})
	if err != nil || len(otherUnconf.Deliveries) != 2 {
		t.Fatalf("secondary consumer should see 2 unconfirmed events, got %+v (%v)", otherUnconf, err)
	}

	// Resume Project A and trigger a repeated work_blocked after resume.
	if _, err := s.MutateRequest(ctx, RequestTarget{RequestID: reqA, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "addressed resume",
	}); err != nil {
		t.Fatal(err)
	}
	emitACPWorkBlocked(t, s, projA.ID, "radzu stall 2 after resume")

	afterReblock, err := s.ListRequestEventDeliveries(ctx, RequestEventDeliveryQuery{
		Consumer: "leadmes", Kinds: []string{domain.RequestEventWorkBlocked}, State: domain.EventDeliveryStateUnconfirmed,
	})
	if err != nil || len(afterReblock.Deliveries) != 2 || afterReblock.Deliveries[0].EventID != evB1.EventID || afterReblock.Deliveries[0].RequestID != reqB {
		t.Fatalf("expected projB #1 + projA #2 unconfirmed, got %+v (%v)", afterReblock, err)
	}
	evA2 := afterReblock.Deliveries[1]
	if evA2.RequestID != reqA || evA2.EventID == evA1.EventID || evA2.Seq <= evB1.Seq {
		t.Fatalf("expected distinct newer work_blocked after resume for projA, got %+v (first was %+v)", evA2, evA1)
	}
}
