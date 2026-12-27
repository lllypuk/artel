package tui

import (
	"fmt"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func (c *Client) redactInline(raw string) string {
	return SanitizeInline(RedactSecret(raw, c.secret()))
}

func (c *Client) redactDecision(d domain.RequestDecision) domain.RequestDecision {
	sec := c.secret()
	d.Question = RedactSecret(d.Question, sec)
	d.Scope = RedactSecret(d.Scope, sec)
	d.Recommendation = RedactSecret(d.Recommendation, sec)
	d.Choice = RedactSecret(d.Choice, sec)
	if len(d.Options) > 0 {
		opts := make([]string, len(d.Options))
		for i, o := range d.Options {
			opts[i] = RedactSecret(o, sec)
		}
		d.Options = opts
	}
	return d
}

func (c *Client) redactRequest(req domain.Request) domain.Request {
	sec := c.secret()
	req.Goal = RedactSecret(req.Goal, sec)
	if req.Result != nil {
		res := *req.Result
		res.Summary = RedactSecret(res.Summary, sec)
		res.Verification = RedactSecret(res.Verification, sec)
		req.Result = &res
	}
	if req.ExternalClosure != nil {
		closure := *req.ExternalClosure
		closure.Reason = RedactSecret(closure.Reason, sec)
		req.ExternalClosure = &closure
	}
	return req
}

func (c *Client) snapshotFromOverviewReport(rep store.OverviewReport) OverviewSnapshot {
	snap := OverviewSnapshot{
		FetchedAt:          time.Now(),
		ServerAsOf:         rep.AsOf,
		Projects:           make([]ProjectOverview, 0, len(rep.Projects)),
		OpenTruncated:      rep.OpenTruncated,
		ActiveTruncated:    rep.ActiveTruncated,
		AttentionTruncated: rep.AttentionTruncated,
		QueuedTruncated:    rep.QueuedTruncated,
		DoneTruncated:      rep.DoneTruncated,
		HistoryTruncated:   rep.OpenTruncated || rep.QueuedTruncated || rep.DoneTruncated,
		AttentionUncertain: rep.AttentionTruncated || rep.QuestionsTruncated,
		IncompleteMetrics:  rep.ActiveTruncated,
	}
	if rep.AttentionTruncated || rep.QuestionsTruncated {
		snap.PartialWarnings = append(snap.PartialWarnings, "показана часть вопросов и блокировок")
	} else if rep.ActiveTruncated {
		snap.PartialWarnings = append(snap.PartialWarnings, "показана часть активных исполнителей")
	}
	if rep.QueuedTruncated {
		snap.PartialWarnings = append(snap.PartialWarnings, "показана часть очереди")
	}

	projNames := make(map[string]string, len(rep.Projects))
	projIdx := make(map[string]int, len(rep.Projects))
	for _, p := range rep.Projects {
		name := c.redactInline(p.Name)
		if name == "" {
			name = ShortID(p.ID)
		}
		projNames[p.ID] = name
		projIdx[p.ID] = len(snap.Projects)
		snap.Projects = append(snap.Projects, ProjectOverview{
			ID:            p.ID,
			Name:          name,
			ReviewMode:    string(p.ReviewMode),
			OpenCount:     p.OpenCount,
			QuestionCount: p.OpenQuestionCount,
			Empty:         !p.HasRequests,
		})
	}

	qByReq, bByReq := c.collectOverviewAttention(rep, projNames, projIdx, &snap)
	if rep.TotalOpenQuestions > snap.TotalQuestions {
		snap.TotalQuestions = rep.TotalOpenQuestions
	}
	c.appendOverviewOpenAndQueued(rep, projNames, projIdx, qByReq, bByReq, &snap)

	for _, d := range rep.DoneRequests {
		pName := projNames[d.ProjectID]
		if pName == "" {
			pName = ShortID(d.ProjectID)
		}
		if idx, ok := projIdx[d.ProjectID]; ok && d.State != domain.RequestClosedExternal && d.State != domain.RequestPlanRejected {
			snap.Projects[idx].DoneCount++
		}
		displayState := "Завершён"
		switch d.State {
		case domain.RequestClosedExternal:
			displayState = "Закрыт владельцем"
		case domain.RequestPlanRejected:
			displayState = "Отклонён владельцем"
		}
		snap.DoneRequests = append(snap.DoneRequests, RequestRow{
			Key:          "req:" + d.ID,
			ProjectID:    d.ProjectID,
			ProjectName:  pName,
			RequestID:    d.ID,
			Goal:         c.redactInline(d.Goal),
			State:        d.State,
			DisplayState: displayState,
			Priority:     50,
			HasSummary:   d.HasSummary,
			CreatedAt:    d.CreatedAt,
		})
	}

	sortOverview(&snap)
	return snap
}

func (c *Client) appendOverviewOpenAndQueued(
	rep store.OverviewReport,
	projNames map[string]string,
	projIdx map[string]int,
	qByReq map[string][]store.OverviewQuestion,
	bByReq map[string][]store.OverviewBlocker,
	snap *OverviewSnapshot,
) {
	seenReq := make(map[string]bool, len(rep.OpenRequests)+len(rep.QueuedRequests))
	for _, r := range rep.OpenRequests {
		seenReq[r.ID] = true
		pName := projNames[r.ProjectID]
		if pName == "" {
			pName = ShortID(r.ProjectID)
		}
		row, isActive := c.overviewOpenRequestToRow(pName, r, qByReq[r.ID], bByReq[r.ID])
		if row.TokensIncomplete || row.DurationIncomplete {
			snap.IncompleteMetrics = true
		}
		if isActive {
			snap.ActiveRequests = append(snap.ActiveRequests, row)
			if idx, ok := projIdx[r.ProjectID]; ok {
				snap.Projects[idx].ActiveCount++
			}
		} else {
			snap.QueuedRequests = append(snap.QueuedRequests, row)
			if idx, ok := projIdx[r.ProjectID]; ok {
				snap.Projects[idx].QueuedCount++
			}
		}
	}
	for _, r := range rep.QueuedRequests {
		if seenReq[r.ID] {
			continue
		}
		seenReq[r.ID] = true
		pName := projNames[r.ProjectID]
		if pName == "" {
			pName = ShortID(r.ProjectID)
		}
		row, _ := c.overviewOpenRequestToRow(pName, r, qByReq[r.ID], bByReq[r.ID])
		if row.TokensIncomplete || row.DurationIncomplete {
			snap.IncompleteMetrics = true
		}
		snap.QueuedRequests = append(snap.QueuedRequests, row)
		if idx, ok := projIdx[r.ProjectID]; ok {
			snap.Projects[idx].QueuedCount++
		}
	}
}

func (c *Client) collectOverviewAttention(
	rep store.OverviewReport,
	projNames map[string]string,
	projIdx map[string]int,
	snap *OverviewSnapshot,
) (map[string][]store.OverviewQuestion, map[string][]store.OverviewBlocker) {
	qByReq := make(map[string][]store.OverviewQuestion)
	qCountByProj := make(map[string]int)
	for _, q := range rep.OpenQuestions {
		qByReq[q.RequestID] = append(qByReq[q.RequestID], q)
		pName := projNames[q.ProjectID]
		if pName == "" {
			pName = ShortID(q.ProjectID)
		}
		snap.Attention = append(snap.Attention, c.overviewQuestionToAttention(pName, q))
		snap.TotalQuestions++
		qCountByProj[q.ProjectID]++
	}
	for pid, cnt := range qCountByProj {
		if idx, ok := projIdx[pid]; ok && cnt > snap.Projects[idx].QuestionCount {
			snap.Projects[idx].QuestionCount = cnt
		}
	}

	bByReq := make(map[string][]store.OverviewBlocker)
	for _, b := range rep.Blockers {
		bByReq[b.RequestID] = append(bByReq[b.RequestID], b)
		pName := projNames[b.ProjectID]
		if pName == "" {
			pName = ShortID(b.ProjectID)
		}
		snap.Attention = append(snap.Attention, c.overviewBlockerToAttention(pName, b))
		snap.TotalBlockers++
		if idx, ok := projIdx[b.ProjectID]; ok {
			snap.Projects[idx].BlockerCount++
		}
	}
	return qByReq, bByReq
}

func (c *Client) overviewQuestionToAttention(pName string, q store.OverviewQuestion) AttentionItem {
	el := q.ElapsedMS
	qText := RedactSecret(q.Question, c.secret())
	return AttentionItem{
		Key:             "attn:question:" + q.DecisionID,
		Kind:            AttentionQuestion,
		ProjectID:       q.ProjectID,
		ProjectName:     pName,
		RequestID:       q.RequestID,
		RequestGoal:     c.redactInline(q.RequestGoal),
		DecisionID:      q.DecisionID,
		Author:          roleLabelRU(q.Author),
		AuthorModel:     q.AuthorModel,
		QuestionPreview: SanitizeInline(qText),
		ElapsedMS:       &el,
		Since:           q.CreatedAt,
	}
}

func (c *Client) overviewBlockerToAttention(pName string, b store.OverviewBlocker) AttentionItem {
	sec := c.secret()
	cardID := derefString(b.CardID)
	cardTitle := c.redactInline(derefString(b.CardTitle))
	lb := store.LiveBlocker{
		Kind:            b.BlockerKind,
		Outcome:         b.Outcome,
		FailureKind:     b.FailureKind,
		StopReason:      redactStringPtr(b.StopReason, sec),
		TurnPhase:       b.TurnPhase,
		Adapter:         redactStringPtr(b.Adapter, sec),
		ConfiguredModel: redactStringPtr(b.ConfiguredModel, sec),
	}
	var revCopy *store.OverviewReview
	if b.Review != nil {
		rv := *b.Review
		rv.StopReason = RedactSecret(rv.StopReason, sec)
		revCopy = &rv
	}
	return AttentionItem{
		Key:         "attn:blocker:" + b.RequestID + ":" + b.Participant,
		Kind:        AttentionBlocker,
		ProjectID:   b.ProjectID,
		ProjectName: pName,
		RequestID:   b.RequestID,
		RequestGoal: c.redactInline(b.RequestGoal),
		Participant: b.Participant,
		Role:        roleLabelRU(b.Role),
		CardID:      cardID,
		CardTitle:   cardTitle,
		BlockSource: b.BlockSource,
		BlockerKind: blockerKindRU(b.BlockerKind),
		Blocker:     &lb,
		Review:      revCopy,
		ElapsedMS:   b.ElapsedMS,
		Since:       derefString(b.BlockedSince),
	}
}

func redactStringPtr(p *string, secret string) *string {
	if p == nil {
		return nil
	}
	v := RedactSecret(*p, secret)
	return &v
}

func (c *Client) overviewOpenRequestToRow(
	pName string,
	r store.OverviewOpenRequest,
	openQs []store.OverviewQuestion,
	blockers []store.OverviewBlocker,
) (RequestRow, bool) {
	row := RequestRow{
		Key:                "req:" + r.ID,
		ProjectID:          r.ProjectID,
		ProjectName:        pName,
		RequestID:          r.ID,
		Goal:               c.redactInline(r.Goal),
		State:              r.State,
		ElapsedMS:          r.ElapsedMS,
		ActiveMS:           r.Usage.ActiveMS,
		TokensTotal:        r.Usage.TotalTokens,
		TokensKnown:        r.Usage.TotalTokens != nil,
		TokensIncomplete:   r.Usage.MissingTurns > 0,
		TokensOverflow:     r.Usage.Overflow,
		DurationIncomplete: r.Usage.UnknownDurationTurns > 0,
		OpenQuestions:      r.OpenQuestions,
		ActiveBlockers:     r.ActiveBlockers,
		ReviewRequired:     r.ReviewRequired,
		CardVersionSum:     r.CardVersionSum,
		CardsTotal:         r.CardsTotal,
		CardsDone:          r.CardsDone,
		ACPTurns:           r.Usage.ACPTurns,
		ReviewActive:       r.ActiveReview != nil,
		CreatedAt:          r.CreatedAt,
	}
	if r.PlanApproval != nil && r.PlanApproval.Required {
		pa := *r.PlanApproval
		row.PlanApproval = &pa
	}
	if r.LatestReview != nil {
		row.LatestReviewID = r.LatestReview.ID
		row.LatestReviewState = string(r.LatestReview.State)
	}
	if r.Running != nil {
		run := *r.Running
		run.Adapter = redactStringPtr(run.Adapter, c.secret())
		run.ConfiguredModel = redactStringPtr(run.ConfiguredModel, c.secret())
		row.running = &run
	}
	row.queued = r.Queued
	row.activeReview = r.ActiveReview
	if r.Running != nil && r.Running.ElapsedMS != nil {
		v := *r.Running.ElapsedMS
		row.RunningElapsedMS = &v
	}
	row.DisplayState, row.Priority = classifyOverviewRowState(r)
	row.CurrentTask, row.AgentLabel = c.describeOverviewExecutor(r, openQs, blockers)
	planNeedsAttention := r.PlanApproval != nil && r.PlanApproval.Required &&
		(r.PlanApproval.Status == domain.PlanApprovalAwaitingApproval || r.PlanApproval.Status == domain.PlanApprovalResearchBlocked)
	isActive := r.State != "todo" || r.Running != nil || r.ActiveReview != nil || r.ActiveBlockers > 0 || r.OpenQuestions > 0 || planNeedsAttention
	return row, isActive
}

func classifyOverviewRowState(r store.OverviewOpenRequest) (string, int) {
	if r.ActiveBlockers > 0 {
		return "Заблокирован", 10
	}
	if r.OpenQuestions > 0 {
		return "Ждёт ответа", 20
	}
	if r.ActiveReview != nil {
		if r.ActiveReview.State == domain.RequestReviewRunning {
			return "Ревью: выполняется", 22
		}
		return "Ревью: в очереди", 24
	}
	if r.Running != nil {
		if r.Running.TurnPhase == "setup" {
			return "Подготовка", 30
		}
		return "В работе", 25
	}
	if r.Queued != nil {
		if r.Queued.QueueReason == "setup_retry_backoff" {
			return "Повтор подготовки", 35
		}
		if r.State == "todo" {
			return "В очереди", 40
		}
		return "Ожидает слот", 36
	}
	if r.State == "todo" {
		return "В очереди", 45
	}
	return "В работе", 38
}

// describeOverviewExecutor attributes ONLY the verified current executor/state
// without guessing from unrelated historical agent groups (adversarial-3).
func (c *Client) describeOverviewExecutor(
	r store.OverviewOpenRequest,
	openQs []store.OverviewQuestion,
	blockers []store.OverviewBlocker,
) (taskLabel, agentLabel string) {
	if r.Running != nil {
		taskLabel = c.overviewCardOrRole(r.Running.Role, r.Running.CardID, r.Running.CardTitle, r.Running.CardStage)
		agentLabel = formatAgentSpec(r.Running.Role, r.Running.Adapter, r.Running.ConfiguredModel)
		return taskLabel, agentLabel
	}
	if r.ActiveReview != nil {
		prof := c.redactInline(r.ActiveReview.Profile)
		taskLabel = fmt.Sprintf("Ревью раунд %d (%s)", r.ActiveReview.Round, reviewStateRU(r.ActiveReview.State))
		if prof != "" {
			return taskLabel, "revmux · " + prof
		}
		return taskLabel, "revmux"
	}
	if len(blockers) > 0 {
		b := blockers[0]
		if b.BlockSource == domain.RequestBlockSourceReview && b.Review != nil {
			taskLabel = fmt.Sprintf("Ревью раунд %d (%s)", b.Review.Round, reviewStateRU(b.Review.State))
			return taskLabel, "revmux"
		}
		taskLabel = c.overviewCardOrRole(b.Role, b.CardID, b.CardTitle, nil)
		agentLabel = formatAgentSpec(b.Role, b.Adapter, b.ConfiguredModel)
		return taskLabel, agentLabel
	}
	if len(openQs) > 0 {
		q := openQs[0]
		taskLabel = "Вопрос владельцу"
		if q.AuthorModel != nil && *q.AuthorModel != "" {
			return taskLabel, fmt.Sprintf("%s · %s", roleLabelRU(q.Author), c.redactInline(*q.AuthorModel))
		}
		return taskLabel, roleLabelRU(q.Author)
	}
	if r.Queued != nil {
		taskLabel = c.overviewCardOrRole(r.Queued.Role, r.Queued.CardID, r.Queued.CardTitle, r.Queued.CardStage)
		return taskLabel, roleLabelRU(r.Queued.Role)
	}
	switch {
	case r.CardsTotal > 0:
		taskLabel = fmt.Sprintf("Карточки: %d/%d", r.CardsDone, r.CardsTotal)
	case r.State == "todo":
		taskLabel = "Ожидает запуска"
	default:
		taskLabel = "—"
	}
	return taskLabel, "н/д"
}

func (c *Client) overviewCardOrRole(role string, cardID, cardTitle, cardStage *string) string {
	if cardID != nil && *cardID != "" {
		title := c.redactInline(derefString(cardTitle))
		if title == "" {
			title = "карточка " + ShortID(*cardID)
		}
		if cardStage != nil && *cardStage != "" {
			return fmt.Sprintf("%s (%s)", title, cardStageRU(*cardStage))
		}
		return title
	}
	if role == domain.Coordinator {
		return "Координатор"
	}
	return "—"
}
