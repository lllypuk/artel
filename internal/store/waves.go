package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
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

// WaveRepoWorkEntry records one active or open autonomous work item's project,
// workspace path, and optional durably pinned Git common directory so wave
// shared-repository limit previews align with the scheduler without starting
// or mutating any work.
type WaveRepoWorkEntry struct {
	ProjectID     string
	Workspace     string
	PinnedRepoDir string
	Active        bool
}

// WaveProjectCommitSnapshot captures the database state of one ready project
// observed during pre-approval verification so DecideWaveWithGuard can detect
// concurrent DB mutations atomically inside the immediate SQLite transaction.
type WaveProjectCommitSnapshot struct {
	ProjectKey          string
	Kind                domain.WaveProjectKind
	ProjectID           string
	Name                string
	Description         string
	RootPath            string
	ReviewMode          domain.ReviewMode
	DeliveryPermissions domain.DeliveryPermissions
	HasDurableBinding   bool
	DurableBinding      domain.ProjectACPBinding
}

// WaveDecisionCommitGuard atomically re-verifies runtime snapshot freshness,
// local environment stability (filesystem identities and required executable
// permissions via CheckEnvFresh without Git/subprocesses/nested DB calls), and
// SQLite project/binding/policy/queue/repo state inside DecideWaveWithGuard's
// immediate transaction after idempotency receipt lookup and before commit.
type WaveDecisionCommitGuard struct {
	CheckRuntimeFresh func() bool
	CheckEnvFresh     func() bool
	Projects          []WaveProjectCommitSnapshot
	RepoStateDigest   string
}

func loadWaveRowWithSizeTx(ctx context.Context, tx *sql.Tx, waveID string) (domain.Wave, int, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM waves WHERE id=?", waveID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Wave{}, 0, &domain.Error{Code: "not_found", Message: "wave not found"}
	}
	if err != nil {
		return domain.Wave{}, 0, err
	}
	var w domain.Wave
	if err := json.Unmarshal(raw, &w); err != nil {
		return domain.Wave{}, 0, err
	}
	return w, len(raw), nil
}

func loadWaveRowTx(ctx context.Context, tx *sql.Tx, waveID string) (domain.Wave, error) {
	w, _, err := loadWaveRowWithSizeTx(ctx, tx, waveID)
	return w, err
}

func loadWaveVersionWithSizeTx(ctx context.Context, tx *sql.Tx, waveID string, version int64) (domain.WaveVersion, int, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT record FROM wave_versions WHERE wave_id=? AND version=?", waveID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.WaveVersion{}, 0, &domain.Error{Code: "not_found", Message: "wave version not found"}
	}
	if err != nil {
		return domain.WaveVersion{}, 0, err
	}
	var v domain.WaveVersion
	if err := json.Unmarshal(raw, &v); err != nil {
		return domain.WaveVersion{}, 0, err
	}
	return v, len(raw), nil
}

func loadWaveVersionTx(ctx context.Context, tx *sql.Tx, waveID string, version int64) (domain.WaveVersion, error) {
	v, _, err := loadWaveVersionWithSizeTx(ctx, tx, waveID, version)
	return v, err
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

func cloneWaveRoleVersions(v *domain.WaveRoleVersions) *domain.WaveRoleVersions {
	if v == nil {
		return nil
	}
	c := *v
	return &c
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
		InlineRoleVersions:    cloneWaveRoleVersions(p.InlineRoleVersions),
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
	return s.DecideWaveWithGuard(ctx, actor, waveID, m, in, nil)
}

// DecideWaveWithGuard executes DecideWave and, when recording a fresh approval
// with a non-nil guard, atomically verifies inside the immediate SQLite
// transaction (strictly after idempotency receipt lookup) that runtime
// freshness, project metadata/archive state, delivery permissions, durable
// bindings, candidate open-work state, and shared-repository DB state still
// match the evaluated conditions before committing.
func (s *Store) DecideWaveWithGuard(
	ctx context.Context,
	actor, waveID string,
	m Mutation,
	in DecideWaveInput,
	guard *WaveDecisionCommitGuard,
) (Result, error) {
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
		if err := verifyWaveDecisionCommitGuardTx(ctx, tx, s, wave.CurrentVersion, guard); err != nil {
			return Result{}, err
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
	if in.Decision == domain.WaveDecisionApproved && guard != nil {
		if guard.CheckRuntimeFresh != nil && !guard.CheckRuntimeFresh() {
			return Result{}, waveConditionConflictError(wave.CurrentVersion)
		}
		if guard.CheckEnvFresh != nil && !guard.CheckEnvFresh() {
			return Result{}, waveConditionConflictError(wave.CurrentVersion)
		}
	}
	return res, tx.Commit()
}

func waveConditionConflictError(currentVersion int64) error {
	return &domain.Error{
		Code:              "conflict",
		Message:           "wave conditions changed before commit; revise wave before approving",
		CurrentVersion:    currentVersion,
		HasCurrentVersion: true,
	}
}

func sameOptionalProfileRefStore(a, b *domain.ProfileRef) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameStoreProjectACPBinding(a, b domain.ProjectACPBinding) bool {
	return a.ProjectID == b.ProjectID &&
		a.Version == b.Version &&
		a.CanonicalRoot == b.CanonicalRoot &&
		a.RepoCommonDir == b.RepoCommonDir &&
		a.ObjectFormat == b.ObjectFormat &&
		a.Coordinator == b.Coordinator &&
		a.Developer == b.Developer &&
		sameOptionalProfileRefStore(a.Review, b.Review) &&
		sameOptionalProfileRefStore(a.Research, b.Research) &&
		sameOptionalProfileRefStore(a.DeliveryChecks, b.DeliveryChecks) &&
		a.MaxConcurrentRequests == b.MaxConcurrentRequests
}

func loadProjectACPBindingTx(ctx context.Context, tx *sql.Tx, projectID string) (domain.ProjectACPBinding, bool, error) {
	hasBindings, err := hasTable(ctx, tx, "project_acp_bindings")
	if err != nil || !hasBindings {
		return domain.ProjectACPBinding{}, false, err
	}
	b, err := scanProjectACPBinding(tx.QueryRowContext(ctx, selectProjectACPBindingColumns+" WHERE project_id=?", projectID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ProjectACPBinding{}, false, nil
	}
	if err != nil {
		return domain.ProjectACPBinding{}, false, err
	}
	return b, true, nil
}

func verifyWaveProjectCommitSnapshotTx(ctx context.Context, tx *sql.Tx, currentVersion int64, exp WaveProjectCommitSnapshot) error {
	if exp.Kind == domain.WaveProjectAttachNew {
		var activeCount int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM projects WHERE root_path=? AND archived=0", exp.RootPath).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return waveConditionConflictError(currentVersion)
		}
		return nil
	}
	if err := verifyWaveExistingProjectRowTx(ctx, tx, currentVersion, exp); err != nil {
		return err
	}
	if err := verifyWaveExistingProjectBindingAndPolicyTx(ctx, tx, currentVersion, exp); err != nil {
		return err
	}
	if exp.Kind == domain.WaveProjectAttachExisting {
		if err := ensureNoOpenAutonomousWorkTx(ctx, tx, exp.ProjectID); err != nil {
			var domErr *domain.Error
			if errors.As(err, &domErr) && domErr.Code == "conflict" {
				return waveConditionConflictError(currentVersion)
			}
			return err
		}
	}
	return nil
}

func verifyWaveExistingProjectRowTx(ctx context.Context, tx *sql.Tx, currentVersion int64, exp WaveProjectCommitSnapshot) error {
	proj, found, err := loadProjectTx(ctx, tx, exp.ProjectID)
	if err != nil {
		return err
	}
	if !found || proj.Archived || proj.Name != exp.Name || proj.Description != exp.Description ||
		proj.RootPath != exp.RootPath || proj.EffectiveReviewMode() != exp.ReviewMode {
		return waveConditionConflictError(currentVersion)
	}
	return nil
}

func verifyWaveExistingProjectBindingAndPolicyTx(ctx context.Context, tx *sql.Tx, currentVersion int64, exp WaveProjectCommitSnapshot) error {
	policy, err := loadProjectDeliveryPolicyTx(ctx, tx, exp.ProjectID)
	if err != nil {
		return err
	}
	if policy.Permissions != exp.DeliveryPermissions {
		return waveConditionConflictError(currentVersion)
	}
	binding, hasBinding, err := loadProjectACPBindingTx(ctx, tx, exp.ProjectID)
	if err != nil {
		return err
	}
	if hasBinding != exp.HasDurableBinding || (hasBinding && !sameStoreProjectACPBinding(binding, exp.DurableBinding)) {
		return waveConditionConflictError(currentVersion)
	}
	return nil
}

func verifyWaveDecisionCommitGuardTx(ctx context.Context, tx *sql.Tx, s *Store, currentVersion int64, guard *WaveDecisionCommitGuard) error {
	if guard == nil {
		return nil
	}
	if guard.CheckRuntimeFresh != nil && !guard.CheckRuntimeFresh() {
		return waveConditionConflictError(currentVersion)
	}
	if guard.CheckEnvFresh != nil && !guard.CheckEnvFresh() {
		return waveConditionConflictError(currentVersion)
	}
	for _, exp := range guard.Projects {
		if err := verifyWaveProjectCommitSnapshotTx(ctx, tx, currentVersion, exp); err != nil {
			return err
		}
	}
	if guard.RepoStateDigest != "" {
		liveDigest, err := computeWaveRepoDBStateDigestTx(ctx, tx, s)
		if err != nil {
			return err
		}
		if liveDigest != guard.RepoStateDigest {
			return waveConditionConflictError(currentVersion)
		}
	}
	return nil
}

func listWaveRepoWorkTx(ctx context.Context, tx *sql.Tx, s *Store) ([]WaveRepoWorkEntry, error) {
	hasQueue, err := hasTable(ctx, tx, "acp_request_queue")
	if err != nil {
		return nil, err
	}
	hasBG, err := hasTable(ctx, tx, "background_operations")
	if err != nil {
		return nil, err
	}
	activeSlots, _, err := queryActiveRepoSlotsTx(ctx, tx, hasQueue, hasBG)
	if err != nil {
		return nil, err
	}
	// Resolve active slot repo pins strictly in scheduler priority order
	// (durable pin -> in-memory claim pin -> workspace fallback) BEFORE
	// grouping, without pruning s.acpClaimRepos and without exposing claim IDs.
	applyClaimRepoPins(activeSlots, s.snapshotClaimRepos())

	out := make([]WaveRepoWorkEntry, 0, len(activeSlots))
	for _, slot := range activeSlots {
		out = append(out, WaveRepoWorkEntry{
			ProjectID:     slot.projectID,
			Workspace:     slot.workspace,
			PinnedRepoDir: slot.repoDir,
			Active:        true,
		})
	}
	if hasQueue {
		qEntries, err := listWaveOpenQueueRepoWorkTx(ctx, tx)
		if err != nil {
			return nil, err
		}
		out = append(out, qEntries...)
	}
	if hasBG {
		bgEntries, err := listWaveOpenBackgroundRepoWorkTx(ctx, tx)
		if err != nil {
			return nil, err
		}
		out = append(out, bgEntries...)
	}
	slices.SortFunc(out, compareWaveRepoWorkEntries)
	return slices.Compact(out), nil
}

func compareWaveRepoWorkEntries(a, b WaveRepoWorkEntry) int {
	if c := cmp.Compare(a.ProjectID, b.ProjectID); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Workspace, b.Workspace); c != 0 {
		return c
	}
	if c := cmp.Compare(a.PinnedRepoDir, b.PinnedRepoDir); c != 0 {
		return c
	}
	switch {
	case a.Active == b.Active:
		return 0
	case a.Active:
		return 1
	default:
		return -1
	}
}

func listWaveOpenQueueRepoWorkTx(ctx context.Context, tx *sql.Tx) ([]WaveRepoWorkEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT oq.project_id, oq.workspace, COALESCE(rw.repo_common_dir, '')
 FROM acp_request_queue oq
 JOIN work_requests orq ON orq.id=oq.request_id
 JOIN projects op ON op.id=oq.project_id
 LEFT JOIN request_workspaces rw ON rw.request_id=oq.request_id
 WHERE op.archived=0 AND json_extract(orq.record,'$.state') IN ('todo','in_progress')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WaveRepoWorkEntry
	for rows.Next() {
		var e WaveRepoWorkEntry
		if err := rows.Scan(&e.ProjectID, &e.Workspace, &e.PinnedRepoDir); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func listWaveOpenBackgroundRepoWorkTx(ctx context.Context, tx *sql.Tx) ([]WaveRepoWorkEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT obo.project_id, obo.workspace, COALESCE(era.repo_common_dir, '')
 FROM background_operations obo
 JOIN projects op ON op.id=obo.project_id
 LEFT JOIN epic_research_attempts era ON era.operation_id=obo.id
 WHERE op.archived=0 AND obo.state='queued'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WaveRepoWorkEntry
	for rows.Next() {
		var e WaveRepoWorkEntry
		if err := rows.Scan(&e.ProjectID, &e.Workspace, &e.PinnedRepoDir); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListWaveRepoWork returns all active and open autonomous work workspaces and
// their durably or in-memory pinned Git common directories in one read-only
// transaction without pruning claim pins or exposing claim identifiers.
func (s *Store) ListWaveRepoWork(ctx context.Context) ([]WaveRepoWorkEntry, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	entries, err := listWaveRepoWorkTx(ctx, tx, s)
	if err != nil {
		return nil, err
	}
	return entries, tx.Commit()
}

// SharedRepoLimitInput describes one candidate project/root and the verified
// live repository state needed to compute its effective shared-repository
// concurrency limit using the scheduler's exact candidateRepoCapacity rules.
type SharedRepoLimitInput struct {
	ProjectID       string
	ProjectLimit    int
	CandRepoDir     string
	CandWorkspace   string
	Projects        []domain.Project
	Bindings        map[string]domain.ProjectACPBinding
	ProjectLimits   map[string]int
	RepoWork        []WaveRepoWorkEntry
	LiveRepoByPath  map[string]string
	UnresolvedRoots map[string]bool
	DisjointByRepo  map[string]map[string]bool
}

// ComputeSharedRepoLimit returns the effective shared-repository concurrency
// limit for one candidate project/root by delegating directly to the
// scheduler's candidateRepoCapacity rules (normalizeConcurrencyLimit,
// effectiveProjectLimit, workMatchesCandidateRepo, projectMatchesCandidateRepo).
func ComputeSharedRepoLimit(in SharedRepoLimitInput) int {
	idx := repoGroupIndex{
		projects:     make([]projectRepoRow, 0, len(in.Projects)),
		projectRoot:  make(map[string]string, len(in.Projects)),
		archived:     make(map[string]bool, len(in.Projects)),
		wsToRepo:     make(map[string]string, len(in.LiveRepoByPath)),
		projToRepo:   make(map[string]string, len(in.Projects)),
		bindingLimit: make(map[string]int, len(in.Bindings)),
		unresolved:   in.UnresolvedRoots,
		disjoint:     in.DisjointByRepo,
	}
	for ws, repo := range in.LiveRepoByPath {
		if ws != "" && repo != "" {
			idx.wsToRepo[ws] = repo
		}
	}
	for _, p := range in.Projects {
		idx.projects = append(idx.projects, projectRepoRow{
			id:       p.ID,
			rootPath: p.RootPath,
			archived: p.Archived,
		})
		idx.projectRoot[p.ID] = p.RootPath
		idx.archived[p.ID] = p.Archived
		if p.RootPath != "" {
			if repo := idx.wsToRepo[p.RootPath]; repo != "" {
				idx.projToRepo[p.ID] = repo
			}
		}
	}
	for pid, b := range in.Bindings {
		if b.MaxConcurrentRequests > 0 {
			idx.bindingLimit[pid] = b.MaxConcurrentRequests
		}
	}

	var activeSlots []activeRepoSlot
	var openOther []openRepoWork
	for _, w := range in.RepoWork {
		repoDir := w.PinnedRepoDir
		if repoDir == "" && w.Workspace != "" {
			repoDir = idx.resolvedRepoForWorkspace(w.ProjectID, w.Workspace)
		}
		if w.Active {
			activeSlots = append(activeSlots, activeRepoSlot{
				projectID: w.ProjectID,
				workspace: w.Workspace,
				repoDir:   repoDir,
			})
			continue
		}
		if idx.archived[w.ProjectID] || (in.ProjectID != "" && w.ProjectID == in.ProjectID) {
			continue
		}
		openOther = append(openOther, openRepoWork{
			projectID: w.ProjectID,
			workspace: w.Workspace,
			repoDir:   repoDir,
		})
	}

	_, wsLimit := candidateRepoCapacity(
		in.ProjectID,
		normalizeConcurrencyLimit(in.ProjectLimit),
		in.CandRepoDir,
		in.CandWorkspace,
		idx,
		activeSlots,
		openOther,
		in.ProjectLimits,
	)
	return wsLimit
}

// LoadWaveEvaluationContext loads registered projects, durable ACP bindings,
// active/open autonomous repo work, and a canonical DB repo-state digest in a
// single consistent read-only SQLite snapshot.
func (s *Store) LoadWaveEvaluationContext(ctx context.Context) (
	projects []domain.Project,
	bindings []domain.ProjectACPBinding,
	repoWork []WaveRepoWorkEntry,
	repoStateDigest string,
	err error,
) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return nil, nil, nil, "", err
	}
	projects = []domain.Project{}
	if err := loadProjects(ctx, tx, hasReviewMode, &projects); err != nil {
		return nil, nil, nil, "", err
	}
	for i := range projects {
		projects[i].ReviewMode = projects[i].EffectiveReviewMode()
	}
	bindings, err = loadProjectACPBindingsTx(ctx, tx)
	if err != nil {
		return nil, nil, nil, "", err
	}
	repoWork, err = listWaveRepoWorkTx(ctx, tx, s)
	if err != nil {
		return nil, nil, nil, "", err
	}
	repoStateDigest, err = hashWaveRepoDBState(projects, bindings, repoWork)
	if err != nil {
		return nil, nil, nil, "", err
	}
	return projects, bindings, repoWork, repoStateDigest, tx.Commit()
}

func computeWaveRepoDBStateDigestTx(ctx context.Context, tx *sql.Tx, s *Store) (string, error) {
	hasReviewMode, err := hasColumn(ctx, tx, "projects", "review_mode")
	if err != nil {
		return "", err
	}
	projects := []domain.Project{}
	if err := loadProjects(ctx, tx, hasReviewMode, &projects); err != nil {
		return "", err
	}
	bindings, err := loadProjectACPBindingsTx(ctx, tx)
	if err != nil {
		return "", err
	}
	repoWork, err := listWaveRepoWorkTx(ctx, tx, s)
	if err != nil {
		return "", err
	}
	return hashWaveRepoDBState(projects, bindings, repoWork)
}

func hashWaveRepoDBState(projects []domain.Project, bindings []domain.ProjectACPBinding, work []WaveRepoWorkEntry) (string, error) {
	type projState struct {
		ID       string `json:"id"`
		RootPath string `json:"root_path"`
		Archived bool   `json:"archived"`
	}
	type bindState struct {
		ProjectID             string `json:"project_id"`
		CanonicalRoot         string `json:"canonical_root"`
		RepoCommonDir         string `json:"repo_common_dir"`
		ObjectFormat          string `json:"object_format"`
		MaxConcurrentRequests int    `json:"max_concurrent_requests"`
	}
	pStates := make([]projState, len(projects))
	for i, p := range projects {
		pStates[i] = projState{ID: p.ID, RootPath: p.RootPath, Archived: p.Archived}
	}
	bStates := make([]bindState, len(bindings))
	for i, b := range bindings {
		bStates[i] = bindState{
			ProjectID:             b.ProjectID,
			CanonicalRoot:         b.CanonicalRoot,
			RepoCommonDir:         b.RepoCommonDir,
			ObjectFormat:          b.ObjectFormat,
			MaxConcurrentRequests: b.MaxConcurrentRequests,
		}
	}
	raw, err := json.Marshal(struct {
		Projects []projState         `json:"projects"`
		Bindings []bindState         `json:"bindings"`
		Work     []WaveRepoWorkEntry `json:"work"`
	}{Projects: pStates, Bindings: bStates, Work: work})
	if err != nil {
		return "", err
	}
	const tag = "artel.wave.repo_db_state.v1\x00"
	buf := make([]byte, 0, len(tag)+len(raw))
	buf = append(buf, tag...)
	buf = append(buf, raw...)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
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

const (
	DefaultWaveVersionsLimit  = 20
	MaxWaveVersionsLimit      = 50
	DefaultWaveDecisionsLimit = 50
	MaxWaveDecisionsLimit     = 100
	DefaultWaveEventsLimit    = 100
	MaxWaveEventsLimit        = 200

	// WaveViewPageByteBudget bounds multi-entry packing across the entire
	// serialized WaveView response (wave + current_version + admission +
	// versions + decisions + events). Because stored record blobs are produced
	// by json.Marshal (including DB-enriched descriptions, canonical paths, and
	// JSON HTML escaping), counting raw blob bytes directly bounds wire size.
	// When a single minimum-progress entry exceeds the remaining budget (for
	// example, 22..32 DB-enriched projects with 16 KiB HTML-escaped
	// descriptions and long paths plus an approved decision), at most one entry
	// per requested non-zero slice is returned alongside a separate 64 KiB
	// events reserve (waveViewEventsFloorBudget) so cursors always advance
	// while staying strictly under the 24 MiB CLI waves limit.
	WaveViewPageByteBudget    = 2 * 1024 * 1024 // 2 MiB total packing budget
	waveViewEventsFloorBudget = 64 * 1024       // 64 KiB separate reserve so tiny events batch cleanly on large waves
	waveViewEnvelopeOverhead  = 1024            // WaveView JSON envelope, cursors, and top-level admission
	waveViewAdmissionOverhead = 512             // JSON admission DTO overhead per wrapped WaveVersion
	waveViewEventRowOverhead  = 192
)

// WaveViewQuery controls bounded pagination over immutable wave versions,
// decisions, and events while always loading the authoritative current version
// directly by primary key regardless of history size.
type WaveViewQuery struct {
	VersionsAfter     int64
	VersionsLimit     int
	HasVersionsLimit  bool
	DecisionsAfter    int64
	DecisionsLimit    int
	HasDecisionsLimit bool
	EventsAfter       int64
	EventsLimit       int
	HasEventsLimit    bool
}

// NormalizeWaveViewQuery validates cursors/limits and applies bounded defaults.
func NormalizeWaveViewQuery(q WaveViewQuery) (WaveViewQuery, error) {
	if q.VersionsAfter < 0 {
		return WaveViewQuery{}, domain.Invalid("versions_after must be non-negative")
	}
	if q.DecisionsAfter < 0 {
		return WaveViewQuery{}, domain.Invalid("decisions_after must be non-negative")
	}
	if q.EventsAfter < 0 {
		return WaveViewQuery{}, domain.Invalid("events_after must be non-negative")
	}
	if !q.HasVersionsLimit {
		q.VersionsLimit = DefaultWaveVersionsLimit
	} else if q.VersionsLimit < 0 || q.VersionsLimit > MaxWaveVersionsLimit {
		return WaveViewQuery{}, domain.Invalid("versions_limit must be between 0 and 50")
	}
	if !q.HasDecisionsLimit {
		q.DecisionsLimit = DefaultWaveDecisionsLimit
	} else if q.DecisionsLimit < 0 || q.DecisionsLimit > MaxWaveDecisionsLimit {
		return WaveViewQuery{}, domain.Invalid("decisions_limit must be between 0 and 100")
	}
	if !q.HasEventsLimit {
		q.EventsLimit = DefaultWaveEventsLimit
	} else if q.EventsLimit < 0 || q.EventsLimit > MaxWaveEventsLimit {
		return WaveViewQuery{}, domain.Invalid("events_limit must be between 0 and 200")
	}
	return q, nil
}

// GetWaveView returns the wave summary, authoritative current version, and the
// default bounded first page of immutable versions, decisions, and audit events.
func (s *Store) GetWaveView(ctx context.Context, waveID string) (domain.WaveView, error) {
	return s.GetWaveViewPage(ctx, waveID, WaveViewQuery{})
}

// GetWaveViewPage returns the wave summary, authoritative current version
// loaded directly by (wave_id, current_version), and bounded paginated slices
// of versions, decisions, and events in one consistent read-only transaction.
func (s *Store) GetWaveViewPage(ctx context.Context, waveID string, q WaveViewQuery) (domain.WaveView, error) {
	norm, err := NormalizeWaveViewQuery(q)
	if err != nil {
		return domain.WaveView{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return domain.WaveView{}, err
	}
	defer func() { _ = tx.Rollback() }()

	wave, waveBytes, err := loadWaveRowWithSizeTx(ctx, tx, waveID)
	if err != nil {
		return domain.WaveView{}, err
	}
	currentVer, curVerBytes, err := loadWaveVersionWithSizeTx(ctx, tx, waveID, wave.CurrentVersion)
	if err != nil {
		return domain.WaveView{}, err
	}

	usedBytes := waveViewEnvelopeOverhead + waveBytes + curVerBytes + waveViewAdmissionOverhead
	versionsBudget := max(0, WaveViewPageByteBudget-usedBytes)
	versions, nextVersionsAfter, hasMoreVersions, versionsUsed, err := loadWaveVersionsPageTx(ctx, tx, waveID, norm.VersionsAfter, norm.VersionsLimit, versionsBudget)
	if err != nil {
		return domain.WaveView{}, err
	}
	usedBytes += versionsUsed

	decisionsBudget := max(0, WaveViewPageByteBudget-usedBytes)
	decisions, nextDecisionsAfter, hasMoreDecisions, decisionsUsed, err := loadWaveDecisionsPageTx(ctx, tx, waveID, norm.DecisionsAfter, norm.DecisionsLimit, decisionsBudget)
	if err != nil {
		return domain.WaveView{}, err
	}
	usedBytes += decisionsUsed

	eventsBudget := max(waveViewEventsFloorBudget, WaveViewPageByteBudget-usedBytes)
	events, nextEventsAfter, hasMoreEvents, err := loadWaveEventsPageTx(ctx, tx, waveID, norm.EventsAfter, norm.EventsLimit, eventsBudget)
	if err != nil {
		return domain.WaveView{}, err
	}

	return domain.WaveView{
		Wave:               wave,
		CurrentVersion:     currentVer,
		Versions:           versions,
		Decisions:          decisions,
		Events:             events,
		NextVersionsAfter:  nextVersionsAfter,
		HasMoreVersions:    hasMoreVersions,
		NextDecisionsAfter: nextDecisionsAfter,
		HasMoreDecisions:   hasMoreDecisions,
		NextEventsAfter:    nextEventsAfter,
		HasMoreEvents:      hasMoreEvents,
	}, tx.Commit()
}

func loadWaveVersionsPageTx(ctx context.Context, tx *sql.Tx, waveID string, after int64, limit, byteBudget int) ([]domain.WaveVersion, int64, bool, int, error) {
	if limit == 0 {
		var hasMore bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM wave_versions WHERE wave_id=? AND version>?)",
			waveID, after).Scan(&hasMore); err != nil {
			return nil, 0, false, 0, err
		}
		if hasMore {
			return []domain.WaveVersion{}, after, true, 0, nil
		}
		return []domain.WaveVersion{}, 0, false, 0, nil
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT record FROM wave_versions WHERE wave_id=? AND version>? ORDER BY version ASC LIMIT ?",
		waveID, after, limit+1)
	if err != nil {
		return nil, 0, false, 0, err
	}
	defer func() { _ = rows.Close() }()

	versions := []domain.WaveVersion{}
	usedBytes := 0
	hasMore := false
	for rows.Next() {
		if len(versions) >= limit {
			hasMore = true
			break
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, 0, false, 0, err
		}
		rowBytes := len(raw) + waveViewAdmissionOverhead
		if len(versions) > 0 && usedBytes+rowBytes > byteBudget {
			hasMore = true
			break
		}
		var v domain.WaveVersion
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, 0, false, 0, err
		}
		versions = append(versions, v)
		usedBytes += rowBytes
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, 0, err
	}
	var nextAfter int64
	if hasMore && len(versions) > 0 {
		nextAfter = versions[len(versions)-1].Version
	}
	return versions, nextAfter, hasMore, usedBytes, nil
}

func loadWaveDecisionsPageTx(ctx context.Context, tx *sql.Tx, waveID string, after int64, limit, byteBudget int) ([]domain.WaveDecision, int64, bool, int, error) {
	if limit == 0 {
		var hasMore bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM wave_decisions WHERE wave_id=? AND wave_version>?)",
			waveID, after).Scan(&hasMore); err != nil {
			return nil, 0, false, 0, err
		}
		if hasMore {
			return []domain.WaveDecision{}, after, true, 0, nil
		}
		return []domain.WaveDecision{}, 0, false, 0, nil
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT record FROM wave_decisions WHERE wave_id=? AND wave_version>? ORDER BY wave_version ASC LIMIT ?",
		waveID, after, limit+1)
	if err != nil {
		return nil, 0, false, 0, err
	}
	defer func() { _ = rows.Close() }()

	decisions := []domain.WaveDecision{}
	usedBytes := 0
	hasMore := false
	for rows.Next() {
		if len(decisions) >= limit {
			hasMore = true
			break
		}
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, 0, false, 0, err
		}
		if len(decisions) > 0 && usedBytes+len(raw) > byteBudget {
			hasMore = true
			break
		}
		var d domain.WaveDecision
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, 0, false, 0, err
		}
		decisions = append(decisions, d)
		usedBytes += len(raw)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, 0, err
	}
	var nextAfter int64
	if hasMore && len(decisions) > 0 {
		nextAfter = decisions[len(decisions)-1].WaveVersion
	}
	return decisions, nextAfter, hasMore, usedBytes, nil
}

func loadWaveEventsPageTx(ctx context.Context, tx *sql.Tx, waveID string, after int64, limit, byteBudget int) ([]domain.WaveEvent, int64, bool, error) {
	if limit == 0 {
		var hasMore bool
		if err := tx.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM wave_events WHERE wave_id=? AND seq>?)",
			waveID, after).Scan(&hasMore); err != nil {
			return nil, 0, false, err
		}
		if hasMore {
			return []domain.WaveEvent{}, after, true, nil
		}
		return []domain.WaveEvent{}, 0, false, nil
	}
	rows, err := tx.QueryContext(ctx,
		"SELECT seq,wave_id,wave_version,decision_id,action,actor,timestamp,detail FROM wave_events WHERE wave_id=? AND seq>? ORDER BY seq ASC LIMIT ?",
		waveID, after, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()

	events := []domain.WaveEvent{}
	usedBytes := 0
	hasMore := false
	for rows.Next() {
		if len(events) >= limit {
			hasMore = true
			break
		}
		var e domain.WaveEvent
		var detailRaw []byte
		if err := rows.Scan(&e.Seq, &e.WaveID, &e.WaveVersion, &e.DecisionID, &e.Action, &e.Actor, &e.Timestamp, &detailRaw); err != nil {
			return nil, 0, false, err
		}
		rowBytes := len(detailRaw) + waveViewEventRowOverhead
		if len(events) > 0 && usedBytes+rowBytes > byteBudget {
			hasMore = true
			break
		}
		if err := json.Unmarshal(detailRaw, &e.Detail); err != nil {
			return nil, 0, false, err
		}
		events = append(events, e)
		usedBytes += rowBytes
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	var nextAfter int64
	if hasMore && len(events) > 0 {
		nextAfter = events[len(events)-1].Seq
	}
	return events, nextAfter, hasMore, nil
}
