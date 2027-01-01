package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func loadCardResultsAfterVersionTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, afterVersion int64, limit int) ([]domain.CardResult, error) {
	hasTbl, err := hasTable(ctx, tx, "card_results")
	if err != nil || !hasTbl {
		return []domain.CardResult{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,
 summary,evidence,dependencies_json,author,created_at
 FROM card_results WHERE request_id=? AND card_id=? AND result_version>? ORDER BY result_version ASC LIMIT ?`, requestID, cardID, afterVersion, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.CardResult{}
	for rows.Next() {
		r, err := scanCardResultRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanCardResultRow(scanner interface{ Scan(dest ...any) error }) (domain.CardResult, error) {
	var r domain.CardResult
	var depsRaw string
	if err := scanner.Scan(
		&r.ID, &r.RequestID, &r.CardID, &r.ResultVersion, &r.CardVersion,
		&r.DeliverableKind, &r.DeliveryTarget,
		&r.BaseRevision, &r.HeadRevision, &r.Branch,
		&r.ArtifactID, &r.ArtifactMediaType, &r.ArtifactDigest, &r.ArtifactSizeBytes, &r.ArtifactContent,
		&r.Summary, &r.Evidence, &depsRaw, &r.Author, &r.CreatedAt,
	); err != nil {
		return domain.CardResult{}, err
	}
	if depsRaw != "" && depsRaw != "[]" {
		if err := json.Unmarshal([]byte(depsRaw), &r.Dependencies); err != nil {
			return domain.CardResult{}, err
		}
	}
	return r, nil
}

func loadLatestCardResultTx(ctx context.Context, tx *sql.Tx, requestID, cardID string) (domain.CardResult, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_results")
	if err != nil || !hasTbl {
		return domain.CardResult{}, false, err
	}
	row := tx.QueryRowContext(ctx, `SELECT id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,
 summary,evidence,dependencies_json,author,created_at
 FROM card_results WHERE request_id=? AND card_id=? ORDER BY result_version DESC LIMIT 1`, requestID, cardID)
	r, err := scanCardResultRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardResult{}, false, nil
	}
	if err != nil {
		return domain.CardResult{}, false, err
	}
	return r, true, nil
}

func loadCardResultByVersionTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, version int64) (domain.CardResult, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_results")
	if err != nil || !hasTbl {
		return domain.CardResult{}, false, err
	}
	row := tx.QueryRowContext(ctx, `SELECT id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,
 summary,evidence,dependencies_json,author,created_at
 FROM card_results WHERE request_id=? AND card_id=? AND result_version=?`, requestID, cardID, version)
	r, err := scanCardResultRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardResult{}, false, nil
	}
	if err != nil {
		return domain.CardResult{}, false, err
	}
	return r, true, nil
}

func loadCardResultStateTx(ctx context.Context, tx *sql.Tx, cardID string) (domain.CardResultState, bool, error) {
	hasTbl, err := hasTable(ctx, tx, "card_result_state")
	if err != nil || !hasTbl {
		return domain.CardResultState{}, false, err
	}
	var st domain.CardResultState
	err = tx.QueryRowContext(ctx, `SELECT card_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,
 accepted_reason,acceptance_state,delivery_target,publication_state,publication_ref,updated_at
 FROM card_result_state WHERE card_id=?`, cardID).Scan(
		&st.CardID, &st.LatestResultVersion, &st.AcceptedResultVersion, &st.AcceptedAt, &st.AcceptedBy,
		&st.AcceptedReason, &st.AcceptanceState, &st.DeliveryTarget, &st.PublicationState, &st.PublicationRef, &st.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.CardResultState{}, false, nil
	}
	if err != nil {
		return domain.CardResultState{}, false, err
	}
	return st, true, nil
}

func loadCardResultStatesByRequestTx(ctx context.Context, tx *sql.Tx, requestID string) (map[string]domain.CardResultState, error) {
	out := make(map[string]domain.CardResultState)
	hasTbl, err := hasTable(ctx, tx, "card_result_state")
	if err != nil || !hasTbl {
		return out, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT card_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,
 accepted_reason,acceptance_state,delivery_target,publication_state,publication_ref,updated_at
 FROM card_result_state WHERE request_id=?`, requestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var st domain.CardResultState
		if err := rows.Scan(
			&st.CardID, &st.LatestResultVersion, &st.AcceptedResultVersion, &st.AcceptedAt, &st.AcceptedBy,
			&st.AcceptedReason, &st.AcceptanceState, &st.DeliveryTarget, &st.PublicationState, &st.PublicationRef, &st.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out[st.CardID] = st
	}
	return out, rows.Err()
}

func initCardResultStateTx(ctx context.Context, tx *sql.Tx, requestID, cardID, deliveryTarget, now string) error {
	hasTbl, err := hasTable(ctx, tx, "card_result_state")
	if err != nil || !hasTbl {
		return err
	}
	if deliveryTarget == "" {
		deliveryTarget = domain.DeliveryTargetLocal
	}
	_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO card_result_state(
 card_id,request_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,accepted_reason,
 acceptance_state,delivery_target,publication_state,publication_ref,updated_at
) VALUES(?,?,0,0,'','','',?,?,?,'',?)`,
		cardID, requestID, domain.CardAcceptanceStateNone, deliveryTarget, domain.CardPublicationStateNone, now)
	return err
}

func snapshotAcceptedDependencyResultsTx(ctx context.Context, tx *sql.Tx, requestID string, dependsOn []string) ([]domain.CardResultDependency, error) {
	if len(dependsOn) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(dependsOn)
	slices.Sort(sorted)
	out := make([]domain.CardResultDependency, 0, len(sorted))
	for _, depID := range sorted {
		depState, hasState, err := loadCardResultStateTx(ctx, tx, depID)
		if err != nil {
			return nil, err
		}
		if !hasState || depState.AcceptanceState != domain.CardAcceptanceStateAccepted || depState.AcceptedResultVersion < 1 {
			return nil, domain.Conflict("unaccepted dependency")
		}
		depRes, hasRes, err := loadCardResultByVersionTx(ctx, tx, requestID, depID, depState.AcceptedResultVersion)
		if err != nil {
			return nil, err
		}
		if !hasRes {
			return nil, domain.Conflict("unaccepted dependency")
		}
		out = append(out, domain.CardResultDependency{
			CardID:          depID,
			ResultVersion:   depRes.ResultVersion,
			DeliverableKind: depRes.DeliverableKind,
			Revision:        depRes.HeadRevision,
			ArtifactID:      depRes.ArtifactID,
			ArtifactDigest:  depRes.ArtifactDigest,
		})
	}
	return out, nil
}

func recordSubmittedGitCardResultTx(
	t *requestTx,
	c domain.RequestCard,
	cardWS RequestWorkspace,
	revision, summary, evidence string,
) (domain.CardResult, error) {
	deps, err := snapshotAcceptedDependencyResultsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return domain.CardResult{}, err
	}
	var latestVer int64
	if err := t.tx.QueryRowContext(t.ctx, `SELECT coalesce(max(result_version),0) FROM card_results WHERE card_id=?`, c.ID).Scan(&latestVer); err != nil {
		return domain.CardResult{}, err
	}
	nextVer := latestVer + 1
	depsJSON := "[]"
	if len(deps) > 0 {
		encoded, err := json.Marshal(deps)
		if err != nil {
			return domain.CardResult{}, err
		}
		depsJSON = string(encoded)
	}
	deliveryTarget := c.Spec.EffectiveDeliveryTarget()
	baseRev := cardWS.BaseRevision
	var gitDepRevs []string
	for _, dep := range deps {
		if dep.DeliverableKind == domain.DeliverableKindGit && dep.Revision != "" {
			gitDepRevs = append(gitDepRevs, dep.Revision)
		}
	}
	if len(gitDepRevs) == 1 {
		baseRev = gitDepRevs[0]
	}
	res := domain.CardResult{
		ID:              uuid.NewV4().String(),
		RequestID:       t.RequestID,
		CardID:          c.ID,
		ResultVersion:   nextVer,
		CardVersion:     c.Version,
		DeliverableKind: domain.DeliverableKindGit,
		DeliveryTarget:  deliveryTarget,
		BaseRevision:    baseRev,
		HeadRevision:    revision,
		Branch:          cardWS.Branch,
		Summary:         summary,
		Evidence:        evidence,
		Dependencies:    deps,
		Author:          t.Actor,
		CreatedAt:       t.now,
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_results(
 id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,
 summary,evidence,dependencies_json,author,created_at
) VALUES(?,?,?,?,?,?,?,?,?,?,'','','',0,'',?,?,?,?,?)`,
		res.ID, res.RequestID, res.CardID, res.ResultVersion, res.CardVersion, res.DeliverableKind, res.DeliveryTarget,
		res.BaseRevision, res.HeadRevision, res.Branch,
		res.Summary, res.Evidence, depsJSON, res.Author, res.CreatedAt,
	); err != nil {
		return domain.CardResult{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_result_state(
 card_id,request_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,accepted_reason,
 acceptance_state,delivery_target,publication_state,publication_ref,updated_at
) VALUES(?,?,?,0,'','','',?,?,?,'',?)
ON CONFLICT(card_id) DO UPDATE SET
 latest_result_version=excluded.latest_result_version,
 accepted_result_version=0,
 accepted_at='',
 accepted_by='',
 accepted_reason='',
 acceptance_state=excluded.acceptance_state,
 delivery_target=excluded.delivery_target,
 publication_state=excluded.publication_state,
 publication_ref='',
 updated_at=excluded.updated_at`,
		c.ID, t.RequestID, nextVer, domain.CardAcceptanceStateCandidate, deliveryTarget, domain.CardPublicationStateNone, t.now,
	); err != nil {
		return domain.CardResult{}, err
	}
	return res, nil
}

const maxCardArtifactBytes = 192 * 1024

func normalizeArtifactMediaType(raw string) (string, error) {
	mt := strings.TrimSpace(raw)
	if mt == "" {
		return "text/markdown", nil
	}
	if len(mt) > 128 || !strings.Contains(mt, "/") {
		return "", domain.Invalid("invalid artifact_media_type")
	}
	for _, r := range mt {
		if r <= 0x20 || r >= 0x7f {
			return "", domain.Invalid("invalid artifact_media_type")
		}
	}
	return mt, nil
}

func recordSubmittedArtifactCardResultTx(
	t *requestTx,
	c domain.RequestCard,
	content, rawMediaType, summary, evidence string,
) (domain.CardResult, error) {
	if !validResultText(content, maxCardArtifactBytes, true) {
		return domain.CardResult{}, domain.Invalid("non-empty UTF-8 artifact_content required (max 192 KiB)")
	}
	mediaType, err := normalizeArtifactMediaType(rawMediaType)
	if err != nil {
		return domain.CardResult{}, err
	}
	deps, err := snapshotAcceptedDependencyResultsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return domain.CardResult{}, err
	}
	var latestVer int64
	if err := t.tx.QueryRowContext(t.ctx, `SELECT coalesce(max(result_version),0) FROM card_results WHERE card_id=?`, c.ID).Scan(&latestVer); err != nil {
		return domain.CardResult{}, err
	}
	nextVer := latestVer + 1
	depsJSON := "[]"
	if len(deps) > 0 {
		encoded, err := json.Marshal(deps)
		if err != nil {
			return domain.CardResult{}, err
		}
		depsJSON = string(encoded)
	}
	sum := sha256.Sum256([]byte(content))
	digest := hex.EncodeToString(sum[:])
	res := domain.CardResult{
		ID:                uuid.NewV4().String(),
		RequestID:         t.RequestID,
		CardID:            c.ID,
		ResultVersion:     nextVer,
		CardVersion:       c.Version,
		DeliverableKind:   domain.DeliverableKindArtifact,
		DeliveryTarget:    domain.DeliveryTargetLocal,
		ArtifactID:        uuid.NewV4().String(),
		ArtifactMediaType: mediaType,
		ArtifactDigest:    digest,
		ArtifactSizeBytes: int64(len(content)),
		ArtifactContent:   content,
		Summary:           summary,
		Evidence:          evidence,
		Dependencies:      deps,
		Author:            t.Actor,
		CreatedAt:         t.now,
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_results(
 id,request_id,card_id,result_version,card_version,deliverable_kind,delivery_target,
 base_revision,head_revision,branch,artifact_id,artifact_media_type,artifact_digest,artifact_size_bytes,artifact_content,
 summary,evidence,dependencies_json,author,created_at
) VALUES(?,?,?,?,?,?,?,'','','',?,?,?,?,?,?,?,?,?,?)`,
		res.ID, res.RequestID, res.CardID, res.ResultVersion, res.CardVersion, res.DeliverableKind, res.DeliveryTarget,
		res.ArtifactID, res.ArtifactMediaType, res.ArtifactDigest, res.ArtifactSizeBytes, res.ArtifactContent,
		res.Summary, res.Evidence, depsJSON, res.Author, res.CreatedAt,
	); err != nil {
		return domain.CardResult{}, err
	}
	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_result_state(
 card_id,request_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,accepted_reason,
 acceptance_state,delivery_target,publication_state,publication_ref,updated_at
) VALUES(?,?,?,0,'','','',?,?,?,'',?)
ON CONFLICT(card_id) DO UPDATE SET
 latest_result_version=excluded.latest_result_version,
 accepted_result_version=0,
 accepted_at='',
 accepted_by='',
 accepted_reason='',
 acceptance_state=excluded.acceptance_state,
 delivery_target=excluded.delivery_target,
 publication_state=excluded.publication_state,
 publication_ref='',
 updated_at=excluded.updated_at`,
		c.ID, t.RequestID, nextVer, domain.CardAcceptanceStateCandidate, domain.DeliveryTargetLocal, domain.CardPublicationStateNone, t.now,
	); err != nil {
		return domain.CardResult{}, err
	}
	return res, nil
}

func (t *requestTx) verifyTaskResultAcceptanceGatesTx(c domain.RequestCard, latest domain.CardResult) error {
	if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, c.ID); err != nil {
		return err
	} else if stop != nil {
		return domain.Conflict("card review is stopped after repeated findings; owner must clear repeat stop and verify a new revision before acceptance")
	}
	if latest.DeliverableKind == domain.DeliverableKindGit && latest.HeadRevision != "" {
		if stoppedHead, err := hasRepeatStopForCardHeadTx(t.ctx, t.tx, c.ID, latest.HeadRevision); err != nil {
			return err
		} else if stoppedHead {
			return domain.Conflict("repeat-stopped revision cannot be accepted; rework and submit a new revision")
		}
	}
	if blocked, err := hasBlockingDecisionsForCardTx(t.ctx, t.tx, t.RequestID, c.ID, ""); err != nil {
		return err
	} else if blocked {
		return domain.Conflict("owner decisions must be answered before accepting this card")
	}
	// Verify pinned dependency result versions match the current accepted version
	// of every direct dependency so stale results are never rubber-stamped.
	currentDeps, err := snapshotAcceptedDependencyResultsTx(t.ctx, t.tx, t.RequestID, c.DependsOn)
	if err != nil {
		return err
	}
	if !slices.Equal(latest.Dependencies, currentDeps) {
		return domain.Conflict("card result is pinned to a stale dependency result version; resubmit against the updated dependency")
	}
	if err := t.verifyTaskResultRevmuxGateTx(c, latest); err != nil {
		return err
	}
	return t.verifyTaskResultChecksGateTx(c, latest)
}

func verifyCardLatestReviewPassedTx(ctx context.Context, tx *sql.Tx, cardID string, res domain.CardResult, stage string) error {
	var rawRV []byte
	err := tx.QueryRowContext(ctx, `SELECT record FROM card_reviews
 WHERE card_id=? AND result_version=? AND head_revision=?
 ORDER BY round DESC LIMIT 1`, cardID, res.ResultVersion, res.HeadRevision).Scan(&rawRV)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Conflict("card requires a passed review for this result version before " + stage)
	}
	if err != nil {
		return err
	}
	var rv domain.CardReview
	if err := json.Unmarshal(rawRV, &rv); err != nil {
		return err
	}
	if rv.State != domain.RequestReviewPassed {
		return domain.Conflict("latest card review round for this result version did not pass")
	}
	if !rv.GatePassed || rv.GatingCount != 0 || rv.Sources == nil ||
		len(rv.Sources.Degraded) != 0 || rv.Sources.Expected < 1 || rv.Sources.Reported != rv.Sources.Expected {
		return domain.Conflict("card review confirmation is incomplete")
	}
	return nil
}

func verifyCardAcceptanceChecksPassedTx(ctx context.Context, tx *sql.Tx, requestID, projectID, cardID string, res domain.CardResult, stage string) error {
	criteria, err := loadRequestAcceptanceCriteriaTx(ctx, tx, requestID, projectID)
	if err != nil || criteria == nil {
		return err
	}
	applicable := applicableCardAcceptanceChecks(criteria, res.DeliverableKind)
	if len(applicable) == 0 {
		return nil
	}
	for _, chk := range applicable {
		var passed bool
		if res.DeliverableKind == domain.DeliverableKindArtifact {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_acceptance_runs
 WHERE card_id=? AND result_version=? AND criteria_version=? AND check_id=?
   AND artifact_digest=? AND state='passed' AND superseded_by=''
)`, cardID, res.ResultVersion, criteria.Version, chk.ID, res.ArtifactDigest).Scan(&passed); err != nil {
				return err
			}
			if !passed {
				return domain.Conflict("card requires passing artifact acceptance checks for this result version before " + stage)
			}
			continue
		}
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM card_acceptance_runs
 WHERE card_id=? AND result_version=? AND criteria_version=? AND check_id=?
   AND revision=? AND state='passed' AND superseded_by=''
)`, cardID, res.ResultVersion, criteria.Version, chk.ID, res.HeadRevision).Scan(&passed); err != nil {
			return err
		}
		if !passed {
			return domain.Conflict("card requires passing acceptance checks for this result version before " + stage)
		}
	}
	return nil
}

func (t *requestTx) verifyTaskResultRevmuxGateTx(c domain.RequestCard, latest domain.CardResult) error {
	reviewRequired, err := t.effectiveReviewRequired()
	if err != nil || !reviewRequired || latest.DeliverableKind != domain.DeliverableKindGit {
		return err
	}
	return verifyCardLatestReviewPassedTx(t.ctx, t.tx, c.ID, latest, "acceptance")
}

func (t *requestTx) verifyTaskResultChecksGateTx(c domain.RequestCard, latest domain.CardResult) error {
	return verifyCardAcceptanceChecksPassedTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID, c.ID, latest, "acceptance")
}

func acceptTaskResultCardTx(t *requestTx, c *domain.RequestCard, in RequestInput) (domain.CardResult, domain.CardResultState, error) {
	latest, found, err := loadLatestCardResultTx(t.ctx, t.tx, t.RequestID, c.ID)
	if err != nil {
		return domain.CardResult{}, domain.CardResultState{}, err
	}
	if !found {
		return domain.CardResult{}, domain.CardResultState{}, domain.Conflict("card has no submitted candidate result")
	}
	if latest.DeliverableKind == domain.DeliverableKindGit && latest.HeadRevision != c.Revision {
		return domain.CardResult{}, domain.CardResultState{}, domain.Conflict("card revision does not match latest submitted result")
	}
	if err := t.verifyTaskResultAcceptanceGatesTx(*c, latest); err != nil {
		return domain.CardResult{}, domain.CardResultState{}, err
	}

	deliveryTarget := c.Spec.EffectiveDeliveryTarget()
	pubState := domain.CardPublicationStateNone
	if deliveryTarget == domain.DeliveryTargetMR {
		pol, err := loadRequestDeliveryPolicyTx(t.ctx, t.tx, t.RequestID, t.request.ProjectID)
		if err != nil {
			return domain.CardResult{}, domain.CardResultState{}, err
		}
		if pol.Effective.Allows(domain.DeliveryActionCreatePullRequest) {
			pubState = domain.CardPublicationStatePendingPublish
		} else {
			pubState = domain.CardPublicationStateAwaitingPublishApproval
		}
		c.State = "pull_request"
	} else {
		c.State = "done"
	}

	if _, err := t.tx.ExecContext(t.ctx, `INSERT INTO card_result_state(
 card_id,request_id,latest_result_version,accepted_result_version,accepted_at,accepted_by,accepted_reason,
 acceptance_state,delivery_target,publication_state,publication_ref,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,'',?)
ON CONFLICT(card_id) DO UPDATE SET
 latest_result_version=excluded.latest_result_version,
 accepted_result_version=excluded.accepted_result_version,
 accepted_at=excluded.accepted_at,
 accepted_by=excluded.accepted_by,
 accepted_reason=excluded.accepted_reason,
 acceptance_state=excluded.acceptance_state,
 delivery_target=excluded.delivery_target,
 publication_state=excluded.publication_state,
 updated_at=excluded.updated_at`,
		c.ID, t.RequestID, latest.ResultVersion, latest.ResultVersion, t.now, t.Actor, in.Reason,
		domain.CardAcceptanceStateAccepted, deliveryTarget, pubState, t.now,
	); err != nil {
		return domain.CardResult{}, domain.CardResultState{}, err
	}

	st := domain.CardResultState{
		CardID:                c.ID,
		LatestResultVersion:   latest.ResultVersion,
		AcceptedResultVersion: latest.ResultVersion,
		AcceptedAt:            t.now,
		AcceptedBy:            t.Actor,
		AcceptedReason:        in.Reason,
		AcceptanceState:       domain.CardAcceptanceStateAccepted,
		DeliveryTarget:        deliveryTarget,
		PublicationState:      pubState,
		UpdatedAt:             t.now,
	}

	ev := domain.RequestEvent{
		Kind:             domain.RequestEventCardResultAccepted,
		RequestID:        t.RequestID,
		ProjectID:        t.request.ProjectID,
		OccurredAt:       t.now,
		CardID:           c.ID,
		CardVersion:      c.Version,
		ResultVersion:    latest.ResultVersion,
		DeliverableKind:  latest.DeliverableKind,
		DeliveryTarget:   deliveryTarget,
		PublicationState: pubState,
		Revision:         latest.HeadRevision,
		ArtifactID:       latest.ArtifactID,
		ArtifactDigest:   latest.ArtifactDigest,
	}
	if err := insertRequestEventTx(t.ctx, t.tx, ev); err != nil {
		return domain.CardResult{}, domain.CardResultState{}, err
	}
	if c.State == "done" {
		if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
			Kind:           domain.RequestEventCardDone,
			RequestID:      t.RequestID,
			ProjectID:      t.request.ProjectID,
			OccurredAt:     t.now,
			CardID:         c.ID,
			CardVersion:    c.Version,
			Revision:       latest.HeadRevision,
			ArtifactID:     latest.ArtifactID,
			ArtifactDigest: latest.ArtifactDigest,
		}); err != nil {
			return domain.CardResult{}, domain.CardResultState{}, err
		}
	}
	return latest, st, nil
}

func updateTaskResultCardStateAfterReworkOrInvalidationTx(ctx context.Context, tx *sql.Tx, requestID, cardID, acceptanceState, now string) error {
	hasTbl, err := hasTable(ctx, tx, "card_result_state")
	if err != nil || !hasTbl {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE card_result_state
 SET accepted_result_version=0, accepted_at='', accepted_by='', accepted_reason='',
     acceptance_state=?, publication_state=?, publication_ref='', updated_at=?
 WHERE request_id=? AND card_id=?`,
		acceptanceState, domain.CardPublicationStateNone, now, requestID, cardID)
	return err
}

func cardDeliverySatisfiedForClose(c domain.RequestCard, st domain.CardResultState, hasState bool) bool {
	if !hasState || c.State != "done" || !c.HasValidTaskResultAcceptance() {
		return false
	}
	if st.AcceptanceState != domain.CardAcceptanceStateAccepted || st.AcceptedResultVersion < 1 || st.AcceptedResultVersion != st.LatestResultVersion {
		return false
	}
	if st.DeliveryTarget == domain.DeliveryTargetMR {
		return st.PublicationState == domain.CardPublicationStatePublished
	}
	return true
}

func computeRequestTaskProgressTx(ctx context.Context, tx *sql.Tx, requestID string) (*domain.RequestTaskProgress, error) {
	cards, err := loadAllRequestCardsTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	states, err := loadCardResultStatesByRequestTx(ctx, tx, requestID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]domain.RequestCard, len(cards))
	for _, c := range cards {
		byID[c.ID] = c
	}
	blockedSet := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `SELECT participant FROM acp_assignments WHERE request_id=? AND participant!='coordinator' AND phase='blocked'`, requestID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return nil, err
		}
		blockedSet[p] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	memo := make(map[string]bool, len(cards))
	visiting := make(map[string]bool, len(cards))
	prog := &domain.RequestTaskProgress{Total: len(cards)}
	for _, c := range cards {
		st, hasSt := states[c.ID]
		if cardDeliverySatisfiedForClose(c, st, hasSt) {
			prog.Completed++
			prog.AcceptedLocally++
			continue
		}
		prog.Remaining++
		if hasSt && st.AcceptanceState == domain.CardAcceptanceStateAccepted && st.AcceptedResultVersion > 0 {
			prog.AcceptedLocally++
			if st.DeliveryTarget == domain.DeliveryTargetMR && st.PublicationState != domain.CardPublicationStatePublished {
				prog.AwaitingPublication++
			}
			continue
		}
		if blockedSet[c.ID] {
			prog.Blocked++
			continue
		}
		depsReady := true
		for _, depID := range c.DependsOn {
			if !cardAcceptanceValidForProtocol(domain.RequestProtocolTaskResult, depID, byID, memo, visiting) {
				depsReady = false
				break
			}
		}
		if !depsReady {
			prog.WaitingOnDependencies++
			continue
		}
		if c.State != "planned" {
			prog.InProgress++
		}
	}
	return prog, nil
}

// CardDiffData bundles read-only metadata needed by app.RequestWorkspaces to
// render a per-card diff patch (scope=task or scope=chain) without holding any
// SQLite lock while executing Git.
type CardDiffData struct {
	Request             domain.Request
	Card                domain.RequestCard
	ProjectRoot         string
	RepoCommonDir       string
	RequestBaseRevision string
	AcceptedGitDepBase  string
	CardWorkspace       *RequestWorkspace
	LatestResult        *domain.CardResult
	AcceptedResult      *domain.CardResult
}

func populateCardDiffResultsTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, data *CardDiffData) error {
	if latest, hasLatest, err := loadLatestCardResultTx(ctx, tx, requestID, cardID); err != nil {
		return err
	} else if hasLatest {
		cp := latest
		data.LatestResult = &cp
	}
	if st, hasSt, err := loadCardResultStateTx(ctx, tx, cardID); err != nil {
		return err
	} else if hasSt && st.AcceptanceState == domain.CardAcceptanceStateAccepted &&
		st.AcceptedResultVersion > 0 && st.AcceptedResultVersion == st.LatestResultVersion {
		if acc, hasAcc, err := loadCardResultByVersionTx(ctx, tx, requestID, cardID, st.AcceptedResultVersion); err != nil {
			return err
		} else if hasAcc {
			cp := acc
			data.AcceptedResult = &cp
		}
	}
	return nil
}

func populateCardDiffWorkspacesTx(ctx context.Context, tx *sql.Tx, requestID, cardID string, data *CardDiffData) error {
	if pinnedBase, pinnedCommon, found, err := loadRequestPinnedBaseTx(ctx, tx, requestID); err != nil {
		return err
	} else if found {
		data.RequestBaseRevision = pinnedBase
		data.RepoCommonDir = pinnedCommon
	}
	if reqWS, hasReqWS, err := loadRequestWorkspace(ctx, tx, requestID); err != nil {
		return err
	} else if hasReqWS {
		if data.RequestBaseRevision == "" {
			data.RequestBaseRevision = reqWS.BaseRevision
		}
		if data.RepoCommonDir == "" {
			data.RepoCommonDir = reqWS.RepoCommonDir
		}
	}
	if cardWS, hasCardWS, err := loadCardWorkspace(ctx, tx, cardID); err != nil {
		return err
	} else if hasCardWS {
		cp := cardWS
		data.CardWorkspace = &cp
		if data.RepoCommonDir == "" {
			data.RepoCommonDir = cardWS.RepoCommonDir
		}
		if data.ProjectRoot == "" {
			data.ProjectRoot = cardWS.ProjectRoot
		}
	}
	return nil
}

// LoadCardDiffData loads read-only repository, workspace, and immutable result
// metadata for one task card.
func (s *Store) LoadCardDiffData(ctx context.Context, requestID, cardID string) (CardDiffData, error) {
	if !observerUUID(requestID) || !observerUUID(cardID) {
		return CardDiffData{}, domain.Invalid("canonical request and card UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CardDiffData{}, err
	}
	defer func() { _ = tx.Rollback() }()

	req, err := requestRecord[domain.Request](tx.QueryRowContext(ctx, "SELECT record FROM work_requests WHERE id=?", requestID))
	if err != nil {
		return CardDiffData{}, err
	}
	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", requestID, cardID))
	if err != nil {
		return CardDiffData{}, err
	}
	var projectRoot string
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(q.workspace, p.root_path)
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, requestID).Scan(&projectRoot); err != nil {
		return CardDiffData{}, err
	}
	data := CardDiffData{Request: req, Card: card, ProjectRoot: projectRoot}
	if err := populateCardDiffWorkspacesTx(ctx, tx, requestID, cardID, &data); err != nil {
		return CardDiffData{}, err
	}
	if err := populateCardDiffResultsTx(ctx, tx, requestID, cardID, &data); err != nil {
		return CardDiffData{}, err
	}
	if len(card.DependsOn) > 0 {
		depRevs, depErr := loadCardDepAcceptedGitRevsTx(ctx, tx, requestID, card.DependsOn)
		if depErr != nil {
			var domErr *domain.Error
			if !errors.As(depErr, &domErr) || domErr.Code != "conflict" {
				return CardDiffData{}, depErr
			}
		} else if len(depRevs) == 1 {
			data.AcceptedGitDepBase = depRevs[0]
		}
	}
	if err := tx.Commit(); err != nil {
		return CardDiffData{}, err
	}
	return data, nil
}

// ArtifactGitDepInput describes one accepted Git upstream dependency whose
// exact immutable commit tree should be exported into an isolated read-only
// snapshot for an artifact task turn inside a Git project.
type ArtifactGitDepInput struct {
	CardID        string
	ResultVersion int64
	HeadRevision  string
	Branch        string
	WorktreePath  string
}

// ArtifactDepInput describes one accepted artifact upstream dependency whose
// immutable content should be materialized read-only into an artifact task
// turn's isolated workspace.
type ArtifactDepInput struct {
	CardID            string
	ResultVersion     int64
	ArtifactID        string
	ArtifactMediaType string
	ArtifactDigest    string
	ArtifactContent   string
}

// ArtifactTurnInputs bundles the read-only Git repository metadata and exact
// accepted upstream Git and artifact deliverables for an artifact card turn.
type ArtifactTurnInputs struct {
	ProjectRoot   string
	RepoCommonDir string
	BaseRevision  string
	GitDeps       []ArtifactGitDepInput
	ArtifactDeps  []ArtifactDepInput
}

func loadAcceptedArtifactDepsTx(ctx context.Context, tx *sql.Tx, requestID string, dependsOn []string, repoCommonDir *string) ([]ArtifactGitDepInput, []ArtifactDepInput, error) {
	sortedDeps := slices.Clone(dependsOn)
	slices.Sort(sortedDeps)
	var gitDeps []ArtifactGitDepInput
	var artDeps []ArtifactDepInput
	for _, depID := range sortedDeps {
		depState, hasSt, err := loadCardResultStateTx(ctx, tx, depID)
		if err != nil {
			return nil, nil, err
		}
		if !hasSt || depState.AcceptanceState != domain.CardAcceptanceStateAccepted || depState.AcceptedResultVersion < 1 {
			continue
		}
		depRes, hasRes, err := loadCardResultByVersionTx(ctx, tx, requestID, depID, depState.AcceptedResultVersion)
		if err != nil {
			return nil, nil, err
		}
		if !hasRes {
			continue
		}
		if depRes.DeliverableKind == domain.DeliverableKindArtifact && depRes.ArtifactDigest != "" {
			artDeps = append(artDeps, ArtifactDepInput{
				CardID:            depID,
				ResultVersion:     depRes.ResultVersion,
				ArtifactID:        depRes.ArtifactID,
				ArtifactMediaType: depRes.ArtifactMediaType,
				ArtifactDigest:    depRes.ArtifactDigest,
				ArtifactContent:   depRes.ArtifactContent,
			})
			continue
		}
		if depRes.DeliverableKind != domain.DeliverableKindGit || depRes.HeadRevision == "" {
			continue
		}
		depInput := ArtifactGitDepInput{
			CardID:        depID,
			ResultVersion: depRes.ResultVersion,
			HeadRevision:  depRes.HeadRevision,
			Branch:        depRes.Branch,
		}
		if depWS, hasWS, wsErr := loadCardWorkspace(ctx, tx, depID); wsErr == nil && hasWS && depWS.State == RequestWorkspaceReady {
			depInput.WorktreePath = depWS.WorktreePath
			if *repoCommonDir == "" {
				*repoCommonDir = depWS.RepoCommonDir
			}
		}
		gitDeps = append(gitDeps, depInput)
	}
	return gitDeps, artDeps, nil
}

// LoadArtifactTurnInputs loads exact accepted Git upstream dependency commits
// and request base metadata for preparing an isolated artifact input snapshot.
func (s *Store) LoadArtifactTurnInputs(ctx context.Context, requestID, cardID string) (ArtifactTurnInputs, error) {
	if !observerUUID(requestID) || !observerUUID(cardID) {
		return ArtifactTurnInputs{}, domain.Invalid("canonical request and card UUIDs required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ArtifactTurnInputs{}, err
	}
	defer func() { _ = tx.Rollback() }()

	card, err := requestRecord[domain.RequestCard](tx.QueryRowContext(ctx, "SELECT record FROM request_cards WHERE request_id=? AND id=?", requestID, cardID))
	if err != nil {
		return ArtifactTurnInputs{}, err
	}
	var out ArtifactTurnInputs
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(q.workspace, p.root_path)
 FROM work_requests r
 JOIN projects p ON p.id=r.project_id
 LEFT JOIN acp_request_queue q ON q.request_id=r.id
 WHERE r.id=?`, requestID).Scan(&out.ProjectRoot); err != nil {
		return ArtifactTurnInputs{}, err
	}
	if pinnedBase, pinnedCommon, found, err := loadRequestPinnedBaseTx(ctx, tx, requestID); err != nil {
		return ArtifactTurnInputs{}, err
	} else if found {
		out.BaseRevision = pinnedBase
		out.RepoCommonDir = pinnedCommon
	}
	if reqWS, hasReqWS, err := loadRequestWorkspace(ctx, tx, requestID); err != nil {
		return ArtifactTurnInputs{}, err
	} else if hasReqWS {
		if out.BaseRevision == "" {
			out.BaseRevision = reqWS.BaseRevision
		}
		if out.RepoCommonDir == "" {
			out.RepoCommonDir = reqWS.RepoCommonDir
		}
	}
	out.GitDeps, out.ArtifactDeps, err = loadAcceptedArtifactDepsTx(ctx, tx, requestID, card.DependsOn, &out.RepoCommonDir)
	if err != nil {
		return ArtifactTurnInputs{}, err
	}
	if err := tx.Commit(); err != nil {
		return ArtifactTurnInputs{}, err
	}
	return out, nil
}
