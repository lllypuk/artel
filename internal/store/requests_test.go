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

func TestRequestMigrationNeverEnrollsManualWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.sqlite")
	before, _, _ := populatedV1(t, path)
	preDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	beforeLegacy := legacyTaskQueueDump(t, preDB)
	if err := preDB.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	after, err := s.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("manual queue changed: %v", err)
	}
	if afterLegacy := legacyTaskQueueDump(t, s.db); string(beforeLegacy) != string(afterLegacy) {
		t.Fatalf("legacy tasks/queue mutated on upgrade:\nbefore=%s\nafter=%s", beforeLegacy, afterLegacy)
	}
	var total int
	if err := s.db.QueryRowContext(t.Context(), "SELECT (SELECT count(*) FROM work_requests)+(SELECT count(*) FROM request_cards)").Scan(&total); err != nil || total != 0 {
		t.Fatalf("migration enrolled existing work: %d %v", total, err)
	}
}

func TestRequestMessageReceiptRollback(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	result, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: "owner"}, uuid.NewV4().String(), RequestInput{ProjectID: p.ID, Goal: "goal", ProtocolVersion: domain.RequestProtocolReviewFlow})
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
	if err := json.Unmarshal(mutate("create", RequestInput{ProjectID: p.ID, Goal: "single change", ProtocolVersion: domain.RequestProtocolReviewFlow}), &r); err != nil {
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
	target.Actor = c.ID
	mutate("move", RequestInput{ExpectedVersion: 1, State: "development"})
	mutate("move", RequestInput{ExpectedVersion: 2, State: "review", Revision: sha})
	target.Actor = domain.Coordinator
	mutate("move", RequestInput{Reason: "observed completed work", ExpectedVersion: 3, State: "review", ReviewAction: domain.CardReviewActionAccept})
	target.CardID = ""
	target.Action = "close"
	if _, err := s.MutateRequest(t.Context(), target, uuid.NewV4().String(), RequestInput{Revision: "1123456789012345678901234567890123456789", Verification: "old candidate", Summary: "old summary"}); err == nil {
		t.Fatal("accepted mismatched single card")
	}
	if err := json.Unmarshal(mutate("close", RequestInput{Revision: sha, Verification: "scenario passed", Summary: "single card summary"}), &r); err != nil || r.Result == nil || len(r.Result.Cards) != 1 || r.Result.Cards[0].Revision != sha || r.Result.Summary != "single card summary" {
		t.Fatal(r, err)
	}
}

func assertStoreErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	var dErr *domain.Error
	if err == nil || !errors.As(err, &dErr) || dErr.Code != wantCode {
		t.Fatalf("expected %s error, got %v", wantCode, err)
	}
}

func storeMutateCard(t *testing.T, s *Store, reqID, actor, cardID string, in RequestInput) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{
		RequestID: reqID,
		Actor:     actor,
		CardID:    cardID,
		Action:    "move",
	}, uuid.NewV4().String(), in)
	if err != nil {
		t.Fatalf("move %s -> %s by %s failed: %v", cardID, in.State, actor, err)
	}
	var c domain.RequestCard
	if err := json.Unmarshal(res.Body, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func storeMustFailMove(t *testing.T, s *Store, reqID, actor, cardID string, in RequestInput, wantCode string) {
	t.Helper()
	_, err := s.MutateRequest(t.Context(), RequestTarget{
		RequestID: reqID,
		Actor:     actor,
		CardID:    cardID,
		Action:    "move",
	}, uuid.NewV4().String(), in)
	assertStoreErrCode(t, err, wantCode)
}

func TestCardMoveRoleBypassAndReturnFromDone(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	createRes, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: p.ID, Goal: "role enforcement and done return", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(createRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	// Explicitly exercise pre-v0.3.0 legacy return-from-done contract on a persisted legacy record.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.protocol_version') WHERE id=?", req.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	addCard := func(title string, deps ...string) domain.RequestCard {
		res, e := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{
			Title: title, DependsOn: deps,
		})
		if e != nil {
			t.Fatal(e)
		}
		var card domain.RequestCard
		if e := json.Unmarshal(res.Body, &card); e != nil {
			t.Fatal(e)
		}
		return card
	}
	c1 := addCard("primary")
	c2 := addCard("dependent", c1.ID)

	sha1 := strings.Repeat("a", 40)
	sha2 := strings.Repeat("b", 40)
	sha3 := strings.Repeat("c", 40)
	shaAlt := strings.Repeat("d", 40)

	// Coordinator cannot start or submit work, even with reason and revision; developer cannot bypass.
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "development", ExpectedVersion: 1, Reason: "bypass start"}, "forbidden")
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "done", ExpectedVersion: 1, Reason: "bypass done", Revision: sha1}, "conflict")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "development", ExpectedVersion: 1, Revision: sha1}, "invalid_request")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 1, Reason: "skip", Revision: sha1}, "conflict")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "done", ExpectedVersion: 1, Reason: "skip", Revision: sha1}, "conflict")

	c1 = storeMutateCard(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "development", ExpectedVersion: 1})
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "review", ExpectedVersion: 2, Reason: "bypass submit", Revision: sha1}, "forbidden")
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "done", ExpectedVersion: 2, Reason: "bypass done", Revision: sha1}, "conflict")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 2}, "invalid_request")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: "short"}, "invalid_request")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: strings.ToUpper(sha1)}, "invalid_request")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "done", ExpectedVersion: 2, Reason: "self done", Revision: sha1}, "conflict")

	c1 = storeMutateCard(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})

	// Developer cannot self-accept, self-return, or touch intermediate stages.
	for _, state := range []string{"done", "testing", "development"} {
		storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: state, ExpectedVersion: 3, Reason: "self-move"}, "forbidden")
	}
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "pull_request", ExpectedVersion: 3, Reason: "skip"}, "conflict")

	// Coordinator cannot advance without reason, skip stages, or substitute SHA.
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "testing", ExpectedVersion: 3}, "invalid_request")
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "pull_request", ExpectedVersion: 3, Reason: "skip"}, "conflict")
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "swap sha", Revision: shaAlt}, "conflict")
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "bad sha", Revision: "bad"}, "invalid_request")

	// Coordinator moves c1 through testing -> pull_request -> release -> done; developer is blocked at every stage.
	c1 = storeMutateCard(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "enter testing", Revision: sha1})
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "pull_request", ExpectedVersion: 4, Reason: "dev stage"}, "forbidden")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "done", ExpectedVersion: 4, Reason: "dev stage"}, "forbidden")
	storeMustFailMove(t, s, req.ID, c1.ID, c1.ID, RequestInput{State: "development", ExpectedVersion: 4}, "forbidden")

	c1 = storeMutateCard(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "pull_request", ExpectedVersion: 4, Reason: "enter pr"})
	c1 = storeMutateCard(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "release", ExpectedVersion: 5, Reason: "enter release"})
	storeMustFailMove(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "done", ExpectedVersion: 6, Reason: "swap sha", Revision: shaAlt}, "conflict")
	c1 = storeMutateCard(t, s, req.ID, domain.Coordinator, c1.ID, RequestInput{State: "done", ExpectedVersion: 6, Reason: "accepted"})
	if c1.Revision != sha1 {
		t.Fatalf("expected preserved revision %s, got %s", sha1, c1.Revision)
	}

	assertMultiCardDoneReturnAndClose(t, s, req.ID, c1, c2, sha1, sha2, sha3)
}

func assertMultiCardDoneReturnAndClose(t *testing.T, s *Store, reqID string, c1, c2 domain.RequestCard, sha1, sha2, sha3 string) {
	t.Helper()
	// Complete c2 so both cards are done.
	c2 = storeMutateCard(t, s, reqID, c2.ID, c2.ID, RequestInput{State: "development", ExpectedVersion: 1})
	c2 = storeMutateCard(t, s, reqID, c2.ID, c2.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha2})
	c2 = storeMutateCard(t, s, reqID, domain.Coordinator, c2.ID, RequestInput{State: "done", ExpectedVersion: 3, Reason: "accepted c2"})

	// Developer cannot return done -> development; coordinator requires reason and empty revision.
	storeMustFailMove(t, s, reqID, c1.ID, c1.ID, RequestInput{State: "development", ExpectedVersion: 7, Reason: "dev reopen"}, "forbidden")
	storeMustFailMove(t, s, reqID, domain.Coordinator, c1.ID, RequestInput{State: "development", ExpectedVersion: 7}, "invalid_request")
	storeMustFailMove(t, s, reqID, domain.Coordinator, c1.ID, RequestInput{State: "development", ExpectedVersion: 7, Reason: "reopen with sha", Revision: sha1}, "invalid_request")

	// Return c1 from done -> development, then return c2 from done -> development even while c1 is unfinished.
	c1 = storeMutateCard(t, s, reqID, domain.Coordinator, c1.ID, RequestInput{State: "development", ExpectedVersion: 7, Reason: "revmux major finding on c1"})
	if c1.Revision != "" || c1.State != "development" || c1.Version != 8 {
		t.Fatalf("unexpected c1 after done return: %+v", c1)
	}
	c2 = storeMutateCard(t, s, reqID, domain.Coordinator, c2.ID, RequestInput{State: "development", ExpectedVersion: 4, Reason: "reopen c2 for rebase"})
	if c2.Revision != "" || c2.State != "development" || c2.Version != 5 {
		t.Fatalf("unexpected c2 after done return: %+v", c2)
	}

	// Dependent c2 cannot resubmit while c1 is not done, and request cannot close.
	storeMustFailMove(t, s, reqID, c2.ID, c2.ID, RequestInput{State: "review", ExpectedVersion: 5, Revision: sha3}, "conflict")
	_, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: sha2, Verification: "incomplete", Summary: "incomplete summary", CardVersions: []string{c1.ID + "@8", c2.ID + "@5"},
	})
	assertStoreErrCode(t, err, "conflict")

	// Resubmit c1 -> done, then resubmit c2 -> done, then close.
	c1 = storeMutateCard(t, s, reqID, c1.ID, c1.ID, RequestInput{State: "review", ExpectedVersion: 8, Revision: sha2})
	c1 = storeMutateCard(t, s, reqID, domain.Coordinator, c1.ID, RequestInput{State: "done", ExpectedVersion: 9, Reason: "re-accepted c1"})
	c2 = storeMutateCard(t, s, reqID, c2.ID, c2.ID, RequestInput{State: "review", ExpectedVersion: 5, Revision: sha3})
	c2 = storeMutateCard(t, s, reqID, domain.Coordinator, c2.ID, RequestInput{State: "done", ExpectedVersion: 6, Reason: "re-accepted c2"})

	// Verify transition history preserved both submissions and the done -> development return.
	pageAny, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, CardID: c1.ID, Action: "transitions"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	items := pageAny.(RequestPage).Items
	if len(items) != 9 {
		t.Fatalf("expected 9 transitions for c1, got %d", len(items))
	}
	var retTr domain.CardTransition
	if err := json.Unmarshal(items[6], &retTr); err != nil {
		t.Fatal(err)
	}
	if retTr.From != "done" || retTr.To != "development" || retTr.Revision != "" || retTr.Author != domain.Coordinator {
		t.Fatalf("unexpected return transition: %+v", retTr)
	}

	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: sha3, Verification: "all verified", Summary: "all cards verified", CardVersions: []string{c1.ID + "@10", c2.ID + "@7"},
	}); err != nil {
		t.Fatal(err)
	}

	// Closed request blocks returning any card from done.
	storeMustFailMove(t, s, reqID, domain.Coordinator, c1.ID, RequestInput{State: "development", ExpectedVersion: 10, Reason: "after close"}, "conflict")
}

func seedReadyRequestForClose(t *testing.T, s *Store, projectID, sha string) (string, string) {
	t.Helper()
	var r domain.Request
	res, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: "Подготовить итог запроса", ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil || json.Unmarshal(res.Body, &r) != nil {
		t.Fatalf("create request: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	var c domain.RequestCard
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: r.ID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: "card"})
	if err != nil || json.Unmarshal(cardRes.Body, &c) != nil {
		t.Fatalf("add card: %v", err)
	}
	storeMutateCard(t, s, r.ID, c.ID, c.ID, RequestInput{State: "development", ExpectedVersion: 1})
	storeMutateCard(t, s, r.ID, c.ID, c.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
	storeMutateCard(t, s, r.ID, domain.Coordinator, c.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified"})
	return r.ID, c.ID
}

func assertLegacySummaryOmittedInStore(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_remove(record,'$.result.summary') WHERE id=?", reqID); err != nil {
		t.Fatal(err)
	}
	showAny, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	shown := showAny.(domain.Request)
	if shown.Result == nil || shown.Result.Summary != "" {
		t.Fatalf("expected legacy result with empty summary, got %+v", shown.Result)
	}
	rawShow, err := json.Marshal(shown.Result)
	if err != nil || strings.Contains(string(rawShow), `"summary"`) {
		t.Fatalf("expected legacy result JSON to omit summary, got %s (%v)", rawShow, err)
	}
	outAny, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "result"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	outcome := outAny.(domain.RequestOutcome)
	if outcome.Result == nil || outcome.Result.Summary != "" {
		t.Fatalf("expected legacy outcome with empty summary, got %+v", outcome.Result)
	}
}

func TestRequestCloseSummaryValidationIdempotencyAndLegacyRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "summary.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	p, _ := seed(t, s)
	const sha = "0123456789012345678901234567890123456789"
	reqID, _ := seedReadyRequestForClose(t, s, p.ID, sha)
	closeTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}

	badSummaries := []string{
		"",
		" \t\n ",
		"bad\x00summary",
		string([]byte{0xff, 0xfe}),
		strings.Repeat("ж", 4097), // 8194 UTF-8 bytes exceeds 8192-byte limit despite 4097 runes
	}
	for _, bad := range badSummaries {
		in := RequestInput{Revision: sha, Verification: "verified", Summary: bad}
		_, prepErr := s.PrepareRequestMutationWithPolicy(t.Context(), closeTarget, uuid.NewV4().String(), in, nil)
		assertStoreErrCode(t, prepErr, "invalid_request")
		_, mutErr := s.MutateRequest(t.Context(), closeTarget, uuid.NewV4().String(), in)
		assertStoreErrCode(t, mutErr, "invalid_request")
	}

	// Failed close attempts must leave request open with nil Result.
	openAny, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if openReq := openAny.(domain.Request); openReq.State != "in_progress" || openReq.Result != nil {
		t.Fatalf("request mutated by invalid close: %+v", openReq)
	}

	// Exact 8192-byte multi-byte UTF-8 summary succeeds on a separate request.
	reqMaxID, _ := seedReadyRequestForClose(t, s, p.ID, sha)
	maxSummary := strings.Repeat("ж", 4096) // exactly 8192 UTF-8 bytes
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqMaxID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: sha, Verification: "verified", Summary: maxSummary,
	}); err != nil {
		t.Fatalf("exact 8192 UTF-8 byte summary rejected: %v", err)
	}

	// Close with verbatim multi-line Cyrillic summary and test idempotency replay & conflict.
	closeKey := uuid.NewV4().String()
	wantSummary := "Изменено: добавлен обязательный итог при закрытии.\nПроверено: make lint test.\nОграничения: локальная ветка не опубликована."
	validIn := RequestInput{Revision: sha, Verification: "verified", Summary: wantSummary}
	closedRes, err := s.MutateRequest(t.Context(), closeTarget, closeKey, validIn)
	if err != nil {
		t.Fatal(err)
	}
	diffIn := RequestInput{Revision: sha, Verification: "verified", Summary: "Другой текст итога"}
	_, prepConflict := s.PrepareRequestMutationWithPolicy(t.Context(), closeTarget, closeKey, diffIn, nil)
	assertStoreErrCode(t, prepConflict, "conflict")
	if !strings.Contains(prepConflict.Error(), "idempotency key reused") {
		t.Fatalf("unexpected prepare conflict message: %v", prepConflict)
	}
	_, mutConflict := s.MutateRequest(t.Context(), closeTarget, closeKey, diffIn)
	assertStoreErrCode(t, mutConflict, "conflict")
	if !strings.Contains(mutConflict.Error(), "idempotency key reused") {
		t.Fatalf("unexpected mutate conflict message: %v", mutConflict)
	}

	replay, err := s.MutateRequest(t.Context(), closeTarget, closeKey, validIn)
	if err != nil || string(replay.Body) != string(closedRes.Body) {
		t.Fatalf("idempotent close replay mismatch: err=%v", err)
	}

	// Reopen DB and verify durable read across show and result.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	outAny, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "result"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome := outAny.(domain.RequestOutcome); outcome.Result == nil || outcome.Result.Summary != wantSummary || outcome.Result.Revision != sha {
		t.Fatalf("unexpected durable outcome: %+v", outcome.Result)
	}

	assertLegacySummaryOmittedInStore(t, s, reqID)
}

func setupReviewFlowRequest(t *testing.T, s *Store, projectID, goal string) string {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: projectID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if !req.UsesReviewFlow() {
		t.Fatalf("createRequest must default to review_flow_v1, got %q", req.ProtocolVersion)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	return req.ID
}

func addStoreCard(t *testing.T, s *Store, reqID, title string, consultation bool, deps ...string) domain.RequestCard {
	t.Helper()
	res, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{
		Title: title, Consultation: consultation, DependsOn: deps,
	})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(res.Body, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func readStoreCard(t *testing.T, s *Store, reqID, cardID string) domain.RequestCard {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, CardID: cardID, Action: "card"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	return raw.(domain.RequestCard)
}

func readStoreTransitions(t *testing.T, s *Store, reqID, cardID string) []domain.CardTransition {
	t.Helper()
	raw, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, CardID: cardID, Action: "transitions"}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	page := raw.(RequestPage)
	out := make([]domain.CardTransition, 0, len(page.Items))
	for _, item := range page.Items {
		var tr domain.CardTransition
		if err := json.Unmarshal(item, &tr); err != nil {
			t.Fatal(err)
		}
		out = append(out, tr)
	}
	return out
}

func assertTransitionActions(t *testing.T, trs []domain.CardTransition, want []string) {
	t.Helper()
	got := make([]string, len(trs))
	for i, tr := range trs {
		got[i] = tr.Action
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("transition actions = %v, want %v", got, want)
	}
}

func seedReadyWorkspaceRow(t *testing.T, s *Store, reqID, rootPath string) {
	t.Helper()
	now := "2026-12-24T10:00:00Z"
	baseSHA := strings.Repeat("0", 40)
	wtPath := filepath.Join(rootPath, "wt-"+reqID)
	adminDir := filepath.Join(rootPath, ".git", "worktrees", reqID)
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO request_workspaces(
 request_id,project_root,repo_common_dir,base_revision,branch,worktree_path,state,created_at,ready_at,worktree_dev,worktree_ino,git_file_dev,git_file_ino,admin_git_dir,admin_marker
) VALUES(?,?,?,?,?,?,'ready',?,?,'1','1','1','1',?,?)`,
		reqID, rootPath, filepath.Join(rootPath, ".git"), baseSHA, RequestWorkspaceBranchPrefix+reqID, wtPath, now, now, adminDir, "marker-"+reqID); err != nil {
		t.Fatal(err)
	}
}

// Observable failure: adding review_action to RequestInput without omitempty
// would break idempotency replay of pre-v36 mutation receipts, or fail to
// distinguish requests with different review_action values.
func TestLegacyRequestInputIdempotencyHashPreserved(t *testing.T) {
	// Fixed pre-v36 SHA-256 of {"Target":{"Action":"start","Actor":"coordinator","RequestID":"11111111-1111-4111-8111-111111111111","CardID":"","DecisionID":"","ReviewID":""},"Input":{}}
	const wantStartHash = "8902cb219c035e5cd6dc7fa6376e04abcad83767d7c2f5ba3d06169eb75e38b4"
	startMut := requestMutation(RequestTarget{
		Action: "start", Actor: domain.Coordinator, RequestID: "11111111-1111-4111-8111-111111111111",
	}, uuid.NewV4().String(), RequestInput{})
	if startMut.Hash != wantStartHash {
		t.Fatalf("legacy start hash changed: got %s want %s", startMut.Hash, wantStartHash)
	}

	// Fixed pre-v36 SHA-256 of legacy move input (no review_action field in JSON).
	moveTarget := RequestTarget{
		Action: "move", Actor: domain.Coordinator,
		RequestID: "11111111-1111-4111-8111-111111111111",
		CardID:    "22222222-2222-4222-8222-222222222222",
	}
	legacyMoveIn := RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"}
	rawLegacy, err := json.Marshal(legacyMoveIn)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawLegacy), "review_action") {
		t.Fatalf("empty ReviewAction leaked into JSON: %s", rawLegacy)
	}
	legacyHash := requestMutation(moveTarget, uuid.NewV4().String(), legacyMoveIn).Hash
	actionHash := requestMutation(moveTarget, uuid.NewV4().String(), RequestInput{
		State: "done", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok",
	}).Hash
	if legacyHash == actionHash {
		t.Fatal("review_action must change idempotency hash when non-empty")
	}
}

// Observable failure: an unrecognized protocol_version on a request could be
// silently treated as legacy and mutated instead of failing closed.
func TestUnknownRequestProtocolFailsClosedOnWrites(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	res, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: p.ID, Goal: "unknown protocol",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.protocol_version','future_v99') WHERE id=?", req.ID); err != nil {
		t.Fatal(err)
	}

	// Read remains allowed.
	shown, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: req.ID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{})
	if err != nil {
		t.Fatalf("read on unknown protocol failed: %v", err)
	}
	if got := shown.(domain.Request); got.ProtocolVersion != "future_v99" || got.HasSupportedProtocol() {
		t.Fatalf("unexpected read request: %+v", got)
	}

	// Writes fail closed in both PrepareRequestMutationWithPolicy and MutateRequest.
	for _, tc := range []struct {
		target RequestTarget
		in     RequestInput
	}{
		{RequestTarget{RequestID: req.ID, Actor: domain.Coordinator, Action: "start"}, RequestInput{}},
		{RequestTarget{RequestID: req.ID, Actor: domain.RequestOwner, Action: "message"}, RequestInput{Recipient: domain.Coordinator, Text: "hi"}},
	} {
		_, prepErr := s.PrepareRequestMutationWithPolicy(t.Context(), tc.target, uuid.NewV4().String(), tc.in, nil)
		assertStoreErrCode(t, prepErr, "conflict")
		_, mutErr := s.MutateRequest(t.Context(), tc.target, uuid.NewV4().String(), tc.in)
		assertStoreErrCode(t, mutErr, "conflict")
	}
}

func runTwoReworkRoundsAndAccept(t *testing.T, s *Store, reqID string, cardA, cardB domain.RequestCard, shaA1, shaA2, shaA3 string) domain.RequestCard {
	t.Helper()
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: shaA1})
	if cardA.ReviewRound != 1 || cardA.ReviewStatus != domain.CardReviewStatusPendingReview {
		t.Fatalf("unexpected cardA after first submit: %+v", cardA)
	}
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 1}, "conflict")

	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "fix round 1"})
	if cardA.State != "review" || cardA.ReviewStatus != domain.CardReviewStatusReworkRequested || cardA.Revision != "" {
		t.Fatalf("unexpected cardA after rework 1: %+v", cardA)
	}
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 4, Revision: shaA2})
	if cardA.ReviewRound != 2 || cardA.ReviewStatus != domain.CardReviewStatusPendingReview || cardA.Revision != shaA2 {
		t.Fatalf("unexpected cardA after resubmit 1: %+v", cardA)
	}
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 5, Reason: "fix round 2"})
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 6, Revision: shaA3})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 7, Reason: "accepted round 3"})
	if cardA.ReviewRound != 3 || !cardA.HasValidAcceptance() || cardA.Acceptance.Version != 8 || cardA.Acceptance.Revision != shaA3 {
		t.Fatalf("unexpected accepted cardA: %+v", cardA)
	}
	assertTransitionActions(t, readStoreTransitions(t, s, reqID, cardA.ID), []string{
		domain.CardTransitionActionStart,
		domain.CardTransitionActionSubmit,
		domain.CardTransitionActionRework,
		domain.CardTransitionActionResubmit,
		domain.CardTransitionActionRework,
		domain.CardTransitionActionResubmit,
		domain.CardTransitionActionAccept,
	})
	var cardDoneCount int
	if err := s.db.QueryRowContext(t.Context(), "SELECT count(*) FROM request_events WHERE request_id=? AND kind=?", reqID, domain.RequestEventCardDone).Scan(&cardDoneCount); err != nil || cardDoneCount != 0 {
		t.Fatalf("expected 0 card_done events before close, got %d err=%v", cardDoneCount, err)
	}
	return cardA
}

// Observable failure: in-stage rework, transitive invalidation, started-B
// version invalidation, preserved SHA re-accept vs explicit rework, independent
// branch isolation, intermediate stage progression, or consultation could break
// the A -> B -> C + D review-flow contract.
func TestReviewFlowChainInvalidationIntermediateStagesAndConsultation(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	reqID := setupReviewFlowRequest(t, s, p.ID, "review flow chain A->B->C + D")
	seedReadyWorkspaceRow(t, s, reqID, p.RootPath)

	cardA := addStoreCard(t, s, reqID, "Card A", false)
	cardB := addStoreCard(t, s, reqID, "Card B", false, cardA.ID)
	cardC := addStoreCard(t, s, reqID, "Card C", false, cardB.ID)
	cardD := addStoreCard(t, s, reqID, "Card D independent", false)

	shaA1, shaA2, shaA3 := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("3", 40)
	shaA4 := strings.Repeat("4", 40)
	shaB1, shaB2 := strings.Repeat("5", 40), strings.Repeat("6", 40)
	shaC1, shaD1 := strings.Repeat("7", 40), strings.Repeat("8", 40)

	// Unstarted B cannot start until A is accepted; independent D can start immediately.
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 1}, "conflict")
	cardD = storeMutateCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardD = storeMutateCard(t, s, reqID, cardD.ID, cardD.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: shaD1})
	cardD = storeMutateCard(t, s, reqID, domain.Coordinator, cardD.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "D accepted"})

	cardA = runTwoReworkRoundsAndAccept(t, s, reqID, cardA, cardB, shaA1, shaA2, shaA3)

	// Started B (in development) is invalidated when A gets rework; stale version cannot submit.
	cardB = storeMutateCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 8, Reason: "rework A while B in dev"})
	cardBReloaded := readStoreCard(t, s, reqID, cardB.ID)
	if cardBReloaded.State != "development" || cardBReloaded.Version != 3 {
		t.Fatalf("started B should be version-bumped in development, got %+v", cardBReloaded)
	}
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1}, "conflict")
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: 3, Revision: shaB1}, "conflict")
	if cUnstarted := readStoreCard(t, s, reqID, cardC.ID); cUnstarted.Version != 1 || cUnstarted.State != "planned" {
		t.Fatalf("unstarted C should remain untouched at planned v1, got %+v", cUnstarted)
	}
	// Re-accept A; B still cannot submit on stale v2, must use v3.
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 9, Revision: shaA4})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 10, Reason: "A re-accepted"})
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: shaB1}, "conflict")
	cardB = storeMutateCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: 3, Revision: shaB1})
	cardB = storeMutateCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B accepted"})
	if len(cardB.Acceptance.Dependencies) != 1 || cardB.Acceptance.Dependencies[0] != (domain.CardDependencyAcceptance{CardID: cardA.ID, Version: 11, Revision: shaA4}) {
		t.Fatalf("unexpected B dependency acceptance snapshot: %+v", cardB.Acceptance)
	}

	// Start, submit, and accept C.
	cardC = storeMutateCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardC = storeMutateCard(t, s, reqID, cardC.ID, cardC.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: shaC1})
	cardC = storeMutateCard(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "C accepted"})

	cardA, cardB = assertTransitiveInvalidationAndReaccept(t, s, reqID, cardA, cardB, cardC, cardD, shaA1, shaB1, shaC1)
	assertExplicitReworkOnDependentAfterInvalidation(t, s, reqID, cardA, cardB, shaA1, shaB2)
	assertReviewFlowIntermediateStagesAndConsultation(t, s, p.ID, p.RootPath)
}

func assertTransitiveInvalidationAndReaccept(
	t *testing.T,
	s *Store,
	reqID string,
	cardA, cardB, cardC, cardD domain.RequestCard,
	shaANew, shaB1, shaC1 string,
) (domain.RequestCard, domain.RequestCard) {
	t.Helper()
	dBeforeVersion := cardD.Version
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "API tweak in A"})

	cardB = readStoreCard(t, s, reqID, cardB.ID)
	cardC = readStoreCard(t, s, reqID, cardC.ID)
	cardDAfter := readStoreCard(t, s, reqID, cardD.ID)
	if cardB.ReviewStatus != domain.CardReviewStatusReverifyRequired || cardB.Acceptance != nil || cardB.Revision != shaB1 || cardB.Version != 6 {
		t.Fatalf("B not properly invalidated with preserved SHA: %+v", cardB)
	}
	if cardC.ReviewStatus != domain.CardReviewStatusReverifyRequired || cardC.Acceptance != nil || cardC.Revision != shaC1 || cardC.Version != 5 {
		t.Fatalf("C not properly invalidated with preserved SHA: %+v", cardC)
	}
	if cardDAfter.Version != dBeforeVersion || !cardDAfter.HasValidAcceptance() {
		t.Fatalf("independent card D must remain untouched: %+v", cardDAfter)
	}
	assertDependencyInvalidationReasonIsolation(t, s, reqID, cardA.ID, "API tweak in A", cardB.ID, cardC.ID)

	// Re-submit and re-accept A; verify C cannot be accepted before B.
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: shaANew})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "A fixed"})
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardC.Version, Reason: "skip B"}, "conflict")

	// Path 1: Re-accept B on preserved SHA (no new commit), then re-accept C.
	cardB = storeMutateCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "B still valid on updated A"})
	if cardB.Revision != shaB1 || cardB.Acceptance.Dependencies[0].Version != cardA.Acceptance.Version {
		t.Fatalf("re-accepted B mismatch: %+v", cardB)
	}
	cardC = storeMutateCard(t, s, reqID, domain.Coordinator, cardC.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardC.Version, Reason: "C still valid on re-accepted B"})
	if cardC.Revision != shaC1 || cardC.Acceptance.Dependencies[0].Version != cardB.Acceptance.Version {
		t.Fatalf("re-accepted C mismatch: %+v", cardC)
	}
	return cardA, cardB
}

func assertDependencyInvalidationReasonIsolation(t *testing.T, s *Store, reqID, rootCardID, rootReason string, depCardIDs ...string) {
	t.Helper()
	trA := readStoreTransitions(t, s, reqID, rootCardID)
	if len(trA) == 0 || trA[len(trA)-1].Action != domain.CardTransitionActionRework || trA[len(trA)-1].Reason != rootReason {
		t.Fatalf("expected full rework reason on %s transition, got %+v", rootCardID, trA)
	}
	wantDepReason := "dependency " + rootCardID + " reworked"
	for _, depCardID := range depCardIDs {
		raw, err := s.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: depCardID, CardID: depCardID, Action: "transitions"}, RequestQuery{})
		if err != nil {
			t.Fatalf("developer read transitions for %s: %v", depCardID, err)
		}
		page := raw.(RequestPage)
		if len(page.Items) == 0 {
			t.Fatalf("expected transitions for %s", depCardID)
		}
		var last domain.CardTransition
		if err := json.Unmarshal(page.Items[len(page.Items)-1], &last); err != nil {
			t.Fatalf("decode transition for %s: %v", depCardID, err)
		}
		if last.Action != domain.CardTransitionActionDependencyInvalidated || last.Reason != wantDepReason || strings.Contains(last.Reason, rootReason) {
			t.Fatalf("dependent %s invalidation transition leaked or mismatched reason: %+v", depCardID, last)
		}
	}
}

func assertExplicitReworkOnDependentAfterInvalidation(
	t *testing.T,
	s *Store,
	reqID string,
	cardA, cardB domain.RequestCard,
	shaANew, shaB2 string,
) {
	t.Helper()
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "second A change"})
	cardB = readStoreCard(t, s, reqID, cardB.ID)
	cardB = storeMutateCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardB.Version, Reason: "B needs adaptation too"})
	if cardB.ReviewStatus != domain.CardReviewStatusReworkRequested || cardB.Revision != "" {
		t.Fatalf("explicit rework on B failed: %+v", cardB)
	}
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardB.Version, Revision: shaB2}, "conflict")
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: shaANew})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "A accepted again"})
	cardB = storeMutateCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardB.Version, Revision: shaB2})
	if cardB.ReviewRound != 2 || cardB.Revision != shaB2 {
		t.Fatalf("unexpected B after resubmit: %+v", cardB)
	}
	cardB = storeMutateCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardB.Version, Reason: "B accepted after rework"})
	if !cardB.HasValidAcceptance() || cardB.Acceptance.Dependencies[0].Version != cardA.Acceptance.Version {
		t.Fatalf("unexpected B after re-accept: %+v", cardB)
	}
}

func assertConsultationApprovedBeforeDepAccepted(t *testing.T, s *Store, reqID, cardBID string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "message"}, uuid.NewV4().String(), RequestInput{Recipient: cardBID, Text: "confirm plan"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: cardBID, Action: "message"}, uuid.NewV4().String(), RequestInput{Recipient: domain.Coordinator, Text: "plan confirmed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardBID, Action: "approve-card"}, uuid.NewV4().String(), RequestInput{ExpectedVersion: 1, Reason: "approved"}); err != nil {
		t.Fatal(err)
	}
	bTrs := readStoreTransitions(t, s, reqID, cardBID)
	if len(bTrs) != 1 || bTrs[0].From != "planned" || bTrs[0].To != "planned" || bTrs[0].Action != domain.CardTransitionActionApproveConsultation {
		t.Fatalf("unexpected consultation approval transition: %+v", bTrs)
	}
	storeMustFailMove(t, s, reqID, cardBID, cardBID, RequestInput{State: "development", ExpectedVersion: 2}, "conflict")
}

func assertPlanMoveFlags(t *testing.T, s *Store, target RequestTarget, in RequestInput, wantWS, wantTip bool, wantRev string) {
	t.Helper()
	plan, err := s.PrepareRequestMutationWithPolicy(t.Context(), target, uuid.NewV4().String(), in, nil)
	if err != nil {
		t.Fatalf("PrepareRequestMutationWithPolicy(%s/%s) failed: %v", in.State, in.ReviewAction, err)
	}
	if plan.NeedsWorkspaceOp != wantWS || plan.RequireTip != wantTip || plan.EffectiveRevision != wantRev {
		t.Fatalf("plan(%s/%s) = (ws=%v tip=%v rev=%q), want (ws=%v tip=%v rev=%q)",
			in.State, in.ReviewAction, plan.NeedsWorkspaceOp, plan.RequireTip, plan.EffectiveRevision, wantWS, wantTip, wantRev)
	}
}

func assertReviewFlowIntermediateStagesAndConsultation(t *testing.T, s *Store, projectID, rootPath string) {
	t.Helper()
	reqID := setupReviewFlowRequest(t, s, projectID, "intermediate stages and consultation")
	seedReadyWorkspaceRow(t, s, reqID, rootPath)

	cardA := addStoreCard(t, s, reqID, "Card A stages", false)
	cardB := addStoreCard(t, s, reqID, "Card B consultation", true, cardA.ID)
	sha1, sha2, sha3 := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)

	assertConsultationApprovedBeforeDepAccepted(t, s, reqID, cardB.ID)

	// Advance A review -> testing WITHOUT accept: must NOT bypass acceptance.
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: 1})
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "run staging tests"})
	if cardA.State != "testing" || cardA.ReviewStatus != domain.CardReviewStatusPendingReview || cardA.HasValidAcceptance() {
		t.Fatalf("advancing to testing must not grant acceptance: %+v", cardA)
	}
	storeMustFailMove(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 2}, "conflict")

	// Rework inside testing must NOT roll back stage; resubmit stays in testing with RequireTip=true.
	coordMoveA := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardA.ID, Action: "move"}
	devMoveA := RequestTarget{RequestID: reqID, Actor: cardA.ID, CardID: cardA.ID, Action: "move"}
	assertPlanMoveFlags(t, s, coordMoveA, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "test failed"}, false, false, "")
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: cardA.Version, Reason: "test failed"})
	if cardA.State != "testing" || cardA.ReviewStatus != domain.CardReviewStatusReworkRequested {
		t.Fatalf("rework in testing rolled back stage: %+v", cardA)
	}
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "pull_request", ExpectedVersion: cardA.Version, Reason: "skip fix"}, "conflict")

	assertPlanMoveFlags(t, s, devMoveA, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: sha2}, true, true, sha2)
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: cardA.Version, Revision: sha2})
	if cardA.State != "testing" || cardA.ReviewRound != 2 {
		t.Fatalf("resubmit in testing unexpected: %+v", cardA)
	}

	assertPlanMoveFlags(t, s, coordMoveA, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "tests green"}, true, false, sha2)
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: cardA.Version, Reason: "tests green"})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "pull_request", ExpectedVersion: cardA.Version, Reason: "open PR"})
	cardA = storeMutateCard(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "release", ExpectedVersion: cardA.Version, Reason: "prep release"})
	if !cardA.HasValidAcceptance() || cardA.State != "release" || cardA.Acceptance.Version != 7 {
		t.Fatalf("advancing accepted card to release lost acceptance: %+v", cardA)
	}

	// Now B can start, submit, and be accepted against A in release stage.
	cardB = storeMutateCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "development", ExpectedVersion: 2})
	cardB = storeMutateCard(t, s, reqID, cardB.ID, cardB.ID, RequestInput{State: "review", ExpectedVersion: 3, Revision: sha3})
	cardB = storeMutateCard(t, s, reqID, domain.Coordinator, cardB.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "B accepted"})
	if !cardB.HasValidAcceptance() || cardB.Acceptance.Dependencies[0].Version != 7 {
		t.Fatalf("unexpected B acceptance against A in release: %+v", cardB)
	}
}

// Observable failure: wrong role, stale expected_version, repeated action
// without basis, unaccepted dependency, expired/inactive claim, coordinator SHA
// substitution, disallowed legacy transitions, or non-idempotent replay could
// corrupt review-flow state or duplicate transitions.
func TestReviewFlowNegativeCasesAndIdempotencyReplay(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	reqID := setupReviewFlowRequest(t, s, p.ID, "review flow negative cases")
	cardA := addStoreCard(t, s, reqID, "Card A", false)
	cardB := addStoreCard(t, s, reqID, "Card B", false, cardA.ID)
	sha1, sha2, shaAlt := strings.Repeat("1", 40), strings.Repeat("2", 40), strings.Repeat("9", 40)

	// Disallowed legacy review_action on legacy request.
	legacyReqID := createStoreRequest(t, s, p.ID, "legacy req")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: legacyReqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	legacyCard := addStoreCard(t, s, legacyReqID, "legacy card", false)
	storeMustFailMove(t, s, legacyReqID, domain.Coordinator, legacyCard.ID, RequestInput{State: "planned", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 1, Reason: "nope"}, "conflict")
	storeMustFailMove(t, s, legacyReqID, domain.Coordinator, legacyCard.ID, RequestInput{State: "planned", ReviewAction: "bogus", ExpectedVersion: 1, Reason: "nope"}, "invalid_request")

	// Start and submit A; test wrong roles and disallowed transitions.
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "development", ExpectedVersion: 1, Reason: "coord start"}, "forbidden")
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "development", ExpectedVersion: 1})
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1, Reason: "coord submit"}, "forbidden")
	cardA = storeMutateCard(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1})

	// Wrong roles in review.
	storeMustFailMove(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "self accept"}, "forbidden")
	storeMustFailMove(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "self rework"}, "forbidden")
	storeMustFailMove(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "dev testing"}, "forbidden")
	storeMustFailMove(t, s, reqID, cardB.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 3, Revision: sha2}, "forbidden")

	// Disallowed moves in review_flow_v1: manual done, review->development, same-stage without action, mismatched state, missing state, missing reason.
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "done", ExpectedVersion: 3, Reason: "manual done"}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "development", ExpectedVersion: 3, Reason: "rollback"}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ExpectedVersion: 3, Reason: "noop"}, "invalid_request")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "missing state"}, "invalid_request")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "testing", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "mismatch state"}, "invalid_request")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3}, "invalid_request")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: "bogus", ExpectedVersion: 3, Reason: "bad action"}, "invalid_request")

	// SHA substitution by coordinator on accept/stage advance, and SHA on rework.
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "swap", Revision: shaAlt}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "testing", ExpectedVersion: 3, Reason: "swap", Revision: shaAlt}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 3, Reason: "with sha", Revision: shaAlt}, "invalid_request")

	// Repeated action without basis: resubmit while pending_review.
	storeMustFailMove(t, s, reqID, cardA.ID, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 3, Revision: sha2}, "conflict")

	// Stale expected_version.
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 2, Reason: "stale"}, "conflict")

	// Expired / inactive claim rejected before mutation; active claim succeeds.
	activeClaim := uuid.NewV4().String()
	expiredClaim := uuid.NewV4().String()
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,claim,phase,wake,consumed)
 VALUES(?,'coordinator',?,'running',1,1)
 ON CONFLICT(request_id,participant) DO UPDATE SET claim=excluded.claim,phase='running'`, reqID, activeClaim); err != nil {
		t.Fatal(err)
	}
	_, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardA.ID, Action: "move", Claim: expiredClaim}, uuid.NewV4().String(), RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "expired claim",
	})
	assertStoreErrCode(t, err, "unauthorized")

	// Idempotency replay of accept with active claim returns exact receipt with no duplicate transitions.
	acceptKey := uuid.NewV4().String()
	acceptTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardA.ID, Action: "move", Claim: activeClaim}
	acceptIn := RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "accepted with claim", Revision: sha1}
	firstAccept, err := s.MutateRequest(t.Context(), acceptTarget, acceptKey, acceptIn)
	if err != nil {
		t.Fatalf("accept with active claim failed: %v", err)
	}
	trsAfterFirst := len(readStoreTransitions(t, s, reqID, cardA.ID))
	replayAccept, err := s.MutateRequest(t.Context(), acceptTarget, acceptKey, acceptIn)
	if err != nil || string(replayAccept.Body) != string(firstAccept.Body) {
		t.Fatalf("accept replay mismatch: err=%v", err)
	}
	if got := len(readStoreTransitions(t, s, reqID, cardA.ID)); got != trsAfterFirst {
		t.Fatalf("accept replay duplicated transitions: got %d want %d", got, trsAfterFirst)
	}
	// Reusing acceptKey with different payload conflicts.
	_, err = s.MutateRequest(t.Context(), acceptTarget, acceptKey, RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "different reason", Revision: sha1,
	})
	assertStoreErrCode(t, err, "conflict")

	// Repeated accept when already accepted fails.
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 4, Reason: "double accept"}, "conflict")

	// Inactive claim (phase='idle') fails even on replay.
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='idle' WHERE request_id=? AND participant='coordinator'", reqID); err != nil {
		t.Fatal(err)
	}
	_, err = s.MutateRequest(t.Context(), acceptTarget, acceptKey, acceptIn)
	assertStoreErrCode(t, err, "unauthorized")

	// Rework + idempotency replay + repeated rework failure + coordinator cannot resubmit.
	reworkKey := uuid.NewV4().String()
	reworkTarget := RequestTarget{RequestID: reqID, Actor: domain.Coordinator, CardID: cardA.ID, Action: "move"}
	reworkIn := RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 4, Reason: "needs change"}
	firstRework, err := s.MutateRequest(t.Context(), reworkTarget, reworkKey, reworkIn)
	if err != nil {
		t.Fatal(err)
	}
	trsAfterRework := len(readStoreTransitions(t, s, reqID, cardA.ID))
	replayRework, err := s.MutateRequest(t.Context(), reworkTarget, reworkKey, reworkIn)
	if err != nil || string(replayRework.Body) != string(firstRework.Body) {
		t.Fatalf("rework replay mismatch: err=%v", err)
	}
	if got := len(readStoreTransitions(t, s, reqID, cardA.ID)); got != trsAfterRework {
		t.Fatalf("rework replay duplicated transitions: got %d want %d", got, trsAfterRework)
	}
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionRework, ExpectedVersion: 5, Reason: "double rework"}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 5, Reason: "accept during rework"}, "conflict")
	storeMustFailMove(t, s, reqID, domain.Coordinator, cardA.ID, RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Reason: "coord resubmit", Revision: sha2}, "forbidden")

	// Resubmit + idempotency replay.
	resubmitKey := uuid.NewV4().String()
	resubmitTarget := RequestTarget{RequestID: reqID, Actor: cardA.ID, CardID: cardA.ID, Action: "move"}
	resubmitIn := RequestInput{State: "review", ReviewAction: domain.CardReviewActionResubmit, ExpectedVersion: 5, Revision: sha2}
	firstResubmit, err := s.MutateRequest(t.Context(), resubmitTarget, resubmitKey, resubmitIn)
	if err != nil {
		t.Fatal(err)
	}
	trsAfterResubmit := len(readStoreTransitions(t, s, reqID, cardA.ID))
	replayResubmit, err := s.MutateRequest(t.Context(), resubmitTarget, resubmitKey, resubmitIn)
	if err != nil || string(replayResubmit.Body) != string(firstResubmit.Body) {
		t.Fatalf("resubmit replay mismatch: err=%v", err)
	}
	if got := len(readStoreTransitions(t, s, reqID, cardA.ID)); got != trsAfterResubmit {
		t.Fatalf("resubmit replay duplicated transitions: got %d want %d", got, trsAfterResubmit)
	}
}
