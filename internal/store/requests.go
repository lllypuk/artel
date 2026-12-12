package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateRequests(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 7 {
		if _, err := tx.ExecContext(ctx, requestsSchema); err != nil {
			return err
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,project_id,record FROM work_requests LIMIT 0",
		"SELECT request_id,id,record FROM request_cards LIMIT 0",
		"SELECT request_id,card_id,record FROM request_transitions LIMIT 0",
		"SELECT request_id,id,record FROM request_channel LIMIT 0",
		"SELECT request_id,id,record FROM request_decisions LIMIT 0",
	}, "invalid request schema")
}

type RequestInput struct {
	CardVersions    []string `json:"card_versions,omitempty"`
	ProjectID       string   `json:"project_id,omitempty"`
	Goal            string   `json:"goal,omitempty"`
	Title           string   `json:"title,omitempty"`
	DependsOn       []string `json:"depends_on,omitempty"`
	State           string   `json:"state,omitempty"`
	ExpectedVersion int64    `json:"expected_version,omitempty"`
	Revision        string   `json:"revision,omitempty"`
	Verification    string   `json:"verification,omitempty"`
	Reason          string   `json:"reason,omitempty"`
	Recipient       string   `json:"recipient,omitempty"`
	Text            string   `json:"text,omitempty"`
	Question        string   `json:"question,omitempty"`
	Options         []string `json:"options,omitempty"`
	Recommendation  string   `json:"recommendation,omitempty"`
	Scope           string   `json:"scope,omitempty"`
	Choice          string   `json:"choice,omitempty"`
}

// RequestTarget selects an operation and its authenticated logical actor. The
// developer's address is its immutable card ID, scoped to this request.
type RequestTarget struct {
	Action, Actor, RequestID, CardID, DecisionID string
}

type requestTx struct {
	ctx context.Context
	tx  *sql.Tx
	RequestTarget
	request domain.Request
	now     string
}

func (s *Store) RequestInstance(ctx context.Context) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, "SELECT instance_id FROM metadata WHERE id=1").Scan(&id)
	return id, err
}

func requestRecord[T any](row *sql.Row) (T, error) {
	var out T
	var record []byte
	err := row.Scan(&record)
	if errors.Is(err, sql.ErrNoRows) {
		return out, &domain.Error{Code: "not_found", Message: "request resource not found"}
	}
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(record, &out)
	return out, err
}

func (t *requestTx) card(id string) (domain.RequestCard, error) {
	return requestRecord[domain.RequestCard](t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", t.RequestID, id))
}

func requestDenied() error {
	return &domain.Error{Code: "forbidden", Message: "operation outside assignment"}
}

func (t *requestTx) participant(actor string) error {
	if actor == domain.RequestOwner || actor == domain.Coordinator {
		return nil
	}
	if !observerUUID(actor) {
		return requestDenied()
	}
	var found bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_cards WHERE request_id=? AND id=?)", t.RequestID, actor).Scan(&found)
	if err == nil && !found {
		return requestDenied()
	}
	return err
}

func (t *requestTx) authorize() error {
	if t.Action == "create" || t.Action == "list" {
		if t.Actor != domain.RequestOwner {
			return requestDenied()
		}
		return nil
	}
	if err := t.participant(t.Actor); err != nil {
		return err
	}
	var err error
	t.request, err = requestRecord[domain.Request](t.tx.QueryRowContext(t.ctx, "SELECT record FROM work_requests WHERE id=?", t.RequestID))
	if err != nil {
		return err
	}
	switch t.Action {
	case "start", "close", "add-card", "ask":
		if t.Actor != domain.Coordinator {
			return requestDenied()
		}
	case "answer", "credential":
		if t.Actor != domain.RequestOwner {
			return requestDenied()
		}
	case "move":
		if t.Actor != domain.Coordinator && t.Actor != t.CardID {
			return requestDenied()
		}
	case "card", "transitions":
		if t.Actor != domain.RequestOwner && t.Actor != domain.Coordinator && t.Actor != t.CardID {
			return requestDenied()
		}
	}
	return nil
}

func hasColumn(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	var query string
	switch table {
	case "work_requests":
		query = "SELECT count(*) FROM pragma_table_info('work_requests') WHERE name=?"
	case "request_cards":
		query = "SELECT count(*) FROM pragma_table_info('request_cards') WHERE name=?"
	case "request_channel":
		query = "SELECT count(*) FROM pragma_table_info('request_channel') WHERE name=?"
	default:
		return false, errors.New("unknown table")
	}
	var count int
	err := tx.QueryRowContext(ctx, query, column).Scan(&count)
	return count > 0, err
}

func (t *requestTx) write(query string, value any, args ...any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = t.tx.ExecContext(t.ctx, query, append([]any{string(data)}, args...)...)
	return err
}

func (s *Store) MutateRequest(ctx context.Context, target RequestTarget, key string, in RequestInput) (Result, error) {
	if !observerUUID(key) {
		return Result{}, domain.Invalid("canonical idempotency UUID required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()
	t := requestTx{ctx: ctx, tx: tx, RequestTarget: target, now: time.Now().UTC().Format(time.RFC3339Nano)}
	if err = t.authorize(); err != nil {
		return Result{}, err
	}
	m := Mutation{Key: key, Method: "ACP", Path: target.Action, Hash: observerHash(struct {
		Target RequestTarget
		Input  RequestInput
	}{target, in})}
	result, found, err := resultReplay(ctx, tx, m, false)
	if err != nil || found {
		return result, err
	}
	value, err := t.mutate(in)
	if err != nil {
		return Result{}, err
	}
	if err := t.schedule(value); err != nil {
		return Result{}, err
	}
	result.Status = 200
	result.Body, err = json.Marshal(value)
	if err != nil {
		return Result{}, err
	}
	if err = resultReceipt(ctx, tx, m, result); err != nil {
		return Result{}, err
	}
	return result, tx.Commit()
}

func (t *requestTx) writableProject(id string) error {
	var archived bool
	err := t.tx.QueryRowContext(t.ctx, "SELECT archived FROM projects WHERE id=?", id).Scan(&archived)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.Error{Code: "not_found", Message: "project not found"}
	}
	if err == nil && archived {
		return domain.Conflict("project is archived")
	}
	return err
}

func (t *requestTx) mutate(in RequestInput) (any, error) {
	if t.Action == "create" {
		if !observerUUID(in.ProjectID) || !validResultText(in.Goal, 16384, true) {
			return nil, domain.Invalid("project and goal required")
		}
		if err := t.writableProject(in.ProjectID); err != nil {
			return nil, err
		}
		r := domain.Request{ID: uuid.NewV4().String(), ProjectID: in.ProjectID, Goal: in.Goal, State: "todo", Coordinator: domain.Coordinator, CreatedAt: t.now}
		return r, t.write("INSERT INTO work_requests(record,id,project_id) VALUES(?,?,?)", r, r.ID, r.ProjectID)
	}
	if err := t.writableProject(t.request.ProjectID); err != nil {
		return nil, err
	}
	if t.request.State == "done" {
		return nil, domain.Conflict("request is closed")
	}
	switch t.Action {
	case "start":
		if t.request.State != "todo" {
			return nil, domain.Conflict("request already started")
		}
		t.request.State = "in_progress"
		hasStartedAt, err := hasColumn(t.ctx, t.tx, "work_requests", "started_at")
		if err != nil {
			return nil, err
		}
		if hasStartedAt {
			return t.request, t.write("UPDATE work_requests SET record=?, started_at=? WHERE id=?", t.request, t.now, t.RequestID)
		}
		return t.request, t.write("UPDATE work_requests SET record=? WHERE id=?", t.request, t.RequestID)
	case "message":
		return t.message(in)
	}
	if t.request.State != "in_progress" {
		return nil, domain.Conflict("request must be in progress")
	}
	switch t.Action {
	case "close":
		return t.close(in)
	case "add-card":
		return t.addCard(in)
	case "move":
		return t.move(in)
	case "ask":
		return t.ask(in)
	case "answer":
		return t.answer(in)
	default:
		return nil, domain.Invalid("unknown request action")
	}
}

func validRevision(value string) bool {
	if (len(value) != 40 && len(value) != 64) || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (t *requestTx) close(in RequestInput) (any, error) {
	if !validRevision(in.Revision) || !validResultText(in.Verification, 8192, true) {
		return nil, domain.Invalid("exact revision and verification required")
	}
	cards, err := t.verifiedCards(in)
	if err != nil {
		return nil, err
	}
	var unresolved bool
	err = t.tx.QueryRowContext(t.ctx, "SELECT EXISTS(SELECT 1 FROM request_decisions WHERE request_id=? AND json_extract(record,'$.choice')='')", t.RequestID).Scan(&unresolved)
	if err != nil {
		return nil, err
	}
	if unresolved {
		return nil, domain.Conflict("owner decisions must be answered")
	}
	t.request.State = "done"
	t.request.Result = &domain.RequestResult{Cards: cards, Revision: in.Revision, Verification: in.Verification, Author: t.Actor, CreatedAt: t.now}
	return t.request, t.write("UPDATE work_requests SET record=? WHERE id=?", t.request, t.RequestID)
}

// A single-card result verifies precisely its current revision. For integrated
// work the coordinator attests to the integrated SHA and explicitly pins all
// contributing card versions. The receipt includes their exact revisions.
func (t *requestTx) verifiedCards(in RequestInput) ([]domain.VerifiedCard, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT id,json_extract(record,'$.version'),json_extract(record,'$.revision'),json_extract(record,'$.state') FROM request_cards WHERE request_id=? ORDER BY id", t.RequestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cards []domain.VerifiedCard
	var actual []string
	for rows.Next() {
		var c domain.VerifiedCard
		var state string
		if err := rows.Scan(&c.CardID, &c.Version, &c.Revision, &state); err != nil {
			return nil, err
		}
		if state != "done" {
			return nil, domain.Conflict("unfinished request cards")
		}
		cards = append(cards, c)
		actual = append(actual, c.CardID+"@"+strconv.FormatInt(c.Version, 10))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cards) == 0 || len(cards) == 1 && cards[0].Revision != in.Revision {
		return nil, domain.Conflict("finished candidate revision required")
	}
	if len(cards) > 1 || len(in.CardVersions) > 0 {
		expected := slices.Clone(in.CardVersions)
		slices.Sort(expected)
		if !slices.Equal(actual, expected) {
			return nil, domain.Conflict("current versions of every card required")
		}
	}
	return cards, nil
}

func (t *requestTx) addCard(in RequestInput) (any, error) {
	if !validResultText(in.Title, 1024, true) || len(in.DependsOn) > 100 {
		return nil, domain.Invalid("invalid title or dependencies")
	}
	seen := map[string]bool{}
	for _, id := range in.DependsOn {
		if !observerUUID(id) || seen[id] {
			return nil, domain.Invalid("invalid or duplicate dependency")
		}
		seen[id] = true
		if _, err := t.card(id); err != nil {
			return nil, err
		}
	}
	id := uuid.NewV4().String()
	c := domain.RequestCard{ID: id, RequestID: t.RequestID, Developer: id, Title: in.Title, State: "planned", Version: 1, DependsOn: append([]string{}, in.DependsOn...)}
	hasCreatedAt, err := hasColumn(t.ctx, t.tx, "request_cards", "created_at")
	if err != nil {
		return nil, err
	}
	if hasCreatedAt {
		return c, t.write("INSERT INTO request_cards(record,id,request_id,created_at) VALUES(?,?,?,?)", c, id, t.RequestID, t.now)
	}
	return c, t.write("INSERT INTO request_cards(record,id,request_id) VALUES(?,?,?)", c, id, t.RequestID)
}

func (t *requestTx) validateMove(c domain.RequestCard, in RequestInput) error {
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return err
	}
	if !domain.CardStage(in.State) || in.State == c.State {
		return domain.Invalid("invalid card transition")
	}
	if t.Actor == domain.Coordinator {
		if !validResultText(in.Reason, 4096, true) {
			return domain.Invalid("coordinator intervention requires a reason")
		}
	} else if !domain.CanMoveCard(c.State, in.State) {
		return domain.Conflict("card transition unavailable")
	}
	if !validResultText(in.Reason, 4096, false) {
		return domain.Invalid("invalid reason")
	}
	if in.Revision != "" && (!validRevision(in.Revision) || in.State == "development" || in.State == "planned") {
		return domain.Invalid("invalid revision for card stage")
	}
	if (in.State != "development" && in.State != "planned") && in.Revision == "" && c.Revision == "" {
		return domain.Invalid("exact candidate revision required")
	}
	if in.State != "planned" {
		for _, id := range c.DependsOn {
			dep, err := t.card(id)
			if err != nil {
				return err
			}
			if dep.State != "done" {
				return domain.Conflict("unfinished dependency")
			}
		}
	}
	return nil
}

func (t *requestTx) move(in RequestInput) (any, error) {
	c, err := t.card(t.CardID)
	if err != nil {
		return nil, err
	}
	if err = t.validateMove(c, in); err != nil {
		return nil, err
	}
	old := c.State
	c.State = in.State
	c.Version++
	if in.Revision != "" || c.State == "development" || c.State == "planned" {
		c.Revision = in.Revision
	}
	if err = t.write("UPDATE request_cards SET record=? WHERE id=?", c, c.ID); err != nil {
		return nil, err
	}
	change := domain.CardTransition{RequestID: t.RequestID, CardID: c.ID, From: old, To: c.State, Revision: c.Revision, Version: c.Version, Author: t.Actor, Reason: in.Reason, CreatedAt: t.now}
	return c, t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, c.ID)
}

func (t *requestTx) message(in RequestInput) (any, error) {
	if !validResultText(in.Text, 8192, true) || in.Recipient == t.Actor {
		return nil, domain.Invalid("message text and distinct recipient required")
	}
	if err := t.participant(in.Recipient); err != nil {
		return nil, err
	}
	m := domain.ChannelMessage{ID: uuid.NewV4().String(), RequestID: t.RequestID, Author: t.Actor, Recipient: in.Recipient, Text: in.Text, CreatedAt: t.now}
	return m, t.write("INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)", m, m.ID, t.RequestID)
}

func (t *requestTx) ask(in RequestInput) (any, error) {
	if !validResultText(in.Question, 4096, true) || !validResultText(in.Scope, 4096, true) || len(in.Options) < 2 || len(in.Options) > 32 || !slices.Contains(in.Options, in.Recommendation) {
		return nil, domain.Invalid("question, scope, distinct options and recommendation required")
	}
	seen := map[string]bool{}
	for _, option := range in.Options {
		if !validResultText(option, 1024, true) || seen[option] {
			return nil, domain.Invalid("invalid or duplicate decision option")
		}
		seen[option] = true
	}
	d := domain.RequestDecision{ID: uuid.NewV4().String(), RequestID: t.RequestID, Author: t.Actor, Recipient: domain.RequestOwner, Question: in.Question, Scope: in.Scope, Options: in.Options, Recommendation: in.Recommendation, CreatedAt: t.now}
	return d, t.write("INSERT INTO request_decisions(record,id,request_id) VALUES(?,?,?)", d, d.ID, t.RequestID)
}

func (t *requestTx) answer(in RequestInput) (any, error) {
	d, err := requestRecord[domain.RequestDecision](t.tx.QueryRowContext(t.ctx, "SELECT record FROM request_decisions WHERE request_id=? AND id=?", t.RequestID, t.DecisionID))
	if err != nil {
		return nil, err
	}
	if d.Choice != "" {
		return nil, domain.Conflict("decision already answered")
	}
	if !slices.Contains(d.Options, in.Choice) {
		return nil, domain.Invalid("choice must be a proposed option")
	}
	d.Choice = in.Choice
	d.AnsweredBy = t.Actor
	d.AnsweredAt = t.now
	return d, t.write("UPDATE request_decisions SET record=? WHERE id=?", d, d.ID)
}
