package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
)

func (t *requestTx) requireSupportedProtocol() error {
	if !t.request.HasSupportedProtocol() {
		return domain.Conflict("unsupported request protocol version")
	}
	return nil
}

func (t *requestTx) requireReviewFlowCloseReady() error {
	if !t.request.UsesReviewFlow() {
		return nil
	}
	if err := t.requireReviewFlowCloseReadyBase(); err != nil {
		return err
	}
	if t.request.UsesTaskResult() {
		if activeRev, err := hasActiveCardReviewForRequestTx(t.ctx, t.tx, t.RequestID); err != nil {
			return err
		} else if activeRev {
			return domain.Conflict("card review is still in progress")
		}
		if hasTbl, err := hasTable(t.ctx, t.tx, "card_acceptance_runs"); err != nil {
			return err
		} else if hasTbl {
			var activeChk bool
			if err := t.tx.QueryRowContext(t.ctx, `SELECT EXISTS(SELECT 1 FROM card_acceptance_runs WHERE request_id=? AND state IN ('queued','running') AND superseded_by='')`, t.RequestID).Scan(&activeChk); err != nil {
				return err
			}
			if activeChk {
				return domain.Conflict("card acceptance checks are still in progress")
			}
		}
	}
	return nil
}

func (t *requestTx) requireReviewFlowCloseReadyBase() error {
	blocked, err := t.isRequestBlocked()
	if err != nil {
		return err
	}
	if blocked {
		return domain.Conflict("request is blocked pending owner recovery")
	}

	// A terminal request can neither dispatch a pending reply nor accept a
	// message from a developer already in a turn. Manual participants do not
	// consume directed flags, so only an ACP coordinator waits on idle ones.
	var developer string
	err = t.tx.QueryRowContext(t.ctx, `SELECT coalesce((
 SELECT participant FROM acp_assignments
 WHERE request_id=? AND participant!='coordinator'
  AND (phase IN ('setup','running') OR (? AND directed=1))
 ORDER BY rowid LIMIT 1), '')`, t.RequestID, t.Claim != "").Scan(&developer)
	if err != nil {
		return err
	}
	if developer != "" {
		return domain.Conflict("wait for developer turn before close: " + developer)
	}
	return nil
}

func moveNeedsWorkspaceVerification(req domain.Request, in RequestInput) bool {
	if req.UsesReviewFlow() && in.ReviewAction == domain.CardReviewActionRework {
		return false
	}
	return in.State != "planned" && in.State != "development"
}

func moveRequiresTip(req domain.Request, actor, fromState string, in RequestInput) bool {
	if req.UsesReviewFlow() {
		if in.ReviewAction == domain.CardReviewActionResubmit {
			return true
		}
		return in.ReviewAction == "" && fromState == "development" && in.State == "review"
	}
	return actor != domain.Coordinator && in.State == "review"
}

func (t *requestTx) validateReviewFlowMoveWithPolicy(c domain.RequestCard, in RequestInput, policy *ReviewPolicy) ([]domain.CardDependencyAcceptance, string, error) {
	if err := domain.CheckVersion(in.ExpectedVersion, c.Version); err != nil {
		return nil, "", err
	}
	if err := validateReviewFlowStageAndActionForProtocol(t.request.ProtocolVersion, c.State, in); err != nil {
		return nil, "", err
	}
	allowed := domain.CanPerformReviewFlowMove(c.State, in.State, in.ReviewAction)
	if t.request.UsesTaskResult() {
		allowed = domain.CanPerformTaskResultMove(c.State, in.State, in.ReviewAction)
	}
	if !allowed {
		return nil, "", domain.Conflict("card transition unavailable")
	}
	directBlockEventID := ""
	if t.request.IsDirectMode() && t.Actor == domain.RequestOwner {
		blkID, err := t.validateDirectOwnerReviewReworkTx(c, in, policy)
		if err != nil {
			return nil, "", err
		}
		directBlockEventID = blkID
	} else if err := t.validateReviewFlowRoleAndReason(c.State, in); err != nil {
		return nil, "", err
	}
	if c.InConsultation() {
		return nil, "", domain.Conflict("card requires coordinator approval after planning consultation")
	}
	if t.request.UsesTaskResult() {
		if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, c.ID); err != nil {
			return nil, "", err
		} else if stop != nil {
			return nil, "", domain.Conflict("card review is stopped after repeated findings; clear repeat stop via review-repeat-clear before moving card")
		}
	}
	if err := validateReviewFlowCardStatus(c, in); err != nil {
		return nil, "", err
	}
	if err := validateReviewFlowRevision(c, in); err != nil {
		return nil, "", err
	}
	if in.ReviewAction == domain.CardReviewActionRework {
		return nil, directBlockEventID, nil
	}
	deps, err := t.requireDependenciesAccepted(c.DependsOn)
	return deps, directBlockEventID, err
}

func validateReviewFlowStageAndActionForProtocol(protocolVersion, from string, in RequestInput) error {
	if !domain.CardStage(in.State) {
		return domain.Invalid("invalid card transition")
	}
	if in.ReviewAction != "" {
		if !domain.CardReviewAction(in.ReviewAction) {
			return domain.Invalid("invalid review action")
		}
		if domain.ProtocolUsesTaskResult(protocolVersion) &&
			in.ReviewAction == domain.CardReviewActionRework &&
			from == "done" && (in.State == "done" || in.State == "review") {
			return nil
		}
		if in.State != from {
			return domain.Invalid("review action state must match current card stage")
		}
		return nil
	}
	if in.State == from {
		return domain.Invalid("invalid card transition")
	}
	return nil
}

func (t *requestTx) validateReviewFlowRoleAndReason(from string, in RequestInput) error {
	if t.Actor == domain.Coordinator {
		allowed := domain.CanCoordinatorPerformReviewFlowMove(from, in.State, in.ReviewAction)
		if t.request.UsesTaskResult() {
			allowed = domain.CanCoordinatorPerformTaskResultMove(from, in.State, in.ReviewAction)
		}
		if !allowed {
			return requestDenied()
		}
		if !validResultText(in.Reason, 4096, true) {
			return domain.Invalid("coordinator intervention requires a reason")
		}
		return nil
	}
	if !domain.CanDeveloperPerformReviewFlowMove(from, in.State, in.ReviewAction) {
		return requestDenied()
	}
	if !validResultText(in.Reason, 4096, false) || !validResultText(in.Evidence, 8192, false) {
		return domain.Invalid("invalid reason or evidence")
	}
	return nil
}

func validateReviewFlowCardStatus(c domain.RequestCard, in RequestInput) error {
	switch in.ReviewAction {
	case domain.CardReviewActionAccept:
		switch c.ReviewStatus {
		case domain.CardReviewStatusPendingReview, domain.CardReviewStatusReverifyRequired:
			return nil
		case domain.CardReviewStatusAccepted:
			return domain.Conflict("card is already accepted")
		case domain.CardReviewStatusReworkRequested:
			return domain.Conflict("card requires developer resubmission")
		default:
			return domain.Conflict("card is not awaiting review")
		}
	case domain.CardReviewActionRework:
		switch c.ReviewStatus {
		case domain.CardReviewStatusPendingReview, domain.CardReviewStatusAccepted, domain.CardReviewStatusReverifyRequired:
			return nil
		case domain.CardReviewStatusReworkRequested:
			return domain.Conflict("card is already awaiting rework")
		default:
			return domain.Conflict("card is not awaiting review")
		}
	case domain.CardReviewActionResubmit:
		if c.ReviewStatus != domain.CardReviewStatusReworkRequested {
			return domain.Conflict("card is not awaiting rework")
		}
		return nil
	default:
		if domain.CardReviewStage(c.State) && c.ReviewStatus == domain.CardReviewStatusReworkRequested {
			return domain.Conflict("card requires developer resubmission")
		}
		return nil
	}
}

func validateTaskResultArtifactMove(c domain.RequestCard, in RequestInput) error {
	if in.Revision != "" {
		return domain.Invalid("artifact deliverable must not specify a git revision")
	}
	switch {
	case in.ReviewAction == domain.CardReviewActionRework || (in.ReviewAction == "" && in.State == "development"):
		if in.ArtifactContent != "" || in.ArtifactMediaType != "" {
			return domain.Invalid("artifact_content is only allowed on submission or resubmission")
		}
		return nil
	case in.ReviewAction == domain.CardReviewActionResubmit || (in.ReviewAction == "" && c.State == "development" && in.State == "review"):
		if !validResultText(in.ArtifactContent, maxCardArtifactBytes, true) {
			return domain.Invalid("non-empty UTF-8 artifact_content required (max 192 KiB)")
		}
		if !validResultText(in.Evidence, 8192, true) {
			return domain.Invalid("non-empty verification evidence required when submitting an artifact deliverable")
		}
		if _, err := normalizeArtifactMediaType(in.ArtifactMediaType); err != nil {
			return err
		}
		return nil
	default:
		if in.ArtifactContent != "" || in.ArtifactMediaType != "" {
			return domain.Invalid("artifact_content is only allowed on submission or resubmission")
		}
		return nil
	}
}

func validateReviewFlowRevision(c domain.RequestCard, in RequestInput) error {
	if c.Spec != nil && c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
		return validateTaskResultArtifactMove(c, in)
	}
	if in.ArtifactContent != "" || in.ArtifactMediaType != "" {
		return domain.Invalid("artifact_content is only supported for artifact deliverable cards")
	}
	switch {
	case in.ReviewAction == domain.CardReviewActionRework || (in.ReviewAction == "" && in.State == "development"):
		if in.Revision != "" {
			return domain.Invalid("invalid revision for card stage")
		}
		return nil
	case in.ReviewAction == domain.CardReviewActionResubmit || (in.ReviewAction == "" && c.State == "development" && in.State == "review"):
		if in.Revision == "" {
			return domain.Invalid("exact candidate revision required")
		}
		if !validRevision(in.Revision) {
			return domain.Invalid("invalid revision for card stage")
		}
		return nil
	default:
		if !validRevision(c.Revision) {
			return domain.Conflict("submitted card revision required")
		}
		if in.Revision != "" {
			if !validRevision(in.Revision) {
				return domain.Invalid("invalid revision for card stage")
			}
			if in.Revision != c.Revision {
				return domain.Conflict("card revision cannot be substituted")
			}
		}
		return nil
	}
}

func (t *requestTx) loadRequestCardsMap() (map[string]domain.RequestCard, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT record FROM request_cards WHERE request_id=? ORDER BY id", t.RequestID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cards := make(map[string]domain.RequestCard)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		cards[c.ID] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cards, nil
}

func cardAcceptanceValidForProtocol(protocolVersion, cardID string, cards map[string]domain.RequestCard, memo map[string]bool, visiting map[string]bool) bool {
	if valid, ok := memo[cardID]; ok {
		return valid
	}
	if visiting[cardID] {
		return false
	}
	c, ok := cards[cardID]
	if !ok {
		memo[cardID] = false
		return false
	}
	if domain.ProtocolUsesTaskResult(protocolVersion) {
		if !c.HasValidTaskResultAcceptance() {
			memo[cardID] = false
			return false
		}
		if (c.Spec == nil || c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindGit) && !validRevision(c.Revision) {
			memo[cardID] = false
			return false
		}
	} else if !c.HasValidAcceptance() || !validRevision(c.Revision) {
		memo[cardID] = false
		return false
	}
	if len(c.Acceptance.Dependencies) != len(c.DependsOn) {
		memo[cardID] = false
		return false
	}
	visiting[cardID] = true
	defer delete(visiting, cardID)

	pinned := make(map[string]domain.CardDependencyAcceptance, len(c.Acceptance.Dependencies))
	for _, d := range c.Acceptance.Dependencies {
		pinned[d.CardID] = d
	}
	for _, depID := range c.DependsOn {
		if !cardAcceptanceValidForProtocol(protocolVersion, depID, cards, memo, visiting) {
			memo[cardID] = false
			return false
		}
		dep := cards[depID]
		got, exists := pinned[depID]
		if !exists || got.Version != dep.Acceptance.Version || got.Revision != dep.Acceptance.Revision {
			memo[cardID] = false
			return false
		}
	}
	memo[cardID] = true
	return true
}

func (t *requestTx) requireDependenciesAccepted(dependsOn []string) ([]domain.CardDependencyAcceptance, error) {
	if len(dependsOn) == 0 {
		return nil, nil
	}
	cards, err := t.loadRequestCardsMap()
	if err != nil {
		return nil, err
	}
	sortedDeps := slices.Clone(dependsOn)
	slices.Sort(sortedDeps)
	memo := make(map[string]bool, len(cards))
	visiting := make(map[string]bool, len(cards))
	accepted := make([]domain.CardDependencyAcceptance, 0, len(sortedDeps))
	for _, depID := range sortedDeps {
		dep, ok := cards[depID]
		if !ok {
			return nil, &domain.Error{Code: "not_found", Message: "request resource not found"}
		}
		if !cardAcceptanceValidForProtocol(t.request.ProtocolVersion, depID, cards, memo, visiting) {
			return nil, domain.Conflict("unaccepted dependency")
		}
		accepted = append(accepted, domain.CardDependencyAcceptance{
			CardID:   dep.ID,
			Version:  dep.Acceptance.Version,
			Revision: dep.Acceptance.Revision,
		})
	}
	return accepted, nil
}

func (t *requestTx) planAcceptCandidateTipVerificationTx(target domain.RequestCard) (bool, []domain.VerifiedCard, error) {
	paused, mode, err := hasActiveReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil || !paused || mode != domain.ReviewPauseModeLocalRework {
		return false, nil, err
	}
	cards, err := loadAllRequestCardsTx(t.ctx, t.tx, t.RequestID)
	if err != nil || len(cards) == 0 {
		return false, nil, err
	}
	byID := make(map[string]domain.RequestCard, len(cards))
	for i := range cards {
		c := cards[i]
		if c.ID == target.ID {
			c.Version++
			c.ReviewStatus = domain.CardReviewStatusAccepted
			c.Acceptance = &domain.CardAcceptance{
				Version:  c.Version,
				Revision: c.Revision,
				Author:   t.Actor,
			}
			for _, depID := range c.DependsOn {
				for _, other := range cards {
					if other.ID == depID && other.Acceptance != nil {
						c.Acceptance.Dependencies = append(c.Acceptance.Dependencies, domain.CardDependencyAcceptance{
							CardID:   other.ID,
							Version:  other.Acceptance.Version,
							Revision: other.Acceptance.Revision,
						})
					}
				}
			}
		}
		byID[c.ID] = c
	}
	memo := make(map[string]bool, len(cards))
	visiting := make(map[string]bool, len(cards))
	projected := make([]domain.VerifiedCard, 0, len(cards))
	for _, c := range cards {
		cur := byID[c.ID]
		if !cardAcceptanceValidForProtocol(t.request.ProtocolVersion, cur.ID, byID, memo, visiting) {
			return false, nil, nil
		}
		projected = append(projected, domain.VerifiedCard{
			CardID:   cur.ID,
			Version:  cur.Version,
			Revision: cur.Revision,
		})
	}
	slices.SortFunc(projected, func(a, b domain.VerifiedCard) int {
		return strings.Compare(a.CardID, b.CardID)
	})
	return true, projected, nil
}

func (t *requestTx) rejectPausedReviewReworkTx(in RequestInput) error {
	if in.ReviewAction != domain.CardReviewActionRework {
		return nil
	}
	if t.request.UsesTaskResult() {
		pause, err := loadActiveCardReviewPauseTx(t.ctx, t.tx, t.CardID)
		if err != nil {
			return err
		}
		if pause != nil && pause.Mode == domain.ReviewPauseModePaused {
			return domain.Conflict("card review is paused; switch to local_rework or clear pause before requesting rework")
		}
		if stop, err := loadActiveCardReviewRepeatStopTx(t.ctx, t.tx, t.CardID); err != nil {
			return err
		} else if stop != nil {
			return domain.Conflict("card review is stopped after repeated findings; clear repeat stop via review-repeat-clear before requesting rework")
		}
		return nil
	}
	paused, mode, err := hasActiveReviewPauseTx(t.ctx, t.tx, t.RequestID)
	if err != nil {
		return err
	}
	if paused && mode == domain.ReviewPauseModePaused {
		return domain.Conflict("request review is paused; switch to local_rework or clear pause before requesting rework")
	}
	return nil
}

func (t *requestTx) applyMoveReviewFlowPostEffectsTx(c domain.RequestCard, in RequestInput, action string, wasAccepted bool, directBlockEventID string, guard *RequestCommitGuard, policy *ReviewPolicy) error {
	if in.ReviewAction == domain.CardReviewActionRework && wasAccepted {
		if err := t.invalidateDependentCardsTx(c.ID); err != nil {
			return err
		}
	}
	if t.request.IsDirectMode() && t.Actor == domain.RequestOwner && in.ReviewAction == domain.CardReviewActionRework {
		if err := t.releaseDirectReviewBlockForOwnerReworkTx(c.ID, directBlockEventID, in.Reason); err != nil {
			return err
		}
	}
	if action == domain.CardTransitionActionAccept && guard != nil && guard.VerifiedCandidateHead != "" && len(guard.ExpectedAcceptedCards) > 0 {
		return t.maybeEmitReviewCandidateReadyTx(guard.VerifiedCandidateHead, guard.ExpectedAcceptedCards, policy)
	}
	return nil
}

func (t *requestTx) applyTaskResultMoveEffectsTx(c *domain.RequestCard, in RequestInput, action string, policy *ReviewPolicy) (*domain.CardResultState, error) {
	if !t.request.UsesTaskResult() {
		return nil, nil
	}
	switch action {
	case domain.CardTransitionActionSubmit, domain.CardTransitionActionResubmit:
		if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindArtifact {
			if _, resErr := recordSubmittedArtifactCardResultTx(t, *c, in.ArtifactContent, in.ArtifactMediaType, in.Reason, in.Evidence); resErr != nil {
				return nil, resErr
			}
			return nil, nil
		}
		if c.Spec.EffectiveDeliverableKind() == domain.DeliverableKindGit {
			cardWS, hasCardWS, wsErr := loadCardWorkspace(t.ctx, t.tx, c.ID)
			if wsErr != nil {
				return nil, wsErr
			}
			if !hasCardWS || cardWS.State != RequestWorkspaceReady {
				return nil, domain.Conflict("card workspace is not ready")
			}
			createdRes, resErr := recordSubmittedGitCardResultTx(t, *c, cardWS, c.Revision, in.Reason, in.Evidence)
			if resErr != nil {
				return nil, resErr
			}
			if err := t.maybeEmitCardReviewCandidateReadyTx(*c, createdRes, policy); err != nil {
				return nil, err
			}
		}
	case domain.CardTransitionActionAccept:
		_, st, accErr := acceptTaskResultCardTx(t, c, in)
		if accErr != nil {
			return nil, accErr
		}
		return &st, nil
	case domain.CardTransitionActionRework:
		if c.State == "done" || c.State == "pull_request" {
			c.State = "review"
		}
		if err := updateTaskResultCardStateAfterReworkOrInvalidationTx(t.ctx, t.tx, t.RequestID, c.ID, domain.CardAcceptanceStateReworkRequested, t.now); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (t *requestTx) attachTaskResultCardProjectionsTx(c *domain.RequestCard, updatedResultState *domain.CardResultState) {
	if !t.request.UsesTaskResult() {
		return
	}
	if cardWS, hasCardWS, wsErr := loadCardWorkspace(t.ctx, t.tx, c.ID); wsErr == nil && hasCardWS {
		c.Workspace = domainRequestWorkspace(cardWS, true)
	}
	if updatedResultState != nil {
		c.ResultState = updatedResultState
		return
	}
	if st, hasSt, stErr := loadCardResultStateTx(t.ctx, t.tx, c.ID); stErr == nil && hasSt {
		cp := st
		c.ResultState = &cp
	}
}

func (t *requestTx) moveReviewFlow(c domain.RequestCard, in RequestInput, guard *RequestCommitGuard) (domain.RequestCard, error) {
	var policy *ReviewPolicy
	if guard != nil {
		policy = guard.ReviewPolicy
	}
	if err := t.rejectPausedReviewReworkTx(in); err != nil {
		return domain.RequestCard{}, err
	}
	deps, directBlockEventID, err := t.validateReviewFlowMoveWithPolicy(c, in, policy)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if err := checkMoveCommitRevisionGuard(c, in, guard); err != nil {
		return domain.RequestCard{}, err
	}
	oldState := c.State
	wasAccepted := c.HasValidAcceptance()
	if t.request.UsesTaskResult() {
		wasAccepted = c.HasValidTaskResultAcceptance()
	}
	if in.ReviewAction == domain.CardReviewActionRework {
		if err := t.checkReworkAndDependentFencesTx(c.ID, wasAccepted); err != nil {
			return domain.RequestCard{}, err
		}
	}
	validatedCauseLink, err := validateCoordinatorReworkCauseLinkTx(t.ctx, t.tx, t.request, t.Actor, c.ID, in.ReviewAction, in.CauseLink)
	if err != nil {
		return domain.RequestCard{}, err
	}
	action := applyReviewFlowMutation(&c, in, t.Actor, t.now, deps)

	updatedResultState, err := t.applyTaskResultMoveEffectsTx(&c, in, action, policy)
	if err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.saveReviewFlowMove(c, action); err != nil {
		return domain.RequestCard{}, err
	}
	if err := insertCardReworkCauseLinkTx(t.ctx, t.tx, t.RequestID, c.ID, c.Version, validatedCauseLink, t.now); err != nil {
		return domain.RequestCard{}, err
	}
	change := domain.CardTransition{
		RequestID: t.RequestID,
		CardID:    c.ID,
		From:      oldState,
		To:        c.State,
		Action:    action,
		Revision:  c.Revision,
		Version:   c.Version,
		Author:    t.Actor,
		Reason:    in.Reason,
		CreatedAt: t.now,
	}
	if err := t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, c.ID); err != nil {
		return domain.RequestCard{}, err
	}
	if err := t.applyMoveReviewFlowPostEffectsTx(c, in, action, wasAccepted, directBlockEventID, guard, policy); err != nil {
		return domain.RequestCard{}, err
	}
	t.attachTaskResultCardProjectionsTx(&c, updatedResultState)
	return c, nil
}

// The queue turn advances on every claim, independently of wall-clock time.
// Keep its number private to the stored acceptance, never in the API, receipt
// or transition. A stage advance preserves it; revocation removes it with
// the acceptance. This also distinguishes a surviving acceptance made by
// this coordinator turn from one made by an earlier turn.
func (t *requestTx) saveReviewFlowMove(c domain.RequestCard, action string) error {
	if c.Acceptance == nil {
		return t.write("UPDATE request_cards SET record=? WHERE id=?", c, c.ID)
	}
	if action == domain.CardTransitionActionAccept {
		return t.write(`UPDATE request_cards SET record=json_set(?, '$.acceptance._turn',
 (SELECT last_turn FROM acp_request_queue WHERE request_id=?)) WHERE id=?`, c, t.RequestID, c.ID)
	}
	return t.write(`UPDATE request_cards SET record=json_set(?, '$.acceptance._turn',
 json_extract(record,'$.acceptance._turn')) WHERE id=?`, c, c.ID)
}

func checkMoveCommitRevisionGuard(c domain.RequestCard, in RequestInput, guard *RequestCommitGuard) error {
	if guard == nil || guard.ExpectedMoveRevision == "" {
		return nil
	}
	effective := in.Revision
	if effective == "" {
		effective = c.Revision
	}
	if effective != guard.ExpectedMoveRevision {
		return domain.Conflict("card revision changed during verification")
	}
	return nil
}

func applyReviewFlowMutation(
	c *domain.RequestCard,
	in RequestInput,
	actor, now string,
	deps []domain.CardDependencyAcceptance,
) string {
	switch in.ReviewAction {
	case domain.CardReviewActionAccept:
		c.Version++
		c.ReviewStatus = domain.CardReviewStatusAccepted
		c.Acceptance = &domain.CardAcceptance{
			Version:      c.Version,
			Revision:     c.Revision,
			Author:       actor,
			Reason:       in.Reason,
			AcceptedAt:   now,
			Dependencies: deps,
		}
		return domain.CardTransitionActionAccept
	case domain.CardReviewActionRework:
		c.Version++
		c.ReviewStatus = domain.CardReviewStatusReworkRequested
		c.Revision = ""
		c.Acceptance = nil
		return domain.CardTransitionActionRework
	case domain.CardReviewActionResubmit:
		c.Version++
		if c.ReviewRound < 1 {
			c.ReviewRound = 1
		}
		c.ReviewRound++
		c.ReviewStatus = domain.CardReviewStatusPendingReview
		c.Revision = in.Revision
		c.Acceptance = nil
		return domain.CardTransitionActionResubmit
	default:
		oldState := c.State
		c.State = in.State
		c.Version++
		switch {
		case c.State == "development":
			c.Revision = ""
			return domain.CardTransitionActionStart
		case oldState == "development" && c.State == "review":
			c.Revision = in.Revision
			c.ReviewStatus = domain.CardReviewStatusPendingReview
			c.ReviewRound = 1
			c.Acceptance = nil
			return domain.CardTransitionActionSubmit
		default:
			return domain.CardTransitionActionStageAdvance
		}
	}
}

func (t *requestTx) checkDependentCardReworkFenceTx(id string) error {
	if t.request.UsesTaskResult() {
		if err := t.checkCardActiveWorkflowFencesTx(id); err != nil {
			return domain.Conflict("dependent card has active workflow work in progress; wait before invalidating upstream: " + err.Error())
		}
		if unresolved, err := hasUnresolvedCardDeliveryTx(t.ctx, t.tx, id); err != nil {
			return err
		} else if unresolved {
			return domain.Conflict("dependent card has an active or unresolved external delivery; resolve it before invalidating upstream")
		}
		return nil
	}
	if open, err := hasOpenCandidateCommitIntentForCardTx(t.ctx, t.tx, t.RequestID, id); err != nil {
		return err
	} else if open {
		return domain.Conflict("dependent card has an open candidate commit submission pending finalization")
	}
	return nil
}

func (t *requestTx) checkReworkAndDependentFencesTx(rootCardID string, wasAccepted bool) error {
	if open, err := hasOpenCandidateCommitIntentForCardTx(t.ctx, t.tx, t.RequestID, rootCardID); err != nil {
		return err
	} else if open {
		return domain.Conflict("card has an open candidate commit submission pending finalization")
	}
	if t.request.UsesTaskResult() {
		if unresolved, err := hasUnresolvedCardDeliveryTx(t.ctx, t.tx, rootCardID); err != nil {
			return err
		} else if unresolved {
			return domain.Conflict("card has an active or unresolved external delivery; resolve it before requesting rework")
		}
	}
	if !wasAccepted {
		return nil
	}
	cards, err := t.loadRequestCardsMap()
	if err != nil {
		return err
	}
	dependents := make(map[string][]string, len(cards))
	for id, card := range cards {
		for _, depID := range card.DependsOn {
			dependents[depID] = append(dependents[depID], id)
		}
	}
	visited := map[string]bool{rootCardID: true}
	queue := append([]string{}, dependents[rootCardID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if visited[id] {
			continue
		}
		visited[id] = true
		queue = append(queue, dependents[id]...)
		card := cards[id]
		if card.State == "planned" || (card.State == "done" && !t.request.UsesTaskResult()) {
			continue
		}
		if err := t.checkDependentCardReworkFenceTx(id); err != nil {
			return err
		}
	}
	return nil
}

func (t *requestTx) markDependentResultStateReverifyTx(cardID string) error {
	if !t.request.UsesTaskResult() {
		return nil
	}
	st, hasSt, stErr := loadCardResultStateTx(t.ctx, t.tx, cardID)
	if stErr != nil || !hasSt || st.LatestResultVersion == 0 {
		return stErr
	}
	return updateTaskResultCardStateAfterReworkOrInvalidationTx(t.ctx, t.tx, t.RequestID, cardID, domain.CardAcceptanceStateReverifyRequired, t.now)
}

func (t *requestTx) invalidateDependentCardsTx(rootCardID string) error {
	cards, err := t.loadRequestCardsMap()
	if err != nil {
		return err
	}
	dependents := make(map[string][]string, len(cards))
	for id, card := range cards {
		for _, depID := range card.DependsOn {
			dependents[depID] = append(dependents[depID], id)
		}
	}
	for depID := range dependents {
		slices.Sort(dependents[depID])
	}

	reason := formatDependencyInvalidationReason(rootCardID)
	visited := map[string]bool{rootCardID: true}
	queue := append([]string{}, dependents[rootCardID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if visited[id] {
			continue
		}
		visited[id] = true
		queue = append(queue, dependents[id]...)

		card := cards[id]
		if card.State == "planned" || (card.State == "done" && !t.request.UsesTaskResult()) {
			continue
		}
		oldDepState := card.State
		card.Version++
		card.Acceptance = nil
		if t.request.UsesTaskResult() && (card.State == "done" || card.State == "pull_request") {
			card.State = "review"
		}
		if domain.CardReviewStage(card.State) && card.ReviewStatus != domain.CardReviewStatusReworkRequested {
			card.ReviewStatus = domain.CardReviewStatusReverifyRequired
		}
		if err := t.write("UPDATE request_cards SET record=? WHERE id=?", card, card.ID); err != nil {
			return err
		}
		if err := t.markDependentResultStateReverifyTx(card.ID); err != nil {
			return err
		}
		change := domain.CardTransition{
			RequestID: t.RequestID,
			CardID:    card.ID,
			From:      oldDepState,
			To:        card.State,
			Action:    domain.CardTransitionActionDependencyInvalidated,
			Revision:  card.Revision,
			Version:   card.Version,
			Author:    t.Actor,
			Reason:    reason,
			CreatedAt: t.now,
		}
		if err := t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, card.ID); err != nil {
			return err
		}
	}
	return nil
}

func evaluateTaskResultReadyCardsTx(ctx context.Context, tx *sql.Tx, requestID string, rawCards []domain.RequestCard) ([]domain.VerifiedCard, []string, bool, error) {
	states, err := loadCardResultStatesByRequestTx(ctx, tx, requestID)
	if err != nil {
		return nil, nil, false, err
	}
	cards := make([]domain.VerifiedCard, 0, len(rawCards))
	titles := make([]string, 0, len(rawCards))
	byID := make(map[string]domain.RequestCard, len(rawCards))
	for _, c := range rawCards {
		byID[c.ID] = c
		cards = append(cards, domain.VerifiedCard{CardID: c.ID, Version: c.Version, Revision: c.Revision})
		titles = append(titles, c.Title)
	}
	if len(rawCards) == 0 {
		return cards, titles, false, nil
	}
	memo := make(map[string]bool, len(rawCards))
	visiting := make(map[string]bool, len(rawCards))
	for _, c := range rawCards {
		st, hasSt := states[c.ID]
		if !cardDeliverySatisfiedForClose(c, st, hasSt) || !cardAcceptanceValidForProtocol(domain.RequestProtocolTaskResult, c.ID, byID, memo, visiting) {
			return cards, titles, false, nil
		}
	}
	return cards, titles, true, nil
}

func loadReadyCandidateCardsTx(ctx context.Context, tx *sql.Tx, requestID, protocolVersion string) ([]domain.VerifiedCard, []string, bool, error) {
	if !domain.SupportedRequestProtocol(protocolVersion) {
		return nil, nil, false, domain.Conflict("unsupported request protocol version")
	}
	rows, err := tx.QueryContext(ctx, "SELECT record FROM request_cards WHERE request_id=? ORDER BY id", requestID)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = rows.Close() }()

	var rawCards []domain.RequestCard
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, false, err
		}
		var c domain.RequestCard
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, nil, false, err
		}
		rawCards = append(rawCards, c)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}

	if domain.ProtocolUsesTaskResult(protocolVersion) {
		return evaluateTaskResultReadyCardsTx(ctx, tx, requestID, rawCards)
	}
	cards := make([]domain.VerifiedCard, 0, len(rawCards))
	titles := make([]string, 0, len(rawCards))
	if protocolVersion == domain.RequestProtocolReviewFlow {
		byID := make(map[string]domain.RequestCard, len(rawCards))
		for _, c := range rawCards {
			byID[c.ID] = c
			cards = append(cards, domain.VerifiedCard{CardID: c.ID, Version: c.Version, Revision: c.Revision})
			titles = append(titles, c.Title)
		}
		if len(rawCards) == 0 {
			return cards, titles, false, nil
		}
		memo := make(map[string]bool, len(rawCards))
		visiting := make(map[string]bool, len(rawCards))
		for _, c := range rawCards {
			if !cardAcceptanceValidForProtocol(protocolVersion, c.ID, byID, memo, visiting) {
				return cards, titles, false, nil
			}
		}
		return cards, titles, true, nil
	}

	allDone := len(rawCards) > 0
	for _, c := range rawCards {
		if c.State != "done" {
			allDone = false
		}
		cards = append(cards, domain.VerifiedCard{CardID: c.ID, Version: c.Version, Revision: c.Revision})
		titles = append(titles, c.Title)
	}
	return cards, titles, allDone, nil
}

func (t *requestTx) closeReviewFlowCards(cards []domain.VerifiedCard, summary string) error {
	reason := truncateUTF8Bytes(summary, 4096)
	for _, vc := range cards {
		c, err := t.card(vc.CardID)
		if err != nil {
			return err
		}
		if c.Version != vc.Version || c.Revision != vc.Revision {
			return domain.Conflict("request cards changed during close")
		}
		oldState := c.State
		c.State = "done"
		c.Version++
		if err := t.write("UPDATE request_cards SET record=? WHERE id=?", c, c.ID); err != nil {
			return err
		}
		change := domain.CardTransition{
			RequestID: t.RequestID,
			CardID:    c.ID,
			From:      oldState,
			To:        "done",
			Action:    domain.CardTransitionActionCloseDone,
			Revision:  c.Revision,
			Version:   c.Version,
			Author:    t.Actor,
			Reason:    reason,
			CreatedAt: t.now,
		}
		if err := t.write("INSERT INTO request_transitions(record,request_id,card_id) VALUES(?,?,?)", change, t.RequestID, c.ID); err != nil {
			return err
		}
		if err := insertRequestEventTx(t.ctx, t.tx, domain.RequestEvent{
			Kind:        domain.RequestEventCardDone,
			RequestID:   t.RequestID,
			ProjectID:   t.request.ProjectID,
			OccurredAt:  t.now,
			CardID:      c.ID,
			CardVersion: c.Version,
			Revision:    c.Revision,
		}); err != nil {
			return err
		}
	}
	return nil
}

func formatDependencyInvalidationReason(rootCardID string) string {
	return truncateUTF8Bytes(fmt.Sprintf("dependency %s reworked", rootCardID), 4096)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
