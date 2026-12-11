package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestRequestMigrationNeverEnrollsManualWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.sqlite")
	before, _, _ := populatedV1(t, path)
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	after, err := s.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("manual queue changed: %v", err)
	}
	var total int
	if err := s.db.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM work_requests)+(SELECT count(*) FROM request_cards)").Scan(&total); err != nil || total != 0 {
		t.Fatalf("migration enrolled existing work: %d %v", total, err)
	}
}

func TestRequestMessageReceiptRollback(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	result, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: "owner"}, uuid.NewV4().String(), RequestInput{ProjectID: p.ID, Goal: "goal"})
	if err != nil {
		t.Fatal(err)
	}
	var r domain.Request
	if err := json.Unmarshal(result.Body, &r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `CREATE TRIGGER fail_request_receipt BEFORE INSERT ON mutation_receipts BEGIN SELECT RAISE(ABORT,'fault'); END`); err != nil {
		t.Fatal(err)
	}
	target := RequestTarget{Action: "message", Actor: "owner", RequestID: r.ID}
	key := uuid.NewV4().String()
	input := RequestInput{Text: "Hello", Recipient: "coordinator"}
	if _, err = s.MutateRequest(t.Context(), target, key, input); err == nil {
		t.Fatal("receipt failure committed")
	}
	var n int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_channel").Scan(&n); err != nil || n != 0 {
		t.Fatal("message remained after rollback")
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TRIGGER fail_request_receipt"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.MutateRequest(t.Context(), target, key, input); err != nil {
		t.Fatal(err)
	}
}

func TestRequestClosePinsSingleCardRevision(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	target := RequestTarget{Actor: domain.RequestOwner, Action: "create"}
	mutate := func(action string, in RequestInput) []byte {
		t.Helper()
		target.Action = action
		result, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), in)
		if err != nil {
			t.Fatal(err)
		}
		return result.Body
	}
	var r domain.Request
	if err := json.Unmarshal(mutate("create", RequestInput{ProjectID: p.ID, Goal: "single change"}), &r); err != nil {
		t.Fatal(err)
	}
	target.RequestID = r.ID
	target.Actor = domain.Coordinator
	mutate("start", RequestInput{})
	var c domain.RequestCard
	if err := json.Unmarshal(mutate("add-card", RequestInput{Title: "single candidate"}), &c); err != nil {
		t.Fatal(err)
	}
	target.CardID = c.ID
	const sha = "0123456789012345678901234567890123456789"
	mutate("move", RequestInput{Reason: "observed completed work", ExpectedVersion: 1, State: "done", Revision: sha})
	target.CardID = ""
	target.Action = "close"
	if _, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), RequestInput{Revision: "1123456789012345678901234567890123456789", Verification: "old candidate"}); err == nil {
		t.Fatal("accepted mismatched single card")
	}
	if err := json.Unmarshal(mutate("close", RequestInput{Revision: sha, Verification: "scenario passed"}), &r); err != nil || r.Result == nil || len(r.Result.Cards) != 1 || r.Result.Cards[0].Revision != sha {
		t.Fatal(r, err)
	}
}
