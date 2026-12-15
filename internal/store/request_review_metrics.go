package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateRequestReviewMetrics(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 21 {
		if _, err := tx.ExecContext(ctx, requestReviewMetricsSchema); err != nil {
			return fmt.Errorf("upgrade request review metrics schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT review_id,request_id,round,cycle,revmux_task,revmux_run,base_revision,head_revision,telemetry_status,telemetry_source,revmux_started_at,revmux_finished_at,duration_ms,tokens,recorded_at FROM request_review_metrics LIMIT 0",
	}, "invalid request review metrics schema")
}

func unavailableReviewTelemetry(recordedAt string) domain.RequestReviewTelemetry {
	ts := recordedAt
	return domain.RequestReviewTelemetry{
		Status:     domain.RequestReviewTelemetryUnavailable,
		Source:     domain.RequestReviewTelemetrySourceNone,
		RecordedAt: &ts,
	}
}

func parseOptionalStoreRFC3339(raw *string) (*string, time.Time, bool) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, time.Time{}, true
	}
	parsed, err := time.Parse(time.RFC3339Nano, *raw)
	if err != nil {
		return nil, time.Time{}, false
	}
	norm := parsed.UTC().Format(time.RFC3339Nano)
	return &norm, parsed.UTC(), true
}

func validStoreTelemetrySource(src domain.RequestReviewTelemetrySource) bool {
	return src == domain.RequestReviewTelemetrySourceReport ||
		src == domain.RequestReviewTelemetrySourceManifest ||
		src == domain.RequestReviewTelemetrySourceReportAndManifest
}

func cloneNonNegInt64Ptr(in *int64) (*int64, bool) {
	if in == nil {
		return nil, true
	}
	if *in < 0 {
		return nil, false
	}
	v := *in
	return &v, true
}

func isCleanCompletedReview(rv domain.RequestReview) bool {
	if rv.State != domain.RequestReviewPassed && rv.State != domain.RequestReviewFailed {
		return false
	}
	return rv.Sources == nil || len(rv.Sources.Degraded) == 0
}

func normalizeReviewTelemetryForStore(rv domain.RequestReview, in *domain.RequestReviewTelemetry, recordedAt string) domain.RequestReviewTelemetry {
	if in == nil || !validStoreTelemetrySource(in.Source) {
		return unavailableReviewTelemetry(recordedAt)
	}
	dur, okDur := cloneNonNegInt64Ptr(in.DurationMS)
	tok, okTok := cloneNonNegInt64Ptr(in.Tokens)
	if !okDur || !okTok || (dur == nil && tok == nil) {
		return unavailableReviewTelemetry(recordedAt)
	}
	startStr, startTS, okStart := parseOptionalStoreRFC3339(in.RevmuxStartedAt)
	finStr, finTS, okFin := parseOptionalStoreRFC3339(in.RevmuxFinishedAt)
	if !okStart || !okFin || (startStr != nil && finStr != nil && finTS.Before(startTS)) {
		return unavailableReviewTelemetry(recordedAt)
	}
	status := domain.RequestReviewTelemetryPartial
	if isCleanCompletedReview(rv) && dur != nil && tok != nil {
		status = domain.RequestReviewTelemetryComplete
	}
	rec := recordedAt
	return domain.RequestReviewTelemetry{
		Status:           status,
		Source:           in.Source,
		DurationMS:       dur,
		Tokens:           tok,
		RevmuxStartedAt:  startStr,
		RevmuxFinishedAt: finStr,
		RecordedAt:       &rec,
	}
}

func insertRequestReviewMetricsTx(ctx context.Context, tx *sql.Tx, rv domain.RequestReview, in *domain.RequestReviewTelemetry, now string) error {
	tel := normalizeReviewTelemetryForStore(rv, in, now)
	_, err := tx.ExecContext(ctx, `INSERT INTO request_review_metrics(
 review_id,request_id,round,cycle,revmux_task,revmux_run,base_revision,head_revision,
 telemetry_status,telemetry_source,revmux_started_at,revmux_finished_at,duration_ms,tokens,recorded_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rv.ID, rv.RequestID, rv.Round, rv.Cycle, rv.RevmuxTask, rv.RevmuxRun, rv.BaseRevision, rv.HeadRevision,
		string(tel.Status), string(tel.Source),
		nullableStrPtr(tel.RevmuxStartedAt), nullableStrPtr(tel.RevmuxFinishedAt),
		nullableInt64Ptr(tel.DurationMS), nullableInt64Ptr(tel.Tokens),
		*tel.RecordedAt,
	)
	return err
}

const selectRequestReviewMetricsBase = `SELECT
 rv.id, rv.request_id, rv.round, rv.cycle, rv.revmux_task, rv.revmux_run, rv.base_revision, rv.head_revision,
 m.review_id, m.request_id, m.round, m.cycle, m.revmux_task, m.revmux_run, m.base_revision, m.head_revision,
 m.telemetry_status, m.telemetry_source, m.revmux_started_at, m.revmux_finished_at, m.duration_ms, m.tokens, m.recorded_at
FROM request_reviews rv
LEFT JOIN request_review_metrics m ON m.review_id = rv.id`

type storedReviewMetricsCols struct {
	reviewID, requestID, task, run, base, head sql.NullString
	round, cycle                               sql.NullInt64
	status, source                             sql.NullString
	startedAt, finishedAt, recordedAt          sql.NullString
	durationMS, tokens                         sql.NullInt64
}

func (c storedReviewMetricsCols) matchesIdentity(rec domain.RequestReviewMetricsRecord) bool {
	return c.reviewID.Valid && c.reviewID.String == rec.ReviewID &&
		c.requestID.Valid && c.requestID.String == rec.RequestID &&
		c.round.Valid && int(c.round.Int64) == rec.Round &&
		c.cycle.Valid && int(c.cycle.Int64) == rec.Cycle &&
		c.task.Valid && c.task.String == rec.RevmuxTask &&
		c.run.Valid && c.run.String == rec.RevmuxRun &&
		c.base.Valid && c.base.String == rec.BaseRevision &&
		c.head.Valid && c.head.String == rec.HeadRevision
}

func nullInt64ToPtr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullStringToPtr(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	s := v.String
	return &s
}

func (c storedReviewMetricsCols) decodeTelemetry() (domain.RequestReviewTelemetry, error) {
	status := domain.RequestReviewTelemetryStatus(c.status.String)
	source := domain.RequestReviewTelemetrySource(c.source.String)
	if !c.status.Valid || !domain.ValidRequestReviewTelemetryStatus(status) ||
		!c.source.Valid || !domain.ValidRequestReviewTelemetrySource(source) {
		return domain.RequestReviewTelemetry{}, errors.New("invalid stored review telemetry status or source")
	}
	return domain.RequestReviewTelemetry{
		Status:           status,
		Source:           source,
		DurationMS:       nullInt64ToPtr(c.durationMS),
		Tokens:           nullInt64ToPtr(c.tokens),
		RevmuxStartedAt:  nullStringToPtr(c.startedAt),
		RevmuxFinishedAt: nullStringToPtr(c.finishedAt),
		RecordedAt:       nullStringToPtr(c.recordedAt),
	}, nil
}

func scanRequestReviewMetricsRow(scan func(dest ...any) error) (domain.RequestReviewMetricsRecord, error) {
	var rec domain.RequestReviewMetricsRecord
	var m storedReviewMetricsCols
	if err := scan(
		&rec.ReviewID, &rec.RequestID, &rec.Round, &rec.Cycle, &rec.RevmuxTask, &rec.RevmuxRun, &rec.BaseRevision, &rec.HeadRevision,
		&m.reviewID, &m.requestID, &m.round, &m.cycle, &m.task, &m.run, &m.base, &m.head,
		&m.status, &m.source, &m.startedAt, &m.finishedAt, &m.durationMS, &m.tokens, &m.recordedAt,
	); err != nil {
		return domain.RequestReviewMetricsRecord{}, err
	}
	if !m.reviewID.Valid {
		rec.Telemetry = domain.RequestReviewTelemetry{
			Status: domain.RequestReviewTelemetryUnknown,
			Source: domain.RequestReviewTelemetrySourceNone,
		}
		return rec, nil
	}
	if !m.matchesIdentity(rec) {
		return domain.RequestReviewMetricsRecord{}, errors.New("stored review telemetry identity mismatch")
	}
	tel, err := m.decodeTelemetry()
	if err != nil {
		return domain.RequestReviewMetricsRecord{}, err
	}
	rec.Telemetry = tel
	return rec, nil
}

func loadRequestReviewMetricsTx(ctx context.Context, tx *sql.Tx, requestID string) ([]domain.RequestReviewMetricsRecord, error) {
	rows, err := tx.QueryContext(ctx, selectRequestReviewMetricsBase+` WHERE rv.request_id=? ORDER BY rv.round ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.RequestReviewMetricsRecord{}
	for rows.Next() {
		rec, err := scanRequestReviewMetricsRow(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ListRequestReviewMetrics returns every review round for requestID paired
// with its bound revmux telemetry (or Status="unknown" for legacy, unfinished,
// or restart-interrupted rounds without a metrics row), ordered by round.
func (s *Store) ListRequestReviewMetrics(ctx context.Context, requestID string) ([]domain.RequestReviewMetricsRecord, error) {
	if !observerUUID(requestID) {
		return nil, domain.Invalid("canonical request UUID required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM work_requests WHERE id=?)", requestID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, &domain.Error{Code: "not_found", Message: "request not found"}
	}
	return loadRequestReviewMetricsTx(ctx, tx, requestID)
}

// RequestReviewMetrics returns one review round's bound revmux telemetry for
// requestID and reviewID (or Status="unknown" when no metrics row exists).
func (s *Store) RequestReviewMetrics(ctx context.Context, requestID, reviewID string) (domain.RequestReviewMetricsRecord, error) {
	if !observerUUID(requestID) || !observerUUID(reviewID) {
		return domain.RequestReviewMetricsRecord{}, domain.Invalid("canonical request and review UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.RequestReviewMetricsRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	rec, err := scanRequestReviewMetricsRow(tx.QueryRowContext(ctx,
		selectRequestReviewMetricsBase+` WHERE rv.request_id=? AND rv.id=?`, requestID, reviewID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.RequestReviewMetricsRecord{}, &domain.Error{Code: "not_found", Message: "request review not found"}
	}
	return rec, err
}
