package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// RecordExternalCompletionInput holds the caller-declared fields for recording
// that a request was finished outside Artel. When AssistanceSource is nil, it
// defaults to domain.ExternalAssistanceUnknown.
type RecordExternalCompletionInput struct {
	Revision         string  `json:"revision"`
	AssistanceSource *string `json:"assistance_source,omitempty"`
}

func migrateRequestExternalCompletions(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 23 {
		if _, err := tx.ExecContext(ctx, requestExternalCompletionsSchema); err != nil {
			return fmt.Errorf("upgrade request external completions schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT request_id,claimed_revision,claimed_assistance_source,recorded_at,recorded_by_credential FROM request_external_completions LIMIT 0",
	}, "invalid request external completions schema")
}

func normalizeRecordExternalCompletionInput(requestID, key string, in RecordExternalCompletionInput) (string, domain.ExternalAssistanceSource, error) {
	if !observerUUID(requestID) {
		return "", "", domain.Invalid("canonical request UUID required")
	}
	if !observerUUID(key) {
		return "", "", domain.Invalid("canonical Idempotency-Key required")
	}
	if !domain.ValidGitRevision(in.Revision) {
		return "", "", domain.Invalid("canonical full Git revision required")
	}
	source := domain.ExternalAssistanceUnknown
	if in.AssistanceSource != nil {
		source = domain.ExternalAssistanceSource(*in.AssistanceSource)
		if !domain.ValidExternalAssistanceSource(source) {
			return "", "", domain.Invalid("assistance_source must be human, initiator_agent, or unknown")
		}
	}
	return in.Revision, source, nil
}

// RecordExternalCompletion records at most one owner-submitted attestation that
// a work request was finished outside Artel. It never alters request lifecycle
// state, blocks, agent scheduling, standard results, or published autonomy metrics,
// and never invokes Git. An identical repeat (with the same or a new idempotency
// key) preserves the original server-observed recorded_at; conflicting values
// fail with 409 Conflict without overwriting.
func (s *Store) RecordExternalCompletion(ctx context.Context, requestID, key string, in RecordExternalCompletionInput) (Result, error) {
	revision, source, err := normalizeRecordExternalCompletionInput(requestID, key, in)
	if err != nil {
		return Result{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	m := Mutation{
		Key:    key,
		Method: http.MethodPut,
		Path:   "/acp/v1/requests/" + requestID + "/external-completion",
		Hash: observerHash(struct {
			Revision         string                          `json:"revision"`
			AssistanceSource domain.ExternalAssistanceSource `json:"assistance_source"`
		}{
			Revision:         revision,
			AssistanceSource: source,
		}),
	}
	if replay, found, err := resultReplay(ctx, tx, m, false); err != nil || found {
		if err != nil {
			return Result{}, err
		}
		return replay, tx.Commit()
	}

	var protocolVersion string
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(json_extract(record,'$.protocol_version'),'') FROM work_requests WHERE id=?", requestID).Scan(&protocolVersion); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Result{}, &domain.Error{Code: "not_found", Message: "request resource not found"}
		}
		return Result{}, err
	}
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return Result{}, domain.Conflict("unsupported request protocol version")
	}

	existing, found, err := loadExternalCompletionRowTx(ctx, tx, requestID)
	if err != nil {
		return Result{}, err
	}
	if found {
		if existing.Claimed.Revision != revision || existing.Claimed.AssistanceSource != source {
			return Result{}, domain.Conflict("external completion already recorded for request with different values")
		}
		return commitExternalCompletionReceiptTx(ctx, tx, m, http.StatusOK, existing)
	}

	record := domain.ExternalCompletion{
		RequestID: requestID,
		Claimed: domain.ExternalCompletionClaimed{
			Revision:         revision,
			AssistanceSource: source,
		},
		Observed: domain.ExternalCompletionObserved{
			RecordedAt:           s.acpClock().UTC().Format(time.RFC3339Nano),
			RecordedByCredential: domain.RequestOwner,
		},
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO request_external_completions(
		request_id, claimed_revision, claimed_assistance_source, recorded_at, recorded_by_credential
	) VALUES(?,?,?,?,?)`,
		record.RequestID,
		record.Claimed.Revision,
		string(record.Claimed.AssistanceSource),
		record.Observed.RecordedAt,
		record.Observed.RecordedByCredential,
	); err != nil {
		return Result{}, err
	}
	return commitExternalCompletionReceiptTx(ctx, tx, m, http.StatusCreated, record)
}

func commitExternalCompletionReceiptTx(ctx context.Context, tx *sql.Tx, m Mutation, status int, record domain.ExternalCompletion) (Result, error) {
	body, err := json.Marshal(record)
	if err != nil {
		return Result{}, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, status, body,
	); err != nil {
		return Result{}, err
	}
	return Result{Status: status, Body: body}, tx.Commit()
}

func loadExternalCompletionRowTx(ctx context.Context, tx *sql.Tx, requestID string) (domain.ExternalCompletion, bool, error) {
	var rec domain.ExternalCompletion
	var source string
	err := tx.QueryRowContext(ctx, `SELECT request_id, claimed_revision, claimed_assistance_source, recorded_at, recorded_by_credential
		FROM request_external_completions WHERE request_id=?`, requestID).Scan(
		&rec.RequestID,
		&rec.Claimed.Revision,
		&source,
		&rec.Observed.RecordedAt,
		&rec.Observed.RecordedByCredential,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ExternalCompletion{}, false, nil
	}
	if err != nil {
		return domain.ExternalCompletion{}, false, err
	}
	rec.Claimed.AssistanceSource = domain.ExternalAssistanceSource(source)
	return rec, true, nil
}

func loadRequestExternalCompletionTx(ctx context.Context, tx *sql.Tx, requestID string, w resolvedWindow) (*domain.ExternalCompletion, error) {
	rec, found, err := loadExternalCompletionRowTx(ctx, tx, requestID)
	if err != nil || !found {
		return nil, err
	}
	recordedAt, err := parseRequiredRFC3339(rec.Observed.RecordedAt)
	if err != nil {
		return nil, err
	}
	if !w.beforeEnd(recordedAt) {
		return nil, nil
	}
	return &rec, nil
}
