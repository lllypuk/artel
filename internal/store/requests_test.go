package store

import (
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
	target.Actor = c.ID
	mutate("move", RequestInput{ExpectedVersion: 1, State: "development"})
	mutate("move", RequestInput{ExpectedVersion: 2, State: "review", Revision: sha})
	target.Actor = domain.Coordinator
	mutate("move", RequestInput{Reason: "observed completed work", ExpectedVersion: 3, State: "done"})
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
		ProjectID: p.ID, Goal: "role enforcement and done return",
	})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	if err := json.Unmarshal(createRes.Body, &req); err != nil {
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
		ProjectID: projectID, Goal: "Подготовить итог запроса",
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
	storeMutateCard(t, s, r.ID, domain.Coordinator, c.ID, RequestInput{State: "done", ExpectedVersion: 3, Reason: "verified"})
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

func TestDirectRequestMutationsBlockedWithoutEpicGoalApproval(t *testing.T) {
	s := openTest(t)
	p, _ := seed(t, s)
	req1, _, view := createLinkedPair(t, s, p.ID)

	// Ordinary epic_key-only request keeps v3 direct start behavior without any epic goal.
	epicOnlyRes, err := s.MutateRequest(t.Context(), RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), RequestInput{
		ProjectID: p.ID, Goal: "Channel only", EpicKey: "epic-approval-1a",
	})
	if err != nil {
		t.Fatal(err)
	}
	var epicOnly domain.Request
	if err := json.Unmarshal(epicOnlyRes.Body, &epicOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: epicOnly.ID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("epic_key-only direct start must remain allowed: %v", err)
	}

	// Direct start (both PrepareRequestMutationWithPolicy and MutateRequest) is blocked before approval.
	startTarget := RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "start"}
	_, err = s.PrepareRequestMutationWithPolicy(t.Context(), startTarget, uuid.NewV4().String(), RequestInput{}, nil)
	assertStoreErrCode(t, err, "conflict")
	_, err = s.MutateRequest(t.Context(), startTarget, uuid.NewV4().String(), RequestInput{})
	assertStoreErrCode(t, err, "conflict")

	// Owner message remains permitted even before epic goal approval.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.RequestOwner, Action: "message"}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "owner note before approval",
	}); err != nil {
		t.Fatalf("owner message must stay allowed: %v", err)
	}

	// Approve v1 -> start and add-card succeed, then revise to v2 (unapproved) -> move and SaveRequestPlan block.
	mustDecideEpicGoal(t, s, domain.RequestOwner, view.Goal.ID, "", DecideEpicGoalInput{
		ProjectID: p.ID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved,
	})
	if _, err := s.MutateRequest(t.Context(), startTarget, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start after v1 approval: %v", err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: "Work item"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	mustReviseEpicGoal(t, s, domain.Coordinator, view.Goal.ID, ReviseEpicGoalVersionInput{
		ProjectID:       p.ID,
		ExpectedVersion: 1,
		Goal:            "Unapproved v2",
		Criteria:        []domain.EpicGoalCriterion{{ID: "auth-cache", Description: "v2", Required: true}},
		Boundaries:      []string{"Local only"},
		DeliveryScope:   []domain.EpicGoalDeliveryItem{{Key: "feature-a", Title: "A", CriteriaIDs: []string{"auth-cache"}}},
	})
	moveTarget := RequestTarget{RequestID: req1, Actor: card.ID, CardID: card.ID, Action: "move"}
	_, err = s.PrepareRequestMutationWithPolicy(t.Context(), moveTarget, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1}, nil)
	assertStoreErrCode(t, err, "conflict")
	_, err = s.MutateRequest(t.Context(), moveTarget, uuid.NewV4().String(), RequestInput{State: "development", ExpectedVersion: 1})
	assertStoreErrCode(t, err, "conflict")
	_, err = s.SaveRequestPlan(t.Context(), RequestTarget{RequestID: req1, Actor: domain.Coordinator}, uuid.NewV4().String(), SaveRequestPlanInput{
		ExpectedVersion: 0, Text: "plan blocked on unapproved v2", CardIDs: []string{card.ID},
	})
	assertStoreErrCode(t, err, "conflict")
}
