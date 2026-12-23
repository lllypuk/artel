package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func migrateWaves(ctx context.Context, tx *sql.Tx, version int) error {
	if version < 34 {
		if _, err := tx.ExecContext(ctx, wavesSchema); err != nil {
			return fmt.Errorf("upgrade waves schema: %w", err)
		}
	}
	return requireSchemaQueries(ctx, tx, []string{
		"SELECT id,title,epic_key,current_version,latest_decision_id,latest_decision_version,latest_decision_kind,created_by,created_at,updated_at,record FROM waves LIMIT 0",
		"SELECT wave_id,version,digest,ready_projects,blocked_projects,ready_items,blocked_items,created_by,created_at,record FROM wave_versions LIMIT 0",
		"SELECT id,wave_id,wave_version,version_digest,decision,actor,comment,created_at,record FROM wave_decisions LIMIT 0",
		"SELECT seq,wave_id,wave_version,decision_id,action,actor,timestamp,detail FROM wave_events LIMIT 0",
	}, "invalid waves schema")
}

// DecideWaveInput records the owner's single decision for one exact wave version.
type DecideWaveInput struct {
	ExpectedVersion int64                   `json:"expected_version"`
	ExpectedDigest  string                  `json:"expected_digest"`
	Decision        domain.WaveDecisionKind `json:"decision"`
	Comment         string                  `json:"comment,omitempty"`
}

// WaveRevisionBase captures the consistent read-only state needed to evaluate a
// new wave version and compute diffs / selective re-approval states.
type WaveRevisionBase struct {
	Wave                  domain.Wave
	PreviousVersion       domain.WaveVersion
	LatestApprovedVersion *domain.WaveVersion
	LatestApproved        *domain.WaveDecision
}

func loadWaveRowTx(ctx context.Context, tx *sql.Tx, waveID string) (domain.Wave, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM waves WHERE id=?", waveID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Wave{}, &domain.Error{Code: "not_found", Message: "wave not found"}
	}
	if err != nil {
		return domain.Wave{}, err
	}
	var w domain.Wave
	if err := json.Unmarshal(raw, &w); err != nil {
		return domain.Wave{}, err
	}
	return w, nil
}

func loadWaveVersionTx(ctx context.Context, tx *sql.Tx, waveID string, version int64) (domain.WaveVersion, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM wave_versions WHERE wave_id=? AND version=?", waveID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WaveVersion{}, &domain.Error{Code: "not_found", Message: "wave version not found"}
	}
	if err != nil {
		return domain.WaveVersion{}, err
	}
	var v domain.WaveVersion
	if err := json.Unmarshal(raw, &v); err != nil {
		return domain.WaveVersion{}, err
	}
	return v, nil
}

func loadLatestApprovedWaveDecisionTx(ctx context.Context, tx *sql.Tx, waveID string) (*domain.WaveDecision, *domain.WaveVersion, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx,
		"SELECT record FROM wave_decisions WHERE wave_id=? AND decision='approved' ORDER BY wave_version DESC LIMIT 1",
		waveID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var dec domain.WaveDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return nil, nil, err
	}
	ver, err := loadWaveVersionTx(ctx, tx, waveID, dec.WaveVersion)
	if err != nil {
		return nil, nil, err
	}
	return &dec, &ver, nil
}

func persistWaveRowTx(ctx context.Context, tx *sql.Tx, w domain.Wave, insert bool) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	if insert {
		_, err = tx.ExecContext(ctx, `INSERT INTO waves(
 id,title,epic_key,current_version,latest_decision_id,latest_decision_version,latest_decision_kind,created_by,created_at,updated_at,record
) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			w.ID, w.Title, w.EpicKey, w.CurrentVersion, w.LatestDecisionID, w.LatestDecisionVersion, string(w.LatestDecisionKind), w.CreatedBy, w.CreatedAt, w.UpdatedAt, string(raw))
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE waves SET
 title=?,epic_key=?,current_version=?,latest_decision_id=?,latest_decision_version=?,latest_decision_kind=?,updated_at=?,record=?
 WHERE id=?`,
		w.Title, w.EpicKey, w.CurrentVersion, w.LatestDecisionID, w.LatestDecisionVersion, string(w.LatestDecisionKind), w.UpdatedAt, string(raw), w.ID)
	return err
}

func insertWaveVersionTx(ctx context.Context, tx *sql.Tx, v domain.WaveVersion) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO wave_versions(
 wave_id,version,digest,ready_projects,blocked_projects,ready_items,blocked_items,created_by,created_at,record
) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		v.WaveID, v.Version, v.Digest, v.ReadyProjects, v.BlockedProjects, v.ReadyItems, v.BlockedItems, v.CreatedBy, v.CreatedAt, string(raw))
	return err
}

func insertWaveEventTx(ctx context.Context, tx *sql.Tx, waveID string, version int64, decisionID, action, actor, now string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO wave_events(
 wave_id,wave_version,decision_id,action,actor,timestamp,detail
) VALUES(?,?,?,?,?,?,?)`,
		waveID, version, decisionID, action, actor, now, string(raw))
	return err
}

// CreateWave atomically persists a new wave, its immutable version 1, an audit
// event, and its mutation receipt inside a single immediate SQLite transaction.
func (s *Store) CreateWave(ctx context.Context, actor string, m Mutation, version domain.WaveVersion) (Result, error) {
	if err := domain.ValidateWaveActor(actor); err != nil {
		return Result{}, err
	}
	if err := domain.ValidateWaveVersionStructural(version); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, err
	} else if found {
		return existing, tx.Commit()
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	waveID := uuid.NewV4().String()
	version.WaveID = waveID
	version.Version = 1
	version.CreatedBy = actor
	version.CreatedAt = now

	wave := domain.Wave{
		ID:             waveID,
		Title:          version.Title,
		EpicKey:        version.EpicKey,
		CurrentVersion: 1,
		CreatedBy:      actor,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := persistWaveRowTx(ctx, tx, wave, true); err != nil {
		return Result{}, err
	}
	if err := insertWaveVersionTx(ctx, tx, version); err != nil {
		return Result{}, err
	}
	if err := insertWaveEventTx(ctx, tx, waveID, 1, "", domain.WaveEventCreated, actor, now, map[string]any{
		"digest":              version.Digest,
		"ready_projects":      version.ReadyProjects,
		"blocked_projects":    version.BlockedProjects,
		"pending_attachments": version.PendingAttachments,
		"ready_items":         version.ReadyItems,
		"blocked_items":       version.BlockedItems,
	}); err != nil {
		return Result{}, err
	}

	body, err := json.Marshal(domain.WaveCreateReceipt{Wave: wave, Version: version})
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusCreated, Body: body}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

// LoadWaveRevisionBase loads the current wave, its latest version, and its
// latest approved decision/version in one consistent read-only transaction.
func (s *Store) LoadWaveRevisionBase(ctx context.Context, waveID string) (WaveRevisionBase, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return WaveRevisionBase{}, err
	}
	defer func() { _ = tx.Rollback() }()
	wave, err := loadWaveRowTx(ctx, tx, waveID)
	if err != nil {
		return WaveRevisionBase{}, err
	}
	prev, err := loadWaveVersionTx(ctx, tx, waveID, wave.CurrentVersion)
	if err != nil {
		return WaveRevisionBase{}, err
	}
	dec, decVer, err := loadLatestApprovedWaveDecisionTx(ctx, tx, waveID)
	if err != nil {
		return WaveRevisionBase{}, err
	}
	return WaveRevisionBase{
		Wave:                  wave,
		PreviousVersion:       prev,
		LatestApprovedVersion: decVer,
		LatestApproved:        dec,
	}, tx.Commit()
}

// AppendWaveVersion atomically appends immutable version expectedVersion+1 to
// waveID with optimistic concurrency on both expectedVersion and
// expectedApprovedVersion, emitting an audit event and mutation receipt.
func (s *Store) AppendWaveVersion(
	ctx context.Context,
	actor, waveID string,
	m Mutation,
	expectedVersion, expectedApprovedVersion int64,
	version domain.WaveVersion,
) (Result, error) {
	if err := domain.ValidateWaveActor(actor); err != nil {
		return Result{}, err
	}
	if err := domain.ValidateWaveVersionStructural(version); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, err
	} else if found {
		return existing, tx.Commit()
	}

	wave, err := loadWaveRowTx(ctx, tx, waveID)
	if err != nil {
		return Result{}, err
	}
	if err := domain.CheckWaveVersion(expectedVersion, wave.CurrentVersion); err != nil {
		return Result{}, err
	}
	latestApproved, _, err := loadLatestApprovedWaveDecisionTx(ctx, tx, waveID)
	if err != nil {
		return Result{}, err
	}
	var actualApprovedVersion int64
	if latestApproved != nil {
		actualApprovedVersion = latestApproved.WaveVersion
	}
	if actualApprovedVersion != expectedApprovedVersion {
		return Result{}, &domain.Error{
			Code:              "conflict",
			Message:           "wave approval state changed concurrently; refresh and retry",
			CurrentVersion:    wave.CurrentVersion,
			HasCurrentVersion: true,
		}
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	nextVersion := wave.CurrentVersion + 1
	version.WaveID = waveID
	version.Version = nextVersion
	version.CreatedBy = actor
	version.CreatedAt = now

	wave.Title = version.Title
	wave.EpicKey = version.EpicKey
	wave.CurrentVersion = nextVersion
	wave.UpdatedAt = now
	if err := persistWaveRowTx(ctx, tx, wave, false); err != nil {
		return Result{}, err
	}
	if err := insertWaveVersionTx(ctx, tx, version); err != nil {
		return Result{}, err
	}
	if err := insertWaveEventTx(ctx, tx, waveID, nextVersion, "", domain.WaveEventVersionCreated, actor, now, map[string]any{
		"digest":              version.Digest,
		"ready_projects":      version.ReadyProjects,
		"blocked_projects":    version.BlockedProjects,
		"pending_attachments": version.PendingAttachments,
		"ready_items":         version.ReadyItems,
		"blocked_items":       version.BlockedItems,
		"changed_items":       version.ChangedItems,
		"unchanged_items":     version.UnchangedItems,
		"new_items":           version.NewItems,
	}); err != nil {
		return Result{}, err
	}

	body, err := json.Marshal(version)
	if err != nil {
		return Result{}, err
	}
	res := Result{Status: http.StatusCreated, Body: body}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func buildWaveDecisionAuthorizations(version domain.WaveVersion, priorApproved *domain.WaveDecision) ([]domain.WaveAuthorizedAttachment, []domain.WaveAuthorizedItem) {
	priorAttachByKey := make(map[string]domain.WaveAuthorizedAttachment)
	priorItemByKey := make(map[string]domain.WaveAuthorizedItem)
	var priorVersion int64
	if priorApproved != nil {
		priorVersion = priorApproved.WaveVersion
		for _, a := range priorApproved.AuthorizedAttachments {
			priorAttachByKey[a.ProjectKey] = a
		}
		for _, item := range priorApproved.AuthorizedItems {
			priorItemByKey[item.ItemKey] = item
		}
	}
	projectHasReadyItem := make(map[string]bool, len(version.Projects))
	for _, item := range version.Items {
		if item.Status == domain.WavePreviewReady {
			projectHasReadyItem[item.ProjectKey] = true
		}
	}
	attachments := make([]domain.WaveAuthorizedAttachment, 0, len(version.Projects))
	for _, p := range version.Projects {
		attachments = append(attachments, buildWaveAuthorizedAttachment(p, projectHasReadyItem[p.Key], priorAttachByKey, priorVersion))
	}
	items := make([]domain.WaveAuthorizedItem, 0, len(version.Items))
	for _, item := range version.Items {
		items = append(items, buildWaveAuthorizedItem(item, priorItemByKey, priorVersion))
	}
	return attachments, items
}

func buildWaveAuthorizedAttachment(
	p domain.WaveProjectSpec,
	hasReadyItem bool,
	priorAttachByKey map[string]domain.WaveAuthorizedAttachment,
	priorVersion int64,
) domain.WaveAuthorizedAttachment {
	auth := domain.WaveAuthorizedAttachment{
		ProjectKey:            p.Key,
		Kind:                  p.Kind,
		ProjectID:             p.ProjectID,
		Name:                  p.Name,
		Description:           p.Description,
		CanonicalRoot:         p.RootPath,
		RepoCommonDir:         p.RepoCommonDir,
		ObjectFormat:          p.ObjectFormat,
		ObservedHead:          p.ObservedHead,
		ReviewMode:            p.ReviewMode,
		MaxConcurrentRequests: p.MaxConcurrentRequests,
		Profiles:              p.Profiles,
		ConfigFingerprint:     p.ConfigFingerprint,
		ConditionDigest:       p.ConditionDigest,
	}
	switch {
	case p.Status != domain.WavePreviewReady:
		auth.Action = domain.WaveAttachBlockedSkipped
	case p.Kind == domain.WaveProjectExisting:
		auth.Action = domain.WaveAttachExistingProject
	case !hasReadyItem:
		auth.Action = domain.WaveAttachBlockedSkipped
	default:
		auth.Action, auth.CarryOverFromVersion = resolveWaveAttachmentAction(p, priorAttachByKey, priorVersion)
	}
	return auth
}

func resolveWaveAttachmentAction(
	p domain.WaveProjectSpec,
	priorAttachByKey map[string]domain.WaveAuthorizedAttachment,
	priorVersion int64,
) (domain.WaveAttachmentAction, int64) {
	if prev, ok := priorAttachByKey[p.Key]; ok &&
		prev.ConditionDigest == p.ConditionDigest &&
		(prev.Action == domain.WaveAttachCreateNew || prev.Action == domain.WaveAttachBindExisting || prev.Action == domain.WaveAttachKeepExisting) {
		if prev.CarryOverFromVersion > 0 {
			return domain.WaveAttachKeepExisting, prev.CarryOverFromVersion
		}
		return domain.WaveAttachKeepExisting, priorVersion
	}
	if p.Kind == domain.WaveProjectAttachNew {
		return domain.WaveAttachCreateNew, 0
	}
	return domain.WaveAttachBindExisting, 0
}

func buildWaveAuthorizedItem(
	item domain.WaveWorkItem,
	priorItemByKey map[string]domain.WaveAuthorizedItem,
	priorVersion int64,
) domain.WaveAuthorizedItem {
	auth := domain.WaveAuthorizedItem{
		ItemKey:         item.Key,
		ProjectKey:      item.ProjectKey,
		ConditionDigest: item.ConditionDigest,
	}
	if item.Status != domain.WavePreviewReady {
		auth.Scope = domain.WaveAuthBlockedSkipped
		return auth
	}
	if prev, ok := priorItemByKey[item.Key]; ok &&
		prev.ConditionDigest == item.ConditionDigest &&
		(prev.Scope == domain.WaveAuthAdmit || prev.Scope == domain.WaveAuthKeepExisting) {
		auth.Scope = domain.WaveAuthKeepExisting
		if prev.CarryOverFromVersion > 0 {
			auth.CarryOverFromVersion = prev.CarryOverFromVersion
		} else {
			auth.CarryOverFromVersion = priorVersion
		}
		return auth
	}
	auth.Scope = domain.WaveAuthAdmit
	return auth
}

func validateDecideWaveInput(actor string, in DecideWaveInput) error {
	if err := domain.ValidateWaveActor(actor); err != nil {
		return err
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	if in.ExpectedDigest == "" {
		return domain.Invalid("expected_digest is required")
	}
	if !domain.ValidWaveDigest(in.ExpectedDigest) {
		return domain.Invalid("expected_digest must be a 64-character lowercase hex digest")
	}
	if !domain.ValidWaveDecision(in.Decision) {
		return domain.Invalid("decision must be approved, rejected, or cancelled")
	}
	if !utf8.ValidString(in.Comment) || len(in.Comment) > domain.WaveMaxCommentBytes || strings.ContainsRune(in.Comment, 0) {
		return domain.Invalid("comment must be valid UTF-8 within 4096 bytes")
	}
	return nil
}

func countAuthorizedWaveItems(items []domain.WaveAuthorizedItem) int {
	count := 0
	for _, item := range items {
		if item.Scope == domain.WaveAuthAdmit || item.Scope == domain.WaveAuthKeepExisting {
			count++
		}
	}
	return count
}

func persistWaveDecisionTx(ctx context.Context, tx *sql.Tx, wave domain.Wave, dec domain.WaveDecision) ([]byte, error) {
	rawDec, err := json.Marshal(dec)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO wave_decisions(
 id,wave_id,wave_version,version_digest,decision,actor,comment,created_at,record
) VALUES(?,?,?,?,?,?,?,?,?)`,
		dec.ID, dec.WaveID, dec.WaveVersion, dec.VersionDigest, string(dec.Decision), dec.Actor, dec.Comment, dec.CreatedAt, string(rawDec)); err != nil {
		return nil, err
	}
	wave.LatestDecisionID = dec.ID
	wave.LatestDecisionVersion = dec.WaveVersion
	wave.LatestDecisionKind = dec.Decision
	wave.UpdatedAt = dec.CreatedAt
	if err := persistWaveRowTx(ctx, tx, wave, false); err != nil {
		return nil, err
	}
	if err := insertWaveEventTx(ctx, tx, dec.WaveID, dec.WaveVersion, dec.ID, domain.WaveEventDecided, dec.Actor, dec.CreatedAt, map[string]any{
		"decision":       dec.Decision,
		"version_digest": dec.VersionDigest,
		"authorized":     countAuthorizedWaveItems(dec.AuthorizedItems),
	}); err != nil {
		return nil, err
	}
	return rawDec, nil
}

// DecideWave atomically binds the owner's single decision to the exact shown
// wave version, its canonical digest, authorized project attachments, and
// authorized work items, along with an audit event and idempotency receipt.
func (s *Store) DecideWave(ctx context.Context, actor, waveID string, m Mutation, in DecideWaveInput) (Result, error) {
	if err := validateDecideWaveInput(actor, in); err != nil {
		return Result{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if existing, found, err := lookupMutationReceiptTx(ctx, tx, m); err != nil {
		return Result{}, err
	} else if found {
		return existing, tx.Commit()
	}

	wave, version, err := loadDecidableWaveVersionTx(ctx, tx, waveID, in)
	if err != nil {
		return Result{}, err
	}

	attachments := []domain.WaveAuthorizedAttachment{}
	items := []domain.WaveAuthorizedItem{}
	if in.Decision == domain.WaveDecisionApproved {
		if version.ReadyItems == 0 {
			return Result{}, domain.Conflict("wave version has no ready work items to approve")
		}
		priorApproved, _, err := loadLatestApprovedWaveDecisionTx(ctx, tx, waveID)
		if err != nil {
			return Result{}, err
		}
		attachments, items = buildWaveDecisionAuthorizations(version, priorApproved)
	}

	dec := domain.WaveDecision{
		ID:                    uuid.NewV4().String(),
		WaveID:                waveID,
		WaveVersion:           in.ExpectedVersion,
		VersionDigest:         version.Digest,
		Decision:              in.Decision,
		Actor:                 actor,
		Comment:               in.Comment,
		AuthorizedAttachments: attachments,
		AuthorizedItems:       items,
		CreatedAt:             time.Now().UTC().Format(time.RFC3339Nano),
	}
	rawDec, err := persistWaveDecisionTx(ctx, tx, wave, dec)
	if err != nil {
		return Result{}, err
	}

	res := Result{Status: http.StatusCreated, Body: rawDec}
	if _, err := tx.ExecContext(ctx, "INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,?,?,?,?,?)",
		m.Key, m.Method, m.Path, m.Hash, res.Status, res.Body); err != nil {
		return Result{}, err
	}
	return res, tx.Commit()
}

func loadDecidableWaveVersionTx(ctx context.Context, tx *sql.Tx, waveID string, in DecideWaveInput) (domain.Wave, domain.WaveVersion, error) {
	wave, err := loadWaveRowTx(ctx, tx, waveID)
	if err != nil {
		return domain.Wave{}, domain.WaveVersion{}, err
	}
	if err := domain.CheckWaveVersion(in.ExpectedVersion, wave.CurrentVersion); err != nil {
		return domain.Wave{}, domain.WaveVersion{}, err
	}
	version, err := loadWaveVersionTx(ctx, tx, waveID, in.ExpectedVersion)
	if err != nil {
		return domain.Wave{}, domain.WaveVersion{}, err
	}
	if in.ExpectedDigest != version.Digest {
		return domain.Wave{}, domain.WaveVersion{}, &domain.Error{
			Code:              "conflict",
			Message:           "wave version digest does not match expected_digest",
			CurrentVersion:    wave.CurrentVersion,
			HasCurrentVersion: true,
		}
	}
	var existingDecisions int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM wave_decisions WHERE wave_id=? AND wave_version=?", waveID, in.ExpectedVersion).Scan(&existingDecisions); err != nil {
		return domain.Wave{}, domain.WaveVersion{}, err
	}
	if existingDecisions > 0 {
		return domain.Wave{}, domain.WaveVersion{}, &domain.Error{
			Code:              "conflict",
			Message:           "wave version already decided",
			CurrentVersion:    wave.CurrentVersion,
			HasCurrentVersion: true,
		}
	}
	return wave, version, nil
}

// ListWaves returns all recorded waves ordered by most recently updated first.
func (s *Store) ListWaves(ctx context.Context) ([]domain.Wave, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, "SELECT record FROM waves ORDER BY updated_at DESC, id ASC")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.Wave{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var w domain.Wave
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// GetWaveView returns the wave summary together with all immutable versions,
// decisions, and audit events in one consistent read-only transaction.
func (s *Store) GetWaveView(ctx context.Context, waveID string) (domain.WaveView, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.WaveView{}, err
	}
	defer func() { _ = tx.Rollback() }()

	wave, err := loadWaveRowTx(ctx, tx, waveID)
	if err != nil {
		return domain.WaveView{}, err
	}

	versions := []domain.WaveVersion{}
	vRows, err := tx.QueryContext(ctx, "SELECT record FROM wave_versions WHERE wave_id=? ORDER BY version ASC", waveID)
	if err != nil {
		return domain.WaveView{}, err
	}
	for vRows.Next() {
		var raw []byte
		if err := vRows.Scan(&raw); err != nil {
			_ = vRows.Close()
			return domain.WaveView{}, err
		}
		var v domain.WaveVersion
		if err := json.Unmarshal(raw, &v); err != nil {
			_ = vRows.Close()
			return domain.WaveView{}, err
		}
		versions = append(versions, v)
	}
	if err := vRows.Err(); err != nil {
		_ = vRows.Close()
		return domain.WaveView{}, err
	}
	_ = vRows.Close()

	decisions := []domain.WaveDecision{}
	dRows, err := tx.QueryContext(ctx, "SELECT record FROM wave_decisions WHERE wave_id=? ORDER BY wave_version ASC", waveID)
	if err != nil {
		return domain.WaveView{}, err
	}
	for dRows.Next() {
		var raw []byte
		if err := dRows.Scan(&raw); err != nil {
			_ = dRows.Close()
			return domain.WaveView{}, err
		}
		var d domain.WaveDecision
		if err := json.Unmarshal(raw, &d); err != nil {
			_ = dRows.Close()
			return domain.WaveView{}, err
		}
		decisions = append(decisions, d)
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return domain.WaveView{}, err
	}
	_ = dRows.Close()

	events := []domain.WaveEvent{}
	eRows, err := tx.QueryContext(ctx, "SELECT seq,wave_id,wave_version,decision_id,action,actor,timestamp,detail FROM wave_events WHERE wave_id=? ORDER BY seq ASC", waveID)
	if err != nil {
		return domain.WaveView{}, err
	}
	for eRows.Next() {
		var e domain.WaveEvent
		var detailRaw []byte
		if err := eRows.Scan(&e.Seq, &e.WaveID, &e.WaveVersion, &e.DecisionID, &e.Action, &e.Actor, &e.Timestamp, &detailRaw); err != nil {
			_ = eRows.Close()
			return domain.WaveView{}, err
		}
		if err := json.Unmarshal(detailRaw, &e.Detail); err != nil {
			_ = eRows.Close()
			return domain.WaveView{}, err
		}
		events = append(events, e)
	}
	if err := eRows.Err(); err != nil {
		_ = eRows.Close()
		return domain.WaveView{}, err
	}
	_ = eRows.Close()

	return domain.WaveView{
		Wave:      wave,
		Versions:  versions,
		Decisions: decisions,
		Events:    events,
	}, tx.Commit()
}
