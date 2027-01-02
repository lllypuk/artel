package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
)

// ProjectMetrics computes live monitoring and period-bounded historical metrics
// for a single project from SQLite records.
func (s *Store) ProjectMetrics(ctx context.Context, q ProjectMetricsQuery) (ProjectMetricsReport, error) {
	if !observerUUID(q.ProjectID) {
		return ProjectMetricsReport{}, domain.Invalid("canonical project UUID required")
	}
	if err := validatePeriodBounds(q.Period); err != nil {
		return ProjectMetricsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return ProjectMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	ds, err := loadMetricsDataset(ctx, tx, q.ProjectID, "")
	if err != nil {
		return ProjectMetricsReport{}, err
	}
	// Resolve the default observation time after tx acquires SQLite and pins its read snapshot.
	w := resolveWindow(q.Period)
	proj := ds.projects[q.ProjectID]
	timelines := buildTimelines(ds, w.asOf)
	live := buildLiveMetrics(ds, timelines, w.asOf, "")
	flow := buildProjectFlow(ds, timelines, w)
	effort := buildRoleEffort(ds.turns, w)
	waits := buildProjectWaits(ds, w)
	decisionDelivery := buildDecisionDelivery(ds, "", w)
	quality := buildQuality(ds, timelines, w)
	autonomy := buildProjectAutonomy(ds, w)
	reliability := buildReliability(ds.turns, w)
	usage := buildUsage(ds.turns, w)
	operations, err := buildWorkflowOperationsTx(ctx, tx, ds, "", w)
	if err != nil {
		return ProjectMetricsReport{}, err
	}
	agents := buildAgentGroups(ds.turns, w)

	return ProjectMetricsReport{
		ProjectID:        proj.ID,
		Archived:         proj.Archived,
		Window:           w.wire(),
		Live:             live,
		Flow:             flow,
		Effort:           effort,
		Waits:            waits,
		DecisionDelivery: decisionDelivery,
		Quality:          quality,
		Autonomy:         autonomy,
		Reliability:      reliability,
		Usage:            usage,
		Operations:       operations,
		Agents:           agents,
	}, nil
}

// RequestMetrics computes live monitoring, flow, waits, quality, autonomy,
// reliability, usage, and per-card/per-agent breakdowns for one work request.
func (s *Store) RequestMetrics(ctx context.Context, q RequestMetricsQuery) (RequestMetricsReport, error) {
	if !observerUUID(q.RequestID) {
		return RequestMetricsReport{}, domain.Invalid("canonical request UUID required")
	}
	if err := validatePeriodBounds(q.Period); err != nil {
		return RequestMetricsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RequestMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	ds, err := loadMetricsDataset(ctx, tx, "", q.RequestID)
	if err != nil {
		return RequestMetricsReport{}, err
	}
	w := resolveWindow(q.Period)
	req := ds.requestByID[q.RequestID]
	externalCompletion, err := loadRequestExternalCompletionTx(ctx, tx, req.ID, w)
	if err != nil {
		return RequestMetricsReport{}, err
	}
	timelines := buildTimelines(ds, w.asOf)
	live := buildLiveMetrics(ds, timelines, w.asOf, "")
	flow := buildRequestFlow(req, ds, timelines, w)
	effort := buildRoleEffort(ds.turns, w)
	waits, _ := buildRequestWaits(req, ds, w)
	decisionDelivery := buildDecisionDelivery(ds, req.ID, w)
	quality := buildQuality(ds, timelines, w)
	autonomy := buildRequestAutonomy(req, ds, w)
	reliability := buildReliability(ds.turns, w)
	usage := buildUsage(ds.turns, w)
	operations, err := buildWorkflowOperationsTx(ctx, tx, ds, req.ID, w)
	if err != nil {
		return RequestMetricsReport{}, err
	}
	cards := buildRequestCardSummaries(ds, timelines, w)
	agents := buildAgentGroups(ds.turns, w)

	return RequestMetricsReport{
		ProjectID:          req.ProjectID,
		RequestID:          req.ID,
		Window:             w.wire(),
		Live:               live,
		Flow:               flow,
		Effort:             effort,
		Waits:              waits,
		DecisionDelivery:   decisionDelivery,
		Quality:            quality,
		Autonomy:           autonomy,
		ExternalCompletion: externalCompletion,
		Reliability:        reliability,
		Usage:              usage,
		Operations:         operations,
		Cards:              cards,
		Agents:             agents,
	}, nil
}

// CardMetrics computes live monitoring, stage/queue/dependency durations,
// developer effort, quality, and request context for a single card.
func (s *Store) CardMetrics(ctx context.Context, q CardMetricsQuery) (CardMetricsReport, error) {
	if !observerUUID(q.CardID) {
		return CardMetricsReport{}, domain.Invalid("canonical card UUID required")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return CardMetricsReport{}, domain.Invalid("canonical request UUID required")
	}
	if err := validatePeriodBounds(q.Period); err != nil {
		return CardMetricsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return CardMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	reqID, err := resolveCardRequestID(ctx, tx, q.CardID)
	if err != nil {
		return CardMetricsReport{}, err
	}
	if q.RequestID != "" && reqID != q.RequestID {
		return CardMetricsReport{}, &domain.Error{Code: "not_found", Message: "card not found"}
	}
	ds, err := loadMetricsDataset(ctx, tx, "", reqID)
	if err != nil {
		return CardMetricsReport{}, err
	}
	w := resolveWindow(q.Period)
	req := ds.requestByID[reqID]
	card := ds.cardByID[q.CardID]
	timelines := buildTimelines(ds, w.asOf)
	cardTurns := filterTurnsByCard(ds.turns, card.ID)

	live := buildLiveMetrics(ds, timelines, w.asOf, card.ID)
	flow := buildCardFlow(card, timelines, w)
	devEffort := buildEffortMetric(cardTurns, w)
	devBlockedMS, devUnknownBlocks := buildParticipantBlockedMS(req.ID, card.ID, ds, w)
	reqWaits, _ := buildRequestWaits(req, ds, w)
	quality := buildCardQuality(timelines[card.ID], w)
	autonomy := buildCardAutonomy(req.ID, card.ID, ds, w)
	reliability := buildReliability(cardTurns, w)
	usage := buildUsage(cardTurns, w)
	agents := buildAgentGroups(cardTurns, w)

	return CardMetricsReport{
		ProjectID:                      req.ProjectID,
		RequestID:                      req.ID,
		CardID:                         card.ID,
		Window:                         w.wire(),
		Live:                           live,
		Flow:                           flow,
		DeveloperEffort:                devEffort,
		DeveloperBlockedMS:             devBlockedMS,
		DeveloperUnknownBlockIntervals: devUnknownBlocks,
		RequestWaitsContext:            reqWaits,
		Quality:                        quality,
		Autonomy:                       autonomy,
		Reliability:                    reliability,
		Usage:                          usage,
		Agents:                         agents,
	}, nil
}

// AgentMetrics aggregates effort, reliability, and reported usage grouped by
// role, adapter, profile key, configured model, and level.
func (s *Store) AgentMetrics(ctx context.Context, q AgentMetricsQuery) (AgentMetricsReport, error) {
	if err := validateAgentQuery(q); err != nil {
		return AgentMetricsReport{}, err
	}
	if err := validatePeriodBounds(q.Period); err != nil {
		return AgentMetricsReport{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AgentMetricsReport{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if err := verifyAgentQueryRefs(ctx, tx, q); err != nil {
		return AgentMetricsReport{}, err
	}
	turns, err := loadTurnsForScope(ctx, tx, q.ProjectID, q.RequestID)
	if err != nil {
		return AgentMetricsReport{}, err
	}
	w := resolveWindow(q.Period)
	filtered := filterAgentTurns(turns, q)
	totals := AgentTotals{
		Effort:      buildEffortMetric(filtered, w),
		Reliability: buildReliability(filtered, w),
		Usage:       buildUsage(filtered, w),
	}
	groups := buildAgentGroups(filtered, w)
	return AgentMetricsReport{
		Window: w.wire(),
		Totals: totals,
		Groups: groups,
	}, nil
}

func validMetricsFilterValue(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 256 || !utf8.ValidString(s) {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return false
		}
	}
	return true
}

func validateAgentQuery(q AgentMetricsQuery) error {
	if q.ProjectID != "" && !observerUUID(q.ProjectID) {
		return domain.Invalid("canonical project UUID required")
	}
	if q.RequestID != "" && !observerUUID(q.RequestID) {
		return domain.Invalid("canonical request UUID required")
	}
	if q.CardID != "" && !observerUUID(q.CardID) {
		return domain.Invalid("canonical card UUID required")
	}
	switch q.Role {
	case "", domain.Coordinator, "developer":
	default:
		return domain.Invalid("invalid agent role filter")
	}
	switch q.Adapter {
	case "", "codex", "agy", "pi", "claude", "unknown":
	default:
		return domain.Invalid("invalid adapter filter")
	}
	if !validMetricsFilterValue(q.ProfileKey) {
		return domain.Invalid("invalid profile_key filter")
	}
	if !validMetricsFilterValue(q.Model) {
		return domain.Invalid("invalid model filter")
	}
	return nil
}

func verifyAgentQueryRefs(ctx context.Context, tx *sql.Tx, q AgentMetricsQuery) error {
	if q.ProjectID != "" {
		if _, err := loadProjectRow(ctx, tx, q.ProjectID); err != nil {
			return err
		}
	}
	if q.RequestID != "" {
		var projID string
		err := tx.QueryRowContext(ctx, "SELECT project_id FROM work_requests WHERE id=?", q.RequestID).Scan(&projID)
		if errors.Is(err, sql.ErrNoRows) {
			return &domain.Error{Code: "not_found", Message: "request not found"}
		}
		if err != nil {
			return err
		}
		if q.ProjectID != "" && projID != q.ProjectID {
			return &domain.Error{Code: "not_found", Message: "request not found"}
		}
	}
	if q.CardID != "" {
		var reqID, projID string
		err := tx.QueryRowContext(ctx, `SELECT c.request_id, r.project_id
 FROM request_cards c JOIN work_requests r ON r.id=c.request_id WHERE c.id=?`, q.CardID).Scan(&reqID, &projID)
		if errors.Is(err, sql.ErrNoRows) {
			return &domain.Error{Code: "not_found", Message: "card not found"}
		}
		if err != nil {
			return err
		}
		if (q.RequestID != "" && reqID != q.RequestID) || (q.ProjectID != "" && projID != q.ProjectID) {
			return &domain.Error{Code: "not_found", Message: "card not found"}
		}
	}
	return nil
}

func filterTurnsByCard(turns []loadedTurn, cardID string) []loadedTurn {
	var out []loadedTurn
	for _, t := range turns {
		if t.CardID != nil && *t.CardID == cardID {
			out = append(out, t)
		}
	}
	return out
}

func filterAgentTurns(turns []loadedTurn, q AgentMetricsQuery) []loadedTurn {
	var out []loadedTurn
	for _, t := range turns {
		if q.CardID != "" && (t.CardID == nil || *t.CardID != q.CardID) {
			continue
		}
		if q.Role != "" && t.Role != q.Role {
			continue
		}
		if !matchOptionalFilter(t.Adapter, q.Adapter) {
			continue
		}
		if !matchOptionalFilter(t.ProfileKey, q.ProfileKey) {
			continue
		}
		if !matchOptionalFilter(t.ConfiguredModel, q.Model) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func matchOptionalFilter(val *string, want string) bool {
	if want == "" {
		return true
	}
	if want == "unknown" {
		return val == nil
	}
	return val != nil && *val == want
}

func buildTimelines(ds metricsDataset, asOf time.Time) map[string]cardTimeline {
	out := make(map[string]cardTimeline, len(ds.cards))
	for _, c := range ds.cards {
		req := ds.requestByID[c.RequestID]
		timeline := buildCardTimeline(c, req.ProtocolVersion, ds.transitions[c.ID], req.externalClosureHorizon(asOf))
		timeline.externalClosedAt = req.terminalNonDoneAt()
		out[c.ID] = timeline
	}
	return out
}

func buildLiveMetrics(ds metricsDataset, timelines map[string]cardTimeline, asOf time.Time, cardOnly string) LiveMetrics {
	live := LiveMetrics{
		Running:           []LiveRunningItem{},
		Queued:            []LiveQueuedItem{},
		WaitingForOwner:   []LiveOwnerWaitItem{},
		Blocked:           []LiveBlockedItem{},
		DependencyWaiting: []LiveDependencyWaitItem{},
	}
	blockers := indexLiveRequestBlockers(ds, asOf)
	turnIndex := indexTurnsByAssignment(ds.turns)

	for _, a := range ds.assignments {
		if cardOnly != "" && a.Participant != cardOnly {
			continue
		}
		req, ok := ds.requestByID[a.RequestID]
		if !ok || req.State == domain.RequestClosedExternal || req.State == domain.RequestPlanRejected {
			continue
		}
		switch a.Phase {
		case "setup", "running":
			live.Running = append(live.Running, buildLiveRunningItem(a, req, ds, turnIndex, asOf))
		case "blocked":
			live.Blocked = append(live.Blocked, buildLiveBlockedItem(a, req, ds, turnIndex, asOf))
		case "idle":
			if item, ok := buildLiveQueuedItem(a, req, ds, timelines, turnIndex, blockers, asOf); ok {
				live.Queued = append(live.Queued, item)
			}
		}
	}
	live.WaitingForOwner = buildLiveOwnerWaits(ds, asOf)
	live.DependencyWaiting = buildLiveDepWaits(ds, asOf, cardOnly)
	live.Counts = buildLiveCounts(ds, timelines, live, asOf, cardOnly)
	return live
}

type assignmentTurnIndex struct {
	openByClaim map[string]loadedTurn
	byAssign    map[string][]loadedTurn
}

func indexTurnsByAssignment(turns []loadedTurn) assignmentTurnIndex {
	idx := assignmentTurnIndex{
		openByClaim: make(map[string]loadedTurn),
		byAssign:    make(map[string][]loadedTurn),
	}
	for _, t := range turns {
		if t.Status == "open" {
			idx.openByClaim[t.ClaimID] = t
		}
		k := t.RequestID + "\x00" + t.Participant
		idx.byAssign[k] = append(idx.byAssign[k], t)
	}
	return idx
}

type liveRequestBlockers struct {
	reqBlocked  map[string]bool
	cardBlocked map[string]bool
	openDecs    map[string]int
}

func indexLiveRequestBlockers(ds metricsDataset, asOf time.Time) liveRequestBlockers {
	out := liveRequestBlockers{
		reqBlocked:  make(map[string]bool),
		cardBlocked: make(map[string]bool),
		openDecs:    make(map[string]int),
	}
	for _, a := range ds.assignments {
		if a.Phase != "blocked" {
			continue
		}
		req := ds.requestByID[a.RequestID]
		if req.UsesTaskResult() && a.Participant != domain.Coordinator {
			out.cardBlocked[a.Participant] = true
		} else {
			out.reqBlocked[a.RequestID] = true
		}
	}
	// Request-level pending/running reviews or acceptance checks exclude the whole
	// request; card-level reviews/checks in task_result_v1 exclude ONLY that card.
	for reqID, list := range ds.reviews {
		for _, rv := range list {
			if rv.CreatedAt.After(asOf) || (rv.FinishedAt != nil && !rv.FinishedAt.After(asOf)) {
				continue
			}
			if rv.CardID != "" {
				out.cardBlocked[rv.CardID] = true
			} else {
				out.reqBlocked[reqID] = true
			}
		}
	}
	for reqID, list := range ds.acceptanceRuns {
		runIdx := indexAcceptanceRuns(list)
		for _, run := range list {
			if !isAcceptanceRunActiveAt(run, runIdx, asOf) {
				continue
			}
			if run.CardID != "" {
				out.cardBlocked[run.CardID] = true
			} else {
				out.reqBlocked[reqID] = true
			}
		}
	}
	for reqID, list := range ds.decisions {
		for _, d := range list {
			if !d.Answered {
				out.openDecs[reqID]++
			}
		}
	}
	return out
}

type acceptanceRunIndex struct {
	byID           map[string]loadedAcceptanceRun
	groupCreatedAt map[string]time.Time
}

func indexAcceptanceRuns(runs []loadedAcceptanceRun) acceptanceRunIndex {
	idx := acceptanceRunIndex{
		byID:           make(map[string]loadedAcceptanceRun, len(runs)),
		groupCreatedAt: make(map[string]time.Time),
	}
	for _, r := range runs {
		idx.byID[r.ID] = r
		if r.RunGroupID != "" {
			if prev, ok := idx.groupCreatedAt[r.RunGroupID]; !ok || r.CreatedAt.Before(prev) {
				idx.groupCreatedAt[r.RunGroupID] = r.CreatedAt
			}
		}
	}
	return idx
}

func acceptanceRunSupersededAt(run loadedAcceptanceRun, idx acceptanceRunIndex) (time.Time, bool) {
	if run.SupersededBy == "" {
		return time.Time{}, false
	}
	if next, ok := idx.byID[run.SupersededBy]; ok {
		return next.CreatedAt, true
	}
	if ts, ok := idx.groupCreatedAt[run.SupersededBy]; ok {
		return ts, true
	}
	return time.Time{}, false
}

func isAcceptanceRunSupersededAt(run loadedAcceptanceRun, idx acceptanceRunIndex, at time.Time) bool {
	if run.SupersededBy == "" {
		return false
	}
	if supAt, ok := acceptanceRunSupersededAt(run, idx); ok {
		return !supAt.After(at)
	}
	return true
}

func isAcceptanceRunActiveAt(run loadedAcceptanceRun, idx acceptanceRunIndex, at time.Time) bool {
	if run.CreatedAt.After(at) {
		return false
	}
	if isAcceptanceRunSupersededAt(run, idx, at) {
		return false
	}
	return run.FinishedAt == nil || run.FinishedAt.After(at)
}

func assignmentRoleAndCard(ds metricsDataset, participant string) (role string, cardID, cardStage *string) {
	if participant == domain.Coordinator {
		return domain.Coordinator, nil, nil
	}
	cid := participant
	var stage *string
	if c, ok := ds.cardByID[participant]; ok {
		s := c.State
		stage = &s
	}
	return "developer", &cid, stage
}

func buildLiveRunningItem(a loadedAssignment, req loadedRequest, ds metricsDataset, idx assignmentTurnIndex, asOf time.Time) LiveRunningItem {
	role, cardID, cardStage := assignmentRoleAndCard(ds, a.Participant)
	item := LiveRunningItem{
		ProjectID:    a.ProjectID,
		RequestID:    a.RequestID,
		CardID:       cardID,
		Participant:  a.Participant,
		Role:         role,
		RequestState: req.State,
		CardStage:    cardStage,
		TurnPhase:    a.Phase,
		ClaimID:      a.Claim,
	}
	if a.ProfileKey != "" {
		pk := a.ProfileKey
		item.ProfileKey = &pk
	}
	turn, ok := idx.openByClaim[a.Claim]
	if !ok {
		return item
	}
	item.Adapter = turn.Adapter
	item.AdapterVersion = turn.AdapterVersion
	if turn.ProfileKey != nil {
		item.ProfileKey = turn.ProfileKey
	}
	item.ConfiguredModel = turn.ConfiguredModel
	item.ConfiguredLevelID = turn.ConfiguredLevelID
	item.ConfiguredLevelValue = turn.ConfiguredLevelValue
	claimedStr := turn.ClaimedAt.Format(time.RFC3339Nano)
	item.ClaimedAt = &claimedStr
	el := max(int64(0), asOf.Sub(turn.ClaimedAt).Milliseconds())
	item.ElapsedMS = &el
	if turn.PromptStartedAt != nil {
		psStr := turn.PromptStartedAt.Format(time.RFC3339Nano)
		item.PromptStartedAt = &psStr
		setupMS := max(int64(0), turn.PromptStartedAt.Sub(turn.ClaimedAt).Milliseconds())
		promptMS := max(int64(0), asOf.Sub(*turn.PromptStartedAt).Milliseconds())
		item.SetupElapsedMS = &setupMS
		item.PromptElapsedMS = &promptMS
	} else {
		setupMS := el
		item.SetupElapsedMS = &setupMS
	}
	return item
}

func classifyBlockerKind(turn *loadedTurn) string {
	if turn == nil {
		return "assignment_blocked"
	}
	if turn.FailureKind != nil && *turn.FailureKind == "daemon_restart" {
		return "daemon_restart"
	}
	if turn.Outcome != nil {
		switch *turn.Outcome {
		case "timeout":
			return "timeout"
		case "failed_start":
			return "setup_failure"
		case "stalled":
			return "stalled"
		case "interrupted":
			return "turn_interrupted"
		}
	}
	return "assignment_blocked"
}

func findOpenBlockedTurn(turns []loadedTurn) *loadedTurn {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Blocked && turns[i].UnblockedAt == nil {
			t := turns[i]
			return &t
		}
	}
	return nil
}

func hasMetricsOwnerReleaseAfter(msgs []loadedMessage, participant string, since, asOf time.Time) bool {
	for _, m := range msgs {
		if m.Author == domain.RequestOwner && m.ReleasedBlock && m.Recipient == participant &&
			!m.CreatedAt.Before(since) && !m.CreatedAt.After(asOf) {
			return true
		}
	}
	return false
}

func hasParticipantTurnClaimedAfter(turns []loadedTurn, since, asOf time.Time) bool {
	for _, t := range turns {
		if t.ClaimedAt.After(since) && !t.ClaimedAt.After(asOf) {
			return true
		}
	}
	return false
}

func hasReviewCreatedAfterForParticipant(reviews []loadedReview, participant string, since, asOf time.Time) bool {
	for _, r := range reviews {
		if r.CardID != "" && participant != domain.Coordinator && r.CardID != participant {
			continue
		}
		if r.CreatedAt.After(since) && !r.CreatedAt.After(asOf) {
			return true
		}
	}
	return false
}

func isParticipantBlockEventResolved(reqID string, ev loadedBlockEvent, ds metricsDataset, turns []loadedTurn, asOf time.Time) bool {
	if ev.ResolvedAt != nil && !ev.ResolvedAt.After(asOf) {
		return true
	}
	if hasMetricsOwnerReleaseAfter(ds.messages[reqID], ev.Participant, ev.OccurredAt, asOf) {
		return true
	}
	if hasParticipantTurnClaimedAfter(turns, ev.OccurredAt, asOf) {
		return true
	}
	if ev.BlockSource == domain.RequestBlockSourceReview && hasReviewCreatedAfterForParticipant(ds.reviews[reqID], ev.Participant, ev.OccurredAt, asOf) {
		return true
	}
	return false
}

// latestOpenParticipantBlockEvent returns the most recent unresolved
// work_blocked event targeting participant at or before asOf. Informational
// work_blocked events with empty participant are never treated as assignment
// blocks.
func latestOpenParticipantBlockEvent(reqID, participant string, ds metricsDataset, turns []loadedTurn, asOf time.Time) *loadedBlockEvent {
	if participant == "" {
		return nil
	}
	events := ds.blockEvents[reqID]
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Participant == "" || ev.Participant != participant || ev.OccurredAt.After(asOf) {
			continue
		}
		if isParticipantBlockEventResolved(reqID, ev, ds, turns, asOf) {
			return nil
		}
		return &ev
	}
	return nil
}

func hasOpenRequestEventBlockAt(reqID string, ds metricsDataset, asOf time.Time) bool {
	seen := make(map[string]bool)
	events := ds.blockEvents[reqID]
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Participant == "" || ev.OccurredAt.After(asOf) || seen[ev.Participant] {
			continue
		}
		seen[ev.Participant] = true
		if ev.BlockSource != domain.RequestBlockSourceAcceptanceCheck && ev.BlockSource != domain.RequestBlockSourceReview {
			continue
		}
		var participantTurns []loadedTurn
		for _, t := range ds.turns {
			if t.RequestID == reqID && t.Participant == ev.Participant {
				participantTurns = append(participantTurns, t)
			}
		}
		if !isParticipantBlockEventResolved(reqID, ev, ds, participantTurns, asOf) {
			return true
		}
	}
	return false
}

func findAcceptanceRunSummary(runs []loadedAcceptanceRun, checkRunID string) string {
	if checkRunID == "" {
		return ""
	}
	for _, r := range runs {
		if r.ID == checkRunID {
			return r.Summary
		}
	}
	return ""
}

func findReviewStopReason(reviews []loadedReview, reviewID string) string {
	if reviewID == "" {
		return ""
	}
	for _, r := range reviews {
		if r.ID == reviewID {
			return r.StopReason
		}
	}
	return ""
}

func buildLiveEventBlockedItem(a loadedAssignment, req loadedRequest, role string, cardID, cardStage *string, ds metricsDataset, ev loadedBlockEvent, asOf time.Time) LiveBlockedItem {
	blocker := LiveBlocker{
		Kind:        "assignment_blocked",
		BlockSource: ev.BlockSource,
		EventID:     ev.EventID,
	}
	switch ev.BlockSource {
	case domain.RequestBlockSourceAcceptanceCheck:
		blocker.Kind = "acceptance_check_blocked"
		if ev.CheckState != "" {
			blocker.Kind = "acceptance_check_" + ev.CheckState
		}
		if summary := findAcceptanceRunSummary(ds.acceptanceRuns[a.RequestID], ev.CheckRunID); summary != "" {
			sr := truncateOverviewPreview(summary, overviewQuestionPreviewRunes)
			blocker.StopReason = &sr
		}
	case domain.RequestBlockSourceReview:
		blocker.Kind = "review_blocked"
		if ev.ReviewState != "" {
			blocker.Kind = "review_" + ev.ReviewState
		}
		blocker.ReviewID = ev.ReviewID
		if sr := strings.TrimSpace(findReviewStopReason(ds.reviews[a.RequestID], ev.ReviewID)); sr != "" {
			truncated := truncateOverviewPreview(sr, overviewQuestionPreviewRunes)
			blocker.StopReason = &truncated
		}
	}
	since := ev.OccurredAt.Format(time.RFC3339Nano)
	ms := max(int64(0), asOf.Sub(ev.OccurredAt).Milliseconds())
	return LiveBlockedItem{
		ProjectID:    a.ProjectID,
		RequestID:    a.RequestID,
		CardID:       cardID,
		Participant:  a.Participant,
		Role:         role,
		RequestState: req.State,
		CardStage:    cardStage,
		BlockedSince: &since,
		ElapsedMS:    &ms,
		Blocker:      blocker,
	}
}

func buildLiveTurnBlockedItem(a loadedAssignment, req loadedRequest, role string, cardID, cardStage *string, turn *loadedTurn, ev *loadedBlockEvent, asOf time.Time) LiveBlockedItem {
	phase := turn.Phase
	blocker := LiveBlocker{
		Kind:            classifyBlockerKind(turn),
		BlockSource:     domain.RequestBlockSourceACP,
		Outcome:         turn.Outcome,
		FailureKind:     turn.FailureKind,
		StopReason:      turn.StopReason,
		TurnPhase:       &phase,
		Adapter:         turn.Adapter,
		ProfileKey:      turn.ProfileKey,
		ConfiguredModel: turn.ConfiguredModel,
	}
	if ev != nil && ev.BlockSource == domain.RequestBlockSourceACP {
		blocker.EventID = ev.EventID
	}
	var blockedSince *string
	var elapsed *int64
	if since := turn.blockStartedAt(); since != nil {
		s := since.Format(time.RFC3339Nano)
		blockedSince = &s
		ms := max(int64(0), asOf.Sub(*since).Milliseconds())
		elapsed = &ms
	}
	return LiveBlockedItem{
		ProjectID:    a.ProjectID,
		RequestID:    a.RequestID,
		CardID:       cardID,
		Participant:  a.Participant,
		Role:         role,
		RequestState: req.State,
		CardStage:    cardStage,
		BlockedSince: blockedSince,
		ElapsedMS:    elapsed,
		Blocker:      blocker,
	}
}

func buildLiveBlockedItem(a loadedAssignment, req loadedRequest, ds metricsDataset, idx assignmentTurnIndex, asOf time.Time) LiveBlockedItem {
	role, cardID, cardStage := assignmentRoleAndCard(ds, a.Participant)
	turns := idx.byAssign[a.RequestID+"\x00"+a.Participant]
	openTurn := findOpenBlockedTurn(turns)
	openEv := latestOpenParticipantBlockEvent(a.RequestID, a.Participant, ds, turns, asOf)

	var turnStart *time.Time
	if openTurn != nil {
		turnStart = openTurn.blockStartedAt()
	}

	if openEv != nil && (openEv.BlockSource == domain.RequestBlockSourceAcceptanceCheck || openEv.BlockSource == domain.RequestBlockSourceReview) {
		if turnStart == nil || !turnStart.After(openEv.OccurredAt) {
			return buildLiveEventBlockedItem(a, req, role, cardID, cardStage, ds, *openEv, asOf)
		}
	}
	if openTurn != nil && (openEv == nil || turnStart == nil || !openEv.OccurredAt.After(*turnStart)) {
		return buildLiveTurnBlockedItem(a, req, role, cardID, cardStage, openTurn, openEv, asOf)
	}
	if openEv != nil {
		return buildLiveEventBlockedItem(a, req, role, cardID, cardStage, ds, *openEv, asOf)
	}
	return LiveBlockedItem{
		ProjectID:    a.ProjectID,
		RequestID:    a.RequestID,
		CardID:       cardID,
		Participant:  a.Participant,
		Role:         role,
		RequestState: req.State,
		CardStage:    cardStage,
		Blocker:      LiveBlocker{Kind: "assignment_blocked"},
	}
}

func metricsRequestDomainCards(reqID string, ds metricsDataset) map[string]domain.RequestCard {
	list := ds.cardsByReq[reqID]
	out := make(map[string]domain.RequestCard, len(list))
	for _, c := range list {
		out[c.ID] = c.toDomainCard()
	}
	return out
}

func cardDepsDone(card loadedCard, ds metricsDataset) bool {
	for _, depID := range card.DependsOn {
		dep, ok := ds.cardByID[depID]
		if !ok || dep.State != "done" {
			return false
		}
	}
	return true
}

func cardDepsReady(req loadedRequest, card loadedCard, ds metricsDataset) bool {
	if !req.HasSupportedProtocol() {
		return false
	}
	if len(card.DependsOn) == 0 {
		return true
	}
	if req.UsesReviewFlow() {
		domainCards := metricsRequestDomainCards(req.ID, ds)
		memo := make(map[string]bool, len(domainCards))
		visiting := make(map[string]bool, len(domainCards))
		for _, depID := range card.DependsOn {
			if !cardAcceptanceValidForProtocol(req.ProtocolVersion, depID, domainCards, memo, visiting) {
				return false
			}
		}
		return true
	}
	return cardDepsDone(card, ds)
}

func cardWorkStageRunnable(req loadedRequest, c loadedCard) bool {
	if (c.State == "planned" || c.State == "development") && c.Consultation != domain.CardConsultationPending {
		return true
	}
	return req.UsesReviewFlow() && domain.CardReviewStage(c.State) && c.ReviewStatus == domain.CardReviewStatusReworkRequested
}

func isAssignmentQueued(
	a loadedAssignment,
	req loadedRequest,
	ds metricsDataset,
	blockers liveRequestBlockers,
) bool {
	if proj, ok := ds.projects[a.ProjectID]; ok && proj.Archived {
		return false
	}
	if !req.HasSupportedProtocol() || domain.IsRequestClosed(req.State) || req.PlanApprovalPending() || blockers.reqBlocked[a.RequestID] || ds.hardPaused[a.RequestID] || ds.frozenMT[a.RequestID] {
		return false
	}
	if a.Participant == domain.Coordinator {
		return blockers.openDecs[a.RequestID] == 0 && (a.Directed || a.Wake > a.Consumed)
	}
	if blockers.cardBlocked[a.Participant] {
		return false
	}
	if req.State != "in_progress" {
		return false
	}
	c, ok := ds.cardByID[a.Participant]
	if !ok {
		return false
	}
	workReady := cardWorkStageRunnable(req, c) && cardDepsReady(req, c, ds)
	return a.Directed || (a.Wake > a.Consumed && workReady)
}

func buildLiveQueuedItem(
	a loadedAssignment,
	req loadedRequest,
	ds metricsDataset,
	timelines map[string]cardTimeline,
	idx assignmentTurnIndex,
	blockers liveRequestBlockers,
	asOf time.Time,
) (LiveQueuedItem, bool) {
	if !isAssignmentQueued(a, req, ds, blockers) {
		return LiveQueuedItem{}, false
	}
	role, cardID, cardStage := assignmentRoleAndCard(ds, a.Participant)
	reason := "ready_for_slot"
	if a.Directed {
		reason = "directed_message"
	}
	var retryAfter *string
	if a.SetupRetryAfter != nil && a.SetupRetryAfter.After(asOf) {
		reason = "setup_retry_backoff"
		s := a.SetupRetryAfter.Format(time.RFC3339Nano)
		retryAfter = &s
	}
	since := resolveQueuedSince(a, req, ds, timelines, idx.byAssign[a.RequestID+"\x00"+a.Participant], asOf)
	var sinceStr *string
	var elapsed *int64
	if since != nil {
		if since.After(asOf) {
			t := asOf
			since = &t
		}
		s := since.Format(time.RFC3339Nano)
		sinceStr = &s
		ms := max(int64(0), asOf.Sub(*since).Milliseconds())
		elapsed = &ms
	}
	return LiveQueuedItem{
		ProjectID:       a.ProjectID,
		RequestID:       a.RequestID,
		CardID:          cardID,
		Participant:     a.Participant,
		Role:            role,
		RequestState:    req.State,
		CardStage:       cardStage,
		QueueReason:     reason,
		QueuedSince:     sinceStr,
		ElapsedMS:       elapsed,
		RetryAfter:      retryAfter,
		SetupRetryCount: a.SetupRetryCount,
	}, true
}

func queuedConsumptionBoundary(a loadedAssignment, turns []loadedTurn) (consumedAt, idleFloor *time.Time, ok bool) {
	if len(turns) == 0 {
		if a.Consumed > 0 {
			return nil, nil, false
		}
		return nil, nil, true
	}
	last := turns[len(turns)-1]
	if last.Status == "open" {
		return nil, nil, false
	}
	idleFloor = lastTurnEnd(turns)
	if idleFloor == nil {
		return nil, nil, false
	}
	var lastPrompt *loadedTurn
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].PromptStartedAt != nil {
			t := turns[i]
			lastPrompt = &t
			break
		}
	}
	if a.Consumed > 0 && lastPrompt == nil {
		return nil, nil, false
	}
	if lastPrompt != nil {
		consumedAt = lastPrompt.PromptStartedAt
	}
	return consumedAt, idleFloor, true
}

func earliestDirectedWake(a loadedAssignment, ds metricsDataset, consumedAt *time.Time, asOf time.Time) (time.Time, bool) {
	var earliest time.Time
	var found bool
	for _, m := range ds.messages[a.RequestID] {
		if m.Recipient != a.Participant || m.CreatedAt.After(asOf) {
			continue
		}
		if consumedAt != nil && !m.CreatedAt.After(*consumedAt) {
			continue
		}
		if !found || m.CreatedAt.Before(earliest) {
			earliest = m.CreatedAt
			found = true
		}
	}
	return earliest, found
}

func cardStateAtTransition(c loadedCard, ds metricsDataset, trRowID int64, trTime time.Time) (state string, existed, known bool) {
	trs := ds.transitions[c.ID]
	var seenBefore bool
	for _, other := range trs {
		if other.RowID < trRowID {
			state = other.To
			seenBefore = true
		}
	}
	if seenBefore {
		return state, true, true
	}
	if c.CreatedAt == nil || c.CreatedAt.After(trTime) {
		return "", c.CreatedAt != nil && !c.CreatedAt.After(trTime), c.CreatedAt != nil
	}
	if len(trs) > 0 {
		return trs[0].From, true, true
	}
	return c.State, true, true
}

func isConsultationApprovalTransition(tr loadedTransition) bool {
	return tr.Author == domain.Coordinator && tr.From == "planned" && tr.To == "planned"
}

func cardConsultationPendingAtTransition(c loadedCard, ds metricsDataset, trRowID int64) bool {
	if c.Consultation == "" {
		return false
	}
	if c.Consultation == domain.CardConsultationPending {
		return true
	}
	for _, other := range ds.transitions[c.ID] {
		if other.RowID < trRowID && isConsultationApprovalTransition(other) {
			return false
		}
	}
	return true
}

func cardHasDirectedWakeAt(reqID, cardID string, ds metricsDataset, at time.Time) bool {
	var lastPrompt *time.Time
	for _, t := range ds.turns {
		if t.RequestID != reqID || t.Participant != cardID || t.PromptStartedAt == nil || t.PromptStartedAt.After(at) {
			continue
		}
		if lastPrompt == nil || t.PromptStartedAt.After(*lastPrompt) {
			ts := *t.PromptStartedAt
			lastPrompt = &ts
		}
	}
	for _, m := range ds.messages[reqID] {
		if m.Recipient != cardID || m.CreatedAt.After(at) {
			continue
		}
		if lastPrompt == nil || m.CreatedAt.After(*lastPrompt) {
			return true
		}
	}
	return false
}

func cardDependsOnAtRow(c loadedCard, trs []loadedTransition, rowCutoff int64) []string {
	for _, tr := range trs {
		if tr.HasPreviousDeps && tr.RowID >= rowCutoff {
			return tr.PreviousDependsOn
		}
	}
	return c.DependsOn
}

func cardDepsDoneAtRow(c loadedCard, ds metricsDataset, rowCutoff int64, evalTime time.Time) bool {
	for _, depID := range cardDependsOnAtRow(c, ds.transitions[c.ID], rowCutoff) {
		dep, ok := ds.cardByID[depID]
		if !ok {
			return false
		}
		state, existed, known := cardStateAtTransition(dep, ds, rowCutoff, evalTime)
		if !known || !existed || state != "done" {
			return false
		}
	}
	return true
}

func cardHasOpenOwnerDecisionAt(reqID string, ds metricsDataset, at time.Time) bool {
	for _, d := range ds.decisions[reqID] {
		if d.CreatedAt.After(at) {
			continue
		}
		if !d.Answered || d.AnsweredAt == nil || d.AnsweredAt.After(at) {
			return true
		}
	}
	return false
}

// A manual move takes effect immediately. In a coordinator turn the
// fallback runs at finish, and only a completed handoff can trigger it.
func coordinatorDoneFallbackEvalPoint(reqID string, tr loadedTransition, ds metricsDataset) (rowID int64, at time.Time, confirmed bool) {
	evalRowID := tr.RowID
	evalTime := tr.CreatedAt
	for _, t := range ds.turns {
		if t.RequestID != reqID || t.Participant != domain.Coordinator || t.PromptStartedAt == nil {
			continue
		}
		end := t.EndedAt
		if end == nil {
			end = t.ReconciledAt
		}
		if end == nil || tr.CreatedAt.Before(*t.PromptStartedAt) || tr.CreatedAt.After(*end) {
			continue
		}
		evalTime = *end
		for _, c := range ds.cardsByReq[reqID] {
			for _, other := range ds.transitions[c.ID] {
				if other.RowID > evalRowID && !other.CreatedAt.After(evalTime) {
					evalRowID = other.RowID
				}
			}
		}
		return evalRowID, evalTime, t.HandedOff == 2
	}
	return evalRowID, evalTime, true
}

func requestRowCutoffAt(reqID string, ds metricsDataset, at time.Time, maxRowCutoff int64) int64 {
	cutoff := int64(1)
	for _, c := range ds.cardsByReq[reqID] {
		for _, tr := range ds.transitions[c.ID] {
			if tr.RowID < maxRowCutoff && !tr.CreatedAt.After(at) && tr.RowID+1 > cutoff {
				cutoff = tr.RowID + 1
			}
		}
	}
	return cutoff
}

func cardHasUnconsumedWorkWakeAt(reqID string, c loadedCard, ds metricsDataset, rowCutoff int64, evalTime time.Time) bool {
	var lastConsumed *time.Time
	for _, t := range ds.turns {
		if t.RequestID != reqID || t.Participant != c.ID || t.PromptStartedAt == nil || t.PromptStartedAt.After(evalTime) {
			continue
		}
		pAt := *t.PromptStartedAt
		pCutoff := requestRowCutoffAt(reqID, ds, pAt, rowCutoff)
		if cardConsultationPendingAtTransition(c, ds, pCutoff) || !cardDepsDoneAtRow(c, ds, pCutoff, pAt) {
			continue
		}
		if lastConsumed == nil || pAt.After(*lastConsumed) {
			ts := pAt
			lastConsumed = &ts
		}
	}
	if lastConsumed == nil && c.Consultation == "" {
		return true
	}
	for _, tr := range ds.transitions[c.ID] {
		if tr.RowID >= rowCutoff || tr.Author != domain.Coordinator || !isDeveloperWorkStage(tr.To) {
			continue
		}
		if lastConsumed == nil || tr.CreatedAt.After(*lastConsumed) {
			return true
		}
	}
	return false
}

func requestHasActiveReviewAt(reqID string, ds metricsDataset, at time.Time) bool {
	for _, rv := range ds.reviews[reqID] {
		if rv.CreatedAt.After(at) {
			continue
		}
		if rv.FinishedAt == nil || rv.FinishedAt.After(at) {
			return true
		}
	}
	return false
}

func reviewWakesCoordinator(rv loadedReview) bool {
	if rv.FinishedAt == nil {
		return false
	}
	switch rv.State {
	case domain.RequestReviewPassed:
		return true
	case domain.RequestReviewFailed, domain.RequestReviewDegraded:
		return rv.StopReason == ""
	default:
		return false
	}
}

func reviewFlowCardStateAt(c loadedCard, ds metricsDataset, rowCutoff int64, at time.Time) (state, reviewStatus string, existed, known bool) {
	trs := ds.transitions[c.ID]
	var seenBefore bool
	for _, other := range trs {
		if other.RowID >= rowCutoff {
			break
		}
		seenBefore = true
		state = other.To
		switch other.Action {
		case domain.CardTransitionActionStart, domain.CardTransitionActionApproveConsultation:
			reviewStatus = ""
		case domain.CardTransitionActionSubmit, domain.CardTransitionActionResubmit:
			reviewStatus = domain.CardReviewStatusPendingReview
		case domain.CardTransitionActionAccept:
			reviewStatus = domain.CardReviewStatusAccepted
		case domain.CardTransitionActionRework:
			reviewStatus = domain.CardReviewStatusReworkRequested
		case domain.CardTransitionActionDependencyInvalidated:
			if domain.CardReviewStage(state) && reviewStatus != domain.CardReviewStatusReworkRequested {
				reviewStatus = domain.CardReviewStatusReverifyRequired
			}
		case domain.CardTransitionActionStageAdvance, domain.CardTransitionActionCloseDone:
		default:
			if !domain.CardReviewStage(state) {
				reviewStatus = ""
			}
		}
	}
	if seenBefore {
		return state, reviewStatus, true, true
	}
	if c.CreatedAt == nil {
		return "", "", false, false
	}
	if c.CreatedAt.After(at) {
		return "", "", false, true
	}
	if len(trs) > 0 {
		return trs[0].From, "", true, true
	}
	return c.State, c.ReviewStatus, true, true
}

func cardReviewFlowDepAcceptedAt(depID string, ds metricsDataset, rowCutoff int64, at time.Time, memo, visiting map[string]bool) bool {
	if accepted, ok := memo[depID]; ok {
		return accepted
	}
	if visiting[depID] {
		return false
	}
	dep, ok := ds.cardByID[depID]
	if !ok {
		memo[depID] = false
		return false
	}
	state, reviewStatus, existed, known := reviewFlowCardStateAt(dep, ds, rowCutoff, at)
	if !known || !existed || !domain.CardReviewStage(state) || reviewStatus != domain.CardReviewStatusAccepted {
		memo[depID] = false
		return false
	}
	visiting[depID] = true
	defer delete(visiting, depID)
	for _, subDepID := range cardDependsOnAtRow(dep, ds.transitions[dep.ID], rowCutoff) {
		if !cardReviewFlowDepAcceptedAt(subDepID, ds, rowCutoff, at, memo, visiting) {
			memo[depID] = false
			return false
		}
	}
	memo[depID] = true
	return true
}

func cardReviewFlowDepsAcceptedAtWithMemo(c loadedCard, ds metricsDataset, rowCutoff int64, at time.Time, memo map[string]bool) bool {
	deps := cardDependsOnAtRow(c, ds.transitions[c.ID], rowCutoff)
	if len(deps) == 0 {
		return true
	}
	visiting := make(map[string]bool, len(deps))
	for _, depID := range deps {
		if !cardReviewFlowDepAcceptedAt(depID, ds, rowCutoff, at, memo, visiting) {
			return false
		}
	}
	return true
}

func cardReviewFlowDepsAcceptedAt(c loadedCard, ds metricsDataset, rowCutoff int64, at time.Time) bool {
	deps := cardDependsOnAtRow(c, ds.transitions[c.ID], rowCutoff)
	if len(deps) == 0 {
		return true
	}
	memo := make(map[string]bool, len(deps))
	return cardReviewFlowDepsAcceptedAtWithMemo(c, ds, rowCutoff, at, memo)
}

func cardReviewFlowStartedOrRework(state, reviewStatus string) bool {
	return state == "development" || (domain.CardReviewStage(state) && reviewStatus == domain.CardReviewStatusReworkRequested)
}

func restoredDeveloperWorkWakes(c loadedCard, ds metricsDataset, rowCutoff int64, minAfter *time.Time, maxTime time.Time) []time.Time {
	seenDeps := make(map[string]bool)
	var depIDs []string
	for _, seg := range cardDependencySegments(c, ds.transitions[c.ID]) {
		for _, depID := range seg.deps {
			if !seenDeps[depID] {
				seenDeps[depID] = true
				depIDs = append(depIDs, depID)
			}
		}
	}
	var wakes []time.Time
	for _, depID := range depIDs {
		for _, depTr := range ds.transitions[depID] {
			if depTr.Action != domain.CardTransitionActionAccept {
				continue
			}
			if (rowCutoff > 0 && depTr.RowID >= rowCutoff) || depTr.CreatedAt.After(maxTime) ||
				(minAfter != nil && !depTr.CreatedAt.After(*minAfter)) {
				continue
			}
			depCutoff := depTr.RowID + 1
			if !slices.Contains(cardDependsOnAtRow(c, ds.transitions[c.ID], depCutoff), depID) {
				continue
			}
			state, reviewStatus, existed, known := reviewFlowCardStateAt(c, ds, depCutoff, depTr.CreatedAt)
			if !known || !existed || !cardReviewFlowStartedOrRework(state, reviewStatus) {
				continue
			}
			if !cardReviewFlowDepsAcceptedAt(c, ds, depCutoff, depTr.CreatedAt) {
				continue
			}
			wakes = append(wakes, depTr.CreatedAt)
		}
	}
	return wakes
}

func cardReviewFlowLastConsumedAt(reqID string, c loadedCard, ds metricsDataset, rowCutoff int64, evalTime time.Time) *time.Time {
	var lastConsumed *time.Time
	for _, t := range ds.turns {
		if t.RequestID != reqID || t.Participant != c.ID || t.PromptStartedAt == nil || t.PromptStartedAt.After(evalTime) {
			continue
		}
		pAt := *t.PromptStartedAt
		if lastConsumed != nil && !pAt.After(*lastConsumed) {
			continue
		}
		pCutoff := requestRowCutoffAt(reqID, ds, pAt, rowCutoff)
		state, reviewStatus, existed, known := reviewFlowCardStateAt(c, ds, pCutoff, pAt)
		if !known || !existed || cardConsultationPendingAtTransition(c, ds, pCutoff) {
			continue
		}
		stageRunnable := isDeveloperWorkStage(state) || (domain.CardReviewStage(state) && reviewStatus == domain.CardReviewStatusReworkRequested)
		if !stageRunnable || !cardReviewFlowDepsAcceptedAt(c, ds, pCutoff, pAt) {
			continue
		}
		ts := pAt
		lastConsumed = &ts
	}
	return lastConsumed
}

func cardReviewFlowHasUnconsumedWorkWakeAt(reqID string, c loadedCard, ds metricsDataset, rowCutoff int64, evalTime time.Time) bool {
	lastConsumed := cardReviewFlowLastConsumedAt(reqID, c, ds, rowCutoff, evalTime)
	if lastConsumed == nil && c.Consultation == "" {
		return true
	}
	for _, tr := range ds.transitions[c.ID] {
		if tr.RowID >= rowCutoff || tr.Author != domain.Coordinator {
			continue
		}
		if !isDeveloperWorkStage(tr.To) && tr.Action != domain.CardTransitionActionRework {
			continue
		}
		if lastConsumed == nil || tr.CreatedAt.After(*lastConsumed) {
			return true
		}
	}
	return len(restoredDeveloperWorkWakes(c, ds, rowCutoff, lastConsumed, evalTime)) > 0
}

type reviewFlowAcceptCardFlags struct {
	known          bool
	existed        bool
	hasReviewStage bool
	hasRunnableDev bool
}

func classifyReviewFlowCardForAcceptWake(reqID string, c loadedCard, ds metricsDataset, rowCutoff int64, evalTime time.Time, depAcceptedMemo map[string]bool) reviewFlowAcceptCardFlags {
	state, reviewStatus, existed, known := reviewFlowCardStateAt(c, ds, rowCutoff, evalTime)
	if !known || !existed {
		return reviewFlowAcceptCardFlags{known: known, existed: existed}
	}
	flags := reviewFlowAcceptCardFlags{known: true, existed: true}
	if cardHasDirectedWakeAt(reqID, c.ID, ds, evalTime) {
		flags.hasRunnableDev = true
	}
	if state == "done" {
		return flags
	}
	depsAccepted := cardReviewFlowDepsAcceptedAtWithMemo(c, ds, rowCutoff, evalTime, depAcceptedMemo)
	if domain.CardReviewStage(state) {
		switch reviewStatus {
		case domain.CardReviewStatusPendingReview, domain.CardReviewStatusReverifyRequired:
			flags.hasReviewStage = depsAccepted
		case domain.CardReviewStatusReworkRequested:
			if depsAccepted && cardReviewFlowHasUnconsumedWorkWakeAt(reqID, c, ds, rowCutoff, evalTime) {
				flags.hasRunnableDev = true
			}
		}
		return flags
	}
	if isDeveloperWorkStage(state) && !cardConsultationPendingAtTransition(c, ds, rowCutoff) &&
		depsAccepted && cardReviewFlowHasUnconsumedWorkWakeAt(reqID, c, ds, rowCutoff, evalTime) {
		flags.hasRunnableDev = true
	}
	return flags
}

func coordinatorReviewFlowAcceptWoke(req loadedRequest, tr loadedTransition, ds metricsDataset) bool {
	evalRowID, evalTime, confirmed := coordinatorDoneFallbackEvalPoint(req.ID, tr, ds)
	return confirmed && reviewFlowCoordinatorReadyAt(req, ds, evalRowID+1, evalTime)
}

func reviewFlowCoordinatorReadyAt(req loadedRequest, ds metricsDataset, rowCutoff int64, evalTime time.Time) bool {
	if req.StartedAt == nil || req.StartedAt.After(evalTime) {
		return false
	}
	if cardHasOpenOwnerDecisionAt(req.ID, ds, evalTime) || requestHasActiveReviewAt(req.ID, ds, evalTime) || requestHasActiveAcceptanceCheckAt(req.ID, ds, evalTime) {
		return false
	}
	depAcceptedMemo := make(map[string]bool, len(ds.cardsByReq[req.ID]))
	// A block defers dispatch of a ready recheck, but suppresses creation
	// of a final acceptance wake. A queue-time floor alone cannot tell these apart.
	fs := handoffState{
		requestInProgress: true,
		reviewFlow:        true,
		hasBlocked:        requestBlockedAt(req.ID, ds, evalTime),
	}
	for _, c := range ds.cardsByReq[req.ID] {
		flags := classifyReviewFlowCardForAcceptWake(req.ID, c, ds, rowCutoff, evalTime, depAcceptedMemo)
		if !flags.known {
			return false
		}
		if !flags.existed {
			continue
		}
		fs.hasCards = true
		fs.hasReviewStageCard = fs.hasReviewStageCard || flags.hasReviewStage
		fs.hasRunnableDeveloper = fs.hasRunnableDeveloper || flags.hasRunnableDev
	}
	return fs.needsDoneWake()
}

func coordinatorDoneWoke(reqID string, tr loadedTransition, ds metricsDataset) bool {
	evalRowID, evalTime, _ := coordinatorDoneFallbackEvalPoint(reqID, tr, ds)
	if cardHasOpenOwnerDecisionAt(reqID, ds, evalTime) || requestHasActiveReviewAt(reqID, ds, evalTime) || requestHasActiveAcceptanceCheckAt(reqID, ds, evalTime) {
		return false
	}
	rowCutoff := evalRowID + 1
	hasCards := false
	hasReviewStage := false
	hasDirectedDev := false
	hasRunnableDev := false
	for _, c := range ds.cardsByReq[reqID] {
		state, existed, known := cardStateAtTransition(c, ds, rowCutoff, evalTime)
		if !known {
			return false
		}
		if !existed {
			continue
		}
		hasCards = true
		if cardHasDirectedWakeAt(reqID, c.ID, ds, evalTime) {
			hasDirectedDev = true
			hasRunnableDev = true
		}
		if state == "done" {
			continue
		}
		if state == "review" || state == "testing" || state == "pull_request" || state == "release" {
			hasReviewStage = true
			continue
		}
		pending := cardConsultationPendingAtTransition(c, ds, rowCutoff)
		if isDeveloperWorkStage(state) && !pending &&
			cardDepsDoneAtRow(c, ds, rowCutoff, evalTime) &&
			cardHasUnconsumedWorkWakeAt(reqID, c, ds, rowCutoff, evalTime) {
			hasRunnableDev = true
		}
	}
	if hasReviewStage && !hasDirectedDev {
		return true
	}
	return hasCards && !hasRunnableDev
}

func transitionWakesCoordinator(req loadedRequest, tr loadedTransition, ds metricsDataset) bool {
	if req.UsesReviewFlow() {
		switch tr.Action {
		case domain.CardTransitionActionSubmit, domain.CardTransitionActionResubmit:
			return true
		case domain.CardTransitionActionAccept:
			return coordinatorReviewFlowAcceptWoke(req, tr, ds)
		default:
			return false
		}
	}
	return tr.To == "review" || (tr.Author != domain.Coordinator && tr.To != "development") ||
		(tr.Author == domain.Coordinator && tr.To == "done" && coordinatorDoneWoke(req.ID, tr, ds))
}

func wakeCandidateImproves(ts time.Time, consumedAt *time.Time, asOf time.Time, found bool, earliest time.Time) bool {
	if ts.After(asOf) || (consumedAt != nil && !ts.After(*consumedAt)) {
		return false
	}
	return !found || ts.Before(earliest)
}

// A directed reply on an accepted card can release the final coordinator
// wake at turn end, without a new card transition or coordinator message.
func replyReleasedCoordinator(req loadedRequest, turn loadedTurn, ds metricsDataset) bool {
	if turn.RequestID != req.ID || turn.Participant == domain.Coordinator || turn.HandedOff != 1 || turn.Blocked {
		return false
	}
	at := *turn.EndedAt
	c, ok := ds.cardByID[turn.Participant]
	if !ok || cardHasDirectedWakeAt(req.ID, c.ID, ds, at) {
		return false
	}
	cutoff := requestRowCutoffAt(req.ID, ds, at, math.MaxInt64)
	_, status, exists, known := reviewFlowCardStateAt(c, ds, cutoff, at)
	return exists && known && status == domain.CardReviewStatusAccepted &&
		reviewFlowCoordinatorReadyAt(req, ds, cutoff, at)
}

func earliestCoordinatorWorkWake(req loadedRequest, ds metricsDataset, consumedAt *time.Time, asOf time.Time) (time.Time, bool) {
	var earliest time.Time
	var found bool
	consider := func(ts time.Time) {
		if wakeCandidateImproves(ts, consumedAt, asOf, found, earliest) {
			earliest = ts
			found = true
		}
	}
	if req.PlanApprovalRequired {
		if req.PlanApprovedAt != nil {
			consider(*req.PlanApprovedAt)
		}
	} else if consumedAt == nil {
		consider(req.CreatedAt)
	}
	for _, c := range ds.cardsByReq[req.ID] {
		for _, tr := range ds.transitions[c.ID] {
			if wakeCandidateImproves(tr.CreatedAt, consumedAt, asOf, found, earliest) &&
				transitionWakesCoordinator(req, tr, ds) {
				consider(tr.CreatedAt)
			}
		}
	}
	for _, d := range ds.decisions[req.ID] {
		if d.Answered && d.AnsweredAt != nil && d.Author == domain.Coordinator {
			consider(*d.AnsweredAt)
		}
	}
	for _, rv := range ds.reviews[req.ID] {
		if reviewWakesCoordinator(rv) {
			consider(*rv.FinishedAt)
		}
	}
	considerAcceptanceCheckCoordinatorWakes(req.ID, ds, asOf, consider)
	if req.UsesReviewFlow() {
		for _, turn := range ds.turns {
			if turn.EndedAt == nil || !wakeCandidateImproves(*turn.EndedAt, consumedAt, asOf, found, earliest) {
				continue
			}
			if replyReleasedCoordinator(req, turn, ds) {
				consider(*turn.EndedAt)
			}
		}
	}
	return earliest, found
}

func applyDeveloperPrereqFloors(workSince time.Time, req loadedRequest, c loadedCard, ds metricsDataset, timelines map[string]cardTimeline, asOf time.Time) (time.Time, bool) {
	if req.StartedAt != nil && req.StartedAt.After(workSince) {
		workSince = *req.StartedAt
	}
	for _, depID := range c.DependsOn {
		tl, exists := timelines[depID]
		depSince := tl.currentDepAvailableSince()
		if !exists || depSince == nil {
			return time.Time{}, false
		}
		if depSince.After(workSince) {
			workSince = *depSince
		}
	}
	for _, tr := range ds.transitions[c.ID] {
		if tr.CreatedAt.After(asOf) {
			continue
		}
		enteredQueue := tr.From != "planned" && tr.From != "development" && (tr.To == "planned" || tr.To == "development")
		if req.UsesReviewFlow() && tr.Action == domain.CardTransitionActionRework {
			enteredQueue = true
		}
		if enteredQueue && tr.CreatedAt.After(workSince) {
			workSince = tr.CreatedAt
		}
	}
	return workSince, true
}

func transitionWakesDeveloper(req loadedRequest, c loadedCard, a loadedAssignment, tr loadedTransition) (wakes, allowConsumed bool) {
	if tr.Author != domain.Coordinator {
		return false, false
	}
	if isDeveloperWorkStage(tr.To) {
		return true, c.Consultation == domain.CardConsultationResolved && a.Consumed == 0 && isConsultationApprovalTransition(tr)
	}
	if req.UsesReviewFlow() && tr.Action == domain.CardTransitionActionRework {
		return true, false
	}
	return false, false
}

func earliestDeveloperWorkWake(a loadedAssignment, req loadedRequest, c loadedCard, ds metricsDataset, timelines map[string]cardTimeline, consumedAt *time.Time, asOf time.Time) (time.Time, bool) {
	var found bool
	var workSince time.Time
	consider := func(ts time.Time, allowConsumed bool) {
		if ts.After(asOf) || (!allowConsumed && consumedAt != nil && !ts.After(*consumedAt)) {
			return
		}
		if !found || ts.Before(workSince) {
			workSince = ts
			found = true
		}
	}
	if c.Consultation == "" && (consumedAt == nil || a.Consumed == 0) {
		if c.CreatedAt == nil {
			return time.Time{}, false
		}
		consider(*c.CreatedAt, a.Consumed == 0)
	}
	for _, tr := range ds.transitions[c.ID] {
		if wakes, allowConsumed := transitionWakesDeveloper(req, c, a, tr); wakes {
			consider(tr.CreatedAt, allowConsumed)
		}
	}
	if req.UsesReviewFlow() {
		for _, ts := range restoredDeveloperWorkWakes(c, ds, 0, consumedAt, asOf) {
			consider(ts, false)
		}
	}
	if !found {
		return time.Time{}, false
	}
	return applyDeveloperPrereqFloors(workSince, req, c, ds, timelines, asOf)
}

func (t *loadedTurn) blockStartedAt() *time.Time {
	return cmp.Or(t.EndedAt, t.ReconciledAt)
}

func isHardAcceptanceCheckState(state domain.AcceptanceCheckRunState) bool {
	return state == domain.AcceptanceCheckUnavailable ||
		state == domain.AcceptanceCheckTimedOut ||
		state == domain.AcceptanceCheckInterrupted ||
		state == domain.AcceptanceCheckError
}

func countGroupUnwaivedFailures(runs []loadedAcceptanceRun, waived map[string]bool) (hard, codeFail int) {
	for _, r := range runs {
		if r.State == domain.AcceptanceCheckPassed || waived[r.CheckID] {
			continue
		}
		if isHardAcceptanceCheckState(r.State) {
			hard++
		} else {
			codeFail++
		}
	}
	return hard, codeFail
}

func acceptanceRunGroupKey(r loadedAcceptanceRun) string {
	if r.RunGroupID != "" {
		return "req:" + r.RunGroupID
	}
	if r.CardID != "" {
		return "card:" + r.CardID + ":" + strconv.FormatInt(r.ResultVersion, 10) + ":" +
			strconv.FormatInt(r.CriteriaVersion, 10) + ":" + r.Revision + ":" +
			strconv.Itoa(r.Attempt) + ":" + r.CreatedAt.UTC().Format(time.RFC3339Nano)
	}
	return "run:" + r.ID
}

func considerAcceptanceCheckCoordinatorWakes(reqID string, ds metricsDataset, asOf time.Time, consider func(time.Time)) {
	runs := ds.acceptanceRuns[reqID]
	if len(runs) == 0 {
		return
	}
	groups := make(map[string][]loadedAcceptanceRun)
	var groupOrder []string
	for _, r := range runs {
		if r.CreatedAt.After(asOf) {
			continue
		}
		gk := acceptanceRunGroupKey(r)
		if _, ok := groups[gk]; !ok {
			groupOrder = append(groupOrder, gk)
		}
		groups[gk] = append(groups[gk], r)
	}
	waivers := ds.acceptanceWaivers[reqID]
	for _, gid := range groupOrder {
		grp := groups[gid]
		grpWaivers := waivers
		if len(grp) > 0 && grp[0].CardID != "" {
			grpWaivers = nil
		}
		considerAcceptanceGroupWakes(grp, grpWaivers, asOf, consider)
	}
}

func considerAcceptanceGroupWakes(group []loadedAcceptanceRun, waivers []loadedAcceptanceWaiver, asOf time.Time, consider func(time.Time)) {
	if len(group) == 0 {
		return
	}
	var groupEnd time.Time
	for _, r := range group {
		if r.FinishedAt == nil || r.FinishedAt.After(asOf) {
			return
		}
		if r.FinishedAt.After(groupEnd) {
			groupEnd = *r.FinishedAt
		}
	}
	criteriaVersion, rev := group[0].CriteriaVersion, group[0].Revision
	waived := make(map[string]bool)
	var later []loadedAcceptanceWaiver
	for _, w := range waivers {
		if w.CriteriaVersion != criteriaVersion || w.Revision != rev {
			continue
		}
		if !w.CreatedAt.After(groupEnd) {
			waived[w.CheckID] = true
		} else {
			later = append(later, w)
		}
	}
	hard, codeFail := countGroupUnwaivedFailures(group, waived)
	if hard == 0 {
		consider(groupEnd)
	}
	for _, w := range later {
		if waived[w.CheckID] {
			continue
		}
		waived[w.CheckID] = true
		nextHard, nextFail := countGroupUnwaivedFailures(group, waived)
		if (hard > 0 && nextHard == 0) || (codeFail > 0 && nextFail == 0 && nextHard == 0) {
			consider(w.CreatedAt)
		}
		hard, codeFail = nextHard, nextFail
	}
}

func requestBlockedAt(reqID string, ds metricsDataset, at time.Time) bool {
	for i := range ds.turns {
		t := &ds.turns[i]
		if t.RequestID != reqID || !t.Blocked || (t.UnblockedAt != nil && !at.Before(*t.UnblockedAt)) {
			continue
		}
		if start := t.blockStartedAt(); start != nil && !at.Before(*start) {
			return true
		}
	}
	return hasOpenRequestEventBlockAt(reqID, ds, at)
}

func assignmentAppliesInTaskResult(req loadedRequest, targetParticipant, itemParticipant string) bool {
	if !req.UsesTaskResult() || targetParticipant == domain.Coordinator {
		return true
	}
	return itemParticipant == "" || itemParticipant == domain.Coordinator || itemParticipant == targetParticipant
}

func collectUnblockFloors(eligible time.Time, a loadedAssignment, ds metricsDataset, asOf time.Time) (time.Time, []time.Time) {
	req := ds.requestByID[a.RequestID]
	var unblockTimes []time.Time
	for _, m := range ds.messages[a.RequestID] {
		if !assignmentAppliesInTaskResult(req, a.Participant, m.Recipient) {
			continue
		}
		if m.ReleasedBlock && !m.CreatedAt.After(asOf) {
			unblockTimes = append(unblockTimes, m.CreatedAt)
			if m.CreatedAt.After(eligible) {
				eligible = m.CreatedAt
			}
		}
	}
	for _, ev := range ds.blockEvents[a.RequestID] {
		if !assignmentAppliesInTaskResult(req, a.Participant, ev.Participant) {
			continue
		}
		if ev.ResolvedAt != nil && !ev.ResolvedAt.After(asOf) {
			unblockTimes = append(unblockTimes, *ev.ResolvedAt)
			if ev.ResolvedAt.After(eligible) {
				eligible = *ev.ResolvedAt
			}
		}
	}
	return eligible, unblockTimes
}

func applyBlockSuppressionFloors(eligible time.Time, a loadedAssignment, ds metricsDataset, asOf time.Time) (time.Time, bool) {
	req := ds.requestByID[a.RequestID]
	var hasRequestTurn bool
	var unblockTimes []time.Time
	for _, t := range ds.turns {
		if t.RequestID != a.RequestID || !assignmentAppliesInTaskResult(req, a.Participant, t.Participant) {
			continue
		}
		hasRequestTurn = true
		if !t.Blocked {
			continue
		}
		if t.UnblockedAt == nil {
			return time.Time{}, false
		}
		if !t.UnblockedAt.After(asOf) {
			unblockTimes = append(unblockTimes, *t.UnblockedAt)
			if t.UnblockedAt.After(eligible) {
				eligible = *t.UnblockedAt
			}
		}
	}
	var extra []time.Time
	eligible, extra = collectUnblockFloors(eligible, a, ds, asOf)
	unblockTimes = append(unblockTimes, extra...)
	if !hasRequestTurn && !req.UsesTaskResult() {
		for _, m := range ds.messages[a.RequestID] {
			if m.Author == "arteld" && !m.NonBlockingNotice && !m.CreatedAt.After(asOf) && !m.CreatedAt.Before(eligible) {
				if !slices.ContainsFunc(unblockTimes, func(u time.Time) bool { return !u.Before(m.CreatedAt) }) {
					return time.Time{}, false
				}
			}
		}
	}
	return eligible, true
}

func applyReviewAndAcceptanceFloors(eligible time.Time, a loadedAssignment, ds metricsDataset, asOf time.Time) time.Time {
	req := ds.requestByID[a.RequestID]
	for _, rv := range ds.reviews[a.RequestID] {
		if rv.CardID != "" && !assignmentAppliesInTaskResult(req, a.Participant, rv.CardID) {
			continue
		}
		if end := rv.FinishedAt; end != nil && !end.After(asOf) && end.After(eligible) {
			eligible = *end
		}
	}
	for _, run := range ds.acceptanceRuns[a.RequestID] {
		if run.CardID != "" && !assignmentAppliesInTaskResult(req, a.Participant, run.CardID) {
			continue
		}
		if end := run.FinishedAt; end != nil && !end.After(asOf) && end.After(eligible) {
			eligible = *end
		}
	}
	return eligible
}

func applyPlanApprovalFloor(eligible time.Time, reqID string, ds metricsDataset, asOf time.Time) (time.Time, bool) {
	req, ok := ds.requestByID[reqID]
	if !ok || !req.PlanApprovalRequired {
		return eligible, true
	}
	if req.PlanApprovalPending() || req.PlanApprovedAt == nil || req.PlanApprovedAt.After(asOf) {
		return time.Time{}, false
	}
	if req.PlanApprovedAt.After(eligible) {
		eligible = *req.PlanApprovedAt
	}
	return eligible, true
}

func applyQueuedSuppressionFloors(eligible time.Time, a loadedAssignment, ds metricsDataset, idleFloor *time.Time, asOf time.Time) (time.Time, bool) {
	if idleFloor != nil && idleFloor.After(eligible) {
		eligible = *idleFloor
	}
	eligible, ok := applyPlanApprovalFloor(eligible, a.RequestID, ds, asOf)
	if !ok {
		return time.Time{}, false
	}
	eligible, ok = applyBlockSuppressionFloors(eligible, a, ds, asOf)
	if !ok {
		return time.Time{}, false
	}
	eligible = applyReviewAndAcceptanceFloors(eligible, a, ds, asOf)
	if a.Participant == domain.Coordinator {
		for _, d := range ds.decisions[a.RequestID] {
			if !d.Answered || d.AnsweredAt == nil {
				return time.Time{}, false
			}
			if !d.AnsweredAt.After(asOf) && d.AnsweredAt.After(eligible) {
				eligible = *d.AnsweredAt
			}
		}
	}
	if proj, ok := ds.projects[a.ProjectID]; ok && proj.LastUnarchivedAt != nil && !proj.LastUnarchivedAt.After(asOf) {
		if proj.LastUnarchivedAt.After(eligible) {
			eligible = *proj.LastUnarchivedAt
		}
	}
	if eligible.After(asOf) {
		return time.Time{}, false
	}
	return eligible, true
}

func requestHasActiveAcceptanceCheckAt(reqID string, ds metricsDataset, asOf time.Time) bool {
	runs := ds.acceptanceRuns[reqID]
	if len(runs) == 0 {
		return false
	}
	idx := indexAcceptanceRuns(runs)
	for _, run := range runs {
		if isAcceptanceRunActiveAt(run, idx, asOf) {
			return true
		}
	}
	return false
}

func isDeveloperWorkStage(state string) bool {
	return state == "planned" || state == "development"
}

type depSegment struct {
	start *time.Time
	end   *time.Time
	deps  []string
}

func cardDependencySegments(c loadedCard, trs []loadedTransition) []depSegment {
	var changes []loadedTransition
	for _, tr := range trs {
		if tr.HasPreviousDeps {
			changes = append(changes, tr)
		}
	}
	if len(changes) == 0 {
		return []depSegment{{deps: c.DependsOn}}
	}
	segs := make([]depSegment, 0, len(changes)+1)
	var prevEnd *time.Time
	for _, ch := range changes {
		ts := ch.CreatedAt
		segs = append(segs, depSegment{start: prevEnd, end: &ts, deps: ch.PreviousDependsOn})
		prevEnd = &ts
	}
	segs = append(segs, depSegment{start: prevEnd, end: nil, deps: c.DependsOn})
	return segs
}

func clipIntervalBounds(start, end time.Time, seg depSegment) (time.Time, time.Time, bool) {
	if seg.start != nil && seg.start.After(start) {
		start = *seg.start
	}
	if seg.end != nil && seg.end.Before(end) {
		end = *seg.end
	}
	return start, end, end.After(start)
}

func clipIntervalsToSegment(in []timeInterval, seg depSegment) []timeInterval {
	if seg.start == nil && seg.end == nil {
		return in
	}
	var out []timeInterval
	for _, iv := range in {
		if s, e, ok := clipIntervalBounds(iv.start, iv.end, seg); ok {
			out = append(out, timeInterval{start: s, end: e})
		}
	}
	return out
}

func developerQueuedBounds(req loadedRequest, c loadedCard, ds metricsDataset, consumedAt, idleFloor *time.Time, dirSince, asOf time.Time) (minStart, horizon time.Time) {
	minStart, horizon = dirSince, dirSince
	expand := func(ts time.Time) {
		if ts.Before(minStart) {
			minStart = ts
		}
		if ts.After(horizon) {
			horizon = ts
		}
	}
	expand(asOf)
	expand(req.CreatedAt)
	for _, opt := range []*time.Time{req.StartedAt, c.CreatedAt, consumedAt, idleFloor} {
		if opt != nil {
			expand(*opt)
		}
	}
	for _, tr := range ds.transitions[c.ID] {
		expand(tr.CreatedAt)
	}
	for _, seg := range cardDependencySegments(c, ds.transitions[c.ID]) {
		for _, depID := range seg.deps {
			for _, tr := range ds.transitions[depID] {
				expand(tr.CreatedAt)
			}
		}
	}
	return minStart.Add(-time.Second), horizon.Add(time.Nanosecond)
}

func developerWorkWakeBounds(a loadedAssignment, req loadedRequest, c loadedCard, ds metricsDataset, consumedAt *time.Time, minStart, horizon time.Time) (defStart time.Time, hasDef bool, posStart time.Time, hasPos bool) {
	consider := func(ts time.Time, allowConsumed bool) {
		if !allowConsumed && consumedAt != nil && !ts.After(*consumedAt) {
			return
		}
		if !hasDef || ts.Before(defStart) {
			defStart = ts
			hasDef = true
		}
	}
	if c.Consultation == "" && (consumedAt == nil || a.Consumed == 0) {
		if c.CreatedAt != nil {
			consider(*c.CreatedAt, a.Consumed == 0)
		} else {
			posStart = minStart
			hasPos = true
		}
	}
	for _, tr := range ds.transitions[c.ID] {
		if wakes, allowConsumed := transitionWakesDeveloper(req, c, a, tr); wakes {
			consider(tr.CreatedAt, allowConsumed)
		}
	}
	if req.UsesReviewFlow() {
		for _, ts := range restoredDeveloperWorkWakes(c, ds, 0, consumedAt, horizon) {
			consider(ts, false)
		}
	}
	if hasDef {
		if !hasPos || defStart.Before(posStart) {
			posStart = defStart
			hasPos = true
		}
	} else if !hasPos {
		posStart = minStart
		hasPos = true
	}
	return defStart, hasDef, posStart, hasPos
}

func reviewFlowWorkStageAfter(stage string, rework bool, tr loadedTransition) (string, bool) {
	switch tr.Action {
	case domain.CardTransitionActionRework:
		return tr.To, true
	case domain.CardTransitionActionResubmit,
		domain.CardTransitionActionAccept,
		domain.CardTransitionActionSubmit,
		domain.CardTransitionActionStart,
		domain.CardTransitionActionCloseDone,
		domain.CardTransitionActionApproveConsultation:
		return tr.To, false
	case domain.CardTransitionActionStageAdvance, domain.CardTransitionActionDependencyInvalidated:
		return tr.To, rework
	default:
		return tr.To, false
	}
}

func reviewFlowIsWorkState(stage string, rework bool) bool {
	return isDeveloperWorkStage(stage) || (domain.CardReviewStage(stage) && rework)
}

func cardNonWorkStageIntervals(req loadedRequest, c loadedCard, trs []loadedTransition, start, horizon time.Time) (definite, possible []timeInterval) {
	full := []timeInterval{{start: start, end: horizon}}
	if len(trs) == 0 {
		if cardWorkStageRunnable(req, c) || (!req.UsesReviewFlow() && isDeveloperWorkStage(c.State)) {
			return nil, nil
		}
		return nil, full
	}
	addNonWork := func(segStart, segEnd time.Time, isWork bool, target *[]timeInterval) {
		if isWork {
			return
		}
		if segStart.Before(start) {
			segStart = start
		}
		if segEnd.After(horizon) {
			segEnd = horizon
		}
		if segEnd.After(segStart) {
			*target = append(*target, timeInterval{start: segStart, end: segEnd})
		}
	}
	addNonWork(start, trs[0].CreatedAt, isDeveloperWorkStage(trs[0].From), &definite)
	addNonWork(start, trs[0].CreatedAt, isDeveloperWorkStage(trs[0].From), &possible)
	rework := false
	curWorkLive := isDeveloperWorkStage(c.State)
	if req.UsesReviewFlow() {
		curWorkLive = reviewFlowIsWorkState(c.State, c.ReviewStatus == domain.CardReviewStatusReworkRequested)
	}
	for i, tr := range trs {
		segStart := tr.CreatedAt
		segEnd := horizon
		if i+1 < len(trs) {
			segEnd = trs[i+1].CreatedAt
		}
		if segEnd.Before(segStart) {
			segEnd = segStart
		}
		var segWork bool
		if req.UsesReviewFlow() {
			var st string
			st, rework = reviewFlowWorkStageAfter(tr.To, rework, tr)
			segWork = reviewFlowIsWorkState(st, rework)
		} else {
			segWork = isDeveloperWorkStage(tr.To)
		}
		if i == len(trs)-1 && curWorkLive != segWork {
			addNonWork(segStart, segEnd, false, &possible)
			continue
		}
		addNonWork(segStart, segEnd, segWork, &definite)
		addNonWork(segStart, segEnd, segWork, &possible)
	}
	return definite, possible
}

func depUnfinishedIntervalsForQueued(req loadedRequest, dep loadedCard, exists bool, trs []loadedTransition, start, horizon time.Time) (definite, possible []timeInterval) {
	definite, possible = depUnfinishedIntervals(req.ProtocolVersion, dep, exists, trs, start, horizon)
	if !req.UsesReviewFlow() && exists && len(trs) > 0 && trs[0].From == "done" && trs[0].CreatedAt.After(start) {
		end := trs[0].CreatedAt
		if end.After(horizon) {
			end = horizon
		}
		if end.After(start) {
			possible = append(possible, timeInterval{start: start, end: end})
		}
	}
	return definite, possible
}

func developerWorkEligibleIntervals(a loadedAssignment, req loadedRequest, c loadedCard, ds metricsDataset, consumedAt *time.Time, minStart, horizon time.Time) (definite, possible []timeInterval) {
	full := []timeInterval{{start: minStart, end: horizon}}
	defWake, hasDefWake, posWake, hasPosWake := developerWorkWakeBounds(a, req, c, ds, consumedAt, minStart, horizon)
	defNonStage, posNonStage := cardNonWorkStageIntervals(req, c, ds.transitions[c.ID], minStart, horizon)

	var defExcl, posExcl []timeInterval
	if !hasDefWake {
		defExcl = append(defExcl, full...)
	} else if defWake.After(minStart) {
		defExcl = append(defExcl, timeInterval{start: minStart, end: defWake})
	}
	if !hasPosWake {
		posExcl = append(posExcl, full...)
	} else if posWake.After(minStart) {
		posExcl = append(posExcl, timeInterval{start: minStart, end: posWake})
	}
	if req.StartedAt != nil && req.StartedAt.After(minStart) {
		startedExcl := timeInterval{start: minStart, end: *req.StartedAt}
		defExcl = append(defExcl, startedExcl)
		posExcl = append(posExcl, startedExcl)
	}
	defExcl = append(defExcl, posNonStage...)
	posExcl = append(posExcl, defNonStage...)
	for _, seg := range cardDependencySegments(c, ds.transitions[c.ID]) {
		segStart, segEnd, ok := clipIntervalBounds(minStart, horizon, seg)
		if !ok {
			continue
		}
		for _, depID := range seg.deps {
			dep, exists := ds.cardByID[depID]
			defUnf, posUnf := depUnfinishedIntervalsForQueued(req, dep, exists, ds.transitions[depID], segStart, segEnd)
			defExcl = append(defExcl, posUnf...)
			posExcl = append(posExcl, defUnf...)
		}
	}
	return subtractIntervals(full, defExcl), subtractIntervals(full, posExcl)
}

func resolveDirectedDeveloperQueuedSince(a loadedAssignment, req loadedRequest, ds metricsDataset, consumedAt, idleFloor *time.Time, asOf time.Time) *time.Time {
	dirSince, dirOK := earliestDirectedWake(a, ds, consumedAt, asOf)
	if !dirOK {
		return nil
	}
	c, exists := ds.cardByID[a.Participant]
	if a.Wake <= a.Consumed || req.State != "in_progress" || !exists || c.Consultation == domain.CardConsultationPending {
		finalSince, ok := applyQueuedSuppressionFloors(dirSince, a, ds, idleFloor, asOf)
		if !ok {
			return nil
		}
		return &finalSince
	}
	minStart, horizon := developerQueuedBounds(req, c, ds, consumedAt, idleFloor, dirSince, asOf)
	defWork, posWork := developerWorkEligibleIntervals(a, req, c, ds, consumedAt, minStart, horizon)
	directedIV := timeInterval{start: dirSince, end: horizon}
	defStart, okDef := continuousWaitStart(append(defWork, directedIV), horizon)
	posStart, okPos := continuousWaitStart(append(posWork, directedIV), horizon)
	if !okDef || !okPos {
		return nil
	}
	defFinal, okDef := applyQueuedSuppressionFloors(defStart, a, ds, idleFloor, asOf)
	posFinal, okPos := applyQueuedSuppressionFloors(posStart, a, ds, idleFloor, asOf)
	if !okDef || !okPos || !defFinal.Equal(posFinal) {
		return nil
	}
	return &defFinal
}

func resolveWorkWakeSince(a loadedAssignment, req loadedRequest, ds metricsDataset, timelines map[string]cardTimeline, consumedAt *time.Time, asOf time.Time) (active bool, since time.Time, ok bool) {
	if a.Wake <= a.Consumed {
		return false, time.Time{}, true
	}
	if a.Participant == domain.Coordinator {
		wSince, wOK := earliestCoordinatorWorkWake(req, ds, consumedAt, asOf)
		return true, wSince, wOK
	}
	c, exists := ds.cardByID[a.Participant]
	if !exists || req.State != "in_progress" || !cardWorkStageRunnable(req, c) || !cardDepsReady(req, c, ds) {
		return false, time.Time{}, true
	}
	wSince, wOK := earliestDeveloperWorkWake(a, req, c, ds, timelines, consumedAt, asOf)
	return true, wSince, wOK
}

func resolveQueuedSince(a loadedAssignment, req loadedRequest, ds metricsDataset, timelines map[string]cardTimeline, turns []loadedTurn, asOf time.Time) *time.Time {
	consumedAt, idleFloor, ok := queuedConsumptionBoundary(a, turns)
	if !ok {
		return nil
	}
	if a.Directed && a.Participant != domain.Coordinator {
		return resolveDirectedDeveloperQueuedSince(a, req, ds, consumedAt, idleFloor, asOf)
	}
	var hasEligible bool
	var eligibleSince time.Time
	if a.Directed {
		dirSince, dirOK := earliestDirectedWake(a, ds, consumedAt, asOf)
		if !dirOK {
			return nil
		}
		eligibleSince = dirSince
		hasEligible = true
	}
	workActive, wSince, wOK := resolveWorkWakeSince(a, req, ds, timelines, consumedAt, asOf)
	if !wOK {
		return nil
	}
	if workActive && (!hasEligible || wSince.Before(eligibleSince)) {
		eligibleSince = wSince
		hasEligible = true
	}
	if !hasEligible {
		return nil
	}
	finalSince, ok := applyQueuedSuppressionFloors(eligibleSince, a, ds, idleFloor, asOf)
	if !ok {
		return nil
	}
	return &finalSince
}

func buildLiveOwnerWaits(ds metricsDataset, asOf time.Time) []LiveOwnerWaitItem {
	items := []LiveOwnerWaitItem{}
	for _, req := range ds.requests {
		if domain.IsRequestClosed(req.State) {
			continue
		}
		for _, d := range ds.decisions[req.ID] {
			if d.Answered || d.CreatedAt.After(asOf) {
				continue
			}
			items = append(items, LiveOwnerWaitItem{
				ProjectID:   req.ProjectID,
				RequestID:   req.ID,
				DecisionID:  d.ID,
				Author:      d.Author,
				CreatedAt:   d.CreatedAt.Format(time.RFC3339Nano),
				ElapsedMS:   max(int64(0), asOf.Sub(d.CreatedAt).Milliseconds()),
				BlockerKind: "owner_decision",
			})
		}
	}
	return items
}

func cardCurrentActiveStart(c loadedCard, trs []loadedTransition) (time.Time, bool) {
	if c.CreatedAt == nil {
		return time.Time{}, false
	}
	activeStart := *c.CreatedAt
	inDone := len(trs) > 0 && trs[0].From == "done"
	for _, tr := range trs {
		if tr.To == "done" {
			inDone = true
			continue
		}
		if inDone || tr.From == "done" {
			inDone = false
			if tr.CreatedAt.After(activeStart) {
				activeStart = tr.CreatedAt
			}
		}
	}
	if inDone {
		return time.Time{}, false
	}
	return activeStart, true
}

func liveDepWaitHorizon(c loadedCard, ds metricsDataset, start, asOf time.Time) time.Time {
	horizon := asOf
	if start.After(horizon) {
		horizon = start
	}
	for _, tr := range ds.transitions[c.ID] {
		if tr.CreatedAt.After(horizon) {
			horizon = tr.CreatedAt
		}
	}
	for _, seg := range cardDependencySegments(c, ds.transitions[c.ID]) {
		for _, depID := range seg.deps {
			for _, tr := range ds.transitions[depID] {
				if tr.CreatedAt.After(horizon) {
					horizon = tr.CreatedAt
				}
			}
		}
	}
	return horizon.Add(time.Nanosecond)
}

func depUnfinishedIntervals(protocolVersion string, dep loadedCard, exists bool, trs []loadedTransition, start, horizon time.Time) (definite, possible []timeInterval) {
	full := []timeInterval{{start: start, end: horizon}}
	if !exists {
		return full, full
	}
	if domain.ProtocolUsesReviewFlow(protocolVersion) {
		return reviewFlowDepUnfinishedIntervals(dep, trs, start, horizon)
	}
	if len(trs) == 0 {
		if dep.State == "done" {
			return nil, full
		}
		return full, full
	}
	addSeg := func(segStart, segEnd time.Time, state string, target *[]timeInterval) {
		if state == "done" {
			return
		}
		if segStart.Before(start) {
			segStart = start
		}
		if segEnd.After(horizon) {
			segEnd = horizon
		}
		if segEnd.After(segStart) {
			*target = append(*target, timeInterval{start: segStart, end: segEnd})
		}
	}
	addSeg(start, trs[0].CreatedAt, trs[0].From, &definite)
	addSeg(start, trs[0].CreatedAt, trs[0].From, &possible)
	for i, tr := range trs {
		segStart := tr.CreatedAt
		segEnd := horizon
		if i+1 < len(trs) {
			segEnd = trs[i+1].CreatedAt
		}
		if segEnd.Before(segStart) {
			segEnd = segStart
		}
		if i == len(trs)-1 && dep.State == "done" && tr.To != "done" {
			addSeg(segStart, segEnd, tr.To, &possible)
			continue
		}
		if i == len(trs)-1 && dep.State != "done" && tr.To == "done" {
			addSeg(segStart, segEnd, dep.State, &possible)
			continue
		}
		addSeg(segStart, segEnd, tr.To, &definite)
		addSeg(segStart, segEnd, tr.To, &possible)
	}
	return definite, possible
}

func reviewFlowDepUnfinishedIntervals(dep loadedCard, trs []loadedTransition, start, horizon time.Time) (definite, possible []timeInterval) {
	full := []timeInterval{{start: start, end: horizon}}
	liveReady := dep.State == "done" || dep.toDomainCard().HasValidAcceptance()
	if len(trs) == 0 {
		if liveReady {
			return nil, full
		}
		return full, full
	}
	addUnaccepted := func(segStart, segEnd time.Time, ready bool, target *[]timeInterval) {
		if ready {
			return
		}
		if segStart.Before(start) {
			segStart = start
		}
		if segEnd.After(horizon) {
			segEnd = horizon
		}
		if segEnd.After(segStart) {
			*target = append(*target, timeInterval{start: segStart, end: segEnd})
		}
	}
	addUnaccepted(start, trs[0].CreatedAt, false, &definite)
	addUnaccepted(start, trs[0].CreatedAt, false, &possible)
	accepted := false
	for i, tr := range trs {
		segStart := tr.CreatedAt
		segEnd := horizon
		if i+1 < len(trs) {
			segEnd = trs[i+1].CreatedAt
		}
		if segEnd.Before(segStart) {
			segEnd = segStart
		}
		accepted = reviewFlowTransitionAccepted(accepted, tr)
		if i == len(trs)-1 && liveReady != accepted {
			addUnaccepted(segStart, segEnd, false, &possible)
			continue
		}
		addUnaccepted(segStart, segEnd, accepted, &definite)
		addUnaccepted(segStart, segEnd, accepted, &possible)
	}
	return definite, possible
}

func continuousWaitStart(intervals []timeInterval, horizon time.Time) (time.Time, bool) {
	merged := mergeIntervals(intervals)
	if len(merged) == 0 || !merged[len(merged)-1].end.Equal(horizon) {
		return time.Time{}, false
	}
	return merged[len(merged)-1].start, true
}

func resolveLiveDepWaitStart(req loadedRequest, c loadedCard, ds metricsDataset, asOf time.Time) (time.Time, bool) {
	if !req.HasSupportedProtocol() {
		return time.Time{}, false
	}
	start, ok := cardCurrentActiveStart(c, ds.transitions[c.ID])
	if !ok {
		return time.Time{}, false
	}
	horizon := liveDepWaitHorizon(c, ds, start, asOf)
	var definite, possible []timeInterval
	for _, seg := range cardDependencySegments(c, ds.transitions[c.ID]) {
		segStart, segEnd, ok := clipIntervalBounds(start, horizon, seg)
		if !ok {
			continue
		}
		for _, depID := range seg.deps {
			dep, exists := ds.cardByID[depID]
			def, pos := depUnfinishedIntervals(req.ProtocolVersion, dep, exists, ds.transitions[depID], segStart, segEnd)
			definite = append(definite, def...)
			possible = append(possible, pos...)
		}
	}
	defStart, okDef := continuousWaitStart(definite, horizon)
	posStart, okPos := continuousWaitStart(possible, horizon)
	if !okDef || !okPos || !defStart.Equal(posStart) {
		return time.Time{}, false
	}
	return defStart, true
}

func buildLiveDepWaits(ds metricsDataset, asOf time.Time, cardOnly string) []LiveDependencyWaitItem {
	items := []LiveDependencyWaitItem{}
	domainCardsByReq := make(map[string]map[string]domain.RequestCard)
	for _, c := range ds.cards {
		if cardOnly != "" && c.ID != cardOnly {
			continue
		}
		req, ok := ds.requestByID[c.RequestID]
		if !ok || domain.IsRequestClosed(req.State) || c.State == "done" || len(c.DependsOn) == 0 {
			continue
		}
		var unfinished []string
		switch {
		case !req.HasSupportedProtocol():
			unfinished = append(unfinished, c.DependsOn...)
		case req.UsesReviewFlow():
			domainCards, cached := domainCardsByReq[req.ID]
			if !cached {
				domainCards = metricsRequestDomainCards(req.ID, ds)
				domainCardsByReq[req.ID] = domainCards
			}
			memo := make(map[string]bool, len(domainCards))
			visiting := make(map[string]bool, len(domainCards))
			for _, depID := range c.DependsOn {
				if !cardAcceptanceValidForProtocol(req.ProtocolVersion, depID, domainCards, memo, visiting) {
					unfinished = append(unfinished, depID)
				}
			}
		default:
			for _, depID := range c.DependsOn {
				dep, exists := ds.cardByID[depID]
				if !exists || dep.State != "done" {
					unfinished = append(unfinished, depID)
				}
			}
		}
		if len(unfinished) == 0 {
			continue
		}
		var createdStr *string
		if c.CreatedAt != nil {
			s := c.CreatedAt.Format(time.RFC3339Nano)
			createdStr = &s
		}
		var elapsed *int64
		if waitStart, ok := resolveLiveDepWaitStart(req, c, ds, asOf); ok {
			ms := max(int64(0), asOf.Sub(waitStart).Milliseconds())
			elapsed = &ms
		}
		items = append(items, LiveDependencyWaitItem{
			ProjectID:              req.ProjectID,
			RequestID:              c.RequestID,
			CardID:                 c.ID,
			Stage:                  c.State,
			UnfinishedDependencies: unfinished,
			CreatedAt:              createdStr,
			ElapsedMS:              elapsed,
			BlockerKind:            "unfinished_dependencies",
		})
	}
	return items
}

func buildLiveCounts(ds metricsDataset, timelines map[string]cardTimeline, live LiveMetrics, asOf time.Time, cardOnly string) LiveCounts {
	liveWin := resolvedWindow{asOf: asOf, endAt: asOf}
	blockedReqs := make(map[string]bool)
	for _, b := range live.Blocked {
		blockedReqs[b.RequestID] = true
	}
	ownerWaitReqs := make(map[string]bool)
	for _, w := range live.WaitingForOwner {
		ownerWaitReqs[w.RequestID] = true
	}
	reqBacklog, _ := computeRequestBacklog(ds.requests, liveWin)
	var cards []loadedCard
	if cardOnly != "" {
		if c, ok := ds.cardByID[cardOnly]; ok {
			cards = []loadedCard{c}
		}
	} else {
		cards = ds.cards
	}
	cardBacklog, _ := computeCardBacklog(cards, timelines, liveWin)
	return LiveCounts{
		RunningAssignments:       len(live.Running),
		QueuedAssignments:        len(live.Queued),
		BlockedAssignments:       len(live.Blocked),
		BlockedRequests:          len(blockedReqs),
		WaitingForOwnerDecisions: len(live.WaitingForOwner),
		WaitingForOwnerRequests:  len(ownerWaitReqs),
		DependencyWaitingCards:   len(live.DependencyWaiting),
		OpenRequests:             reqBacklog,
		OpenCards:                cardBacklog,
	}
}

func emptyStageBacklogMap() map[string]int {
	m := make(map[string]int, len(activeCardStages))
	for _, s := range activeCardStages {
		m[s] = 0
	}
	return m
}

func computeRequestBacklog(requests []loadedRequest, w resolvedWindow) (RequestBacklog, durationAccumulator) {
	var backlog RequestBacklog
	var elapsed durationAccumulator
	for _, r := range requests {
		if (r.terminalNonDoneAt() != nil && w.beforeEnd(*r.terminalNonDoneAt())) || !w.requestInBacklog(r.CreatedAt, r.CompletedAt) {
			continue
		}
		backlog.Total++
		elapsed.addKnown(w.endAt.Sub(r.CreatedAt).Milliseconds())
		switch requestStateAtEnd(r, w) {
		case "todo":
			backlog.Todo++
		case "in_progress":
			backlog.InProgress++
		default:
			backlog.UnknownState++
		}
	}
	return backlog, elapsed
}

func computeCardBacklog(cards []loadedCard, timelines map[string]cardTimeline, w resolvedWindow) (CardBacklog, durationAccumulator) {
	backlog := CardBacklog{ByStage: emptyStageBacklogMap()}
	var elapsed durationAccumulator
	for _, c := range cards {
		tl := timelines[c.ID]
		stage, exists, known := tl.stageAtBacklog(w)
		if !known {
			backlog.UnknownExistenceCards++
			continue
		}
		if !exists || stage == "done" {
			continue
		}
		backlog.Total++
		backlog.ByStage[stage]++
		if c.CreatedAt == nil {
			backlog.UnknownCreatedAtCards++
			elapsed.addUnknown()
		} else {
			elapsed.addKnown(w.endAt.Sub(*c.CreatedAt).Milliseconds())
		}
	}
	return backlog, elapsed
}

func lastTurnEnd(turns []loadedTurn) *time.Time {
	if len(turns) == 0 {
		return nil
	}
	last := turns[len(turns)-1]
	if last.EndedAt != nil {
		return last.EndedAt
	}
	return last.ReconciledAt
}

func requestQueueInterval(r loadedRequest, w resolvedWindow) (iv timeInterval, known bool, relevant bool) {
	if !w.beforeEnd(r.CreatedAt) {
		return timeInterval{}, true, false
	}
	if r.State == "todo" {
		iv = timeInterval{start: r.CreatedAt, end: w.asOf}
		return iv, true, intervalOverlapsWindow(iv, w)
	}
	if r.StartedAt != nil {
		end := *r.StartedAt
		if end.Before(r.CreatedAt) {
			end = r.CreatedAt
		}
		iv = timeInterval{start: r.CreatedAt, end: end}
		return iv, true, intervalOverlapsWindow(iv, w)
	}
	if r.RejectedAt != nil {
		end := *r.RejectedAt
		if end.Before(r.CreatedAt) {
			end = r.CreatedAt
		}
		iv = timeInterval{start: r.CreatedAt, end: end}
		return iv, true, intervalOverlapsWindow(iv, w)
	}
	if w.from != nil && r.CompletedAt != nil && !r.CompletedAt.After(*w.from) {
		return timeInterval{}, true, false
	}
	if w.from != nil && !w.endAt.After(*w.from) {
		return timeInterval{}, true, false
	}
	return timeInterval{}, false, true
}

func computeCardIntervalsInWindow(c loadedCard, timelines map[string]cardTimeline, w resolvedWindow) (
	stageClipped map[string][]timeInterval,
	unknownStages map[string]bool,
	queueIntervals []timeInterval,
	depWaitIntervals []timeInterval,
	queueUnknown bool,
	depUnknown bool,
) {
	tl := timelines[c.ID]
	stageClipped = make(map[string][]timeInterval, len(activeCardStages))
	unknownStages = make(map[string]bool)
	for _, s := range activeCardStages {
		stageClipped[s] = clipIntervals(tl.stages[s], w)
		if tl.hasUnknownStageInWindow(s, w) {
			unknownStages[s] = true
		}
	}
	planned := stageClipped["planned"]
	plannedUnknown := unknownStages["planned"]
	if plannedUnknown {
		queueUnknown = true
	}
	segs := cardDependencySegments(c, tl.transitions)
	if len(segs) == 1 && len(segs[0].deps) == 0 {
		return stageClipped, unknownStages, planned, nil, queueUnknown, false
	}
	var unfinished []timeInterval
	for _, seg := range segs {
		if len(seg.deps) == 0 {
			continue
		}
		segPlanned := clipIntervalsToSegment(planned, seg)
		segPlannedUnknown := plannedUnknown && tl.unknownStartStage == "planned" &&
			(seg.start == nil || !tl.unknownStartBounded || tl.unknownStartEnd.After(*seg.start))
		if segPlannedUnknown {
			depUnknown = true
		}
		for _, depID := range seg.deps {
			depTL, ok := timelines[depID]
			if !ok {
				unfinished = append(unfinished, segPlanned...)
				continue
			}
			depReady, depUnknownTime := depTL.dependencyAvailableIntervals()
			if depUnknownTime {
				if len(segPlanned) > 0 || segPlannedUnknown {
					depUnknown = true
				}
				if len(segPlanned) > 0 {
					queueUnknown = true
				}
				continue
			}
			unfinished = append(unfinished, subtractIntervals(segPlanned, depReady)...)
		}
	}
	depWaitIntervals = mergeIntervals(unfinished)
	queueIntervals = subtractIntervals(planned, depWaitIntervals)
	return stageClipped, unknownStages, queueIntervals, depWaitIntervals, queueUnknown, depUnknown
}

type stageAccumulator struct {
	totalMS map[string]int64
	known   map[string]int
	unknown map[string]int
}

func newStageAccumulator() stageAccumulator {
	return stageAccumulator{
		totalMS: make(map[string]int64, len(activeCardStages)),
		known:   make(map[string]int, len(activeCardStages)),
		unknown: make(map[string]int, len(activeCardStages)),
	}
}

func (sa *stageAccumulator) addCard(tl cardTimeline, stageClipped map[string][]timeInterval, unknownStages map[string]bool, w resolvedWindow) {
	for _, s := range activeCardStages {
		clipped := stageClipped[s]
		unknown := unknownStages[s]
		touched := unknown || len(clipped) > 0
		if !touched {
			for _, raw := range tl.stages[s] {
				if intervalOverlapsWindow(raw, w) {
					touched = true
					break
				}
			}
		}
		if !touched {
			continue
		}
		if unknown {
			sa.unknown[s]++
			continue
		}
		sa.known[s]++
		sa.totalMS[s] += sumIntervalsMS(clipped)
	}
}

func (sa stageAccumulator) metrics() map[string]StageTimeMetric {
	out := make(map[string]StageTimeMetric, len(activeCardStages))
	for _, s := range activeCardStages {
		k := sa.known[s]
		u := sa.unknown[s]
		m := StageTimeMetric{KnownCards: k, UnknownCards: u}
		if k > 0 || u == 0 {
			v := sa.totalMS[s]
			m.TotalMS = &v
		}
		out[s] = m
	}
	return out
}

func singleStageMetric(intervals []timeInterval, unknown bool) StageTimeMetric {
	if unknown {
		return StageTimeMetric{UnknownCards: 1}
	}
	ms := sumIntervalsMS(intervals)
	return StageTimeMetric{TotalMS: &ms, KnownCards: 1}
}

type cardFlowAggregator struct {
	cardsIncoming        int
	cardsIncomingUnknown int
	cardsCompleted       int
	cardsCompletedUnk    int
	compLead             durationAccumulator
	queuePeriod          durationAccumulator
	depPeriod            durationAccumulator
	stages               stageAccumulator
}

func aggregateCardsFlow(cards []loadedCard, timelines map[string]cardTimeline, w resolvedWindow) cardFlowAggregator {
	agg := cardFlowAggregator{stages: newStageAccumulator()}
	for _, c := range cards {
		if c.CreatedAt == nil {
			agg.cardsIncomingUnknown++
		} else if w.containsTime(*c.CreatedAt) {
			agg.cardsIncoming++
		}
		tl := timelines[c.ID]
		if c.State == "done" {
			if tl.completedAt != nil && w.containsTime(*tl.completedAt) {
				agg.cardsCompleted++
				if c.CreatedAt == nil {
					agg.compLead.addUnknown()
				} else {
					agg.compLead.addKnown(tl.completedAt.Sub(*c.CreatedAt).Milliseconds())
				}
			} else if tl.completedUnknownTime {
				agg.cardsCompletedUnk++
			}
		}
		stageClipped, unknownStages, queueIVs, depIVs, queueUnk, depUnk := computeCardIntervalsInWindow(c, timelines, w)
		agg.stages.addCard(tl, stageClipped, unknownStages, w)
		plannedTouched := unknownStages["planned"] || len(stageClipped["planned"]) > 0
		if !plannedTouched {
			for _, raw := range tl.stages["planned"] {
				if intervalOverlapsWindow(raw, w) {
					plannedTouched = true
					break
				}
			}
		}
		if plannedTouched {
			if queueUnk {
				agg.queuePeriod.addUnknown()
			} else {
				agg.queuePeriod.addKnown(sumIntervalsMS(queueIVs))
			}
			if depUnk {
				agg.depPeriod.addUnknown()
			} else {
				agg.depPeriod.addKnown(sumIntervalsMS(depIVs))
			}
		}
	}
	return agg
}

func buildProjectFlow(ds metricsDataset, timelines map[string]cardTimeline, w resolvedWindow) ProjectFlow {
	var reqIncoming, reqCompleted int
	var compReqLead, compReqQueue, reqQueuePeriod durationAccumulator

	for _, r := range ds.requests {
		if w.containsTime(r.CreatedAt) {
			reqIncoming++
		}
		if r.State == "done" && r.CompletedAt != nil && w.containsTime(*r.CompletedAt) {
			reqCompleted++
			compReqLead.addKnown(r.CompletedAt.Sub(r.CreatedAt).Milliseconds())
			if r.StartedAt != nil {
				compReqQueue.addKnown(r.StartedAt.Sub(r.CreatedAt).Milliseconds())
			} else {
				compReqQueue.addUnknown()
			}
		}
		if iv, known, relevant := requestQueueInterval(r, w); relevant {
			if !known {
				reqQueuePeriod.addUnknown()
			} else if clipped, ok := clipInterval(iv, w); ok {
				reqQueuePeriod.addKnown(clipped.end.Sub(clipped.start).Milliseconds())
			} else {
				reqQueuePeriod.addKnown(0)
			}
		}
	}

	reqBacklog, openReqElapsed := computeRequestBacklog(ds.requests, w)
	cardBacklog, openCardElapsed := computeCardBacklog(ds.cards, timelines, w)
	cardAgg := aggregateCardsFlow(ds.cards, timelines, w)

	return ProjectFlow{
		RequestsIncoming:            reqIncoming,
		RequestsCompleted:           reqCompleted,
		RequestsBacklog:             reqBacklog,
		CardsIncoming:               cardAgg.cardsIncoming,
		CardsIncomingUnknownCreated: cardAgg.cardsIncomingUnknown,
		CardsCompleted:              cardAgg.cardsCompleted,
		CardsCompletedUnknownTime:   cardAgg.cardsCompletedUnk,
		CardsBacklog:                cardBacklog,
		CompletedRequestLeadTime:    compReqLead.summary(),
		OpenRequestElapsed:          openReqElapsed.summary(),
		CompletedRequestQueueTime:   compReqQueue.summary(),
		RequestQueueTimeInPeriod:    reqQueuePeriod.summary(),
		CompletedCardLeadTime:       cardAgg.compLead.summary(),
		OpenCardElapsed:             openCardElapsed.summary(),
		CardQueueTimeInPeriod:       cardAgg.queuePeriod.summary(),
		CardDependencyWaitInPeriod:  cardAgg.depPeriod.summary(),
		CardStageTime:               cardAgg.stages.metrics(),
	}
}

func requestStateAtEnd(req loadedRequest, w resolvedWindow) string {
	if !w.beforeEnd(req.CreatedAt) {
		return "not_created"
	}
	if req.ExternalClosedAt != nil && w.beforeEnd(*req.ExternalClosedAt) {
		return domain.RequestClosedExternal
	}
	if req.RejectedAt != nil && w.beforeEnd(*req.RejectedAt) {
		return domain.RequestPlanRejected
	}
	if req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt) {
		return "done"
	}
	if req.StartedAt != nil {
		if w.beforeEnd(*req.StartedAt) {
			return "in_progress"
		}
		return "todo"
	}
	if req.State == "todo" || (req.RejectedAt != nil && !w.beforeEnd(*req.RejectedAt)) {
		return "todo"
	}
	if !w.strictEnd && req.CompletedAt == nil && req.State == "in_progress" {
		return "in_progress"
	}
	return "unknown"
}

func requestQueuePeriodMS(req loadedRequest, w resolvedWindow) *int64 {
	iv, known, relevant := requestQueueInterval(req, w)
	if !relevant {
		zero := int64(0)
		return &zero
	}
	if !known {
		return nil
	}
	if clipped, ok := clipInterval(iv, w); ok {
		ms := clipped.end.Sub(clipped.start).Milliseconds()
		return &ms
	}
	zero := int64(0)
	return &zero
}

func buildRequestFlow(req loadedRequest, ds metricsDataset, timelines map[string]cardTimeline, w resolvedWindow) RequestFlow {
	state := requestStateAtEnd(req, w)
	var startedStr, completedStr, closedStr, rejectedStr *string
	var leadMS, openMS, queueTotalMS, queuePeriodMS *int64
	if state != "not_created" {
		if req.StartedAt != nil && w.beforeEnd(*req.StartedAt) {
			s := req.StartedAt.Format(time.RFC3339Nano)
			startedStr = &s
		}
		switch {
		case req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt):
			s := req.CompletedAt.Format(time.RFC3339Nano)
			completedStr = &s
			ms := max(int64(0), req.CompletedAt.Sub(req.CreatedAt).Milliseconds())
			leadMS = &ms
		case state == domain.RequestClosedExternal:
			s := req.ExternalClosedAt.Format(time.RFC3339Nano)
			closedStr = &s
		case state == domain.RequestPlanRejected:
			if req.RejectedAt != nil {
				s := req.RejectedAt.Format(time.RFC3339Nano)
				rejectedStr = &s
			}
		default:
			ms := max(int64(0), w.endAt.Sub(req.CreatedAt).Milliseconds())
			openMS = &ms
		}
		switch {
		case state == "todo":
			ms := max(int64(0), w.endAt.Sub(req.CreatedAt).Milliseconds())
			queueTotalMS = &ms
		case req.StartedAt != nil && w.beforeEnd(*req.StartedAt):
			ms := max(int64(0), req.StartedAt.Sub(req.CreatedAt).Milliseconds())
			queueTotalMS = &ms
		case state == domain.RequestPlanRejected && req.RejectedAt != nil && w.beforeEnd(*req.RejectedAt):
			ms := max(int64(0), req.RejectedAt.Sub(req.CreatedAt).Milliseconds())
			queueTotalMS = &ms
		}
		queuePeriodMS = requestQueuePeriodMS(req, w)
	} else {
		zero := int64(0)
		queuePeriodMS = &zero
	}

	cardBacklog, openCardElapsed := computeCardBacklog(ds.cards, timelines, w)
	cardAgg := aggregateCardsFlow(ds.cards, timelines, w)

	return RequestFlow{
		State:                       state,
		CreatedAt:                   req.CreatedAt.Format(time.RFC3339Nano),
		StartedAt:                   startedStr,
		CompletedAt:                 completedStr,
		ExternalClosedAt:            closedStr,
		RejectedAt:                  rejectedStr,
		LeadTimeMS:                  leadMS,
		OpenElapsedMS:               openMS,
		QueueTimeTotalMS:            queueTotalMS,
		QueueTimeInPeriodMS:         queuePeriodMS,
		CardsIncoming:               cardAgg.cardsIncoming,
		CardsIncomingUnknownCreated: cardAgg.cardsIncomingUnknown,
		CardsCompleted:              cardAgg.cardsCompleted,
		CardsCompletedUnknownTime:   cardAgg.cardsCompletedUnk,
		CardsBacklog:                cardBacklog,
		CompletedCardLeadTime:       cardAgg.compLead.summary(),
		OpenCardElapsed:             openCardElapsed.summary(),
		CardQueueTimeInPeriod:       cardAgg.queuePeriod.summary(),
		CardDependencyWaitInPeriod:  cardAgg.depPeriod.summary(),
		CardStageTime:               cardAgg.stages.metrics(),
	}
}

func buildCardFlow(card loadedCard, timelines map[string]cardTimeline, w resolvedWindow) CardFlow {
	tl := timelines[card.ID]
	var createdStr, completedStr *string
	if card.CreatedAt != nil {
		s := card.CreatedAt.Format(time.RFC3339Nano)
		createdStr = &s
	}
	var state string
	s, exists, known, completedAt := tl.stateAtEnd(w)
	switch {
	case !known:
		state = "unknown"
	case !exists:
		state = "not_created"
	default:
		state = s
	}
	var leadMS, openMS *int64
	if state == "done" {
		if completedAt != nil {
			cs := completedAt.Format(time.RFC3339Nano)
			completedStr = &cs
			if card.CreatedAt != nil {
				ms := max(int64(0), completedAt.Sub(*card.CreatedAt).Milliseconds())
				leadMS = &ms
			}
		}
	} else if known && exists && card.CreatedAt != nil && (tl.externalClosedAt == nil || !w.beforeEnd(*tl.externalClosedAt)) {
		ms := max(int64(0), w.endAt.Sub(*card.CreatedAt).Milliseconds())
		openMS = &ms
	}
	stageClipped, unknownStages, queueIVs, depIVs, queueUnk, depUnk := computeCardIntervalsInWindow(card, timelines, w)
	sa := newStageAccumulator()
	sa.addCard(tl, stageClipped, unknownStages, w)
	stageMetrics := sa.metrics()
	plannedMetric := stageMetrics["planned"]
	plannedTouched := plannedMetric.KnownCards > 0 || plannedMetric.UnknownCards > 0
	var queueMetric, depMetric StageTimeMetric
	if plannedTouched {
		queueMetric = singleStageMetric(queueIVs, queueUnk)
		depMetric = singleStageMetric(depIVs, depUnk)
	} else {
		zero := int64(0)
		queueMetric = StageTimeMetric{TotalMS: &zero}
		depMetric = StageTimeMetric{TotalMS: &zero}
	}
	return CardFlow{
		State:                  state,
		DependsOn:              append([]string{}, card.DependsOn...),
		CreatedAt:              createdStr,
		CompletedAt:            completedStr,
		LeadTimeMS:             leadMS,
		OpenElapsedMS:          openMS,
		StageTime:              stageMetrics,
		QueueTimeInPeriod:      queueMetric,
		DependencyWaitInPeriod: depMetric,
	}
}

func buildRequestCardSummaries(ds metricsDataset, timelines map[string]cardTimeline, w resolvedWindow) []RequestCardSummary {
	out := make([]RequestCardSummary, 0, len(ds.cards))
	for _, c := range ds.cards {
		flow := buildCardFlow(c, timelines, w)
		turns := filterTurnsByCard(ds.turns, c.ID)
		out = append(out, RequestCardSummary{
			CardID:                 c.ID,
			State:                  flow.State,
			DependsOn:              flow.DependsOn,
			CreatedAt:              flow.CreatedAt,
			CompletedAt:            flow.CompletedAt,
			LeadTimeMS:             flow.LeadTimeMS,
			OpenElapsedMS:          flow.OpenElapsedMS,
			StageTime:              flow.StageTime,
			QueueTimeInPeriod:      flow.QueueTimeInPeriod,
			DependencyWaitInPeriod: flow.DependencyWaitInPeriod,
			Quality:                buildCardQuality(timelines[c.ID], w),
			DeveloperEffort:        buildEffortMetric(turns, w),
			Usage:                  buildUsage(turns, w),
		})
	}
	return out
}

type effortAccumulator struct {
	claimedTurns         int
	overlappingTurns     int
	openTurns            int
	knownDurationTurns   int
	unknownDurationTurns int
	setupKnownTurns      int
	setupUnknownTurns    int
	promptKnownTurns     int
	promptUnknownTurns   int
	totalIntervals       []timeInterval
	setupIntervals       []timeInterval
	promptIntervals      []timeInterval
}

func (e *effortAccumulator) addTurn(t loadedTurn, w resolvedWindow) bool {
	claimedInWindow := w.containsTime(t.ClaimedAt)
	if t.Status == "closed" && t.EndedAt == nil {
		return e.addReconciledTurn(t, w, claimedInWindow)
	}
	end := w.asOf
	if t.EndedAt != nil {
		end = *t.EndedAt
	}
	totalIV := timeInterval{start: t.ClaimedAt, end: end}
	clippedTotal, hasTotalOverlap := clipInterval(totalIV, w)
	if !claimedInWindow && !hasTotalOverlap && !intervalOverlapsWindow(totalIV, w) {
		return false
	}
	if claimedInWindow {
		e.claimedTurns++
	}
	e.overlappingTurns++
	if t.Status == "open" {
		e.openTurns++
	}
	e.knownDurationTurns++
	if hasTotalOverlap {
		e.totalIntervals = append(e.totalIntervals, clippedTotal)
	}
	e.addSubPhases(t, end, w, claimedInWindow, totalIV, clippedTotal, hasTotalOverlap)
	return true
}

func (e *effortAccumulator) addReconciledTurn(t loadedTurn, w resolvedWindow, claimedInWindow bool) bool {
	if t.PromptStartedAt == nil {
		var uncOverlaps bool
		if t.ReconciledAt != nil {
			uncOverlaps = intervalOverlapsWindow(timeInterval{start: t.ClaimedAt, end: *t.ReconciledAt}, w)
		}
		if !claimedInWindow && !uncOverlaps {
			return false
		}
		if claimedInWindow {
			e.claimedTurns++
		}
		e.overlappingTurns++
		e.unknownDurationTurns++
		e.setupUnknownTurns++
		return true
	}
	setupIV := timeInterval{start: t.ClaimedAt, end: *t.PromptStartedAt}
	setupOverlaps := claimedInWindow || intervalOverlapsWindow(setupIV, w)
	promptEnd := w.asOf
	if t.ReconciledAt != nil {
		promptEnd = *t.ReconciledAt
	}
	if promptEnd.Before(*t.PromptStartedAt) {
		promptEnd = *t.PromptStartedAt
	}
	promptOverlaps := intervalOverlapsWindow(timeInterval{start: *t.PromptStartedAt, end: promptEnd}, w)
	if !claimedInWindow && !setupOverlaps && !promptOverlaps {
		return false
	}
	if claimedInWindow {
		e.claimedTurns++
	}
	e.overlappingTurns++
	e.unknownDurationTurns++
	if setupOverlaps {
		e.setupKnownTurns++
		if cs, ok := clipInterval(setupIV, w); ok {
			e.setupIntervals = append(e.setupIntervals, cs)
		}
	}
	if promptOverlaps {
		e.promptUnknownTurns++
	}
	return true
}

func (e *effortAccumulator) addSubPhases(t loadedTurn, end time.Time, w resolvedWindow, claimedInWindow bool, totalIV, clippedTotal timeInterval, hasTotalOverlap bool) {
	if t.Phase == "setup" && t.PromptStartedAt == nil {
		e.setupKnownTurns++
		if hasTotalOverlap {
			e.setupIntervals = append(e.setupIntervals, clippedTotal)
		}
		return
	}
	if t.PromptStartedAt == nil {
		e.setupUnknownTurns++
		e.promptUnknownTurns++
		return
	}
	setupIV := timeInterval{start: totalIV.start, end: *t.PromptStartedAt}
	if claimedInWindow || intervalOverlapsWindow(setupIV, w) {
		e.setupKnownTurns++
		if cs, ok := clipInterval(setupIV, w); ok {
			e.setupIntervals = append(e.setupIntervals, cs)
		}
	}
	promptIV := timeInterval{start: *t.PromptStartedAt, end: end}
	if intervalOverlapsWindow(promptIV, w) {
		e.promptKnownTurns++
		if cp, ok := clipInterval(promptIV, w); ok {
			e.promptIntervals = append(e.promptIntervals, cp)
		}
	}
}

func optionalMS(known, unknown int, intervals []timeInterval) *int64 {
	if known == 0 && unknown > 0 {
		return nil
	}
	v := sumIntervalsMS(intervals)
	return &v
}

func (e effortAccumulator) metric() EffortMetric {
	var wall *int64
	if e.knownDurationTurns > 0 || e.unknownDurationTurns == 0 {
		v := unionDurationMS(e.totalIntervals)
		wall = &v
	}
	return EffortMetric{
		ClaimedTurns:         e.claimedTurns,
		OverlappingTurns:     e.overlappingTurns,
		OpenTurns:            e.openTurns,
		KnownDurationTurns:   e.knownDurationTurns,
		UnknownDurationTurns: e.unknownDurationTurns,
		TotalMS:              optionalMS(e.knownDurationTurns, e.unknownDurationTurns, e.totalIntervals),
		SetupKnownTurns:      e.setupKnownTurns,
		SetupUnknownTurns:    e.setupUnknownTurns,
		SetupMS:              optionalMS(e.setupKnownTurns, e.setupUnknownTurns, e.setupIntervals),
		PromptKnownTurns:     e.promptKnownTurns,
		PromptUnknownTurns:   e.promptUnknownTurns,
		PromptMS:             optionalMS(e.promptKnownTurns, e.promptUnknownTurns, e.promptIntervals),
		WallClockActiveMS:    wall,
	}
}

func buildEffortMetric(turns []loadedTurn, w resolvedWindow) EffortMetric {
	var acc effortAccumulator
	for _, t := range turns {
		acc.addTurn(t, w)
	}
	return acc.metric()
}

func buildRoleEffort(turns []loadedTurn, w resolvedWindow) RoleEffortSummary {
	var total, coord, dev effortAccumulator
	for _, t := range turns {
		total.addTurn(t, w)
		if t.Role == domain.Coordinator {
			coord.addTurn(t, w)
		} else {
			dev.addTurn(t, w)
		}
	}
	return RoleEffortSummary{
		Total:       total.metric(),
		Coordinator: coord.metric(),
		Developer:   dev.metric(),
	}
}

func collectEventBlockedIntervals(req loadedRequest, ds metricsDataset, w resolvedWindow) []timeInterval {
	events := ds.blockEvents[req.ID]
	if len(events) == 0 {
		return nil
	}
	msgs := ds.messages[req.ID]
	out := make([]timeInterval, 0, len(events))
	for _, ev := range events {
		if ev.Participant == "" || ev.BlockSource == domain.RequestBlockSourceACP {
			continue
		}
		if !w.beforeEnd(ev.OccurredAt) {
			continue
		}
		end := w.asOf
		for _, m := range msgs {
			if m.Author == domain.RequestOwner && m.ReleasedBlock && m.Recipient == ev.Participant &&
				!m.CreatedAt.Before(ev.OccurredAt) && m.CreatedAt.Before(end) {
				end = m.CreatedAt
			}
		}
		if ev.ResolvedAt != nil && w.beforeEnd(*ev.ResolvedAt) && ev.ResolvedAt.Before(end) {
			end = *ev.ResolvedAt
		}
		if iv, ok := clipInterval(timeInterval{start: ev.OccurredAt, end: end}, w); ok {
			out = append(out, iv)
		}
	}
	return out
}

func countUnknownActiveBlockAssignments(reqID string, ds metricsDataset, hasOpenBlockTurn map[string]bool, asOf time.Time) int {
	hasOpenBlockEvent := make(map[string]bool)
	for _, ev := range ds.blockEvents[reqID] {
		if ev.Participant != "" && ev.BlockSource != domain.RequestBlockSourceACP && !isParticipantBlockEventResolved(reqID, ev, ds, nil, asOf) {
			hasOpenBlockEvent[ev.Participant] = true
		}
	}
	unknown := 0
	for _, a := range ds.assignments {
		if a.RequestID == reqID && a.Phase == "blocked" && !hasOpenBlockTurn[a.Participant] && !hasOpenBlockEvent[a.Participant] {
			unknown++
		}
	}
	return unknown
}

func collectRequestWaitIntervals(req loadedRequest, ds metricsDataset, w resolvedWindow) (decIVs, blockIVs, eventBlockIVs []timeInterval, unknownBlocks int) {
	if w.startsAtOrAfter(req.terminalNonDoneAt()) {
		return nil, nil, nil, 0
	}
	w.asOf = req.externalClosureHorizon(w.asOf)
	for _, d := range ds.decisions[req.ID] {
		end := w.asOf
		if d.Answered && d.AnsweredAt != nil {
			end = *d.AnsweredAt
		}
		if end.Before(d.CreatedAt) {
			end = d.CreatedAt
		}
		if clipped, ok := clipInterval(timeInterval{start: d.CreatedAt, end: end}, w); ok {
			decIVs = append(decIVs, clipped)
		}
	}
	hasOpenBlockTurn := make(map[string]bool)
	for _, t := range ds.turns {
		if t.RequestID != req.ID || !t.Blocked {
			continue
		}
		if t.UnblockedAt == nil {
			hasOpenBlockTurn[t.Participant] = true
		}
		if iv, ok := turnBlockedInterval(t, w); ok {
			blockIVs = append(blockIVs, iv)
		}
	}
	eventBlockIVs = collectEventBlockedIntervals(req, ds, w)
	unknownBlocks = countUnknownActiveBlockAssignments(req.ID, ds, hasOpenBlockTurn, w.asOf)
	return decIVs, blockIVs, eventBlockIVs, unknownBlocks
}

func turnBlockedInterval(t loadedTurn, w resolvedWindow) (timeInterval, bool) {
	start := t.blockStartedAt()
	if start == nil {
		return timeInterval{}, false
	}
	end := w.asOf
	if t.UnblockedAt != nil {
		end = *t.UnblockedAt
	}
	if end.Before(*start) {
		end = *start
	}
	return clipInterval(timeInterval{start: *start, end: end}, w)
}

func waitMetricFromIntervals(decIVs, blockIVs, eventBlockIVs []timeInterval, unknownBlocks int) WaitMetric {
	ownerMS := unionDurationMS(decIVs)
	blockedMS := unionDurationMS(blockIVs)
	eventBlockedMS := unionDurationMS(eventBlockIVs)
	totalBlocks := make([]timeInterval, 0, len(blockIVs)+len(eventBlockIVs))
	totalBlocks = append(totalBlocks, blockIVs...)
	totalBlocks = append(totalBlocks, eventBlockIVs...)
	totalBlockedMS := unionDurationMS(totalBlocks)
	combined := unionDurationMS(append(append([]timeInterval{}, decIVs...), blockIVs...))
	overlap := max(int64(0), ownerMS+blockedMS-combined)
	return WaitMetric{
		OwnerDecisionWaitMS:   ownerMS,
		BlockedMS:             blockedMS,
		EventBlockedMS:        eventBlockedMS,
		TotalBlockedMS:        totalBlockedMS,
		CombinedHumanWaitMS:   combined,
		OverlapMS:             overlap,
		UnknownBlockIntervals: unknownBlocks,
	}
}

func buildRequestWaits(req loadedRequest, ds metricsDataset, w resolvedWindow) (WaitMetric, struct {
	dec, blk, evBlk []timeInterval
}) {
	decIVs, blockIVs, eventBlockIVs, unknown := collectRequestWaitIntervals(req, ds, w)
	return waitMetricFromIntervals(decIVs, blockIVs, eventBlockIVs, unknown), struct {
		dec, blk, evBlk []timeInterval
	}{decIVs, blockIVs, eventBlockIVs}
}

func earliestDecisionConfirmedAt(notifs []loadedDecisionNotification, w resolvedWindow, cutoff *time.Time) (*time.Time, bool) {
	var earliest time.Time
	var found bool
	for _, n := range notifs {
		if n.ConfirmedAt == nil || !w.beforeEnd(*n.ConfirmedAt) {
			continue
		}
		if cutoff != nil && n.ConfirmedAt.After(*cutoff) {
			continue
		}
		if !found || n.ConfirmedAt.Before(earliest) {
			earliest = *n.ConfirmedAt
			found = true
		}
	}
	if !found {
		return nil, false
	}
	return &earliest, true
}

func hasDecisionQueuedBefore(notifs []loadedDecisionNotification, w resolvedWindow, cutoff *time.Time) bool {
	for _, n := range notifs {
		if n.QueuedAt == nil || !w.beforeEnd(*n.QueuedAt) {
			continue
		}
		if cutoff != nil && n.QueuedAt.After(*cutoff) {
			continue
		}
		return true
	}
	return false
}

func hasDecisionLateConfirmed(notifs []loadedDecisionNotification, w resolvedWindow, answerCutoff *time.Time) bool {
	if answerCutoff == nil {
		return false
	}
	for _, n := range notifs {
		if n.ConfirmedAt != nil && w.beforeEnd(*n.ConfirmedAt) && n.ConfirmedAt.After(*answerCutoff) {
			return true
		}
	}
	return false
}

func effectiveDecisionNotifStateAt(n loadedDecisionNotification, w resolvedWindow) string {
	if n.DismissedAt != nil && w.beforeEnd(*n.DismissedAt) {
		return domain.NotificationStateDismissed
	}
	var latest *loadedNotificationAttempt
	for i := range n.Attempts {
		a := &n.Attempts[i]
		if w.beforeEnd(a.StartedAt) {
			latest = a
		}
	}
	if latest != nil {
		if latest.FinishedAt == nil || !w.beforeEnd(*latest.FinishedAt) {
			return domain.NotificationStateDelivering
		}
		if latest.State == domain.NotificationAttemptUnknown {
			if latest.ResolvedAt == nil || !w.beforeEnd(*latest.ResolvedAt) {
				return domain.NotificationStateUnknown
			}
		}
	}
	if n.SupersededAt != nil && w.beforeEnd(*n.SupersededAt) {
		return domain.NotificationStateSuperseded
	}
	return domain.NotificationStatePending
}

func classifyUnconfirmedDecision(out *DecisionDeliveryMetrics, notifs []loadedDecisionNotification, w resolvedWindow, answeredInView bool, answerCutoff *time.Time) {
	var visible []loadedDecisionNotification
	for _, n := range notifs {
		if w.beforeEnd(n.CreatedAt) {
			visible = append(visible, n)
		}
	}
	if len(visible) == 0 {
		out.Unbound++
		return
	}
	if answeredInView && hasDecisionLateConfirmed(visible, w, answerCutoff) {
		out.AnsweredBeforeConfirmation++
		return
	}
	if hasDecisionQueuedBefore(visible, w, answerCutoff) {
		out.QueuedUnconfirmed++
		return
	}
	if answeredInView {
		out.AnsweredBeforeConfirmation++
		return
	}
	var hasUnknown, hasDelivering, hasPending bool
	for _, n := range visible {
		switch effectiveDecisionNotifStateAt(n, w) {
		case domain.NotificationStateUnknown:
			hasUnknown = true
		case domain.NotificationStateDelivering:
			hasDelivering = true
		case domain.NotificationStatePending:
			hasPending = true
		}
	}
	switch {
	case hasUnknown:
		out.UnknownOutcome++
	case hasDelivering:
		out.Delivering++
	case hasPending:
		out.Pending++
	default:
		out.DismissedOrSuperseded++
	}
}

func buildDecisionDelivery(ds metricsDataset, reqID string, w resolvedWindow) DecisionDeliveryMetrics {
	var out DecisionDeliveryMetrics
	var toConfirm, confirmToAns durationAccumulator
	decisionsForScope := func() []loadedDecision {
		if reqID != "" {
			return ds.decisions[reqID]
		}
		var all []loadedDecision
		for _, r := range ds.requests {
			all = append(all, ds.decisions[r.ID]...)
		}
		return all
	}()
	for _, d := range decisionsForScope {
		notifs := ds.decisionNotifs[d.ID]
		if w.containsTime(d.CreatedAt) {
			out.TotalDecisions++
			answeredInView := d.Answered && d.AnsweredAt != nil && w.beforeEnd(*d.AnsweredAt)
			var answerCutoff *time.Time
			if answeredInView {
				answerCutoff = d.AnsweredAt
			}
			if confirmedAt, ok := earliestDecisionConfirmedAt(notifs, w, answerCutoff); ok {
				out.ConfirmedDecisions++
				toConfirm.addKnown(confirmedAt.Sub(d.CreatedAt).Milliseconds())
			} else {
				out.UnconfirmedDecisions++
				toConfirm.addUnknown()
				classifyUnconfirmedDecision(&out, notifs, w, answeredInView, answerCutoff)
			}
		}
		if d.Answered && d.AnsweredAt != nil && w.containsTime(*d.AnsweredAt) {
			if confirmedAt, ok := earliestDecisionConfirmedAt(notifs, w, d.AnsweredAt); ok {
				confirmToAns.addKnown(d.AnsweredAt.Sub(*confirmedAt).Milliseconds())
			} else {
				confirmToAns.addUnknown()
			}
		}
	}
	out.TimeToConfirmation = toConfirm.summary()
	out.ConfirmationToAnswer = confirmToAns.summary()
	return out
}

func buildProjectWaits(ds metricsDataset, w resolvedWindow) ProjectWaits {
	var perReq WaitMetric
	var allDecs, allBlocks, allEventBlocks []timeInterval
	var unknownAll int
	for _, r := range ds.requests {
		rw, raw := buildRequestWaits(r, ds, w)
		perReq.OwnerDecisionWaitMS += rw.OwnerDecisionWaitMS
		perReq.BlockedMS += rw.BlockedMS
		perReq.EventBlockedMS += rw.EventBlockedMS
		perReq.TotalBlockedMS += rw.TotalBlockedMS
		perReq.CombinedHumanWaitMS += rw.CombinedHumanWaitMS
		perReq.OverlapMS += rw.OverlapMS
		perReq.UnknownBlockIntervals += rw.UnknownBlockIntervals
		allDecs = append(allDecs, raw.dec...)
		allBlocks = append(allBlocks, raw.blk...)
		allEventBlocks = append(allEventBlocks, raw.evBlk...)
		unknownAll += rw.UnknownBlockIntervals
	}
	return ProjectWaits{
		PerRequestTotals: perReq,
		WallClock:        waitMetricFromIntervals(allDecs, allBlocks, allEventBlocks, unknownAll),
	}
}

func buildParticipantBlockedMS(reqID, participant string, ds metricsDataset, w resolvedWindow) (int64, int) {
	req := ds.requestByID[reqID]
	if w.startsAtOrAfter(req.terminalNonDoneAt()) {
		return 0, 0
	}
	w.asOf = req.externalClosureHorizon(w.asOf)
	var blockIVs []timeInterval
	var hasOpenTurn bool
	for _, t := range ds.turns {
		if t.RequestID != reqID || t.Participant != participant || !t.Blocked {
			continue
		}
		if t.UnblockedAt == nil {
			hasOpenTurn = true
		}
		if iv, ok := turnBlockedInterval(t, w); ok {
			blockIVs = append(blockIVs, iv)
		}
	}
	var unknown int
	for _, a := range ds.assignments {
		if a.RequestID == reqID && a.Participant == participant && a.Phase == "blocked" && !hasOpenTurn {
			unknown++
		}
	}
	return unionDurationMS(blockIVs), unknown
}

func isReworkReturn(tr loadedTransition) bool {
	if tr.To != "development" {
		return false
	}
	switch tr.From {
	case "review", "testing", "pull_request", "release", "done":
		return true
	default:
		return false
	}
}

func isReviewSubmissionForProtocol(protocolVersion string, tr loadedTransition) bool {
	if domain.ProtocolUsesReviewFlow(protocolVersion) {
		if tr.Action != "" {
			return tr.Action == domain.CardTransitionActionSubmit || tr.Action == domain.CardTransitionActionResubmit
		}
		return tr.From == "development" && tr.To == "review"
	}
	return tr.To == "review"
}

func isReviewReturnForProtocol(protocolVersion string, tr loadedTransition) bool {
	if domain.ProtocolUsesReviewFlow(protocolVersion) {
		return tr.Action == domain.CardTransitionActionRework && tr.From == "review"
	}
	return tr.From == "review" && tr.To == "development"
}

func isReworkReturnForProtocol(protocolVersion string, tr loadedTransition) bool {
	if domain.ProtocolUsesReviewFlow(protocolVersion) {
		return tr.Action == domain.CardTransitionActionRework && (domain.CardReviewStage(tr.From) || tr.From == "done")
	}
	return isReworkReturn(tr)
}

func cardLifetimeReviewCounts(protocolVersion string, transitions []loadedTransition) (submissions, reworkReturns int) {
	for _, tr := range transitions {
		if isReviewSubmissionForProtocol(protocolVersion, tr) {
			submissions++
		}
		if isReworkReturnForProtocol(protocolVersion, tr) {
			reworkReturns++
		}
	}
	return submissions, reworkReturns
}

func buildQuality(ds metricsDataset, timelines map[string]cardTimeline, w resolvedWindow) QualityMetrics {
	var q QualityMetrics
	for _, c := range ds.cards {
		protocolVersion := ds.requestByID[c.RequestID].ProtocolVersion
		trs := ds.transitions[c.ID]
		for _, tr := range trs {
			if !w.containsTime(tr.CreatedAt) {
				continue
			}
			if isReviewSubmissionForProtocol(protocolVersion, tr) {
				q.ReviewSubmissions++
			}
			if isReviewReturnForProtocol(protocolVersion, tr) {
				q.ReviewReturns++
			}
			if isReworkReturnForProtocol(protocolVersion, tr) {
				q.ReworkReturns++
			}
		}
		tl := timelines[c.ID]
		if c.State == "done" && tl.completedAt != nil && w.containsTime(*tl.completedAt) {
			q.CompletedCards++
			subs, rets := cardLifetimeReviewCounts(protocolVersion, trs)
			if subs == 0 {
				q.UnreviewedCompletedCards++
				continue
			}
			q.ReviewedCompletedCards++
			q.CompletedReviewIterations += subs
			if subs == 1 && rets == 0 {
				q.FirstPassAcceptedCards++
			}
		}
	}
	if q.ReviewedCompletedCards > 0 {
		rate := float64(q.FirstPassAcceptedCards) / float64(q.ReviewedCompletedCards)
		avg := float64(q.CompletedReviewIterations) / float64(q.ReviewedCompletedCards)
		q.FirstPassAcceptanceRate = &rate
		q.AvgIterationsPerReviewedCard = &avg
	}
	return q
}

func buildCardQuality(tl cardTimeline, w resolvedWindow) CardQualityMetrics {
	var q CardQualityMetrics
	var uptoEnd []loadedTransition
	for _, tr := range tl.transitions {
		if w.beforeEnd(tr.CreatedAt) {
			uptoEnd = append(uptoEnd, tr)
		}
		if w.containsTime(tr.CreatedAt) {
			if isReviewSubmissionForProtocol(tl.protocolVersion, tr) {
				q.ReviewSubmissions++
			}
			if isReviewReturnForProtocol(tl.protocolVersion, tr) {
				q.ReviewReturns++
			}
			if isReworkReturnForProtocol(tl.protocolVersion, tr) {
				q.ReworkReturns++
			}
		}
	}
	q.LifetimeReviewSubmissions, q.LifetimeReworkReturns = cardLifetimeReviewCounts(tl.protocolVersion, uptoEnd)
	state, exists, known, completedAt := tl.stateAtEnd(w)
	if known && exists && state == "done" && completedAt != nil && q.LifetimeReviewSubmissions > 0 {
		fp := q.LifetimeReviewSubmissions == 1 && q.LifetimeReworkReturns == 0
		q.FirstPassAccepted = &fp
	}
	return q
}

func countDecisionAutonomy(decisions []loadedDecision, w resolvedWindow) (asked, answered, openAtEnd int) {
	for _, d := range decisions {
		if w.containsTime(d.CreatedAt) {
			asked++
		}
		if d.Answered && d.AnsweredAt != nil && w.containsTime(*d.AnsweredAt) {
			answered++
		}
		createdBeforeEnd := (!w.strictEnd && !d.CreatedAt.After(w.endAt)) || (w.strictEnd && d.CreatedAt.Before(w.endAt))
		if !createdBeforeEnd {
			continue
		}
		switch {
		case !d.Answered, d.AnsweredAt == nil:
			openAtEnd++
		case w.strictEnd && !d.AnsweredAt.Before(w.endAt):
			openAtEnd++
		case !w.strictEnd && d.AnsweredAt.After(w.endAt):
			openAtEnd++
		}
	}
	return asked, answered, openAtEnd
}

func countOwnerMessages(messages []loadedMessage, w resolvedWindow, recipientFilter string) (total, recoveries, other int) {
	for _, m := range messages {
		if m.Author != domain.RequestOwner {
			continue
		}
		if recipientFilter != "" && m.Recipient != recipientFilter {
			continue
		}
		if !w.containsTime(m.CreatedAt) {
			continue
		}
		total++
		if m.ReleasedBlock {
			recoveries++
		} else {
			other++
		}
	}
	return total, recoveries, other
}

func requestHistoryAutonomy(req loadedRequest, ds metricsDataset) (noOwnerHelp, decisionFree, recoveryFree bool) {
	var decs, ownerMsgs, recoveries int
	for _, d := range ds.decisions[req.ID] {
		if d.Answered && (req.CompletedAt == nil || d.AnsweredAt == nil || !d.AnsweredAt.After(*req.CompletedAt)) {
			decs++
		}
	}
	for _, m := range ds.messages[req.ID] {
		if m.Author != domain.RequestOwner {
			continue
		}
		if req.CompletedAt != nil && m.CreatedAt.After(*req.CompletedAt) {
			continue
		}
		ownerMsgs++
		if m.ReleasedBlock {
			recoveries++
		}
	}
	return decs == 0 && ownerMsgs == 0, decs == 0, recoveries == 0
}

func buildProjectAutonomy(ds metricsDataset, w resolvedWindow) AutonomyMetrics {
	var a AutonomyMetrics
	for _, r := range ds.requests {
		asked, answered, openAtEnd := countDecisionAutonomy(ds.decisions[r.ID], w)
		if r.terminalNonDoneAt() != nil && w.beforeEnd(*r.terminalNonDoneAt()) {
			openAtEnd = 0
		}
		a.OwnerDecisionsAsked += asked
		a.OwnerDecisionsAnswered += answered
		a.OwnerDecisionsOpenAtEnd += openAtEnd

		msgs, recov, other := countOwnerMessages(ds.messages[r.ID], w, "")
		a.OwnerMessages += msgs
		a.ConfirmedOperationalRecoveries += recov
		a.OtherOwnerContactMessages += other

		if r.State == "done" && r.CompletedAt != nil && w.containsTime(*r.CompletedAt) {
			a.CompletedRequests++
			noHelp, decFree, recFree := requestHistoryAutonomy(r, ds)
			if noHelp {
				a.CompletedWithoutRecordedOwnerHelp++
			}
			if decFree {
				a.CompletedDecisionFree++
			}
			if recFree {
				a.CompletedConfirmedRecoveryFree++
			}
		}
	}
	if a.CompletedRequests > 0 {
		n := float64(a.CompletedRequests)
		s1 := float64(a.CompletedWithoutRecordedOwnerHelp) / n
		s2 := float64(a.CompletedDecisionFree) / n
		s3 := float64(a.CompletedConfirmedRecoveryFree) / n
		a.CompletedWithoutRecordedOwnerHelpShare = &s1
		a.CompletedDecisionFreeShare = &s2
		a.CompletedConfirmedRecoveryFreeShare = &s3
	}
	return a
}

func buildRequestAutonomy(req loadedRequest, ds metricsDataset, w resolvedWindow) RequestAutonomyMetrics {
	asked, answered, openAtEnd := countDecisionAutonomy(ds.decisions[req.ID], w)
	if req.terminalNonDoneAt() != nil && w.beforeEnd(*req.terminalNonDoneAt()) {
		openAtEnd = 0
	}
	msgs, recov, other := countOwnerMessages(ds.messages[req.ID], w, "")
	out := RequestAutonomyMetrics{
		OwnerDecisionsAsked:            asked,
		OwnerDecisionsAnswered:         answered,
		OwnerDecisionsOpenAtEnd:        openAtEnd,
		OwnerMessages:                  msgs,
		ConfirmedOperationalRecoveries: recov,
		OtherOwnerContactMessages:      other,
	}
	if req.State == "done" && req.CompletedAt != nil && w.beforeEnd(*req.CompletedAt) {
		noHelp, decFree, recFree := requestHistoryAutonomy(req, ds)
		out.CompletedWithoutRecordedOwnerHelp = &noHelp
		out.DecisionFree = &decFree
		out.ConfirmedRecoveryFree = &recFree
	}
	return out
}

func buildCardAutonomy(reqID, cardID string, ds metricsDataset, w resolvedWindow) CardAutonomyMetrics {
	msgs, recov, other := countOwnerMessages(ds.messages[reqID], w, cardID)
	asked, answered, _ := countDecisionAutonomy(ds.decisions[reqID], w)
	return CardAutonomyMetrics{
		OwnerMessagesToCard:                  msgs,
		ConfirmedOperationalRecoveriesToCard: recov,
		OtherOwnerContactToCard:              other,
		RequestOwnerDecisionsAskedContext:    asked,
		RequestOwnerDecisionsAnsweredContext: answered,
	}
}

type reliabilityAccumulator struct {
	metrics ReliabilityMetrics
}

func effectiveRecoveryMode(t loadedTurn) string {
	if t.RecoveryMode != nil && *t.RecoveryMode != "" {
		return *t.RecoveryMode
	}
	if t.Blocked && t.UnblockedAt != nil {
		return ACPRecoveryModeOwnerUnblock
	}
	if t.Phase == "setup" && t.Outcome != nil && *t.Outcome == "interrupted" && t.FailureKind != nil && *t.FailureKind == "daemon_restart" && !t.Blocked {
		return ACPRecoveryModeRestartRequeue
	}
	return ""
}

func newReliabilityAccumulator() reliabilityAccumulator {
	return reliabilityAccumulator{
		metrics: ReliabilityMetrics{
			ByFailureKind:  make(map[string]int),
			ByRecoveryMode: make(map[string]int),
		},
	}
}

func (r *reliabilityAccumulator) recordClosedOutcome(t loadedTurn) {
	m := &r.metrics
	if t.Outcome == nil {
		return
	}
	switch *t.Outcome {
	case "completed":
		m.CompletedTurns++
	case "stalled":
		m.StalledTurns++
	case "failed_start":
		m.FailedStarts++
	case "timeout":
		m.Timeouts++
	case "interrupted":
		m.Interruptions++
		if t.FailureKind != nil && *t.FailureKind == "daemon_restart" {
			m.DaemonRestartInterruptions++
			if t.Phase == "setup" && !t.Blocked {
				m.AutomaticSetupRequeues++
			}
		}
	case "released":
		m.ReleasedTurns++
	}
}

func (r *reliabilityAccumulator) addTurn(t loadedTurn) {
	m := &r.metrics
	m.TotalTurns++
	if t.Phase == "setup" && t.PromptStartedAt == nil {
		m.SetupOnlyAttempts++
	} else {
		m.PromptedTurns++
	}
	if t.Status == "open" {
		m.OpenTurns++
	} else {
		r.recordClosedOutcome(t)
	}
	if t.FailureKind != nil && *t.FailureKind != "" {
		m.ByFailureKind[*t.FailureKind]++
	}
	if mode := effectiveRecoveryMode(t); mode != "" {
		m.ByRecoveryMode[mode]++
		if isAutomaticSetupRetryMode(mode) {
			m.AutomaticSetupRetries++
		}
	}
	if t.Blocked {
		m.BlockedTurns++
		if t.UnblockedAt != nil {
			m.ConfirmedOwnerUnblocks++
		}
	}
	if t.HandoffFact {
		m.HandoffFactMessages++
	}
	if t.AfterFailure {
		m.FollowUpTurnsAfterFailure++
	}
	if t.AfterSetupRetry {
		m.FollowUpAfterSetupRetry++
	}
	if t.AfterAutoRequeue {
		m.FollowUpAfterAutoRequeue++
	}
	if t.AfterOwnerUnblock {
		m.FollowUpAfterOwnerUnblock++
	}
}

func (r *reliabilityAccumulator) result() ReliabilityMetrics {
	out := r.metrics
	if out.CompletedTurns > 0 {
		rate := float64(out.ConfirmedOwnerUnblocks) * 100 / float64(out.CompletedTurns)
		out.OwnerUnblocksPer100CompletedTurns = &rate
	}
	return out
}

func buildReliability(turns []loadedTurn, w resolvedWindow) ReliabilityMetrics {
	acc := newReliabilityAccumulator()
	for _, t := range turns {
		if w.containsTime(t.ClaimedAt) {
			acc.addTurn(t)
		}
	}
	return acc.result()
}

type usageCounterAcc struct {
	sum      int64
	reported int
	missing  int
	overflow bool
}

func (c *usageCounterAcc) add(v *int64) {
	if v == nil || *v < 0 {
		c.missing++
		return
	}
	c.reported++
	if !c.overflow {
		if *v > math.MaxInt64-c.sum {
			c.overflow = true
		} else {
			c.sum += *v
		}
	}
}

func (c usageCounterAcc) result(totalTurns int) UsageCounter {
	out := UsageCounter{
		Overflow:      c.overflow,
		ReportedTurns: c.reported,
		MissingTurns:  c.missing,
		TotalTurns:    totalTurns,
	}
	if c.reported > 0 && !c.overflow {
		s := c.sum
		out.Total = &s
	}
	return out
}

type usageAccumulator struct {
	turns         int
	modelCalls    usageCounterAcc
	inputTokens   usageCounterAcc
	outputTokens  usageCounterAcc
	cachedRead    usageCounterAcc
	cachedWrite   usageCounterAcc
	thoughtTokens usageCounterAcc
	totalTokens   usageCounterAcc
	costReported  int
	costMissing   int
	costByCurr    map[string]float64
	costCountCurr map[string]int
	costOverflow  map[string]bool
}

func newUsageAccumulator() usageAccumulator {
	return usageAccumulator{
		costByCurr:    make(map[string]float64),
		costCountCurr: make(map[string]int),
		costOverflow:  make(map[string]bool),
	}
}

func (u *usageAccumulator) addTurn(t loadedTurn) {
	u.turns++
	u.modelCalls.add(t.Usage.ModelCalls)
	u.inputTokens.add(t.Usage.InputTokens)
	u.outputTokens.add(t.Usage.OutputTokens)
	u.cachedRead.add(t.Usage.CachedReadTokens)
	u.cachedWrite.add(t.Usage.CachedWriteTokens)
	u.thoughtTokens.add(t.Usage.ThoughtTokens)
	u.totalTokens.add(t.Usage.TotalTokens)
	c := t.Usage.Cost
	if c == nil || c.Currency == "" || math.IsNaN(c.Amount) || math.IsInf(c.Amount, 0) || c.Amount < 0 {
		u.costMissing++
		return
	}
	u.costReported++
	u.costCountCurr[c.Currency]++
	if !u.costOverflow[c.Currency] {
		next := u.costByCurr[c.Currency] + c.Amount
		if math.IsInf(next, 0) || math.IsNaN(next) {
			u.costOverflow[c.Currency] = true
			delete(u.costByCurr, c.Currency)
		} else {
			u.costByCurr[c.Currency] = next
		}
	}
}

func (u usageAccumulator) metrics() UsageMetrics {
	currencies := make([]string, 0, len(u.costCountCurr))
	for curr := range u.costCountCurr {
		currencies = append(currencies, curr)
	}
	slices.Sort(currencies)
	byCurr := make([]CurrencyCost, 0, len(currencies))
	for _, curr := range currencies {
		entry := CurrencyCost{
			Currency:      curr,
			Overflow:      u.costOverflow[curr],
			ReportedTurns: u.costCountCurr[curr],
		}
		if !entry.Overflow {
			v := u.costByCurr[curr]
			entry.Total = &v
		}
		byCurr = append(byCurr, entry)
	}
	return UsageMetrics{
		ACPTurns:          u.turns,
		ModelCalls:        u.modelCalls.result(u.turns),
		InputTokens:       u.inputTokens.result(u.turns),
		OutputTokens:      u.outputTokens.result(u.turns),
		CachedReadTokens:  u.cachedRead.result(u.turns),
		CachedWriteTokens: u.cachedWrite.result(u.turns),
		ThoughtTokens:     u.thoughtTokens.result(u.turns),
		TotalTokens:       u.totalTokens.result(u.turns),
		Cost: UsageCostSummary{
			ByCurrency:    byCurr,
			ReportedTurns: u.costReported,
			MissingTurns:  u.costMissing,
			TotalTurns:    u.turns,
		},
	}
}

func buildUsage(turns []loadedTurn, w resolvedWindow) UsageMetrics {
	acc := newUsageAccumulator()
	for _, t := range turns {
		if w.containsTime(t.ClaimedAt) {
			acc.addTurn(t)
		}
	}
	return acc.metrics()
}

type agentMapKey struct {
	role                 string
	hasAdapter           bool
	adapter              string
	hasProfileKey        bool
	profileKey           string
	hasConfiguredModel   bool
	configuredModel      string
	hasConfiguredLevelID bool
	configuredLevelID    string
	hasConfiguredLvlVal  bool
	configuredLevelValue string
}

func makeAgentMapKey(t loadedTurn) (agentMapKey, AgentGroupKey) {
	mk := agentMapKey{role: t.Role}
	gk := AgentGroupKey{
		Role:                 t.Role,
		Adapter:              t.Adapter,
		ProfileKey:           t.ProfileKey,
		ConfiguredModel:      t.ConfiguredModel,
		ConfiguredLevelID:    t.ConfiguredLevelID,
		ConfiguredLevelValue: t.ConfiguredLevelValue,
	}
	if t.Adapter != nil {
		mk.hasAdapter = true
		mk.adapter = *t.Adapter
	}
	if t.ProfileKey != nil {
		mk.hasProfileKey = true
		mk.profileKey = *t.ProfileKey
	}
	if t.ConfiguredModel != nil {
		mk.hasConfiguredModel = true
		mk.configuredModel = *t.ConfiguredModel
	}
	if t.ConfiguredLevelID != nil {
		mk.hasConfiguredLevelID = true
		mk.configuredLevelID = *t.ConfiguredLevelID
	}
	if t.ConfiguredLevelValue != nil {
		mk.hasConfiguredLvlVal = true
		mk.configuredLevelValue = *t.ConfiguredLevelValue
	}
	return mk, gk
}

type agentGroupAccumulator struct {
	key         AgentGroupKey
	effort      effortAccumulator
	reliability reliabilityAccumulator
	usage       usageAccumulator
}

func compareOptString(a, b *string) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	if *a < *b {
		return -1
	}
	if *a > *b {
		return 1
	}
	return 0
}

func compareAgentGroupKeys(a, b AgentGroupKey) int {
	if a.Role != b.Role {
		if a.Role < b.Role {
			return -1
		}
		return 1
	}
	for _, pair := range [][2]*string{
		{a.Adapter, b.Adapter},
		{a.ProfileKey, b.ProfileKey},
		{a.ConfiguredModel, b.ConfiguredModel},
		{a.ConfiguredLevelID, b.ConfiguredLevelID},
		{a.ConfiguredLevelValue, b.ConfiguredLevelValue},
	} {
		if cmp := compareOptString(pair[0], pair[1]); cmp != 0 {
			return cmp
		}
	}
	return 0
}

func buildAgentGroups(turns []loadedTurn, w resolvedWindow) []AgentGroupStats {
	groups := make(map[agentMapKey]*agentGroupAccumulator)
	for _, t := range turns {
		var tmpEffort effortAccumulator
		overlaps := tmpEffort.addTurn(t, w)
		claimed := w.containsTime(t.ClaimedAt)
		if !overlaps && !claimed {
			continue
		}
		mk, gk := makeAgentMapKey(t)
		grp, ok := groups[mk]
		if !ok {
			grp = &agentGroupAccumulator{
				key:         gk,
				reliability: newReliabilityAccumulator(),
				usage:       newUsageAccumulator(),
			}
			groups[mk] = grp
		}
		grp.effort.addTurn(t, w)
		if claimed {
			grp.reliability.addTurn(t)
			grp.usage.addTurn(t)
		}
	}
	out := make([]AgentGroupStats, 0, len(groups))
	for _, grp := range groups {
		out = append(out, AgentGroupStats{
			Key:         grp.key,
			Effort:      grp.effort.metric(),
			Reliability: grp.reliability.result(),
			Usage:       grp.usage.metrics(),
		})
	}
	slices.SortFunc(out, func(a, b AgentGroupStats) int {
		return compareAgentGroupKeys(a.Key, b.Key)
	})
	return out
}
